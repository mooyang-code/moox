package sim

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

const (
	// RiskMetricsLimitation 说明风险调整指标与周期胜率/盈亏比的计算口径。
	RiskMetricsLimitation = "夏普与索提诺按无风险利率 0、逐期收益按全年 bar 数年化；胜率与盈亏比为逐期（bar）口径，非逐笔开平仓口径"
	// QualityMetricsLimitation 说明日频夏普、参考 Fitness 与毛/净 Margin 的计算口径。
	QualityMetricsLimitation = "日频夏普与日频波动按每日末权益重采样年化（加密按 UTC 日/365 天，股票按交易日/244 天；加密首尾非整日各计一日）；参考 Fitness 按线性年化日收益与平均总敞口换算为 BRAIN 口径，仅作参考、不作硬准入；毛/净 Margin 为单位总成交额盈亏（bps）"
	// AttributionLimitationPrefix 是分年/分季、多空分腿、事后 Beta 与低分位容量局限说明的固定前缀。
	AttributionLimitationPrefix = "分年/分季按自然年/自然季拆解，各段累计收益连乘等于整段累计收益；多空分腿按持仓方向拆解价差盈亏、手续费、滑点与资金费（永续反手按平旧/开新分摊）；"
	// ExactRebalanceLimitation 是没有设调仓阈值时的说明。
	ExactRebalanceLimitation = "每根都精确调到目标金额；实盘按调仓阈值调，长期持有的策略手续费会偏高"
)

// PeriodBreakdown 是一段自然年、自然季或近 2 年区间的稳定性绩效摘要，写入 metrics_json。
type PeriodBreakdown struct {
	Period           string    `json:"period"`
	StartBarEnd      time.Time `json:"start_bar_end,omitzero"`
	EndBarEnd        time.Time `json:"end_bar_end,omitzero"`
	Bars             int       `json:"bars"`
	OKBars           int       `json:"ok_bars"`
	TotalReturn      float64   `json:"total_return"`
	AnnualizedReturn *float64  `json:"annualized_return,omitempty"`
	MaxDrawdown      float64   `json:"max_drawdown"`
	DailySharpeRatio *float64  `json:"daily_sharpe_ratio,omitempty"`
	AverageTurnover  float64   `json:"average_turnover"`
	TotalTraded      float64   `json:"total_traded"`
	GrossMarginBps   *float64  `json:"gross_margin_bps,omitempty"`
	NetMarginBps     *float64  `json:"net_margin_bps,omitempty"`
}

// LegMetrics 是单侧（多头腿或空头腿）的累计盈亏拆解与平均敞口。
type LegMetrics struct {
	PricePnL        float64 `json:"price_pnl"`
	Fee             float64 `json:"fee"`
	Slippage        float64 `json:"slippage,omitempty"`
	Funding         float64 `json:"funding,omitempty"`
	NetPnL          float64 `json:"net_pnl"`
	AverageExposure float64 `json:"average_exposure"`
}

// LegAttribution 是多空分腿盈亏归因：满足 Long.NetPnL + Short.NetPnL == FinalEquity - InitialEquity。
type LegAttribution struct {
	Long  LegMetrics `json:"long"`
	Short LegMetrics `json:"short"`
}

// Metrics 是回放与仿真的绩效与局限性说明，写入 metrics_json。
type Metrics struct {
	Bars                      int            `json:"bars"`
	OKBars                    int            `json:"ok_bars"`
	SkippedBars               int            `json:"skipped_bars"`
	SkipReasons               map[string]int `json:"skip_reasons,omitempty"`
	InitialEquity             float64        `json:"initial_equity"`
	FinalEquity               float64        `json:"final_equity"`
	TotalReturn               float64        `json:"total_return"`
	AnnualizedReturn          *float64       `json:"annualized_return,omitempty"`
	MaxDrawdown               float64        `json:"max_drawdown"`
	AnnualizedVolatility      *float64       `json:"annualized_volatility,omitempty"`
	DailyAnnualizedVolatility *float64       `json:"daily_annualized_volatility,omitempty"`
	SharpeRatio               *float64       `json:"sharpe_ratio,omitempty"`
	DailySharpeRatio          *float64       `json:"daily_sharpe_ratio,omitempty"`
	SortinoRatio              *float64       `json:"sortino_ratio,omitempty"`
	CalmarRatio               *float64       `json:"calmar_ratio,omitempty"`
	// Fitness 按平均总敞口换算至 BRAIN 等价口径，仅作参考，不作硬准入。
	Fitness                 *float64  `json:"fitness,omitempty"`
	MaxDrawdownPeakAt       time.Time `json:"max_drawdown_peak_at,omitzero"`
	MaxDrawdownTroughAt     time.Time `json:"max_drawdown_trough_at,omitzero"`
	MaxDrawdownRecoveredAt  time.Time `json:"max_drawdown_recovered_at,omitzero"`
	MaxDrawdownBars         int       `json:"max_drawdown_bars,omitempty"`
	MaxDrawdownRecoveryBars *int      `json:"max_drawdown_recovery_bars,omitempty"`
	PositiveBars            int       `json:"positive_bars"`
	NegativeBars            int       `json:"negative_bars"`
	FlatBars                int       `json:"flat_bars"`
	BarWinRate              *float64  `json:"bar_win_rate,omitempty"`
	BarPayoffRatio          *float64  `json:"bar_payoff_ratio,omitempty"`
	AverageTurnover         float64   `json:"average_turnover"`
	AverageHoldings         float64   `json:"average_holdings"`
	// TotalTraded 是全回放累计总成交额（买卖名义金额绝对值之和），用于核算毛/净 Margin（bps）。
	TotalTraded float64 `json:"total_traded"`
	TotalFee    float64 `json:"total_fee"`
	// TotalSlippage 是全回放累计滑点成本（未计滑点时省略）。
	TotalSlippage float64 `json:"total_slippage,omitempty"`
	// TotalFunding 是资金费净收入（收入为正、支出为负），与持仓簿 Outcome.Funding 的符号相反；没有计资金费时省略。
	TotalFunding float64 `json:"total_funding,omitempty"`
	// GrossMarginBps 与 NetMarginBps 分别是单位总成交额的毛/净盈亏（bps）；零成交时省略。
	GrossMarginBps *float64 `json:"gross_margin_bps,omitempty"`
	NetMarginBps   *float64 `json:"net_margin_bps,omitempty"`
	// Yearly 与 Quarterly 分别是按自然年与自然季拆解的稳定性指标表；WorstYear 为累计收益最低的自然年；
	// RecentTwoYears 仅在回放实际跨度超过 2 年时给出，用于识别近期横盘老化（Alpha Decay）。
	Yearly         []PeriodBreakdown `json:"yearly,omitempty"`
	Quarterly      []PeriodBreakdown `json:"quarterly,omitempty"`
	WorstYear      *PeriodBreakdown  `json:"worst_year,omitempty"`
	RecentTwoYears *PeriodBreakdown  `json:"recent_two_years,omitempty"`
	// LegAttribution 是多头腿与空头腿的累计价差盈亏、手续费、滑点、资金费净收入、净盈亏与平均敞口。
	LegAttribution *LegAttribution `json:"leg_attribution,omitempty"`
	// ExPostBeta 是策略日收益对基准日收益的事后 OLS 回归 Beta（加密对 BTC-USDT，股票对全池复权等权；不足 30 个有效交易日或爆仓省略）。
	ExPostBeta          *float64 `json:"ex_post_beta,omitempty"`
	ExPostBetaBenchmark string   `json:"ex_post_beta_benchmark,omitempty"`
	ExPostBetaSamples   int      `json:"ex_post_beta_samples,omitempty"`
	// CapacityP10 是每期参与调仓标的按 1% 成交额限额折算资金容量的 10% 分位数（单位为标的计价币；无成交额列或无调仓时省略）。
	CapacityP10     *float64  `json:"capacity_p10,omitempty"`
	CapacitySamples int       `json:"capacity_samples,omitempty"`
	UnfilledBars    int       `json:"unfilled_bars"`
	Liquidations    int       `json:"liquidations"`
	FirstBarEnd     time.Time `json:"first_bar_end,omitzero"`
	LastBarEnd      time.Time `json:"last_bar_end,omitzero"`
	// BankruptAt 是权益首次不超过 0（模拟爆仓）的那一期的 bar_end；没有爆仓时省略。此后各期空仓。
	BankruptAt time.Time `json:"bankrupt_at,omitzero"`
	// CalendarVersion 是执行该回放时内嵌交易日历清单的 data_version（加密货币 7×24 日历为空）。
	CalendarVersion string `json:"calendar_version,omitempty"`
	// ProgramVersion 是执行该回放的程序版本号。
	ProgramVersion string            `json:"program_version,omitempty"`
	Factors        map[string]string `json:"factors,omitempty"`
	Limitations    []string          `json:"limitations"`
}

