package sim

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

// MarketSettlementView 提供单个市场在某一时间步 tIdx 上按序列槽位 (0..S-1) O(1) 访问的连续结算与风控基础列切片。
// 所有非 nil 数值切片长度均等于 S；无真实行以 RealPresent[slot]==false 判定。
// 各列可选附带 *Present []bool 显式存在切片：当 *Present 非 nil 时优先按 Present[slot] 判定该列值是否存在（兼容零值数组+位图编码）；
// 当 *Present 为 nil 时按有限浮点数（!NaN && !±Inf）判定存在。
type MarketSettlementView struct {
	RealPresent      []bool
	Open             []float64
	OpenPresent      []bool
	High             []float64
	HighPresent      []bool
	Low              []float64
	LowPresent       []bool
	Close            []float64
	ClosePresent     []bool
	AdjFactor        []float64
	AdjFactorPresent []bool
	LimitPct         []float64
	LimitPctPresent  []bool
	Amount           []float64 // 主成交额列（股票为 "amount"，加密为 "quote_volume"）
	AmountPresent    []bool
	AmountAlt        []float64 // 备选成交额列（股票为 "quote_volume"，加密为 "amount"）
	AmountAltPresent []bool
	Funding          []float64 // 资金费率列（由 Options.FundingColumn 指定）
	FundingPresent   []bool
	// LotSize 可选按期每手股数列（"lot_size"），供动态手数扩展与诊断读取；
	// 标的级静态每手股数由 ColumnarSeriesSource.LotSizeOf(slot) 提供，调用方负责按需提取并注入 StockMarketConfig.LotSizes。
	LotSize        []float64
	LotSizePresent []bool
}

