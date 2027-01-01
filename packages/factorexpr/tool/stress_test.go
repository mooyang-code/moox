package tool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
)

func TestStressDelayPlusOneAndNextOpenCatchLookaheadAndBidAskBounce(t *testing.T) {
	// 1. 故意注入未来 1 根收益泄漏的因子：leak_sig(t) = r_{t->t+1} + 微小噪声，跨期收益独立。
	//    Delay 0 的 IC/RankIC 接近 1，Delay +1 必须悬崖式归零并 100% 触发红线告警。
	{
		rng := rand.New(rand.NewSource(101))
		numSubj, numDays := 20, 70
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		prices := make([][]float64, numSubj)
		rets := make([][]float64, numSubj)
		for s := 0; s < numSubj; s++ {
			prices[s] = make([]float64, numDays)
			rets[s] = make([]float64, numDays)
			prices[s][0] = 100.0
			for d := 0; d < numDays-1; d++ {
				r := 0.02 * rng.NormFloat64()
				rets[s][d] = r
				prices[s][d+1] = prices[s][d] * (1 + r)
			}
		}

		var sb strings.Builder
		sb.WriteString("data_time,subject_id,open,close,volume,leak_sig\n")
		for d := 0; d < numDays; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < numSubj; s++ {
				leak := rets[s][d] + 0.001*rng.NormFloat64()
				fmt.Fprintf(&sb, "%s,S%02d,%.6f,%.6f,1000,%.8f\n", ts, s, prices[s][d], prices[s][d], leak)
			}
		}
		dir := t.TempDir()
		csvPath := filepath.Join(dir, "leak.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: leak\n  name: 泄漏因子\n  spec: \"output: leak_sig + 0\\n\"\n"), 0o600))

		res, err := ComputeStress(StressOptions{
			Library:    libPath,
			Input:      csvPath,
			Freq:       "1d",
			Horizon:    1,
			Quantiles:  5,
			NoTrialLog: true,
		})
		require.NoError(t, err)
		require.Len(t, res.Factors, 1)
		dl := res.Factors[0].Delay
		require.NotNil(t, dl.Delay0Close.IC.RankICMean)
		require.NotNil(t, dl.Delay1Close.IC.RankICMean)
		require.Greater(t, *dl.Delay0Close.IC.RankICMean, 0.90)
		require.Less(t, math.Abs(*dl.Delay1Close.IC.RankICMean), 0.15)
		require.True(t, dl.Delay1Triggered, "未来 1 根收益泄漏必须触发 Delay +1 红线告警")
		require.NotNil(t, dl.Delay1Close.RankICDropPct)
		require.Greater(t, *dl.Delay1Close.RankICDropPct, 0.80)
	}

	// 2. 收盘价买卖价差微结构反弹幻觉：fair[t] 随机游走，open[t] = fair[t-1] 无噪声，close[t] = fair[t] * (1 + bounce[t])。
	//    短反转因子 -pct_change(close, 1) 在 close→close 上有强烈假正 IC，在 next_open→next_open 上归零并触发红线告警。
	{
		rng := rand.New(rand.NewSource(202))
		numSubj, numDays := 24, 90
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		fair := make([][]float64, numSubj)
		openPx := make([][]float64, numSubj)
		closePx := make([][]float64, numSubj)
		for s := 0; s < numSubj; s++ {
			fair[s] = make([]float64, numDays)
			openPx[s] = make([]float64, numDays)
			closePx[s] = make([]float64, numDays)
			fair[s][0] = 100.0
			openPx[s][0] = 100.0
			closePx[s][0] = 100.0 * (1 + 0.03*rng.NormFloat64())
			for d := 1; d < numDays; d++ {
				fair[s][d] = fair[s][d-1] * (1 + 0.008*rng.NormFloat64())
				openPx[s][d] = fair[s][d-1]
				closePx[s][d] = fair[s][d] * (1 + 0.03*rng.NormFloat64())
			}
		}
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,open,close\n")
		for d := 0; d < numDays; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < numSubj; s++ {
				fmt.Fprintf(&sb, "%s,S%02d,%.6f,%.6f\n", ts, s, openPx[s][d], closePx[s][d])
			}
		}
		dir := t.TempDir()
		csvPath := filepath.Join(dir, "bounce.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: rev1\n  name: 单期反转\n  spec: \"output: -pct_change(close, 1)\\n\"\n"), 0o600))

		res, err := ComputeStress(StressOptions{
			Library:    libPath,
			Input:      csvPath,
			Freq:       "1d",
			Horizon:    1,
			Quantiles:  4,
			NoTrialLog: true,
		})
		require.NoError(t, err)
		dl := res.Factors[0].Delay
		require.Equal(t, "open", dl.OpenCol)
		require.NotNil(t, dl.Delay0Close.IC.RankICMean)
		require.NotNil(t, dl.Delay0NextOpen.IC.RankICMean)
		require.Greater(t, *dl.Delay0Close.IC.RankICMean, 0.40)
		require.Less(t, math.Abs(*dl.Delay0NextOpen.IC.RankICMean), 0.12)
		require.True(t, dl.NextOpenTriggered, "收盘价微结构反弹幻觉必须在 next_open→next_open 下触发红线告警")
	}
}

func TestStressDeMagnitudeCatchesSingleExtremeOutlier(t *testing.T) {
	// 仅靠 1 只极端暴涨股撑起收益的合成因子，无论极值是否拉偏均值，去量级压测必须立即触发红线告警；
	// 同时对照全截面稳定线性因子，验证去量级压测不误报。
	for _, tc := range []struct {
		name       string
		outlierSig float64
		normalSpan float64
		expectTrig bool
	}{
		{name: "中等极值不拉偏均值_rank与sign_demean均崩塌", outlierSig: 60.0, normalSpan: 15.0, expectTrig: true},
		{name: "超大极值拉偏均值_rank与sign_median均崩塌", outlierSig: 10000.0, normalSpan: 1.0, expectTrig: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(303))
			numSubj, numDays := 30, 80
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

			prices := make([][]float64, numSubj)
			sigs := make([][]float64, numSubj)
			for s := 0; s < numSubj; s++ {
				prices[s] = make([]float64, numDays)
				sigs[s] = make([]float64, numDays)
				prices[s][0] = 100.0
			}
			for d := 0; d < numDays; d++ {
				// 每天轮换 1 只极端暴涨股（避免固定单股复利爆炸），其余 29 只均为纯噪声。
				star := d % numSubj
				for s := 0; s < numSubj; s++ {
					if s == star {
						sigs[s][d] = tc.outlierSig
					} else {
						sigs[s][d] = (2.0*float64(s)/float64(numSubj) - 1.0) * tc.normalSpan
					}
					if d+1 < numDays {
						r := 0.03 * rng.NormFloat64()
						if s == star {
							r = 0.08 + 0.005*rng.NormFloat64()
						}
						prices[s][d+1] = prices[s][d] * (1 + r)
					}
				}
			}

			var sb strings.Builder
			sb.WriteString("data_time,subject_id,close,sig\n")
			for d := 0; d < numDays; d++ {
				ts := start.AddDate(0, 0, d).Format(time.RFC3339)
				for s := 0; s < numSubj; s++ {
					fmt.Fprintf(&sb, "%s,S%02d,%.6f,%.6f\n", ts, s, prices[s][d], sigs[s][d])
				}
			}
			dir := t.TempDir()
			csvPath := filepath.Join(dir, "outlier.csv")
			libPath := filepath.Join(dir, "lib.yaml")
			require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
			require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: star\n  name: 单股撑起因子\n  spec: \"output: sig + 0\\n\"\n"), 0o600))

			res, err := ComputeStress(StressOptions{
				Library:    libPath,
				Input:      csvPath,
				Freq:       "1d",
				Horizon:    1,
				Quantiles:  5,
				NoTrialLog: true,
			})
			require.NoError(t, err)
			dm := res.Factors[0].DeMagnitude
			require.True(t, dm.Triggered, "仅靠单只极端暴涨股撑起收益必须触发去量级红线告警，variants=%+v", dm.Variants)
			require.Contains(t, dm.Message, "疑似依赖少数极端标的")
			require.Equal(t, tc.expectTrig, dm.Triggered)
			// 验证 sign_median 在两种极值形态下均显著崩塌 > 40%。
			var signMed *DeMagnitudeVariant
			for i := range dm.Variants {
				if dm.Variants[i].Name == "sign_median" {
					signMed = &dm.Variants[i]
				}
			}
			require.NotNil(t, signMed)
			require.NotNil(t, signMed.Portfolio)
			require.NotNil(t, signMed.Portfolio.SharpeDropVsRawPct)
			require.Greater(t, *signMed.Portfolio.SharpeDropVsRawPct, 0.40)
		})
	}
}

