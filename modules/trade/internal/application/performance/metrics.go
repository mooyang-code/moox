package performance

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
	_ "time/tzdata"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/marketcalendar"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

const (
	// CryptoPeriodsPerYear 是加密货币按 UTC 自然日年化的天数。
	CryptoPeriodsPerYear = 365.0
	// StockPeriodsPerYear 是股票按交易日年化的天数（与 packages/strategycore/period/calendar.go 保持一致）。
	StockPeriodsPerYear = 244.0
	// MinDailyReturnSamples 是给出年化与比率类指标所需的最少日收益样本数（设计文档 2.4 节）。
	MinDailyReturnSamples = 30
	// maxBTCPriceStalenessMS 是末根 BTC K 线相对于组合最新权益点的最大允许滞后（25 小时，兼容日线与小时线）。
	maxBTCPriceStalenessMS = int64(25 * time.Hour / time.Millisecond)
)

// Metrics 是按交易日收盘净值计算的绩效指标。
type Metrics struct {
	MaxDrawdown             float64
	CurrentDrawdown         float64
	MaxDrawdownPeakAt       int64
	MaxDrawdownTroughAt     int64
	MaxDrawdownRecoveredAt  int64
	MaxDrawdownDays         int32
	MaxDrawdownRecoveryDays *int32
	AnnualizedReturn        *float64
	AnnualizedVolatility    *float64
	SharpeRatio             *float64
	SortinoRatio            *float64
	CalmarRatio             *float64
	ProfitDays              int32
	LossDays                int32
	FlatDays                int32
	DailyWinRate            *float64
	DailyPayoffRatio        *float64
	TradingDays             int32
	DailyReturnSamples      int32
	InsufficientReason      string
}

// BTCPricePoint 表示一根 BTC/USDT 公开 K 线的时间戳（毫秒）与收盘价。
type BTCPricePoint struct {
	Time  int64
	Close float64
}

// DailyClosePoints 从递推后的净值序列中按市场交易日历取每个交易日最后一个点，同时返回该空间的年化天数（365 或 244）。
// 加密货币（crypto）及未登记市场按 UTC 自然日、365 天；股票市场（stockcn/stockhk/stockus）按 barclock 的日历与当地时区、244 天。
func DailyClosePoints(series []NAVPoint, spaceID string) ([]perfmetrics.Point, float64) {
	loc, cal, hasCal, periodsPerYear := marketCalendarPolicy(spaceID)
	if len(series) == 0 {
		return nil, periodsPerYear
	}

	out := make([]perfmetrics.Point, 0, 64)
	lastDayKey := ""
	for _, pt := range series {
		t := time.UnixMilli(pt.BucketTime).In(loc)
		if hasCal {
			civil, err := marketcalendar.NewCivilDate(t.Year(), t.Month(), t.Day())
			if err != nil {
				continue
			}
			status, err := cal.Status(civil)
			if err == nil && status == marketcalendar.NonTradingDay {
				continue
			}
			// 超出内置日历覆盖期时回退到工作日判定，避免历史或远期日期丢失。
			if status == marketcalendar.OutOfCoverage {
				wd := t.Weekday()
				if wd == time.Saturday || wd == time.Sunday {
					continue
				}
			}
		}
		dayKey := t.Format("2006-01-02")
		p := perfmetrics.Point{
			Time:  time.UnixMilli(pt.BucketTime).UTC(),
			Value: pt.NAV.Float64(),
		}
		if dayKey == lastDayKey && len(out) > 0 {
			out[len(out)-1] = p
		} else {
			out = append(out, p)
			lastDayKey = dayKey
		}
	}
	return out, periodsPerYear
}

func marketCalendarPolicy(spaceID string) (*time.Location, marketcalendar.TradingCalendar, bool, float64) {
	market, err := barclock.MarketFor(spaceID)
	if err != nil || market.Alignment != barclock.AlignmentSession {
		return time.UTC, marketcalendar.TradingCalendar{}, false, CryptoPeriodsPerYear
	}
	loc, locErr := time.LoadLocation(market.Timezone)
	if locErr != nil {
		loc = time.UTC
	}
	cal, calErr := marketcalendar.Load(market.CalendarID)
	if calErr != nil {
		return loc, marketcalendar.TradingCalendar{}, false, StockPeriodsPerYear
	}
	return loc, cal, true, StockPeriodsPerYear
}

// ComputeMetrics 基于交易日收盘净值序列计算设计文档 2.4 节的全部绩效指标与水下回撤序列，以序列第一个点为起点。
func ComputeMetrics(dailyPoints []perfmetrics.Point, periodsPerYear float64) (Metrics, []perfmetrics.DrawdownPoint) {
	return computeMetrics(dailyPoints, len(dailyPoints), periodsPerYear)
}

