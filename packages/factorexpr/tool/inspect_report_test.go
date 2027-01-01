package tool

import (
	"bytes"
	"compress/gzip"
	"encoding/csv"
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

	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

func writeGzipFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	f, err := os.Create(path)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	_, err = gz.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
}

func TestArchiveDirectoryReaderFillGapsAndProductionParity(t *testing.T) {
	// 构造真实 Archive 分区目录（含 dataset.json、按日 .csv.gz、忽略 .partial / .state / datasets.csv）。
	root := t.TempDir()
	metaJSON := `{
  "frequency": "1h",
  "columns": [
    {"name": "close", "type": "double", "attributes": {"fill": "prev_close"}},
    {"name": "volume", "type": "double", "attributes": {"fill": "zero"}},
    {"name": "custom_zero", "type": "double", "attributes": {"fill": "zero"}},
    {"name": "funding_rate", "type": "double", "attributes": {"fill": "prev"}}
  ]
}`
	require.NoError(t, os.WriteFile(filepath.Join(root, "dataset.json"), []byte(metaJSON), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "datasets.csv"), []byte("space_id,purpose,dir_name\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".state"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".state", "ignore.csv"), []byte("bad"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "2026"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "2026", "20260101.csv.gz.partial"), []byte("bad"), 0o600))

	// 复现生产 modules/factor/internal/localdata/localdata_test.go::TestFilledRowsAreMarkedAndUsableInFactors：
	// t=0..4 连续（close=105..109, volume=10, custom_zero=5, funding_rate=0.001），缺 t=5，t=6 恢复（close=111, volume=20）。
	// 生产预期：t=5 被填充为 close=109, volume=0, custom_zero=0, funding_rate=0.001, is_filled=1；
	// t=6 的 ts_mean(close, 3) = (109 + 109 + 111) / 3。
	t0 := time.Date(2026, 1, 1, 5, 0, 0, 0, time.UTC)
	var day1 strings.Builder
	day1.WriteString("data_time,subject_id,series_tag,open,close,volume,custom_zero,funding_rate\n")
	for _, step := range []int{0, 1, 2, 3, 4} {
		ts := t0.Add(time.Duration(step) * time.Hour).Format(time.RFC3339)
		px := 105 + step
		// 故意令 open != close（open = px - 2），确保测试能拦住把 FillPrevClose 退化成 FillPrev 的变异。
		fmt.Fprintf(&day1, "%s,BTC-USDT,default,%d,%d,10,5,0.001\n", ts, px-2, px)
	}
	writeGzipFile(t, filepath.Join(root, "2026", "20260101.csv.gz"), day1.String())

	// t=6（2026-01-01T11:00:00Z）放在第二张分区里验证跨文件合并，另放一条 2026-01-05 的分区测试 --to 裁剪。
	day2 := "data_time,subject_id,series_tag,open,close,volume,custom_zero,funding_rate\n" +
		fmt.Sprintf("%s,BTC-USDT,default,110,111,20,7,0.002\n", t0.Add(6*time.Hour).Format(time.RFC3339))
	writeGzipFile(t, filepath.Join(root, "2026", "20260102.csv.gz"), day2)
	dayFar := "data_time,subject_id,series_tag,open,close,volume,custom_zero,funding_rate\n" +
		"2026-01-05T00:00:00Z,BTC-USDT,default,200,200,99,9,0.005\n"
	writeGzipFile(t, filepath.Join(root, "2026", "20260105.csv.gz"), dayFar)

	libPath := filepath.Join(t.TempDir(), "lib.yaml")
	libYAML := `- factor_id: parity
  name: 生产对齐校验
  spec: |
    outputs:
      ma3: ts_mean(close, 3)
      prev_open: delay(open, 1)
      prev_vol: delay(volume, 1)
      prev_cz: delay(custom_zero, 1)
      prev_fr: delay(funding_rate, 1)
      prev_isf: delay(is_filled, 1)
      isf: is_filled + 0
`
	require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o600))

	// 1. 默认 --fill-gaps（配合 --to 排除 2026-01-05 分区）：与 factor-engine 逐位一致；
	//    填充行 t=5 只参与窗口计算，不作为独立输出行写出，通过 t=6 真实行的 lag(..., 1) 校验 t=5 逐列填充值。
	var out bytes.Buffer
	err := RunEval(EvalOptions{
		Library:   libPath,
		FactorIDs: []string{"parity"},
		Input:     root,
		Freq:      "1h",
		To:        "2026-01-02T00:00:00Z",
	}, &out)
	require.NoError(t, err)

	recs, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, recs, 7, "表头 + 6 根真实行（填充行 t=5 不作为独立输出行写出）")
	for _, r := range recs[1:] {
		require.NotEqual(t, t0.Add(5*time.Hour).Format(time.RFC3339), r[0], "填充行 t=5 不得作为独立输出行写出")
	}

	// t=6 真实行（下标 6）：通过 lag(..., 1) 验证 t=5 填充行的精确取值，以及 t=6 本身的 ma3 与 is_filled=0。
	t6 := recs[6]
	require.Equal(t, t0.Add(6*time.Hour).Format(time.RFC3339), t6[0])
	var ma3 float64
	_, err = fmt.Sscanf(t6[3], "%f", &ma3)
	require.NoError(t, err)
	require.InDelta(t, (109.0+109.0+111.0)/3.0, ma3, 1e-12)
	require.Equal(t, "109", t6[4], "t=5 的 open 应按 prev_close 填充为上一期 close=109")
	require.Equal(t, "0", t6[5], "t=5 的 volume 应按 zero 填充为 0")
	require.Equal(t, "0", t6[6], "t=5 的 dataset.json 自定义 fill=zero 应生效")
	require.Equal(t, "0.001", t6[7], "t=5 的 funding_rate 应按 prev 延续")
	require.Equal(t, "1", t6[8], "t=5 填充行 is_filled 必须为 1")
	require.Equal(t, "0", t6[9], "t=6 真实行 is_filled 必须为 0")

	// 2. --no-fill-gaps：退回旧空洞屏蔽模式，不输出 t=5，且 t=6 因窗口跨空洞被屏蔽为空。
	out.Reset()
	err = RunEval(EvalOptions{
		Library:    libPath,
		FactorIDs:  []string{"parity"},
		Input:      root,
		Freq:       "1h",
		To:         "2026-01-02T00:00:00Z",
		NoFillGaps: true,
	}, &out)
	require.NoError(t, err)
	recsNoFill, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, recsNoFill, 7, "表头 + 6 根真实行")
	require.Equal(t, "", recsNoFill[6][3], "关闭填充时跨空洞窗口 ma3 应被屏蔽为空")

	// 3. 软链接输入目录：EvalSymlinks 应正常解析并读出全部文件。
	symDir := filepath.Join(t.TempDir(), "archive_link")
	require.NoError(t, os.Symlink(root, symDir))
	out.Reset()
	require.NoError(t, RunEval(EvalOptions{
		Library:   libPath,
		FactorIDs: []string{"parity"},
		Input:     symDir,
		Freq:      "1h",
		To:        "2026-01-02T00:00:00Z",
	}, &out))
	recsSym, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, recsSym, 7)

	// 4. FillPrevClose 遇 close=NULL 及连续 2 根缺失 + dataset.json 损坏报错 + 跨文件重复行报错。
	// 构造 16 根小时线中缺失 14:00、15:00 两根（空洞占比 2/17 < 15%，模拟连续市场短时停机）。
	lagOpenLib := filepath.Join(t.TempDir(), "open_lag.yaml")
	require.NoError(t, os.WriteFile(lagOpenLib, []byte("- factor_id: op\n  name: op\n  spec: |\n    outputs:\n      lag1: delay(open, 1)\n      lag2: delay(open, 2)\n"), 0o600))

	// 4a) 输入含 close 列但 13:00 的 close 为空、open=100：与生产 seriesstore.fillRow 一致，14:00/15:00 缺期 open 应填 NULL（""），不退回 100。
	var nullCloseBuf strings.Builder
	nullCloseBuf.WriteString("data_time,subject_id,open,close\n")
	for h := 0; h <= 12; h++ {
		fmt.Fprintf(&nullCloseBuf, "%s,BTC,100,101\n", time.Date(2026, 1, 1, h, 0, 0, 0, time.UTC).Format(time.RFC3339))
	}
	nullCloseBuf.WriteString("2026-01-01T13:00:00Z,BTC,100,\n")
	nullCloseBuf.WriteString("2026-01-01T16:00:00Z,BTC,120,121\n")
	nullCloseCSV := filepath.Join(t.TempDir(), "null_close.csv")
	require.NoError(t, os.WriteFile(nullCloseCSV, []byte(nullCloseBuf.String()), 0o600))
	out.Reset()
	require.NoError(t, RunEval(EvalOptions{
		Library:   lagOpenLib,
		FactorIDs: []string{"op"},
		Input:     nullCloseCSV,
		Freq:      "1h",
	}, &out))
	recsNullClose, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, recsNullClose, 16, "表头 + 15 根真实行（不含 14:00/15:00 填充行）")
	lastNullClose := recsNullClose[len(recsNullClose)-1]
	require.Equal(t, "2026-01-01T16:00:00Z", lastNullClose[0])
	require.Equal(t, "", lastNullClose[3], "连续第二根缺期 15:00 的 open 应保持 NaN")
	require.Equal(t, "", lastNullClose[4], "close 为 NULL 时 14:00 填充行 open 必须传播 NaN 而非退回上一根 open")

	// 4b) dataset.json 将 close 设为 fill=zero 且因子仅引用 open，连续缺 14:00/15:00 两期：14:00 取上一根 close=105，15:00 随 close 推进为 0。
	zeroCloseDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(zeroCloseDir, "dataset.json"), []byte(`{"columns":[{"name":"close","attributes":{"fill":"zero"}}]}`), 0o600))
	var zeroCloseBuf strings.Builder
	zeroCloseBuf.WriteString("data_time,subject_id,open,close\n")
	for h := 0; h <= 13; h++ {
		fmt.Fprintf(&zeroCloseBuf, "%s,BTC,100,105\n", time.Date(2026, 1, 1, h, 0, 0, 0, time.UTC).Format(time.RFC3339))
	}
	zeroCloseBuf.WriteString("2026-01-01T16:00:00Z,BTC,120,121\n")
	require.NoError(t, os.WriteFile(filepath.Join(zeroCloseDir, "bars.csv"), []byte(zeroCloseBuf.String()), 0o600))
	out.Reset()
	require.NoError(t, RunEval(EvalOptions{
		Library:   lagOpenLib,
		FactorIDs: []string{"op"},
		Input:     zeroCloseDir,
		Freq:      "1h",
	}, &out))
	recsZC, err := csv.NewReader(strings.NewReader(out.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, recsZC, 16)
	lastZC := recsZC[len(recsZC)-1]
	require.Equal(t, "0", lastZC[3], "15:00 第 2 缺期的 open 应随 close(fill=zero) 推进为 0")
	require.Equal(t, "105", lastZC[4], "14:00 第 1 缺期的 open 应取 13:00 的 close=105")

	// 4c) 损坏的 dataset.json 必须直接报错，不能静默忽略。
	badMetaDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badMetaDir, "dataset.json"), []byte("{bad json"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(badMetaDir, "bars.csv"), []byte("data_time,subject_id,open\n2026-01-01T00:00:00Z,BTC,1\n"), 0o600))
	err = RunEval(EvalOptions{Library: lagOpenLib, FactorIDs: []string{"op"}, Input: badMetaDir, Freq: "1h"}, &bytes.Buffer{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "解析归档元数据")

	// 4d) 跨文件重复 (subject_id, series_tag, data_time) 必须报错。
	dupDir := t.TempDir()
	dupRow := "data_time,subject_id,open\n2026-01-01T00:00:00Z,BTC,10\n"
	require.NoError(t, os.WriteFile(filepath.Join(dupDir, "a.csv"), []byte(dupRow), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dupDir, "b.csv"), []byte(dupRow), 0o600))
	err = RunEval(EvalOptions{Library: lagOpenLib, FactorIDs: []string{"op"}, Input: dupDir, Freq: "1h"}, &bytes.Buffer{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "身份重复")

	// 4e) 月分区裁剪：202601.csv.gz 与 202603.csv.gz，按 --from 2026-03-01 过滤只读 1 个文件。
	monthDir := t.TempDir()
	writeGzipFile(t, filepath.Join(monthDir, "2026", "202601.csv.gz"), "data_time,subject_id,open\n2026-01-10T00:00:00Z,BTC,10\n")
	writeGzipFile(t, filepath.Join(monthDir, "2026", "202603.csv.gz"), "data_time,subject_id,open\n2026-03-10T00:00:00Z,BTC,30\n")
	flt, err := parseTimeFilter("2026-03-01", "")
	require.NoError(t, err)
	loadedMonth, err := readBarsInput(monthDir, readBarsOptions{numericColumns: []string{"open"}, filter: flt})
	require.NoError(t, err)
	require.Equal(t, 1, loadedMonth.filesRead)
	require.Len(t, loadedMonth.rows, 1)
}

