package tool

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/snapshot"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

type testSnapshotDatasetSpec struct {
	datasetID      string
	bar            string
	hasCloseColumn bool
	columns        []snapshot.ColumnSchema
	rows           []snapshot.BarRow // 须已按 (BarStart, SubjectID, SeriesTag) 升序排列，Values 按排序后列序
}

func writeTestSnapshotDir(t *testing.T, dir string, sealed bool, datasets []testSnapshotDatasetSpec) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))

	var files []snapshot.FileDigest
	var dsManifests []snapshot.DatasetManifest

	var minMS, maxMS int64
	hasRange := false
	for _, ds := range datasets {
		fileName, err := snapshot.BarsFileName(ds.datasetID, ds.bar)
		require.NoError(t, err)
		bw, err := snapshot.NewBarsWriter(filepath.Join(dir, fileName), ds.columns, 0o644)
		require.NoError(t, err)
		orderedCols := bw.Columns()
		for _, r := range ds.rows {
			if !hasRange || r.BarStart < minMS {
				minMS = r.BarStart
			}
			if !hasRange || r.BarStart > maxMS {
				maxMS = r.BarStart
			}
			hasRange = true
			require.NoError(t, bw.WriteRow(r))
		}
		dig, err := bw.Close()
		require.NoError(t, err)
		files = append(files, dig)

		var firstStr, lastStr string
		if len(ds.rows) > 0 {
			firstStr = time.UnixMilli(ds.rows[0].BarStart).UTC().Format(time.RFC3339)
			lastStr = time.UnixMilli(ds.rows[len(ds.rows)-1].BarStart).UTC().Format(time.RFC3339)
		}
		dsManifests = append(dsManifests, snapshot.DatasetManifest{
			DatasetID:      ds.datasetID,
			Bar:            ds.bar,
			File:           fileName,
			HasCloseColumn: ds.hasCloseColumn,
			Columns:        orderedCols,
			Rows:           dig.Rows,
			FirstBarStart:  firstStr,
			LastBarStart:   lastStr,
		})
	}

	ud, err := snapshot.WriteUniverse(filepath.Join(dir, snapshot.UniverseFileName), nil, 0o644)
	require.NoError(t, err)
	td, err := snapshot.WriteTradable(filepath.Join(dir, snapshot.TradableFileName), nil, 0o644)
	require.NoError(t, err)
	pd, err := snapshot.WriteTagsPIT(filepath.Join(dir, snapshot.TagsPITFileName), nil, 0o644)
	require.NoError(t, err)
	files = append(files, ud, td, pd)

	fromT := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	toT := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	if hasRange {
		fromT = time.UnixMilli(minMS).UTC()
		toT = time.UnixMilli(maxMS).UTC().Add(time.Hour)
	}
	manifest := snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion,
		SpaceID:       "test_space",
		Sealed:        sealed,
		From:          fromT.Format(time.RFC3339),
		To:            toT.Format(time.RFC3339),
		Datasets:      dsManifests,
		Files:         files,
		ContentSHA256: snapshot.ComputeContentSHA256(files),
	}
	if sealed {
		manifest.SealFrom = manifest.From
		manifest.SealID = snapshot.ComputeSealID(manifest.SpaceID, manifest.SealFrom)
	}
	require.NoError(t, snapshot.WriteManifest(filepath.Join(dir, snapshot.ManifestFileName), manifest, 0o644))
}

func makePanelRowsWithGaps(t *testing.T, numDays int, mutateTailAfter int) ([]snapshot.ColumnSchema, []snapshot.BarRow, string) {
	t.Helper()
	// 规范排序列名：adj_factor, amount, circ_mv, close, open, sw_l1, volume
	cols := []snapshot.ColumnSchema{
		{Name: "adj_factor", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrev},
		{Name: "amount", Type: snapshot.ColumnTypeDouble, Fill: panel.FillZero},
		{Name: "circ_mv", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrev},
		{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "open", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "sw_l1", Type: snapshot.ColumnTypeString, Fill: panel.FillPrev},
		{Name: "volume", Type: snapshot.ColumnTypeDouble, Fill: panel.FillZero},
	}
	subjects := []string{"S1", "S2", "S3", "S4", "S5", "S6"}
	groups := []string{"TECH", "TECH", "TECH", "FIN", "FIN", "FIN"}
	baseStart := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	var rows []snapshot.BarRow
	var csvBuf bytes.Buffer
	csvBuf.WriteString("data_time,subject_id,series_tag,adj_factor,amount,circ_mv,close,open,sw_l1,volume\n")

	for d := 0; d < numDays; d++ {
		at := baseStart.Add(time.Duration(d) * 24 * time.Hour)
		ms := at.UnixMilli()
		for si, sub := range subjects {
			// S1 在内部缺期（跳过奇数天 5..25），用来验证 fill=zero 成交额与 prev_close 填充价不污染收益与流动性分桶。
			if si == 0 && d >= 5 && d <= 25 && d%2 == 1 {
				continue
			}
			// 每只标的构造不同趋势与周期波动，产生非退化的截面 IC、多空收益与参数邻域差异。
			drift := 0.002*float64(si+1) + 0.015*math.Sin(float64(d)*0.35+float64(si)*0.9)
			closePx := 50.0 * (1.0 + 0.1*float64(si)) * math.Exp(drift*float64(d+1)*0.12)
			openPx := closePx * (1.0 - 0.004*math.Cos(float64(d+si)))
			if mutateTailAfter > 0 && d >= mutateTailAfter {
				closePx = 1e6 * float64(si+1)
				openPx = 1e6 * float64(si+1)
			}
			adj := 1.0 + 0.001*float64(d)
			// S1 流动性最高（1e8），依次递减；真实行 d==10 时给 S6 写入 0 成交，区分真实 0 成交与缺期 fill=zero。
			amount := float64(7-si) * 1.5e7 * (1.0 + 0.05*math.Sin(float64(d)))
			if si == 5 && d == 10 {
				amount = 0
			}
			circMV := float64(7-si) * 1e9
			vol := amount / closePx
			grp := groups[si]

			rows = append(rows, snapshot.BarRow{
				BarStart:  ms,
				SubjectID: sub,
				SeriesTag: "",
				Values: []snapshot.BarValue{
					{Float: adj},
					{Float: amount},
					{Float: circMV},
					{Float: closePx},
					{Float: openPx},
					{Str: grp},
					{Float: vol},
				},
			})
			fmt.Fprintf(&csvBuf, "%s,%s,,%g,%g,%g,%g,%g,%s,%g\n",
				at.Format(time.RFC3339), sub, adj, amount, circMV, closePx, openPx, grp, vol)
		}
	}
	return cols, rows, csvBuf.String()
}

