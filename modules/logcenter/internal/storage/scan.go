package storage

import (
	"context"
	"maps"
	"slices"
)

// Cond 是块级的跳过条件：符合查询的行，Column 这一列的值必须含有 Tokens 里的全部词。
// 只能用于不会漏查的条件（设计 6.4）：完整词、精确值用 Tokens(值)，两个以上汉字的子串用 HanBigrams(子串)。
// 块里没有这一列（全为空）、常量与字典值都不含这些词、或布隆过滤器判定不含时，跳过这一块。
type Cond struct {
	Column string
	Tokens []string
}

// ScanRequest 是一次扫描。
type ScanRequest struct {
	Start, End int64    // 时间范围 [Start, End)，Unix 毫秒
	Streams    []string // 只看这些流；为空表示全部
	// StreamMatch 不为空时只看它返回真的流（与 Streams 同时生效）；按组件、主机过滤时用，调用方不必先列出全部流名。
	StreamMatch func(stream string) bool
	Conds       []Cond   // 块级跳过条件，全部满足才读这一块
	Columns     []string // 回调里要读的列（_time 总会读；_stream 不用列出）
	AllColumns  bool     // 读块里的全部列（含 _seq），用于输出整行；回调里用 BlockRows.Columns 列出列名
}

// ScanStats 是一次扫描读了多少、跳过多少。
type ScanStats struct {
	Parts          int // 时间范围内的 part 数
	Blocks         int // 这些 part 的块数
	SkippedByRange int // 流或时间范围不符跳过的块
	SkippedByCond  int // 块头的常量、字典或布隆过滤器判定跳过的块
	BlocksRead     int // 解码了的块
	ColumnsRead    int // 解码了的列（含时间列）
	Rows           int // 交给回调的行
}

// BlockRows 是解码后的一个块，只含请求的列。
type BlockRows struct {
	Stream string
	Times  []int64
	seqs   []uint64
	cols   map[string]*column
	names  []string // 解码了的文本列名，按名字排序
}

// Columns 返回解码了的文本列名（不含 _time、_seq），按名字排序。值为空的行在 Value 里返回空字符串。
func (b *BlockRows) Columns() []string { return b.names }

// Len 返回块的行数。
func (b *BlockRows) Len() int { return len(b.Times) }

// Value 返回第 i 行某一列的值；没有请求的列与空值都返回空字符串。
func (b *BlockRows) Value(col string, i int) string {
	return b.cols[col].Value(i)
}

// Seq 返回第 i 行的序号（要在 Columns 里列出 _seq）。
func (b *BlockRows) Seq(i int) uint64 {
	if b.seqs == nil {
		return 0
	}
	return b.seqs[i]
}

// Scan 按时间范围选分区与 part，按块头的流、时间范围与 Conds 跳过块，只解码要用的列，把范围内的行逐行交给 fn；
// fn 返回 false 时停止。扫描从开始时的活跃 part 快照读，期间合并删掉的旧 part 仍能读完。
func (s *Storage) Scan(ctx context.Context, req ScanRequest, fn func(b *BlockRows, i int) bool) (ScanStats, error) {
	var st ScanStats
	parts := s.snapshot(req.Start, req.End)
	defer func() {
		for _, pt := range parts {
			pt.decRef()
		}
	}()
	st.Parts = len(parts)
	condHashes := make([][]uint64, len(req.Conds))
	for i, c := range req.Conds {
		condHashes[i] = appendTokensHashes(nil, c.Tokens)
	}
	streams := map[string]bool{}
	for _, name := range req.Streams {
		streams[name] = true
	}
	for _, pt := range parts {
		for bi := range pt.blocks {
			bh := &pt.blocks[bi]
			st.Blocks++
			if (len(streams) > 0 && !streams[bh.stream]) || (req.StreamMatch != nil && !req.StreamMatch(bh.stream)) ||
				bh.maxTime < req.Start || bh.minTime >= req.End {
				st.SkippedByRange++
				continue
			}
			keep, err := blockMayMatch(pt, bh, req.Conds, condHashes)
			if err != nil {
				return st, err
			}
			if !keep {
				st.SkippedByCond++
				continue
			}
			if err := ctx.Err(); err != nil {
				return st, err
			}
			b, err := readBlockRows(pt, bh, req, &st)
			if err != nil {
				return st, err
			}
			st.BlocksRead++
			for i, t := range b.Times {
				if t < req.Start || t >= req.End {
					continue
				}
				st.Rows++
				if !fn(b, i) {
					return st, nil
				}
			}
		}
	}
	return st, nil
}

// snapshot 取时间范围内的活跃 part 并各加一次引用。
func (s *Storage) snapshot(start, end int64) []*part {
	s.mu.Lock()
	defer s.mu.Unlock()
	var parts []*part
	for _, day := range slices.Sorted(maps.Keys(s.partitions)) {
		if day < dayNumber(start) || day > dayNumber(end-1) {
			continue
		}
		for _, pt := range s.partitions[day].parts {
			if pt.meta.MaxTime < start || pt.meta.MinTime >= end {
				continue
			}
			pt.incRef()
			parts = append(parts, pt)
		}
	}
	return parts
}

func blockMayMatch(pt *part, bh *blockHeader, conds []Cond, condHashes [][]uint64) (bool, error) {
	for i, c := range conds {
		if len(c.Tokens) == 0 {
			continue
		}
		switch c.Column {
		case ColTime, ColStreamName, ColSeq:
			continue // 这几列不在块头的列表里，不能按它们跳块
		}
		ch := bh.column(c.Column)
		if ch == nil {
			return false, nil
		}
		switch ch.kind {
		case kindConst:
			if !valueHasTokens(ch.value, c.Tokens) {
				return false, nil
			}
		case kindDict:
			if !slices.ContainsFunc(ch.dict, func(v string) bool { return valueHasTokens(v, c.Tokens) }) {
				return false, nil
			}
		case kindStr:
			bf, err := pt.readBloom(ch)
			if err != nil {
				return false, err
			}
			if !bf.containsAll(condHashes[i]) {
				return false, nil
			}
		}
	}
	return true, nil
}

func valueHasTokens(v string, tokens []string) bool {
	t := getTokenizer()
	defer putTokenizer(t)
	appendTokens(t, nil, v)
	for _, tok := range tokens {
		if _, ok := t.m[tok]; !ok {
			return false
		}
	}
	return true
}

func readBlockRows(pt *part, bh *blockHeader, req ScanRequest, st *ScanStats) (*BlockRows, error) {
	times, err := pt.readTimes(bh)
	if err != nil {
		return nil, err
	}
	st.ColumnsRead++
	b := &BlockRows{Stream: bh.stream, Times: times, cols: map[string]*column{}}
	columns := req.Columns
	if req.AllColumns {
		columns = make([]string, 0, len(bh.cols)+1)
		columns = append(columns, ColSeq)
		for i := range bh.cols {
			columns = append(columns, bh.cols[i].name)
		}
	}
	for _, name := range columns {
		switch name {
		case ColTime, ColStreamName:
			continue
		case ColSeq:
			if b.seqs != nil {
				continue
			}
			if b.seqs, err = pt.readSeqs(bh); err != nil {
				return nil, err
			}
			st.ColumnsRead++
			continue
		}
		ch := bh.column(name)
		if ch == nil || b.cols[name] != nil {
			continue
		}
		c, err := pt.readColumn(bh, ch)
		if err != nil {
			return nil, err
		}
		st.ColumnsRead++
		b.cols[name] = c
		b.names = append(b.names, name)
	}
	slices.Sort(b.names)
	return b, nil
}