func TestInspectSixTipsFrequenciesCoverageAndFormats(t *testing.T) {
	// 构造 300 期 × 3 标的：覆盖逐期、周频(5)、月频(22)、季频(66)、静态字段、缺失值、零值、长尾极值与字符串行业列。
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var b strings.Builder
	b.WriteString("data_time,subject_id,series_tag,daily_px,weekly_f,monthly_f,quarterly_f,static_ind,sparse_zero,sector\n")
	subjects := []string{"A", "B", "C"}
	sectors := []string{"科技", "金融", "消费"}
	for d := 0; d < 300; d++ {
		ts := start.AddDate(0, 0, d).Format(time.RFC3339)
		for si, sub := range subjects {
			daily := 100.0 + float64(d)*0.5 + float64(si)*10 + math.Sin(float64(d+si))
			weekly := float64(d/5+1) * float64(si+1)
			monthly := float64(d/22+1) * float64(si+1)
			quarterly := float64(d/66+1) * float64(si+1)
			staticInd := float64(801010 + si)
			sparseZero := "0"
			if d%10 == 0 {
				sparseZero = fmt.Sprintf("%.2f", float64(d+1)*100)
			}
			// 人为让 C 在前 150 期缺少 daily_px，测试截面覆盖率均值/最小/最大。
			dailyStr := fmt.Sprintf("%.6f", daily)
			if si == 2 && d < 150 {
				dailyStr = ""
			}
			fmt.Fprintf(&b, "%s,%s,default,%s,%.2f,%.2f,%.2f,%.0f,%s,%s\n",
				ts, sub, dailyStr, weekly, monthly, quarterly, staticInd, sparseZero, sectors[si])
		}
	}
	inputPath := filepath.Join(t.TempDir(), "inspect.csv.gz")
	writeGzipFile(t, inputPath, b.String())

	var jsonBuf bytes.Buffer
	require.NoError(t, RunInspect(InspectOptions{
		Input:  inputPath,
		Freq:   "1d",
		Format: "json",
	}, &jsonBuf))

	var res InspectResult
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &res))
	require.Equal(t, 1, res.FilesRead)
	require.Equal(t, 900, res.TotalRows)
	require.Equal(t, 3, res.Subjects)
	require.Equal(t, 300, res.Periods)

	byCol := map[string]ColumnInspect{}
	for _, c := range res.Columns {
		byCol[c.Column] = c
	}
	require.Equal(t, "per_bar", byCol["daily_px"].InferredFrequency)
	require.InDelta(t, 5.0/6.0, byCol["daily_px"].CSCoverageMean, 1e-9)
	require.InDelta(t, 2.0/3.0, byCol["daily_px"].CSCoverageMin, 1e-9)
	require.InDelta(t, 1.0, byCol["daily_px"].CSCoverageMax, 1e-9)

	require.Equal(t, "weekly_like", byCol["weekly_f"].InferredFrequency)
	require.Equal(t, "monthly_like", byCol["monthly_f"].InferredFrequency)
	require.Equal(t, "quarterly_like", byCol["quarterly_f"].InferredFrequency)
	require.Equal(t, "static", byCol["static_ind"].InferredFrequency)

	// sparse_zero 有 90% 零值，必须触发零值告警。
	require.NotNil(t, byCol["sparse_zero"].ZeroRatio)
	require.InDelta(t, 0.9, *byCol["sparse_zero"].ZeroRatio, 1e-9)
	require.NotEmpty(t, byCol["sparse_zero"].Warnings)

	// 字符串分类列
	require.Equal(t, "string", byCol["sector"].Kind)
	require.Equal(t, 3, byCol["sector"].DistinctStrings)
	require.Equal(t, "static", byCol["sector"].InferredFrequency)

	// Markdown 与 CSV 输出正常
	var mdBuf, csvBuf bytes.Buffer
	require.NoError(t, RunInspect(InspectOptions{Input: inputPath, Columns: []string{"daily_px", "quarterly_f"}, Format: "markdown"}, &mdBuf))
	require.Contains(t, mdBuf.String(), "数据体检报告（6 Tips）")
	require.Contains(t, mdBuf.String(), "季频级")
	require.NoError(t, RunInspect(InspectOptions{Input: inputPath, Columns: []string{"daily_px", "quarterly_f"}, Format: "csv"}, &csvBuf))
	csvRecs, err := csv.NewReader(strings.NewReader(csvBuf.String())).ReadAll()
	require.NoError(t, err)
	require.Len(t, csvRecs, 3)
}