// BarContext 是单期市场行情上下文，用于计算事后 Beta（基准价格/复权因子）与低分位资金容量（成交额）。
type BarContext struct {
	ClosePrices map[string]float64
	AdjFactors  map[string]float64
	Amounts     map[string]float64
	// btcSpotPrice / btcSwapPrice 供加密统一高速引擎快路径直喂 BTC-USDT 基准价，跳过构造全量 ClosePrices map。
	btcSpotPrice float64
	btcSwapPrice float64
	// 槽位级基准与容量字段供股票/全场景列式快路径零 map 直喂。
	slotTable    *position.SlotTable
	closeSlots   []position.SlotEntry
	adjSlots     []position.SlotEntry
	capSample    float64
	hasCapSample bool
}

// PendingMetric 是单期结算后等待累计进 Accumulator 的指标样本（线上回放按段落盘后再累计）。
type PendingMetric struct {
	BarEnd       time.Time
	OK           bool
	Executed     bool
	SkipReason   string
	Outcome      position.Outcome
	Holdings     int
	ClosePrices  map[string]float64
	AdjFactors   map[string]float64
	Amounts      map[string]float64
	btcSpotPrice float64
	btcSwapPrice float64
	slotTable    *position.SlotTable
	closeSlots   []position.SlotEntry
	adjSlots     []position.SlotEntry
	capSample    float64
	hasCapSample bool
}

// Accumulator 逐期累计绩效。
type Accumulator struct {
	metrics           Metrics
	previousEquity    float64
	drawdown          perfmetrics.DrawdownTracker
	returns           perfmetrics.ReturnTracker
	daily             perfmetrics.DailySampler
	dailyEnabled      bool
	dailyPeriodsYr    float64
	dayKeyFn          func(time.Time) string
	fastUTCDayShift   time.Duration // 7×24 日历下的 UTC 日键快路径（barEnd.Add(-shift) 的自然日）
	fastUTCDayEnabled bool
	lastUTCDayNum     int64
	lastUTCDayKey     string
	hasLastUTCDay     bool
	grossExposureSum  float64
	longExposureSum   float64
	shortExposureSum  float64
	grossExposureBars int
	longPricePnL      float64
	shortPricePnL     float64
	longFee           float64
	shortFee          float64
	longSlippage      float64
	shortSlippage     float64
	longFunding       float64 // 资金费净收入（收入为正）
	shortFunding      float64 // 资金费净收入（收入为正）
	samples           []perfmetrics.PeriodSample
	benchmark         *benchmarkTracker
	capacitySamples   []float64
	bankruptFrozen    bool
	turnoverSum       float64
	turnoverBars      int
	holdingsSum       float64
	periodsPerYr      float64
	minBars           int
	// notes 是按 key 区分的局限说明，noteOrder 是它们首次出现的顺序；Finish 时接在固定的说明之后。
	notes     map[string]string
	noteOrder []string
}

// NewAccumulator 构造基础绩效累计器。
func NewAccumulator(initialEquity, periodsPerYear float64, minBars int) *Accumulator {
	return &Accumulator{
		metrics:        Metrics{InitialEquity: initialEquity, FinalEquity: initialEquity, SkipReasons: map[string]int{}},
		previousEquity: initialEquity,
		drawdown:       perfmetrics.NewDrawdownTracker(initialEquity),
		dayKeyFn:       func(t time.Time) string { return t.UTC().Format("2006-01-02") },
		periodsPerYr:   periodsPerYear,
		minBars:        minBars,
	}
}

// NewAccumulatorForBar 按日历、周期与是否含复权列构造指标累计器，并启用与该日历一致的日频重采样与事后 Beta 基准追踪。
func NewAccumulatorForBar(initialEquity float64, calendar, bar string, duration time.Duration, hasAdjFactor bool) *Accumulator {
	acc := NewAccumulator(initialEquity, PeriodsPerYear(calendar, bar, duration), MinAnnualizedBars(calendar, bar, duration))
	acc.dayKeyFn = PeriodDayKey(calendar, bar, duration)
	if !period.SessionCalendar(calendar) {
		acc.fastUTCDayEnabled = true
		if duration > 0 {
			acc.fastUTCDayShift = duration
		}
	}
	if dailyPerYr, dayKey := DailyConfig(calendar, bar, duration); dailyPerYr > 0 && dayKey != nil {
		acc.daily = perfmetrics.NewDailySampler(dayKey)
		acc.dailyEnabled = true
		acc.dailyPeriodsYr = dailyPerYr
		acc.benchmark = newBenchmarkTracker(calendar, hasAdjFactor)
	}
	return acc
}

// SetFactors 设置报告里的因子指纹映射。
func (a *Accumulator) SetFactors(factors map[string]string) { a.metrics.Factors = factors }

// SetLimitations 设置基础局限说明列表。
func (a *Accumulator) SetLimitations(notes []string) { a.metrics.Limitations = notes }

// DrawdownStats 返回截至当前期的回撤统计（供早停判断使用）。
func (a *Accumulator) DrawdownStats() perfmetrics.DrawdownStats { return a.drawdown.Stats() }

// DailyPoints 返回截至当前期的日末权益采样点（供 L3 等离线统计模块使用）。
func (a *Accumulator) DailyPoints() []perfmetrics.DailyKeyedPoint {
	if !a.dailyEnabled {
		return nil
	}
	return a.daily.KeyedPoints()
}

// PeriodDayKey 返回用于分年、分季与近 2 年切分的日期键函数（YYYY-MM-DD）：
// 优先与 DailyConfig 一致，周期大于 1 天时也仍给出规范的自然日键，避免周线/月线丢失分年分季统计。
func PeriodDayKey(calendar, bar string, duration time.Duration) func(time.Time) string {
	if _, dayKey := DailyConfig(calendar, bar, duration); dayKey != nil {
		return dayKey
	}
	if period.SessionCalendar(calendar) {
		loc := period.MarketLocation(calendar)
		return func(barEnd time.Time) string {
			return barEnd.In(loc).Format("2006-01-02")
		}
	}
	if duration > 0 {
		return func(barEnd time.Time) string {
			return barEnd.Add(-duration).UTC().Format("2006-01-02")
		}
	}
	return func(barEnd time.Time) string {
		return barEnd.UTC().Format("2006-01-02")
	}
}

// DailyConfig 返回日频重采样的年化交易/自然日数与 barEnd 到日期键的映射。
// 股票交易时段日历按市场当地交易日归组（244 天/年）；加密货币等 7×24 日历按 bar 开盘时刻所在的 UTC 自然日归组（365 天/年）；
// 周期大于 1 天（如 1w、1mo）无法向日频升采样，返回 0 省略日频指标。
func DailyConfig(calendar, bar string, duration time.Duration) (float64, func(time.Time) string) {
	if period.SessionCalendar(calendar) {
		if period.TradingDayBars(calendar, bar) <= 0 {
			return 0, nil
		}
		loc := period.MarketLocation(calendar)
		return float64(period.StockTradingDaysPerYear), func(barEnd time.Time) string {
			return barEnd.In(loc).Format("2006-01-02")
		}
	}
	if duration <= 0 || duration > 24*time.Hour {
		return 0, nil
	}
	return 365, func(barEnd time.Time) string {
		return barEnd.Add(-duration).UTC().Format("2006-01-02")
	}
}