func TestStressParamScanSubUniverseNeutralizationAndTrialLedgerOverfit(t *testing.T) {
	// 构造含 20 标的 × 80 天的数据集，覆盖：
	// 1) 参数 ±20% 邻域扫描（window=20 -> [16,18,20,22,24] 与 --param window=30 -> [24,27,30,33,36]）；
	// 2) Sub-universe 流动性收缩（仅低成交额微盘股有预测力，高流动性 Top 50%/30% 崩塌触发告警）；
	// 3) 分组中性化切换（纯行业/市值偏置信号在对应中性化下 RankIC 坍塌触发告警）；
	// 4) 本地 JSONL 试验次数账本累计超过 50 次时报告头部标红告警，且 DSR 随 M 递增严格下降。
	rng := rand.New(rand.NewSource(404))
	numSubj, numDays := 20, 80
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	groups := []string{"科技", "金融"}
	dayIndSign := make([]float64, numDays)
	for d := 0; d < numDays; d++ {
		if rng.Intn(2) == 0 {
			dayIndSign[d] = 1
		} else {
			dayIndSign[d] = -1
		}
	}

	prices := make([][]float64, numSubj)
	microSig := make([][]float64, numSubj)
	indSig := make([][]float64, numSubj)
	for s := 0; s < numSubj; s++ {
		prices[s] = make([]float64, numDays)
		microSig[s] = make([]float64, numDays)
		indSig[s] = make([]float64, numDays)
		prices[s][0] = 100.0
	}
	for d := 0; d < numDays; d++ {
		for s := 0; s < numSubj; s++ {
			// s=0..9 为高流动性大盘股（amount=1e8, circ_mv=1e10），s=10..19 为低流动性微盘股（amount=1e5, circ_mv=1e8）。
			ms := rng.NormFloat64()
			microSig[s][d] = ms
			indDir := dayIndSign[d]
			if s%2 == 1 {
				indDir = -indDir
			}
			indSig[s][d] = indDir + 1e-3*rng.NormFloat64()

			if d+1 < numDays {
				r := 0.01*indDir + 0.012*rng.NormFloat64()
				if s >= 10 {
					// 仅微盘股具备 micro_sig 的强预测力；大盘股无信号。
					r += 0.025 * ms
				}
				prices[s][d+1] = prices[s][d] * (1 + r)
			}
		}
	}

	var sb strings.Builder
	sb.WriteString("data_time,subject_id,open,close,amount,circ_mv,sw_l1,micro_sig,ind_sig\n")
	for d := 0; d < numDays; d++ {
		ts := start.AddDate(0, 0, d).Format(time.RFC3339)
		for s := 0; s < numSubj; s++ {
			amt := 1e8 + float64(numSubj-s)*1e6
			capVal := 1e10 + float64(numSubj-s)*1e8
			if s >= 10 {
				amt = 1e5 + float64(numSubj-s)*1e3
				capVal = 1e8 + float64(numSubj-s)*1e6
			}
			fmt.Fprintf(&sb, "%s,STK%02d,%.6f,%.6f,%.1f,%.1f,%s,%.6f,%.6f\n",
				ts, s, prices[s][d], prices[s][d], amt, capVal, groups[s%2], microSig[s][d], indSig[s][d])
		}
	}

	dir := t.TempDir()
	csvPath := filepath.Join(dir, "market.csv")
	libPath := filepath.Join(dir, "lib.yaml")
	require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
	libYAML := `- factor_id: micro_alpha
  name: 微盘因子
  spec: |
    output: micro_sig + 0
- factor_id: ind_only
  name: 行业偏置因子
  spec: |
    output: ind_sig + 0
- factor_id: ma_param
  name: 均线参数因子
  spec: |
    params: {window: {type: int, min: 2, max: 60, default: 20}}
    output: close / ts_mean(close, window) - 1
`
	require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o600))

	// A. 预置 50 条历史试验记录，第 51 次运行必须触发 >50 次过拟合红线告警。
	ledgerPath := filepath.Join(dir, "trials.jsonl")
	var ledgerBuf strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&ledgerBuf, `{"timestamp":"2026-01-01T00:00:00Z","idea_id":"micro_idea","factor_id":"micro_alpha","output_name":"micro_alpha","horizon":1,"sample_size":50}`+"\n")
	}
	fmt.Fprintf(&ledgerBuf, `{"timestamp":"2026-01-01T00:00:00Z","idea_id":"other_idea","factor_id":"x","output_name":"x","horizon":1,"sample_size":50}`+"\n")
	require.NoError(t, os.WriteFile(ledgerPath, []byte(ledgerBuf.String()), 0o600))

	resMicro, err := ComputeStress(StressOptions{
		Library:      libPath,
		FactorIDs:    []string{"micro_alpha"},
		Input:        csvPath,
		Freq:         "1d",
		Horizon:      1,
		Quantiles:    4,
		GroupCol:     "sw_l1",
		IdeaID:       "micro_idea",
		TrialLogPath: ledgerPath,
	})
	require.NoError(t, err)
	require.Len(t, resMicro.Factors, 1)
	fMicro := resMicro.Factors[0]

	// 验证 Sub-universe 流动性收缩压测：Full = 20, Top 50% = 10, Top 30% = 6，且大盘无信号导致告警。
	require.Equal(t, "amount", fMicro.SubUniverse.LiquidityMetric)
	require.Len(t, fMicro.SubUniverse.Tiers, 3)
	require.InDelta(t, 20.0, fMicro.SubUniverse.Tiers[0].AvgUniverseSize, 1e-9)
	require.InDelta(t, 10.0, fMicro.SubUniverse.Tiers[1].AvgUniverseSize, 1e-9)
	require.InDelta(t, 6.0, fMicro.SubUniverse.Tiers[2].AvgUniverseSize, 1e-9)
	require.True(t, fMicro.SubUniverse.Triggered, "仅微盘有效的因子在 Top 50%/30% 收缩下必须触发红线告警")

	// 验证试验账本与 50 次红线告警。
	require.Equal(t, "micro_idea", fMicro.TrialDSR.IdeaID)
	require.Equal(t, 50, fMicro.TrialDSR.PriorTrials)
	require.Equal(t, 51, fMicro.TrialDSR.TotalTrials)
	require.True(t, fMicro.TrialDSR.OverfitTriggered)
	require.True(t, fMicro.TrialDSR.TrialLogWritten)
	require.NotNil(t, fMicro.TrialDSR.Stats.DSR)
	require.NotEmpty(t, resMicro.Warnings)
	require.Contains(t, resMicro.Warnings[0], "已超 50 次调参过拟合警戒线")

	// 验证账本追加落盘正确（原 51 行 + 新增 1 行 = 52 行）。
	rawLedger, err := os.ReadFile(ledgerPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(rawLedger)), "\n")
	require.Len(t, lines, 52)

	// 验证 DSR 与 ZScore 随显式 --trials 严格单调下降（在中等夏普的 ma_param 上，DSR 未饱和至 1.0）。
	rM1, err := ComputeStress(StressOptions{Library: libPath, FactorIDs: []string{"ma_param"}, Input: csvPath, Freq: "1d", Quantiles: 4, NoTrialLog: true, Trials: 1})
	require.NoError(t, err)
	rM20, err := ComputeStress(StressOptions{Library: libPath, FactorIDs: []string{"ma_param"}, Input: csvPath, Freq: "1d", Quantiles: 4, NoTrialLog: true, Trials: 20})
	require.NoError(t, err)
	rM200, err := ComputeStress(StressOptions{Library: libPath, FactorIDs: []string{"ma_param"}, Input: csvPath, Freq: "1d", Quantiles: 4, NoTrialLog: true, Trials: 200})
	require.NoError(t, err)
	require.Greater(t, *rM1.Factors[0].TrialDSR.Stats.DSR, *rM20.Factors[0].TrialDSR.Stats.DSR)
	require.Greater(t, *rM20.Factors[0].TrialDSR.Stats.DSR, *rM200.Factors[0].TrialDSR.Stats.DSR)
	require.Greater(t, *rM1.Factors[0].TrialDSR.Stats.ZScore, *rM20.Factors[0].TrialDSR.Stats.ZScore)
	require.Greater(t, *rM20.Factors[0].TrialDSR.Stats.ZScore, *rM200.Factors[0].TrialDSR.Stats.ZScore)

	// B. 验证分组中性化切换测试：纯行业偏置因子在 industry 中性化下 RankIC 坍塌触发告警。
	resInd, err := ComputeStress(StressOptions{
		Library:    libPath,
		FactorIDs:  []string{"ind_only"},
		Input:      csvPath,
		Freq:       "1d",
		Quantiles:  4,
		GroupCol:   "sw_l1",
		NoTrialLog: true,
	})
	require.NoError(t, err)
	neut := resInd.Factors[0].Neutralization
	require.Len(t, neut.Modes, 3)
	require.Equal(t, "none", neut.Modes[0].Mode)
	require.Equal(t, "industry", neut.Modes[1].Mode)
	require.Equal(t, "size_bucket", neut.Modes[2].Mode)
	require.Equal(t, "circ_mv", neut.Modes[2].Basis)
	require.True(t, neut.Triggered, "纯行业偏置因子在行业中性化后 RankIC 应大幅坍塌")

	// C. 验证参数 ±20% 邻域扰动扫描（默认 window=20 -> [16,18,20,22,24]，--param window=30 -> [24,27,30,33,36]）。
	resParam, err := ComputeStress(StressOptions{
		Library:    libPath,
		FactorIDs:  []string{"ma_param"},
		Input:      csvPath,
		Freq:       "1d",
		Quantiles:  4,
		NoTrialLog: true,
	})
	require.NoError(t, err)
	ps := resParam.Factors[0].ParamScan
	require.Empty(t, ps.SkippedReason)
	require.Len(t, ps.Params, 1)
	require.Equal(t, "window", ps.Params[0].ParamName)
	require.Equal(t, 20.0, ps.Params[0].BaseValue)
	var gotVals []float64
	baseCount := 0
	for _, pt := range ps.Params[0].Points {
		gotVals = append(gotVals, pt.Value)
		if pt.IsBase {
			baseCount++
			require.Equal(t, 20.0, pt.Value)
		}
	}
	require.Equal(t, []float64{16, 18, 20, 22, 24}, gotVals)
	require.Equal(t, 1, baseCount)
	require.NotNil(t, ps.Params[0].SharpeMin)
	require.NotNil(t, ps.Params[0].SharpeMean)
	require.NotNil(t, ps.Params[0].SharpeSpread)

	resParam30, err := ComputeStress(StressOptions{
		Library:    libPath,
		FactorIDs:  []string{"ma_param"},
		Input:      csvPath,
		Freq:       "1d",
		Quantiles:  4,
		Params:     []string{"ma_param.window=30"},
		NoTrialLog: true,
	})
	require.NoError(t, err)
	var gotVals30 []float64
	for _, pt := range resParam30.Factors[0].ParamScan.Params[0].Points {
		gotVals30 = append(gotVals30, pt.Value)
	}
	require.Equal(t, []float64{24, 27, 30, 33, 36}, gotVals30)

	// D. 验证 Markdown 与 JSON 渲染，以及损坏账本报错拦截。
	var mdBuf, jsonBuf bytes.Buffer
	require.NoError(t, writeStressOutput(resMicro, "markdown", "", &mdBuf))
	require.Contains(t, mdBuf.String(), "离线因子鲁棒性压力测试报告")
	require.Contains(t, mdBuf.String(), "已超 50 次调参过拟合警戒线")
	require.Contains(t, mdBuf.String(), "Deflated Sharpe Ratio")
	require.NoError(t, writeStressOutput(resMicro, "json", "", &jsonBuf))
	var parsed StressResult
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &parsed))
	require.Equal(t, 51, parsed.Factors[0].TrialDSR.TotalTrials)

	badLedger := filepath.Join(dir, "bad.jsonl")
	require.NoError(t, os.WriteFile(badLedger, []byte("{bad json\n"), 0o600))
	_, err = ComputeStress(StressOptions{
		Library:      libPath,
		FactorIDs:    []string{"micro_alpha"},
		Input:        csvPath,
		Freq:         "1d",
		Quantiles:    4,
		TrialLogPath: badLedger,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "解析试验账本")
}