func TestSpearmanCorrelationMatchesScipyWithTies(t *testing.T) {
	// 与 scipy.stats.spearmanr([10, 20, 20, 30, 40, 40, 50], [1, 3, 2, 4, 6, 6, 5]) 精确对拍：
	// rx = [1, 2.5, 2.5, 4, 5.5, 5.5, 7], ry = [1, 3, 2, 4, 6.5, 6.5, 5]
	// sum_dx2 = 27.0, sum_dy2 = 27.5, sum_dxdy = 24.0 => rho = 24.0 / sqrt(27 * 27.5) = 0.8807710121010884
	x := []float64{10, 20, 20, 30, 40, 40, 50}
	y := []float64{1, 3, 2, 4, 6, 6, 5}
	got := spearmanCorrelation(x, y)
	require.NotNil(t, got)
	want := 24.0 / math.Sqrt(27.0*27.5)
	require.InDelta(t, want, *got, 1e-12)
}

func TestReportWhiteNoiseLinearSignalAdjAndGroupNeutral(t *testing.T) {
	// 1. 白噪声验收：500 标的 × 500 期纯随机因子，IC 均值接近 0、t-stat 不显著。
	{
		rng := rand.New(rand.NewSource(42))
		numSubj, numBars := 500, 500
		signal := make([][]float64, numSubj)
		ret1 := make([][]float64, numSubj)
		realP := make([][]bool, numSubj)
		series := make([]exec.SeriesKey, numSubj)
		bucket := make([]int, numSubj)
		for s := 0; s < numSubj; s++ {
			signal[s] = make([]float64, numBars)
			ret1[s] = make([]float64, numBars)
			realP[s] = make([]bool, numBars)
			series[s] = exec.SeriesKey{Subject: fmt.Sprintf("S%03d", s)}
			bucket[s] = s
			for ti := 0; ti < numBars; ti++ {
				signal[s][ti] = rng.NormFloat64()
				ret1[s][ti] = rng.NormFloat64() * 0.02
				realP[s][ti] = true
			}
		}
		rep := evaluateSignal(signalEvalInput{
			factorID:        "noise",
			outputName:      "noise",
			signal:          signal,
			totalRealRows:   numSubj * numBars,
			tagBuckets:      [][]int{bucket},
			primaryTagIndex: 0,
			series:          series,
			horizons:        []int{1},
			decayLags:       []int{1, 2},
			quantiles:       5,
			fwdReturns:      map[int][][]float64{1: ret1},
			periodsPerYear:  244,
		})
		ic := rep.Horizons[0].IC
		require.Equal(t, numBars, ic.Periods)
		require.NotNil(t, ic.ICMean)
		require.NotNil(t, ic.RankICMean)
		require.NotNil(t, ic.RankICTStat)
		require.InDelta(t, 0.0, *ic.ICMean, 0.01)
		require.InDelta(t, 0.0, *ic.RankICMean, 0.01)
		require.Less(t, math.Abs(*ic.RankICTStat), 2.5, "纯白噪声 t-stat 不应显著")
	}

	// 2. 端到端完整报告：构造含已知线性预测因子、纯行业偏移因子、A 股 10 送 10 除权日（adj_factor 翻倍）的数据集。
	rng := rand.New(rand.NewSource(2026))
	numSubj := 20
	numDays := 60
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 先生成每期真实复权收益率 r[s][t]（t -> t+1），每日行业方向随机独立（±1），使相邻两期收益无持续自相关。
	groups := []string{"银行", "科技"}
	dayIndSign := make([]float64, numDays)
	for d := 0; d < numDays; d++ {
		if rng.Intn(2) == 0 {
			dayIndSign[d] = 1.0
		} else {
			dayIndSign[d] = -1.0
		}
	}
	rets := make([][]float64, numSubj)
	prices := make([][]float64, numSubj)
	adjs := make([][]float64, numSubj)
	for s := 0; s < numSubj; s++ {
		rets[s] = make([]float64, numDays)
		prices[s] = make([]float64, numDays)
		adjs[s] = make([]float64, numDays)
		prices[s][0] = 100.0
		adjs[s][0] = 1.0
		for d := 0; d < numDays-1; d++ {
			indBias := 0.015 * dayIndSign[d]
			if s%2 == 1 {
				indBias = -indBias
			}
			r := indBias + 0.015*rng.NormFloat64()
			rets[s][d] = r
			// 第 30 天模拟全市场 10 送 10：未复权 close 减半，adj_factor 翻倍，复权后收益保持连续。
			if d+1 == 30 {
				adjs[s][d+1] = adjs[s][d] * 2.0
				prices[s][d+1] = prices[s][d] * (1 + r) / 2.0
			} else {
				adjs[s][d+1] = adjs[s][d]
				prices[s][d+1] = prices[s][d] * (1 + r)
			}
		}
	}

	var csvData strings.Builder
	csvData.WriteString("data_time,subject_id,series_tag,close,adj_factor,sw_l1,oracle_sig,ind_only_sig\n")
	for d := 0; d < numDays; d++ {
		ts := start.AddDate(0, 0, d).Format(time.RFC3339)
		for s := 0; s < numSubj; s++ {
			// oracle_sig = 真实下一期复权收益 + 小噪声 -> 强正 IC、严格单调分层、Lag 2 衰减归零
			oracle := rets[s][d] + 0.002*rng.NormFloat64()
			// ind_only_sig 仅编码当日行业方向（组内只加微小无关噪声）-> 原始 IC 高，但行业中性化后 IC 归零
			indSig := dayIndSign[d]
			if s%2 == 1 {
				indSig = -indSig
			}
			indSig += 1e-4 * rng.NormFloat64()
			fmt.Fprintf(&csvData, "%s,STK%02d,default,%.8f,%.4f,%s,%.8f,%.8f\n",
				ts, s, prices[s][d], adjs[s][d], groups[s%2], oracle, indSig)
		}
	}
	dir := t.TempDir()
	dataPath := filepath.Join(dir, "2026", "202601.csv.gz")
	writeGzipFile(t, dataPath, csvData.String())

	libPath := filepath.Join(dir, "factors.yaml")
	libYAML := `- factor_id: oracle
  name: 已知线性信号
  spec: |
    output: oracle_sig + 0
- factor_id: ind_bias
  name: 纯行业偏置信号
  spec: |
    output: ind_only_sig + 0
`
	require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o600))

	// 批量运行库内全部因子（不指定 --factor-id），开启 --adj-col 与 --group-col。
	rep, err := ComputeReport(ReportOptions{
		Library:   libPath,
		Input:     dir,
		Freq:      "1d",
		Horizons:  []int{1, 5},
		DecayLags: []int{1, 2, 3},
		Quantiles: 5,
		AdjCol:    "adj_factor",
		GroupCol:  "sw_l1",
		Workers:   2,
	})
	require.NoError(t, err)
	require.Len(t, rep.Factors, 2)
	require.Equal(t, 1, rep.FilesRead)
	require.Equal(t, numDays, rep.Periods)

	oracleRep := rep.Factors[0]
	require.Equal(t, "oracle", oracleRep.FactorID)
	h1 := oracleRep.Horizons[0]
	require.Equal(t, 1, h1.Horizon)
	require.NotNil(t, h1.IC.RankICMean)
	require.Greater(t, *h1.IC.RankICMean, 0.90)
	require.NotNil(t, h1.Monotonicity)
	require.InDelta(t, 1.0, *h1.Monotonicity, 1e-12, "已知线性信号 5 分层收益必须严格单调递增")
	for g := 1; g < len(h1.Quantiles); g++ {
		require.Greater(t, *h1.Quantiles[g].MeanReturn, *h1.Quantiles[g-1].MeanReturn)
	}
	require.NotNil(t, h1.LongShort)
	require.NotNil(t, h1.LongShort.Sharpe)
	require.Greater(t, *h1.LongShort.Sharpe, 5.0)
	require.NotNil(t, h1.LongShort.AvgTurnover)
	require.NotNil(t, h1.LongShort.GrossMarginBps)
	require.Greater(t, *h1.LongShort.GrossMarginBps, 0.0)
	// 衰减：Lag 1 极高，Lag 2 骤降至接近 0（因为 oracle_sig 只预测下一期）。
	require.Len(t, oracleRep.Decay, 3)
	require.NotNil(t, oracleRep.Decay[0].StepRankIC)
	require.NotNil(t, oracleRep.Decay[1].StepRankIC)
	require.Greater(t, *oracleRep.Decay[0].StepRankIC, 0.90)
	require.Less(t, math.Abs(*oracleRep.Decay[1].StepRankIC), 0.15)
	// 分行业明细包含 银行、科技 两组
	require.Len(t, h1.GroupBreakdown, 2)
	require.Equal(t, "科技", h1.GroupBreakdown[0].Group)
	require.Equal(t, "银行", h1.GroupBreakdown[1].Group)

	// 纯行业偏置信号：原始 RankIC 很高，但分组中性化后 RankIC 应大幅坍塌至接近 0。
	indRep := rep.Factors[1]
	indH1 := indRep.Horizons[0]
	require.NotNil(t, indH1.IC.RankICMean)
	require.NotNil(t, indH1.GroupNeutralIC)
	require.NotNil(t, indH1.GroupNeutralIC.RankICMean)
	require.Greater(t, *indH1.IC.RankICMean, 0.40)
	require.Less(t, math.Abs(*indH1.GroupNeutralIC.RankICMean), 0.15)

	// 对比不传 --adj-col 时第 30 天 10 送 10 除权造成的 -50% 假下跌：Q5 累计收益会被腰斩。
	repUnadj, err := ComputeReport(ReportOptions{
		Library:   libPath,
		FactorIDs: []string{"oracle"},
		Input:     dir,
		Freq:      "1d",
		Horizons:  []int{1},
		Quantiles: 5,
	})
	require.NoError(t, err)
	adjQ5Total := h1.Quantiles[4].TotalReturn
	unadjQ5Total := repUnadj.Factors[0].Horizons[0].Quantiles[4].TotalReturn
	require.Greater(t, adjQ5Total-unadjQ5Total, 0.4, "未传 --adj-col 时 10 送 10 除权应造成显著假亏损，传入后恢复正常")

	// 验证 Markdown / JSON / CSV 三种输出格式均可成功渲染。
	for _, fmtName := range []string{"markdown", "json", "csv"} {
		var buf bytes.Buffer
		require.NoError(t, writeReportOutput(rep, fmtName, "", &buf))
		require.NotEmpty(t, buf.String())
	}
}

