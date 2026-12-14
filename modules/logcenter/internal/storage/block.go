package storage

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"slices"
	"sort"
	"unsafe"

	"github.com/klauspost/compress/zstd"
)

// 块与列编码的参数（设计 6.3）。
const (
	blockMaxRows  = 8192    // 一个块最多的行数
	blockMaxBytes = 4 << 20 // 一个块编码前最多的字节数
	// 一个块最多的“不同字段键数 × 行数”。编码时每个键分配一列行数长的数组，
	// 组件若把变量当字段键，不按格数切块会让内存按键数 × 行数涨到几 GB。
	blockMaxCells = 1 << 20
	dictMaxValues = 256 // 块内取值不超过这么多个时用字典
	dictMaxBytes  = 16 << 10
	zstdLevel     = zstd.SpeedDefault
)

// 文本列的编码。
type colKind byte

const (
	kindConst colKind = 1 // 块内取值全相同：值只存在块头
	kindDict  colKind = 2 // 取值不超过 dictMaxValues 个：字典存在块头，columns.bin 存每行的下标
	kindStr   colKind = 3 // 其余：columns.bin 存长度加内容，blooms.bin 存这一列的布隆过滤器
)

// colHeader 是块头里一列的描述。块内全为空的列不写。
type colHeader struct {
	name      string
	kind      colKind
	value     string   // kindConst
	dict      []string // kindDict
	off, size uint64   // kindDict、kindStr 在 columns.bin 里的位置
	bloomOff  uint64   // kindStr 在 blooms.bin 里的位置
	bloomSize uint64
}

// blockHeader 是 index.bin 里一个块的块头：一个块只含一条流的行，按时间、启动号、序号排序。
type blockHeader struct {
	stream           string
	rows             int
	minTime, maxTime int64
	timeOff          uint64 // 时间列：与块内最小时间的差值，变长整数，再 zstd
	timeSize         uint64
	seqOff           uint64 // 序号列：与前一行的差值（有符号），变长整数，再 zstd
	seqSize          uint64
	cols             []colHeader // 按列名排序
}

func (bh *blockHeader) column(name string) *colHeader {
	i := sort.Search(len(bh.cols), func(i int) bool { return bh.cols[i].name >= name })
	if i < len(bh.cols) && bh.cols[i].name == name {
		return &bh.cols[i]
	}
	return nil
}

func (bh *blockHeader) marshal(dst []byte) []byte {
	dst = appendString(dst, bh.stream)
	dst = binary.AppendUvarint(dst, uint64(bh.rows))
	dst = binary.AppendVarint(dst, bh.minTime)
	dst = binary.AppendVarint(dst, bh.maxTime)
	dst = binary.AppendUvarint(dst, bh.timeOff)
	dst = binary.AppendUvarint(dst, bh.timeSize)
	dst = binary.AppendUvarint(dst, bh.seqOff)
	dst = binary.AppendUvarint(dst, bh.seqSize)
	dst = binary.AppendUvarint(dst, uint64(len(bh.cols)))
	for i := range bh.cols {
		c := &bh.cols[i]
		dst = appendString(dst, c.name)
		dst = append(dst, byte(c.kind))
		switch c.kind {
		case kindConst:
			dst = appendString(dst, c.value)
		case kindDict:
			dst = binary.AppendUvarint(dst, uint64(len(c.dict)))
			for _, v := range c.dict {
				dst = appendString(dst, v)
			}
			dst = binary.AppendUvarint(dst, c.off)
			dst = binary.AppendUvarint(dst, c.size)
		case kindStr:
			dst = binary.AppendUvarint(dst, c.off)
			dst = binary.AppendUvarint(dst, c.size)
			dst = binary.AppendUvarint(dst, c.bloomOff)
			dst = binary.AppendUvarint(dst, c.bloomSize)
		}
	}
	return dst
}

func (bh *blockHeader) unmarshal(d *decoder) error {
	bh.stream = d.string()
	bh.rows = int(d.uvarint())
	bh.minTime = d.varint()
	bh.maxTime = d.varint()
	bh.timeOff = d.uvarint()
	bh.timeSize = d.uvarint()
	bh.seqOff = d.uvarint()
	bh.seqSize = d.uvarint()
	n := d.uvarint()
	if d.err != nil || n > uint64(len(d.b)) || bh.rows <= 0 || bh.rows > blockMaxRows {
		return errCorrupt
	}
	bh.cols = make([]colHeader, n)
	for i := range bh.cols {
		c := &bh.cols[i]
		c.name = d.string()
		c.kind = colKind(d.byte())
		switch c.kind {
		case kindConst:
			c.value = d.string()
		case kindDict:
			m := d.uvarint()
			if m > dictMaxValues {
				return errCorrupt
			}
			c.dict = make([]string, m)
			for j := range c.dict {
				c.dict[j] = d.string()
			}
			c.off = d.uvarint()
			c.size = d.uvarint()
		case kindStr:
			c.off = d.uvarint()
			c.size = d.uvarint()
			c.bloomOff = d.uvarint()
			c.bloomSize = d.uvarint()
		default:
			return errCorrupt
		}
	}
	return d.err
}