func TestLoadDatasetFromSnapshotSelectionAndSecurity(t *testing.T) {
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	cols := []snapshot.ColumnSchema{
		{Name: "amount", Type: snapshot.ColumnTypeDouble, Fill: panel.FillZero},
		{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "sw_l1", Type: snapshot.ColumnTypeString, Fill: panel.FillPrev},
	}
	makeRows := func(step time.Duration) []snapshot.BarRow {
		var rows []snapshot.BarRow
		for i := 0; i < 6; i++ {
			ms := base.Add(time.Duration(i) * step).UnixMilli()
			// A 缺 i==2（制造内部缺口）
			if i != 2 {
				rows = append(rows, snapshot.BarRow{
					BarStart: ms, SubjectID: "A", SeriesTag: "spot",
					Values: []snapshot.BarValue{{Float: 1000}, {Float: float64(10 + i)}, {Str: "TECH"}},
				})
			}
			rows = append(rows, snapshot.BarRow{
				BarStart: ms, SubjectID: "B", SeriesTag: "spot",
				Values: []snapshot.BarValue{{Float: 2000}, {Float: float64(20 + i)}, {Str: "FIN"}},
			})
		}
		return rows
	}

	// 1. 单数据集自动选择 + 默认 MaxLookback=1024 / Pad=1023 / FillGaps=true + GroupCols 布局验证
	singleDir := filepath.Join(t.TempDir(), "single")
	writeTestSnapshotDir(t, singleDir, false, []testSnapshotDatasetSpec{
		{datasetID: "kline", bar: "1h", hasCloseColumn: true, columns: cols, rows: makeRows(time.Hour)},
	})
	ds, err := LoadDatasetFromSnapshot(singleDir, SnapshotLoadOptions{
		GroupColumns: []string{"sw_l1"},
	})
	require.NoError(t, err)
	assert.Equal(t, "kline", ds.DatasetID)
	assert.Equal(t, "1h", ds.Freq)
	assert.Equal(t, DefaultMaxLookback, ds.MaxLookback)
	assert.Equal(t, DefaultMaxLookback-1, ds.Pad)
	assert.True(t, ds.FillGaps)
	assert.Equal(t, []string{"amount", "close"}, ds.NumericColumns)
	require.Len(t, ds.Times, 6)

	// 验证 GroupCols 下标布局 [timeIdx * numSeries + seriesIdx] 与缺期空串语义。
	sA, ok := ds.Built.Panel.SeriesIndex(exec.SeriesKey{Subject: "A", Tag: "spot"})
	require.True(t, ok)
	sB, ok := ds.Built.Panel.SeriesIndex(exec.SeriesKey{Subject: "B", Tag: "spot"})
	require.True(t, ok)
	numSeries := len(ds.Built.Panel.Series())
	require.Equal(t, 2, numSeries)
	assert.Equal(t, "TECH", ds.GroupCols["sw_l1"][0*numSeries+sA])
	assert.Equal(t, "FIN", ds.GroupCols["sw_l1"][0*numSeries+sB])
	assert.False(t, ds.Built.IsReal(sA, 2), "A 在 ti=2 应为内部填充行而非真实行")
	assert.True(t, ds.Built.Panel.Filled(sA, 2+ds.Pad), "默认 FillGaps=true 应在 Panel 内填充缺期")
	assert.Equal(t, "", ds.GroupCols["sw_l1"][2*numSeries+sA], "非真实行在 GroupCols 中必须保持为空串")
	assert.Equal(t, "FIN", ds.GroupCols["sw_l1"][2*numSeries+sB])

	// 验证 NoFillGaps=true 关闭缺期填充，以及 FillGaps+NoFillGaps 冲突报错。
	dsNoFill, err := LoadDatasetFromSnapshot(singleDir, SnapshotLoadOptions{MaxLookback: 16, NoFillGaps: true})
	require.NoError(t, err)
	assert.False(t, dsNoFill.FillGaps)
	assert.Equal(t, 16, dsNoFill.MaxLookback)
	assert.Equal(t, 15, dsNoFill.Pad)
	assert.False(t, dsNoFill.Built.Panel.Present(sA, 2+dsNoFill.Pad))

	_, err = LoadDatasetFromSnapshot(singleDir, SnapshotLoadOptions{FillGaps: true, NoFillGaps: true})
	require.ErrorContains(t, err, "不能同时为真")

	// 验证 From/To 范围过滤与非法时间区间拒绝。
	tFrom := base.Add(time.Hour)
	tTo := base.Add(4 * time.Hour)
	dsSub, err := LoadDatasetFromSnapshot(singleDir, SnapshotLoadOptions{MaxLookback: 8, From: &tFrom, To: &tTo})
	require.NoError(t, err)
	assert.Len(t, dsSub.Times, 3)
	_, err = LoadDatasetFromSnapshot(singleDir, SnapshotLoadOptions{From: &tTo, To: &tFrom})
	require.ErrorContains(t, err, "To 必须晚于")

	// 2. 多数据集与多频率快照校验
	multiDir := filepath.Join(t.TempDir(), "multi")
	writeTestSnapshotDir(t, multiDir, false, []testSnapshotDatasetSpec{
		{datasetID: "ds_a", bar: "1h", hasCloseColumn: true, columns: cols, rows: makeRows(time.Hour)},
		{datasetID: "ds_a", bar: "1d", hasCloseColumn: true, columns: cols, rows: makeRows(24 * time.Hour)},
		{datasetID: "ds_b", bar: "1h", hasCloseColumn: true, columns: cols, rows: makeRows(time.Hour)},
	})
	_, err = LoadDatasetFromSnapshot(multiDir, SnapshotLoadOptions{})
	require.ErrorContains(t, err, "多个数据集")
	_, err = LoadDatasetFromSnapshot(multiDir, SnapshotLoadOptions{DatasetID: "ds_a"})
	require.ErrorContains(t, err, "多个频率")
	dsMultiOK, err := LoadDatasetFromSnapshot(multiDir, SnapshotLoadOptions{DatasetID: "ds_a", Bar: "1d", MaxLookback: 8})
	require.NoError(t, err)
	assert.Equal(t, "ds_a", dsMultiOK.DatasetID)
	assert.Equal(t, "1d", dsMultiOK.Freq)

	// 3. 安全拒绝：Sealed/Final 快照、加密封存目录（seal_envelope.json）、加密终审目录（final_envelope.json）与软链行情文件。
	sealedDir := filepath.Join(t.TempDir(), "sealed")
	writeTestSnapshotDir(t, sealedDir, true, []testSnapshotDatasetSpec{
		{datasetID: "kline", bar: "1h", hasCloseColumn: true, columns: cols, rows: makeRows(time.Hour)},
	})
	_, err = LoadDatasetFromSnapshot(sealedDir, SnapshotLoadOptions{})
	require.ErrorContains(t, err, "封存/终审快照")

	encSealDir := filepath.Join(t.TempDir(), "enc_seal")
	require.NoError(t, os.MkdirAll(encSealDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(encSealDir, snapshot.SealEnvelopeFileName), []byte(`{}`), 0o600))
	_, err = LoadDatasetFromSnapshot(encSealDir, SnapshotLoadOptions{})
	require.ErrorContains(t, err, "加密封存/终审")

	encFinalDir := filepath.Join(t.TempDir(), "enc_final")
	require.NoError(t, os.MkdirAll(encFinalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(encFinalDir, finalEnvelopeFileNameCompat), []byte(`{}`), 0o600))
	_, err = LoadDatasetFromSnapshot(encFinalDir, SnapshotLoadOptions{})
	require.ErrorContains(t, err, "加密封存/终审")

	symlinkDir := filepath.Join(t.TempDir(), "symlink_snap")
	writeTestSnapshotDir(t, symlinkDir, false, []testSnapshotDatasetSpec{
		{datasetID: "kline", bar: "1h", hasCloseColumn: true, columns: cols, rows: makeRows(time.Hour)},
	})
	targetParquet := filepath.Join(t.TempDir(), "outside.parquet")
	origParquet := filepath.Join(symlinkDir, "bars_kline_1h.parquet")
	require.NoError(t, os.Rename(origParquet, targetParquet))
	require.NoError(t, os.Symlink(targetParquet, origParquet))
	_, err = LoadDatasetFromSnapshot(symlinkDir, SnapshotLoadOptions{})
	require.ErrorContains(t, err, "常规文件")
}