func TestInspectSparseEventsWholeRowDropShortSampleAndEdgePrecision(t *testing.T) {
	// 1. 稀疏季频事件列（每 66 期仅公布 1 天、其余 65 天留空）、1e-13 量级变动列、19 位整数递增列与混合脏文本列。
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var b strings.Builder
	b.WriteString("data_time,subject_id,roe_event,tiny_sig,big_id,dirty_num\n")
	for d := 0; d < 300; d++ {
		ts := start.AddDate(0, 0, d).Format(time.RFC3339)
		roe := ""
		if d%66 == 0 {
			roe = fmt.Sprintf("%.2f", float64(d/66+1)*10.0)
		}
		tiny := fmt.Sprintf("%.16e", float64(d+1)*1e-13)
		// 2^53 与 2^53+1 转 float64 均舍入到同一数值 9007199254740992；逐期交替可在 int64 下得 100% 变动，退化为 float64 则错判 0% 静态。
		bigID := "9007199254740992"
		if d%2 == 1 {
			bigID = "9007199254740993"
		}
		dirty := fmt.Sprintf("%d", d)
		if d == 150 {
			dirty = "-"
		}
		fmt.Fprintf(&b, "%s,S1,%s,%s,%s,%s\n", ts, roe, tiny, bigID, dirty)
	}
	path := filepath.Join(t.TempDir(), "edge.csv")
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o600))
	var out bytes.Buffer
	require.NoError(t, RunInspect(InspectOptions{Input: path, Format: "json"}, &out))
	var res InspectResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &res))
	byCol := map[string]ColumnInspect{}
	for _, c := range res.Columns {
		byCol[c.Column] = c
	}
	require.Equal(t, "quarterly_like", byCol["roe_event"].InferredFrequency, "未前向填充的季频事件列不得误判为 per_bar")
	require.NotNil(t, byCol["roe_event"].MedianUpdateInterval)
	require.InDelta(t, 66.0, *byCol["roe_event"].MedianUpdateInterval, 1e-9)
	require.True(t, strings.Contains(strings.Join(byCol["roe_event"].Warnings, ";"), "稀疏事件型"))

	require.Equal(t, "per_bar", byCol["tiny_sig"].InferredFrequency, "1e-13 量级变动不得因绝对阈值误判为静态")
	require.Equal(t, "per_bar", byCol["big_id"].InferredFrequency, "19 位整数递增不得因 float64 截断误判为静态")
	require.Equal(t, "string", byCol["dirty_num"].Kind)
	require.True(t, strings.Contains(strings.Join(byCol["dirty_num"].Warnings, ";"), "混合了"))

	// 2. 整行缺失检测：10 个标的前 5 天全到位，后 5 天仅 2 个标的出整行（无空单元格）。
	// 全池截面覆盖率均值应为 60%、最小 20%，而行内非空率为 100%。
	var dropBuf strings.Builder
	dropBuf.WriteString("data_time,subject_id,close\n")
	for d := 0; d < 10; d++ {
		ts := start.AddDate(0, 0, d).Format(time.RFC3339)
		cnt := 10
		if d >= 5 {
			cnt = 2
		}
		for s := 0; s < cnt; s++ {
			fmt.Fprintf(&dropBuf, "%s,S%02d,%.2f\n", ts, s, float64(100+d+s))
		}
	}
	dropPath := filepath.Join(t.TempDir(), "drop.csv")
	require.NoError(t, os.WriteFile(dropPath, []byte(dropBuf.String()), 0o600))
	out.Reset()
	require.NoError(t, RunInspect(InspectOptions{Input: dropPath, Format: "json"}, &out))
	var dropRes InspectResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &dropRes))
	require.Len(t, dropRes.Columns, 1)
	require.InDelta(t, 0.6, dropRes.Columns[0].CSCoverageMean, 1e-9)
	require.InDelta(t, 0.2, dropRes.Columns[0].CSCoverageMin, 1e-9)
	require.InDelta(t, 1.0, dropRes.Columns[0].RowNonNullMean, 1e-9)

	// 3. 短样本保护：20 期月频常量与 120 期年频常量均应判定为 insufficient_data，而非误判 static/sparse。
	var shortBuf strings.Builder
	shortBuf.WriteString("data_time,subject_id,annual_const\n")
	for d := 0; d < 120; d++ {
		fmt.Fprintf(&shortBuf, "%s,S1,42\n", start.AddDate(0, 0, d).Format(time.RFC3339))
	}
	shortPath := filepath.Join(t.TempDir(), "short.csv")
	require.NoError(t, os.WriteFile(shortPath, []byte(shortBuf.String()), 0o600))
	out.Reset()
	require.NoError(t, RunInspect(InspectOptions{Input: shortPath, Format: "json"}, &out))
	var shortRes InspectResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &shortRes))
	require.Equal(t, "insufficient_data", shortRes.Columns[0].InferredFrequency)

	// 4. 跨归档分区文件 Schema 演进（后期分区新增列）默认全列 inspect 不得发生切片越界 panic，且早期缺列记为缺失。
	schemaDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "20260101.csv"), []byte(
		"data_time,subject_id,close\n"+
			"2026-01-01T00:00:00Z,A,10\n"+
			"2026-01-01T00:00:00Z,B,20\n",
	), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "20260102.csv"), []byte(
		"data_time,subject_id,close,new_col\n"+
			"2026-01-02T00:00:00Z,A,11,100\n"+
			"2026-01-02T00:00:00Z,B,21,200\n",
	), 0o600))
	out.Reset()
	require.NoError(t, RunInspect(InspectOptions{Input: schemaDir, Format: "json"}, &out))
	var schemaRes InspectResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &schemaRes))
	require.Len(t, schemaRes.Columns, 2)
	sByCol := map[string]ColumnInspect{}
	for _, c := range schemaRes.Columns {
		sByCol[c.Column] = c
	}
	require.Equal(t, 4, sByCol["close"].ValidRows)
	require.Equal(t, 2, sByCol["new_col"].ValidRows)
	require.Equal(t, 2, sByCol["new_col"].MissingRows)
	require.InDelta(t, 0.5, sByCol["new_col"].CSCoverageMean, 1e-9)
}