// benchmarkTracker 追踪事后 Beta 所需的日频基准序列：股票按全池复权等权日收益，加密货币按 BTC-USDT 日收盘价。
type benchmarkTracker struct {
	equalWeight bool
	label       string
	// 加密：按日采样 BTC-USDT 收盘价，锁定首次观测到的市场键（spot 优先，否则 swap）避免跨市场混价。
	btcKey   string
	btcDaily perfmetrics.DailySampler
	// 股票：按日维护上一交易日与当交易日全池收盘价与复权因子，跨日时计算等权日收益。
	prevDay   string
	prevClose map[string]float64
	prevAdj   map[string]float64
	currDay   string
	currClose map[string]float64
	currAdj   map[string]float64
	ewReturns map[string]ewDailyReturn

	// 股票槽位级零 map 追踪缓冲
	slotTable       *position.SlotTable
	prevCloseSlot   []float64
	prevAdjSlot     []float64
	prevHasClose    []bool
	currCloseSlot   []float64
	currAdjSlot     []float64
	currMarkedEpoch []uint32
	currSlots       []uint32
	currSlotEpoch   uint32
	barAdjEpoch     []uint32
	barAdjSlot      []float64
	barEpoch        uint32
	usedSlotMode    bool
}

type ewDailyReturn struct {
	prevDay string
	ret     float64
}

func newBenchmarkTracker(calendar string, hasAdjFactor bool) *benchmarkTracker {
	if period.SessionCalendar(calendar) {
		label := "数据集全部标的等权（未复权）"
		if hasAdjFactor {
			label = "数据集全部标的等权（复权）"
		}
		return &benchmarkTracker{
			equalWeight: true,
			label:       label,
			currClose:   map[string]float64{},
			currAdj:     map[string]float64{},
			ewReturns:   map[string]ewDailyReturn{},
		}
	}
	return &benchmarkTracker{
		label: "BTC-USDT",
	}
}

func (b *benchmarkTracker) addBTC(dayKey string, barEnd time.Time, spotPrice, swapPrice float64) {
	if b == nil || b.equalWeight || dayKey == "" || (spotPrice <= 0 && swapPrice <= 0) {
		return
	}
	if b.btcKey == "" {
		if spotPrice > 0 {
			b.btcKey = "BTC-USDT|spot"
		} else if swapPrice > 0 {
			b.btcKey = "BTC-USDT|swap"
		}
	}
	switch b.btcKey {
	case "BTC-USDT|spot":
		if spotPrice > 0 {
			b.btcDaily.AddWithKey(dayKey, barEnd, spotPrice)
		}
	case "BTC-USDT|swap":
		if swapPrice > 0 {
			b.btcDaily.AddWithKey(dayKey, barEnd, swapPrice)
		}
	}
}

func (b *benchmarkTracker) add(dayKey string, barEnd time.Time, closePrices, adjFactors map[string]float64) {
	if b == nil || dayKey == "" || len(closePrices) == 0 {
		return
	}
	if !b.equalWeight {
		if b.btcKey == "" {
			if p := closePrices["BTC-USDT|spot"]; p > 0 {
				b.btcKey = "BTC-USDT|spot"
			} else if p := closePrices["BTC-USDT|swap"]; p > 0 {
				b.btcKey = "BTC-USDT|swap"
			}
		}
		if b.btcKey != "" {
			if p := closePrices[b.btcKey]; p > 0 {
				b.btcDaily.AddWithKey(dayKey, barEnd, p)
			}
		}
		return
	}
	if b.currDay != "" && dayKey != b.currDay {
		if ret, ok := computeEqualWeightReturn(b.prevClose, b.prevAdj, b.currClose, b.currAdj); ok && b.prevDay != "" {
			b.ewReturns[b.currDay] = ewDailyReturn{prevDay: b.prevDay, ret: ret}
		}
		b.prevDay, b.prevClose, b.prevAdj = b.currDay, b.currClose, b.currAdj
		b.currClose, b.currAdj = map[string]float64{}, map[string]float64{}
	}
	b.currDay = dayKey
	for key, p := range closePrices {
		if p <= 0 || math.IsNaN(p) || math.IsInf(p, 0) {
			continue
		}
		b.currClose[key] = p
		if adj := adjFactors[key]; adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
			b.currAdj[key] = adj
		} else {
			delete(b.currAdj, key)
		}
	}
}

func computeEqualWeightReturn(prevClose, prevAdj, currClose, currAdj map[string]float64) (float64, bool) {
	if len(prevClose) == 0 || len(currClose) == 0 {
		return 0, false
	}
	keys := make([]string, 0, len(currClose))
	for key := range currClose {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	sumRet := 0.0
	count := 0
	for _, key := range keys {
		currP := currClose[key]
		prevP, ok := prevClose[key]
		if !ok || prevP <= 0 || currP <= 0 {
			continue
		}
		r := currP/prevP - 1
		if pAdj, cAdj := prevAdj[key], currAdj[key]; pAdj > 0 && cAdj > 0 {
			r = float64(currP*cAdj)/float64(prevP*pAdj) - 1
		}
		if math.IsNaN(r) || math.IsInf(r, 0) {
			continue
		}
		sumRet += r
		count++
	}
	if count == 0 {
		return 0, false
	}
	return sumRet / float64(count), true
}

func (b *benchmarkTracker) ensureSlotCap(slot uint32) {
	need := int(slot) + 1
	if need <= len(b.prevCloseSlot) {
		return
	}
	b.prevCloseSlot = growLimitSlice(b.prevCloseSlot, need)
	b.prevAdjSlot = growLimitSlice(b.prevAdjSlot, need)
	b.prevHasClose = growLimitSlice(b.prevHasClose, need)
	b.currCloseSlot = growLimitSlice(b.currCloseSlot, need)
	b.currAdjSlot = growLimitSlice(b.currAdjSlot, need)
	b.currMarkedEpoch = growLimitSlice(b.currMarkedEpoch, need)
	b.barAdjEpoch = growLimitSlice(b.barAdjEpoch, need)
	b.barAdjSlot = growLimitSlice(b.barAdjSlot, need)
}

func (b *benchmarkTracker) computeEqualWeightReturnSlots() (float64, bool) {
	if b.slotTable == nil || len(b.currSlots) == 0 {
		return 0, false
	}
	slices.SortFunc(b.currSlots, func(a, c uint32) int {
		return cmp.Compare(b.slotTable.Key(a), b.slotTable.Key(c))
	})
	sumRet := 0.0
	count := 0
	for _, s := range b.currSlots {
		if int(s) >= len(b.prevHasClose) || !b.prevHasClose[s] {
			continue
		}
		prevP := b.prevCloseSlot[s]
		currP := b.currCloseSlot[s]
		if prevP <= 0 || currP <= 0 {
			continue
		}
		r := currP/prevP - 1
		if pAdj, cAdj := b.prevAdjSlot[s], b.currAdjSlot[s]; pAdj > 0 && cAdj > 0 {
			r = float64(currP*cAdj)/float64(prevP*pAdj) - 1
		}
		if math.IsNaN(r) || math.IsInf(r, 0) {
			continue
		}
		sumRet += r
		count++
	}
	if count == 0 {
		return 0, false
	}
	return sumRet / float64(count), true
}

func (b *benchmarkTracker) addSlots(dayKey string, barEnd time.Time, table *position.SlotTable, closePrices, adjFactors []position.SlotEntry) {
	if b == nil || dayKey == "" || len(closePrices) == 0 || table == nil {
		return
	}
	if !b.equalWeight {
		var spotP, swapP float64
		for _, e := range closePrices {
			if e.Value <= 0 || math.IsNaN(e.Value) || math.IsInf(e.Value, 0) {
				continue
			}
			k := table.Key(e.Slot)
			if k == "BTC-USDT|spot" {
				spotP = e.Value
			} else if k == "BTC-USDT|swap" {
				swapP = e.Value
			}
		}
		b.addBTC(dayKey, barEnd, spotP, swapP)
		return
	}
	b.usedSlotMode = true
	b.slotTable = table
	if b.currSlotEpoch == 0 {
		b.currSlotEpoch = 1
	}
	if b.currDay != "" && dayKey != b.currDay {
		if ret, ok := b.computeEqualWeightReturnSlots(); ok && b.prevDay != "" {
			b.ewReturns[b.currDay] = ewDailyReturn{prevDay: b.prevDay, ret: ret}
		}
		b.prevDay = b.currDay
		clear(b.prevHasClose)
		for _, s := range b.currSlots {
			b.prevHasClose[s] = true
			b.prevCloseSlot[s] = b.currCloseSlot[s]
			b.prevAdjSlot[s] = b.currAdjSlot[s]
		}
		b.currSlots = b.currSlots[:0]
		b.currSlotEpoch++
		if b.currSlotEpoch == 0 {
			clear(b.currMarkedEpoch)
			b.currSlotEpoch = 1
		}
	}
	b.currDay = dayKey
	b.barEpoch++
	if b.barEpoch == 0 {
		clear(b.barAdjEpoch)
		b.barEpoch = 1
	}
	for _, e := range adjFactors {
		if e.Value > 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			b.ensureSlotCap(e.Slot)
			b.barAdjEpoch[e.Slot] = b.barEpoch
			b.barAdjSlot[e.Slot] = e.Value
		}
	}
	for _, e := range closePrices {
		p := e.Value
		if p <= 0 || math.IsNaN(p) || math.IsInf(p, 0) {
			continue
		}
		s := e.Slot
		b.ensureSlotCap(s)
		if b.currMarkedEpoch[s] != b.currSlotEpoch {
			b.currMarkedEpoch[s] = b.currSlotEpoch
			b.currSlots = append(b.currSlots, s)
		}
		b.currCloseSlot[s] = p
		if b.barAdjEpoch[s] == b.barEpoch {
			b.currAdjSlot[s] = b.barAdjSlot[s]
		} else {
			b.currAdjSlot[s] = 0
		}
	}
}