func TestLoadDatasetFromSnapshotCalendarAnnualization(t *testing.T) {
	base := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	cols := []snapshot.ColumnSchema{
		{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
	}
	makeBars := func(step time.Duration, n int) []snapshot.BarRow {
		var rows []snapshot.BarRow
		for i := 0; i < n; i++ {
			ms := base.Add(time.Duration(i) * step).UnixMilli()
			for s := 1; s <= 5; s++ {
				drift := 0.004*float64(s) + 0.012*math.Sin(float64(i)*0.45+float64(s)*0.8)
				px := 10.0 * float64(s) * math.Exp(drift*float64(i+1)*0.1)
				rows = append(rows, snapshot.BarRow{
					BarStart: ms, SubjectID: fmt.Sprintf("S%d", s),
					Values: []snapshot.BarValue{{Float: px}},
				})
			}
		}
		return rows
	}

	dir5m := filepath.Join(t.TempDir(), "snap5m")
	writeTestSnapshotDir(t, dir5m, false, []testSnapshotDatasetSpec{
		{datasetID: "kline", bar: "5m", hasCloseColumn: true, columns: cols, rows: makeBars(5*time.Minute, 30)},
	})
	dir1d := filepath.Join(t.TempDir(), "snap1d")
	writeTestSnapshotDir(t, dir1d, false, []testSnapshotDatasetSpec{
		{datasetID: "kline", bar: "1d", hasCloseColumn: true, columns: cols, rows: makeBars(24*time.Hour, 20)},
	})
	dir1h := filepath.Join(t.TempDir(), "snap1h")
	writeTestSnapshotDir(t, dir1h, false, []testSnapshotDatasetSpec{
		{datasetID: "kline", bar: "1h", hasCloseColumn: true, columns: cols, rows: makeBars(time.Hour, 20)},
	})

	dsCN, err := LoadDatasetFromSnapshot(dir5m, SnapshotLoadOptions{MaxLookback: 16, ObservedGrid: true, Calendar: "cn_stock"})
	require.NoError(t, err)
	assert.Equal(t, float64(period.StockTradingDaysPerYear*48), dsCN.PeriodsPerYear)

	dsHK, err := LoadDatasetFromSnapshot(dir5m, SnapshotLoadOptions{MaxLookback: 16, ObservedGrid: true, Calendar: "hk_stock"})
	require.NoError(t, err)
	assert.Equal(t, float64(period.StockTradingDaysPerYear*66), dsHK.PeriodsPerYear)

	dsUS, err := LoadDatasetFromSnapshot(dir5m, SnapshotLoadOptions{MaxLookback: 16, ObservedGrid: true, Calendar: "us_stock"})
	require.NoError(t, err)
	assert.Equal(t, float64(period.StockTradingDaysPerYear*78), dsUS.PeriodsPerYear)

	dsDaily, err := LoadDatasetFromSnapshot(dir1d, SnapshotLoadOptions{MaxLookback: 8, ObservedGrid: true, Calendar: "cn_stock"})
	require.NoError(t, err)
	assert.Equal(t, float64(period.StockTradingDaysPerYear), dsDaily.PeriodsPerYear)

	dsCrypto, err := LoadDatasetFromSnapshot(dir1h, SnapshotLoadOptions{MaxLookback: 8, Calendar: period.DefaultCalendar})
	require.NoError(t, err)
	assert.Equal(t, 365.0*24.0, dsCrypto.PeriodsPerYear)

	// 无效日历与不支持的日历/频率组合必须显式报错。
	_, err = LoadDatasetFromSnapshot(dir5m, SnapshotLoadOptions{MaxLookback: 8, ObservedGrid: true, Calendar: "mars_stock"})
	require.ErrorContains(t, err, "不兼容")

	// 验证 Calendar 驱动的 PeriodsPerYear 实际作用于 EvaluateReportOnLoaded 与 EvaluateStressOnLoaded 的夏普年化。
	in := FactorEvalInput{FactorID: "mom", Spec: "output: delta(close, 2)"}
	repCN, err := EvaluateReportOnLoaded(context.Background(), dsCN, []FactorEvalInput{in}, ReportCalcOptions{Horizons: []int{1}, Quantiles: 5})
	require.NoError(t, err)
	repHK, err := EvaluateReportOnLoaded(context.Background(), dsHK, []FactorEvalInput{in}, ReportCalcOptions{Horizons: []int{1}, Quantiles: 5})
	require.NoError(t, err)
	require.NotNil(t, repCN[0].Horizons[0].LongShort)
	require.NotNil(t, repHK[0].Horizons[0].LongShort)
	require.NotNil(t, repCN[0].Horizons[0].LongShort.Sharpe)
	require.NotNil(t, repHK[0].Horizons[0].LongShort.Sharpe)
	ratio := *repHK[0].Horizons[0].LongShort.Sharpe / *repCN[0].Horizons[0].LongShort.Sharpe
	assert.InDelta(t, math.Sqrt(66.0/48.0), ratio, 1e-12, "港股 5m 与 A 股 5m 年化夏普比值应严格等于 sqrt(66/48)")

	stHK, err := EvaluateStressOnLoaded(context.Background(), dsHK, in, StressCalcOptions{Horizon: 2, Quantiles: 5}, nil)
	require.NoError(t, err)
	require.Len(t, stHK, 1)
	assert.Equal(t, float64(period.StockTradingDaysPerYear*66)/2.0, stHK[0].HorizonPeriodsPerYear)
}

func TestLoadedPanelRealPresentMaskingAndCSVParity(t *testing.T) {
	cols, rows, csvText := makePanelRowsWithGaps(t, 40, 0)
	tmp := t.TempDir()
	snapDir := filepath.Join(tmp, "snap")
	writeTestSnapshotDir(t, snapDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
	})
	csvPath := filepath.Join(tmp, "bars.csv")
	require.NoError(t, os.WriteFile(csvPath, []byte(csvText), 0o600))
	libPath := filepath.Join(tmp, "lib.yaml")
	spec := "params:\n  w: {type: int, min: 2, max: 10, default: 4}\noutput: cs_rank(ts_mean(close, w) / close - 1)"
	require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: rev\n  name: 反转\n  spec: |\n    params:\n      w: {type: int, min: 2, max: 10, default: 4}\n    output: cs_rank(ts_mean(close, w) / close - 1)\n"), 0o600))

	ds, err := LoadDatasetFromSnapshot(snapDir, SnapshotLoadOptions{
		MaxLookback:  64,
		GroupColumns: []string{"sw_l1"},
	})
	require.NoError(t, err)

	// 验证 S1 缺期在 Panel 中确实被填为 amount=0 与 close=prev_close，但 Built.IsReal 为 false。
	s1Idx, ok := ds.Built.Panel.SeriesIndex(exec.SeriesKey{Subject: "S1"})
	require.True(t, ok)
	amtIdx, ok := ds.Built.Panel.ColumnIndex("amount")
	require.True(t, ok)
	closeIdx, ok := ds.Built.Panel.ColumnIndex("close")
	require.True(t, ok)
	assert.False(t, ds.Built.IsReal(s1Idx, 7))
	assert.True(t, ds.Built.Panel.Filled(s1Idx, 7+ds.Pad))
	assert.Equal(t, 0.0, ds.Built.Panel.Value(amtIdx, s1Idx, 7+ds.Pad), "面板中缺期成交额按 fill=zero 填为 0")
	assert.Greater(t, ds.Built.Panel.Value(closeIdx, s1Idx, 7+ds.Pad), 0.0, "面板中缺期收盘价按 fill=prev_close 填为前收")

	// 1. EvaluateReportOnLoaded 与 CSV ComputeReport 逐位一致（证明 RealPresent 掩码完全隔离填充价）。
	csvRep, err := ComputeReport(ReportOptions{
		Library:   libPath,
		Input:     csvPath,
		Freq:      "1d",
		Horizons:  []int{1, 3},
		DecayLags: []int{1, 2},
		Quantiles: 3,
		AdjCol:    "adj_factor",
		GroupCol:  "sw_l1",
		Workers:   2,
	})
	require.NoError(t, err)

	loadedReps, err := EvaluateReportOnLoaded(context.Background(), ds, []FactorEvalInput{
		{FactorID: "rev", Spec: spec},
	}, ReportCalcOptions{
		Horizons:  []int{1, 3},
		DecayLags: []int{1, 2},
		Quantiles: 3,
		AdjCol:    "adj_factor",
		GroupCol:  "sw_l1",
		Workers:   2,
	})
	require.NoError(t, err)
	require.Len(t, loadedReps, 1)
	assert.Equal(t, csvRep.Factors[0], loadedReps[0].FactorReport)

	// 2. EvaluateStressOnLoaded 与 CSV ComputeStress 逐位一致（证明 fill=zero 成交额与填充开盘价不污染压测）。
	csvStress, err := ComputeStress(StressOptions{
		Library:         libPath,
		Input:           csvPath,
		Freq:            "1d",
		Horizon:         1,
		Quantiles:       3,
		AdjCol:          "adj_factor",
		GroupCol:        "sw_l1",
		LiquidityWindow: 10,
		Workers:         2,
		NoTrialLog:      true,
	})
	require.NoError(t, err)

	loadedStress, err := EvaluateStressOnLoaded(context.Background(), ds, FactorEvalInput{
		FactorID: "rev",
		Spec:     spec,
	}, StressCalcOptions{
		Horizon:         1,
		Quantiles:       3,
		AdjCol:          "adj_factor",
		GroupCol:        "sw_l1",
		LiquidityWindow: 10,
		Workers:         2,
	}, nil)
	require.NoError(t, err)
	require.Len(t, loadedStress, 1)
	assert.Equal(t, csvStress.Factors[0].BaselineIC, loadedStress[0].BaselineIC)
	assert.Equal(t, csvStress.Factors[0].DeMagnitude, loadedStress[0].DeMagnitude)
	assert.Equal(t, csvStress.Factors[0].Delay, loadedStress[0].Delay)
	assert.Equal(t, csvStress.Factors[0].ParamScan, loadedStress[0].ParamScan)
	assert.Equal(t, csvStress.Factors[0].SubUniverse, loadedStress[0].SubUniverse)
	assert.Equal(t, csvStress.Factors[0].Neutralization, loadedStress[0].Neutralization)

	// 3. InspectLoaded 严格排除填充行，与 CSV RunInspect 口径一致。
	var csvInspectBuf bytes.Buffer
	require.NoError(t, RunInspect(InspectOptions{
		Input:   csvPath,
		Columns: []string{"amount", "close", "sw_l1"},
		Format:  "json",
	}, &csvInspectBuf))
	var csvInspect InspectResult
	require.NoError(t, json.Unmarshal(csvInspectBuf.Bytes(), &csvInspect))

	loadedInspect, err := InspectLoaded(context.Background(), ds, nil, nil, []string{"amount", "close", "sw_l1"})
	require.NoError(t, err)
	assert.Equal(t, csvInspect.TotalRows, loadedInspect.TotalRows)
	assert.Equal(t, csvInspect.Periods, loadedInspect.Periods)
	assert.Equal(t, csvInspect.Series, loadedInspect.Series)
	require.Len(t, loadedInspect.Columns, 3)
	for i := range csvInspect.Columns {
		assert.Equal(t, csvInspect.Columns[i].Column, loadedInspect.Columns[i].Column)
		assert.Equal(t, csvInspect.Columns[i].Kind, loadedInspect.Columns[i].Kind)
		assert.Equal(t, csvInspect.Columns[i].ValidRows, loadedInspect.Columns[i].ValidRows)
		assert.Equal(t, csvInspect.Columns[i].MissingRows, loadedInspect.Columns[i].MissingRows)
		assert.InDelta(t, csvInspect.Columns[i].CSCoverageMean, loadedInspect.Columns[i].CSCoverageMean, 1e-12)
		if csvInspect.Columns[i].ZeroRatio != nil {
			require.NotNil(t, loadedInspect.Columns[i].ZeroRatio)
			assert.InDelta(t, *csvInspect.Columns[i].ZeroRatio, *loadedInspect.Columns[i].ZeroRatio, 1e-12, "fill=zero 缺期行不得抬高 amount 零值占比")
		}
	}

	// 4. 关闭缺期填充（NoFillGaps=true）模式下 EvaluateReportOnLoaded 与 CSV ComputeReport 同样逐位一致。
	dsNoFill, err := LoadDatasetFromSnapshot(snapDir, SnapshotLoadOptions{
		MaxLookback:  64,
		GroupColumns: []string{"sw_l1"},
		NoFillGaps:   true,
	})
	require.NoError(t, err)
	csvRepNoFill, err := ComputeReport(ReportOptions{
		Library:    libPath,
		Input:      csvPath,
		Freq:       "1d",
		Horizons:   []int{1, 3},
		DecayLags:  []int{1, 2},
		Quantiles:  3,
		AdjCol:     "adj_factor",
		GroupCol:   "sw_l1",
		NoFillGaps: true,
		Workers:    2,
	})
	require.NoError(t, err)
	loadedNoFill, err := EvaluateReportOnLoaded(context.Background(), dsNoFill, []FactorEvalInput{
		{FactorID: "rev", Spec: spec},
	}, ReportCalcOptions{
		Horizons:  []int{1, 3},
		DecayLags: []int{1, 2},
		Quantiles: 3,
		AdjCol:    "adj_factor",
		GroupCol:  "sw_l1",
		Workers:   2,
	})
	require.NoError(t, err)
	assert.Equal(t, csvRepNoFill.Factors[0], loadedNoFill[0].FactorReport)
}