// offsetWriter 顺序写一个文件并记下当前位置。
type offsetWriter struct {
	w   *bufio.Writer
	off uint64
}

func (o *offsetWriter) write(b []byte) (off, size uint64, err error) {
	off = o.off
	if _, err := o.w.Write(b); err != nil {
		return 0, 0, err
	}
	o.off += uint64(len(b))
	return off, uint64(len(b)), nil
}

// blockEncoder 把一条流的若干行编码成一个块。复用内部缓冲，不能并发使用。
type blockEncoder struct {
	raw    []byte // 压缩前的列数据
	packed []byte // 压缩后的列数据
	tokens []string
	fields map[string][]string
	names  []string
}

// encode 编码 rows（同一条流、已按 compareRows 排好、不超过块的上限），列数据写进 cw，布隆过滤器写进 bw。
func (e *blockEncoder) encode(rows []Row, cw, bw *offsetWriter) (blockHeader, error) {
	n := len(rows)
	bh := blockHeader{stream: rows[0].Stream, rows: n, minTime: rows[0].Time, maxTime: rows[0].Time}
	for i := range rows {
		bh.minTime = min(bh.minTime, rows[i].Time)
		bh.maxTime = max(bh.maxTime, rows[i].Time)
	}

	e.raw = e.raw[:0]
	for i := range rows {
		e.raw = binary.AppendUvarint(e.raw, uint64(rows[i].Time-bh.minTime))
	}
	var err error
	if bh.timeOff, bh.timeSize, err = e.writePacked(cw); err != nil {
		return bh, err
	}
	e.raw = e.raw[:0]
	prev := uint64(0)
	for i := range rows {
		e.raw = binary.AppendVarint(e.raw, int64(rows[i].Seq-prev))
		prev = rows[i].Seq
	}
	if bh.seqOff, bh.seqSize, err = e.writePacked(cw); err != nil {
		return bh, err
	}

	// 内置列与其余字段统一按列处理
	if e.fields == nil {
		e.fields = make(map[string][]string)
	}
	clear(e.fields)
	builtin := func(name string, get func(*Row) string) {
		var vals []string
		for i := range rows {
			if v := get(&rows[i]); v != "" {
				if vals == nil {
					vals = make([]string, n)
				}
				vals[i] = v
			}
		}
		if vals != nil {
			e.fields[name] = vals
		}
	}
	builtin(ColMsg, func(r *Row) string { return r.Msg })
	builtin(ColLevel, func(r *Row) string { return r.Level })
	builtin(ColCaller, func(r *Row) string { return r.Caller })
	builtin(ColEvent, func(r *Row) string { return r.Event })
	builtin(ColBoot, func(r *Row) string { return r.Boot })
	builtin(ColTraceID, func(r *Row) string { return r.TraceID })
	for i := range rows {
		for _, f := range rows[i].Fields {
			if f.Value == "" {
				continue
			}
			vals := e.fields[f.Key]
			if vals == nil {
				vals = make([]string, n)
				e.fields[f.Key] = vals
			}
			vals[i] = f.Value
		}
	}
	e.names = e.names[:0]
	for name := range e.fields {
		e.names = append(e.names, name)
	}
	slices.Sort(e.names)
	bh.cols = make([]colHeader, 0, len(e.names))
	for _, name := range e.names {
		ch, err := e.encodeColumn(name, e.fields[name], cw, bw)
		if err != nil {
			return bh, err
		}
		bh.cols = append(bh.cols, ch)
	}
	return bh, nil
}