func TestReportNeweyWestMultiTagBankruptcyHolidayGuardAndExactHandCalc(t *testing.T) {
	// 1. Newey-West HAC t-stat（lag = h - 1）：慢变 AR(0.98) 噪声在 H=20 下，NW t-stat 显著压低重叠虚高。
	{
		rng := rand.New(rand.NewSource(7))
		T, N, h := 300, 30, 20
		sig := make([][]float64, N)
		ret1 := make([][]float64, N)
		effP := make([][]float64, N)
		realP := make([][]bool, N)
		series := make([]exec.SeriesKey, N)
		bucket := make([]int, N)
		for s := 0; s < N; s++ {
			sig[s] = make([]float64, T)
			ret1[s] = make([]float64, T)
			effP[s] = make([]float64, T)
			realP[s] = make([]bool, T)
			series[s] = exec.SeriesKey{Subject: fmt.Sprintf("S%02d", s)}
			bucket[s] = s
			sig[s][0] = rng.NormFloat64()
			effP[s][0] = 100
			realP[s][0] = true
			for ti := 1; ti < T; ti++ {
				sig[s][ti] = 0.98*sig[s][ti-1] + rng.NormFloat64()
				r := 0.02 * rng.NormFloat64()
				effP[s][ti] = effP[s][ti-1] * (1 + r)
				realP[s][ti] = true
			}
		}
		ret20 := buildForwardReturns(effP, realP, h)
		icH20 := computeCrossSectionIC(sig, ret20, [][]int{bucket}, T, h-1)
		icNaive := computeCrossSectionIC(sig, ret20, [][]int{bucket}, T, 0)
		require.Equal(t, h-1, icH20.NWLag)
		require.NotNil(t, icH20.ICTStat)
		require.NotNil(t, icNaive.ICTStat)
		// 对同一条高度自相关的 H=20 重叠 IC 序列，NW 标准误显著大于朴素标准误，从而 |t_NW| < |t_naive|。
		require.Less(t, math.Abs(*icH20.ICTStat), math.Abs(*icNaive.ICTStat)*0.6)

		// 1b. Newey-West 按真实时间下标差 (ti - tj) 匹配滞后，而非样本序号差：
		//     观测落在 t = 0, 5, 10, ..., 95，每两相邻观测间隔 5 > nwLag=2，所有滞后交叉项均为 0，故 NW t-stat 必须严格等于 nwLag=0 的朴素 t-stat。
		spaced := make([]timedObs, 20)
		for i := range spaced {
			spaced[i] = timedObs{t: i * 5, val: 0.05 + 0.03*math.Sin(float64(i)*0.25)}
		}
		stSpacedNW := summarizeICSeries(spaced, nil, 2)
		stSpacedNaive := summarizeICSeries(spaced, nil, 0)
		require.NotNil(t, stSpacedNW.ICTStat)
		require.NotNil(t, stSpacedNaive.ICTStat)
		require.InDelta(t, *stSpacedNaive.ICTStat, *stSpacedNW.ICTStat, 1e-12, "跨缺口时间差 > nwLag 时不得按样本序号错误计入滞后自协方差")
	}

	// 2. 股票日线漏传 --observed-grid 拦截保护（同时覆盖多标的与单标的）：
	//    4 周（20 个交易日 + 6 个周末日，空时刻 6/26 ≈ 23%）必须报错提醒 --observed-grid；
	//    补上 --observed-grid 后正常运行，且 1h 观测网格年化为 244*4；无 series_tag 列时 JSON 不输出 [""]。
	{
		dir := t.TempDir()
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: m\n  name: m\n  spec: \"output: ts_mean(close, 3)\\n\"\n"), 0o600))
		var sb, singleStock strings.Builder
		sb.WriteString("data_time,subject_id,close\n")
		singleStock.WriteString("data_time,subject_id,close\n")
		day0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC) // 周一
		for w := 0; w < 4; w++ {
			for wd := 0; wd < 5; wd++ {
				ts := day0.AddDate(0, 0, w*7+wd).Format(time.RFC3339)
				fmt.Fprintf(&singleStock, "%s,600519.SH,%.2f\n", ts, float64(100+w*5+wd))
				for s := 1; s <= 4; s++ {
					fmt.Fprintf(&sb, "%s,STK%d,%.2f\n", ts, s, float64(10*s+w*5+wd))
				}
			}
		}
		csvPath := filepath.Join(dir, "stock.csv")
		singleCSVPath := filepath.Join(dir, "stock_single.csv")
		require.NoError(t, os.WriteFile(csvPath, []byte(sb.String()), 0o600))
		require.NoError(t, os.WriteFile(singleCSVPath, []byte(singleStock.String()), 0o600))

		_, err := ComputeReport(ReportOptions{Library: libPath, Input: csvPath, Freq: "1d", Horizons: []int{1}, Quantiles: 2})
		require.Error(t, err)
		require.Contains(t, err.Error(), "--observed-grid")

		err = RunEval(EvalOptions{Library: libPath, FactorIDs: []string{"m"}, Input: csvPath, Freq: "1d"}, &bytes.Buffer{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "--observed-grid")

		// 单标的股票漏传 --observed-grid 同样必须拦截，不得静默填充周末日。
		err = RunEval(EvalOptions{Library: libPath, FactorIDs: []string{"m"}, Input: singleCSVPath, Freq: "1d"}, &bytes.Buffer{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "--observed-grid")

		repOK, err := ComputeReport(ReportOptions{Library: libPath, Input: csvPath, Freq: "1d", ObservedGrid: true, Horizons: []int{1}, Quantiles: 2})
		require.NoError(t, err)
		require.InDelta(t, 244.0, repOK.PeriodsPerYear, 1e-12)
		require.Empty(t, repOK.SeriesTags, "无 series_tag 列时不应序列化为空串数组")

		// 验证观测网格日内 1h 年化系数 = 244 * 4 = 976
		b1h, err := parseEvalFrequency("1h")
		require.NoError(t, err)
		require.InDelta(t, 244.0*4.0, estimatePeriodsPerYear(b1h, true), 1e-12)
	}

	// 3. 多 series_tag 口径一致：2 个相同 tag 不得把期数翻倍或虚增 t-stat，且 Warnings 与 QuantileSeriesTag 显式披露。
	{
		dir := t.TempDir()
		libPath := filepath.Join(dir, "lib.yaml")
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: f\n  name: f\n  spec: \"output: sig + 0\\n\"\n"), 0o600))
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var singleBuf, dualBuf strings.Builder
		singleBuf.WriteString("data_time,subject_id,series_tag,close,sig\n")
		dualBuf.WriteString("data_time,subject_id,series_tag,close,sig\n")
		rng := rand.New(rand.NewSource(99))
		for d := 0; d < 25; d++ {
			ts := start.AddDate(0, 0, d).Format(time.RFC3339)
			for s := 0; s < 6; s++ {
				px := 100.0 * math.Exp(0.01*float64(d)*float64(s+1)/6.0+0.005*rng.NormFloat64())
				sv := float64(s) + 0.1*rng.NormFloat64()
				fmt.Fprintf(&singleBuf, "%s,A%d,spot,%.6f,%.6f\n", ts, s, px, sv)
				fmt.Fprintf(&dualBuf, "%s,A%d,spot,%.6f,%.6f\n", ts, s, px, sv)
				fmt.Fprintf(&dualBuf, "%s,A%d,perp,%.6f,%.6f\n", ts, s, px, sv)
			}
		}
		pSingle := filepath.Join(dir, "single.csv")
		pDual := filepath.Join(dir, "dual.csv")
		require.NoError(t, os.WriteFile(pSingle, []byte(singleBuf.String()), 0o600))
		require.NoError(t, os.WriteFile(pDual, []byte(dualBuf.String()), 0o600))

		rSingle, err := ComputeReport(ReportOptions{Library: libPath, Input: pSingle, Freq: "1d", Horizons: []int{1}, Quantiles: 3})
		require.NoError(t, err)
		rDual, err := ComputeReport(ReportOptions{Library: libPath, Input: pDual, Freq: "1d", Horizons: []int{1}, Quantiles: 3})
		require.NoError(t, err)
		require.Equal(t, rSingle.Factors[0].Horizons[0].IC.Periods, rDual.Factors[0].Horizons[0].IC.Periods)
		require.InDelta(t, *rSingle.Factors[0].Horizons[0].IC.ICTStat, *rDual.Factors[0].Horizons[0].IC.ICTStat, 1e-12)
		// 衰减同样按同日跨 tag 汇总，期数与数值不得因双 tag 翻倍。
		require.Equal(t, rSingle.Factors[0].Decay[0].AutocorrPeriods, rDual.Factors[0].Decay[0].AutocorrPeriods)
		require.Equal(t, rSingle.Factors[0].Decay[0].StepICPeriods, rDual.Factors[0].Decay[0].StepICPeriods)
		require.InDelta(t, *rSingle.Factors[0].Decay[0].SignalAutocorr, *rDual.Factors[0].Decay[0].SignalAutocorr, 1e-12)
		require.Equal(t, []string{"perp", "spot"}, rDual.SeriesTags)
		require.NotEmpty(t, rDual.QuantileSeriesTag)
		require.NotEmpty(t, rDual.Warnings)
	}

	// 4. 多空爆仓冻结（含爆仓后穿插常信号跳过步）：第 0 期空头暴涨 +300%（权益归零），第 2~4 期常信号跳过，其余大赚；
	//    必须冻结全部统计：Bankrupt=true、Periods=1、ElapsedPeriods=1、SkippedPeriods=0（满足 Elapsed == Periods + Skipped）、
	//    TotalReturn=-1、MaxDrawdown=1、AnnualizedReturn=nil、Sharpe=nil。
	{
		T, N := 12, 4
		sig := make([][]float64, N)
		ret := make([][]float64, N)
		series := make([]exec.SeriesKey, N)
		bucket := []int{0, 1, 2, 3}
		for s := 0; s < N; s++ {
			sig[s] = make([]float64, T)
			ret[s] = make([]float64, T)
			series[s] = exec.SeriesKey{Subject: fmt.Sprintf("S%d", s)}
			for ti := 0; ti < T; ti++ {
				if ti >= 2 && ti <= 4 {
					sig[s][ti] = 1.0 // 爆仓后的常信号跳过步，不得继续递增 SkippedPeriods
				} else {
					sig[s][ti] = float64(s) // Q1={0,1} 空头，Q2={2,3} 多头
				}
				if ti == 0 {
					if s < 2 {
						ret[s][ti] = 3.0 // 空头腿 +300% -> lsRet = 0.5*(0 - 3.0) = -1.5
					} else {
						ret[s][ti] = 0.0
					}
				} else {
					if s < 2 {
						ret[s][ti] = -0.1
					} else {
						ret[s][ti] = 0.15 // 后续虚拟大赚，绝不能污染已爆仓组合
					}
				}
			}
		}
		_, _, ls := computeQuantilesAndLongShort(sig, ret, bucket, series, T, 1, 2, 244)
		require.NotNil(t, ls)
		require.True(t, ls.Bankrupt)
		require.Equal(t, 1, ls.Periods)
		require.Equal(t, 1, ls.ElapsedPeriods)
		require.Equal(t, 0, ls.SkippedPeriods)
		require.Equal(t, ls.ElapsedPeriods, ls.Periods+ls.SkippedPeriods)
		require.InDelta(t, -1.0, ls.TotalReturn, 1e-12)
		require.InDelta(t, 1.0, ls.MaxDrawdown, 1e-12)
		require.Nil(t, ls.AnnualizedReturn)
		require.Nil(t, ls.Sharpe)
	}

	// 5. 小型手算精确对拍：锁死 1x 敞口多空收益、跳过步平仓+重开换手、毛 Margin bps、H=2 非重叠年化、
	//    无前视分桶、无前视分组中性化（t+1 停牌不改变 t 时刻组均值）以及高剔除率 Warnings/Markdown/CSV 披露。
	{
		// 5a) 同向持仓中间空仓跳过（4 标的，Q=2，H=2，periodsPerYear=50）：
		// step 0 (t=0): sig=[1,2,3,4] -> Q1={S0,S1}(-0.25), Q2={S2,S3}(+0.25); ret=[0,0,0.02,0.02] -> lsRet=0.01; 入场 traded=1.0
		// step 1 (t=2): 全常信号 -> 空仓跳过：0 收益，平仓 traded=1.0，单边换手=0.5，prevWeights 清零
		// step 2 (t=4): sig=[1,2,3,4] 与 step 0 持仓完全相同 -> 从空仓重开 traded=1.0，单边换手=0.5；ret=[0,0,0.02,0.02] -> lsRet=0.01
		// 合计：active=2, elapsed=3, skipped=1；totalTraded = 1 + 1 + 1 = 3.0（绝非 1.0）；
		// AvgTurnover = (0.5+0.5)/2 = 0.5（绝非 0）；grossMarginBps = 0.02/3.0*10000 = 66.6667 bps（绝非 200 bps）。
		T := 6
		sigSame := [][]float64{
			{1, 0, 1, 0, 1, 0},
			{2, 0, 1, 0, 2, 0},
			{3, 0, 1, 0, 3, 0},
			{4, 0, 1, 0, 4, 0},
		}
		retSame := [][]float64{
			{0.00, math.NaN(), 0.0, math.NaN(), 0.00, math.NaN()},
			{0.00, math.NaN(), 0.0, math.NaN(), 0.00, math.NaN()},
			{0.02, math.NaN(), 0.0, math.NaN(), 0.02, math.NaN()},
			{0.02, math.NaN(), 0.0, math.NaN(), 0.02, math.NaN()},
		}
		series := []exec.SeriesKey{{Subject: "S0"}, {Subject: "S1"}, {Subject: "S2"}, {Subject: "S3"}}
		_, _, lsSame := computeQuantilesAndLongShort(sigSame, retSame, []int{0, 1, 2, 3}, series, T, 2, 2, 50.0)
		require.NotNil(t, lsSame)
		require.Equal(t, 2, lsSame.Periods)
		require.Equal(t, 3, lsSame.ElapsedPeriods)
		require.Equal(t, 1, lsSame.SkippedPeriods)
		require.InDelta(t, 1.01*1.01-1.0, lsSame.TotalReturn, 1e-12)
		require.NotNil(t, lsSame.AnnualizedReturn)
		require.InDelta(t, math.Pow(1.01*1.01, 50.0/3.0)-1.0, *lsSame.AnnualizedReturn, 1e-12)
		require.NotNil(t, lsSame.AvgTurnover)
		require.InDelta(t, 0.5, *lsSame.AvgTurnover, 1e-12, "跳过步平仓与重开必须计入换手")
		require.NotNil(t, lsSame.GrossMarginBps)
		require.InDelta(t, (0.02/3.0)*10000.0, *lsSame.GrossMarginBps, 1e-9, "同向重开按空仓口径总成交额为 3，毛 Margin 约 66.67 bps")

		// 5b) 无前视分桶验证：6 个标的 sig=[1,2,3,4,5,6]，Q=3 -> Q1={S0,S1}, Q2={S2,S3}, Q3={S4,S5}。
		// 若 S0 在 t+1 停牌（ret=NaN），按 t 时刻信号分桶后 Q1 仅剩 S1(ret=0.01)，Q2 仍是 {S2,S3}（平均 0.02），不会被 S0 停牌挤偏。
		sig6 := [][]float64{{1}, {2}, {3}, {4}, {5}, {6}}
		ret6 := [][]float64{{math.NaN()}, {0.01}, {0.02}, {0.02}, {0.05}, {0.05}}
		s6 := []exec.SeriesKey{{Subject: "S0"}, {Subject: "S1"}, {Subject: "S2"}, {Subject: "S3"}, {Subject: "S4"}, {Subject: "S5"}}
		b6, _, ls6 := computeQuantilesAndLongShort(sig6, ret6, []int{0, 1, 2, 3, 4, 5}, s6, 1, 1, 3, 244.0)
		require.Len(t, b6, 3)
		require.InDelta(t, 0.01, *b6[0].MeanReturn, 1e-12, "S0 停牌不应把 S2 挤入 Q1")
		require.InDelta(t, 0.02, *b6[1].MeanReturn, 1e-12)
		require.InDelta(t, 0.05, *b6[2].MeanReturn, 1e-12)
		require.InDelta(t, 1.0/6.0, ls6.DroppedObsRatio, 1e-12)

		// 5c) 无前视分组中性化验证：Group A 有 3 个标的 sig=[0, 1, 100]，其中 sig=100 的标的 t+1 停牌（ret=NaN）；
		//     Group B 有 2 个标的 sig=[0, 1]。
		//     严格 t 时刻均值：Group A 均值 = 101/3 ≈ 33.6667，幸存样本残差 [-33.67, -32.67]，Group B 均值 = 0.5，残差 [-0.5, +0.5]；
		//     若偷看未来收益提前剔除停牌标的，Group A 均值会变成 0.5，残差变成 [-0.5, +0.5]，与 Group B 完全不同，IC 显著变化。
		gSig := [][]float64{{0}, {1}, {100}, {0}, {1}}
		gRet := [][]float64{{0.01}, {0.02}, {math.NaN()}, {0.03}, {0.01}}
		gMap := [][]string{{"A"}, {"A"}, {"A"}, {"B"}, {"B"}}
		gn := computeGroupNeutralIC(gSig, gRet, gMap, [][]int{{0, 1, 2, 3, 4}}, 1, 0)
		require.NotNil(t, gn.ICMean)
		// 幸存 4 点：xs = [-101/3, -98/3, -0.5, 0.5], ys = [0.01, 0.02, 0.03, 0.01]
		wantGN := perfmetrics.PearsonCorrelation([]float64{-101.0 / 3.0, -98.0 / 3.0, -0.5, 0.5}, []float64{0.01, 0.02, 0.03, 0.01})
		lookAheadGN := perfmetrics.PearsonCorrelation([]float64{-0.5, 0.5, -0.5, 0.5}, []float64{0.01, 0.02, 0.03, 0.01})
		require.NotNil(t, wantGN)
		require.NotNil(t, lookAheadGN)
		require.Greater(t, math.Abs(*wantGN-*lookAheadGN), 0.1)
		require.InDelta(t, *wantGN, *gn.ICMean, 1e-12, "分组中性化组均值必须严格仅基于 t 时刻已知信号计算")

		// 5d) 端到端高剔除率（>5%）与跳过步告警：ComputeReport 必须写入 Warnings 并在 Markdown/CSV 中披露。
		warnDir := t.TempDir()
		warnLib := filepath.Join(warnDir, "lib.yaml")
		require.NoError(t, os.WriteFile(warnLib, []byte("- factor_id: f\n  name: f\n  spec: \"output: sig + 0\\n\"\n"), 0o600))
		// 6 标的 × 4 期，其中 S0 在第 1 期后停牌（t=0 的 t+1 收益缺失，剔除率 1/6 ≈ 16.7% > 5%），t=1 全常信号跳过。
		warnCSV := filepath.Join(warnDir, "warn.csv")
		require.NoError(t, os.WriteFile(warnCSV, []byte(
			"data_time,subject_id,close,sig\n"+
				"2026-01-01T00:00:00Z,S0,100,1\n"+
				"2026-01-01T00:00:00Z,S1,100,2\n"+
				"2026-01-01T00:00:00Z,S2,100,3\n"+
				"2026-01-01T00:00:00Z,S3,100,4\n"+
				"2026-01-01T00:00:00Z,S4,100,5\n"+
				"2026-01-01T00:00:00Z,S5,100,6\n"+
				"2026-01-02T00:00:00Z,S1,101,1\n"+
				"2026-01-02T00:00:00Z,S2,102,1\n"+
				"2026-01-02T00:00:00Z,S3,103,1\n"+
				"2026-01-02T00:00:00Z,S4,104,1\n"+
				"2026-01-02T00:00:00Z,S5,105,1\n"+
				"2026-01-03T00:00:00Z,S1,102,2\n"+
				"2026-01-03T00:00:00Z,S2,104,3\n"+
				"2026-01-03T00:00:00Z,S3,106,4\n"+
				"2026-01-03T00:00:00Z,S4,108,5\n"+
				"2026-01-03T00:00:00Z,S5,110,6\n"+
				"2026-01-04T00:00:00Z,S1,103,2\n"+
				"2026-01-04T00:00:00Z,S2,105,3\n"+
				"2026-01-04T00:00:00Z,S3,107,4\n"+
				"2026-01-04T00:00:00Z,S4,109,5\n"+
				"2026-01-04T00:00:00Z,S5,111,6\n",
		), 0o600))
		repWarn, err := ComputeReport(ReportOptions{Library: warnLib, Input: warnCSV, Freq: "1d", Horizons: []int{1}, Quantiles: 3})
		require.NoError(t, err)
		require.NotEmpty(t, repWarn.Warnings, "前瞻收益缺失剔除率 >5% 必须写入 Warnings")
		require.Contains(t, strings.Join(repWarn.Warnings, ";"), "前瞻收益被剔除")
		var mdBuf, csvBuf bytes.Buffer
		require.NoError(t, writeReportOutput(repWarn, "markdown", "", &mdBuf))
		require.Contains(t, mdBuf.String(), "空仓跳过 1 期")
		require.Contains(t, mdBuf.String(), "前瞻收益缺失剔除率")
		require.NoError(t, writeReportOutput(repWarn, "csv", "", &csvBuf))
		require.Contains(t, csvBuf.String(), "ls_dropped_obs_ratio")
		require.Contains(t, csvBuf.String(), "ls_skipped_periods")
	}
}