func TestLoadedPanelRejectsUDFAndExceedingLookback(t *testing.T) {
	cols, rows, _ := makePanelRowsWithGaps(t, 25, 0)
	snapDir := filepath.Join(t.TempDir(), "snap")
	writeTestSnapshotDir(t, snapDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
	})
	ds, err := LoadDatasetFromSnapshot(snapDir, SnapshotLoadOptions{MaxLookback: 10})
	require.NoError(t, err)

	// 1. Spec 引用 udf.* 必须直接报错。
	udfSpecInput := FactorEvalInput{FactorID: "bad_udf_spec", Spec: "output: udf.custom_ma(close, 3)"}
	_, _, err = CheckSignalRedundancy(context.Background(), ds, udfSpecInput, nil, nil, 16, 0.95, nil)
	require.ErrorContains(t, err, "udf.custom_ma")
	_, err = EvaluateReportOnLoaded(context.Background(), ds, []FactorEvalInput{udfSpecInput}, ReportCalcOptions{})
	require.ErrorContains(t, err, "udf.custom_ma")
	_, err = EvaluateStressOnLoaded(context.Background(), ds, udfSpecInput, StressCalcOptions{}, nil)
	require.ErrorContains(t, err, "udf.custom_ma")

	// 2. 预编译 Factor 含 UDF 引用也必须直接报错（禁止静默降级）。
	udfFactor, err := factorexpr.CompileWith("output: udf.alpha_op(close, 3)", factorexpr.UDFs{
		"alpha_op": {
			Name:          "alpha_op",
			Hash:          "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Inputs:        []string{"x"},
			Params:        []factorexpr.UDFParam{{Name: "n", Int: true, Min: 1, Max: 10}},
			LookbackA:     1,
			LookbackB:     0,
			LookbackParam: "n",
		},
	})
	require.NoError(t, err)
	udfCompiledInput := FactorEvalInput{FactorID: "bad_udf_compiled", Factor: udfFactor}
	_, _, err = CheckSignalRedundancy(context.Background(), ds, udfCompiledInput, nil, nil, 16, 0.95, nil)
	require.ErrorContains(t, err, "不支持自定义算子")
	_, err = EvaluateReportOnLoaded(context.Background(), ds, []FactorEvalInput{udfCompiledInput}, ReportCalcOptions{})
	require.ErrorContains(t, err, "不支持自定义算子")
	_, err = EvaluateStressOnLoaded(context.Background(), ds, udfCompiledInput, StressCalcOptions{}, nil)
	require.ErrorContains(t, err, "不支持自定义算子")

	// 3. Lookback > ds.MaxLookback 必须直接报错。
	tooLong := FactorEvalInput{FactorID: "long_lb", Spec: "output: ts_mean(close, 11)"}
	_, _, err = CheckSignalRedundancy(context.Background(), ds, tooLong, nil, nil, 16, 0.95, nil)
	require.ErrorContains(t, err, "MaxLookback=10")
	_, err = EvaluateReportOnLoaded(context.Background(), ds, []FactorEvalInput{tooLong}, ReportCalcOptions{})
	require.ErrorContains(t, err, "MaxLookback=10")
	_, err = EvaluateStressOnLoaded(context.Background(), ds, tooLong, StressCalcOptions{}, nil)
	require.ErrorContains(t, err, "MaxLookback=10")

	// 边界值 Lookback == ds.MaxLookback 应正常通过。
	exactLB := FactorEvalInput{FactorID: "exact_lb", Spec: "output: ts_mean(close, 10)"}
	_, _, err = CheckSignalRedundancy(context.Background(), ds, exactLB, nil, nil, 16, 0.95, nil)
	require.NoError(t, err)
}

