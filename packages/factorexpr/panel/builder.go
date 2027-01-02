package panel

import (
	"fmt"
	"math"

	"github.com/mooyang-code/moox/packages/factorexpr/exec"
)

// Options 描述构建因子计算面板的参数。
type Options struct {
	// Times 是网格时刻总数（不含前置 Pad 槽位），必须 > 0。
	Times int
	// Pad 是网格前面的回看留白槽位数（>= 0），供离线批量计算保留窗口前置空位；
	// 面板总长度为 Times + Pad，网格下标 ti 对应面板时刻下标 ti + Pad。
	Pad int
	// Columns 是 exec.Panel 需要的输入列（可包含虚拟列 FilledColumn）。
	Columns []string
	// Series 是面板包含的序列键；内部由 exec.NewPanel 按 (Subject, Tag) 确定性排序。
	Series []exec.SeriesKey
	// FillGaps 为真时，对通过 AddRow 写入的稀疏源行按 FillRule 填充单条序列在 [firstReal, lastReal]
	// 之间的内部缺失周期（exec.Panel 中 Present=true、Filled=true、RealPresent=false、is_filled=1）。
	// 为假时不做内部填充（供 --no-fill-gaps 使用）。
	FillGaps bool
	// FillRules 是列级填充规则覆盖（通常来自 dataset.json 的 attributes.fill）；未指定的列按 DefaultFillRule 推导。
	FillRules map[string]FillRule
	// HasCloseColumn 表示源数据集包含 close 列。当 FillGaps 为真且存在 FillPrevClose 列时，
	// 即使 close 未出现在 Columns 中，也必须按 prevClose 填充（含 NaN 传播）而不退回本列前值。
	HasCloseColumn bool
	// CloseFillRule 是 close 列生效的填充规则；留空时按 FillRules["close"] 或 DefaultFillRule("close") 解析。
	CloseFillRule FillRule
}

// Built 是 Builder.Build 的产物，严格分离面板存在性与真实观测行存在性。
type Built struct {
	// Panel 是传给 factorexpr/exec.Run 的列式面板（内部填充行 Present=true、is_filled=1）。
	Panel *exec.Panel
	// RealPresent 记录每条序列在每个网格时刻 [0, Times) 是否为真实源行（不含填充行），
	// 维度为 [len(Panel.Series())][Times]。
	RealPresent [][]bool
	// EmptyGridPeriods 是整个网格上没有任何序列存在真实源行的时刻数（用于检测股票数据漏传 --observed-grid）。
	EmptyGridPeriods int
	// Pad 是面板前置留白槽位数。
	Pad int
	// Times 是网格时刻总数（不含 Pad）。
	Times int
}

// IsReal 报告序列 seriesIdx 在网格时刻 timeIdx（0 <= timeIdx < Times）是否为真实源行。
func (b *Built) IsReal(seriesIdx, timeIdx int) bool {
	if b == nil || seriesIdx < 0 || seriesIdx >= len(b.RealPresent) || timeIdx < 0 || timeIdx >= len(b.RealPresent[seriesIdx]) {
		return false
	}
	return b.RealPresent[seriesIdx][timeIdx]
}

// Builder 统一构建 exec.Panel 与独立 RealPresent 掩码，同时支持：
//   - 稀疏真实行逐行写入（AddRow，配合 FillGaps=true 执行与生产 seriesstore.fillRow 逐位一致的缺期填充）；
//   - 连续预填充段批量写入（AddRun，供生产 pipeline 直接从 serieswindow.View 按段复制）。
type Builder struct {
	panel          *exec.Panel
	columns        []string
	rules          []FillRule
	closeRule      FillRule
	hasCloseColumn bool
	closeColIdx    int
	filledColIdx   int
	fillGaps       bool
	times          int
	pad            int

	realPresent   [][]bool
	periodHasReal []bool
	firstReal     []int
	lastReal      []int
	closeGrid     [][]float64

	usedSparse bool
	usedRun    bool
}