// alignedReturns 将策略日末权益序列与基准日收益严格按相邻交易日区间 [prevDay, currDay] 内连接对齐（无副作用，可重复调用）。
func (b *benchmarkTracker) alignedReturns(strategyPoints []perfmetrics.DailyKeyedPoint) (stratRets, benchRets []float64) {
	if b == nil || len(strategyPoints) < 2 {
		return nil, nil
	}
	if !b.equalWeight {
		btcPts := b.btcDaily.KeyedPoints()
		if len(btcPts) < 2 {
			return nil, nil
		}
		btcByDay := make(map[string]float64, len(btcPts))
		for _, pt := range btcPts {
			btcByDay[pt.Day] = pt.Value
		}
		for i := 1; i < len(strategyPoints); i++ {
			prev, curr := strategyPoints[i-1], strategyPoints[i]
			if prev.Value <= 0 || math.IsNaN(curr.Value) || math.IsInf(curr.Value, 0) {
				continue
			}
			prevBtc, ok1 := btcByDay[prev.Day]
			currBtc, ok2 := btcByDay[curr.Day]
			if !ok1 || !ok2 || prevBtc <= 0 || currBtc <= 0 {
				continue
			}
			sr := curr.Value/prev.Value - 1
			br := currBtc/prevBtc - 1
			if math.IsNaN(sr) || math.IsInf(sr, 0) || math.IsNaN(br) || math.IsInf(br, 0) {
				continue
			}
			stratRets = append(stratRets, sr)
			benchRets = append(benchRets, br)
		}
		return stratRets, benchRets
	}

	var finalDay string
	var finalRet ewDailyReturn
	hasFinal := false
	if b.currDay != "" && b.prevDay != "" {
		var (
			ret float64
			ok  bool
		)
		if b.usedSlotMode {
			ret, ok = b.computeEqualWeightReturnSlots()
		} else {
			ret, ok = computeEqualWeightReturn(b.prevClose, b.prevAdj, b.currClose, b.currAdj)
		}
		if ok {
			finalDay = b.currDay
			finalRet = ewDailyReturn{prevDay: b.prevDay, ret: ret}
			hasFinal = true
		}
	}
	for i := 1; i < len(strategyPoints); i++ {
		prev, curr := strategyPoints[i-1], strategyPoints[i]
		if prev.Value <= 0 || math.IsNaN(curr.Value) || math.IsInf(curr.Value, 0) {
			continue
		}
		ew, ok := b.ewReturns[curr.Day]
		if !ok && hasFinal && curr.Day == finalDay {
			ew, ok = finalRet, true
		}
		if !ok || ew.prevDay != prev.Day {
			continue
		}
		sr := curr.Value/prev.Value - 1
		if math.IsNaN(sr) || math.IsInf(sr, 0) || math.IsNaN(ew.ret) || math.IsInf(ew.ret, 0) {
			continue
		}
		stratRets = append(stratRets, sr)
		benchRets = append(benchRets, ew.ret)
	}
	return stratRets, benchRets
}

// minAnnualizedSpan 是给出年化收益所需的最短区间：一周。
const minAnnualizedSpan = 7 * 24 * time.Hour

// MinAnnualizedBars 返回给出年化收益所需的最少根数：股票是一周的 5 个交易日 × 每个交易日的根数（日线 5 根、5m 240 根），
// 其余按根数 × bar 时长不短于一周。
func MinAnnualizedBars(calendar, bar string, duration time.Duration) int {
	if perDay := period.TradingDayBars(calendar, bar); perDay > 0 {
		return 5 * perDay
	}
	if duration <= 0 {
		return 0
	}
	return int((minAnnualizedSpan + duration - 1) / duration)
}

// Add 累计一期不带行情上下文的绩效。
func (a *Accumulator) Add(barEnd time.Time, ok bool, reason string, outcome position.Outcome, holdings int) {
	a.AddDetailed(barEnd, ok, ok, reason, outcome, holdings, BarContext{})
}

// AddPending 累计一条 PendingMetric。
func (a *Accumulator) AddPending(item PendingMetric) {
	a.AddDetailed(item.BarEnd, item.OK, item.Executed, item.SkipReason, item.Outcome, item.Holdings, BarContext{
		ClosePrices:  item.ClosePrices,
		AdjFactors:   item.AdjFactors,
		Amounts:      item.Amounts,
		btcSpotPrice: item.btcSpotPrice,
		btcSwapPrice: item.btcSwapPrice,
		slotTable:    item.slotTable,
		closeSlots:   item.closeSlots,
		adjSlots:     item.adjSlots,
		capSample:    item.capSample,
		hasCapSample: item.hasCapSample,
	})
}

// capacityMinDeltaWeight 过滤浮点微调产生的极小权重变动，避免把粉尘调仓折算成虚假的无穷大资金容量。
const capacityMinDeltaWeight = 1e-6