func TestLoadedPanelMaxMemoryEnforcementAndBatchSplitting(t *testing.T) {
	cols, rows, _ := makePanelRowsWithGaps(t, 40, 0)
	snapDir := filepath.Join(t.TempDir(), "snap")
	writeTestSnapshotDir(t, snapDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
	})
	ds, err := LoadDatasetFromSnapshot(snapDir, SnapshotLoadOptions{MaxLookback: 32})
	require.NoError(t, err)

	inputs := []FactorEvalInput{
		{FactorID: "f1", Spec: "output: ts_mean(close, 3) - ts_mean(close, 7)"},
		{FactorID: "f2", Spec: "output: ts_std(close, 5) / (ts_mean(close, 5) + 1e-6)"},
		{FactorID: "f3", Spec: "output: cs_rank(delta(close, 4))"},
		{FactorID: "f4", Spec: "output: cs_zscore(ts_sum(volume, 4))"},
		{FactorID: "f5", Spec: "output: ts_max(close, 6) - ts_min(close, 6)"},
	}

	// 计算单因子最大新增内存与整批合并新增内存，构造精准落在两者之间的 MaxMemory 以触发分批 + memoryGate 并发控制。
	numSeries := len(ds.Built.Panel.Series())
	panelLen := ds.Built.Times + ds.Built.Pad
	var maxSingle int64
	var allProgInputs []factorexpr.ProgramInput
	for _, in := range inputs {
		f, compileErr := factorexpr.Compile(in.Spec)
		require.NoError(t, compileErr)
		pIn := programInputForFactor(in.FactorID, f)
		allProgInputs = append(allProgInputs, pIn)
		prog, progErr := factorexpr.NewProgram([]factorexpr.ProgramInput{pIn})
		require.NoError(t, progErr)
		added, _, estErr := estimateExecRunBytes(prog, nil, numSeries, panelLen, ds.Pad, ds.Pad+len(ds.Times)-1)
		require.NoError(t, estErr)
		if added > maxSingle {
			maxSingle = added
		}
	}
	allProg, err := factorexpr.NewProgram(allProgInputs)
	require.NoError(t, err)
	allAdded, _, err := estimateExecRunBytes(allProg, nil, numSeries, panelLen, ds.Pad, ds.Pad+len(ds.Times)-1)
	require.NoError(t, err)
	require.Greater(t, allAdded, maxSingle, "5 个因子合并后的内存估算应大于单个因子")

	// 1. MaxMemory 小于单个因子需求时直接报错防 OOM。
	_, err = EvaluateReportOnLoaded(context.Background(), ds, inputs[:1], ReportCalcOptions{
		Horizons:  []int{1},
		Quantiles: 3,
		MaxMemory: 64,
	})
	require.ErrorContains(t, err, "MaxMemory")

	_, err = EvaluateStressOnLoaded(context.Background(), ds, inputs[0], StressCalcOptions{
		Horizon:   1,
		Quantiles: 3,
		MaxMemory: 64,
	}, nil)
	require.ErrorContains(t, err, "MaxMemory")

	// 2. MaxMemory 介于单因子与整批之间：自动切批并受 memoryGate 管控，结果与无限制运行逐位一致。
	tightMem := maxSingle + (allAdded-maxSingle)/3
	unbounded, err := EvaluateReportOnLoaded(context.Background(), ds, inputs, ReportCalcOptions{
		Horizons:  []int{1, 2},
		DecayLags: []int{1},
		Quantiles: 3,
		Workers:   4,
		MaxMemory: DefaultMaxMemoryBytes,
	})
	require.NoError(t, err)

	bounded, err := EvaluateReportOnLoaded(context.Background(), ds, inputs, ReportCalcOptions{
		Horizons:  []int{1, 2},
		DecayLags: []int{1},
		Quantiles: 3,
		Workers:   4,
		MaxMemory: tightMem,
	})
	require.NoError(t, err)
	assert.Equal(t, unbounded, bounded)

	// 3. EvaluateStressOnLoaded 在紧凑内存上限下仍稳定完成参数扫描并与宽松上限一致。
	paramIn := FactorEvalInput{
		FactorID: "pmom",
		Spec:     "params: {w: {type: int, min: 2, max: 12, default: 5}}\noutput: ts_mean(close, w) - close",
	}
	pf, err := factorexpr.Compile(paramIn.Spec)
	require.NoError(t, err)
	pProg, err := factorexpr.NewProgram([]factorexpr.ProgramInput{programInputForFactor(paramIn.FactorID, pf)})
	require.NoError(t, err)
	pAdded, _, err := estimateExecRunBytes(pProg, nil, numSeries, panelLen, ds.Pad, ds.Pad+len(ds.Times)-1)
	require.NoError(t, err)

	stressUnbounded, err := EvaluateStressOnLoaded(context.Background(), ds, paramIn, StressCalcOptions{
		Horizon: 1, Quantiles: 3, Workers: 4, MaxMemory: DefaultMaxMemoryBytes,
	}, nil)
	require.NoError(t, err)
	stressTight, err := EvaluateStressOnLoaded(context.Background(), ds, paramIn, StressCalcOptions{
		Horizon: 1, Quantiles: 3, Workers: 4, MaxMemory: pAdded + 1,
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, stressUnbounded, stressTight)
}