// NewBuilder 创建面板构建器。
func NewBuilder(opts Options) (*Builder, error) {
	if opts.Times < 1 {
		return nil, fmt.Errorf("面板网格时刻数必须为正数，得到 %d", opts.Times)
	}
	if opts.Pad < 0 {
		return nil, fmt.Errorf("面板前置留白不能为负数，得到 %d", opts.Pad)
	}
	p, err := exec.NewPanel(opts.Times+opts.Pad, opts.Columns, opts.Series)
	if err != nil {
		return nil, err
	}
	cols := append([]string(nil), opts.Columns...)
	rules := make([]FillRule, len(cols))
	closeColIdx := -1
	filledColIdx := -1
	for c, name := range cols {
		if name == FilledColumn {
			filledColIdx = c
			continue
		}
		if name == CloseField {
			closeColIdx = c
		}
		if rule, ok := opts.FillRules[name]; ok {
			rules[c] = rule
		} else {
			rules[c] = DefaultFillRule(name)
		}
	}
	hasClose := opts.HasCloseColumn || closeColIdx >= 0
	closeRule := opts.CloseFillRule
	if closeRule == "" {
		if rule, ok := opts.FillRules[CloseField]; ok {
			closeRule = rule
		} else {
			closeRule = DefaultFillRule(CloseField)
		}
	}

	numSeries := len(p.Series())
	realPresent := make([][]bool, numSeries)
	firstReal := make([]int, numSeries)
	lastReal := make([]int, numSeries)
	for s := 0; s < numSeries; s++ {
		realPresent[s] = make([]bool, opts.Times)
		firstReal[s] = opts.Times
		lastReal[s] = -1
	}

	var closeGrid [][]float64
	if opts.FillGaps && hasClose && closeColIdx < 0 {
		closeGrid = make([][]float64, numSeries)
		for s := 0; s < numSeries; s++ {
			closeGrid[s] = make([]float64, opts.Times)
			for t := 0; t < opts.Times; t++ {
				closeGrid[s][t] = math.NaN()
			}
		}
	}

	return &Builder{
		panel:          p,
		columns:        cols,
		rules:          rules,
		closeRule:      closeRule,
		hasCloseColumn: hasClose,
		closeColIdx:    closeColIdx,
		filledColIdx:   filledColIdx,
		fillGaps:       opts.FillGaps,
		times:          opts.Times,
		pad:            opts.Pad,
		realPresent:    realPresent,
		periodHasReal:  make([]bool, opts.Times),
		firstReal:      firstReal,
		lastReal:       lastReal,
		closeGrid:      closeGrid,
	}, nil
}

// Series 返回按 (Subject, Tag) 确定性排序后的序列键列表。
func (b *Builder) Series() []exec.SeriesKey { return b.panel.Series() }

// SeriesIndex 返回序列键在面板中的下标。
func (b *Builder) SeriesIndex(key exec.SeriesKey) (int, bool) { return b.panel.SeriesIndex(key) }

// HasReal 报告序列 seriesIdx 在网格时刻 timeIdx（0 <= timeIdx < Times）是否已写入真实观测行。
func (b *Builder) HasReal(seriesIdx, timeIdx int) bool {
	if b == nil || seriesIdx < 0 || seriesIdx >= len(b.realPresent) || timeIdx < 0 || timeIdx >= b.times {
		return false
	}
	return b.realPresent[seriesIdx][timeIdx]
}

// Columns 返回面板列顺序副本。
func (b *Builder) Columns() []string { return append([]string(nil), b.columns...) }

// AddRow 写入一条真实观测行到序列 seriesIdx 的网格时刻 timeIdx（0 <= timeIdx < Times）。
// values 长度必须等于 Options.Columns；若包含 FilledColumn，该槽位会被强制写成 0（真实行）。
// 当 Options.HasCloseColumn 为真且 close 不在 Options.Columns 中时，closeVal 须传入该行原始 close 值（缺失传 NaN）；
// 若 close 已在 Options.Columns 中，则自动取 values 里的 close 列值。
func (b *Builder) AddRow(seriesIdx, timeIdx int, values []float64, closeVal float64) error {
	if b.usedRun {
		return fmt.Errorf("panel.Builder 不支持混用 AddRow 与 AddRun")
	}
	if seriesIdx < 0 || seriesIdx >= len(b.realPresent) {
		return fmt.Errorf("序列下标越界：%d（总数 %d）", seriesIdx, len(b.realPresent))
	}
	if timeIdx < 0 || timeIdx >= b.times {
		return fmt.Errorf("网格时刻下标越界：%d（总数 %d）", timeIdx, b.times)
	}
	if len(values) != len(b.columns) {
		return fmt.Errorf("列值数量 %d 与面板列数 %d 不一致", len(values), len(b.columns))
	}
	b.usedSparse = true
	t := timeIdx + b.pad
	for c := range b.columns {
		if c == b.filledColIdx {
			b.panel.Set(c, seriesIdx, t, 0)
			continue
		}
		b.panel.Set(c, seriesIdx, t, values[c])
	}
	if b.closeGrid != nil {
		b.closeGrid[seriesIdx][timeIdx] = closeVal
	}
	b.panel.MarkPresent(seriesIdx, t)
	b.realPresent[seriesIdx][timeIdx] = true
	b.periodHasReal[timeIdx] = true
	if timeIdx < b.firstReal[seriesIdx] {
		b.firstReal[seriesIdx] = timeIdx
	}
	if timeIdx > b.lastReal[seriesIdx] {
		b.lastReal[seriesIdx] = timeIdx
	}
	return nil
}