func TestStressNoLookaheadInTrailingLiquidity(t *testing.T) {
	// 1. 验证滚动流动性均值严格只使用 <= t 的历史数据，且真实行的 0 成交计入分母（只跳过 NaN）：
	//    S0 在 t=0..18 均为 0、t=19 为 1000 -> 均额 50；S1 每期 100 -> 均额 100，S1 必须高于 S0。
	liq := [][]float64{
		{10, 10, 1_000_000}, // S0 在 t=2 暴涨，t=0/t=1 排在后面
		{100, 100, 100},     // S1 在 t=0/t=1 领先
	}
	tr := buildTrailingMeanLiquidity(liq, 20)
	require.InDelta(t, 10.0, tr[0][0], 1e-12)
	require.InDelta(t, 10.0, tr[0][1], 1e-12)
	require.InDelta(t, (10.0+10.0+1_000_000.0)/3.0, tr[0][2], 1e-9)
	require.InDelta(t, 100.0, tr[1][1], 1e-12)

	zeroVsSteady := make([][]float64, 2)
	zeroVsSteady[0] = make([]float64, 20)
	zeroVsSteady[1] = make([]float64, 20)
	for i := 0; i < 20; i++ {
		zeroVsSteady[0][i] = 0
		zeroVsSteady[1][i] = 100
	}
	zeroVsSteady[0][19] = 1000
	trZero := buildTrailingMeanLiquidity(zeroVsSteady, 20)
	require.InDelta(t, 50.0, trZero[0][19], 1e-12, "真实行 0 成交必须计入分母")
	require.InDelta(t, 100.0, trZero[1][19], 1e-12)
	require.Greater(t, trZero[1][19], trZero[0][19])

	// 2. window > 64 双栈纯加法滑窗：t=0 出现 1e18 极值后滑出窗口，绝不能发生 1e18 + 100 - 1e18 == 0 抵消。
	longLiq := [][]float64{make([]float64, 80)}
	longLiq[0][0] = 1e18
	for i := 1; i < 80; i++ {
		longLiq[0][i] = 100
	}
	trLong := buildTrailingMeanLiquidity(longLiq, 70)
	require.InDelta(t, 100.0, trLong[0][70], 1e-9, "1e18 滑出 70 期窗口后均值必须精确回到 100，不得因浮点减法归零")
	require.InDelta(t, 100.0, trLong[0][79], 1e-9)
}