func TestCheckSignalRedundancy128SamplesAndNoPriceRead(t *testing.T) {
	// 故意构造完全不含 close/open 价格列的快照，验证 CheckSignalRedundancy 绝不读取任何前瞻价格列。
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	cols := []snapshot.ColumnSchema{
		{Name: "feat_a", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrev},
		{Name: "feat_b", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrev},
	}
	var rows []snapshot.BarRow
	for d := 0; d < 200; d++ {
		ms := base.Add(time.Duration(d) * 24 * time.Hour).UnixMilli()
		for s := 0; s < 8; s++ {
			// S0 在 d==10 制造内部缺口，验证查重秩向量对非真实行一律记 NaN。
			if s == 0 && d == 10 {
				continue
			}
			a := math.Sin(float64(d)*0.17+float64(s)*0.73) + 0.1*float64(s)
			b := math.Cos(float64(d)*0.41-float64(s)*1.91) + 0.05*float64((s*3)%7)
			rows = append(rows, snapshot.BarRow{
				BarStart:  ms,
				SubjectID: fmt.Sprintf("S%d", s),
				Values:    []snapshot.BarValue{{Float: a}, {Float: b}},
			})
		}
	}
	snapDir := filepath.Join(t.TempDir(), "no_price_snap")
	writeTestSnapshotDir(t, snapDir, false, []testSnapshotDatasetSpec{
		{datasetID: "features", bar: "1d", hasCloseColumn: false, columns: cols, rows: rows},
	})
	ds, err := LoadDatasetFromSnapshot(snapDir, SnapshotLoadOptions{MaxLookback: 32})
	require.NoError(t, err)
	_, hasClose := ds.Built.Panel.ColumnIndex("close")
	require.False(t, hasClose, "测试面板不应包含 close 列")

	// 首次计算基线向量（默认 128 截面抽样）。
	vecsA, resEmpty, err := CheckSignalRedundancy(context.Background(), ds, FactorEvalInput{
		FactorID: "f_a",
		Spec:     "output: ts_mean(feat_a, 3)",
	}, nil, nil, 0, 0, nil)
	require.NoError(t, err)
	require.Len(t, vecsA, 1)
	assert.Equal(t, "f_a", vecsA[0].ID)
	assert.Len(t, vecsA[0].SampleTimes, DefaultRedundancySamples)
	assert.False(t, resEmpty.IsRedundant)
	assert.Equal(t, 0, resEmpty.OverlapCrossSec)

	// 验证 d==10 缺期行在全样本抽样时严格为 NaN（即使 FillGaps=true 在面板中填了值）。
	fromGap := base.Add(8 * 24 * time.Hour)
	toGap := base.Add(14 * 24 * time.Hour)
	vecsGap, _, err := CheckSignalRedundancy(context.Background(), ds, FactorEvalInput{
		FactorID: "f_a",
		Spec:     "output: ts_mean(feat_a, 3)",
	}, &fromGap, &toGap, 128, 0.95, nil)
	require.NoError(t, err)
	require.Len(t, vecsGap[0].SampleTimes, 6) // [8..13] 共 6 天
	s0Idx, ok := ds.Built.Panel.SeriesIndex(exec.SeriesKey{Subject: "S0"})
	require.True(t, ok)
	assert.True(t, math.IsNaN(vecsGap[0].Ranks[2][s0Idx]), "d==10 为内部填充行，秩向量必须为 NaN")
	assert.False(t, math.IsNaN(vecsGap[0].Ranks[3][s0Idx]), "d==11 为真实行，秩向量应有效")

	// 反向因子 -f_a 必须被平均绝对 Spearman 秩相关判定为重复。
	_, resNeg, err := CheckSignalRedundancy(context.Background(), ds, FactorEvalInput{
		FactorID: "f_a_neg",
		Spec:     "output: -ts_mean(feat_a, 3)",
	}, nil, nil, 0, 0, vecsA)
	require.NoError(t, err)
	assert.True(t, resNeg.IsRedundant)
	assert.Equal(t, "f_a", resNeg.MatchedID)
	assert.InDelta(t, 1.0, resNeg.MeanAbsRankCorr, 1e-12)
	assert.Greater(t, resNeg.OverlapCrossSec, 100)

	// 严格单调变换同样判定为重复。
	_, resMono, err := CheckSignalRedundancy(context.Background(), ds, FactorEvalInput{
		FactorID: "f_a_mono",
		Spec:     "output: 3.5 * ts_mean(feat_a, 3) + 10",
	}, nil, nil, 0, 0, vecsA)
	require.NoError(t, err)
	assert.True(t, resMono.IsRedundant)
	assert.Equal(t, "f_a", resMono.MatchedID)

	// 正交特征 feat_b 不重复。
	vecsB, resOrth, err := CheckSignalRedundancy(context.Background(), ds, FactorEvalInput{
		FactorID: "f_b",
		Spec:     "output: ts_mean(feat_b, 3)",
	}, nil, nil, 0, 0, vecsA)
	require.NoError(t, err)
	assert.False(t, resOrth.IsRedundant)
	assert.Less(t, resOrth.MeanAbsRankCorr, 0.95)
	assert.Len(t, vecsB, 1)

	// 多输出因子只要任一输出列撞重复即标红并指明 MatchedID 与 MatchedOutput。
	multiVecs, resMulti, err := CheckSignalRedundancy(context.Background(), ds, FactorEvalInput{
		FactorID: "f_multi",
		Spec:     "outputs:\n  o1: ts_mean(feat_b, 3)\n  o2: -ts_mean(feat_a, 3)\n",
	}, nil, nil, 0, 0, vecsA)
	require.NoError(t, err)
	require.Len(t, multiVecs, 2)
	assert.Equal(t, "f_multi.o1", multiVecs[0].ID)
	assert.Equal(t, "f_multi.o2", multiVecs[1].ID)
	assert.True(t, resMulti.IsRedundant)
	assert.Equal(t, "f_a", resMulti.MatchedID)
	assert.Equal(t, "f_multi.o2", resMulti.MatchedOutput)

	// 上下文取消立即返回 context.Canceled。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = CheckSignalRedundancy(canceledCtx, ds, FactorEvalInput{FactorID: "f_a", Spec: "output: feat_a"}, nil, nil, 0, 0, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestEvaluateLoadedSubRangeNoLookaheadAndHideParamPointsAndConservativeDSR(t *testing.T) {
	cols, rowsClean, _ := makePanelRowsWithGaps(t, 60, 0)
	_, rowsMutatedTail, _ := makePanelRowsWithGaps(t, 60, 40)

	tmp := t.TempDir()
	cleanDir := filepath.Join(tmp, "clean")
	mutatedDir := filepath.Join(tmp, "mutated")
	writeTestSnapshotDir(t, cleanDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars", bar: "1d", hasCloseColumn: true, columns: cols, rows: rowsClean},
	})
	writeTestSnapshotDir(t, mutatedDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars", bar: "1d", hasCloseColumn: true, columns: cols, rows: rowsMutatedTail},
	})

	dsClean, err := LoadDatasetFromSnapshot(cleanDir, SnapshotLoadOptions{MaxLookback: 64, GroupColumns: []string{"sw_l1"}})
	require.NoError(t, err)
	dsMutated, err := LoadDatasetFromSnapshot(mutatedDir, SnapshotLoadOptions{MaxLookback: 64, GroupColumns: []string{"sw_l1"}})
	require.NoError(t, err)

	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	evalFrom := base.Add(10 * 24 * time.Hour)
	evalTo := base.Add(40 * 24 * time.Hour)

	in := FactorEvalInput{
		FactorID: "mom",
		Spec:     "params: {w: {type: int, min: 2, max: 15, default: 6}}\noutput: cs_rank(close / delay(close, w) - 1)",
	}

	// 1. 严防前视泄漏：篡改 >= evalTo 的未来价格，[evalFrom, evalTo) 评估与压测结果必须逐位一致！
	repClean, err := EvaluateReportOnLoaded(context.Background(), dsClean, []FactorEvalInput{in}, ReportCalcOptions{
		EvalFrom:  &evalFrom,
		EvalTo:    &evalTo,
		Horizons:  []int{1, 3},
		DecayLags: []int{1, 2},
		Quantiles: 3,
		AdjCol:    "adj_factor",
		GroupCol:  "sw_l1",
	})
	require.NoError(t, err)
	repMutated, err := EvaluateReportOnLoaded(context.Background(), dsMutated, []FactorEvalInput{in}, ReportCalcOptions{
		EvalFrom:  &evalFrom,
		EvalTo:    &evalTo,
		Horizons:  []int{1, 3},
		DecayLags: []int{1, 2},
		Quantiles: 3,
		AdjCol:    "adj_factor",
		GroupCol:  "sw_l1",
	})
	require.NoError(t, err)
	assert.Equal(t, repClean, repMutated, "修改 >= evalTo 未来价格绝不能影响 [evalFrom, evalTo) 的评估结果")

	stressClean, err := EvaluateStressOnLoaded(context.Background(), dsClean, in, StressCalcOptions{
		EvalFrom:        &evalFrom,
		EvalTo:          &evalTo,
		Horizon:         1,
		Quantiles:       3,
		AdjCol:          "adj_factor",
		GroupCol:        "sw_l1",
		LiquidityWindow: 10,
	}, nil)
	require.NoError(t, err)
	stressMutated, err := EvaluateStressOnLoaded(context.Background(), dsMutated, in, StressCalcOptions{
		EvalFrom:        &evalFrom,
		EvalTo:          &evalTo,
		Horizon:         1,
		Quantiles:       3,
		AdjCol:          "adj_factor",
		GroupCol:        "sw_l1",
		LiquidityWindow: 10,
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, stressClean, stressMutated, "修改 >= evalTo 未来价格绝不能影响 [evalFrom, evalTo) 的六维压测结果")

	// 2. HideParamPoints=true：剥离邻域各点夏普/RankIC 明文，仅保留告警与最大回落幅度。
	stressHidden, err := EvaluateStressOnLoaded(context.Background(), dsClean, in, StressCalcOptions{
		EvalFrom:        &evalFrom,
		EvalTo:          &evalTo,
		Horizon:         1,
		Quantiles:       3,
		AdjCol:          "adj_factor",
		GroupCol:        "sw_l1",
		LiquidityWindow: 10,
		HideParamPoints: true,
	}, nil)
	require.NoError(t, err)
	require.Len(t, stressHidden, 1)
	require.Len(t, stressClean[0].ParamScan.Params, 1)
	require.Len(t, stressHidden[0].ParamScan.Params, 1)

	origParam := stressClean[0].ParamScan.Params[0]
	hiddenParam := stressHidden[0].ParamScan.Params[0]
	require.NotEmpty(t, origParam.Points)
	assert.Nil(t, hiddenParam.Points)
	assert.Nil(t, hiddenParam.SharpeMin)
	assert.Nil(t, hiddenParam.SharpeMean)
	assert.Nil(t, hiddenParam.SharpeMax)
	assert.Nil(t, hiddenParam.SharpeSpread)
	assert.Nil(t, hiddenParam.RankICMin)
	assert.Nil(t, hiddenParam.RankICMean)
	assert.Nil(t, hiddenParam.RankICMax)
	assert.Equal(t, origParam.Triggered, hiddenParam.Triggered)
	assert.Equal(t, origParam.MaxSharpeDropPct, hiddenParam.MaxSharpeDropPct)

	// 即使强行把消息构造成带“邻域最低夏普”的脱敏前状态，redactParamStress 也必须剥离所有点位明文。
	rawSharpe := 0.37
	drop := 0.65
	psTest := ParamStress{
		Triggered: true,
		Params: []ParamNeighborhoodResult{
			{
				ParamName:        "w",
				BaseValue:        10,
				Points:           []ParamScanPoint{{Value: 8, LongShortSharpe: &rawSharpe}},
				SharpeMin:        &rawSharpe,
				MaxSharpeDropPct: &drop,
				Triggered:        true,
				Message:          "参数 w 邻域最低夏普 0.37 较基线 1.05 回落超 50%",
			},
		},
	}
	redactParamStress(&psTest)
	rawJSON, err := json.Marshal(psTest)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "0.37")
	assert.NotContains(t, string(rawJSON), "1.05")
	assert.Contains(t, string(rawJSON), "65.0%")
	assert.True(t, psTest.Params[0].Triggered)

	// 3. ExternalTrialStats 严格走 perfmetrics.ComputeDeflatedSharpeConservative（零假设下限保护）。
	require.NotEmpty(t, stressClean[0].BaseLongShortReturns)
	stressTinyVar, err := EvaluateStressOnLoaded(context.Background(), dsClean, in, StressCalcOptions{
		EvalFrom: &evalFrom, EvalTo: &evalTo, Horizon: 1, Quantiles: 3,
	}, &ExternalTrialStats{
		TotalTrials:          30,
		AnnualizedSRVariance: 1e-12,
		IdeaID:               "idea_conserv",
	})
	require.NoError(t, err)
	wantTiny := perfmetrics.ComputeDeflatedSharpeConservative(stressTinyVar[0].BaseLongShortReturns, stressTinyVar[0].HorizonPeriodsPerYear, 30, 1e-12)
	assert.Equal(t, "idea_conserv", stressTinyVar[0].TrialDSR.IdeaID)
	assert.Equal(t, "theoretical_null", stressTinyVar[0].TrialDSR.Stats.TrialVarianceSource, "极小经验方差应回退至 1/(T-1) 理论下限")
	assert.Equal(t, wantTiny, stressTinyVar[0].TrialDSR.Stats)

	stressLargeVar, err := EvaluateStressOnLoaded(context.Background(), dsClean, in, StressCalcOptions{
		EvalFrom: &evalFrom, EvalTo: &evalTo, Horizon: 1, Quantiles: 3,
	}, &ExternalTrialStats{
		TotalTrials:          60,
		AnnualizedSRVariance: 25.0,
		IdeaID:               "idea_overfit",
	})
	require.NoError(t, err)
	wantLarge := perfmetrics.ComputeDeflatedSharpeConservative(stressLargeVar[0].BaseLongShortReturns, stressLargeVar[0].HorizonPeriodsPerYear, 60, 25.0)
	assert.Equal(t, "empirical", stressLargeVar[0].TrialDSR.Stats.TrialVarianceSource)
	assert.Equal(t, wantLarge, stressLargeVar[0].TrialDSR.Stats)
	assert.True(t, stressLargeVar[0].TrialDSR.OverfitTriggered)
	require.NotEmpty(t, stressLargeVar[0].Alerts)
	assert.Equal(t, "red", stressLargeVar[0].Alerts[0].Level)
	assert.Equal(t, "trial_dsr", stressLargeVar[0].Alerts[0].Dimension)
}

