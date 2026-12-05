package storage

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/packages/dataformat"
)

// part 目录里的文件（设计 6.3）。
const (
	metaFile    = "meta.json"
	indexFile   = "index.bin"
	columnsFile = "columns.bin"
	bloomsFile  = "blooms.bin"

	// formatVersion 是 part 的格式版本，与部署预检比对的 data-format 用同一个常量。
	formatVersion = dataformat.LogCenterStorageVersion
)

// partMeta 是 meta.json 的内容。
type partMeta struct {
	FormatVersion int      `json:"format_version"`
	Gen           int      `json:"gen"` // 代数：刚落盘的是第 0 代，同一代攒满 16 个合成下一代
	Rows          int      `json:"rows"`
	Blocks        int      `json:"blocks"`
	MinTime       int64    `json:"min_time"`
	MaxTime       int64    `json:"max_time"`
	Size          int64    `json:"size"`              // index.bin、columns.bin、blooms.bin 的总字节
	Sources       []string `json:"sources,omitempty"` // 直接由哪些 part 合并而来（目录名）
}

// part 是一个只读的已落盘 part。打开时把 meta.json 与 index.bin 读进内存，columns.bin 与 blooms.bin 一直开着：
// 合并后旧 part 的目录随即删除，正在读它的查询仍能用已打开的文件读完，引用归零时才关闭。
type part struct {
	id      uint64
	name    string
	dir     string
	meta    partMeta
	size    int64 // 四个文件的总字节
	blocks  []blockHeader
	columns *os.File
	blooms  *os.File
	refs    atomic.Int32
}

func partName(id uint64) string {
	return fmt.Sprintf("%016X", id)
}

func parsePartName(name string) (uint64, bool) {
	if len(name) != 16 {
		return 0, false
	}
	id, err := strconv.ParseUint(name, 16, 64)
	return id, err == nil
}

func readPartMeta(dir string) (partMeta, int64, error) {
	var meta partMeta
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return meta, 0, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, 0, fmt.Errorf("%s：%w", filepath.Join(dir, metaFile), err)
	}
	if meta.FormatVersion != formatVersion {
		return meta, 0, fmt.Errorf("%s：格式版本 %d 与当前的 %d 不符", dir, meta.FormatVersion, formatVersion)
	}
	return meta, int64(len(data)), nil
}

// openPart 打开 dir 下的 part，引用计数为 1（归活跃列表持有）。
func openPart(dir string) (*part, error) {
	name := filepath.Base(dir)
	id, ok := parsePartName(name)
	if !ok {
		return nil, fmt.Errorf("part 目录名不合法：%s", dir)
	}
	meta, metaSize, err := readPartMeta(dir)
	if err != nil {
		return nil, err
	}
	packed, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil {
		return nil, err
	}
	raw, err := decompress(nil, packed)
	if err != nil {
		return nil, fmt.Errorf("%s：%w", filepath.Join(dir, indexFile), err)
	}
	p := &part{id: id, name: name, dir: dir, meta: meta, size: meta.Size + metaSize}
	d := decoder{b: raw}
	p.blocks = make([]blockHeader, 0, meta.Blocks)
	for len(d.b) > 0 {
		var bh blockHeader
		if err := bh.unmarshal(&d); err != nil {
			return nil, fmt.Errorf("%s：%w", filepath.Join(dir, indexFile), err)
		}
		p.blocks = append(p.blocks, bh)
	}
	if len(p.blocks) != meta.Blocks {
		return nil, fmt.Errorf("%s：块数 %d 与 meta.json 的 %d 不符", dir, len(p.blocks), meta.Blocks)
	}
	if p.columns, err = os.Open(filepath.Join(dir, columnsFile)); err != nil {
		return nil, err
	}
	if p.blooms, err = os.Open(filepath.Join(dir, bloomsFile)); err != nil {
		p.columns.Close()
		return nil, err
	}
	p.refs.Store(1)
	return p, nil
}