func settlementFiniteAt(vals []float64, pres []bool, slot int) (float64, bool) {
	if slot < 0 || slot >= len(vals) {
		return 0, false
	}
	if pres != nil {
		if slot >= len(pres) || !pres[slot] {
			return 0, false
		}
	}
	v := vals[slot]
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func settlementPositiveAt(vals []float64, pres []bool, slot int) (float64, bool) {
	v, ok := settlementFiniteAt(vals, pres, slot)
	if !ok || v <= 0 {
		return 0, false
	}
	return v, true
}

func settlementNonNegAt(vals []float64, pres []bool, slot int) (float64, bool) {
	v, ok := settlementFiniteAt(vals, pres, slot)
	if !ok || v < 0 {
		return 0, false
	}
	return v, true
}

// sameColumnarMarketSource 安全判断两个 ColumnarMarketSource 是否为同一底层实例，
// 对 *ColumnarTable 走零反射指针比较快路径，并对不可比较的自定义值类型实现（含接口字段内含切片/映射等动态不可比较值）
// 通过 reflect.Value.Comparable 安全返回 false（绝不触发接口 == panic）。
func sameColumnarMarketSource(a, b ColumnarMarketSource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ta, okA := a.(*ColumnarTable); okA {
		tb, okB := b.(*ColumnarTable)
		return okB && ta == tb
	}
	ra := reflect.ValueOf(a)
	rb := reflect.ValueOf(b)
	if ra.Type() != rb.Type() || !ra.Comparable() || !rb.Comparable() {
		return false
	}
	return a == b
}

// ColumnarSeriesSource 描述单张时间×序列连续列式表（主帧市场或附加来源共用）。
type ColumnarSeriesSource interface {
	NumSeries() int
	SeriesSubject(slot int) string
	SeriesTag(slot int) string
	LotSizeOf(slot int) int64
	NumBars() int
	FindBar(unixSec int64) (tIdx int, ok bool)
	BarTimeAt(tIdx int) time.Time
	RealPresentAt(tIdx int) []bool
	AmbiguousAt(tIdx int) map[string]string
	ColumnNames() []string
	ColumnIndex(name string) (colID int, ok bool)
	ColumnValuesAt(colID, tIdx int) []float64
	ColumnPresentAt(colID, tIdx int) []bool
	// BroadcastSubject 非空时表示数据源级默认单参考标的固定广播模式：
	// 优先级规则为 SourceBinding.Subject（显式绑定配置）优先，为空时回退读取 BroadcastSubject()（预留供 P3a-2 无缝接入）。
	BroadcastSubject() string
}

// ColumnarMarketSource 描述单个市场在一段回放区间内的列式行情、因子、年龄探针、附加来源与结算列视图。
type ColumnarMarketSource interface {
	ColumnarSeriesSource
	Ages() AgeProber
	SourceNames() []string
	Source(name string) (ColumnarSeriesSource, bool)
	SettlementAt(tIdx int, fundingColumn string) MarketSettlementView
	FailedAt(tIdx int) map[string]map[string]string
	ParamValuesAt(member, param string, tIdx int) []float64
}

// ColumnarBarSource 是零每步 map 分配的列式仿真数据源接口，直接将连续列数组喂给 engine.ColumnFrame 与槽位结算器。
type ColumnarBarSource interface {
	LoadColumnar(ctx context.Context, bars []period.PeriodBoundaries, nextParams engine.ParamSet) (map[string]ColumnarMarketSource, error)
	End() time.Time
	Applied(key int64) engine.ParamSet
	Rejected(key int64) []string
	Close(ctx context.Context) error
}

// ForkableColumnarSource 允许并发或多轮独立仿真克隆拥有独立年龄探针（Presence.passed）状态的轻量列式源副本。
type ForkableColumnarSource interface {
	ForkColumnar() ColumnarBarSource
}

// ColumnarSeriesKey 标识列式表中的一个序列槽位（LotSize 可选携带股票每手股数元数据）。
type ColumnarSeriesKey struct {
	Subject string
	Tag     string
	LotSize int64
}

// ColumnarColumn 描述时间优先连续存放 [t*S + s] 的单个数值列（可选附带显式存在位图 Present，nil 表示按有限浮点数判定存在）。
type ColumnarColumn struct {
	Name    string
	Values  []float64
	Present []bool
}

// ColumnarTableConfig 是构造纯内存零拷贝 ColumnarTable 的输入配置。
type ColumnarTableConfig struct {
	Market       string
	Times        []time.Time
	Series       []ColumnarSeriesKey
	RealPresent  []bool // [T*S]
	Columns      []ColumnarColumn
	Ages         AgeProber
	Sources      map[string]*ColumnarTable
	Broadcast    string
	TimeRemap    map[int64]int                          // 可选（供 L1b 未收盘来源变异测试映射时间戳）
	FailedByTime map[int64]map[string]map[string]string // 可选三态上游失败证据
	ParamsByTime map[int64]map[[2]string][]float64      // 可选动态参数槽位值
}

// ColumnarTable 是基于连续 [t*S + s] 切片的纯内存零拷贝列式表，同时实现 ColumnarSeriesSource 与 ColumnarMarketSource。
type ColumnarTable struct {
	market         string
	times          []time.Time
	timesUnix      []int64
	timesSortedAsc bool
	timeIndexMap   map[int64]int
	timeRemap      map[int64]int
	series         []ColumnarSeriesKey
	realPresent    []bool
	cols           []ColumnarColumn
	colNames       []string
	colByName      map[string]int
	ages           AgeProber
	sources        map[string]*ColumnarTable
	sourceNames    []string
	broadcast      string
	failedByTime   map[int64]map[string]map[string]string
	paramsByTime   map[int64]map[[2]string][]float64

	hasDupSubjects bool
	ambiguousByT   map[int]map[string]string

	openCol        int
	highCol        int
	lowCol         int
	closeCol       int
	adjCol         int
	limitCol       int
	amtPrimaryCol  int
	amtFallbackCol int
	lotSizeCol     int
}

// NewColumnarTable 从时间优先连续列数组构造零拷贝 ColumnarTable。
func NewColumnarTable(cfg ColumnarTableConfig) *ColumnarTable {
	numT := len(cfg.Times)
	numS := len(cfg.Series)
	timesUnix := make([]int64, numT)
	sortedAsc := true
	for i, tm := range cfg.Times {
		u := tm.UTC().Unix()
		timesUnix[i] = u
		if i > 0 && u <= timesUnix[i-1] {
			sortedAsc = false
		}
	}
	var timeMap map[int64]int
	if !sortedAsc && numT > 0 {
		timeMap = make(map[int64]int, numT)
		for i, u := range timesUnix {
			timeMap[u] = i
		}
	}

	colByName := make(map[string]int, len(cfg.Columns))
	colNames := make([]string, len(cfg.Columns))
	for i, c := range cfg.Columns {
		colByName[c.Name] = i
		colNames[i] = c.Name
	}
	lookupCol := func(name string) int {
		if idx, ok := colByName[name]; ok {
			return idx
		}
		return -1
	}

	primaryAmt, fallbackAmt := "quote_volume", "amount"
	if cfg.Market == dsl.MarketEquity {
		primaryAmt, fallbackAmt = "amount", "quote_volume"
	}

	var srcNames []string
	if len(cfg.Sources) > 0 {
		srcNames = make([]string, 0, len(cfg.Sources))
		for name := range cfg.Sources {
			srcNames = append(srcNames, name)
		}
		sort.Strings(srcNames)
	}

	// 检查是否存在同一 SubjectID 对应多条不同 SeriesTag 的情况（99.99% 数据集为 false，热路径零歧义扫描）。
	seenSubj := make(map[string]string, numS)
	hasDup := false
	for _, sk := range cfg.Series {
		if sk.Subject == "" {
			continue
		}
		if prevTag, exists := seenSubj[sk.Subject]; exists && prevTag != sk.Tag {
			hasDup = true
			break
		}
		seenSubj[sk.Subject] = sk.Tag
	}

	var ambByT map[int]map[string]string
	if hasDup && numT > 0 && len(cfg.RealPresent) >= numT*numS {
		tagAt := make(map[string]string, numS)
		for t := 0; t < numT; t++ {
			clear(tagAt)
			base := t * numS
			for s := 0; s < numS; s++ {
				if !cfg.RealPresent[base+s] {
					continue
				}
				sk := cfg.Series[s]
				if sk.Subject == "" {
					continue
				}
				if prevTag, exists := tagAt[sk.Subject]; exists && prevTag != sk.Tag {
					if ambByT == nil {
						ambByT = make(map[int]map[string]string)
					}
					if ambByT[t] == nil {
						ambByT[t] = make(map[string]string)
					}
					ambByT[t][sk.Subject] = fmt.Sprintf("标的 %s 在同一周期有多个序列（%s、%s）", sk.Subject, prevTag, sk.Tag)
					continue
				}
				tagAt[sk.Subject] = sk.Tag
			}
		}
	}

	return &ColumnarTable{
		market:         cfg.Market,
		times:          cfg.Times,
		timesUnix:      timesUnix,
		timesSortedAsc: sortedAsc,
		timeIndexMap:   timeMap,
		timeRemap:      cfg.TimeRemap,
		series:         cfg.Series,
		realPresent:    cfg.RealPresent,
		cols:           cfg.Columns,
		colNames:       colNames,
		colByName:      colByName,
		ages:           cfg.Ages,
		sources:        cfg.Sources,
		sourceNames:    srcNames,
		broadcast:      cfg.Broadcast,
		failedByTime:   cfg.FailedByTime,
		paramsByTime:   cfg.ParamsByTime,
		hasDupSubjects: hasDup,
		ambiguousByT:   ambByT,
		openCol:        lookupCol("open"),
		highCol:        lookupCol("high"),
		lowCol:         lookupCol("low"),
		closeCol:       lookupCol("close"),
		adjCol:         lookupCol("adj_factor"),
		limitCol:       lookupCol("limit_pct"),
		amtPrimaryCol:  lookupCol(primaryAmt),
		amtFallbackCol: lookupCol(fallbackAmt),
		lotSizeCol:     lookupCol("lot_size"),
	}
}

// CloneWithAges 返回共享只读列数组、仅替换 Ages 探针的浅拷贝副本。
func (t *ColumnarTable) CloneWithAges(ages AgeProber) *ColumnarTable {
	if t == nil {
		return nil
	}
	cp := *t
	cp.ages = ages
	return &cp
}

// CloneWithTimeRemap 返回共享只读列数组、仅覆盖时间戳重映射表与附加来源映射的浅拷贝（供测试变异钩子使用）。
func (t *ColumnarTable) CloneWithTimeRemap(remap map[int64]int, sources map[string]*ColumnarTable) *ColumnarTable {
	if t == nil {
		return nil
	}
	cp := *t
	if remap != nil {
		cp.timeRemap = remap
	}
	if sources != nil {
		cp.sources = sources
		names := make([]string, 0, len(sources))
		for k := range sources {
			names = append(names, k)
		}
		sort.Strings(names)
		cp.sourceNames = names
	}
	return &cp
}

// EstimateMetadataBytes 返回除共享底层数据集列数组外的轻量索引与 Presence 位图字节开销（供缓存池预算核算）。
func (t *ColumnarTable) EstimateMetadataBytes() int64 {
	if t == nil {
		return 0
	}
	total := int64(256 + len(t.times)*32 + len(t.series)*32 + len(t.cols)*48)
	if p, ok := t.ages.(*frame.Presence); ok && p != nil {
		total += p.EstimateBytes()
	}
	for _, src := range t.sources {
		total += src.EstimateMetadataBytes()
	}
	return total
}

func (t *ColumnarTable) NumSeries() int               { return len(t.series) }
func (t *ColumnarTable) SeriesSubject(s int) string   { return t.series[s].Subject }
func (t *ColumnarTable) SeriesTag(s int) string       { return t.series[s].Tag }
func (t *ColumnarTable) LotSizeOf(s int) int64        { return t.series[s].LotSize }
func (t *ColumnarTable) NumBars() int                 { return len(t.times) }
func (t *ColumnarTable) BarTimeAt(tIdx int) time.Time { return t.times[tIdx] }
func (t *ColumnarTable) Ages() AgeProber              { return t.ages }
func (t *ColumnarTable) BroadcastSubject() string     { return t.broadcast }
func (t *ColumnarTable) ColumnNames() []string        { return t.colNames }
func (t *ColumnarTable) SourceNames() []string        { return t.sourceNames }

func (t *ColumnarTable) FindBar(unixSec int64) (int, bool) {
	if t == nil || len(t.timesUnix) == 0 {
		return -1, false
	}
	if t.timeRemap != nil {
		if idx, ok := t.timeRemap[unixSec]; ok {
			return idx, true
		}
	}
	if t.timesSortedAsc {
		idx, ok := slices.BinarySearch(t.timesUnix, unixSec)
		return idx, ok
	}
	idx, ok := t.timeIndexMap[unixSec]
	return idx, ok
}

func (t *ColumnarTable) RealPresentAt(tIdx int) []bool {
	numS := len(t.series)
	base := tIdx * numS
	if base < 0 || base+numS > len(t.realPresent) {
		return nil
	}
	return t.realPresent[base : base+numS]
}

func (t *ColumnarTable) AmbiguousAt(tIdx int) map[string]string {
	if !t.hasDupSubjects || t.ambiguousByT == nil {
		return nil
	}
	return t.ambiguousByT[tIdx]
}

func (t *ColumnarTable) ColumnIndex(name string) (int, bool) {
	idx, ok := t.colByName[name]
	return idx, ok
}

func (t *ColumnarTable) ColumnValuesAt(colID, tIdx int) []float64 {
	if colID < 0 || colID >= len(t.cols) {
		return nil
	}
	vals := t.cols[colID].Values
	numS := len(t.series)
	base := tIdx * numS
	if base < 0 || base+numS > len(vals) {
		return nil
	}
	return vals[base : base+numS]
}

func (t *ColumnarTable) ColumnPresentAt(colID, tIdx int) []bool {
	if colID < 0 || colID >= len(t.cols) {
		return nil
	}
	pres := t.cols[colID].Present
	if len(pres) == 0 {
		return nil
	}
	numS := len(t.series)
	base := tIdx * numS
	if base < 0 || base+numS > len(pres) {
		return nil
	}
	return pres[base : base+numS]
}

func (t *ColumnarTable) Source(name string) (ColumnarSeriesSource, bool) {
	if t.sources == nil {
		return nil, false
	}
	src, ok := t.sources[name]
	if !ok || src == nil {
		return nil, false
	}
	return src, true
}

func (t *ColumnarTable) SettlementAt(tIdx int, fundingColumn string) MarketSettlementView {
	view := MarketSettlementView{
		RealPresent:      t.RealPresentAt(tIdx),
		Open:             t.ColumnValuesAt(t.openCol, tIdx),
		OpenPresent:      t.ColumnPresentAt(t.openCol, tIdx),
		High:             t.ColumnValuesAt(t.highCol, tIdx),
		HighPresent:      t.ColumnPresentAt(t.highCol, tIdx),
		Low:              t.ColumnValuesAt(t.lowCol, tIdx),
		LowPresent:       t.ColumnPresentAt(t.lowCol, tIdx),
		Close:            t.ColumnValuesAt(t.closeCol, tIdx),
		ClosePresent:     t.ColumnPresentAt(t.closeCol, tIdx),
		AdjFactor:        t.ColumnValuesAt(t.adjCol, tIdx),
		AdjFactorPresent: t.ColumnPresentAt(t.adjCol, tIdx),
		LimitPct:         t.ColumnValuesAt(t.limitCol, tIdx),
		LimitPctPresent:  t.ColumnPresentAt(t.limitCol, tIdx),
		Amount:           t.ColumnValuesAt(t.amtPrimaryCol, tIdx),
		AmountPresent:    t.ColumnPresentAt(t.amtPrimaryCol, tIdx),
		AmountAlt:        t.ColumnValuesAt(t.amtFallbackCol, tIdx),
		AmountAltPresent: t.ColumnPresentAt(t.amtFallbackCol, tIdx),
		LotSize:          t.ColumnValuesAt(t.lotSizeCol, tIdx),
		LotSizePresent:   t.ColumnPresentAt(t.lotSizeCol, tIdx),
	}
	if fundingColumn != "" {
		if fIdx, ok := t.colByName[fundingColumn]; ok {
			view.Funding = t.ColumnValuesAt(fIdx, tIdx)
			view.FundingPresent = t.ColumnPresentAt(fIdx, tIdx)
		}
	}
	return view
}

func (t *ColumnarTable) FailedAt(tIdx int) map[string]map[string]string {
	if len(t.failedByTime) == 0 || tIdx < 0 || tIdx >= len(t.timesUnix) {
		return nil
	}
	return t.failedByTime[t.timesUnix[tIdx]]
}

func (t *ColumnarTable) ParamValuesAt(member, param string, tIdx int) []float64 {
	if len(t.paramsByTime) == 0 || tIdx < 0 || tIdx >= len(t.timesUnix) {
		return nil
	}
	byParam := t.paramsByTime[t.timesUnix[tIdx]]
	if len(byParam) == 0 {
		return nil
	}
	return byParam[[2]string{member, param}]
}

// MemoryColumnarSource 是纯内存只读列式数据源实现（与 MemorySource 对偶，零 RangeRows 行映射）。
type MemoryColumnarSource struct {
	Markets       map[string]*ColumnarTable
	EndTime       time.Time
	AppliedByBar  map[int64]engine.ParamSet
	RejectedByBar map[int64][]string
}

func (m *MemoryColumnarSource) LoadColumnar(_ context.Context, _ []period.PeriodBoundaries, _ engine.ParamSet) (map[string]ColumnarMarketSource, error) {
	out := make(map[string]ColumnarMarketSource, len(m.Markets))
	for k, tbl := range m.Markets {
		if tbl != nil {
			out[k] = tbl
		}
	}
	return out, nil
}

// Fork 返回共享底层只读连续列数组、但为每个不同的 *frame.Presence 克隆独立 passed 集合的轻量副本。
func (m *MemoryColumnarSource) Fork() *MemoryColumnarSource {
	if m == nil {
		return nil
	}
	mkts := make(map[string]*ColumnarTable, len(m.Markets))
	forkedByPtr := make(map[*frame.Presence]*frame.Presence, len(m.Markets))
	for k, tbl := range m.Markets {
		if tbl == nil {
			continue
		}
		ages := tbl.Ages()
		if p, ok := ages.(*frame.Presence); ok && p != nil {
			cp, seen := forkedByPtr[p]
			if !seen {
				cp = p.Fork()
				forkedByPtr[p] = cp
			}
			ages = cp
		}
		mkts[k] = tbl.CloneWithAges(ages)
	}
	return &MemoryColumnarSource{
		Markets:       mkts,
		EndTime:       m.EndTime,
		AppliedByBar:  m.AppliedByBar,
		RejectedByBar: m.RejectedByBar,
	}
}

func (m *MemoryColumnarSource) ForkColumnar() ColumnarBarSource { return m.Fork() }
func (m *MemoryColumnarSource) End() time.Time                  { return m.EndTime }
func (m *MemoryColumnarSource) Applied(key int64) engine.ParamSet {
	if len(m.AppliedByBar) == 0 {
		return nil
	}
	return m.AppliedByBar[key]
}
func (m *MemoryColumnarSource) Rejected(key int64) []string {
	if len(m.RejectedByBar) == 0 {
		return nil
	}
	return m.RejectedByBar[key]
}
func (m *MemoryColumnarSource) Close(context.Context) error { return nil }

// EstimateMetadataBytes 返回该列式源自身元数据与年龄探针位图的堆字节估算值。
func (m *MemoryColumnarSource) EstimateMetadataBytes() int64 {
	if m == nil {
		return 0
	}
	total := int64(128)
	for _, tbl := range m.Markets {
		total += tbl.EstimateMetadataBytes()
	}
	if total < 4096 {
		return 4096
	}
	return total
}

// BuildColumnarTableFromRangeRows 将传统 RangeRows 转为纯列式 ColumnarTable（供单测对拍与夹具转换使用）。
func BuildColumnarTableFromRangeRows(market string, rows frame.RangeRows, ages AgeProber, sources map[string]frame.RangeRows) *ColumnarTable {
	unixSet := make(map[int64]time.Time, len(rows.Bars)+len(rows.Ambiguous))
	subjTagSet := make(map[ColumnarSeriesKey]struct{})
	colSet := make(map[string]struct{})
	paramKeySet := make(map[[2]string]struct{})
	hasExplicitNonFinite := make(map[string]bool)

	for u, bySubj := range rows.Bars {
		unixSet[u] = time.Unix(u, 0).UTC()
		for id, r := range bySubj {
			if id == "" {
				continue
			}
			if !r.DataTime.IsZero() {
				unixSet[u] = r.DataTime.UTC()
			}
			subjTagSet[ColumnarSeriesKey{Subject: id, Tag: r.SeriesTag}] = struct{}{}
			for c, v := range r.Values {
				colSet[c] = struct{}{}
				if math.IsNaN(v) || math.IsInf(v, 0) {
					hasExplicitNonFinite[c] = true
				}
			}
			for member, mp := range r.Params {
				for pname := range mp {
					paramKeySet[[2]string{member, pname}] = struct{}{}
				}
			}
		}
	}
	// 若存在 Ambiguous 标记但原 RangeRows 只保留了首条序列，补入一条冲突序列槽位以复现相同的歧义状态。
	for u, ambMap := range rows.Ambiguous {
		if _, ok := unixSet[u]; !ok {
			unixSet[u] = time.Unix(u, 0).UTC()
		}
		for id := range ambMap {
			baseTag := ""
			if r, ok := rows.Bars[u][id]; ok {
				baseTag = r.SeriesTag
			}
			subjTagSet[ColumnarSeriesKey{Subject: id, Tag: baseTag}] = struct{}{}
			subjTagSet[ColumnarSeriesKey{Subject: id, Tag: baseTag + "__amb"}] = struct{}{}
		}
	}

	unixList := make([]int64, 0, len(unixSet))
	for u := range unixSet {
		unixList = append(unixList, u)
	}
	slices.Sort(unixList)
	times := make([]time.Time, len(unixList))
	tIdxByUnix := make(map[int64]int, len(unixList))
	for i, u := range unixList {
		times[i] = unixSet[u]
		tIdxByUnix[u] = i
	}

	series := make([]ColumnarSeriesKey, 0, len(subjTagSet))
	for sk := range subjTagSet {
		series = append(series, sk)
	}
	sort.Slice(series, func(i, j int) bool {
		if series[i].Subject != series[j].Subject {
			return series[i].Subject < series[j].Subject
		}
		return series[i].Tag < series[j].Tag
	})
	slotByKey := make(map[ColumnarSeriesKey]int, len(series))
	for i, sk := range series {
		slotByKey[sk] = i
	}

	colNames := sortedSetKeysSim(colSet)
	numT, numS := len(times), len(series)
	realPresent := make([]bool, numT*numS)
	cols := make([]ColumnarColumn, len(colNames))
	colIdx := make(map[string]int, len(colNames))
	for i, cname := range colNames {
		colIdx[cname] = i
		vals := make([]float64, numT*numS)
		for k := range vals {
			vals[k] = math.NaN()
		}
		var pres []bool
		if hasExplicitNonFinite[cname] {
			pres = make([]bool, numT*numS)
		}
		cols[i] = ColumnarColumn{Name: cname, Values: vals, Present: pres}
	}

	var paramsByTime map[int64]map[[2]string][]float64
	if len(paramKeySet) > 0 {
		paramsByTime = make(map[int64]map[[2]string][]float64)
	}

	for u, bySubj := range rows.Bars {
		ti := tIdxByUnix[u]
		for id, r := range bySubj {
			if id == "" {
				continue
			}
			si := slotByKey[ColumnarSeriesKey{Subject: id, Tag: r.SeriesTag}]
			off := ti*numS + si
			realPresent[off] = true
			for cname, val := range r.Values {
				ci := colIdx[cname]
				cols[ci].Values[off] = val
				if cols[ci].Present != nil {
					cols[ci].Present[off] = true
				}
			}
			if len(r.Params) > 0 {
				if paramsByTime[u] == nil {
					paramsByTime[u] = make(map[[2]string][]float64, len(paramKeySet))
				}
				for member, mp := range r.Params {
					for pname, pval := range mp {
						pk := [2]string{member, pname}
						ps := paramsByTime[u][pk]
						if ps == nil {
							ps = make([]float64, numS)
							for k := range ps {
								ps[k] = math.NaN()
							}
							paramsByTime[u][pk] = ps
						}
						ps[si] = pval
					}
				}
			}
		}
	}

	var ambOverride map[int]map[string]string
	for u, ambMap := range rows.Ambiguous {
		ti := tIdxByUnix[u]
		for id, detail := range ambMap {
			baseTag := ""
			if r, ok := rows.Bars[u][id]; ok {
				baseTag = r.SeriesTag
			} else if si, ok := slotByKey[ColumnarSeriesKey{Subject: id, Tag: baseTag}]; ok {
				realPresent[ti*numS+si] = true
			}
			if si2, ok := slotByKey[ColumnarSeriesKey{Subject: id, Tag: baseTag + "__amb"}]; ok {
				realPresent[ti*numS+si2] = true
			}
			if ambOverride == nil {
				ambOverride = make(map[int]map[string]string)
			}
			if ambOverride[ti] == nil {
				ambOverride[ti] = make(map[string]string)
			}
			ambOverride[ti][id] = detail
		}
	}

	var srcTables map[string]*ColumnarTable
	if len(sources) > 0 {
		srcTables = make(map[string]*ColumnarTable, len(sources))
		for sname, srows := range sources {
			srcTables[sname] = BuildColumnarTableFromRangeRows(market, srows, nil, nil)
		}
	}

	tbl := NewColumnarTable(ColumnarTableConfig{
		Market:       market,
		Times:        times,
		Series:       series,
		RealPresent:  realPresent,
		Columns:      cols,
		Ages:         ages,
		Sources:      srcTables,
		ParamsByTime: paramsByTime,
	})
	if len(ambOverride) > 0 {
		tbl.hasDupSubjects = true
		tbl.ambiguousByT = ambOverride
	}
	return tbl
}

// NewMemoryColumnarSourceFromSegments 将 MemorySource 的 MarketSegment 映射完整转换为 MemoryColumnarSource。
func NewMemoryColumnarSourceFromSegments(segments map[string]MarketSegment, endTime time.Time) *MemoryColumnarSource {
	mkts := make(map[string]*ColumnarTable, len(segments))
	for mkt, seg := range segments {
		mkts[mkt] = BuildColumnarTableFromRangeRows(mkt, seg.Rows, seg.Ages, seg.Sources)
	}
	return &MemoryColumnarSource{
		Markets: mkts,
		EndTime: endTime,
	}
}

type columnarToBarSourceAdapter struct {
	src ColumnarBarSource
}

// NewBarSourceAdapter 将 ColumnarBarSource 包装为传统 BarSource（供配对策略 HasPairs 回退与新旧路径逐位对拍测试使用）。
func NewBarSourceAdapter(src ColumnarBarSource) BarSource {
	if src == nil {
		return nil
	}
	if fk, ok := src.(ForkableColumnarSource); ok {
		src = fk.ForkColumnar()
	}
	return &columnarToBarSourceAdapter{src: src}
}

func (a *columnarToBarSourceAdapter) End() time.Time                    { return a.src.End() }
func (a *columnarToBarSourceAdapter) Applied(key int64) engine.ParamSet { return a.src.Applied(key) }
func (a *columnarToBarSourceAdapter) Rejected(key int64) []string       { return a.src.Rejected(key) }
func (a *columnarToBarSourceAdapter) Close(ctx context.Context) error   { return a.src.Close(ctx) }

func (a *columnarToBarSourceAdapter) Load(ctx context.Context, bars []period.PeriodBoundaries, nextParams engine.ParamSet) (map[string]MarketSegment, error) {
	colMarkets, err := a.src.LoadColumnar(ctx, bars, nextParams)
	if err != nil {
		return nil, err
	}
	var wantUnix map[int64]struct{}
	if len(bars) > 0 {
		wantUnix = make(map[int64]struct{}, len(bars)*2)
		for _, b := range bars {
			wantUnix[b.StorageStart.Unix()] = struct{}{}
			if !b.PreviousStart.IsZero() {
				wantUnix[b.PreviousStart.Unix()] = struct{}{}
			}
		}
	}
	out := make(map[string]MarketSegment, len(colMarkets))
	for mkt, cm := range colMarkets {
		if cm == nil {
			continue
		}
		mainRows := materializeSeriesToRangeRows(cm, cm, wantUnix)
		var srcMap map[string]frame.RangeRows
		srcNames := cm.SourceNames()
		if len(srcNames) > 0 {
			srcMap = make(map[string]frame.RangeRows, len(srcNames))
			for _, sname := range srcNames {
				if ssrc, ok := cm.Source(sname); ok && ssrc != nil {
					srcMap[sname] = materializeSeriesToRangeRows(ssrc, nil, nil)
				}
			}
		}
		out[mkt] = MarketSegment{
			Rows:    mainRows,
			Ages:    cm.Ages(),
			Sources: srcMap,
		}
	}
	return out, nil
}

func materializeSeriesToRangeRows(ss ColumnarSeriesSource, mktSrc ColumnarMarketSource, filterUnix map[int64]struct{}) frame.RangeRows {
	numS := ss.NumSeries()
	colNames := ss.ColumnNames()
	colIDs := make([]int, len(colNames))
	for i, name := range colNames {
		id, _ := ss.ColumnIndex(name)
		colIDs[i] = id
	}

	rr := frame.RangeRows{
		Bars:      make(map[int64]map[string]frame.Row),
		Ambiguous: make(map[int64]map[string]string),
	}

	materializeAt := func(tIdx int, u int64) {
		realPres := ss.RealPresentAt(tIdx)
		if len(realPres) == 0 {
			return
		}
		if amb := ss.AmbiguousAt(tIdx); len(amb) > 0 {
			cpAmb := make(map[string]string, len(amb))
			for k, v := range amb {
				cpAmb[k] = v
			}
			rr.Ambiguous[u] = cpAmb
		}
		colSlices := make([][]float64, len(colIDs))
		colPres := make([][]bool, len(colIDs))
		for i, cid := range colIDs {
			colSlices[i] = ss.ColumnValuesAt(cid, tIdx)
			colPres[i] = ss.ColumnPresentAt(cid, tIdx)
		}
		dataTime := ss.BarTimeAt(tIdx)
		var barMap map[string]frame.Row
		for slot := 0; slot < numS; slot++ {
			if !realPres[slot] {
				continue
			}
			subj := ss.SeriesSubject(slot)
			if subj == "" {
				continue
			}
			if barMap != nil {
				if _, exists := barMap[subj]; exists {
					continue
				}
			} else {
				barMap = make(map[string]frame.Row, numS)
			}
			vals := make(map[string]float64, len(colNames))
			for i, cname := range colNames {
				cs := colSlices[i]
				if slot >= len(cs) {
					continue
				}
				v := cs[slot]
				if cp := colPres[i]; cp != nil {
					if cp[slot] {
						vals[cname] = v
					}
				} else if !math.IsNaN(v) && !math.IsInf(v, 0) {
					vals[cname] = v
				}
			}
			var rowParams map[string]map[string]float64
			if tbl, ok := mktSrc.(*ColumnarTable); ok && tbl != nil && len(tbl.paramsByTime) > 0 {
				paramUnix := u
				if tIdx >= 0 && tIdx < len(tbl.timesUnix) {
					paramUnix = tbl.timesUnix[tIdx]
				}
				if pm := tbl.paramsByTime[paramUnix]; len(pm) > 0 {
					for pk, pslice := range pm {
						if slot < len(pslice) && !math.IsNaN(pslice[slot]) {
							if rowParams == nil {
								rowParams = make(map[string]map[string]float64)
							}
							if rowParams[pk[0]] == nil {
								rowParams[pk[0]] = make(map[string]float64)
							}
							rowParams[pk[0]][pk[1]] = pslice[slot]
						}
					}
				}
			}
			barMap[subj] = frame.Row{
				SubjectID: subj,
				SeriesTag: ss.SeriesTag(slot),
				DataTime:  dataTime,
				Values:    vals,
				Params:    rowParams,
			}
		}
		if len(barMap) > 0 {
			rr.Bars[u] = barMap
		}
	}

	if filterUnix != nil {
		for u := range filterUnix {
			if tIdx, ok := ss.FindBar(u); ok {
				materializeAt(tIdx, u)
			}
		}
		return rr
	}
	numB := ss.NumBars()
	for tIdx := 0; tIdx < numB; tIdx++ {
		u := ss.BarTimeAt(tIdx).UTC().Unix()
		materializeAt(tIdx, u)
	}
	return rr
}

func sortedSetKeysSim(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------- simFastRunner 的 ColumnarBarSource 零 map 直喂引擎与结算通路 ----------

func (r *simFastRunner) bindColumnarChunk(colMarkets map[string]ColumnarMarketSource) {
	r.onNewChunk()
	syms := r.session.Symbols
	for mi, m := range r.markets {
		cm := colMarkets[m.Market]
		if cm == nil {
			r.colBoundSrc[mi] = nil
			r.colSlotToSym[mi] = r.colSlotToSym[mi][:0]
			r.colSlotValid[mi] = r.colSlotValid[mi][:0]
			r.colSlotBookSlot[mi] = r.colSlotBookSlot[mi][:0]
			r.colHasDupSubj[mi] = false
			continue
		}
		if sameColumnarMarketSource(r.colBoundSrc[mi], cm) {
			continue
		}
		r.colBoundSrc[mi] = cm
		numS := cm.NumSeries()
		s2sym := growLimitSlice(r.colSlotToSym[mi][:0], numS)
		sValid := growLimitSlice(r.colSlotValid[mi][:0], numS)
		sBook := growLimitSlice(r.colSlotBookSlot[mi][:0], numS)
		clear(sBook)

		seen := make(map[uint32]string, numS)
		hasDup := false
		for slot := 0; slot < numS; slot++ {
			id := cm.SeriesSubject(slot)
			if id == "" {
				sValid[slot] = false
				continue
			}
			sym := syms.Intern(id)
			s2sym[slot] = sym
			sValid[slot] = true
			tag := cm.SeriesTag(slot)
			if prevTag, exists := seen[sym]; exists && prevTag != tag {
				hasDup = true
			} else {
				seen[sym] = tag
			}
		}
		r.colSlotToSym[mi] = s2sym
		r.colSlotValid[mi] = sValid
		r.colSlotBookSlot[mi] = sBook
		r.colHasDupSubj[mi] = hasDup

		mainIDs := growLimitSlice(r.colMainColIDs[mi][:0], len(r.mainCols))
		for k, cmRef := range r.mainCols {
			if cid, ok := cm.ColumnIndex(cmRef.name); ok {
				mainIDs[k] = cid
			} else {
				mainIDs[k] = -1
			}
		}
		r.colMainColIDs[mi] = mainIDs

		prevIDs := growLimitSlice(r.colPrevColIDs[mi][:0], len(r.prevCols))
		for k, pmRef := range r.prevCols {
			if cid, ok := cm.ColumnIndex(pmRef.name); ok {
				prevIDs[k] = cid
			} else {
				prevIDs[k] = -1
			}
		}
		r.colPrevColIDs[mi] = prevIDs
	}
}

func (r *simFastRunner) slotBookOf(mi, slot int, sym uint32) uint32 {
	cache := r.colSlotBookSlot[mi]
	if slot < len(cache) {
		if v := cache[slot]; v != 0 {
			return v - 1
		}
		bs := r.bookSlot(mi, sym)
		cache[slot] = bs + 1
		return bs
	}
	return r.bookSlot(mi, sym)
}

func (r *simFastRunner) nextSeenSymEpoch(numSyms int) uint32 {
	r.colSeenSymEpoch = growLimitSlice(r.colSeenSymEpoch, numSyms)
	r.colSeenCurEpoch++
	if r.colSeenCurEpoch == 0 {
		clear(r.colSeenSymEpoch)
		r.colSeenCurEpoch = 1
	}
	return r.colSeenCurEpoch
}

func (r *simFastRunner) nextPrevSlotEpoch(numSyms int) uint32 {
	r.colPrevSlotSym = growLimitSlice(r.colPrevSlotSym, numSyms)
	r.colPrevSlotEp = growLimitSlice(r.colPrevSlotEp, numSyms)
	r.colPrevCurEp++
	if r.colPrevCurEp == 0 {
		clear(r.colPrevSlotEp)
		r.colPrevCurEp = 1
	}
	return r.colPrevCurEp
}

// extractSettlementSlot 提取单个序列槽位在当期的全部结算列与 BTC 基准价格（支持可选显式 *Present 位图）。
func (r *simFastRunner) extractSettlementSlot(
	mi int,
	mktName string,
	slot int,
	sym uint32,
	settle MarketSettlementView,
	needOpen, needAdj, needLimit, needAmount, needFunding bool,
	hasBTCSym bool,
	btcSym uint32,
) {
	bs := r.slotBookOf(mi, slot, sym)
	if cp, ok := settlementPositiveAt(settle.Close, settle.ClosePresent, slot); ok {
		r.slotPrices = append(r.slotPrices, position.SlotEntry{Slot: bs, Value: cp})
		if hasBTCSym && sym == btcSym {
			if mktName == dsl.MarketSpot {
				r.btcSpotPrice = cp
			} else if mktName == dsl.MarketSwap {
				r.btcSwapPrice = cp
			}
		}
	}
	if needOpen {
		if op, ok := settlementPositiveAt(settle.Open, settle.OpenPresent, slot); ok {
			r.slotOpenPrices = append(r.slotOpenPrices, position.SlotEntry{Slot: bs, Value: op})
		}
	}
	if needAdj {
		if adj, ok := settlementPositiveAt(settle.AdjFactor, settle.AdjFactorPresent, slot); ok {
			r.slotAdj = append(r.slotAdj, position.SlotEntry{Slot: bs, Value: adj})
		}
	}
	if needLimit {
		if lp, ok := settlementPositiveAt(settle.LimitPct, settle.LimitPctPresent, slot); ok {
			r.slotLimitPcts = append(r.slotLimitPcts, position.SlotEntry{Slot: bs, Value: lp})
		}
	}
	if needAmount {
		amt, okAmt := settlementNonNegAt(settle.Amount, settle.AmountPresent, slot)
		if !okAmt {
			amt, okAmt = settlementNonNegAt(settle.AmountAlt, settle.AmountAltPresent, slot)
		}
		if okAmt {
			r.slotAmounts = append(r.slotAmounts, position.SlotEntry{Slot: bs, Value: amt})
		}
	}
	if needFunding {
		if rate, ok := settlementFiniteAt(settle.Funding, settle.FundingPresent, slot); ok {
			r.slotFunding = append(r.slotFunding, position.SlotEntry{Slot: bs, Value: rate})
		}
	}
}

// extractSettlementOnlyColumnar 在求值阶段因跳过原因（如历史年龄缺口、序列歧义、换仓时钟错误等）早退返回 SkippedDecision 前，
// 按当期真实 colMarkets 与已计算好的 tradableBits 提取完整结算槽位，确保跳过期仍以当根真实行情执行估值、资金费、除权、涨跌停前收更新及 next_open 挂单成交。
func (r *simFastRunner) extractSettlementOnlyColumnar(colMarkets map[string]ColumnarMarketSource) {
	if r.exec == nil {
		return
	}
	syms := r.session.Symbols
	numSyms := syms.Len()
	needOpen := r.opts.fillMode() == FillNextOpen
	needAdj := r.opts.HasAdjFactor
	needLimit := r.opts.HasLimitPct
	needAmount := r.opts.needsAmountsMap()
	fundingCol := r.opts.FundingColumn
	btcSym, hasBTCSym := syms.Lookup("BTC-USDT")

	for mi, m := range r.markets {
		if !r.colHasCurT[mi] {
			continue
		}
		cm := colMarkets[m.Market]
		if cm == nil {
			continue
		}
		tIdx := r.colCurTIdx[mi]
		settle := cm.SettlementAt(tIdx, fundingCol)
		realPres := settle.RealPresent
		s2sym := r.colSlotToSym[mi]
		sValid := r.colSlotValid[mi]
		nSlots := min(len(realPres), len(s2sym))
		if nSlots == 0 {
			continue
		}
		amb := cm.AmbiguousAt(tIdx)
		hasDup := r.colHasDupSubj[mi]
		var seenEp uint32
		if hasDup {
			seenEp = r.nextSeenSymEpoch(numSyms)
		}
		dynamicMkt := m.SubjectsAt != nil
		needFunding := fundingCol != "" && m.Market == dsl.MarketSwap

		for slot := 0; slot < nSlots; slot++ {
			if !realPres[slot] || !sValid[slot] {
				continue
			}
			s := s2sym[slot]
			if hasDup {
				if r.colSeenSymEpoch[s] == seenEp {
					continue
				}
				r.colSeenSymEpoch[s] = seenEp
			}
			if dynamicMkt && !colHasBit(r.tradableBits[mi], s) {
				continue
			}
			if len(amb) > 0 {
				if _, isAmb := amb[syms.ID(s)]; isAmb {
					continue
				}
			}
			r.extractSettlementSlot(mi, m.Market, slot, s, settle, needOpen, needAdj, needLimit, needAmount, needFunding, hasBTCSym, btcSym)
		}
	}
}

// evaluateAndExtractColumnar 直接从 ColumnarMarketSource 单遍装配 ColumnFrame、求值引擎并提取全部结算槽位切片（零 RangeRows / 零每期全市场 map）。
func (r *simFastRunner) evaluateAndExtractColumnar(
	ctx context.Context,
	colMarkets map[string]ColumnarMarketSource,
	bar period.PeriodBoundaries,
	state engine.State,
	extractSettle bool,
) (decision engine.Decision, cf *engine.ColumnFrame, err error) {
	syms := r.session.Symbols
	schema := r.session.Schema
	key := bar.StorageStart.Unix()
	numMkts := len(r.markets)
	numRules := len(r.program.Rules)

	// 入口立即清空全部结算槽位缓冲，杜绝任何早退路径残留上一根陈旧价格/资金费/复权/涨跌停数据。
	r.slotPrices = r.slotPrices[:0]
	r.slotOpenPrices = r.slotOpenPrices[:0]
	r.slotAdj = r.slotAdj[:0]
	r.slotLimitPcts = r.slotLimitPcts[:0]
	r.slotAmounts = r.slotAmounts[:0]
	r.slotFunding = r.slotFunding[:0]
	r.slotSuspended = r.slotSuspended[:0]
	r.btcSpotPrice = 0
	r.btcSwapPrice = 0

	skipWithSettle := func(reason, detail string) (engine.Decision, *engine.ColumnFrame, error) {
		if extractSettle && r.exec != nil {
			r.extractSettlementOnlyColumnar(colMarkets)
		}
		return SkippedDecision(state, reason, detail), nil, nil
	}

	// 1. 动态市场 SubjectsAt 单次拉取并登记可能首次出现的标的，同时定位各市场本根 tIdx
	for mi, m := range r.markets {
		if m.SubjectsAt != nil {
			subs := m.SubjectsAt(bar.BarEnd)
			r.barSubjects[mi] = subs
			for _, sub := range subs {
				if sub.SubjectID != "" {
					syms.Intern(sub.SubjectID)
				}
			}
		} else {
			r.barSubjects[mi] = m.Subjects
		}
		cm := colMarkets[m.Market]
		if cm != nil {
			tIdx, ok := cm.FindBar(key)
			r.colCurTIdx[mi] = tIdx
			r.colHasCurT[mi] = ok
		} else {
			r.colCurTIdx[mi] = -1
			r.colHasCurT[mi] = false
		}
	}
	for tgtKey := range state.Targets {
		id, _ := engine.SplitTargetKey(tgtKey)
		syms.Intern(id)
	}
	for _, rs := range state.Rules {
		for _, id := range rs.Held {
			syms.Intern(id)
		}
	}

	r.tagCacheNames = r.tagCacheNames[:0]
	var tagRawMembers [][]string
	fetchTag := func(tag string) (int, error) {
		for i, name := range r.tagCacheNames {
			if name == tag {
				return i, nil
			}
		}
		if r.members == nil {
			return -1, errors.New("策略引用了标签 " + tag + "，但没有标签查询能力")
		}
		ids, err := r.members(ctx, bar.BarEnd, tag)
		if err != nil {
			return -1, fmt.Errorf("读取标签 %s 的成员：%w", tag, err)
		}
		for _, id := range ids {
			if id != "" {
				syms.Intern(id)
			}
		}
		idx := len(r.tagCacheNames)
		r.tagCacheNames = append(r.tagCacheNames, tag)
		tagRawMembers = append(tagRawMembers, ids)
		return idx, nil
	}
	collectUnivTags := func(ru fastRuleUniverse) error {
		for _, tag := range ru.u.Tags {
			if _, err := fetchTag(tag); err != nil {
				return err
			}
		}
		for _, tag := range ru.u.ExcludeTags {
			if _, err := fetchTag(tag); err != nil {
				return err
			}
		}
		return nil
	}
	if r.usesDefaultUniv {
		if err := collectUnivTags(r.defaultUniv); err != nil {
			return engine.Decision{}, nil, err
		}
	}
	for i := range r.ruleUnivs {
		if r.ruleUnivs[i].overrides {
			if err := collectUnivTags(r.ruleUnivs[i]); err != nil {
				return engine.Decision{}, nil, err
			}
		}
	}

	numSyms := syms.Len()
	words := colBitWords(numSyms)

	// 2. 构建各市场 activeBits / suspBits / listedBits / tradableBits 与 univBits
	r.univBits = colEnsureBits(r.univBits, numSyms)

	markSelectUnivFromCol := func(mi int) {
		if !r.colHasCurT[mi] {
			return
		}
		cm := colMarkets[r.markets[mi].Market]
		realPres := cm.RealPresentAt(r.colCurTIdx[mi])
		s2sym := r.colSlotToSym[mi]
		sValid := r.colSlotValid[mi]
		act := r.activeBits[mi]
		n := min(len(realPres), len(s2sym))
		for slot := 0; slot < n; slot++ {
			if realPres[slot] && sValid[slot] {
				s := s2sym[slot]
				if colHasBit(act, s) {
					colSetBit(r.univBits, s)
				}
			}
		}
	}

	for mi, m := range r.markets {
		r.activeBits[mi] = colEnsureBits(r.activeBits[mi], numSyms)
		r.suspBits[mi] = colEnsureBits(r.suspBits[mi], numSyms)
		r.listedBits[mi] = colEnsureBits(r.listedBits[mi], numSyms)
		r.tradableBits[mi] = colEnsureBits(r.tradableBits[mi], numSyms)
		r.hasSuspMkt[mi] = false

		isSelectMkt := r.resolved.Market.Select == dsl.MarketBoth || r.resolved.Market.Select == m.Market
		if m.SubjectsAt == nil && r.staticAllActive[mi] {
			copy(r.activeBits[mi], r.staticActive[mi])
			copy(r.listedBits[mi], r.staticActive[mi])
			copy(r.tradableBits[mi], r.staticActive[mi])
			if isSelectMkt {
				markSelectUnivFromCol(mi)
			}
			continue
		}

		for _, sub := range r.barSubjects[mi] {
			if sub.SubjectID == "" {
				continue
			}
			s, ok := syms.Lookup(sub.SubjectID)
			if !ok {
				continue
			}
			if sub.Suspended {
				if extractSettle && r.exec != nil && m.SubjectsAt != nil {
					r.slotSuspended = append(r.slotSuspended, r.bookSlot(mi, s))
				}
				if !r.session.IsTargetHeld(state, m.Market, s) {
					continue
				}
				colSetBit(r.activeBits[mi], s)
				colSetBit(r.suspBits[mi], s)
				colSetBit(r.listedBits[mi], s)
				colSetBit(r.univBits, s)
				r.hasSuspMkt[mi] = true
				continue
			}
			if sub.Active {
				colSetBit(r.activeBits[mi], s)
				colSetBit(r.listedBits[mi], s)
				colSetBit(r.tradableBits[mi], s)
			}
		}
		if isSelectMkt {
			markSelectUnivFromCol(mi)
		}
	}

	// 3. 构造标签位图与各规则 ruleExpBits / involvedBits
	if cap(r.tagCacheBits) < len(r.tagCacheNames) {
		r.tagCacheBits = make([][]uint64, len(r.tagCacheNames))
	} else {
		r.tagCacheBits = r.tagCacheBits[:len(r.tagCacheNames)]
	}
	for ti, ids := range tagRawMembers {
		tb := colEnsureBits(r.tagCacheBits[ti], numSyms)
		for _, id := range ids {
			if s, ok := syms.Lookup(id); ok && colHasBit(r.univBits, s) {
				colSetBit(tb, s)
			}
		}
		r.tagCacheBits[ti] = tb
	}
	tagBitIndex := func(tag string) int {
		for i, name := range r.tagCacheNames {
			if name == tag {
				return i
			}
		}
		return -1
	}
	computeRuleExpBits := func(ru fastRuleUniverse, dst []uint64) []uint64 {
		dst = colEnsureBits(dst, numSyms)
		if !ru.hasWhite && !ru.hasExcl {
			copy(dst, r.univBits)
			return dst
		}
		if ru.hasWhite {
			r.tagWhiteBits = colEnsureBits(r.tagWhiteBits, numSyms)
			for _, tag := range ru.u.Tags {
				if ti := tagBitIndex(tag); ti >= 0 {
					tb := r.tagCacheBits[ti]
					for w := 0; w < words; w++ {
						r.tagWhiteBits[w] |= tb[w]
					}
				}
			}
			for _, s := range ru.incSyms {
				colSetBit(r.tagWhiteBits, s)
			}
			for w := 0; w < words; w++ {
				dst[w] = r.univBits[w] & r.tagWhiteBits[w]
			}
		} else {
			copy(dst, r.univBits)
		}
		if ru.hasExcl {
			r.tagExclBits = colEnsureBits(r.tagExclBits, numSyms)
			for _, tag := range ru.u.ExcludeTags {
				if ti := tagBitIndex(tag); ti >= 0 {
					tb := r.tagCacheBits[ti]
					for w := 0; w < words; w++ {
						r.tagExclBits[w] |= tb[w]
					}
				}
			}
			for _, s := range ru.excSyms {
				colSetBit(r.tagExclBits, s)
			}
			for w := 0; w < words; w++ {
				dst[w] &^= r.tagExclBits[w]
			}
		}
		return dst
	}

	r.involvedBits = colEnsureBits(r.involvedBits, numSyms)
	defaultComputed := false
	for i := 0; i < numRules; i++ {
		if r.ruleUnivs[i].overrides {
			r.ruleExpBits[i] = computeRuleExpBits(r.ruleUnivs[i], r.ruleExpBits[i])
		} else {
			if !defaultComputed {
				r.defaultExpBit = computeRuleExpBits(r.defaultUniv, r.defaultExpBit)
				defaultComputed = true
			}
			r.ruleExpBits[i] = colEnsureBits(r.ruleExpBits[i], numSyms)
			copy(r.ruleExpBits[i], r.defaultExpBit)
		}
		eb := r.ruleExpBits[i]
		for w := 0; w < words; w++ {
			r.involvedBits[w] |= eb[w]
		}
	}

	// 4. 当期歧义检查
	hasAnyCurAmb := false
	for mi, m := range r.markets {
		if r.colHasCurT[mi] && len(colMarkets[m.Market].AmbiguousAt(r.colCurTIdx[mi])) > 0 {
			hasAnyCurAmb = true
			break
		}
	}
	if hasAnyCurAmb {
		r.involvedSyms = colAppendBits(r.involvedSyms, r.involvedBits)
		syms.SortByID(r.involvedSyms)
		for mi, m := range r.markets {
			if !r.colHasCurT[mi] {
				continue
			}
			amb := colMarkets[m.Market].AmbiguousAt(r.colCurTIdx[mi])
			if len(amb) == 0 {
				continue
			}
			for _, s := range r.involvedSyms {
				if detail, ok := amb[syms.ID(s)]; ok {
					return skipWithSettle(frame.SkipAmbiguousSeries, marketDetail(m.Market, r.manyMarkets, detail))
				}
			}
		}
	}

	// 5. 年龄探针与规则级年龄剔除
	var agedOutReasons []map[uint32]string
	for i := 0; i < numRules; i++ {
		r.ruleAgedBits[i] = colEnsureBits(r.ruleAgedBits[i], numSyms)
	}
	if len(r.ageLevels) > 0 {
		r.involvedSyms = colAppendBits(r.involvedSyms, r.involvedBits)
		syms.SortByID(r.involvedSyms)
		for li, n := range r.ageLevels {
			for mi, m := range r.markets {
				cm := colMarkets[m.Market]
				var ages AgeProber
				if cm != nil {
					ages = cm.Ages()
				}
				if ages == nil {
					return skipWithSettle(frame.SkipConfigError, "缺少年龄探针")
				}
				r.agePassedBits[li][mi] = colEnsureBits(r.agePassedBits[li][mi], numSyms)
				r.ageJudged[li][mi] = true
				r.inMarketSyms = r.inMarketSyms[:0]
				for _, s := range r.involvedSyms {
					if colHasBit(r.listedBits[mi], s) {
						r.inMarketSyms = append(r.inMarketSyms, s)
					}
				}
				if p, ok := ages.(*frame.Presence); ok {
					if r.ageSyncPending[li][mi] {
						r.ageKnownBits[li][mi] = colEnsureBits(r.ageKnownBits[li][mi], numSyms)
						p.SeedKnownPassed(n, syms, r.ageKnownBits[li][mi])
						r.ageSyncPending[li][mi] = false
					} else {
						r.ageKnownBits[li][mi] = colGrowBits(r.ageKnownBits[li][mi], numSyms)
					}
					if err := p.ProbeSyms(n, bar, syms, r.inMarketSyms, r.ageKnownBits[li][mi], r.agePassedBits[li][mi]); err != nil {
						var skip *frame.SkipError
						if errors.As(err, &skip) {
							return skipWithSettle(skip.Reason, skip.Detail)
						}
						return engine.Decision{}, nil, err
					}
				} else {
					ids := make([]string, len(r.inMarketSyms))
					for k, s := range r.inMarketSyms {
						ids[k] = syms.ID(s)
					}
					got, err := ages.Probe(n, bar)(ctx, ids)
					if err != nil {
						var skip *frame.SkipError
						if errors.As(err, &skip) {
							return skipWithSettle(skip.Reason, skip.Detail)
						}
						return engine.Decision{}, nil, err
					}
					for id := range got {
						if s, ok := syms.Lookup(id); ok {
							colSetBit(r.agePassedBits[li][mi], s)
						}
					}
				}
			}
		}

		for i := 0; i < numRules; i++ {
			ra := r.ruleAges[i]
			if ra.minLevelIdx < 0 && ra.maxLevelIdx < 0 {
				continue
			}
			allListedJudged := numMkts > 0
			if ra.allMarkets && allListedJudged {
				for mi := 0; mi < numMkts; mi++ {
					if ra.minLevelIdx >= 0 && !r.ageJudged[ra.minLevelIdx][mi] {
						allListedJudged = false
						break
					}
					if ra.maxLevelIdx >= 0 && !r.ageJudged[ra.maxLevelIdx][mi] {
						allListedJudged = false
						break
					}
				}
			}
			passAny := func(li int, s uint32) bool {
				if li < 0 || ra.scopeMktIdx == -2 {
					return false
				}
				if ra.scopeMktIdx >= 0 {
					return colHasBit(r.agePassedBits[li][ra.scopeMktIdx], s)
				}
				for mi := 0; mi < numMkts; mi++ {
					if colHasBit(r.agePassedBits[li][mi], s) {
						return true
					}
				}
				return false
			}
			passAll := func(li int, s uint32) bool {
				if li < 0 || numMkts == 0 {
					return false
				}
				for mi := 0; mi < numMkts; mi++ {
					if !colHasBit(r.agePassedBits[li][mi], s) {
						return false
					}
				}
				return true
			}
			listedEverywhere := func(s uint32) bool {
				if !allListedJudged {
					return false
				}
				for mi := 0; mi < numMkts; mi++ {
					if !colHasBit(r.listedBits[mi], s) {
						return false
					}
				}
				return true
			}
			unknownMax := func(s uint32) bool {
				if ra.maxLevelIdx < 0 || ra.scopeMktIdx == -2 {
					return false
				}
				if ra.scopeMktIdx >= 0 {
					return colHasBit(r.listedBits[ra.scopeMktIdx], s) && !r.ageJudged[ra.maxLevelIdx][ra.scopeMktIdx]
				}
				for mi := 0; mi < numMkts; mi++ {
					if colHasBit(r.listedBits[mi], s) && !r.ageJudged[ra.maxLevelIdx][mi] {
						return true
					}
				}
				return false
			}

			var reasons map[uint32]string
			eb := r.ruleExpBits[i]
			ab := r.ruleAgedBits[i]
			for w, mask := range eb {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					s := uint32((w << 6) + bit)
					mask &= mask - 1
					if ra.allMarkets {
						switch {
						case !listedEverywhere(s):
							colSetBit(ab, s)
							if reasons == nil {
								reasons = make(map[uint32]string)
							}
							reasons[s] = engine.ReasonAgeMarkets
						case ra.maxLevelIdx >= 0 && passAll(ra.maxLevelIdx, s):
							colSetBit(ab, s)
							if reasons == nil {
								reasons = make(map[uint32]string)
							}
							reasons[s] = engine.ReasonAgedOutMax
						case ra.minLevelIdx >= 0 && !passAll(ra.minLevelIdx, s):
							colSetBit(ab, s)
						}
						continue
					}
					switch {
					case ra.maxLevelIdx >= 0 && (passAny(ra.maxLevelIdx, s) || unknownMax(s)):
						colSetBit(ab, s)
						if reasons == nil {
							reasons = make(map[uint32]string)
						}
						reasons[s] = engine.ReasonAgedOutMax
					case ra.minLevelIdx >= 0 && !passAny(ra.minLevelIdx, s):
						colSetBit(ab, s)
					}
				}
			}
			if len(reasons) > 0 {
				if agedOutReasons == nil {
					agedOutReasons = make([]map[uint32]string, numRules)
				}
				agedOutReasons[i] = reasons
			}
		}
	}

	// 6. 上一根歧义检查
	if r.program.UsesPreviousBar && !bar.PreviousStart.IsZero() {
		prevKey := bar.PreviousStart.Unix()
		hasPrevAmb := false
		for _, m := range r.markets {
			cm := colMarkets[m.Market]
			if cm == nil {
				continue
			}
			if pIdx, ok := cm.FindBar(prevKey); ok && len(cm.AmbiguousAt(pIdx)) > 0 {
				hasPrevAmb = true
				break
			}
		}
		if hasPrevAmb {
			r.involvedSyms = colAppendBits(r.involvedSyms, r.involvedBits)
			syms.SortByID(r.involvedSyms)
			for _, m := range r.markets {
				cm := colMarkets[m.Market]
				if cm == nil {
					continue
				}
				pIdx, ok := cm.FindBar(prevKey)
				if !ok {
					continue
				}
				amb := cm.AmbiguousAt(pIdx)
				if len(amb) == 0 {
					continue
				}
				for _, s := range r.involvedSyms {
					if detail, has := amb[syms.ID(s)]; has {
						return skipWithSettle(frame.SkipAmbiguousSeries, "上一根："+marketDetail(m.Market, r.manyMarkets, detail))
					}
				}
			}
		}
	}

	// 7. 换仓时钟
	var holdings map[string]engine.HoldingClock
	if r.hasHoldingClock {
		var herr error
		holdings, herr = period.HoldingClocks(r.resolved.Calendar, r.resolved.Bar, r.program.Strategy, bar)
		if herr != nil {
			return skipWithSettle(frame.SkipConfigError, herr.Error())
		}
	}

	// 8. 准备 ColumnFrame 并单遍从连续列切片填充主帧、上一根、参数、三态失败码与全量结算槽位
	cf = r.session.PrepareColumnFrame(bar.BarEnd, bar.BarIndex, holdings)
	numParams := len(schema.ParamRefs)
	btcSym, hasBTCSym := syms.Lookup("BTC-USDT")

	var prevBar period.PeriodBoundaries
	hasPrevBar := false
	if r.program.UsesPreviousBar && !bar.PreviousStart.IsZero() {
		if pb, perr := period.FromStorageStart(r.resolved.Calendar, r.resolved.Bar, bar.PreviousStart); perr == nil {
			prevBar, hasPrevBar = pb, true
		}
	}

	needOpen := extractSettle && r.opts.fillMode() == FillNextOpen
	needAdj := extractSettle && r.opts.HasAdjFactor
	needLimit := extractSettle && r.opts.HasLimitPct
	needAmount := extractSettle && r.opts.needsAmountsMap()
	fundingCol := r.opts.FundingColumn

	type boundColSlice struct {
		cIdx int32
		vals []float64
		pres []bool
	}
	var curSlices []boundColSlice
	var prevSlices []boundColSlice
	var paramSlices [][]float64

	for mi, m := range r.markets {
		mIdx := r.reqMktIdx[mi]
		var view *engine.MarketColumns
		if mIdx >= 0 && mIdx < len(cf.Markets) {
			view = &cf.Markets[mIdx]
		}
		cm := colMarkets[m.Market]

		// 先写入数据源自身的上游失败证据，再叠加停牌持仓 FailedSuspended（保证停牌冻结优先级覆盖其他失败码，与 MarkSuspended 契约一致）。
		if view != nil && cm != nil && r.colHasCurT[mi] {
			if failedMap := cm.FailedAt(r.colCurTIdx[mi]); len(failedMap) > 0 {
				for colName, subs := range failedMap {
					cIdx, ok := schema.ColByName[colName]
					if !ok {
						cIdx = -1
					}
					for id, reason := range subs {
						if s, ok := syms.Lookup(id); ok {
							view.SetFail(cIdx, s, cf.EncodeFail(reason))
						}
					}
				}
			}
		}
		if view != nil && r.hasSuspMkt[mi] {
			failCode := cf.EncodeFail(engine.FailedSuspended)
			sb := r.suspBits[mi]
			for w, mask := range sb {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					s := uint32((w << 6) + bit)
					mask &= mask - 1
					for _, cIdx := range r.suspColIdxs {
						view.SetFail(cIdx, s, failCode)
					}
				}
			}
		}

		if cm == nil {
			continue
		}

		if r.colHasCurT[mi] {
			tIdx := r.colCurTIdx[mi]
			realPres := cm.RealPresentAt(tIdx)
			amb := cm.AmbiguousAt(tIdx)
			s2sym := r.colSlotToSym[mi]
			sValid := r.colSlotValid[mi]
			hasDup := r.colHasDupSubj[mi]
			var seenEp uint32
			if hasDup {
				seenEp = r.nextSeenSymEpoch(numSyms)
			}

			if view != nil {
				curSlices = curSlices[:0]
				mainIDs := r.colMainColIDs[mi]
				for k, cmRef := range r.mainCols {
					cid := mainIDs[k]
					if cid < 0 {
						continue
					}
					if vals := cm.ColumnValuesAt(cid, tIdx); len(vals) > 0 {
						curSlices = append(curSlices, boundColSlice{
							cIdx: cmRef.cIdx,
							vals: vals,
							pres: cm.ColumnPresentAt(cid, tIdx),
						})
					}
				}
			}

			var (
				hasPrevData bool
				prevAllowed []uint64
				prevEp      uint32
			)
			if view != nil && r.program.UsesPreviousBar && !bar.PreviousStart.IsZero() {
				if prevTIdx, ok := cm.FindBar(bar.PreviousStart.Unix()); ok {
					prevReal := cm.RealPresentAt(prevTIdx)
					if len(prevReal) > 0 {
						hasPrevData = true
						prevEp = r.nextPrevSlotEpoch(numSyms)
						nPrev := min(len(prevReal), len(s2sym))
						for pSlot := 0; pSlot < nPrev; pSlot++ {
							if !prevReal[pSlot] || !sValid[pSlot] {
								continue
							}
							ps := s2sym[pSlot]
							if r.colPrevSlotEp[ps] == prevEp {
								continue
							}
							r.colPrevSlotEp[ps] = prevEp
							r.colPrevSlotSym[ps] = uint32(pSlot)
						}
						if m.SubjectsAt != nil && hasPrevBar {
							prevAllowed = colEnsureBits(r.prevAllowBits, numSyms)
							r.prevAllowBits = prevAllowed
							for _, sub := range m.SubjectsAt(prevBar.BarEnd) {
								if sub.Active && !sub.Suspended && sub.SubjectID != "" {
									if s, ok := syms.Lookup(sub.SubjectID); ok {
										colSetBit(prevAllowed, s)
									}
								}
							}
						}
						prevSlices = prevSlices[:0]
						prevIDs := r.colPrevColIDs[mi]
						for k, pmRef := range r.prevCols {
							cid := prevIDs[k]
							if cid < 0 {
								continue
							}
							if pvals := cm.ColumnValuesAt(cid, prevTIdx); len(pvals) > 0 {
								prevSlices = append(prevSlices, boundColSlice{
									cIdx: pmRef.cIdx,
									vals: pvals,
									pres: cm.ColumnPresentAt(cid, prevTIdx),
								})
							}
						}
					}
				}
			}

			if view != nil && numParams > 0 {
				if cap(paramSlices) < numParams {
					paramSlices = make([][]float64, numParams)
				} else {
					paramSlices = paramSlices[:numParams]
				}
				for pIdx, ref := range schema.ParamRefs {
					paramSlices[pIdx] = cm.ParamValuesAt(ref.Member, ref.Name, tIdx)
				}
			}

			var settle MarketSettlementView
			if extractSettle {
				settle = cm.SettlementAt(tIdx, fundingCol)
			}

			dynamicMkt := m.SubjectsAt != nil
			hasMinAge := r.manyMarkets && r.minAgeLvl >= 0 && r.ageJudged[r.minAgeLvl][mi]
			isSwapMkt := m.Market == dsl.MarketSwap
			needFunding := extractSettle && fundingCol != "" && isSwapMkt
			nSlots := min(len(realPres), len(s2sym))

			for slot := 0; slot < nSlots; slot++ {
				if !realPres[slot] || !sValid[slot] {
					continue
				}
				s := s2sym[slot]
				if hasDup {
					if r.colSeenSymEpoch[s] == seenEp {
						continue
					}
					r.colSeenSymEpoch[s] = seenEp
				}
				isTradable := !dynamicMkt || colHasBit(r.tradableBits[mi], s)

				if view != nil && isTradable && colHasBit(r.univBits, s) {
					if hasMinAge && colHasBit(r.listedBits[mi], s) && !colHasBit(r.agePassedBits[r.minAgeLvl][mi], s) {
						view.AgedOut[s>>6] |= 1 << (s & 63)
					}
					view.SetRowPresent(s)
					for _, cs := range curSlices {
						v := cs.vals[slot]
						if cs.pres != nil {
							if cs.pres[slot] {
								view.SetColValue(cs.cIdx, s, v)
							}
						} else if !math.IsNaN(v) && !math.IsInf(v, 0) {
							view.SetColValue(cs.cIdx, s, v)
						}
					}
					if hasPrevData && (prevAllowed == nil || colHasBit(prevAllowed, s)) && r.colPrevSlotEp[s] == prevEp {
						pSlot := int(r.colPrevSlotSym[s])
						for _, ps := range prevSlices {
							pv := ps.vals[pSlot]
							if ps.pres != nil {
								if ps.pres[pSlot] {
									view.SetPrevColValue(ps.cIdx, s, pv)
								}
							} else if !math.IsNaN(pv) && !math.IsInf(pv, 0) {
								view.SetPrevColValue(ps.cIdx, s, pv)
							}
						}
					}
					if numParams > 0 {
						for pIdx, ps := range paramSlices {
							if slot < len(ps) && !math.IsNaN(ps[slot]) {
								view.SetParam(int32(pIdx), s, ps[slot])
							}
						}
					}
				}

				if extractSettle && r.exec != nil && isTradable {
					if len(amb) > 0 {
						if _, isAmb := amb[syms.ID(s)]; isAmb {
							continue
						}
					}
					r.extractSettlementSlot(mi, m.Market, slot, s, settle, needOpen, needAdj, needLimit, needAmount, needFunding, hasBTCSym, btcSym)
				}
			}
		}

		// 9. 合并附加来源（按 as-of 时刻段内缓存，原生支持单参考标的固定广播 Subject）
		if view != nil && len(r.sources[mi]) > 0 {
			for si := range r.sources[mi] {
				sc := &r.sources[mi][si]
				if len(sc.cols) == 0 {
					continue
				}
				src, exists := cm.Source(sc.name)
				if !exists || src == nil {
					continue
				}
				srcBoundary, serr := sc.binding.Period(bar.BarEnd)
				if serr != nil {
					return engine.Decision{}, nil, serr
				}
				at := srcBoundary.StorageStart.Unix()
				if !sc.cacheValid || sc.cacheAt != at || sc.cacheSymLen != numSyms {
					numSrcCols := len(sc.cols)
					if cap(sc.colVals) < numSrcCols {
						sc.colVals = make([][]float64, numSrcCols)
						sc.colPres = make([][]uint64, numSrcCols)
					} else {
						sc.colVals = sc.colVals[:numSrcCols]
						sc.colPres = sc.colPres[:numSrcCols]
					}
					for k := 0; k < numSrcCols; k++ {
						if cap(sc.colVals[k]) < numSyms {
							sc.colVals[k] = make([]float64, numSyms)
						} else {
							sc.colVals[k] = sc.colVals[k][:numSyms]
							clear(sc.colVals[k])
						}
						sc.colPres[k] = colEnsureBits(sc.colPres[k], numSyms)
					}
					if srcTIdx, hasSrcT := src.FindBar(at); hasSrcT {
						srcReal := src.RealPresentAt(srcTIdx)
						srcAmb := src.AmbiguousAt(srcTIdx)
						bcast := sc.binding.Subject
						if bcast == "" {
							bcast = src.BroadcastSubject()
						}
						if bcast != "" {
							if _, isAmb := srcAmb[bcast]; !isAmb {
								nSrcS := min(src.NumSeries(), len(srcReal))
								for slot := 0; slot < nSrcS; slot++ {
									if !srcReal[slot] || src.SeriesSubject(slot) != bcast {
										continue
									}
									for k, cmRef := range sc.cols {
										cid, hasCol := src.ColumnIndex(cmRef.name)
										if !hasCol {
											continue
										}
										cvals := src.ColumnValuesAt(cid, srcTIdx)
										if slot >= len(cvals) {
											continue
										}
										v := cvals[slot]
										cpres := src.ColumnPresentAt(cid, srcTIdx)
										present := false
										if cpres != nil {
											present = cpres[slot]
										} else {
											present = !math.IsNaN(v) && !math.IsInf(v, 0)
										}
										if present {
											for s := 0; s < numSyms; s++ {
												sc.colVals[k][s] = v
											}
											for w := 0; w < words; w++ {
												sc.colPres[k][w] = ^uint64(0)
											}
										}
									}
									break
								}
							}
						} else if len(srcReal) > 0 {
							srcColVals := make([][]float64, numSrcCols)
							srcColPres := make([][]bool, numSrcCols)
							for k, cmRef := range sc.cols {
								if cid, hasCol := src.ColumnIndex(cmRef.name); hasCol {
									srcColVals[k] = src.ColumnValuesAt(cid, srcTIdx)
									srcColPres[k] = src.ColumnPresentAt(cid, srcTIdx)
								}
							}
							nSrcS := min(src.NumSeries(), len(srcReal))
							var seenSrc map[string]struct{}
							if len(srcAmb) > 0 {
								seenSrc = make(map[string]struct{}, nSrcS)
							}
							for slot := 0; slot < nSrcS; slot++ {
								if !srcReal[slot] {
									continue
								}
								id := src.SeriesSubject(slot)
								if id == "" {
									continue
								}
								if len(srcAmb) > 0 {
									if _, isAmb := srcAmb[id]; isAmb {
										continue
									}
									if _, dup := seenSrc[id]; dup {
										continue
									}
									seenSrc[id] = struct{}{}
								}
								s, ok := syms.Lookup(id)
								if !ok {
									continue
								}
								for k := range sc.cols {
									cvals := srcColVals[k]
									if slot >= len(cvals) {
										continue
									}
									v := cvals[slot]
									cpres := srcColPres[k]
									present := false
									if cpres != nil {
										present = cpres[slot]
									} else {
										present = !math.IsNaN(v) && !math.IsInf(v, 0)
									}
									if present {
										sc.colVals[k][s] = v
										colSetBit(sc.colPres[k], s)
									}
								}
							}
						}
					}
					sc.cacheValid = true
					sc.cacheAt = at
					sc.cacheSymLen = numSyms
				}
				for k, cmRef := range sc.cols {
					cIdx := cmRef.cIdx
					dstPres := view.ColPresent[cIdx]
					dstVals := view.ColValues[cIdx]
					srcPres := sc.colPres[k]
					srcVals := sc.colVals[k]
					rowPres := view.RowPresent
					for w := 0; w < words; w++ {
						mask := srcPres[w] & rowPres[w]
						if mask == 0 {
							continue
						}
						dstPres[w] |= mask
						for mask != 0 {
							bit := bits.TrailingZeros64(mask)
							s := (w << 6) + bit
							dstVals[s] = srcVals[s]
							mask &= mask - 1
						}
					}
				}
			}
		}
	}

	// 10. 填充 cf.Universe / cf.Expected / cf.AgedOut / cf.AgedOutReasons 并调用列式引擎求值
	cf.Universe = colAppendBits(cf.Universe, r.univBits)
	syms.SortByID(cf.Universe)
	for i := 0; i < numRules; i++ {
		cf.Expected[i] = colAppendBits(cf.Expected[i], r.ruleExpBits[i])
		syms.SortByID(cf.Expected[i])
		cf.AgedOut[i] = colAppendBits(cf.AgedOut[i], r.ruleAgedBits[i])
		if agedOutReasons != nil && agedOutReasons[i] != nil {
			cf.AgedOutReasons[i] = agedOutReasons[i]
		} else {
			cf.AgedOutReasons[i] = nil
		}
	}

	decision, err = engine.EvaluateColumns(r.program, cf, state, r.evalOpts)
	return decision, cf, err
}