func (e *blockEncoder) encodeColumn(name string, vals []string, cw, bw *offsetWriter) (colHeader, error) {
	ch := colHeader{name: name, kind: kindConst, value: vals[0]}
	for _, v := range vals[1:] {
		if v != ch.value {
			ch.kind = kindDict
			break
		}
	}
	if ch.kind == kindConst {
		return ch, nil
	}

	// 先试字典
	index := make(map[string]int, 16)
	dictBytes := 0
	e.raw = e.raw[:0]
	for _, v := range vals {
		j, ok := index[v]
		if !ok {
			j = len(ch.dict)
			dictBytes += len(v)
			if j >= dictMaxValues || dictBytes > dictMaxBytes {
				ch.kind = kindStr
				ch.dict = nil
				break
			}
			index[v] = j
			ch.dict = append(ch.dict, v)
		}
		e.raw = append(e.raw, byte(j))
	}
	ch.value = ""
	var err error
	if ch.kind == kindDict {
		ch.off, ch.size, err = e.writePacked(cw)
		return ch, err
	}

	// 字符串列：先写全部长度，再写全部内容
	e.raw = e.raw[:0]
	for _, v := range vals {
		e.raw = binary.AppendUvarint(e.raw, uint64(len(v)))
	}
	for _, v := range vals {
		e.raw = append(e.raw, v...)
	}
	if ch.off, ch.size, err = e.writePacked(cw); err != nil {
		return ch, err
	}
	t := getTokenizer()
	e.tokens = e.tokens[:0]
	for i, v := range vals {
		if i > 0 && v == vals[i-1] {
			continue
		}
		e.tokens = appendTokens(t, e.tokens, v)
	}
	putTokenizer(t)
	e.packed = bloomFilterMarshalTokens(e.packed[:0], e.tokens)
	ch.bloomOff, ch.bloomSize, err = bw.write(e.packed)
	return ch, err
}

func (e *blockEncoder) writePacked(w *offsetWriter) (off, size uint64, err error) {
	e.packed = compress(e.packed[:0], e.raw)
	return w.write(e.packed)
}

// column 是解码后的一列，按行号取值。nil 表示块里没有这一列（全为空）。
type column struct {
	kind  colKind
	value string
	dict  []string
	idx   []byte
	vals  []string
}

// Value 返回第 i 行的值。
func (c *column) Value(i int) string {
	if c == nil {
		return ""
	}
	switch c.kind {
	case kindConst:
		return c.value
	case kindDict:
		return c.dict[c.idx[i]]
	default:
		return c.vals[i]
	}
}

func decodeTimes(packed []byte, bh *blockHeader) ([]int64, error) {
	raw, err := decompress(nil, packed)
	if err != nil {
		return nil, err
	}
	d := decoder{b: raw}
	times := make([]int64, bh.rows)
	for i := range times {
		times[i] = bh.minTime + int64(d.uvarint())
	}
	if d.err != nil || len(d.b) != 0 {
		return nil, fmt.Errorf("时间列：%w", errCorrupt)
	}
	return times, nil
}

func decodeSeqs(packed []byte, rows int) ([]uint64, error) {
	raw, err := decompress(nil, packed)
	if err != nil {
		return nil, err
	}
	d := decoder{b: raw}
	seqs := make([]uint64, rows)
	prev := uint64(0)
	for i := range seqs {
		prev += uint64(d.varint())
		seqs[i] = prev
	}
	if d.err != nil || len(d.b) != 0 {
		return nil, fmt.Errorf("序号列：%w", errCorrupt)
	}
	return seqs, nil
}

// decodeColumn 解码一列；packed 是这一列在 columns.bin 里的数据（kindConst 时为空）。
func decodeColumn(packed []byte, ch *colHeader, rows int) (*column, error) {
	c := &column{kind: ch.kind, value: ch.value, dict: ch.dict}
	switch ch.kind {
	case kindConst:
		return c, nil
	case kindDict:
		idx, err := decompress(nil, packed)
		if err != nil {
			return nil, err
		}
		if len(idx) != rows {
			return nil, fmt.Errorf("列 %s：%w", ch.name, errCorrupt)
		}
		for _, j := range idx {
			if int(j) >= len(ch.dict) {
				return nil, fmt.Errorf("列 %s：%w", ch.name, errCorrupt)
			}
		}
		c.idx = idx
		return c, nil
	}
	raw, err := decompress(nil, packed)
	if err != nil {
		return nil, err
	}
	d := decoder{b: raw}
	lens := make([]uint64, rows)
	total := uint64(0)
	for i := range lens {
		lens[i] = d.uvarint()
		total += lens[i]
	}
	if d.err != nil || total != uint64(len(d.b)) {
		return nil, fmt.Errorf("列 %s：%w", ch.name, errCorrupt)
	}
	// 整列内容转成一个字符串，各行取它的子串，免得逐行分配
	data := d.b
	all := unsafe.String(unsafe.SliceData(data), len(data))
	c.vals = make([]string, rows)
	off := uint64(0)
	for i, l := range lens {
		c.vals[i] = all[off : off+l]
		off += l
	}
	return c, nil
}