func (p *part) incRef() {
	p.refs.Add(1)
}

// decRef 减少引用，归零时关闭文件。
func (p *part) decRef() {
	if p.refs.Add(-1) == 0 {
		p.columns.Close()
		p.blooms.Close()
	}
}

func readAt(f *os.File, off, size uint64) ([]byte, error) {
	buf := make([]byte, size)
	if _, err := f.ReadAt(buf, int64(off)); err != nil {
		return nil, fmt.Errorf("读 %s：%w", f.Name(), err)
	}
	return buf, nil
}

func (p *part) readTimes(bh *blockHeader) ([]int64, error) {
	packed, err := readAt(p.columns, bh.timeOff, bh.timeSize)
	if err != nil {
		return nil, err
	}
	return decodeTimes(packed, bh)
}

func (p *part) readSeqs(bh *blockHeader) ([]uint64, error) {
	packed, err := readAt(p.columns, bh.seqOff, bh.seqSize)
	if err != nil {
		return nil, err
	}
	return decodeSeqs(packed, bh.rows)
}

func (p *part) readColumn(bh *blockHeader, ch *colHeader) (*column, error) {
	var packed []byte
	if ch.kind != kindConst {
		var err error
		if packed, err = readAt(p.columns, ch.off, ch.size); err != nil {
			return nil, err
		}
	}
	return decodeColumn(packed, ch, bh.rows)
}

func (p *part) readBloom(ch *colHeader) (*bloomFilter, error) {
	data, err := readAt(p.blooms, ch.bloomOff, ch.bloomSize)
	if err != nil {
		return nil, err
	}
	bf := &bloomFilter{}
	if err := bf.unmarshal(data); err != nil {
		return nil, err
	}
	return bf, nil
}

// readRows 解码整块的全部列，合并时用。
func (p *part) readRows(bh *blockHeader) ([]Row, error) {
	times, err := p.readTimes(bh)
	if err != nil {
		return nil, err
	}
	seqs, err := p.readSeqs(bh)
	if err != nil {
		return nil, err
	}
	rows := make([]Row, bh.rows)
	for i := range rows {
		rows[i].Stream = bh.stream
		rows[i].Time = times[i]
		rows[i].Seq = seqs[i]
	}
	for ci := range bh.cols {
		ch := &bh.cols[ci]
		c, err := p.readColumn(bh, ch)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			v := c.Value(i)
			if v == "" {
				continue
			}
			r := &rows[i]
			switch ch.name {
			case ColMsg:
				r.Msg = v
			case ColLevel:
				r.Level = v
			case ColCaller:
				r.Caller = v
			case ColEvent:
				r.Event = v
			case ColBoot:
				r.Boot = v
			case ColTraceID:
				r.TraceID = v
			default:
				r.Fields = append(r.Fields, Field{Key: ch.name, Value: v})
			}
		}
	}
	return rows, nil
}

// partWriter 在临时目录里写一个 part。行按（流、时间、启动号、序号）的顺序交给 add，同一条流的行切成块。
type partWriter struct {
	dir          string
	noSync       bool
	columns      *os.File
	blooms       *os.File
	cw, bw       offsetWriter
	enc          blockEncoder
	index        []byte
	pending      []Row
	pendingBytes int
	pendingKeys  map[string]struct{} // 当前块里出现过的字段键
	meta         partMeta
}

func newPartWriter(dir string, noSync bool) (*partWriter, error) {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	w := &partWriter{dir: dir, noSync: noSync, meta: partMeta{FormatVersion: formatVersion}}
	var err error
	if w.columns, err = os.Create(filepath.Join(dir, columnsFile)); err != nil {
		return nil, err
	}
	if w.blooms, err = os.Create(filepath.Join(dir, bloomsFile)); err != nil {
		w.columns.Close()
		return nil, err
	}
	w.cw.w = bufio.NewWriterSize(w.columns, 256<<10)
	w.bw.w = bufio.NewWriterSize(w.blooms, 64<<10)
	return w, nil
}