// InceptionMetrics 按全历史计算绩效指标：从首个有份额的点（建仓点）起取交易日收盘净值；
// 建仓点有完整的初始入账（不是口径重置）时，以（建仓时刻，净值 1）为起点，建仓首日的盈亏才会进回撤、日收益和年化。
// 建仓点是口径重置时没有可信的初始净值，退回以首日收盘为起点。合成的起点不计入交易日数，也不出现在水下回撤序列里。
func InceptionMetrics(series []NAVPoint, spaceID string) (Metrics, []perfmetrics.DrawdownPoint) {
	start := inceptionIndex(series)
	if start < 0 {
		daily, periodsPerYear := DailyClosePoints(nil, spaceID)
		return ComputeMetrics(daily, periodsPerYear)
	}
	daily, periodsPerYear := DailyClosePoints(series[start:], spaceID)
	if series[start].Reset || len(daily) == 0 {
		return ComputeMetrics(daily, periodsPerYear)
	}
	withBase := make([]perfmetrics.Point, 0, len(daily)+1)
	withBase = append(withBase, perfmetrics.Point{Time: time.UnixMilli(series[start].BucketTime).UTC(), Value: 1})
	withBase = append(withBase, daily...)
	m, underwater := computeMetrics(withBase, len(daily), periodsPerYear)
	return m, underwater[1:]
}

// inceptionIndex 返回首个有份额的点的下标；没有时返回 -1。
func inceptionIndex(series []NAVPoint) int {
	for i := range series {
		if series[i].Shares.Cmp(decimalZero) > 0 {
			return i
		}
	}
	return -1
}

func computeMetrics(dailyPoints []perfmetrics.Point, tradingDays int, periodsPerYear float64) (Metrics, []perfmetrics.DrawdownPoint) {
	dd, underwater := perfmetrics.ComputeDrawdown(dailyPoints)
	dailyReturns := perfmetrics.PointReturns(dailyPoints)

	m := Metrics{
		MaxDrawdown:        dd.MaxDrawdown,
		CurrentDrawdown:    dd.CurrentDrawdown,
		MaxDrawdownDays:    int32(dd.DurationPeriods),
		TradingDays:        int32(tradingDays),
		DailyReturnSamples: int32(len(dailyReturns)),
	}
	if !dd.PeakAt.IsZero() {
		m.MaxDrawdownPeakAt = dd.PeakAt.UnixMilli()
	}
	if !dd.TroughAt.IsZero() {
		m.MaxDrawdownTroughAt = dd.TroughAt.UnixMilli()
	}
	if !dd.RecoveredAt.IsZero() {
		m.MaxDrawdownRecoveredAt = dd.RecoveredAt.UnixMilli()
	}
	if dd.RecoveryPeriods != nil {
		v := int32(*dd.RecoveryPeriods)
		m.MaxDrawdownRecoveryDays = &v
	}

	periodsForAnnualized := 0.0
	if len(dailyReturns) >= MinDailyReturnSamples {
		periodsForAnnualized = periodsPerYear
	} else {
		m.InsufficientReason = fmt.Sprintf("日收益样本不足 %d 个（当前 %d 个），暂不给出年化与比率类指标", MinDailyReturnSamples, len(dailyReturns))
	}

	rs := perfmetrics.ComputeReturnStats(dailyReturns, periodsForAnnualized)
	m.ProfitDays = int32(rs.PositivePeriods)
	m.LossDays = int32(rs.NegativePeriods)
	m.FlatDays = int32(rs.FlatPeriods)
	m.DailyWinRate = rs.WinRate
	m.DailyPayoffRatio = rs.PayoffRatio
	m.AnnualizedVolatility = rs.AnnualizedVolatility
	m.SharpeRatio = rs.SharpeRatio
	m.SortinoRatio = rs.SortinoRatio

	if len(dailyReturns) >= MinDailyReturnSamples && len(dailyPoints) >= 2 && dailyPoints[0].Value > 0 {
		totalReturn := dailyPoints[len(dailyPoints)-1].Value/dailyPoints[0].Value - 1
		m.AnnualizedReturn = perfmetrics.AnnualizedReturn(totalReturn, len(dailyReturns), periodsPerYear)
		m.CalmarRatio = perfmetrics.CalmarRatio(m.AnnualizedReturn, m.MaxDrawdown)
	}

	return m, underwater
}