func (r *simFastRunner) settleColumnar(bar period.PeriodBoundaries, decision engine.Decision, params engine.ParamSet, isLastBar, cloneMetricSlots bool) (SettleResult, error) {
	var preTargets []position.SlotTarget
	if r.opts.fillMode() == FillClose {
		syms := r.session.Symbols
		tbl := r.exec.posBook.SlotTable()
		r.slotTargets = r.slotTargets[:0]
		mktPosByName := func(market string) int {
			for mi, m := range r.markets {
				if m.Market == market {
					return mi
				}
			}
			return -1
		}
		for _, tgt := range decision.Targets {
			var slot uint32
			if s, ok := syms.Lookup(tgt.InstrumentID); ok {
				if mi := mktPosByName(tgt.Market); mi >= 0 {
					slot = r.bookSlot(mi, s)
				} else {
					slot = tbl.Intern(engine.TargetKey(tgt.InstrumentID, tgt.Market))
				}
			} else {
				slot = tbl.Intern(engine.TargetKey(tgt.InstrumentID, tgt.Market))
			}
			r.slotTargets = append(r.slotTargets, position.SlotTarget{
				Slot:   slot,
				Weight: tgt.Weight.Float64(),
				Hold:   tgt.Hold,
			})
		}
		preTargets = r.slotTargets
	}
	return r.exec.SettleSlots(SlotSettleInput{
		Bar:              bar,
		Decision:         decision,
		ClosePrices:      r.slotPrices,
		OpenPrices:       r.slotOpenPrices,
		AdjFactors:       r.slotAdj,
		LimitPcts:        r.slotLimitPcts,
		Amounts:          r.slotAmounts,
		Funding:          r.slotFunding,
		HasFunding:       r.opts.FundingColumn != "",
		SuspendedSlots:   r.slotSuspended,
		Targets:          preTargets,
		BTCSpotPrice:     r.btcSpotPrice,
		BTCSwapPrice:     r.btcSwapPrice,
		Params:           params,
		IsLastBar:        isLastBar,
		SessionCalendar:  r.isSessionCal,
		CloneMetricSlots: cloneMetricSlots,
	})
}