func (w *partWriter) add(r *Row) error {
	if len(w.pending) > 0 {
		n := rowBytes(r)
		newKeys := 0
		for _, f := range r.Fields {
			if _, ok := w.pendingKeys[f.Key]; !ok {
				newKeys++
			}
		}
		if r.Stream != w.pending[0].Stream || len(w.pending) >= blockMaxRows || w.pendingBytes+n > blockMaxBytes ||
			(len(w.pendingKeys)+newKeys)*(len(w.pending)+1) > blockMaxCells {
			if err := w.flushBlock(); err != nil {
				return err
			}
		}
	}
	w.pending = append(w.pending, *r)
	w.pendingBytes += rowBytes(r)
	if w.pendingKeys == nil {
		w.pendingKeys = make(map[string]struct{})
	}
	for _, f := range r.Fields {
		w.pendingKeys[f.Key] = struct{}{}
	}
	return nil
}

func (w *partWriter) flushBlock() error {
	if len(w.pending) == 0 {
		return nil
	}
	bh, err := w.enc.encode(w.pending, &w.cw, &w.bw)
	if err != nil {
		return err
	}
	w.index = bh.marshal(w.index)
	if w.meta.Blocks == 0 {
		w.meta.MinTime, w.meta.MaxTime = bh.minTime, bh.maxTime
	}
	w.meta.MinTime = min(w.meta.MinTime, bh.minTime)
	w.meta.MaxTime = max(w.meta.MaxTime, bh.maxTime)
	w.meta.Rows += bh.rows
	w.meta.Blocks++
	clear(w.pending) // 不再引用旧行的字符串
	w.pending = w.pending[:0]
	w.pendingBytes = 0
	clear(w.pendingKeys)
	return nil
}

// finish 写完剩下的块、index.bin 与 meta.json，fsync 各文件后关闭。返回写入与 fsync 各自的耗时。
func (w *partWriter) finish(gen int, sources []string) (writeDur, syncDur time.Duration, err error) {
	start := time.Now()
	if err := w.flushBlock(); err != nil {
		return 0, 0, err
	}
	if w.meta.Blocks == 0 {
		return 0, 0, errors.New("part 里没有行")
	}
	if err := w.cw.w.Flush(); err != nil {
		return 0, 0, err
	}
	if err := w.bw.w.Flush(); err != nil {
		return 0, 0, err
	}
	index := compress(nil, w.index)
	if err := os.WriteFile(filepath.Join(w.dir, indexFile), index, 0o644); err != nil {
		return 0, 0, err
	}
	w.meta.Gen = gen
	w.meta.Sources = sources
	w.meta.Size = int64(w.cw.off + w.bw.off + uint64(len(index)))
	metaData, err := json.Marshal(&w.meta)
	if err != nil {
		return 0, 0, err
	}
	if err := os.WriteFile(filepath.Join(w.dir, metaFile), metaData, 0o644); err != nil {
		return 0, 0, err
	}
	writeDur = time.Since(start)

	start = time.Now()
	if !w.noSync {
		if err := w.columns.Sync(); err != nil {
			return 0, 0, err
		}
		if err := w.blooms.Sync(); err != nil {
			return 0, 0, err
		}
		for _, name := range []string{indexFile, metaFile} {
			if err := syncPath(filepath.Join(w.dir, name)); err != nil {
				return 0, 0, err
			}
		}
		if err := syncPath(w.dir); err != nil {
			return 0, 0, err
		}
	}
	err = errors.Join(w.columns.Close(), w.blooms.Close())
	w.columns, w.blooms = nil, nil
	return writeDur, time.Since(start), err
}

// abort 放弃写到一半的 part：关闭文件并删掉临时目录。
func (w *partWriter) abort() {
	if w.columns != nil {
		w.columns.Close()
		w.blooms.Close()
	}
	os.RemoveAll(w.dir)
}

// syncPath fsync 一个文件或目录。
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	return errors.Join(err, f.Close())
}