func TestLoadedDatasetConcurrentReadOnlyReuse(t *testing.T) {
	cols, rows, _ := makePanelRowsWithGaps(t, 40, 0)
	snapDir := filepath.Join(t.TempDir(), "concurrent_snap")
	writeTestSnapshotDir(t, snapDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
	})
	ds, err := LoadDatasetFromSnapshot(snapDir, SnapshotLoadOptions{
		MaxLookback:  64,
		GroupColumns: []string{"sw_l1"},
		Calendar:     "cn_stock",
		ObservedGrid: true,
	})
	require.NoError(t, err)

	in := FactorEvalInput{
		FactorID: "rev",
		Spec:     "params: {w: {type: int, min: 2, max: 10, default: 4}}\noutput: cs_rank(ts_mean(close, w) / close - 1)",
	}
	baseVecs, _, err := CheckSignalRedundancy(context.Background(), ds, in, nil, nil, 32, 0.95, nil)
	require.NoError(t, err)
	wantInspect, err := InspectLoaded(context.Background(), ds, nil, nil, []string{"close", "sw_l1"})
	require.NoError(t, err)
	wantReport, err := EvaluateReportOnLoaded(context.Background(), ds, []FactorEvalInput{in}, ReportCalcOptions{
		Horizons: []int{1, 2}, Quantiles: 3, GroupCol: "sw_l1", Workers: 2,
	})
	require.NoError(t, err)
	wantStress, err := EvaluateStressOnLoaded(context.Background(), ds, in, StressCalcOptions{
		Horizon: 1, Quantiles: 3, GroupCol: "sw_l1", Workers: 2, HideParamPoints: true,
	}, &ExternalTrialStats{TotalTrials: 10, AnnualizedSRVariance: 1.5})
	require.NoError(t, err)

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gotInsp, err := InspectLoaded(context.Background(), ds, nil, nil, []string{"close", "sw_l1"})
			if err != nil {
				errs <- err
				return
			}
			if gotInsp.TotalRows != wantInspect.TotalRows {
				errs <- fmt.Errorf("inspect rows mismatch: %d vs %d", gotInsp.TotalRows, wantInspect.TotalRows)
				return
			}
			_, gotRed, err := CheckSignalRedundancy(context.Background(), ds, in, nil, nil, 32, 0.95, baseVecs)
			if err != nil {
				errs <- err
				return
			}
			if !gotRed.IsRedundant {
				errs <- fmt.Errorf("expected redundant self-match")
				return
			}
			gotRep, err := EvaluateReportOnLoaded(context.Background(), ds, []FactorEvalInput{in}, ReportCalcOptions{
				Horizons: []int{1, 2}, Quantiles: 3, GroupCol: "sw_l1", Workers: 2,
			})
			if err != nil {
				errs <- err
				return
			}
			if len(gotRep) != len(wantReport) || *gotRep[0].Horizons[0].IC.RankICMean != *wantReport[0].Horizons[0].IC.RankICMean {
				errs <- fmt.Errorf("report mismatch under concurrency")
				return
			}
			gotSt, err := EvaluateStressOnLoaded(context.Background(), ds, in, StressCalcOptions{
				Horizon: 1, Quantiles: 3, GroupCol: "sw_l1", Workers: 2, HideParamPoints: true,
			}, &ExternalTrialStats{TotalTrials: 10, AnnualizedSRVariance: 1.5})
			if err != nil {
				errs <- err
				return
			}
			if len(gotSt) != len(wantStress) || *gotSt[0].TrialDSR.Stats.DSR != *wantStress[0].TrialDSR.Stats.DSR {
				errs <- fmt.Errorf("stress mismatch under concurrency")
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
}