// AddDetailed 累计一期带行情上下文的完整绩效。
func (a *Accumulator) AddDetailed(barEnd time.Time, ok, executed bool, reason string, outcome position.Outcome, holdings int, ctx BarContext) {
	m := &a.metrics
	if m.Bars == 0 {
		m.FirstBarEnd = barEnd
	}
	m.LastBarEnd = barEnd
	m.Bars++
	if ok {
		m.OKBars++
	} else {
		m.SkippedBars++
		m.SkipReasons[reason]++
	}
	if executed {
		a.turnoverSum += outcome.Turnover
		a.turnoverBars++
	}
	if len(outcome.Unfilled) > 0 {
		m.UnfilledBars++
	}
	m.Liquidations += len(outcome.Liquidated)
	if outcome.Bankrupt {
		m.BankruptAt = barEnd
	}
	m.TotalTraded += outcome.Traded
	m.TotalFee += outcome.Fee
	m.TotalSlippage += outcome.Slippage
	m.TotalFunding -= outcome.Funding
	a.longPricePnL += outcome.LongPricePnL
	a.shortPricePnL += outcome.ShortPricePnL
	a.longFee += outcome.LongFee
	a.shortFee += outcome.ShortFee
	a.longSlippage += outcome.LongSlippage
	a.shortSlippage += outcome.ShortSlippage
	a.longFunding -= outcome.LongFunding
	a.shortFunding -= outcome.ShortFunding
	a.holdingsSum += float64(holdings)

	dayKey := ""
	if a.fastUTCDayEnabled {
		ts := barEnd.Add(-a.fastUTCDayShift)
		sec := ts.Unix()
		dayNum := sec / 86400
		if sec < 0 && sec%86400 != 0 {
			dayNum--
		}
		if a.hasLastUTCDay && dayNum == a.lastUTCDayNum {
			dayKey = a.lastUTCDayKey
		} else {
			dayKey = ts.UTC().Format("2006-01-02")
			a.lastUTCDayNum = dayNum
			a.lastUTCDayKey = dayKey
			a.hasLastUTCDay = true
		}
	} else if a.dayKeyFn != nil {
		dayKey = a.dayKeyFn(barEnd)
	}
	a.samples = append(a.samples, perfmetrics.PeriodSample{
		BarEnd:      barEnd,
		DayKey:      dayKey,
		OK:          ok,
		Executed:    executed,
		EquityAfter: outcome.EquityAfter,
		Turnover:    outcome.Turnover,
		Traded:      outcome.Traded,
		Fee:         outcome.Fee,
		Slippage:    outcome.Slippage,
		Funding:     -outcome.Funding,
		Bankrupt:    outcome.Bankrupt,
	})

	prevEquity := a.previousEquity
	a.previousEquity = outcome.EquityAfter
	if !a.bankruptFrozen {
		if prevEquity > 0 {
			a.returns.Add(outcome.EquityAfter/prevEquity - 1)
		}
		if a.dailyEnabled {
			a.daily.AddWithKey(dayKey, barEnd, outcome.EquityAfter)
			if a.benchmark != nil {
				if len(ctx.ClosePrices) > 0 {
					a.benchmark.add(dayKey, barEnd, ctx.ClosePrices, ctx.AdjFactors)
				} else if len(ctx.closeSlots) > 0 && ctx.slotTable != nil {
					a.benchmark.addSlots(dayKey, barEnd, ctx.slotTable, ctx.closeSlots, ctx.adjSlots)
				} else if ctx.btcSpotPrice > 0 || ctx.btcSwapPrice > 0 {
					a.benchmark.addBTC(dayKey, barEnd, ctx.btcSpotPrice, ctx.btcSwapPrice)
				}
			}
		}
		if outcome.EquityAfter > 0 {
			gross := (outcome.SpotValue + outcome.SwapGrossValue) / outcome.EquityAfter
			if !math.IsNaN(gross) && !math.IsInf(gross, 0) && gross >= 0 {
				a.grossExposureSum += gross
				a.longExposureSum += outcome.LongGrossValue / outcome.EquityAfter
				a.shortExposureSum += outcome.ShortGrossValue / outcome.EquityAfter
				a.grossExposureBars++
			}
		}
		if ctx.hasCapSample {
			a.capacitySamples = append(a.capacitySamples, ctx.capSample)
		} else {
			capTraded := outcome.TradedByKey
			if len(outcome.RawTradedByKey) > 0 {
				capTraded = outcome.RawTradedByKey
			}
			if outcome.EquityBefore > 0 && len(capTraded) > 0 && len(ctx.Amounts) > 0 {
				if capSample, hasCap := BarCapacitySample(outcome.EquityBefore, capTraded, ctx.Amounts); hasCap {
					a.capacitySamples = append(a.capacitySamples, capSample)
				}
			}
		}
		if outcome.Bankrupt || outcome.EquityAfter <= 0 {
			// 爆仓或权益归零/转负当期的亏损样本纳入统计，此后各期空仓零收益不再喂入，避免稀释波动率与正负期占比。
			a.bankruptFrozen = true
		}
	}

	m.FinalEquity = outcome.EquityAfter
	a.drawdown.Add(barEnd, outcome.EquityAfter)
}

// BarCapacitySample 计算单期资金容量瓶颈：min_i(1% × amount_i / |Δw_i|)。
// - 任一有效调仓标的（|Δw_i| > 1e-6）显式成交额为 0 时，该标的即为流动性瓶颈，当期容量记为 0（绝不跳过以免高估）；
// - 任一有效调仓标的缺失成交额数据（amounts 中无该键）时，整期不输出样本（避免只按流动性好的另一条腿高估容量）。
func BarCapacitySample(equityBefore float64, tradedByKey, amounts map[string]float64) (float64, bool) {
	if equityBefore <= 0 || len(tradedByKey) == 0 || len(amounts) == 0 {
		return 0, false
	}
	minCap := math.Inf(1)
	found := false
	for key, traded := range tradedByKey {
		if traded <= 0 {
			continue
		}
		deltaW := traded / equityBefore
		if deltaW <= capacityMinDeltaWeight || math.IsNaN(deltaW) || math.IsInf(deltaW, 0) {
			continue
		}
		amt, hasAmt := amounts[key]
		if !hasAmt || math.IsNaN(amt) || math.IsInf(amt, 0) || amt < 0 {
			return 0, false
		}
		capVal := (0.01 * amt) / deltaW
		if math.IsNaN(capVal) || math.IsInf(capVal, 0) || capVal < 0 {
			return 0, false
		}
		if !found || capVal < minCap {
			minCap = capVal
			found = true
		}
	}
	return minCap, found
}

// BarCapacitySampleFromBook 直接从持仓簿当期 epoch 登记的槽位成交额核算单期资金容量瓶颈（零全市场 map 分配，与 BarCapacitySample 逐位一致）。
func BarCapacitySampleFromBook(equityBefore float64, tradedByKey map[string]float64, book *position.Book, hasAnyAmount bool) (float64, bool) {
	if equityBefore <= 0 || len(tradedByKey) == 0 || book == nil || !hasAnyAmount {
		return 0, false
	}
	minCap := math.Inf(1)
	found := false
	for key, traded := range tradedByKey {
		if traded <= 0 {
			continue
		}
		deltaW := traded / equityBefore
		if deltaW <= capacityMinDeltaWeight || math.IsNaN(deltaW) || math.IsInf(deltaW, 0) {
			continue
		}
		amt, hasAmt := book.BarAmountOfKey(key)
		if !hasAmt || math.IsNaN(amt) || math.IsInf(amt, 0) || amt < 0 {
			return 0, false
		}
		capVal := float64(0.01*amt) / deltaW
		if math.IsNaN(capVal) || math.IsInf(capVal, 0) || capVal < 0 {
			return 0, false
		}
		if !found || capVal < minCap {
			minCap = capVal
			found = true
		}
	}
	return minCap, found
}

// SetNote 设置一条按 key 区分的局限说明：同一 key 只保留最新的一条（例如多次截短只留最后一次的终点）。
func (a *Accumulator) SetNote(key, text string) {
	if a.notes == nil {
		a.notes = make(map[string]string)
	}
	if _, ok := a.notes[key]; !ok {
		a.noteOrder = append(a.noteOrder, key)
	}
	a.notes[key] = text
}