// ApplyBTCDenomination 按设计文档 2.4 节把净值序列换算为 BTC 本位净值：
// BTC 本位净值_t = 净值_t ÷ (BTC 价格_t ÷ BTC 价格_起点)。
// 函数内部会对价格按时间稳定升序排序且不修改入参；要求价格覆盖组合起点且末根价格不过度滞后组合终点。
func ApplyBTCDenomination(series []NAVPoint, prices []BTCPricePoint) ([]NAVPoint, error) {
	if len(series) == 0 {
		return nil, nil
	}
	valid := make([]BTCPricePoint, 0, len(prices))
	for _, p := range prices {
		if p.Time > 0 && p.Close > 0 && !math.IsNaN(p.Close) && !math.IsInf(p.Close, 0) {
			valid = append(valid, p)
		}
	}
	if len(valid) == 0 {
		return nil, fmt.Errorf("%w: 缺少 BTC 历史价格，无法计算 BTC 本位净值", ErrBTCPricesUnavailable)
	}
	slices.SortStableFunc(valid, func(a, b BTCPricePoint) int {
		return cmp.Compare(a.Time, b.Time)
	})
	deduped := valid[:0]
	for _, p := range valid {
		if n := len(deduped); n > 0 && deduped[n-1].Time == p.Time {
			deduped[n-1] = p
		} else {
			deduped = append(deduped, p)
		}
	}
	valid = deduped

	firstSeriesTime := series[0].BucketTime
	lastSeriesTime := series[len(series)-1].BucketTime
	if valid[0].Time > firstSeriesTime {
		return nil, fmt.Errorf("%w: BTC 历史价格起始时间晚于组合首点，无法计算 BTC 本位净值", ErrBTCPricesUnavailable)
	}
	if lastSeriesTime-valid[len(valid)-1].Time > maxBTCPriceStalenessMS {
		return nil, fmt.Errorf("%w: BTC 历史价格未覆盖至最新时间点，无法计算 BTC 本位净值", ErrBTCPricesUnavailable)
	}

	out := make([]NAVPoint, len(series))
	priceIdx := 0
	for priceIdx+1 < len(valid) && valid[priceIdx+1].Time <= firstSeriesTime {
		priceIdx++
	}
	basePrice, err := decimalFromPositiveFloat(valid[priceIdx].Close)
	if err != nil {
		return nil, err
	}

	for i, pt := range series {
		for priceIdx+1 < len(valid) && valid[priceIdx+1].Time <= pt.BucketTime {
			priceIdx++
		}
		currPrice, err := decimalFromPositiveFloat(valid[priceIdx].Close)
		if err != nil {
			return nil, err
		}
		// nav_btc = nav * basePrice / currPrice
		btcNAV := RoundHalfUp(pt.NAV.Mul(basePrice).Div(currPrice), navDecimalScale)
		if btcNAV.Cmp(decimalZero) <= 0 {
			return nil, fmt.Errorf("%w: BTC 本位净值计算下溢", ErrBTCPricesUnavailable)
		}
		pt.NAV = btcNAV
		out[i] = pt
	}
	return out, nil
}

func decimalFromPositiveFloat(v float64) (shared.Decimal, error) {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return decimalZero, fmt.Errorf("%w: 无效的 BTC 价格 %v", ErrBTCPricesUnavailable, v)
	}
	d, err := shared.ParseDecimal(strconv.FormatFloat(v, 'f', -1, 64))
	if err != nil || d.Cmp(decimalZero) <= 0 {
		return decimalZero, fmt.Errorf("%w: 无效的 BTC 价格 %v", ErrBTCPricesUnavailable, v)
	}
	return d, nil
}

// DownsampleCurve 按图表桶宽（毫秒）抽点：每桶保留最后一点，同时强制保留首点、末点与所有口径重置点。
func DownsampleCurve(series []NAVPoint, bucketMS int64) []NAVPoint {
	if len(series) <= 2 || bucketMS <= minuteBucketMS {
		return append([]NAVPoint(nil), series...)
	}
	out := make([]NAVPoint, 0, len(series))
	var currentBucket int64
	hasBucket := false
	var bucketLast NAVPoint

	flush := func() {
		if !hasBucket {
			return
		}
		if len(out) == 0 || out[len(out)-1].BucketTime != bucketLast.BucketTime {
			out = append(out, bucketLast)
		}
		hasBucket = false
	}

	for i, pt := range series {
		if i == 0 {
			out = append(out, pt)
			continue
		}
		b := pt.BucketTime / bucketMS
		if hasBucket && b != currentBucket {
			flush()
		}
		if pt.Reset {
			flush()
			out = append(out, pt)
			continue
		}
		currentBucket = b
		bucketLast = pt
		hasBucket = true
	}
	flush()
	last := series[len(series)-1]
	if len(out) == 0 || out[len(out)-1].BucketTime != last.BucketTime {
		out = append(out, last)
	}
	return out
}

// ChartBucketMS 根据展示时间跨度与最大点数上限（3000）计算图表抽点桶宽（毫秒）。
func ChartBucketMS(startMS, endMS int64) int64 {
	const (
		fineSpanMS    = int64(2 * 24 * time.Hour / time.Millisecond)
		defaultSpanMS = int64(30 * 24 * time.Hour / time.Millisecond)
		quarterHourMS = int64(15 * time.Minute / time.Millisecond)
		hourMS        = int64(time.Hour / time.Millisecond)
		fitBuckets    = 3000 - 3
	)
	span := endMS - startMS
	if span <= 0 {
		return minuteBucketMS
	}
	bucket := minuteBucketMS
	switch {
	case span > defaultSpanMS:
		bucket = hourMS
	case span > fineSpanMS:
		bucket = quarterHourMS
	}
	if fit := (span + fitBuckets - 1) / fitBuckets; fit > bucket {
		return fit
	}
	return bucket
}