func TestCLISnapshotDirAndSingleParquetCompat(t *testing.T) {
	cols, rows, csvText := makePanelRowsWithGaps(t, 25, 0)
	tmp := t.TempDir()
	snapDir := filepath.Join(tmp, "snap")
	writeTestSnapshotDir(t, snapDir, false, []testSnapshotDatasetSpec{
		{datasetID: "bars_main", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
	})
	parquetPath := filepath.Join(snapDir, "bars_bars_main_1d.parquet")
	csvPath := filepath.Join(tmp, "bars.csv")
	require.NoError(t, os.WriteFile(csvPath, []byte(csvText), 0o600))
	libPath := filepath.Join(tmp, "lib.yaml")
	require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: rev\n  name: 反转\n  spec: |\n    output: cs_rank(ts_mean(close, 3) / close - 1)\n"), 0o600))

	// 1. 单 Parquet 文件在 eval / inspect / report / stress 下与 CSV 完全兼容。
	var csvEval, pqEval, snapEval bytes.Buffer
	require.NoError(t, RunEvalArgs([]string{"--library", libPath, "--factor-id", "rev", "--input", csvPath, "--freq", "1d"}, &csvEval))
	require.NoError(t, RunEvalArgs([]string{"--library", libPath, "--factor-id", "rev", "--input", parquetPath, "--freq", "1d"}, &pqEval))
	require.NoError(t, RunEvalArgs([]string{"--library", libPath, "--factor-id", "rev", "--input", snapDir}, &snapEval))
	csvRecs, err := csv.NewReader(&csvEval).ReadAll()
	require.NoError(t, err)
	pqRecs, err := csv.NewReader(&pqEval).ReadAll()
	require.NoError(t, err)
	snapRecs, err := csv.NewReader(&snapEval).ReadAll()
	require.NoError(t, err)
	assert.Equal(t, csvRecs, pqRecs)
	assert.Equal(t, csvRecs, snapRecs)

	// 2. inspect 支持单 Parquet 与快照目录。
	var pqInsp, snapInsp bytes.Buffer
	require.NoError(t, RunInspectArgs([]string{"--input", parquetPath, "--columns", "close,sw_l1", "--format", "json"}, &pqInsp))
	require.NoError(t, RunInspectArgs([]string{"--input", snapDir, "--columns", "close,sw_l1", "--format", "json"}, &snapInsp))
	assert.Contains(t, pqInsp.String(), `"column": "sw_l1"`)
	assert.Contains(t, snapInsp.String(), `"column": "sw_l1"`)

	// 3. report 与 stress 支持单 Parquet 与快照目录（快照目录可省略 --freq）。
	var pqRep, snapRep bytes.Buffer
	require.NoError(t, RunReportArgs([]string{"--library", libPath, "--input", parquetPath, "--freq", "1d", "--horizons", "1", "--quantiles", "3", "--group-col", "sw_l1", "--format", "json"}, &pqRep))
	require.NoError(t, RunReportArgs([]string{"--library", libPath, "--input", snapDir, "--horizons", "1", "--quantiles", "3", "--group-col", "sw_l1", "--format", "json"}, &snapRep))
	var r1, r2 ReportResult
	require.NoError(t, json.Unmarshal(pqRep.Bytes(), &r1))
	require.NoError(t, json.Unmarshal(snapRep.Bytes(), &r2))
	assert.Equal(t, r1.Factors, r2.Factors)

	var pqStress, snapStress bytes.Buffer
	require.NoError(t, RunStressArgs([]string{"--library", libPath, "--input", parquetPath, "--freq", "1d", "--horizon", "1", "--quantiles", "3", "--group-col", "sw_l1", "--no-trial-log", "--format", "json"}, &pqStress))
	require.NoError(t, RunStressArgs([]string{"--library", libPath, "--input", snapDir, "--horizon", "1", "--quantiles", "3", "--group-col", "sw_l1", "--no-trial-log", "--format", "json"}, &snapStress))
	var s1, s2 StressResult
	require.NoError(t, json.Unmarshal(pqStress.Bytes(), &s1))
	require.NoError(t, json.Unmarshal(snapStress.Bytes(), &s2))
	assert.Equal(t, s1.Factors, s2.Factors)

	// 4. 多数据集快照与冲突参数校验。
	multiSnap := filepath.Join(tmp, "multi_snap")
	writeTestSnapshotDir(t, multiSnap, false, []testSnapshotDatasetSpec{
		{datasetID: "ds1", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
		{datasetID: "ds2", bar: "1d", hasCloseColumn: true, columns: cols, rows: rows},
	})
	err = RunReportArgs([]string{"--library", libPath, "--input", multiSnap, "--horizons", "1", "--quantiles", "3", "--format", "json"}, &bytes.Buffer{})
	require.ErrorContains(t, err, "多个数据集")
	require.NoError(t, RunReportArgs([]string{"--library", libPath, "--input", multiSnap, "--dataset-id", "ds2", "--bar", "1d", "--horizons", "1", "--quantiles", "3", "--format", "json"}, &bytes.Buffer{}))

	err = RunEvalArgs([]string{"--library", libPath, "--factor-id", "rev", "--input", snapDir, "--bar", "1d", "--freq", "1h"}, &bytes.Buffer{})
	require.ErrorContains(t, err, "不一致")

	err = RunEvalArgs([]string{"--library", libPath, "--factor-id", "rev", "--input", csvPath, "--freq", "1d", "--dataset-id", "ds1"}, &bytes.Buffer{})
	require.ErrorContains(t, err, "研究快照目录")

	// 验证快照目录 stress 与本地试验日志去重闭环。
	trialLog := filepath.Join(tmp, "snap_trials.jsonl")
	var snapTrial1, snapTrial2 bytes.Buffer
	require.NoError(t, RunStressArgs([]string{"--library", libPath, "--input", snapDir, "--horizon", "1", "--quantiles", "3", "--idea-id", "snap_idea", "--trial-log", trialLog, "--format", "json"}, &snapTrial1))
	require.NoError(t, RunStressArgs([]string{"--library", libPath, "--input", snapDir, "--horizon", "1", "--quantiles", "3", "--idea-id", "snap_idea", "--trial-log", trialLog, "--format", "json"}, &snapTrial2))
	var st1, st2 StressResult
	require.NoError(t, json.Unmarshal(snapTrial1.Bytes(), &st1))
	require.NoError(t, json.Unmarshal(snapTrial2.Bytes(), &st2))
	assert.Equal(t, 1, st1.Factors[0].TrialDSR.TotalTrials)
	assert.True(t, st1.Factors[0].TrialDSR.TrialLogWritten)
	assert.Equal(t, 1, st2.Factors[0].TrialDSR.TotalTrials, "同配置重跑应去重不累加")
	assert.True(t, st2.Factors[0].TrialDSR.DuplicateSkipped)

	// 验证 Markdown 脱敏渲染分支在 HideParamPoints 模式下不输出明文点位表。
	var mdBuf bytes.Buffer
	drop := 0.55
	err = writeStressMarkdown(StressResult{
		Input: snapDir, Freq: "1d", Horizon: 1, Quantiles: 3, PriceCol: "close",
		Factors: []FactorStressReport{{
			FactorID: "rev", OutputName: "rev",
			ParamScan: ParamStress{
				Triggered: true,
				Params: []ParamNeighborhoodResult{{
					ParamName: "w", BaseValue: 5, MaxSharpeDropPct: &drop, Triggered: true, Message: "参数 w 邻域触发尖峰告警",
				}},
			},
		}},
	}, &mdBuf)
	require.NoError(t, err)
	assert.Contains(t, mdBuf.String(), "邻域各点明文已隐去")
	assert.NotContains(t, mdBuf.String(), "| 参数值 | 基线 |")
}