// Finish 输出按规范取整后的完整绩效摘要。
func (a *Accumulator) Finish() Metrics {
	m := a.metrics
	if len(a.noteOrder) > 0 {
		m.Limitations = append([]string(nil), m.Limitations...)
		for _, key := range a.noteOrder {
			m.Limitations = append(m.Limitations, a.notes[key])
		}
	}
	if m.InitialEquity > 0 {
		m.TotalReturn = m.FinalEquity/m.InitialEquity - 1
	}
	dd := a.drawdown.Stats()
	m.MaxDrawdown = dd.MaxDrawdown
	m.MaxDrawdownPeakAt = dd.PeakAt
	m.MaxDrawdownTroughAt = dd.TroughAt
	m.MaxDrawdownRecoveredAt = dd.RecoveredAt
	m.MaxDrawdownBars = dd.DurationPeriods
	m.MaxDrawdownRecoveryBars = dd.RecoveryPeriods
	// 年化只在区间不短于一周时给出：更短的区间外推一年没有意义，还可能溢出为 +Inf 导致指标无法编码。
	if note := a.annualize(&m); note != "" {
		m.Limitations = append(append([]string(nil), m.Limitations...), note)
	}
	a.computeRiskMetrics(&m)
	margin := perfmetrics.ComputeMargin(m.InitialEquity, m.FinalEquity, m.TotalTraded, m.TotalFee, m.TotalSlippage, m.TotalFunding)
	m.GrossMarginBps = margin.GrossMarginBps
	m.NetMarginBps = margin.NetMarginBps
	a.computeBreakdownsAndAttribution(&m)
	if a.turnoverBars > 0 {
		m.AverageTurnover = a.turnoverSum / float64(a.turnoverBars)
	}
	if m.Bars > 0 {
		m.AverageHoldings = a.holdingsSum / float64(m.Bars)
	}
	if len(m.SkipReasons) == 0 {
		m.SkipReasons = nil
	}
	return m.Rounded()
}

func (a *Accumulator) computeBreakdownsAndAttribution(m *Metrics) {
	if len(a.samples) == 0 {
		return
	}
	dailyPerYr := 0.0
	if a.dailyEnabled {
		dailyPerYr = a.dailyPeriodsYr
	}
	m.Yearly = a.buildBreakdown(yearKeyOf, dailyPerYr)
	m.Quarterly = a.buildBreakdown(quarterKeyOf, dailyPerYr)
	if len(m.Yearly) > 0 {
		worst := m.Yearly[0]
		for _, item := range m.Yearly[1:] {
			if item.TotalReturn < worst.TotalReturn {
				worst = item
			}
		}
		m.WorstYear = &worst
	}
	m.RecentTwoYears = a.buildRecentTwoYears(dailyPerYr)

	longAvgExp, shortAvgExp := 0.0, 0.0
	if a.grossExposureBars > 0 {
		longAvgExp = a.longExposureSum / float64(a.grossExposureBars)
		shortAvgExp = a.shortExposureSum / float64(a.grossExposureBars)
	}
	m.LegAttribution = &LegAttribution{
		Long: LegMetrics{
			PricePnL:        a.longPricePnL,
			Fee:             a.longFee,
			Slippage:        a.longSlippage,
			Funding:         a.longFunding,
			NetPnL:          a.longPricePnL - a.longFee - a.longSlippage + a.longFunding,
			AverageExposure: longAvgExp,
		},
		Short: LegMetrics{
			PricePnL:        a.shortPricePnL,
			Fee:             a.shortFee,
			Slippage:        a.shortSlippage,
			Funding:         a.shortFunding,
			NetPnL:          a.shortPricePnL - a.shortFee - a.shortSlippage + a.shortFunding,
			AverageExposure: shortAvgExp,
		},
	}

	if !a.bankruptFrozen && m.FinalEquity > 0 && a.dailyEnabled && a.benchmark != nil {
		stratRets, benchRets := a.benchmark.alignedReturns(a.daily.KeyedPoints())
		betaStats := perfmetrics.ComputeExPostBeta(stratRets, benchRets, perfmetrics.MinBetaSamples)
		if betaStats.Beta != nil {
			m.ExPostBeta = betaStats.Beta
			m.ExPostBetaBenchmark = a.benchmark.label
			m.ExPostBetaSamples = betaStats.Samples
		}
	}

	if len(a.capacitySamples) > 0 {
		if p10 := perfmetrics.Percentile(a.capacitySamples, 0.10); p10 != nil {
			m.CapacityP10 = p10
			m.CapacitySamples = len(a.capacitySamples)
		}
	}
}

func yearKeyOf(dayKey string) string {
	if len(dayKey) < 4 {
		return ""
	}
	return dayKey[:4]
}

func quarterKeyOf(dayKey string) string {
	if len(dayKey) < 7 {
		return ""
	}
	month, err := strconv.Atoi(dayKey[5:7])
	if err != nil || month < 1 || month > 12 {
		return ""
	}
	return fmt.Sprintf("%s-Q%d", dayKey[:4], (month-1)/3+1)
}

func (a *Accumulator) buildBreakdown(bucketFn func(string) string, dailyPerYr float64) []PeriodBreakdown {
	var out []PeriodBreakdown
	startEquity := a.metrics.InitialEquity
	bankruptBefore := false
	for i := 0; i < len(a.samples); {
		key := bucketFn(a.samples[i].DayKey)
		j := i + 1
		for j < len(a.samples) && bucketFn(a.samples[j].DayKey) == key {
			j++
		}
		if key != "" {
			st := perfmetrics.ComputePeriodStats(startEquity, a.samples[i:j], a.periodsPerYr, a.minBars, dailyPerYr, bankruptBefore)
			out = append(out, periodBreakdownFromStats(key, st))
			startEquity = st.EndEquity
			bankruptBefore = st.Bankrupt
		}
		i = j
	}
	return out
}

func (a *Accumulator) buildRecentTwoYears(dailyPerYr float64) *PeriodBreakdown {
	if len(a.samples) == 0 {
		return nil
	}
	firstDayStr := a.samples[0].DayKey
	lastDayStr := a.samples[len(a.samples)-1].DayKey
	if len(firstDayStr) != 10 || len(lastDayStr) != 10 {
		return nil
	}
	lastDay, err := time.Parse("2006-01-02", lastDayStr)
	if err != nil {
		return nil
	}
	cutoffStr := recentTwoYearsCutoff(lastDay)
	// 仅当回放实际跨度超过 2 年时给出“近 2 年”子区间，避免与整段指标完全重复。
	if firstDayStr >= cutoffStr {
		return nil
	}
	startIdx := 0
	for startIdx < len(a.samples) && a.samples[startIdx].DayKey <= cutoffStr {
		startIdx++
	}
	if startIdx == 0 || startIdx >= len(a.samples) {
		return nil
	}
	startEquity := a.samples[startIdx-1].EquityAfter
	bankruptBefore := false
	for k := 0; k < startIdx; k++ {
		if a.samples[k].Bankrupt || a.samples[k].EquityAfter <= 0 {
			bankruptBefore = true
			break
		}
	}
	recent := a.samples[startIdx:]
	st := perfmetrics.ComputePeriodStats(startEquity, recent, a.periodsPerYr, a.minBars, dailyPerYr, bankruptBefore)
	label := recent[0].DayKey + "~" + recent[len(recent)-1].DayKey
	pb := periodBreakdownFromStats(label, st)
	return &pb
}

func periodBreakdownFromStats(periodLabel string, st perfmetrics.PeriodStats) PeriodBreakdown {
	return PeriodBreakdown{
		Period:           periodLabel,
		StartBarEnd:      st.FirstBarEnd,
		EndBarEnd:        st.LastBarEnd,
		Bars:             st.Bars,
		OKBars:           st.OKBars,
		TotalReturn:      st.TotalReturn,
		AnnualizedReturn: st.AnnualizedReturn,
		MaxDrawdown:      st.MaxDrawdown,
		DailySharpeRatio: st.DailySharpeRatio,
		AverageTurnover:  st.AverageTurnover,
		TotalTraded:      st.TotalTraded,
		GrossMarginBps:   st.GrossMarginBps,
		NetMarginBps:     st.NetMarginBps,
	}
}

