package performance

import (
	"context"
	"math"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func d(s string) shared.Decimal { return shared.MustDecimal(s) }

func TestComputeNAVSeries_CoreInvariants(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	min := int64(time.Minute / time.Millisecond)

	t.Run("multiple deposits and withdrawals with zero pnl keep nav=1 and pnl=0", func(t *testing.T) {
		pts := []EquitySample{
			{BucketTime: base, Equity: d("10000")},
			{BucketTime: base + min, Equity: d("15000")},
			{BucketTime: base + 2*min, Equity: d("12000")},
			{BucketTime: base + 3*min, Equity: d("25000")},
			{BucketTime: base + 4*min, Equity: d("7500")},
		}
		cfs := []CashflowSample{
			{OccurredAt: base + 10_000, Value: d("10000")},
			{OccurredAt: base + min + 50_000, Value: d("5000")}, // 发生在分钟末，仍归入本桶
			{OccurredAt: base + 2*min + 5_000, Value: d("-3000")},
			{OccurredAt: base + 3*min + 59_999, Value: d("13000")},
			{OccurredAt: base + 4*min, Value: d("-17500")},
		}
		series := ComputeNAVSeries(pts, cfs)
		require.Len(t, series, len(pts))
		for i, pt := range series {
			require.False(t, pt.Reset, "point %d", i)
			require.Zero(t, pt.NAV.Cmp(d("1")), "point %d nav=%s", i, pt.NAV.String())
		}
		ret, pnl, ok := WindowStats(series, 0, len(series)-1)
		require.True(t, ok)
		require.Zero(t, ret.Cmp(d("0")))
		require.Zero(t, pnl.Cmp(d("0")))
	})

	t.Run("full withdrawal freezes nav and later redeposit resumes smoothly", func(t *testing.T) {
		pts := []EquitySample{
			{BucketTime: base, Equity: d("10000")},        // +10000 -> nav=1.0, shares=10000
			{BucketTime: base + min, Equity: d("12000")},  // +20% -> nav=1.2
			{BucketTime: base + 2*min, Equity: d("0")},    // -12000 -> 清空，shares=0, nav 冻结在 1.2
			{BucketTime: base + 3*min, Equity: d("0")},    // 空窗期保持 1.2
			{BucketTime: base + 4*min, Equity: d("6000")}, // +6000 -> 按 1.2 发 5000 份，nav=1.2
			{BucketTime: base + 5*min, Equity: d("6600")}, // +10% -> nav=1.32
		}
		cfs := []CashflowSample{
			{OccurredAt: base + 1_000, Value: d("10000")},
			{OccurredAt: base + 2*min + 1_000, Value: d("-12000")},
			{OccurredAt: base + 4*min + 1_000, Value: d("6000")},
		}
		series := ComputeNAVSeries(pts, cfs)
		require.Equal(t, "1", series[0].NAV.String())
		require.Equal(t, "1.2", series[1].NAV.String())
		require.Equal(t, "1.2", series[2].NAV.String())
		require.Equal(t, "0", series[2].Shares.String())
		require.Equal(t, "1.2", series[3].NAV.String())
		require.Equal(t, "1.2", series[4].NAV.String())
		require.False(t, series[4].Reset)
		require.Equal(t, "1.32", series[5].NAV.String())

		ret, pnl, ok := WindowStats(series, 0, 5)
		require.True(t, ok)
		require.Equal(t, "0.32", ret.String())
		// 净盈亏 = 2000 + 600 = 2600
		require.Equal(t, "2600", pnl.String())
	})

	t.Run("missing cashflow marks reset and keeps nav finite", func(t *testing.T) {
		pts := []EquitySample{
			{BucketTime: base, Equity: d("10000")},        // 缺少初始入金 -> shares<=0 -> reset=true, nav=1
			{BucketTime: base + min, Equity: d("11000")},  // nav=1.1
			{BucketTime: base + 2*min, Equity: d("5000")}, // 超额出金 -20000 但仍有 5000 -> reset=true, nav=1.1
			{BucketTime: base + 3*min, Equity: d("5500")}, // nav=1.21
		}
		cfs := []CashflowSample{
			{OccurredAt: base + 2*min + 1_000, Value: d("-20000")},
		}
		series := ComputeNAVSeries(pts, cfs)
		require.True(t, series[0].Reset)
		require.Equal(t, "1", series[0].NAV.String())
		require.False(t, series[1].Reset)
		require.Equal(t, "1.1", series[1].NAV.String())
		require.True(t, series[2].Reset)
		require.Equal(t, "1.1", series[2].NAV.String())
		require.False(t, series[3].Reset)
		require.Equal(t, "1.21", series[3].NAV.String())
	})

	t.Run("cashflow after last point is deferred and high-frequency cashflows stay fast", func(t *testing.T) {
		pts := make([]EquitySample, 600)
		cfs := make([]CashflowSample, 0, 601)
		eq := d("10000")
		for i := range pts {
			ts := base + int64(i)*min
			// 交替小幅盈利和现金流，检验 big.Rat 不会发生位数爆炸。
			if i == 0 {
				cfs = append(cfs, CashflowSample{OccurredAt: ts + 1000, Value: eq})
			} else if i%2 == 0 {
				eq = eq.Add(d("100"))
				cfs = append(cfs, CashflowSample{OccurredAt: ts + 1000, Value: d("100")})
			} else {
				eq = eq.Mul(d("1.0001")).RoundDown(8)
			}
			pts[i] = EquitySample{BucketTime: ts, Equity: eq}
		}
		// 晚于最后一个点所在分钟桶的现金流暂不计入。
		cfs = append(cfs, CashflowSample{OccurredAt: base + int64(len(pts))*min, Value: d("999999")})
		series := ComputeNAVSeries(pts, cfs)
		require.Len(t, series, len(pts))
		require.True(t, series[len(series)-1].NAV.Float64() > 1.02 && series[len(series)-1].NAV.Float64() < 1.04)
	})

	t.Run("extreme cashflow underflow cannot zero nav or panic on subsequent cashflow", func(t *testing.T) {
		pts := []EquitySample{
			{BucketTime: base, Equity: d("10000")},
			{BucketTime: base + min, Equity: d("10000")},
			{BucketTime: base + 2*min, Equity: d("10500")},
		}
		cfs := []CashflowSample{
			{OccurredAt: base + 1000, Value: d("10000")},
			{OccurredAt: base + min + 1000, Value: d("1000000000000000000000000")},
			{OccurredAt: base + 2*min + 1000, Value: d("500")},
		}
		series := ComputeNAVSeries(pts, cfs)
		require.Len(t, series, 3)
		require.True(t, series[1].Reset, "极端大额现金流导致净值下溢时应触发口径重置并保留正净值")
		require.True(t, series[1].NAV.Cmp(decimalZero) > 0)
		require.Equal(t, "1", series[2].NAV.String())
	})

	t.Run("sub-unit residual equity freezes nav and duplicate buckets keep last", func(t *testing.T) {
		pts := []EquitySample{
			{BucketTime: base, Equity: d("9000")},
			{BucketTime: base, Equity: d("10000")}, // 同桶后者覆盖前者
			{BucketTime: base + min, Equity: d("12000")},
			{BucketTime: base + 2*min, Equity: d("0.5")}, // 0 < E < 1 视为已清空
			{BucketTime: base + 3*min, Equity: d("6000")},
		}
		cfs := []CashflowSample{
			{OccurredAt: base + 1000, Value: d("10000")},
			{OccurredAt: base + 2*min + 1000, Value: d("-11999.5")},
			{OccurredAt: base + 3*min + 1000, Value: d("6000")},
		}
		series := ComputeNAVSeries(pts, cfs)
		require.Len(t, series, 4)
		require.Equal(t, "10000", series[0].Equity.String())
		require.Equal(t, "1.2", series[2].NAV.String())
		require.Equal(t, "0", series[2].Shares.String())
		require.Equal(t, "1.2", series[3].NAV.String())
	})

	t.Run("downsampled first bucket profit keeps ReturnAll consistent with CurrentNAV", func(t *testing.T) {
		dayMS := int64(24 * time.Hour / time.Millisecond)
		// 降采样后首点为 Day 0 23:59，已经包含首日 +800 盈利。
		pts := []EquitySample{
			{BucketTime: base + dayMS - min, Equity: d("10800")},
			{BucketTime: base + 2*dayMS - min, Equity: d("15000")},
		}
		cfs := []CashflowSample{
			{OccurredAt: base + 1000, Value: d("10000")},
		}
		series := ComputeNAVSeries(pts, cfs)
		require.False(t, series[0].Reset)
		require.Equal(t, "1.08", series[0].NAV.String())
		require.Equal(t, "1.5", series[1].NAV.String())

		periods := ComputePeriodReturns(series)
		var all PeriodReturn
		for _, p := range periods {
			if p.Period == "all" {
				all = p
			}
		}
		require.NotNil(t, all.ReturnRate)
		require.Equal(t, "0.5", all.ReturnRate.String(), "ReturnAll 应与 CurrentNAV-1 一致")
		require.NotNil(t, all.NetPnL)
		require.Equal(t, "5000", all.NetPnL.String(), "不应丢失首桶 800 盈利")

		// 单点降采样首桶同样保留首桶盈亏。
		singlePeriods := ComputePeriodReturns(series[:1])
		for _, p := range singlePeriods {
			if p.Period == "all" {
				require.Equal(t, "0.08", p.ReturnRate.String())
				require.Equal(t, "800", p.NetPnL.String())
			}
		}

		// 首点缺少初始入账（Reset=true）时回退从 series[0] 起算，避免将初始本金算成盈利。
		resetSeries := ComputeNAVSeries(pts, nil)
		require.True(t, resetSeries[0].Reset)
		ret, pnl, ok := FullHistoryStats(resetSeries, 1)
		require.True(t, ok)
		require.Equal(t, "4200", pnl.String())
		require.InDelta(t, 15000.0/10800.0-1.0, ret.Float64(), 1e-12)
	})
}

func TestMergeMemberSeries_AccountTransferAndMidwayJoin(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	min := int64(time.Minute / time.Millisecond)

	// 场景 1：把执行账户从标签内的组合 A 移到组合 B（A 刷新为 0 并记 -10000，B 刷新为 10000 并记 +10000），
	// 标签合计权益不翻倍且净值恒连续。
	memberPts := map[string][]EquitySample{
		"la-a": {
			{BucketTime: base, Equity: d("10000")},
			{BucketTime: base + min, Equity: d("11000")}, // 盈利 +10%
			{BucketTime: base + 2*min, Equity: d("0")},   // 移出账号刷新为 0
		},
		"la-b": {
			{BucketTime: base + 2*min, Equity: d("11000")}, // 移入账号刷新为 11000
			{BucketTime: base + 3*min, Equity: d("12100")}, // 再盈利 +10%
		},
	}
	cfs := []CashflowSample{
		{OccurredAt: base + 1000, Value: d("10000")},
		{OccurredAt: base + 2*min + 1000, Value: d("-11000")}, // A 移出
		{OccurredAt: base + 2*min + 2000, Value: d("11000")},  // B 移入，同标签内抵消
	}
	merged := MergeMemberSeries(memberPts)
	require.Len(t, merged, 4)
	require.Equal(t, "10000", merged[0].Equity.String())
	require.Equal(t, "11000", merged[1].Equity.String())
	require.Equal(t, "11000", merged[2].Equity.String(), "跨组合迁移不得出现合计权益翻倍")
	require.Equal(t, "12100", merged[3].Equity.String())

	series := ComputeNAVSeries(merged, cfs)
	require.Equal(t, "1", series[0].NAV.String())
	require.Equal(t, "1.1", series[1].NAV.String())
	require.Equal(t, "1.1", series[2].NAV.String())
	require.Equal(t, "1.21", series[3].NAV.String())

	// 场景 2：中途新建的组合 C 加入标签，在它的第一个点处（携带自己的 MEMBER_JOIN 现金流）标签净值连续。
	memberPts["la-c"] = []EquitySample{
		{BucketTime: base + 3*min, Equity: d("5000")},
		{BucketTime: base + 4*min, Equity: d("5500")},
	}
	cfs = append(cfs, CashflowSample{OccurredAt: base + 3*min + 1000, Value: d("5000")})
	merged2 := MergeMemberSeries(memberPts)
	series2 := ComputeNAVSeries(merged2, cfs)
	// t=3: 原 B 盈利到 12100 (NAV 1.21)，C 入组 +5000，合计 17100；
	// 注意 t=3 时 CF=+5000 按上一个点净值 1.1 发行 5000/1.1 份，t=3 的总权益 17100 含 B 在 t=2->t=3 的 +1100 盈利，曲线无跳变。
	require.Equal(t, "17100", merged2[3].Equity.String())
	require.False(t, series2[3].Reset)
	require.True(t, series2[3].NAV.Float64() > 1.1 && series2[3].NAV.Float64() < 1.22)
}

func TestMetricsDownsamplingInvarianceStockCalendarAndBTC(t *testing.T) {
	// 构造 40 天、每小时 1 个点的加密货币净值历史，对比原始 1h 序列与降采样成日线（每日最后一点）算出的指标完全一致。
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hourMS := int64(time.Hour / time.Millisecond)
	var finePts []EquitySample
	eq := 10000.0
	for day := 0; day < 40; day++ {
		dailyDrift := 0.005
		if day%5 == 2 {
			dailyDrift = -0.012
		} else if day%7 == 4 {
			dailyDrift = -0.008
		}
		for h := 0; h < 24; h++ {
			step := dailyDrift / 24.0
			eq *= 1 + step
			finePts = append(finePts, EquitySample{
				BucketTime: start.AddDate(0, 0, day).UnixMilli() + int64(h)*hourMS,
				Equity:     d(formatTestFloat(eq)),
			})
		}
	}
	cfs := []CashflowSample{{OccurredAt: start.UnixMilli(), Value: d("10000")}}
	fineSeries := ComputeNAVSeries(finePts, cfs)

	// 模拟降采样（每 24h 保留最后一点，与 store.DownsampleEquityPoints 一致）。
	var downPts []EquitySample
	for i := 23; i < len(finePts); i += 24 {
		downPts = append(downPts, finePts[i])
	}
	downSeries := ComputeNAVSeries(downPts, cfs)

	fineDaily, py1 := DailyClosePoints(fineSeries, "crypto")
	downDaily, py2 := DailyClosePoints(downSeries, "crypto")
	require.Equal(t, CryptoPeriodsPerYear, py1)
	require.Equal(t, py1, py2)
	require.Len(t, fineDaily, 40)
	require.Len(t, downDaily, 40)

	mFine, _ := ComputeMetrics(fineDaily, py1)
	mDown, _ := ComputeMetrics(downDaily, py2)
	require.Empty(t, mFine.InsufficientReason)
	require.NotNil(t, mFine.SharpeRatio)
	require.NotNil(t, mFine.SortinoRatio)
	require.NotNil(t, mFine.AnnualizedReturn)
	require.NotNil(t, mFine.AnnualizedVolatility)
	require.NotNil(t, mFine.CalmarRatio)
	require.InDelta(t, mFine.MaxDrawdown, mDown.MaxDrawdown, 1e-12, "降采样前后最大回撤必须一致")
	require.InDelta(t, *mFine.SharpeRatio, *mDown.SharpeRatio, 1e-12, "降采样前后夏普必须一致")
	require.InDelta(t, *mFine.AnnualizedReturn, *mDown.AnnualizedReturn, 1e-12, "降采样前后年化收益必须一致")

	// 日收益样本不足 30 个（20 天 => 19 个日收益样本）时年化与比率类指标必须为空并附说明。
	shortMetrics, _ := ComputeMetrics(fineDaily[:20], py1)
	require.Nil(t, shortMetrics.AnnualizedReturn)
	require.Nil(t, shortMetrics.AnnualizedVolatility)
	require.Nil(t, shortMetrics.SharpeRatio)
	require.Nil(t, shortMetrics.SortinoRatio)
	require.Nil(t, shortMetrics.CalmarRatio)
	require.NotEmpty(t, shortMetrics.InsufficientReason)
	require.NotNil(t, shortMetrics.DailyWinRate)

	// A 股、港股、美股交易日历：过滤周末与法定节假日，年化系数均为 244。
	cnLoc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	cnSeries := []NAVPoint{
		{BucketTime: time.Date(2026, 1, 1, 15, 0, 0, 0, cnLoc).UnixMilli(), NAV: d("1.0")},   // 元旦休市（周四），过滤
		{BucketTime: time.Date(2026, 1, 9, 15, 0, 0, 0, cnLoc).UnixMilli(), NAV: d("1.0")},   // 周五交易日
		{BucketTime: time.Date(2026, 1, 10, 12, 0, 0, 0, cnLoc).UnixMilli(), NAV: d("1.0")},  // 周六休市，过滤
		{BucketTime: time.Date(2026, 1, 12, 15, 0, 0, 0, cnLoc).UnixMilli(), NAV: d("1.02")}, // 周一交易日
	}
	cnDaily, cnPY := DailyClosePoints(cnSeries, "stockcn")
	require.Equal(t, StockPeriodsPerYear, cnPY)
	require.Len(t, cnDaily, 2)

	hkLoc, err := time.LoadLocation("Asia/Hong_Kong")
	require.NoError(t, err)
	hkSeries := []NAVPoint{
		{BucketTime: time.Date(2026, 2, 16, 12, 0, 0, 0, hkLoc).UnixMilli(), NAV: d("1.0")},  // 农历新年前夕，半日市交易日
		{BucketTime: time.Date(2026, 2, 17, 16, 0, 0, 0, hkLoc).UnixMilli(), NAV: d("1.01")}, // 年初一休市，过滤
	}
	hkDaily, hkPY := DailyClosePoints(hkSeries, "stockhk")
	require.Equal(t, StockPeriodsPerYear, hkPY)
	require.Len(t, hkDaily, 1)

	usLoc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	usSeries := []NAVPoint{
		{BucketTime: time.Date(2026, 1, 19, 16, 0, 0, 0, usLoc).UnixMilli(), NAV: d("1.0")},  // MLK Day 休市，过滤
		{BucketTime: time.Date(2026, 1, 20, 16, 0, 0, 0, usLoc).UnixMilli(), NAV: d("1.03")}, // 交易日
	}
	usDaily, usPY := DailyClosePoints(usSeries, "stockus")
	require.Equal(t, StockPeriodsPerYear, usPY)
	require.Len(t, usDaily, 1)

	// BTC 本位换算：支持倒序入参（内部自动排序）、极小正价格不除零，且严格校验时间覆盖。
	btcStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	btcSeries, err := ApplyBTCDenomination([]NAVPoint{
		{BucketTime: btcStart, NAV: d("1")},
		{BucketTime: btcStart + hourMS, NAV: d("1.2")},
	}, []BTCPricePoint{
		{Time: btcStart + hourMS, Close: 75000}, // 故意倒序
		{Time: btcStart, Close: 50000},
	})
	require.NoError(t, err)
	require.Equal(t, "1", btcSeries[0].NAV.String())
	require.Equal(t, "0.8", btcSeries[1].NAV.String())

	tinySeries, err := ApplyBTCDenomination([]NAVPoint{
		{BucketTime: btcStart, NAV: d("1")},
		{BucketTime: btcStart + hourMS, NAV: d("2")},
	}, []BTCPricePoint{
		{Time: btcStart, Close: 1e-15},
		{Time: btcStart + hourMS, Close: 2e-15},
	})
	require.NoError(t, err)
	require.Equal(t, "1", tinySeries[1].NAV.String())

	// 起点未覆盖（价格晚于首点）必须报错，不得用未来价回填。
	_, err = ApplyBTCDenomination([]NAVPoint{
		{BucketTime: btcStart, NAV: d("1")},
		{BucketTime: btcStart + hourMS, NAV: d("1.2")},
	}, []BTCPricePoint{
		{Time: btcStart + hourMS, Close: 75000},
	})
	require.ErrorIs(t, err, ErrBTCPricesUnavailable)

	// 终点过度滞后（>25h）必须报错，不得用陈旧价格填满尾部。
	_, err = ApplyBTCDenomination([]NAVPoint{
		{BucketTime: btcStart, NAV: d("1")},
		{BucketTime: btcStart + 48*hourMS, NAV: d("1.2")},
	}, []BTCPricePoint{
		{Time: btcStart, Close: 50000},
	})
	require.ErrorIs(t, err, ErrBTCPricesUnavailable)
}

func TestDownsampleCurveAndChartBucketMS(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	min := int64(time.Minute / time.Millisecond)

	// 构造 6000 个分钟点（超过 4 天），其中间插入一个 Reset 点。
	series := make([]NAVPoint, 6000)
	for i := range series {
		series[i] = NAVPoint{
			BucketTime: base + int64(i)*min,
			Equity:     d("10000"),
			NAV:        d("1"),
			Reset:      i == 2345,
		}
	}
	bucketMS := ChartBucketMS(series[0].BucketTime, series[len(series)-1].BucketTime)
	require.Equal(t, int64(15*time.Minute/time.Millisecond), bucketMS)
	down := DownsampleCurve(series, bucketMS)
	require.LessOrEqual(t, len(down), 3000)
	require.Equal(t, series[0].BucketTime, down[0].BucketTime, "必须保留首点")
	require.Equal(t, series[len(series)-1].BucketTime, down[len(down)-1].BucketTime, "必须保留末点")

	foundReset := false
	for i := range down {
		if i > 0 {
			require.Greater(t, down[i].BucketTime, down[i-1].BucketTime, "时间必须严格递增")
		}
		if down[i].BucketTime == series[2345].BucketTime && down[i].Reset {
			foundReset = true
		}
	}
	require.True(t, foundReset, "必须强制保留口径重置点")

	// 极长跨度（10 年）下 ChartBucketMS 仍能把点数压在 3000 以内。
	tenYearsMS := int64(3650 * 24 * time.Hour / time.Millisecond)
	longBucket := ChartBucketMS(base, base+tenYearsMS)
	require.Greater(t, longBucket, int64(time.Hour/time.Millisecond))
}

type stubBTCPrices struct {
	points []BTCPricePoint
}

func (s stubBTCPrices) BTCPrices(context.Context, int64, int64) ([]BTCPricePoint, error) {
	return s.points, nil
}

func TestPerformanceServiceLogicalAndTagEndToEnd(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	dayMS := int64(24 * time.Hour / time.Millisecond)

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一", Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-1", Name: "标签一"}))
		require.NoError(t, tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-1"}))

		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-init", LogicalAccountID: "la-1",
			Source: store.CashflowSourceMemberJoin, Asset: "USDT", Amount: "10000", Value: "10000",
			ValuationSource: store.ValuationSnapshot, OccurredAt: base + 1000, Status: store.CashflowStatusConfirmed,
		}))
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-pending", LogicalAccountID: "la-1",
			Source: store.CashflowSourceJumpSuspect, Asset: "USDT", Amount: "100", Value: "100",
			ValuationSource: store.ValuationSnapshot, OccurredAt: base + dayMS, Status: store.CashflowStatusPendingReview,
		}))
		for i, eq := range []string{"10000", "10500", "11000"} {
			ts := base + int64(i)*dayMS
			require.NoError(t, tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: ts,
				Equity: eq, AvailableFunds: eq, UsedMargin: "0", SourceTime: ts,
			}))
		}
		return nil
	}))

	svc := &Service{
		Store: s,
		BTCPrices: stubBTCPrices{points: []BTCPricePoint{
			{Time: base, Close: 50000},
			{Time: base + dayMS, Close: 55000},
			{Time: base + 2*dayMS, Close: 55000},
		}},
	}

	// 普通结算币查询。
	res, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", LogicalAccountID: "la-1"})
	require.NoError(t, err)
	require.Equal(t, "USDT", res.SettlementAsset)
	require.Equal(t, int32(1), res.PendingCashflowCount)
	require.NotNil(t, res.CurrentNAV)
	require.Equal(t, "1.1", res.CurrentNAV.String())
	require.NotNil(t, res.WindowNetPnL)
	require.Equal(t, "1000", res.WindowNetPnL.String())
	require.Len(t, res.Cashflows, 1) // 仅已确认现金流

	// BTC 本位查询：收益率为 1.1 / 1.1 - 1 = 0，且 NetPnL 置空。
	btcRes, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", TagID: "tag-1", BTCDenominated: true})
	require.NoError(t, err)
	require.True(t, btcRes.BTCDenominated)
	require.NotNil(t, btcRes.CurrentNAV)
	require.Equal(t, "1", btcRes.CurrentNAV.String())
	require.Nil(t, btcRes.WindowNetPnL)

	// 非加密货币空间拒绝 BTC 本位。
	_, err = svc.GetPerformance(ctx, Query{SpaceID: "stockcn", LogicalAccountID: "la-1", BTCDenominated: true})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	// BatchLogicalSummaries 列表摘要。
	batch, err := svc.BatchLogicalSummaries(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Equal(t, "1.1", batch["la-1"].CurrentNAV.String())
	require.Equal(t, "0.1", batch["la-1"].ReturnAll.String())
	require.Equal(t, []string{"tag-1"}, batch["la-1"].TagIDs)
	require.Equal(t, int32(1), batch["la-1"].PendingCashflowCount)

	// 空标签、空间隔离、互斥校验、BTCPrices 未配置与窗口现金流精确对齐。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-empty", Name: "空标签"}))
		// 尾后现金流（晚于末点 + 1min）：不应出现在 windowCFs。
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-after-tail", LogicalAccountID: "la-1",
			Source: store.CashflowSourceManual, Asset: "USDT", Amount: "500", Value: "500",
			ValuationSource: store.ValuationManualInput, OccurredAt: base + 2*dayMS + int64(5*time.Minute/time.Millisecond), Status: store.CashflowStatusConfirmed,
		}))
		// 首桶之前的现金流（模拟降采样后首点滞后于初始入金）：全历史查询必须包含。
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-pre-bucket", LogicalAccountID: "la-1",
			Source: store.CashflowSourceManual, Asset: "USDT", Amount: "1", Value: "1",
			ValuationSource: store.ValuationManualInput, OccurredAt: base - 10_000, Status: store.CashflowStatusConfirmed,
		}))
		return nil
	}))

	emptyRes, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", TagID: "tag-empty"})
	require.NoError(t, err)
	require.Empty(t, emptyRes.Curve)
	require.Nil(t, emptyRes.CurrentNAV)

	_, err = svc.GetPerformance(ctx, Query{SpaceID: "stockcn", LogicalAccountID: "la-1"})
	require.Error(t, err)
	_, err = svc.GetPerformance(ctx, Query{SpaceID: "crypto", LogicalAccountID: "la-1", TagID: "tag-1"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	noBTCSvc := &Service{Store: s}
	_, err = noBTCSvc.GetPerformance(ctx, Query{SpaceID: "crypto", LogicalAccountID: "la-1", BTCDenominated: true})
	require.ErrorIs(t, err, ErrBTCPricesUnavailable)

	// 全历史查询（EndTime 晚于尾后现金流）：包含 cf-pre-bucket 与 cf-init，但绝不含未生效的 cf-after-tail。
	fullWithTailEnd, err := svc.GetPerformance(ctx, Query{
		SpaceID: "crypto", LogicalAccountID: "la-1", EndTime: base + 3*dayMS,
	})
	require.NoError(t, err)
	require.Len(t, fullWithTailEnd.Cashflows, 2)
	for _, cf := range fullWithTailEnd.Cashflows {
		require.NotEqual(t, "cf-after-tail", cf.CashflowID)
	}

	// 子窗口查询 [base + 20s, base + dayMS]：窗口仅含 base+dayMS 点，归属 base 桶的 cf-init（base+1s）不应误入。
	subWin, err := svc.GetPerformance(ctx, Query{
		SpaceID: "crypto", LogicalAccountID: "la-1", StartTime: base + 20_000, EndTime: base + dayMS,
	})
	require.NoError(t, err)
	require.Len(t, subWin.Curve, 1)
	require.Empty(t, subWin.Cashflows)

	// 回撤超阈值判定与越界/NaN 阈值回退默认值校验。
	require.Equal(t, DefaultDrawdownWarningThreshold, (&Service{DrawdownWarningThreshold: 0}).drawdownThreshold())
	require.Equal(t, DefaultDrawdownWarningThreshold, (&Service{DrawdownWarningThreshold: 1.5}).drawdownThreshold())
	require.Equal(t, DefaultDrawdownWarningThreshold, (&Service{DrawdownWarningThreshold: math.NaN()}).drawdownThreshold())

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		// Day 3 权益从 11000 跌至 8800（回撤 20%）。
		ts := base + 3*dayMS
		return tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: ts,
			Equity: "8800", AvailableFunds: "8800", UsedMargin: "0", SourceTime: ts,
		})
	}))
	ddDefaultSvc := &Service{Store: s} // 默认 15%，20% 回撤超阈值
	ddRes1, err := ddDefaultSvc.GetPerformance(ctx, Query{SpaceID: "crypto", LogicalAccountID: "la-1"})
	require.NoError(t, err)
	require.Equal(t, DefaultDrawdownWarningThreshold, ddRes1.DrawdownWarningThreshold)
	require.True(t, ddRes1.DrawdownExceedsThreshold, "20% 回撤应超过默认 15% 阈值")

	ddHighSvc := &Service{Store: s, DrawdownWarningThreshold: 0.25} // 自定义 25%，20% 不超阈值
	ddRes2, err := ddHighSvc.GetPerformance(ctx, Query{SpaceID: "crypto", LogicalAccountID: "la-1"})
	require.NoError(t, err)
	require.Equal(t, 0.25, ddRes2.DrawdownWarningThreshold)
	require.False(t, ddRes2.DrawdownExceedsThreshold, "20% 回撤不应超过自定义 25% 阈值")
}

func TestFullHistoryStatsLeadingZeroEquityWithReset(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	points := []EquitySample{
		{BucketTime: base, Equity: d("0")},
		{BucketTime: base + 60_000, Equity: d("10000")},
		{BucketTime: base + 120_000, Equity: d("11000")},
	}
	series := ComputeNAVSeries(points, nil)
	require.Len(t, series, 3)
	require.False(t, series[0].Reset)
	require.True(t, series[1].Reset, "前导零权益后首次带入未入账本金应触发口径重置")
	require.False(t, series[2].Reset)

	ret, pnl, ok := FullHistoryStats(series, 2)
	require.True(t, ok)
	require.Equal(t, "0.1", ret.String(), "累计收益率应为 +10%")
	require.Equal(t, "1000", pnl.String(), "净盈亏应仅含真实盈利 1000，不得将未入账初始本金 10000 误算为盈利")
}

func formatTestFloat(v float64) string {
	r := math.Round(v*1e6) / 1e6
	return strconv.FormatFloat(r, 'f', -1, 64)
}