func TestStressRound2RegressionsAndMutationGuards(t *testing.T) {
	// 1. 尺度不变性（1 / circ_mv，量级 1e-14）与健康全截面线性因子不误报；
	//    1x 连续配权手算核对（总敞口 1x、空头停牌重归一、跳过步平仓换手、爆仓冻结）与去量级爆仓变体必须告警。
	{
		// 1a) 1x 连续配权精确手算：4 标的 S0..S3，信号 [-3, -1, +1, +3]，均值 0，跨度 6：
		//     t=0: S0 停牌 (ret=NaN)，幸存空头仅 S1 -> w_S1 = -0.5；多头 S2(+1/4*0.5=+0.125), S3(+3/4*0.5=+0.375)；
		//          ret = [NaN, 0.02, 0.04, 0.12] -> portRet = -0.5*0.02 + 0.125*0.04 + 0.375*0.12 = -0.01 + 0.005 + 0.045 = 0.04（若总敞口错成 2x 则为 0.08！）。
		//     t=1: 全常信号 [1,1,1,1] -> 空仓跳过 0 收益，平仓 traded=1.0（单边换手 0.5）。
		//     t=2: 信号 [-1, -1, +1, +1]，ret = [0, 0, 0.02, 0.02] -> portRet = 0.01，重开 traded=1.0（单边换手 0.5）。
		sig := [][]float64{{-3, 1, -1}, {-1, 1, -1}, {1, 1, 1}, {3, 1, 1}}
		ret := [][]float64{{math.NaN(), 0, 0}, {0.02, 0, 0}, {0.04, 0, 0.02}, {0.12, 0, 0.02}}
		p1x := computeSignalWeightedLongShort(sig, ret, []int{0, 1, 2, 3}, 3, 1, 252)
		require.NotNil(t, p1x)
		require.Equal(t, 2, p1x.Periods)
		require.Equal(t, 3, p1x.ElapsedPeriods)
		require.Equal(t, 1, p1x.SkippedPeriods)
		require.InDelta(t, 1.04*1.01-1.0, p1x.TotalReturn, 1e-12, "必须严格为 1x 总敞口且空头停牌后重归一到 -0.5")
		require.NotNil(t, p1x.AvgTurnover)
		require.InDelta(t, 0.5, *p1x.AvgTurnover, 1e-12)
		require.NotNil(t, p1x.GrossMarginBps)
		require.InDelta(t, (0.05/3.0)*10000.0, *p1x.GrossMarginBps, 1e-9)

		// 尺度不变性：将同一信号缩放 1e-14 倍，1x 组合收益与权重完全一致。
		tinySig := make([][]float64, 4)
		for s := range sig {
			tinySig[s] = make([]float64, 3)
			for ti := range sig[s] {
				tinySig[s][ti] = sig[s][ti] * 1e-14
			}
		}
		pTiny := computeSignalWeightedLongShort(tinySig, ret, []int{0, 1, 2, 3}, 3, 1, 252)
		require.NotNil(t, pTiny, "1e-14 量级信号不得因绝对阈值退化为 nil")
		require.InDelta(t, p1x.TotalReturn, pTiny.TotalReturn, 1e-12)

		// 1b) 1x 组合爆仓冻结 + 去量级变体爆仓告警：
		//     raw 组合给极端安全股 S0(sig=+1000, ret=+2%) 0.5 权，空头分散在 S1..S9（其中 S1 暴涨 +400% 但权重仅 -0.055 -> raw 不爆仓且正夏普）；
		//     去量级变体 rank / sign_median 均摊多头并大幅提高 S1 权重或反转敞口，或者让其中一只权重致爆仓 -> 必须触发告警！
		nSubj, nBars := 6, 15
		bSig := make([][]float64, nSubj)
		bRet := make([][]float64, nSubj)
		bucket := []int{0, 1, 2, 3, 4, 5}
		for s := 0; s < nSubj; s++ {
			bSig[s] = make([]float64, nBars)
			bRet[s] = make([]float64, nBars)
			for ti := 0; ti < nBars; ti++ {
				if s == 0 {
					bSig[s][ti] = 1000.0
					bRet[s][ti] = 0.05 + 0.005*float64(ti%3)
				} else if s == 1 {
					bSig[s][ti] = 10.0 // raw 居中后 d = 10 - 168 = -158（分摊 1/5）；sign_median 中进入多头(+0.5/3)但设为暴跌 -700%
					bRet[s][ti] = 0.01
					if ti == 0 {
						bRet[s][ti] = -7.0 // 在 sign_median/rank 多头中令组合当期亏损 > 100% 爆仓，在 raw 空头中反而大赚！
					}
				} else {
					bSig[s][ti] = float64(s) - 10.0
					bRet[s][ti] = -0.01 + 0.002*float64(ti%2)
				}
			}
		}
		dmBankrupt := evaluateDeMagnitudeStress(bSig, bRet, [][]int{bucket}, bucket, nBars, 1, 0, 252)
		require.True(t, dmBankrupt.Triggered, "去量级变体爆仓必须触发红线告警")
		require.Contains(t, dmBankrupt.Message, "爆仓")

		// 1c) 健康全截面线性因子反例：30 标的 × 60 期，收益与全截面信号线性正相关，去量级不得误报。
		rng := rand.New(rand.NewSource(707))
		hSubj, hBars := 30, 60
		hSig := make([][]float64, hSubj)
		hRet := make([][]float64, hSubj)
		hBucket := make([]int, hSubj)
		for s := 0; s < hSubj; s++ {
			hSig[s] = make([]float64, hBars)
			hRet[s] = make([]float64, hBars)
			hBucket[s] = s
			for ti := 0; ti < hBars; ti++ {
				sv := float64(s) - float64(hSubj-1)/2.0 + 0.5*rng.NormFloat64()
				hSig[s][ti] = sv
				hRet[s][ti] = 0.0015*sv + 0.01*rng.NormFloat64()
			}
		}
		dmHealthy := evaluateDeMagnitudeStress(hSig, hRet, [][]int{hBucket}, hBucket, hBars, 1, 0, 252)
		require.False(t, dmHealthy.Triggered, "健康全截面线性因子去量级压测不应误报红线，msg=%s", dmHealthy.Message)
	}

	// 2. next_open 严格使用 open[t+1]→open[t+1+h] 且应用 adj_factor（含除权日 10 送 10）；
	//    同时测试双告警独立输出（delay_plus1 + next_open 不互斥覆盖）。
	{
		// 4 标的，H=2，第 2 日（t=2）全市场 10 送 10（未复权 open 减半、adj_factor 翻倍），验证复权 open 收益精确无误。
		effOpen := [][]float64{
			{100, 100, 110, 121, 133.1}, // t=0: open[1]=100 -> open[3]=121 => +0.21
			{100, 100, 100, 100, 100},
		}
		realP := [][]bool{{true, true, true, true, true}, {true, true, true, true, true}}
		rNO := buildNextOpenForwardReturns(effOpen, realP, 2)
		require.InDelta(t, 0.21, rNO[0][0], 1e-12, "H=2 的 next_open 必须取 open[t+1]->open[t+3]")
		require.InDelta(t, 0.21, rNO[0][1], 1e-12)
		require.True(t, math.IsNaN(rNO[0][2]), "t+1+h 超界必须为 NaN")

		// 端到端验证 adj_factor 施加于 open：第 10 日对 S0..S5 除权（open/close 减半，adj_factor 翻倍），
		// 真实复权收益与信号完全一致，若 open 漏复权则第 9 日 next_open 暴跌 -50% 破坏 IC。
		dir := t.TempDir()
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,open,close,adj_factor,sig\n")
		for d := 0; d < 25; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < 6; s++ {
				adj := 1.0
				if d >= 10 {
					adj = 2.0
				}
				// 真实复权价按 (1 + 0.01*(s+1))^d 增长，S0..S5 排序稳定单调
				truePx := 100.0 * math.Pow(1.0+0.01*float64(s+1), float64(d))
				rawPx := truePx / adj
				fmt.Fprintf(&sb, "%s,S%d,%.6f,%.6f,%.1f,%d\n", ts, s, rawPx, rawPx, adj, s)
			}
		}
		csvPath := filepath.Join(dir, "split_open.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: f\n  name: f\n  spec: \"output: sig + 0\\n\"\n"), 0o600))
		resSplit, err := ComputeStress(StressOptions{
			Library: libPath, Input: csvPath, Freq: "1d", Horizon: 1, Quantiles: 3, AdjCol: "adj_factor", NoTrialLog: true,
		})
		require.NoError(t, err)
		require.NotNil(t, resSplit.Factors[0].Delay.Delay0NextOpen.IC.RankICMean)
		require.InDelta(t, 1.0, *resSplit.Factors[0].Delay.Delay0NextOpen.IC.RankICMean, 1e-12, "open 必须应用 adj_factor 后复权")
	}

	// 3. 零噪声纯行业因子 & 零噪声纯市值分桶因子（中性化后截面方差归零）必须 100% 触发中性化告警；
	//    动态规模分桶标签（6 标的 -> 3 桶，而非写死 5 桶）；
	//    健康高广度因子（120 标的 × 150 期）在广度折算红线 1 - 0.75*sqrt(ratio) 下不误报流动性收缩红线。
	{
		dir := t.TempDir()
		rng := rand.New(rand.NewSource(808))
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		// 3a) 零噪声纯行业因子（6 标的 × 30 日，无噪声）
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,close,amount,volume,circ_mv,sw_l1,pure_ind\n")
		for d := 0; d < 30; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			dirSign := 1.0
			if d%2 == 1 {
				dirSign = -1.0
			}
			for s := 0; s < 6; s++ {
				g := "科技"
				sv := dirSign
				if s >= 3 {
					g = "金融"
					sv = -dirSign
				}
				px := 100.0 * (1 + 0.02*float64(d) + 0.05*sv*float64(d%2))
				if d > 0 {
					px = 100.0 * math.Exp(0.01*float64(d)) * (1 + 0.03*sv)
				}
				// amount 故意全留空，验证自动列探测会跳过空表头回退到 volume*close！
				fmt.Fprintf(&sb, "%s,S%d,%.6f,,%.1f,%.1f,%s,%.1f\n", ts, s, px, float64(100*(s+1)), float64(1e8*(s+1)), g, sv)
			}
		}
		csvInd := filepath.Join(dir, "pure_ind.csv")
		libInd := filepath.Join(dir, "lib_ind.yaml")
		require.NoError(t, os.WriteFile(csvInd, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libInd, []byte("- factor_id: pi\n  name: 纯行业\n  spec: \"output: pure_ind + 0\\n\"\n"), 0o600))
		resInd, err := ComputeStress(StressOptions{
			Library: libInd, Input: csvInd, Freq: "1d", Horizon: 1, Quantiles: 3, GroupCol: "sw_l1", NoTrialLog: true,
		})
		require.NoError(t, err)
		// 验证空 amount 自动跳过并按优先级选中有值的 circ_mv，且 6 标的动态规模分桶为 3 桶。
		require.Equal(t, "circ_mv", resInd.LiquidityMetric, "整列为空的 amount 应自动跳过并选中后续有效列 circ_mv")
		require.Equal(t, "规模分桶中性化（3 桶）", resInd.Factors[0].Neutralization.Modes[2].Label)
		require.True(t, resInd.Factors[0].Neutralization.Triggered, "零噪声纯行业因子中性化后方差归零必须触发告警")
		require.NotNil(t, resInd.Factors[0].Neutralization.Modes[1].RankICDropPct)
		require.InDelta(t, 1.0, *resInd.Factors[0].Neutralization.Modes[1].RankICDropPct, 1e-12)

		// 3b) 健康流动性无关因子（120 标的 × 150 期）：Top 30% 夏普自然回落 ~45%，在广度折算红线（58.9%）下不得误报。
		numS, numT := 120, 150
		hSig := make([][]float64, numS)
		hRet := make([][]float64, numS)
		hLiq := make([][]float64, numS)
		hReal := make([][]bool, numS)
		hSeries := make([]exec.SeriesKey, numS)
		hBucket := make([]int, numS)
		for s := 0; s < numS; s++ {
			hSig[s] = make([]float64, numT)
			hRet[s] = make([]float64, numT)
			hLiq[s] = make([]float64, numT)
			hReal[s] = make([]bool, numT)
			hSeries[s] = exec.SeriesKey{Subject: fmt.Sprintf("S%03d", s)}
			hBucket[s] = s
			for ti := 0; ti < numT; ti++ {
				hReal[s][ti] = true
				hLiq[s][ti] = float64(numS-s) * 1e6
				sv := rng.NormFloat64()
				hSig[s][ti] = sv
				hRet[s][ti] = 0.0025*sv + 0.02*rng.NormFloat64()
			}
		}
		bIC := computeCrossSectionIC(hSig, hRet, [][]int{hBucket}, numT, 0)
		_, _, bLS := computeQuantilesAndLongShort(hSig, hRet, hBucket, hSeries, numT, 1, 5, 252)
		suHealthy := evaluateSubUniverseStress(hSig, hReal, hLiq, "amount", 20, hRet, bIC, bLS, [][]int{hBucket}, hBucket, hSeries, numT, 1, 5, 0, 252)
		require.False(t, suHealthy.Triggered, "与流动性无关的健康因子在广度折算红线下不应误报，msg=%s", suHealthy.Message)
		require.InDelta(t, 1.0-0.75*math.Sqrt(0.50), suHealthy.Tiers[1].SharpeDropThreshold, 1e-12)
		require.InDelta(t, 1.0-0.75*math.Sqrt(0.30), suHealthy.Tiers[2].SharpeDropThreshold, 1e-12)
	}

	// 4. 参数扫描联合约束（sma(close, n, m) 的 m < n）、小窗口补 ±1、多因子独立 Program 重算与参数实际生效验证；
	//    以及账本同批多变体防绕过、同配置去重、无末尾换行不写坏、缺 idea_id 拦截、M=50 vs M=51、--trials 1 不掩盖红线。
	{
		dir := t.TempDir()
		rng := rand.New(rand.NewSource(909))
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,series_tag,close,amount,volume\n")
		for d := 0; d < 40; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for _, tag := range []string{"spot", "perp"} {
				for s := 0; s < 8; s++ {
					// 高编号标的股价高、成交股数低但成交额 volume*close 更高，用以锁死 volume*close（而非裸 volume）的排序。
					px := (10.0 + float64(s)*50.0) * math.Exp(0.005*float64(d)*float64(s+1)/8.0+0.01*rng.NormFloat64())
					vol := float64(1000 - s*50)
					fmt.Fprintf(&sb, "%s,S%d,%s,%.6f,,%.1f\n", ts, s, tag, px, vol)
				}
			}
		}
		csvPath := filepath.Join(dir, "multi.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		libYAML := `- factor_id: small_w
  name: 小窗口
  spec: |
    params: {w: {type: int, min: 2, max: 10, default: 3}}
    output: ts_mean(close, w)
- factor_id: sma_joint
  name: 联合约束
  spec: |
    params:
      n: {type: int, min: 2, max: 10, default: 4}
      m: {type: int, min: 1, max: 9, default: 3}
    output: sma(close, n, m)
`
		require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o600))

		// 4a) 账本无末尾换行追加 + 同批 2 个因子共享 --idea-id 合并计入 M = 2 + 再次相同运行去重不翻倍。
		ledgerPath := filepath.Join(dir, "no_nl.jsonl")
		// 故意省略末尾 \n，验证追加前自动补换行且第二次读取成功。
		seedLine := `{"timestamp":"2026-01-01T00:00:00Z","idea_id":"batch_idea","factor_id":"old","output_name":"old","horizon":1,"sample_size":10}`
		require.NoError(t, os.WriteFile(ledgerPath, []byte(seedLine), 0o600))

		resBatch, err := ComputeStress(StressOptions{
			Library: libPath, Input: csvPath, Freq: "1d", Quantiles: 4, IdeaID: "batch_idea", TrialLogPath: ledgerPath,
		})
		require.NoError(t, err)
		require.Len(t, resBatch.Factors, 2)
		// 原 1 条 + 本批 2 条 = 3 条（防绕过！）
		require.Equal(t, 3, resBatch.Factors[0].TrialDSR.TotalTrials)
		require.Equal(t, 3, resBatch.Factors[1].TrialDSR.TotalTrials)
		// 验证小窗口 w=3 补齐 [2, 3, 4] 且各点均值/IC 随参数变化（非全跑基线）。
		var wVals []float64
		for _, pt := range resBatch.Factors[0].ParamScan.Params[0].Points {
			wVals = append(wVals, pt.Value)
		}
		require.Equal(t, []float64{2, 3, 4}, wVals)
		// 验证 sma(n=4, m=3) 在 n=3（不满足 m < n）被联合约束过滤，FilteredCount > 0。
		require.Greater(t, resBatch.Factors[1].ParamScan.Params[0].FilteredCount, 0)
		// 双 tag 下 SubUniverse AvgUniverseSize 按 primaryBucket（8 只）而非 16 只，且空 amount 回退到 volume*close。
		require.Equal(t, "volume*close", resBatch.LiquidityMetric)
		require.InDelta(t, 8.0, resBatch.Factors[0].SubUniverse.Tiers[0].AvgUniverseSize, 1e-9)
		// 验证小窗口 w=2/3/4 确实使用了不同参数（至少两个邻点 IC 不完全相同，非全跑基线）。
		p0 := resBatch.Factors[0].ParamScan.Params[0].Points
		require.NotEqual(t, *p0[0].ICMean, *p0[2].ICMean, "邻点参数必须实际生效而非重复跑基线")

		// 4b) 完全相同配置重跑（例如换 format）：去重不累加，TotalTrials 仍为 3 且 DuplicateSkipped == true。
		resDup, err := ComputeStress(StressOptions{
			Library: libPath, Input: csvPath, Freq: "1d", Quantiles: 4, IdeaID: "batch_idea", TrialLogPath: ledgerPath,
		})
		require.NoError(t, err)
		require.Equal(t, 3, resDup.Factors[0].TrialDSR.TotalTrials)
		require.True(t, resDup.Factors[0].TrialDSR.DuplicateSkipped)
		require.False(t, resDup.Factors[0].TrialDSR.TrialLogWritten)

		// 4c) 改参后重跑：指纹变化，正常累加为 4。
		resChanged, err := ComputeStress(StressOptions{
			Library: libPath, FactorIDs: []string{"small_w"}, Input: csvPath, Freq: "1d", Quantiles: 4,
			Params: []string{"small_w.w=5"}, IdeaID: "batch_idea", TrialLogPath: ledgerPath,
		})
		require.NoError(t, err)
		require.Equal(t, 4, resChanged.Factors[0].TrialDSR.TotalTrials)
		require.False(t, resChanged.Factors[0].TrialDSR.DuplicateSkipped)

		// 4d) 红线边界 M=50（不触发）vs M=51（触发）+ --trials 1 不可掩盖账本 >50 红线 + Markdown 无重复【红线告警】前缀。
		exact50 := filepath.Join(dir, "exact50.jsonl")
		var b50 strings.Builder
		for i := 0; i < 49; i++ {
			fmt.Fprintf(&b50, `{"timestamp":"2026-01-01T00:00:00Z","idea_id":"edge_idea","factor_id":"f%d","output_name":"f%d","horizon":1,"sample_size":10}`+"\n", i, i)
		}
		require.NoError(t, os.WriteFile(exact50, []byte(b50.String()), 0o600))
		r50, err := ComputeStress(StressOptions{
			Library: libPath, FactorIDs: []string{"small_w"}, Input: csvPath, Freq: "1d", Quantiles: 4, IdeaID: "edge_idea", TrialLogPath: exact50,
		})
		require.NoError(t, err)
		require.Equal(t, 50, r50.Factors[0].TrialDSR.TotalTrials)
		require.False(t, r50.Factors[0].TrialDSR.OverfitTriggered, "M=50 尚未超过 50，不应触发红线")

		r51Override, err := ComputeStress(StressOptions{
			Library: libPath, FactorIDs: []string{"small_w"}, Input: csvPath, Freq: "1d", Quantiles: 4,
			Params: []string{"small_w.w=4"}, IdeaID: "edge_idea", TrialLogPath: exact50, Trials: 1,
		})
		require.NoError(t, err)
		require.Equal(t, 51, r51Override.Factors[0].TrialDSR.LedgerTrials)
		require.Equal(t, 1, r51Override.Factors[0].TrialDSR.TotalTrials)
		require.True(t, r51Override.Factors[0].TrialDSR.OverfitTriggered, "--trials 1 不得掩盖账本已超 50 次的过拟合红线")
		var md51 bytes.Buffer
		require.NoError(t, writeStressOutput(r51Override, "markdown", "", &md51))
		require.NotContains(t, md51.String(), "【红线告警】（`trial_dsr`）【红线告警】", "Markdown 不得重复渲染【红线告警】前缀")

		// 4e) --no-trial-log 绝不创建账本文件，且披露未计入历史提示。
		noLogPath := filepath.Join(dir, "must_not_exist.jsonl")
		rNoLog, err := ComputeStress(StressOptions{
			Library: libPath, FactorIDs: []string{"small_w"}, Input: csvPath, Freq: "1d", Quantiles: 4,
			NoTrialLog: true, TrialLogPath: noLogPath,
		})
		require.NoError(t, err)
		_, statErr := os.Stat(noLogPath)
		require.True(t, os.IsNotExist(statErr), "--no-trial-log 不得创建账本文件")
		require.Contains(t, rNoLog.Factors[0].TrialDSR.Message, "未计入本地历史试验次数")

		// 4f) 空对象 {} 与缺 idea_id 必须报错并带行号。
		for _, badLine := range []string{"{}\n", "null\n", `{"factor_id":"x"}` + "\n"} {
			badPath := filepath.Join(dir, "bad_entry.jsonl")
			require.NoError(t, os.WriteFile(badPath, []byte(badLine), 0o600))
			_, err := readTrialLedgerState(badPath)
			require.Error(t, err)
			require.Contains(t, err.Error(), "第 1 行")
		}
	}

	// 5. 参数邻域爆仓与 RankIC 变号告警 + 小标的池 Top 30%（标的不足分层组数）回退 RankIC 红线告警 + Delay+1 与 next_open 双告警独立输出。
	{
		shBase, shGood := 3.0, 2.8
		ricBase, ricFlip := 0.25, -0.20
		tBase := 6.0
		nrBankrupt := summarizeParamNeighborhood("w", 10, []ParamScanPoint{
			{Value: 8, RankICMean: &ricBase, LongShortSharpe: &shGood},
			{Value: 10, IsBase: true, RankICMean: &ricBase, LongShortSharpe: &shBase},
			{Value: 12, RankICMean: &ricFlip, Bankrupt: true},
		}, 1, ICStats{Periods: 50, RankICMean: &ricBase, RankICTStat: &tBase}, &LongShortStats{ElapsedPeriods: 50, Sharpe: &shBase}, 252)
		require.True(t, nrBankrupt.Triggered)
		require.Equal(t, 1, nrBankrupt.BankruptCount)
		require.Equal(t, 1, nrBankrupt.RankICSignFlipCount)
		require.Equal(t, 1, nrBankrupt.FilteredCount)
		require.Contains(t, nrBankrupt.Message, "爆仓")
		require.Contains(t, nrBankrupt.Message, "RankIC 变号")

		// 9 标的 × 40 期、Q=5：Top 30% 仅剩 3 只标的（< 5，无法分层），且高流动性 3 只信号反向 -> 必须回退按 RankIC 触发红线告警。
		numS, numT := 9, 40
		sSig := make([][]float64, numS)
		sRet := make([][]float64, numS)
		sLiq := make([][]float64, numS)
		sReal := make([][]bool, numS)
		sSeries := make([]exec.SeriesKey, numS)
		sBucket := make([]int, numS)
		for s := 0; s < numS; s++ {
			sSig[s] = make([]float64, numT)
			sRet[s] = make([]float64, numT)
			sLiq[s] = make([]float64, numT)
			sReal[s] = make([]bool, numT)
			sSeries[s] = exec.SeriesKey{Subject: fmt.Sprintf("S%d", s)}
			sBucket[s] = s
			for ti := 0; ti < numT; ti++ {
				sReal[s][ti] = true
				sLiq[s][ti] = float64(numS - s)
				sSig[s][ti] = float64(s)
				if s < 3 {
					// 高流动性 Top 30%（S0..S2）完全反向
					sRet[s][ti] = -0.02 * float64(s)
				} else {
					// 其余 6 只强正向，拉高全池 RankIC
					sRet[s][ti] = 0.02 * float64(s)
				}
			}
		}
		bIC := computeCrossSectionIC(sSig, sRet, [][]int{sBucket}, numT, 0)
		_, _, bLS := computeQuantilesAndLongShort(sSig, sRet, sBucket, sSeries, numT, 1, 5, 252)
		suSmall := evaluateSubUniverseStress(sSig, sReal, sLiq, "amount", 20, sRet, bIC, bLS, [][]int{sBucket}, sBucket, sSeries, numT, 1, 5, 0, 252)
		require.Nil(t, suSmall.Tiers[2].LongShort, "Top 30% 仅 3 只标的不足 5 分层")
		require.NotEmpty(t, suSmall.Tiers[2].UnavailableNote)
		require.True(t, suSmall.Triggered, "小标的池回退 RankIC 反转必须触发红线告警")
	}
}

func TestStressRound3MutationKillsAndDeadZoneFixes(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 1. 错开除权日验证 open 与 close 均严格应用 adj_factor（同时检验 DSR 使用全段收益：ObservedSharpe==BaselineLS.Sharpe、SampleSize==ElapsedPeriods）。
	{
		dir := t.TempDir()
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,open,close,adj_factor,sig\n")
		for d := 0; d < 25; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < 6; s++ {
				adj := 1.0
				// 仅最高分位 S5 在第 10 日单独 10 送 10 除权（其余标的未除权）：
				// 若 open 或 close 漏乘 adj_factor，S5 第 9->10 日会出现 -50% 假暴跌，直接破坏 RankIC 与多空收益！
				if s == 5 && d >= 10 {
					adj = 2.0
				}
				truePx := 100.0 * math.Pow(1.0+0.01*float64(s+1), float64(d))
				rawPx := truePx / adj
				fmt.Fprintf(&sb, "%s,S%d,%.8f,%.8f,%.1f,%d\n", ts, s, rawPx, rawPx, adj, s)
			}
		}
		csvPath := filepath.Join(dir, "staggered_split.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: f\n  name: f\n  spec: \"output: sig + 0\\n\"\n"), 0o600))

		res, err := ComputeStress(StressOptions{
			Library: libPath, Input: csvPath, Freq: "1d", Horizon: 1, Quantiles: 3, AdjCol: "adj_factor", NoTrialLog: true,
		})
		require.NoError(t, err)
		f := res.Factors[0]
		require.InDelta(t, 1.0, *f.BaselineIC.RankICMean, 1e-12, "close 漏复权会导致错开除权日 RankIC 低于 1")
		require.InDelta(t, 1.0, *f.Delay.Delay0NextOpen.IC.RankICMean, 1e-12, "open 漏复权会导致错开除权日 next_open RankIC 低于 1")
		// 精确理论多空单期收益：Q3={S4(+5%),S5(+6%)} 均值 5.5%，Q1={S0(+1%),S1(+2%)} 均值 1.5% => lsRet = 0.5*(0.055-0.015) = 0.02
		// 24 期累计收益 = (1.02)^24 - 1（若 close 漏复权则第 9 日多头腿暴跌 -22%）。
		wantCloseTot := math.Pow(1.02, 24) - 1.0
		wantOpenTot := math.Pow(1.02, 23) - 1.0
		require.InDelta(t, wantCloseTot, f.BaselineLS.TotalReturn, 1e-9, "close 必须严格后复权")
		require.InDelta(t, wantOpenTot, f.Delay.Delay0NextOpen.LongShort.TotalReturn, 1e-9, "open 必须严格后复权")
		// 核对 DSR 样本量严格等于基线多空总跨度期数。
		require.Equal(t, f.BaselineLS.ElapsedPeriods, f.TrialDSR.Stats.SampleSize)
	}

	// 2. 验证 volume*close 排序（非裸 volume）、读入路径保留 0 成交与 window=70 双栈长窗保留 0 成交。
	{
		dir := t.TempDir()
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,close,volume,sig\n")
		// 8 标的 × 20 日：
		// S0..S3：高价(1000)、低股数(10) -> volume*close = 10000（高流动性），且 sig 强正预测收益；
		// S4..S7：低价(1)、高股数(1000) -> volume*close = 1000（低流动性），但裸 volume=1000 > 10，且 sig 强负反向预测收益！
		// 若错误按裸 volume 排 Top 50%，Top 50% 会选出 S4..S7（RankIC = -1.0）；正确按 volume*close 则选出 S0..S3（RankIC = +1.0）！
		for d := 0; d < 20; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < 8; s++ {
				if s < 4 {
					px := 1000.0 * math.Pow(1.0+0.01*float64(s+1), float64(d))
					fmt.Fprintf(&sb, "%s,S%d,%.6f,10,%d\n", ts, s, px, s+1)
				} else {
					px := 1.0 * math.Pow(1.0+0.01*float64(8-s), float64(d))
					fmt.Fprintf(&sb, "%s,S%d,%.6f,1000,%d\n", ts, s, px, s+1)
				}
			}
		}
		csvPath := filepath.Join(dir, "vol_price.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: f\n  name: f\n  spec: \"output: sig + 0\\n\"\n"), 0o600))

		resVP, err := ComputeStress(StressOptions{
			Library: libPath, Input: csvPath, Freq: "1d", Horizon: 1, Quantiles: 4, NoTrialLog: true,
		})
		require.NoError(t, err)
		require.Equal(t, "volume*close", resVP.LiquidityMetric)
		require.InDelta(t, 1.0, *resVP.Factors[0].SubUniverse.Tiers[1].IC.RankICMean, 1e-12, "Top 50% 必须按 volume*close 选出高价高额组而非裸 volume 组")

		// 读入路径 0 成交保留 + window=70 双栈长窗 0 成交计入分母：
		// 8 标的 × 80 日，S0..S3 稳定每期 amount=100（正收益预测），S4..S7 每 70 期仅最后 1 天 amount=1000、其余 69 天 amount=0（反向预测）。
		// 若读入或双栈长窗丢弃 0，S4..S7 均额被高估为 1000 > 100 挤进 Top 50% 导致 RankIC 变负；正确保留 0 则 S4..S7 均额仅 1000/70≈14.3 < 100！
		var zb strings.Builder
		zb.WriteString("data_time,subject_id,close,amount,sig\n")
		for d := 0; d < 80; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < 8; s++ {
				if s < 4 {
					px := 100.0 * math.Pow(1.0+0.005*float64(s+1), float64(d))
					fmt.Fprintf(&zb, "%s,S%d,%.6f,100,%d\n", ts, s, px, s+1)
				} else {
					px := 100.0 * math.Pow(1.0+0.005*float64(8-s), float64(d))
					amt := 0.0
					if d == 0 || d == 70 {
						amt = 1000.0
					}
					fmt.Fprintf(&zb, "%s,S%d,%.6f,%.1f,%d\n", ts, s, px, amt, s+1)
				}
			}
		}
		zeroCSV := filepath.Join(dir, "zero_long.csv")
		require.NoError(t, os.WriteFile(zeroCSV, []byte(zb.String()), 0o600))
		resZero, err := ComputeStress(StressOptions{
			Library: libPath, Input: zeroCSV, Freq: "1d", Horizon: 1, Quantiles: 4, LiquidityWindow: 70, NoTrialLog: true,
		})
		require.NoError(t, err)
		// 前 9 日（d=0..8）1000/(d+1) > 100 选出 S4..S7（RankIC=-1），后 70 日（d=9..78）1000/(d+1) <= 100 选出 S0..S3（RankIC=+1），
		// 精确理论均值为 (70 - 9) / 79 = 61/79；若读入或双栈丢弃 0 成交，79 日均值会崩塌为 -1.0。
		require.InDelta(t, 61.0/79.0, *resZero.Factors[0].SubUniverse.Tiers[1].IC.RankICMean, 1e-12, "读入路径与 70 期双栈滑窗必须将 0 成交纳入分母，避免冷门标的挤进 Top 50%")
	}

	// 3. 十进制非整除纯行业/纯规模分桶因子（10 只/组，取值 {0.013, 0.027, 0.031, 0.049, 0.067}）：
	//    浮点舍入残差必须归零，行业与规模分桶中性化均须 100% 识别吸收并触发告警。
	{
		dir := t.TempDir()
		groupVals := []float64{0.013, 0.027, 0.031, 0.049, 0.067}
		groupNames := []string{"G0", "G1", "G2", "G3", "G4"}
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,close,circ_mv,sw_l1,dec_ind\n")
		for d := 0; d < 25; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for g := 0; g < 5; g++ {
				for k := 0; k < 10; k++ {
					sIdx := g*10 + k
					// 行业与市值 5 分桶一一对应（G0 最小市值、G4 最大市值），每组 10 只标的信号完全等于十进制小数。
					px := 100.0 * math.Pow(1.0+0.004*float64(g+1)+0.0002*float64(k), float64(d))
					mv := float64(g+1)*1e9 + float64(k)*1e6
					fmt.Fprintf(&sb, "%s,S%02d,%.6f,%.1f,%s,%.3f\n", ts, sIdx, px, mv, groupNames[g], groupVals[g])
				}
			}
		}
		csvPath := filepath.Join(dir, "dec_group.csv")
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: dg\n  name: 十进制纯分组\n  spec: \"output: dec_ind + 0\\n\"\n"), 0o600))

		res, err := ComputeStress(StressOptions{
			Library: libPath, Input: csvPath, Freq: "1d", Horizon: 1, Quantiles: 5, GroupCol: "sw_l1", NoTrialLog: true,
		})
		require.NoError(t, err)
		neut := res.Factors[0].Neutralization
		require.True(t, neut.Triggered, "十进制小数纯分组因子必须消除浮点末位残差并触发 100% 吸收告警")
		require.NotNil(t, neut.Modes[1].RankICDropPct)
		require.InDelta(t, 1.0, *neut.Modes[1].RankICDropPct, 1e-12, "行业中性化应判定 100% 吸收")
		require.NotNil(t, neut.Modes[2].RankICDropPct)
		require.InDelta(t, 1.0, *neut.Modes[2].RankICDropPct, 1e-12, "规模分桶中性化应判定 100% 吸收")
	}

	// 4. 维度 4 逻辑死区与维度 1/4 爆仓不受基线 |t| 门槛屏蔽 + 双延迟告警独立输出 + 纯噪声显著性门控 + 小窗口 w=2 补 ±1。
	{
		// 4a) 维度 4 子池爆仓 + (baseICSig && !baseSharpeSig && subLS != nil) 死区回归：
		//     10 标的 × 20 期，基线 RankIC 高度显著但基线夏普因样本短 approxT < 1.5；
		//     高流动性 Top 50% 在 d=1 爆仓 -> 必须无条件触发红线！
		numS, numT := 10, 20
		sig := make([][]float64, numS)
		ret := make([][]float64, numS)
		liq := make([][]float64, numS)
		realP := make([][]bool, numS)
		series := make([]exec.SeriesKey, numS)
		bucket := make([]int, numS)
		for s := 0; s < numS; s++ {
			sig[s] = make([]float64, numT)
			ret[s] = make([]float64, numT)
			liq[s] = make([]float64, numT)
			realP[s] = make([]bool, numT)
			series[s] = exec.SeriesKey{Subject: fmt.Sprintf("S%d", s)}
			bucket[s] = s
			for ti := 0; ti < numT; ti++ {
				realP[s][ti] = true
				liq[s][ti] = float64(numS - s) // S0..S4 为 Top 50%
				sig[s][ti] = float64(s)
				ret[s][ti] = 0.002 * float64(s)
				if ti%2 == 1 {
					ret[s][ti] += 0.03
				}
			}
		}
		// 让 S0（Top 50% 的唯一空头 Q1）在 t=2 暴涨 +300% -> Top 50% 多空腿单期 -150% 爆仓，而全池 Q1={S0,S1} 平均 +150% 仅亏 75% 未爆仓！
		ret[0][2] = 3.0
		bIC := computeCrossSectionIC(sig, ret, [][]int{bucket}, numT, 0)
		_, _, bLS := computeQuantilesAndLongShort(sig, ret, bucket, series, numT, 1, 5, 252)
		require.NotNil(t, bLS)
		require.False(t, bLS.Bankrupt, "夹具：全池基线未爆仓")
		require.False(t, isSharpeBaselineSignificant(bLS.Sharpe, bLS.ElapsedPeriods, 252), "夹具：全池基线夏普 approxT < 1.5")
		suBankrupt := evaluateSubUniverseStress(sig, realP, liq, "amount", 20, ret, bIC, bLS, [][]int{bucket}, bucket, series, numT, 1, 5, 0, 252)
		require.True(t, suBankrupt.Tiers[1].LongShort.Bankrupt, "夹具：Top 50% 子池爆仓")
		require.True(t, suBankrupt.Triggered, "基线未爆仓而子池爆仓时必须无条件触发红线（不受 |t| 门槛屏蔽）")
		require.Contains(t, suBankrupt.Message, "爆仓")

		// 4b) 逻辑死区（baseICSig==true, baseSharpeSig==false, Top 50% subLS!=nil 且未爆仓，但 Top 50% RankIC 彻底反转）：
		//     必须明确命中 Top 50% 的 RankIC 回落分支（而非仅靠 Top 30% 标的不足分层触发）。
		retDeadZone := make([][]float64, numS)
		for s := 0; s < numS; s++ {
			retDeadZone[s] = make([]float64, numT)
			for ti := 0; ti < numT; ti++ {
				noise := 0.08
				if ti%2 == 1 {
					noise = -0.07
				}
				if s < 5 {
					retDeadZone[s][ti] = -0.002*float64(s) + noise
				} else {
					retDeadZone[s][ti] = 0.02*float64(s) + noise
				}
			}
		}
		bICDZ := computeCrossSectionIC(sig, retDeadZone, [][]int{bucket}, numT, 0)
		_, _, bLSDZ := computeQuantilesAndLongShort(sig, retDeadZone, bucket, series, numT, 1, 5, 252)
		require.True(t, isRankICBaselineSignificant(bICDZ))
		require.False(t, isSharpeBaselineSignificant(bLSDZ.Sharpe, bLSDZ.ElapsedPeriods, 252))
		suDZ := evaluateSubUniverseStress(sig, realP, liq, "amount", 20, retDeadZone, bICDZ, bLSDZ, [][]int{bucket}, bucket, series, numT, 1, 5, 0, 252)
		require.NotNil(t, suDZ.Tiers[1].LongShort)
		require.False(t, suDZ.Tiers[1].LongShort.Bankrupt)
		require.True(t, suDZ.Triggered, "baseICSig && !baseSharpeSig && subLS!=nil 不得落入静默死区")
		require.Contains(t, suDZ.Message, "Top 50% RankIC 回落")

		// 4b-2) 维度 1 原始组合夏普不显著（approxT < 1.5 且未爆仓）、但去量级变体爆仓时，仍必须无条件触发红线告警。
		dmSig := make([][]float64, 6)
		dmRet := make([][]float64, 6)
		dmBucket := []int{0, 1, 2, 3, 4, 5}
		for s := 0; s < 6; s++ {
			dmSig[s] = make([]float64, 15)
			dmRet[s] = make([]float64, 15)
			for ti := 0; ti < 15; ti++ {
				if s == 0 {
					dmSig[s][ti] = 1000.0
					dmRet[s][ti] = 0.01
					if ti%2 == 1 {
						dmRet[s][ti] = -0.008 // 让 raw 夏普低且不显著（approxT < 1.5），且未爆仓
					}
				} else if s == 1 {
					dmSig[s][ti] = 10.0
					dmRet[s][ti] = 0.0
					if ti == 0 {
						dmRet[s][ti] = -7.0 // 在 sign_median/rank 多头中爆仓
					}
				} else {
					dmSig[s][ti] = float64(s) - 10.0
					dmRet[s][ti] = 0.0
				}
			}
		}
		dmLowRaw := evaluateDeMagnitudeStress(dmSig, dmRet, [][]int{dmBucket}, dmBucket, 15, 1, 0, 252)
		require.False(t, dmLowRaw.Variants[0].Portfolio.Bankrupt)
		require.False(t, isSharpeBaselineSignificant(dmLowRaw.Variants[0].Portfolio.Sharpe, dmLowRaw.Variants[0].Portfolio.ElapsedPeriods, 252))
		require.True(t, dmLowRaw.Triggered, "原始组合夏普不显著但去量级变体爆仓时，必须无条件触发红线告警")
		require.Contains(t, dmLowRaw.Message, "爆仓")

		// 4c) 双延迟告警独立输出（delay_plus1 与 next_open 同时触发时，Alerts 必须同时含两条独立维度告警）。
		dir := t.TempDir()
		rng := rand.New(rand.NewSource(606))
		nS, nD := 20, 60
		fair := make([][]float64, nS)
		op := make([][]float64, nS)
		cl := make([][]float64, nS)
		for s := 0; s < nS; s++ {
			fair[s] = make([]float64, nD)
			op[s] = make([]float64, nD)
			cl[s] = make([]float64, nD)
			fair[s][0], op[s][0], cl[s][0] = 100, 100, 100*(1+0.03*rng.NormFloat64())
			for d := 1; d < nD; d++ {
				fair[s][d] = fair[s][d-1] * (1 + 0.005*rng.NormFloat64())
				op[s][d] = fair[s][d-1]
				cl[s][d] = fair[s][d] * (1 + 0.03*rng.NormFloat64())
			}
		}
		var db strings.Builder
		db.WriteString("data_time,subject_id,open,close\n")
		for d := 0; d < nD; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < nS; s++ {
				fmt.Fprintf(&db, "%s,S%02d,%.6f,%.6f\n", ts, s, op[s][d], cl[s][d])
			}
		}
		dualDelayCSV := filepath.Join(dir, "dual_delay.csv")
		dualDelayLib := filepath.Join(dir, "dual_delay.yaml")
		require.NoError(t, os.WriteFile(dualDelayCSV, []byte(db.String()), 0o600))
		require.NoError(t, os.WriteFile(dualDelayLib, []byte("- factor_id: rev\n  name: 反转\n  spec: \"output: -pct_change(close, 1)\\n\"\n"), 0o600))
		resDualDelay, err := ComputeStress(StressOptions{
			Library: dualDelayLib, Input: dualDelayCSV, Freq: "1d", Horizon: 1, Quantiles: 4, NoTrialLog: true,
		})
		require.NoError(t, err)
		require.True(t, resDualDelay.Factors[0].Delay.Delay1Triggered)
		require.True(t, resDualDelay.Factors[0].Delay.NextOpenTriggered)
		alertDims := map[string]bool{}
		for _, a := range resDualDelay.Factors[0].Alerts {
			alertDims[a.Dimension] = true
		}
		require.True(t, alertDims["delay_plus1"], "双触发时必须包含 delay_plus1 告警")
		require.True(t, alertDims["next_open"], "双触发时必须独立包含 next_open 告警，不得被 else if 覆盖")

		// 4d) 小窗口 w=2（±20% 取整全为 2）必须补 ±1 形成 [1, 2, 3]。
		pSmall := factorexpr.Param{Name: "w", Type: factorexpr.ParamInt, Min: 1, Max: 10, Default: 2}
		require.Equal(t, []float64{1, 2, 3}, buildParamNeighborhoodValues(pSmall, 2))

		// 4e) 参数邻域：夏普变号、夏普回落 >50%、退化常值（RankIC==nil）三条分支逐一锁定。
		shPos, shNeg, shLow := 3.0, -1.0, 1.0
		ricGood := 0.25
		tStrong := 6.0
		nrFlip := summarizeParamNeighborhood("w", 10, []ParamScanPoint{
			{Value: 8, RankICMean: &ricGood, LongShortSharpe: &shNeg},
			{Value: 10, IsBase: true, RankICMean: &ricGood, LongShortSharpe: &shPos},
		}, 0, ICStats{Periods: 100, RankICMean: &ricGood, RankICTStat: &tStrong}, &LongShortStats{ElapsedPeriods: 100, Sharpe: &shPos}, 252)
		require.True(t, nrFlip.Triggered)
		require.Equal(t, 1, nrFlip.SignFlipCount)

		nrDrop := summarizeParamNeighborhood("w", 10, []ParamScanPoint{
			{Value: 8, RankICMean: &ricGood, LongShortSharpe: &shLow},
			{Value: 10, IsBase: true, RankICMean: &ricGood, LongShortSharpe: &shPos},
		}, 0, ICStats{Periods: 100, RankICMean: &ricGood, RankICTStat: &tStrong}, &LongShortStats{ElapsedPeriods: 100, Sharpe: &shPos}, 252)
		require.True(t, nrDrop.Triggered)
		require.Contains(t, nrDrop.Message, "回落超 50%")

		nrConst := summarizeParamNeighborhood("w", 10, []ParamScanPoint{
			{Value: 8, RankICMean: nil, LongShortSharpe: nil},
			{Value: 10, IsBase: true, RankICMean: &ricGood, LongShortSharpe: &shPos},
		}, 0, ICStats{Periods: 100, RankICMean: &ricGood, RankICTStat: &tStrong}, &LongShortStats{ElapsedPeriods: 100, Sharpe: &shPos}, 252)
		require.True(t, nrConst.Triggered)
		require.Contains(t, nrConst.Message, "退化为常值")

		// 4f) 基线统计显著性门槛（|t| < 1.5 时跳过衰减红线判定，若阈值被误改为 0 会报错）。
		icWeakMean, icWeakStd, icWeakT := 0.015, 0.20, 0.80
		require.False(t, isICBaselineSignificant(ICStats{Periods: 100, RankICMean: &icWeakMean, RankICStd: &icWeakStd, RankICTStat: &icWeakT}))
		shWeak := 0.60
		require.False(t, isSharpeBaselineSignificant(&shWeak, 100, 252))
	}

	// 5. 账本配置指纹完整覆盖：改 --quantiles、--from、--horizon、--input 或表达式定义均递增 M，完全相同配置重跑去重不变。
	{
		dir := t.TempDir()
		var sb strings.Builder
		sb.WriteString("data_time,subject_id,series_tag,open,close,adj_factor\n")
		for d := 0; d < 20; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < 6; s++ {
				px := 100.0 + float64(d*s) + float64(s)
				fmt.Fprintf(&sb, "%s,S%d,spot,%.4f,%.4f,1.0\n", ts, s, px, px)
			}
		}
		csvA := filepath.Join(dir, "a.csv")
		csvB := filepath.Join(dir, "b.csv")
		libA := filepath.Join(dir, "libA.yaml")
		libB := filepath.Join(dir, "libB.yaml")
		ledger := filepath.Join(dir, "cfg_trials.jsonl")
		require.NoError(t, os.WriteFile(csvA, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(csvB, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(libA, []byte("- factor_id: f\n  name: f\n  spec: \"output: ts_mean(close, 3)\\n\"\n"), 0o600))
		require.NoError(t, os.WriteFile(libB, []byte("- factor_id: f\n  name: f\n  spec: \"output: ts_mean(close, 4)\\n\"\n"), 0o600))

		baseOpts := StressOptions{Library: libA, Input: csvA, Freq: "1d", Horizon: 1, Quantiles: 3, IdeaID: "cfg_idea", TrialLogPath: ledger}
		r1, err := ComputeStress(baseOpts)
		require.NoError(t, err)
		require.Equal(t, 1, r1.Factors[0].TrialDSR.TotalTrials)
		require.Equal(t, r1.Factors[0].BaselineLS.ElapsedPeriods, r1.Factors[0].TrialDSR.Stats.SampleSize)
		if r1.Factors[0].BaselineLS.Sharpe != nil && r1.Factors[0].TrialDSR.Stats.ObservedSharpe != nil {
			require.InDelta(t, *r1.Factors[0].BaselineLS.Sharpe, *r1.Factors[0].TrialDSR.Stats.ObservedSharpe, 1e-12)
		}

		// 完全相同配置重跑 -> 去重不递增
		rDup, err := ComputeStress(baseOpts)
		require.NoError(t, err)
		require.Equal(t, 1, rDup.Factors[0].TrialDSR.TotalTrials)
		require.True(t, rDup.Factors[0].TrialDSR.DuplicateSkipped)

		// 依次改变全部 11 项配置字段（quantiles、from、to、series_tag、price_col、adj_col、observed_grid、no_fill_gaps、horizon、input、定义），
		// 每次必须递增 M（绝不得被误判重复）。
		variants := []StressOptions{
			func() StressOptions { o := baseOpts; o.Quantiles = 2; return o }(),
			func() StressOptions { o := baseOpts; o.From = "2026-01-03"; return o }(),
			func() StressOptions { o := baseOpts; o.To = "2026-01-18"; return o }(),
			func() StressOptions { o := baseOpts; o.SeriesTag = "spot"; return o }(),
			func() StressOptions { o := baseOpts; o.PriceCol = "open"; return o }(),
			func() StressOptions { o := baseOpts; o.AdjCol = "adj_factor"; return o }(),
			func() StressOptions { o := baseOpts; o.ObservedGrid = true; return o }(),
			func() StressOptions { o := baseOpts; o.NoFillGaps = true; return o }(),
			func() StressOptions { o := baseOpts; o.Horizon = 2; return o }(),
			func() StressOptions { o := baseOpts; o.Input = csvB; return o }(),
			func() StressOptions { o := baseOpts; o.Library = libB; return o }(),
		}
		for i, v := range variants {
			rv, err := ComputeStress(v)
			require.NoError(t, err)
			require.False(t, rv.Factors[0].TrialDSR.DuplicateSkipped, "变体 #%d 不得误判为重复", i+1)
			require.Equal(t, 2+i, rv.Factors[0].TrialDSR.TotalTrials, "变体 #%d 必须递增累计试验次数", i+1)
		}
	}
}