// recentTwoYearsCutoff 返回“近 2 年”子区间的排他起始日期（YYYY-MM-DD）：
// 常规日期直接回推 2 年；闰日 02-29 按两年前的 02-28 作为排他界，确保从两年前的 03-01 起算完整两年（含闰日）。
func recentTwoYearsCutoff(lastDay time.Time) string {
	if lastDay.Month() == time.February && lastDay.Day() == 29 {
		return time.Date(lastDay.Year()-2, time.February, 28, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	}
	return lastDay.AddDate(-2, 0, 0).Format("2006-01-02")
}

func (a *Accumulator) computeRiskMetrics(m *Metrics) {
	periodsForRisk := 0.0
	if m.Bars >= a.minBars && a.periodsPerYr > 0 {
		periodsForRisk = a.periodsPerYr
	}
	rs := a.returns.Stats(periodsForRisk)
	m.PositiveBars = rs.PositivePeriods
	m.NegativeBars = rs.NegativePeriods
	m.FlatBars = rs.FlatPeriods
	m.BarWinRate = rs.WinRate
	m.BarPayoffRatio = rs.PayoffRatio
	m.AnnualizedVolatility = rs.AnnualizedVolatility
	m.CalmarRatio = perfmetrics.CalmarRatio(m.AnnualizedReturn, m.MaxDrawdown)

	var dailyStats perfmetrics.ReturnStats
	hasDaily := false
	if a.dailyEnabled && m.Bars >= a.minBars && a.dailyPeriodsYr > 0 {
		dailyReturns := perfmetrics.DailyReturnsFromInitial(m.InitialEquity, a.daily.Points())
		dailyStats = perfmetrics.ComputeReturnStats(dailyReturns, a.dailyPeriodsYr)
		m.DailyAnnualizedVolatility = dailyStats.AnnualizedVolatility
		hasDaily = true
	}
	if a.bankruptFrozen || m.FinalEquity <= 0 {
		return
	}
	m.SharpeRatio = rs.SharpeRatio
	m.SortinoRatio = rs.SortinoRatio
	if hasDaily {
		m.DailySharpeRatio = dailyStats.SharpeRatio
	}
	if m.DailySharpeRatio != nil && a.grossExposureBars > 0 && a.periodsPerYr > 0 && a.dailyPeriodsYr > 0 && m.Bars > 0 {
		avgGross := a.grossExposureSum / float64(a.grossExposureBars)
		elapsedDays := float64(m.Bars) * a.dailyPeriodsYr / a.periodsPerYr
		if elapsedDays > 0 {
			linearAnnReturn := dailyStats.MeanReturn * a.dailyPeriodsYr
			dailyMooxTurnover := a.turnoverSum / elapsedDays
			m.Fitness = perfmetrics.BrainFitness(*m.DailySharpeRatio, linearAnnReturn, dailyMooxTurnover, avgGross)
		}
	}
}

// annualize 计算年化收益；不给出时返回说明原因的局限性条目。
func (a *Accumulator) annualize(m *Metrics) string {
	if m.Bars == 0 || a.periodsPerYr <= 0 {
		return ""
	}
	if m.Bars < a.minBars {
		return "区间不足一周，不给出年化收益"
	}
	if 1+m.TotalReturn <= 0 {
		return "期末权益不为正，不给出年化收益"
	}
	annualized := perfmetrics.AnnualizedReturn(m.TotalReturn, m.Bars, a.periodsPerYr)
	if annualized == nil {
		return "年化结果溢出，不给出年化收益"
	}
	m.AnnualizedReturn = annualized
	return ""
}

// PeriodsPerYear 返回一年的 bar 数：股票按 244 个交易日 × 每个交易日的根数（日线 244、5m 244×48），其余按自然时间。
func PeriodsPerYear(calendar, bar string, duration time.Duration) float64 {
	if perDay := period.TradingDayBars(calendar, bar); perDay > 0 {
		return float64(period.StockTradingDaysPerYear * perDay)
	}
	if duration <= 0 {
		return 0
	}
	return float64(365*24*time.Hour) / float64(duration)
}

// LimitationOptions 控制报告局限说明列表的生成。
type LimitationOptions struct {
	LiquidateAfter       int
	UsesTags             bool
	UsesSwap             bool
	HasEquity            bool
	Calendar             string
	FundingColumn        string
	SlippageBps          float64
	RebalanceThreshold   float64
	FillMode             string
	HasAdjFactor         bool
	HasLimitPct          bool
	CompactBars          bool
	IsCompute            bool
	StockMarket          string
	ImpactCoeff          float64
	MaxImpactBps         float64
	MaxParticipationRate float64
}

func attributionLimitation(opts LimitationOptions) string {
	betaDesc := "加密对 BTC-USDT"
	if period.SessionCalendar(opts.Calendar) {
		if opts.HasAdjFactor {
			betaDesc = "股票对数据集全部标的复权等权"
		} else {
			betaDesc = "股票对数据集全部标的未复权等权"
		}
	}
	capDesc := "低分位容量按每期调仓标的 min(1%×成交额/|Δw|) 取 10% 分位（单位为标的计价币，调仓标的成交额为 0 记 0，缺成交额时当期不计入）"
	if opts.IsCompute {
		capDesc = "低分位容量仅在策略显式引用成交额列时给出，因子现算来源不自动补读成交额列"
	}
	return AttributionLimitationPrefix + "事后 Beta 按对齐日收益回归（" + betaDesc + "，不足 30 日或爆仓省略）；" + capDesc
}

// Limitations 生成回放/仿真报告的标准局限说明列表。
func Limitations(opts LimitationOptions) []string {
	fill, cost := "研究回放：按当期 close 成交的理想化假设，与实盘在 bar_end 之后成交不同", "手续费只按实际成交额计；不含滑点与盘口冲击"
	if opts.FillMode == FillNextOpen {
		fill = "研究回放（Delay 1）：按次根开盘价（next_open）成交，消除收盘信号即刻按同根收盘价成交的理想化偏差；首根开盘不调仓，最后一根的目标因区间内无次根开盘价而未执行；每期记录的目标列为当期新产出信号，当期换手、持仓与未达成对应上一期信号的执行结果"
		if opts.SlippageBps > 0 {
			fill = "研究回放（Delay 1）：按次根开盘价（next_open）加减滑点成交；首根开盘不调仓，最后一根的目标因区间内无次根开盘价而未执行；每期记录的目标列为当期新产出信号，当期换手、持仓与未达成对应上一期信号的执行结果"
			cost = "成交价按次根 open 加减 " + strconv.FormatFloat(opts.SlippageBps, 'f', -1, 64) + " bps 滑点（买入上浮、卖出下浮），手续费按开盘价的成交额计；手续费不含滑点成本，滑点从权益扣除并单列 total_slippage；不含盘口冲击"
		}
	} else if opts.SlippageBps > 0 {
		fill = "研究回放：按当期 close 加减滑点成交的理想化假设，与实盘在 bar_end 之后成交不同"
		cost = "成交价按当期 close 加减 " + strconv.FormatFloat(opts.SlippageBps, 'f', -1, 64) + " bps 滑点（买入上浮、卖出下浮），手续费按收盘价的成交额计；手续费不含滑点成本，滑点从权益扣除并单列 total_slippage；不含盘口冲击"
	}
	if opts.ImpactCoeff > 0 {
		if opts.SlippageBps > 0 {
			cost = strings.TrimSuffix(cost, "；不含盘口冲击") + "；另叠加平方根盘口冲击成本"
		} else {
			cost = "手续费按实际成交额计；基础固定滑点为 0，启用平方根盘口冲击成本并从权益扣除单列 total_slippage"
		}
	}
	if opts.StockMarket != "" {
		cost = strings.Replace(cost, "手续费只按实际成交额计", "手续费按股票市场整手规则、最低佣金与法定税费精确核算", 1)
		cost = strings.Replace(cost, "手续费按实际成交额计", "手续费按股票市场整手规则、最低佣金与法定税费精确核算", 1)
	}
	rebalance := ExactRebalanceLimitation
	if opts.RebalanceThreshold > 0 {
		rebalance = "差额不超过目标金额的 " + strconv.FormatFloat(RoundPlaces(opts.RebalanceThreshold*100, 4), 'f', -1, 64) + "% 时不调仓（开仓、清仓与反向照常成交）"
	}
	notes := []string{
		fill,
		"区间内历史行版本未验证：因子结果行不携带版本，只核对了回放开始时的因子定义指纹",
		"基础集合取每期有行的标的，与实时事件名单可能不同；数据集的全部标的绑定（含已停用）都参与读取",
		cost,
		rebalance,
	}
	// 清算阈值为 0 表示不清算（股票成员的持仓簿：停牌时按最后价格保持持仓）。
	if opts.LiquidateAfter > 0 {
		notes = append(notes, "持有标的连续缺价 "+strconv.Itoa(opts.LiquidateAfter)+" 期后在 ok 期按最后价清算（研究假设）")
	} else {
		notes = append(notes, "缺价（停牌）的持仓按最后价格保持，不清算；成员净值只用于分配")
	}
	if opts.UsesTags {
		notes = append(notes, "标签只有当前成员关系：按标签选池存在幸存者偏差")
	}
	if opts.HasEquity {
		if opts.HasAdjFactor {
			notes = append(notes, "股票持仓按后复权因子（adj_factor）在除权除息日等比例调整持仓数量（红利再投资口径），保持权益连续（无复权因子值的个别标的如北交所仍按未复权处理）")
		} else {
			notes = append(notes, "股票数据集不含复权因子列（adj_factor），回放未处理除权除息，分红或送转日将产生假亏损")
		}
	}
	if opts.HasLimitPct {
		if opts.StockMarket == "ashare" {
			notes = append(notes, "回放按涨跌幅限制列（limit_pct）与前收盘价复权折算校验涨跌停不可成交（涨停不可买、跌停不可卖），并已启用 A 股整手（含科创板 200+1、北交所 100+1）、T+1 次交易日解锁、最低佣金、过户费与卖方印花税（除权碎股按理论除权价折现计入现金）；不识别新股上市初期无涨跌幅限制，不还原 2026-07-06 前主板 ST 的 5%，且首根仅向前预读 1 根（首根前一日停牌标的或日内盘中起跑首日不校验）")
		} else {
			notes = append(notes, "回放按涨跌幅限制列（limit_pct）与前收盘价复权折算校验涨跌停不可成交（涨停不可买、跌停不可卖），未模拟 T+1、整手与印花税；不识别新股上市初期无涨跌幅限制，不还原 2026-07-06 前主板 ST 的 5%，且首根仅向前预读 1 根（首根前一日停牌标的或日内盘中起跑首日不校验）")
		}
	} else if opts.Calendar == "cn_stock" {
		if opts.StockMarket == "ashare" {
			notes = append(notes, "A 股数据集不含涨跌幅限制列（limit_pct），回放未校验涨跌停不可成交；已启用 A 股整手（含科创板 200+1、北交所 100+1）、T+1 次交易日解锁、最低佣金、过户费与卖方印花税")
		} else {
			notes = append(notes, "A 股数据集不含涨跌幅限制列（limit_pct），回放未校验涨跌停不可成交")
		}
	}
	switch opts.StockMarket {
	case "hkex":
		notes = append(notes, "港股整手与税费规则：每手股数（lot_size）按快照静态元数据校验，未对历史改手（Board Lot Change）做逐日时点还原；持仓簿按历史 K 线原价与名义比例扣滑点冲击、不做二次价位（tick）取整，双边计印花税（向上取整至 1 HKD，最低 1 HKD）与四项法定征费")
	case "usstock":
		notes = append(notes, "美股整股与税费规则：按 1 股整股记账（不支持碎股买卖，除权碎股按理论除权价折现计入现金），卖方计 SEC Section 31 规费（向上取整至 0.01 USD），未单独扣按股收取的 FINRA TAF 微小规费")
	}
	if opts.ImpactCoeff > 0 || opts.MaxParticipationRate > 0 {
		impactNote := "市场冲击与流动性约束："
		if opts.ImpactCoeff > 0 {
			maxBps := opts.MaxImpactBps
			if maxBps <= 0 {
				maxBps = position.DefaultMaxImpactBps
			}
			impactNote += "启用平方根市场冲击 k=" + strconv.FormatFloat(opts.ImpactCoeff, 'f', -1, 64) +
				"（封顶 " + strconv.FormatFloat(maxBps, 'f', -1, 64) + " bps）"
		}
		if opts.MaxParticipationRate > 0 {
			if opts.ImpactCoeff > 0 {
				impactNote += "，"
			}
			impactNote += "单根最大成交参与率 p_max=" + strconv.FormatFloat(RoundPlaces(opts.MaxParticipationRate*100, 4), 'f', -1, 64) + "%"
		}
		impactNote += "；成交额 <= 0 时开仓/加仓拒单，减仓/平仓/清算按封顶冲击率或基础滑点放行"
		if opts.FillMode == FillNextOpen {
			impactNote += "；next_open 模式下按执行根（t+1）整根事后实现成交额 BarAmount 核算流动性（研究执行假设，不跨出截断点 bar_end）"
		}
		notes = append(notes, impactNote)
	}
	switch {
	case opts.UsesSwap && opts.FundingColumn != "" && opts.FillMode == FillNextOpen:
		notes = append(notes, "永续按收盘价逐期结算盈亏、不占用现金：资金费按 "+opts.FundingColumn+" 列结算（上一根期末、本根开盘调仓前的持仓乘本根费率），不模拟强平与保证金率")
	case opts.UsesSwap && opts.FundingColumn != "":
		notes = append(notes, "永续按收盘价逐期结算盈亏、不占用现金：资金费按 "+opts.FundingColumn+" 列结算（上一根收盘调仓之前的持仓乘本根费率），不模拟强平与保证金率")
	case opts.UsesSwap:
		notes = append(notes, "永续按收盘价逐期结算盈亏、不占用现金：未计资金费，不模拟强平与保证金率")
	}
	if opts.CompactBars {
		notes = append(notes, "紧凑落盘模式：逐期明细不保存目标权重与持仓快照，仅保留曲线、指标、摘要与仓位变动事件")
	}
	notes = append(notes, RiskMetricsLimitation, QualityMetricsLimitation, attributionLimitation(opts))
	return notes
}

// PoolLimitationNote 生成策略池回放特有的局限说明条目。
func PoolLimitationNote(slippageBps, rebalanceThreshold float64, fillMode string, hasAdjFactor, hasLimitPct bool) string {
	poolNote := "策略池：成员按回放发起时固化的成员版本求值，成员持仓簿是按收盘价成交的模拟曲线（费率用池 DSL 的 fees），只用来分配资金；池目标由池级持仓簿按回放任务的费率承接"
	if slippageBps > 0 {
		poolNote = "策略池：成员按回放发起时固化的成员版本求值，成员持仓簿是按收盘价成交的模拟曲线（费率用池 DSL 的 fees，不计滑点），只用来分配资金；池目标由池级持仓簿按回放任务的费率与滑点承接"
	}
	if rebalanceThreshold > 0 {
		poolNote += "；调仓阈值只作用于池级持仓簿"
	}
	var poolOnlyFeatures []string
	if fillMode == FillNextOpen {
		poolOnlyFeatures = append(poolOnlyFeatures, "次根开盘成交")
	}
	if hasAdjFactor {
		poolOnlyFeatures = append(poolOnlyFeatures, "复权因子")
	}
	if hasLimitPct {
		poolOnlyFeatures = append(poolOnlyFeatures, "涨跌停约束")
	}
	if len(poolOnlyFeatures) > 0 {
		poolNote += "；" + strings.Join(poolOnlyFeatures, "、") + "只作用于池级持仓簿"
	}
	return poolNote
}