// AddRun 批量写入一段已在本地连续化（含填充标记）的列切片到面板时刻 [gridStart, gridStart+len(filled))。
// colValues 长度必须等于 Options.Columns；非虚拟列的长度均须等于 len(filled)，虚拟列 is_filled 对应的槽位可传 nil。
func (b *Builder) AddRun(seriesIdx, gridStart int, colValues [][]float64, filled []bool) error {
	if b.usedSparse {
		return fmt.Errorf("panel.Builder 不支持混用 AddRun 与 AddRow")
	}
	if seriesIdx < 0 || seriesIdx >= len(b.realPresent) {
		return fmt.Errorf("序列下标越界：%d（总数 %d）", seriesIdx, len(b.realPresent))
	}
	count := len(filled)
	if count == 0 {
		return nil
	}
	totalLen := b.times + b.pad
	if gridStart < 0 || gridStart+count > totalLen {
		return fmt.Errorf("连续段区间 [%d, %d) 超出面板长度 %d", gridStart, gridStart+count, totalLen)
	}
	if len(colValues) != len(b.columns) {
		return fmt.Errorf("列切片数量 %d 与面板列数 %d 不一致", len(colValues), len(b.columns))
	}
	b.usedRun = true
	for c := range b.columns {
		if c == b.filledColIdx {
			flags := make([]float64, count)
			for j := range flags {
				if filled[j] {
					flags[j] = 1
				}
			}
			b.panel.SetRun(c, seriesIdx, gridStart, flags)
			continue
		}
		if len(colValues[c]) != count {
			return fmt.Errorf("列 %s 的连续段长度 %d 与填充标记长度 %d 不一致", b.columns[c], len(colValues[c]), count)
		}
		b.panel.SetRun(c, seriesIdx, gridStart, colValues[c])
	}
	b.panel.MarkRun(seriesIdx, gridStart, filled)
	for j := 0; j < count; j++ {
		if filled[j] {
			continue
		}
		ti := gridStart + j - b.pad
		if ti >= 0 && ti < b.times {
			b.realPresent[seriesIdx][ti] = true
			b.periodHasReal[ti] = true
			if ti < b.firstReal[seriesIdx] {
				b.firstReal[seriesIdx] = ti
			}
			if ti > b.lastReal[seriesIdx] {
				b.lastReal[seriesIdx] = ti
			}
		}
	}
	return nil
}

// Build 完成缺期填充（当 FillGaps 为真且经由 AddRow 写入时）并返回面板与独立 RealPresent 掩码。
func (b *Builder) Build() *Built {
	emptyPeriods := 0
	for _, has := range b.periodHasReal {
		if !has {
			emptyPeriods++
		}
	}
	if b.fillGaps && b.usedSparse {
		b.fillInternalGaps()
	}
	return &Built{
		Panel:            b.panel,
		RealPresent:      b.realPresent,
		EmptyGridPeriods: emptyPeriods,
		Pad:              b.pad,
		Times:            b.times,
	}
}

func (b *Builder) fillInternalGaps() {
	numSeries := len(b.realPresent)
	numCols := len(b.columns)
	prevVals := make([]float64, numCols)

	for s := 0; s < numSeries; s++ {
		first, last := b.firstReal[s], b.lastReal[s]
		if first > last {
			continue
		}
		prevClose := math.NaN()
		for c := range prevVals {
			prevVals[c] = math.NaN()
		}
		for ti := first; ti <= last; ti++ {
			t := ti + b.pad
			if b.realPresent[s][ti] {
				for c := 0; c < numCols; c++ {
					if c == b.filledColIdx {
						continue
					}
					prevVals[c] = b.panel.Value(c, s, t)
				}
				switch {
				case b.closeColIdx >= 0:
					prevClose = prevVals[b.closeColIdx]
				case b.closeGrid != nil:
					prevClose = b.closeGrid[s][ti]
				}
				continue
			}

			// 内部缺失周期：严格对齐生产 seriesstore.fillRow 规则。
			// 只要数据集包含 close 列，FillPrevClose 严格取 prevClose（含 NaN 传播），不退回本列前值；
			// 即使 close 未被因子直接引用，也按 closeRule 同步推进 nextClose。
			nextClose := prevClose
			if b.hasCloseColumn && b.closeRule == FillZero {
				nextClose = 0
			}
			for c := 0; c < numCols; c++ {
				if c == b.filledColIdx {
					b.panel.Set(c, s, t, 1)
					continue
				}
				var val float64
				switch b.rules[c] {
				case FillZero:
					val = 0
				case FillPrevClose:
					if b.hasCloseColumn {
						val = prevClose
					} else {
						val = prevVals[c]
					}
				default:
					val = prevVals[c]
				}
				b.panel.Set(c, s, t, val)
				prevVals[c] = val
				if c == b.closeColIdx {
					nextClose = val
				}
			}
			prevClose = nextClose
			b.panel.MarkFilled(s, t)
		}
	}
}
