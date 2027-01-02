package localdata

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"github.com/mooyang-code/moox/modules/factor/internal/seriesstore"
	"github.com/mooyang-code/moox/modules/factor/internal/seriessync"
	"github.com/mooyang-code/moox/modules/factor/internal/serieswindow"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/factorexpr/tool"
	"github.com/mooyang-code/moox/packages/snapshot"
)

// TestThreeWayFactorParityWithGapsSuspensionsAndSeriesTags 验证 M2.3 核心验收条件：
// 同一组含内部缺口、连续停牌缺口、列级 fill 覆盖与多 series_tag 分组的行情数据，经由：
//  1. 线上 modules/factor 补算（seriesstore.FillGaps -> serieswindow -> pipeline.Runner.Compute）；
//  2. 离线 moox-cli factor local eval（packages/factorexpr/tool.RunEval 读 .csv.gz + dataset.json）；
//  3. 不可变 Parquet 快照 + packages/factorexpr/panel.Builder（snapshot.LoadDatasetPanel -> exec.Run）；
//
// 三路计算在全部真实源行上结果逐位（Float64bits）一致，且内部填充行仅参与窗口与 observed 历史截面，不产生独立结果行。
func TestThreeWayFactorParityWithGapsSuspensionsAndSeriesTags(t *testing.T) {
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	const numBars = 10

	type barInput struct {
		barIdx       int
		subject      string
		tag          string
		open         float64
		close        float64
		volume       float64
		fundingRate  float64
		fundingCount int64
	}

	// 构造 4 条序列跨越 2 个 series_tag（"spot" 与 "swap"）：
	//  - BTC-USDT/spot：完整 10 根
	//  - ETH-USDT/spot：bar 4,5 缺失（2 根内部缺口）
	//  - SUSP-USDT/spot：bar 3,4,5 停牌缺口（3 根连续缺口，bar 6 复牌）
	//  - BTC-USDT/swap 与 SOL-USDT/swap：独立 series_tag 截面组，SOL 缺 bar 5
	var rawBars []barInput
	addSeries := func(subject, tag string, base float64, skip map[int]bool) {
		for i := 0; i < numBars; i++ {
			if skip[i] {
				continue
			}
			px := base + float64(i)*1.25 + float64(i%3)*0.5
			rawBars = append(rawBars, barInput{
				barIdx:       i,
				subject:      subject,
				tag:          tag,
				open:         px - 0.5,
				close:        px,
				volume:       100.0 + float64(i)*10.0,
				fundingRate:  0.0001 * float64(i+1),
				fundingCount: int64((i % 2) + 1),
			})
		}
	}
	addSeries("BTC-USDT", "spot", 100, nil)
	addSeries("ETH-USDT", "spot", 200, map[int]bool{4: true, 5: true})
	addSeries("SUSP-USDT", "spot", 50, map[int]bool{3: true, 4: true, 5: true})
	// DELIST-USDT 在 bar 6 起退市（无后续真实行），验证 observed + delay(close,1) 在三路下均于退市后排除截面。
	addSeries("DELIST-USDT", "spot", 150, map[int]bool{6: true, 7: true, 8: true, 9: true})
	addSeries("BTC-USDT", "swap", 101, nil)
	addSeries("SOL-USDT", "swap", 30, map[int]bool{5: true})

	// 排序保证输入顺序确定。
	sort.Slice(rawBars, func(i, j int) bool {
		if rawBars[i].barIdx != rawBars[j].barIdx {
			return rawBars[i].barIdx < rawBars[j].barIdx
		}
		if rawBars[i].subject != rawBars[j].subject {
			return rawBars[i].subject < rawBars[j].subject
		}
		return rawBars[i].tag < rawBars[j].tag
	})

	// 两个因子：一个时序因子（同时检验 open prev_close、volume zero、funding_rate prev、funding_count fill=zero 覆盖、is_filled），
	// 一个 cross_section_history: observed 截面因子（检验 series_tag 组内排名 + 填充行参与历史截面）。
	tsSpec := `output: ts_mean(close, 3) + ts_mean(open, 2) + ts_sum(volume, 3) * 0.001 + ts_mean(funding_rate, 3) * 100 + ts_sum(funding_count, 3) + ts_sum(is_filled, 3) * 10`
	csSpec := "cross_section_history: observed\noutput: cs_rank(delay(close, 1)) + cs_rank(ts_mean(close, 3)) + 0.05 * is_filled"

	// ----------------------------------------------------------------
	// 路径 A：线上 modules/factor（seriesstore -> serieswindow -> pipeline.Runner.Compute）
	// ----------------------------------------------------------------
	colInfos := []storageio.ColumnInfo{
		{ColumnName: "open", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
		{ColumnName: "close", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
		{ColumnName: "volume", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
		{ColumnName: "funding_rate", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
		{ColumnName: "funding_count", ValueType: storageio.ColumnTypeInt, Status: storageio.ColumnStatusActive, Attributes: map[string]string{"fill": "zero"}},
	}
	fields := seriessync.FieldsFromColumns(colInfos)
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "kline_1h", Freq: "1h"}
	store, err := seriesstore.Open(seriesstore.Options{Dir: filepath.Join(t.TempDir(), "series.db")})
	require.NoError(t, err)
	defer store.Close()

	bySubj := map[string]*seriesstore.Columns{}
	realSet := map[string]bool{}
	for _, r := range rawBars {
		atTime := t0.Add(time.Duration(r.barIdx) * time.Hour)
		realSet[fmt.Sprintf("%s|%s|%s", atTime.Format(time.RFC3339), r.subject, r.tag)] = true
		c := bySubj[r.subject]
		if c == nil {
			c = seriesstore.NewColumns(fields, 0)
			bySubj[r.subject] = c
		}
		vals := make([]seriesstore.Value, len(fields))
		for fi, f := range fields {
			switch f.Name {
			case "open":
				vals[fi] = seriesstore.Float(r.open)
			case "close":
				vals[fi] = seriesstore.Float(r.close)
			case "volume":
				vals[fi] = seriesstore.Float(r.volume)
			case "funding_rate":
				vals[fi] = seriesstore.Float(r.fundingRate)
			case "funding_count":
				vals[fi] = seriesstore.Int(r.fundingCount)
			}
		}
		c.AppendRow(atTime, r.tag, false, vals...)
	}

	subjects := []string{"BTC-USDT", "DELIST-USDT", "ETH-USDT", "SOL-USDT", "SUSP-USDT"}
	for _, subj := range subjects {
		_, err := store.WriteRange(context.Background(), src, seriesstore.SubjectWrite{
			Subject: subj,
			From:    t0,
			To:      t0.Add(numBars * time.Hour),
			Rows:    bySubj[subj].SortedByKey(),
		}, seriesstore.WriteOptions{FillGaps: true})
		require.NoError(t, err)
	}

	gotCols, err := store.ReadRange(context.Background(), src, subjects, t0, t0.Add(numBars*time.Hour))
	require.NoError(t, err)
	view, err := serieswindow.FromColumns(src, 3600, serieswindow.NumericFields(fields), gotCols)
	require.NoError(t, err)

	tsDef, err := domain.CompileDefinition(domain.FactorDef{FactorID: "ts_mix", Name: "ts_mix", Spec: tsSpec})
	require.NoError(t, err)
	csDef, err := domain.CompileDefinition(domain.FactorDef{FactorID: "cs_obs", Name: "cs_obs", Spec: csSpec, AllowPartialUniverse: true})
	require.NoError(t, err)

	plan := pipeline.Plan{
		Mode:        pipeline.ModeRecalc,
		Task:        domain.FactorTask{TaskID: "ftask_parity", SpaceID: "crypto", SourceDatasetID: "kline_1h", Freq: "1h"},
		Members:     domain.AsMembers(tsDef, csDef),
		TargetStart: t0.Add(2 * time.Hour), // lookback=3，从第 3 根开始有效
		TargetEnd:   t0.Add(numBars * time.Hour),
		Expected:    subjects,
		Available:   subjects,
	}
	runner := pipeline.NewRunner(nil, nil, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 1})
	comp, err := runner.Compute(context.Background(), plan, pipeline.LoadResult{
		Available: subjects,
		View:      view,
	})
	require.NoError(t, err)

	type rowOut struct {
		tsVal float64
		csVal float64
	}
	onlineReal := map[string]rowOut{}
	for subj, item := range comp.Results["ts_mix"] {
		require.NoError(t, item.Err)
		for _, row := range item.Rows {
			atTime := row[0].(time.Time).UTC()
			tag := row[1].(string)
			key := fmt.Sprintf("%s|%s|%s", atTime.Format(time.RFC3339), subj, tag)
			if !realSet[key] {
				continue // 只比较真实源行的输出
			}
			v := math.NaN()
			if row[2] != nil {
				v = row[2].(float64)
			}
			cur := onlineReal[key]
			cur.tsVal = v
			onlineReal[key] = cur
		}
	}
	csItem := comp.Results["cs_obs"][""]
	require.NoError(t, csItem.Err)
	for _, row := range csItem.Rows {
		atTime := row[0].(time.Time).UTC()
		tag := row[1].(string)
		subj := row[2].(string)
		key := fmt.Sprintf("%s|%s|%s", atTime.Format(time.RFC3339), subj, tag)
		if !realSet[key] {
			continue
		}
		v := math.NaN()
		if row[3] != nil {
			v = row[3].(float64)
		}
		cur := onlineReal[key]
		cur.csVal = v
		onlineReal[key] = cur
	}
	require.NotEmpty(t, onlineReal)

	// ----------------------------------------------------------------
	// 路径 B：离线 moox-cli factor local eval（读归档 .csv.gz + dataset.json）
	// ----------------------------------------------------------------
	tmpDir := t.TempDir()
	libPath := filepath.Join(tmpDir, "factors.yaml")
	libYAML := fmt.Sprintf("- factor_id: ts_mix\n  name: ts_mix\n  spec: |\n    %s\n- factor_id: cs_obs\n  name: cs_obs\n  spec: |\n    cross_section_history: observed\n    output: cs_rank(delay(close, 1)) + cs_rank(ts_mean(close, 3)) + 0.05 * is_filled\n", tsSpec)
	require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o644))

	archDir := filepath.Join(tmpDir, "archive")
	require.NoError(t, os.MkdirAll(filepath.Join(archDir, "2025"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(archDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_1h",
		"frequency": "1h",
		"columns": [
			{"name": "open", "type": "double"},
			{"name": "close", "type": "double"},
			{"name": "volume", "type": "double"},
			{"name": "funding_rate", "type": "double"},
			{"name": "funding_count", "type": "int", "attributes": {"fill": "zero"}}
		]
	}`), 0o644))
	var csvBuf bytes.Buffer
	csvBuf.WriteString("data_time,subject_id,series_tag,open,close,volume,funding_rate,funding_count\n")
	for _, r := range rawBars {
		atTime := t0.Add(time.Duration(r.barIdx) * time.Hour)
		fmt.Fprintf(&csvBuf, "%s,%s,%s,%s,%s,%s,%s,%d\n",
			atTime.Format(time.RFC3339), r.subject, r.tag,
			strconv.FormatFloat(r.open, 'g', -1, 64),
			strconv.FormatFloat(r.close, 'g', -1, 64),
			strconv.FormatFloat(r.volume, 'g', -1, 64),
			strconv.FormatFloat(r.fundingRate, 'g', -1, 64),
			r.fundingCount,
		)
	}
	gzFile, err := os.Create(filepath.Join(archDir, "2025", "20250101.csv.gz"))
	require.NoError(t, err)
	gzW := gzip.NewWriter(gzFile)
	_, err = gzW.Write(csvBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, gzW.Close())
	require.NoError(t, gzFile.Close())

	var evalOut bytes.Buffer
	require.NoError(t, tool.RunEval(tool.EvalOptions{
		Library:   libPath,
		Input:     archDir,
		Freq:      "1h",
		Workers:   1,
		FactorIDs: []string{"ts_mix", "cs_obs"},
	}, &evalOut))

	evalRecords, err := csv.NewReader(&evalOut).ReadAll()
	require.NoError(t, err)
	require.Greater(t, len(evalRecords), 1)
	evalMap := map[string]rowOut{}
	for _, rec := range evalRecords[1:] {
		key := fmt.Sprintf("%s|%s|%s", rec[0], rec[1], rec[2])
		require.True(t, realSet[key], "tool.RunEval 不应为内部填充行输出记录：%s", key)
		atTime, err := time.Parse(time.RFC3339, rec[0])
		require.NoError(t, err)
		if atTime.Before(t0.Add(2 * time.Hour)) {
			continue
		}
		parseF := func(s string) float64 {
			if s == "" {
				return math.NaN()
			}
			v, pErr := strconv.ParseFloat(s, 64)
			require.NoError(t, pErr)
			return v
		}
		evalMap[key] = rowOut{tsVal: parseF(rec[3]), csVal: parseF(rec[4])}
	}

	// ----------------------------------------------------------------
	// 路径 C：Parquet 快照 + packages/factorexpr/panel.Builder（snapshot.LoadDatasetPanel）
	// ----------------------------------------------------------------
	snapDir := filepath.Join(tmpDir, "snap")
	require.NoError(t, os.MkdirAll(snapDir, 0o755))
	snapCols := []snapshot.ColumnSchema{
		{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "funding_count", Type: snapshot.ColumnTypeInt, Fill: panel.FillZero},
		{Name: "funding_rate", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrev},
		{Name: "open", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "volume", Type: snapshot.ColumnTypeDouble, Fill: panel.FillZero},
	}
	bw, err := snapshot.NewBarsWriter(filepath.Join(snapDir, "bars_kline_1h_1h.parquet"), snapCols, 0o644)
	require.NoError(t, err)
	for _, r := range rawBars {
		atTime := t0.Add(time.Duration(r.barIdx) * time.Hour)
		require.NoError(t, bw.WriteRow(snapshot.BarRow{
			BarStart:  atTime.UnixMilli(),
			SubjectID: r.subject,
			SeriesTag: r.tag,
			Values: []snapshot.BarValue{
				{Float: r.close},
				{Int: r.fundingCount},
				{Float: r.fundingRate},
				{Float: r.open},
				{Float: r.volume},
			},
		}))
	}
	bd, err := bw.Close()
	require.NoError(t, err)
	ud, err := snapshot.WriteUniverse(filepath.Join(snapDir, snapshot.UniverseFileName), nil, 0o644)
	require.NoError(t, err)
	td, err := snapshot.WriteTradable(filepath.Join(snapDir, snapshot.TradableFileName), nil, 0o644)
	require.NoError(t, err)
	pd, err := snapshot.WriteTagsPIT(filepath.Join(snapDir, snapshot.TagsPITFileName), nil, 0o644)
	require.NoError(t, err)
	require.NoError(t, snapshot.WriteManifest(filepath.Join(snapDir, snapshot.ManifestFileName), snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion,
		MooXTag:       "dev",
		MooXCommitSHA: "dev",
		SpaceID:       "crypto",
		From:          t0.Format(time.RFC3339),
		To:            t0.Add(numBars * time.Hour).Format(time.RFC3339),
		Datasets: []snapshot.DatasetManifest{{
			DatasetID:      "kline_1h",
			Bar:            "1h",
			File:           bd.Path,
			HasCloseColumn: true,
			Columns:        snapCols,
			Rows:           bd.Rows,
		}},
		Files: []snapshot.FileDigest{bd, ud, td, pd},
	}, 0o644))

	fTS, err := factorexpr.Compile(tsSpec)
	require.NoError(t, err)
	fCS, err := factorexpr.Compile(csSpec)
	require.NoError(t, err)
	prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
		{Key: "ts_mix", FactorID: "ts_mix", Factor: fTS},
		{Key: "cs_obs", FactorID: "cs_obs", Factor: fCS, Universe: "observed"},
	})
	require.NoError(t, err)

	pad := prog.Lookback - 1
	loadedPanel, err := snapshot.LoadDatasetPanel(snapDir, "kline_1h", "1h", snapshot.PanelLoadOptions{
		Columns:  prog.Columns,
		Pad:      pad,
		FillGaps: true,
	})
	require.NoError(t, err)

	resParquet, err := exec.Run(context.Background(), prog, loadedPanel.Built.Panel, exec.Options{
		Start:       pad + 2,
		End:         pad + numBars - 1,
		Workers:     1,
		PresentOnly: map[string]bool{"observed": true},
	})
	require.NoError(t, err)

	parquetMap := map[string]rowOut{}
	for s, key := range resParquet.Series {
		for tIdx := resParquet.Start; tIdx <= resParquet.End; tIdx++ {
			ti := tIdx - pad
			if !loadedPanel.Built.IsReal(s, ti) {
				// 确认内部填充行在 exec.Panel 中 Present=true（参与时序窗口），且 RealPresent=false（不参与截面样本）。
				continue
			}
			atTime := loadedPanel.Times[ti]
			rowKey := fmt.Sprintf("%s|%s|%s", atTime.Format(time.RFC3339), key.Subject, key.Tag)
			parquetMap[rowKey] = rowOut{
				tsVal: resParquet.Value(0, s, tIdx),
				csVal: resParquet.Value(1, s, tIdx),
			}
		}
	}

	// ----------------------------------------------------------------
	// 三路逐位一致性断言！
	// ----------------------------------------------------------------
	require.Len(t, evalMap, len(onlineReal), "tool.RunEval 与线上补算真实行数必须一致")
	require.Len(t, parquetMap, len(onlineReal), "Parquet+panel.Builder 与线上补算真实行数必须一致")

	for key, want := range onlineReal {
		gotEval, ok := evalMap[key]
		require.True(t, ok, "eval 缺少 %s", key)
		gotPQ, ok := parquetMap[key]
		require.True(t, ok, "parquet 缺少 %s", key)

		assertBitEqual(t, want.tsVal, gotEval.tsVal, "online vs eval ts_mix @ %s", key)
		assertBitEqual(t, want.tsVal, gotPQ.tsVal, "online vs parquet ts_mix @ %s", key)
		assertBitEqual(t, want.csVal, gotEval.csVal, "online vs eval cs_obs @ %s", key)
		assertBitEqual(t, want.csVal, gotPQ.csVal, "online vs parquet cs_obs @ %s", key)
	}
}

func assertBitEqual(t *testing.T, want, got float64, msgAndArgs ...any) {
	t.Helper()
	if math.IsNaN(want) {
		require.True(t, math.IsNaN(got), msgAndArgs...)
		return
	}
	require.Equal(t, math.Float64bits(want), math.Float64bits(got), msgAndArgs...)
}

// TestThreeWayFactorParityEdgeCases 验证三路一致性在边界场景下仍逐位一致：
//   - 真实行存在 NULL 单元格（funding_rate 为空）；
//   - 因子不直接引用 close（仅引用 open + is_filled，验证内部隐式按 close 规则 prev_close 填充 open）；
//   - close 列显式覆盖为 fill=zero；
//   - 带偏移周期 1h@15m；
//   - ObservedGrid=true（休市跳空网格）。
func TestThreeWayFactorParityEdgeCases(t *testing.T) {
	t.Run("offset_bar_null_cell_and_no_close_input", func(t *testing.T) {
		t0 := time.Date(2025, 1, 1, 0, 15, 0, 0, time.UTC) // 1h@15m 对齐起点
		const numBars = 6

		type rowIn struct {
			idx      int
			subj     string
			open     float64
			close    float64
			rateNull bool
			rate     float64
		}
		// A 在 bar 2 缺行情（内部缺口），在 bar 3 真实行 rate=NULL；B 完整。
		inputs := []rowIn{
			{0, "A", 99, 100, false, 0.01},
			{1, "A", 101, 102, false, 0.02},
			{3, "A", 105, 106, true, 0},
			{4, "A", 107, 108, false, 0.04},
			{5, "A", 109, 110, false, 0.05},
			{0, "B", 199, 200, false, 0.02},
			{1, "B", 201, 202, false, 0.03},
			{2, "B", 203, 204, false, 0.04},
			{3, "B", 205, 206, false, 0.05},
			{4, "B", 207, 208, false, 0.06},
			{5, "B", 209, 210, false, 0.07},
		}

		// 因子不引用 close，但引用 open（应由隐式 close=102 填充 bar 2 的 open）与 rate（bar 3 真实 NULL 须传播为 NaN）。
		specNoClose := "output: ts_mean(open, 2) + ts_sum(is_filled, 2) * 10"
		specNull := "output: ts_mean(rate, 2)"

		// 1. 路径 A：线上 seriesstore + serieswindow + pipeline
		colInfos := []storageio.ColumnInfo{
			{ColumnName: "open", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
			{ColumnName: "close", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
			{ColumnName: "rate", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
		}
		fields := seriessync.FieldsFromColumns(colInfos)
		src := seriesstore.Source{SpaceID: "crypto", DatasetID: "kline_1h15", Freq: "1h@15m"}
		store, err := seriesstore.Open(seriesstore.Options{Dir: filepath.Join(t.TempDir(), "s.db")})
		require.NoError(t, err)
		defer store.Close()

		axis, err := periodclock.AxisFor("crypto", "1h@15m")
		require.NoError(t, err)
		t0Axis, err := axis.ToAxis(t0)
		require.NoError(t, err)
		bySubj := map[string]*seriesstore.Columns{}
		realSet := map[string]bool{}
		for _, r := range inputs {
			at := t0.Add(time.Duration(r.idx) * time.Hour)
			atAxis, err := axis.ToAxis(at)
			require.NoError(t, err)
			realSet[fmt.Sprintf("%s|%s|swap", at.Format(time.RFC3339), r.subj)] = true
			c := bySubj[r.subj]
			if c == nil {
				c = seriesstore.NewColumns(fields, 0)
				bySubj[r.subj] = c
			}
			rateVal := seriesstore.Float(r.rate)
			if r.rateNull {
				rateVal = seriesstore.NullValue
			}
			vals := make([]seriesstore.Value, len(fields))
			for fi, f := range fields {
				switch f.Name {
				case "open":
					vals[fi] = seriesstore.Float(r.open)
				case "close":
					vals[fi] = seriesstore.Float(r.close)
				case "rate":
					vals[fi] = rateVal
				}
			}
			c.AppendRow(atAxis, "swap", false, vals...)
		}
		for _, subj := range []string{"A", "B"} {
			_, err := store.WriteRange(context.Background(), src, seriesstore.SubjectWrite{
				Subject: subj, From: t0Axis, To: t0Axis.Add(numBars * time.Hour), Rows: bySubj[subj].SortedByKey(),
			}, seriesstore.WriteOptions{FillGaps: true})
			require.NoError(t, err)
		}
		gotCols, err := store.ReadRange(context.Background(), src, []string{"A", "B"}, t0Axis, t0Axis.Add(numBars*time.Hour))
		require.NoError(t, err)
		view, err := serieswindow.FromColumns(src, 3600, serieswindow.NumericFields(fields), gotCols)
		require.NoError(t, err)
		d1, err := domain.CompileDefinition(domain.FactorDef{FactorID: "f_noclose", Name: "f_noclose", Spec: specNoClose})
		require.NoError(t, err)
		d2, err := domain.CompileDefinition(domain.FactorDef{FactorID: "f_null", Name: "f_null", Spec: specNull})
		require.NoError(t, err)
		runner := pipeline.NewRunner(nil, nil, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 1})
		comp, err := runner.Compute(context.Background(), pipeline.Plan{
			Mode: pipeline.ModeRecalc, Task: domain.FactorTask{TaskID: "t1", SpaceID: "crypto", SourceDatasetID: "kline_1h15", Freq: "1h@15m"},
			Members: domain.AsMembers(d1, d2), TargetStart: t0Axis.Add(time.Hour), TargetEnd: t0Axis.Add(numBars * time.Hour),
			Expected: []string{"A", "B"}, Available: []string{"A", "B"},
		}, pipeline.LoadResult{Available: []string{"A", "B"}, View: view})
		require.NoError(t, err)

		type pairOut struct{ v1, v2 float64 }
		online := map[string]pairOut{}
		for _, fid := range []string{"f_noclose", "f_null"} {
			for subj, item := range comp.Results[fid] {
				require.NoError(t, item.Err)
				for _, row := range item.Rows {
					realTime, err := axis.FromAxis(row[0].(time.Time).UTC())
					require.NoError(t, err)
					key := fmt.Sprintf("%s|%s|%s", realTime.Format(time.RFC3339), subj, row[1].(string))
					if !realSet[key] {
						continue
					}
					v := math.NaN()
					if row[2] != nil {
						v = row[2].(float64)
					}
					cur := online[key]
					if fid == "f_noclose" {
						cur.v1 = v
					} else {
						cur.v2 = v
					}
					online[key] = cur
				}
			}
		}

		// 2. 路径 B：factorexpr/tool.RunEval
		tmp := t.TempDir()
		libPath := filepath.Join(tmp, "lib.yaml")
		require.NoError(t, os.WriteFile(libPath, []byte(fmt.Sprintf(
			"- factor_id: f_noclose\n  name: f_noclose\n  spec: |\n    %s\n- factor_id: f_null\n  name: f_null\n  spec: |\n    %s\n",
			specNoClose, specNull)), 0o644))
		csvPath := filepath.Join(tmp, "bars.csv")
		var buf bytes.Buffer
		buf.WriteString("data_time,subject_id,series_tag,open,close,rate\n")
		for _, r := range inputs {
			at := t0.Add(time.Duration(r.idx) * time.Hour)
			rateStr := ""
			if !r.rateNull {
				rateStr = strconv.FormatFloat(r.rate, 'g', -1, 64)
			}
			fmt.Fprintf(&buf, "%s,%s,swap,%g,%g,%s\n", at.Format(time.RFC3339), r.subj, r.open, r.close, rateStr)
		}
		require.NoError(t, os.WriteFile(csvPath, buf.Bytes(), 0o644))
		var evalBuf bytes.Buffer
		require.NoError(t, tool.RunEval(tool.EvalOptions{
			Library: libPath, Input: csvPath, Freq: "1h@15m", Workers: 1, FactorIDs: []string{"f_noclose", "f_null"},
		}, &evalBuf))
		recs, err := csv.NewReader(&evalBuf).ReadAll()
		require.NoError(t, err)
		evalOut := map[string]pairOut{}
		for _, rec := range recs[1:] {
			at, _ := time.Parse(time.RFC3339, rec[0])
			if at.Before(t0.Add(time.Hour)) {
				continue
			}
			pf := func(s string) float64 {
				if s == "" {
					return math.NaN()
				}
				v, e := strconv.ParseFloat(s, 64)
				require.NoError(t, e)
				return v
			}
			evalOut[fmt.Sprintf("%s|%s|%s", rec[0], rec[1], rec[2])] = pairOut{v1: pf(rec[3]), v2: pf(rec[4])}
		}

		// 3. 路径 C：Parquet + LoadDatasetPanel
		snapDir := filepath.Join(tmp, "snap")
		require.NoError(t, os.MkdirAll(snapDir, 0o755))
		snapCols := []snapshot.ColumnSchema{
			{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
			{Name: "open", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose},
			{Name: "rate", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrev},
		}
		bw, err := snapshot.NewBarsWriter(filepath.Join(snapDir, "bars_kline_1h15_1h@15m.parquet"), snapCols, 0o644)
		require.NoError(t, err)
		sort.Slice(inputs, func(i, j int) bool {
			if inputs[i].idx != inputs[j].idx {
				return inputs[i].idx < inputs[j].idx
			}
			return inputs[i].subj < inputs[j].subj
		})
		for _, r := range inputs {
			at := t0.Add(time.Duration(r.idx) * time.Hour)
			rv := snapshot.BarValue{Float: r.rate}
			if r.rateNull {
				rv = snapshot.BarValue{Null: true}
			}
			require.NoError(t, bw.WriteRow(snapshot.BarRow{
				BarStart: at.UnixMilli(), SubjectID: r.subj, SeriesTag: "swap",
				Values: []snapshot.BarValue{{Float: r.close}, {Float: r.open}, rv},
			}))
		}
		bd, err := bw.Close()
		require.NoError(t, err)
		ud, _ := snapshot.WriteUniverse(filepath.Join(snapDir, snapshot.UniverseFileName), nil, 0o644)
		td, _ := snapshot.WriteTradable(filepath.Join(snapDir, snapshot.TradableFileName), nil, 0o644)
		pd, _ := snapshot.WriteTagsPIT(filepath.Join(snapDir, snapshot.TagsPITFileName), nil, 0o644)
		require.NoError(t, snapshot.WriteManifest(filepath.Join(snapDir, snapshot.ManifestFileName), snapshot.Manifest{
			SchemaVersion: snapshot.SchemaVersion, MooXTag: "dev", MooXCommitSHA: "dev", SpaceID: "crypto",
			From: t0.Format(time.RFC3339), To: t0.Add(numBars * time.Hour).Format(time.RFC3339),
			Datasets: []snapshot.DatasetManifest{{DatasetID: "kline_1h15", Bar: "1h@15m", File: bd.Path, HasCloseColumn: true, Columns: snapCols, Rows: bd.Rows}},
			Files:    []snapshot.FileDigest{bd, ud, td, pd},
		}, 0o644))

		f1, _ := factorexpr.Compile(specNoClose)
		f2, _ := factorexpr.Compile(specNull)
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "f_noclose", FactorID: "f_noclose", Factor: f1},
			{Key: "f_null", FactorID: "f_null", Factor: f2},
		})
		require.NoError(t, err)
		pad := prog.Lookback - 1
		loaded, err := snapshot.LoadDatasetPanel(snapDir, "kline_1h15", "1h@15m", snapshot.PanelLoadOptions{
			Columns: prog.Columns, Pad: pad, FillGaps: true,
		})
		require.NoError(t, err)
		resPQ, err := exec.Run(context.Background(), prog, loaded.Built.Panel, exec.Options{Start: pad + 1, End: pad + numBars - 1})
		require.NoError(t, err)
		pqOut := map[string]pairOut{}
		for s, key := range resPQ.Series {
			for tIdx := resPQ.Start; tIdx <= resPQ.End; tIdx++ {
				ti := tIdx - pad
				if !loaded.Built.IsReal(s, ti) {
					continue
				}
				rk := fmt.Sprintf("%s|%s|%s", loaded.Times[ti].Format(time.RFC3339), key.Subject, key.Tag)
				pqOut[rk] = pairOut{v1: resPQ.Value(0, s, tIdx), v2: resPQ.Value(1, s, tIdx)}
			}
		}

		require.Equal(t, len(online), len(evalOut))
		require.Equal(t, len(online), len(pqOut))
		for k, want := range online {
			assertBitEqual(t, want.v1, evalOut[k].v1, "eval f_noclose @ %s", k)
			assertBitEqual(t, want.v1, pqOut[k].v1, "pq f_noclose @ %s", k)
			assertBitEqual(t, want.v2, evalOut[k].v2, "eval f_null @ %s", k)
			assertBitEqual(t, want.v2, pqOut[k].v2, "pq f_null @ %s", k)
		}
		// 确认 A 在 bar 3 的 f_null 确为 NaN，而 f_noclose 吃到了 bar 2 由隐式 close=102 填充的 open！
		a3Key := fmt.Sprintf("%s|A|swap", t0.Add(3*time.Hour).Format(time.RFC3339))
		require.True(t, math.IsNaN(online[a3Key].v2))
		require.Equal(t, (102.0+105.0)/2.0+10.0, online[a3Key].v1)
	})

	t.Run("close_fill_zero_and_observed_grid", func(t *testing.T) {
		// 休市跳空日期（周五 -> 周一，跳过周末）+ close 显式配置 fill=zero：验证 tool.RunEval(ObservedGrid) 与 LoadDatasetPanel(ObservedGrid) 一致。
		d1 := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
		d2 := time.Date(2025, 1, 3, 0, 0, 0, 0, time.UTC)
		d3 := time.Date(2025, 1, 6, 0, 0, 0, 0, time.UTC) // 跳过周末
		tmp := t.TempDir()

		archDir := filepath.Join(tmp, "arch")
		require.NoError(t, os.MkdirAll(filepath.Join(archDir, "2025"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(archDir, "dataset.json"), []byte(`{
			"space_id": "stockcn",
			"dataset_id": "cn_1d",
			"frequency": "1d",
			"columns": [{"name": "close", "type": "double", "attributes": {"fill": "zero"}}]
		}`), 0o644))
		// A 缺 d2（在 ObservedGrid 上 d2 是内部缺口，close 应按 fill=zero 填为 0）；B 三天都在。
		csvText := "data_time,subject_id,series_tag,close\n" +
			"2025-01-02T00:00:00Z,A,cn,10\n" +
			"2025-01-02T00:00:00Z,B,cn,20\n" +
			"2025-01-03T00:00:00Z,B,cn,22\n" +
			"2025-01-06T00:00:00Z,A,cn,12\n" +
			"2025-01-06T00:00:00Z,B,cn,24\n"
		gzFile, err := os.Create(filepath.Join(archDir, "2025", "202501.csv.gz"))
		require.NoError(t, err)
		gzW := gzip.NewWriter(gzFile)
		_, err = gzW.Write([]byte(csvText))
		require.NoError(t, err)
		require.NoError(t, gzW.Close())
		require.NoError(t, gzFile.Close())

		spec := "output: ts_sum(close, 3) + is_filled"
		libPath := filepath.Join(tmp, "lib.yaml")
		require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: fz\n  name: fz\n  spec: |\n    "+spec+"\n"), 0o644))
		var evalBuf bytes.Buffer
		require.NoError(t, tool.RunEval(tool.EvalOptions{
			Library: libPath, Input: archDir, Freq: "1d", ObservedGrid: true, Workers: 1, FactorIDs: []string{"fz"},
		}, &evalBuf))
		recs, err := csv.NewReader(&evalBuf).ReadAll()
		require.NoError(t, err)
		evalA := math.NaN()
		for _, rec := range recs[1:] {
			if rec[0] == d3.Format(time.RFC3339) && rec[1] == "A" {
				evalA, err = strconv.ParseFloat(rec[3], 64)
				require.NoError(t, err)
			}
		}

		snapDir := filepath.Join(tmp, "snap")
		require.NoError(t, os.MkdirAll(snapDir, 0o755))
		cols := []snapshot.ColumnSchema{{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillZero}}
		bw, err := snapshot.NewBarsWriter(filepath.Join(snapDir, "bars_cn_1d_1d.parquet"), cols, 0o644)
		require.NoError(t, err)
		for _, r := range []struct {
			t time.Time
			s string
			c float64
		}{{d1, "A", 10}, {d1, "B", 20}, {d2, "B", 22}, {d3, "A", 12}, {d3, "B", 24}} {
			require.NoError(t, bw.WriteRow(snapshot.BarRow{
				BarStart: r.t.UnixMilli(), SubjectID: r.s, SeriesTag: "cn", Values: []snapshot.BarValue{{Float: r.c}},
			}))
		}
		bd, _ := bw.Close()
		ud, _ := snapshot.WriteUniverse(filepath.Join(snapDir, snapshot.UniverseFileName), nil, 0o644)
		td, _ := snapshot.WriteTradable(filepath.Join(snapDir, snapshot.TradableFileName), nil, 0o644)
		pd, _ := snapshot.WriteTagsPIT(filepath.Join(snapDir, snapshot.TagsPITFileName), nil, 0o644)
		require.NoError(t, snapshot.WriteManifest(filepath.Join(snapDir, snapshot.ManifestFileName), snapshot.Manifest{
			SchemaVersion: snapshot.SchemaVersion, MooXTag: "dev", MooXCommitSHA: "dev", SpaceID: "stockcn",
			From: d1.Format(time.RFC3339), To: d3.Add(24 * time.Hour).Format(time.RFC3339),
			Datasets: []snapshot.DatasetManifest{{DatasetID: "cn_1d", Bar: "1d", Alignment: "session", File: bd.Path, HasCloseColumn: true, Columns: cols, Rows: bd.Rows}},
			Files:    []snapshot.FileDigest{bd, ud, td, pd},
		}, 0o644))

		f, _ := factorexpr.Compile(spec)
		prog, _ := factorexpr.NewProgram([]factorexpr.ProgramInput{{Key: "fz", FactorID: "fz", Factor: f}})
		pad := prog.Lookback - 1
		loaded, err := snapshot.LoadDatasetPanel(snapDir, "cn_1d", "1d", snapshot.PanelLoadOptions{
			Columns: prog.Columns, Pad: pad, FillGaps: true, ObservedGrid: true,
		})
		require.NoError(t, err)
		res, err := exec.Run(context.Background(), prog, loaded.Built.Panel, exec.Options{Start: pad + 2, End: pad + 2})
		require.NoError(t, err)
		sA, ok := loaded.Built.Panel.SeriesIndex(exec.SeriesKey{Subject: "A", Tag: "cn"})
		require.True(t, ok)
		pqA := res.Value(0, sA, pad+2)
		// A 在 d1=10, d2=0（fill=zero）, d3=12 -> ts_sum=22！
		assertBitEqual(t, 22.0, evalA)
		assertBitEqual(t, 22.0, pqA)
	})
}

// TestM2bThreeWayParityObservedCurrentBroadcastAndTruncation 验证 M2b 验收核心：
// 同一缺口后恢复数据集上，线上补算（modules/factor）、离线 tool.RunEval、以及 Parquet 快照装载（snapshot.LoadDatasetPanel）
// 在 observed、current、逐行截面（cs_rank(delay(close, 1))）与聚合广播截面（cs_ref + 严格滚动窗口）上全部逐位一致，
// 且在线实时单期计算（缺行标的本期不在 Available）与离线截断（删除 > t 未来行）均逐位一致。
func TestM2bThreeWayParityObservedCurrentBroadcastAndTruncation(t *testing.T) {
	t0 := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	const numBars = 12
	const gapBar = 6 // SOL 在 bar 6 缺行，bar 7 恢复

	obsSpec := `cross_section_history: observed
let:
  r1: pct_change(close, 1)
  btc_r: cs_ref(r1, "BTC-USDT")
  res_sum: ts_sum(r1 - btc_r, 3)
output: cs_rank(delay(close, 1)) + res_sum`
	curSpec := `output: cs_rank(delay(close, 1)) + cs_mean(close)`

	type rec struct {
		idx   int
		subj  string
		close float64
	}
	var allBars []rec
	for i := 0; i < numBars; i++ {
		allBars = append(allBars,
			rec{idx: i, subj: "BTC-USDT", close: 50000 + float64(i)*100 + float64((i%3)*10)},
			rec{idx: i, subj: "ETH-USDT", close: 3000 + float64(i)*15 + float64((i%4)*5)},
		)
		if i != gapBar {
			allBars = append(allBars, rec{idx: i, subj: "SOL-USDT", close: 100 + float64(i)*2 + float64(i%5)*0.5})
		}
	}

	colInfos := []storageio.ColumnInfo{
		{ColumnName: "close", ValueType: storageio.ColumnTypeDouble, Status: storageio.ColumnStatusActive},
	}
	fields := seriessync.FieldsFromColumns(colInfos)
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "kline_1h", Freq: "1h"}
	st, err := seriesstore.Open(seriesstore.Options{Dir: filepath.Join(t.TempDir(), "series.db")})
	require.NoError(t, err)
	defer st.Close()

	bySubj := map[string]*seriesstore.Columns{}
	realKeys := map[string]bool{}
	for _, r := range allBars {
		atTime := t0.Add(time.Duration(r.idx) * time.Hour)
		realKeys[fmt.Sprintf("%s|%s", atTime.Format(time.RFC3339), r.subj)] = true
		c := bySubj[r.subj]
		if c == nil {
			c = seriesstore.NewColumns(fields, 0)
			bySubj[r.subj] = c
		}
		c.AppendRow(atTime, "swap", false, seriesstore.Float(r.close))
	}
	subjects := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT"}
	for _, subj := range subjects {
		_, err := st.WriteRange(context.Background(), src, seriesstore.SubjectWrite{
			Subject: subj, From: t0, To: t0.Add(numBars * time.Hour), Rows: bySubj[subj].SortedByKey(),
		}, seriesstore.WriteOptions{FillGaps: true})
		require.NoError(t, err)
	}
	gotCols, err := st.ReadRange(context.Background(), src, subjects, t0, t0.Add(numBars*time.Hour))
	require.NoError(t, err)
	view, err := serieswindow.FromColumns(src, 3600, serieswindow.NumericFields(fields), gotCols)
	require.NoError(t, err)

	obsDef, err := domain.CompileDefinition(domain.FactorDef{FactorID: "f_obs", Name: "f_obs", Spec: obsSpec, AllowPartialUniverse: true})
	require.NoError(t, err)
	curDef, err := domain.CompileDefinition(domain.FactorDef{FactorID: "f_cur", Name: "f_cur", Spec: curSpec, AllowPartialUniverse: true})
	require.NoError(t, err)
	runner := pipeline.NewRunner(nil, nil, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 1})

	// 1. 线上全区间补算。
	recalcPlan := pipeline.Plan{
		Mode:        pipeline.ModeRecalc,
		Task:        domain.FactorTask{TaskID: "ft_m2b", SpaceID: "crypto", SourceDatasetID: "kline_1h", Freq: "1h"},
		Members:     domain.AsMembers(obsDef, curDef),
		TargetStart: t0.Add(4 * time.Hour),
		TargetEnd:   t0.Add(numBars * time.Hour),
		Expected:    subjects,
		Available:   subjects,
	}
	compRecalc, err := runner.Compute(context.Background(), recalcPlan, pipeline.LoadResult{Available: subjects, View: view})
	require.NoError(t, err)
	extractOnline := func(comp pipeline.Computation, fid string) map[string]float64 {
		out := map[string]float64{}
		item := comp.Results[fid][""]
		require.NoError(t, item.Err)
		for _, row := range item.Rows {
			atTime := row[0].(time.Time).UTC()
			subj := row[2].(string)
			k := fmt.Sprintf("%s|%s", atTime.Format(time.RFC3339), subj)
			if !realKeys[k] {
				continue
			}
			v := math.NaN()
			if row[3] != nil {
				v = row[3].(float64)
			}
			out[k] = v
		}
		return out
	}
	recalcObs := extractOnline(compRecalc, "f_obs")
	recalcCur := extractOnline(compRecalc, "f_cur")

	// 2. 线上实时单期（在 gapBar=6 时 SOL 缺失，仅 BTC/ETH 在 Available 中）：必须与补算在 bar 6 逐位一致。
	liveCols, err := st.ReadRange(context.Background(), src, []string{"BTC-USDT", "ETH-USDT"}, t0, t0.Add((gapBar+1)*time.Hour))
	require.NoError(t, err)
	liveView, err := serieswindow.FromColumns(src, 3600, serieswindow.NumericFields(fields), liveCols)
	require.NoError(t, err)
	livePlan := pipeline.Plan{
		Mode:        pipeline.ModeLive,
		Task:        recalcPlan.Task,
		Members:     recalcPlan.Members,
		TargetStart: t0,
		TargetEnd:   t0.Add((gapBar + 1) * time.Hour),
		Expected:    subjects,
		Available:   []string{"BTC-USDT", "ETH-USDT"},
	}
	compLive, err := runner.Compute(context.Background(), livePlan, pipeline.LoadResult{Available: []string{"BTC-USDT", "ETH-USDT"}, View: liveView})
	require.NoError(t, err)
	liveObs := extractOnline(compLive, "f_obs")
	liveCur := extractOnline(compLive, "f_cur")
	for _, subj := range []string{"BTC-USDT", "ETH-USDT"} {
		k := fmt.Sprintf("%s|%s", t0.Add(gapBar*time.Hour).Format(time.RFC3339), subj)
		assertBitEqual(t, liveObs[k], recalcObs[k])
		assertBitEqual(t, liveCur[k], recalcCur[k])
	}

	// 3. 离线 tool.RunEval 与 snapshot.LoadDatasetPanel（含全量与截断到 gapBar）。
	tmp := t.TempDir()
	libPath := filepath.Join(tmp, "lib.yaml")
	libYAML := fmt.Sprintf("- factor_id: f_obs\n  name: f_obs\n  spec: |\n    %s\n- factor_id: f_cur\n  name: f_cur\n  spec: |\n    %s\n",
		strings.ReplaceAll(obsSpec, "\n", "\n    "),
		strings.ReplaceAll(curSpec, "\n", "\n    "))
	require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o644))

	writeSnapAndCSV := func(name string, maxIdx int) (string, string) {
		csvPath := filepath.Join(tmp, name+".csv")
		var csvBuf bytes.Buffer
		csvBuf.WriteString("data_time,subject_id,series_tag,close\n")
		snapDir := filepath.Join(tmp, "snap_"+name)
		require.NoError(t, os.MkdirAll(snapDir, 0o755))
		cols := []snapshot.ColumnSchema{{Name: "close", Type: snapshot.ColumnTypeDouble, Fill: panel.FillPrevClose}}
		bw, err := snapshot.NewBarsWriter(filepath.Join(snapDir, "bars_kline_1h_1h.parquet"), cols, 0o644)
		require.NoError(t, err)
		for _, r := range allBars {
			if r.idx > maxIdx {
				continue
			}
			atTime := t0.Add(time.Duration(r.idx) * time.Hour)
			fmt.Fprintf(&csvBuf, "%s,%s,swap,%s\n", atTime.Format(time.RFC3339), r.subj, strconv.FormatFloat(r.close, 'g', -1, 64))
			require.NoError(t, bw.WriteRow(snapshot.BarRow{
				BarStart: atTime.UnixMilli(), SubjectID: r.subj, SeriesTag: "swap", Values: []snapshot.BarValue{{Float: r.close}},
			}))
		}
		require.NoError(t, os.WriteFile(csvPath, csvBuf.Bytes(), 0o644))
		bd, err := bw.Close()
		require.NoError(t, err)
		ud, _ := snapshot.WriteUniverse(filepath.Join(snapDir, snapshot.UniverseFileName), nil, 0o644)
		td, _ := snapshot.WriteTradable(filepath.Join(snapDir, snapshot.TradableFileName), nil, 0o644)
		pd, _ := snapshot.WriteTagsPIT(filepath.Join(snapDir, snapshot.TagsPITFileName), nil, 0o644)
		require.NoError(t, snapshot.WriteManifest(filepath.Join(snapDir, snapshot.ManifestFileName), snapshot.Manifest{
			SchemaVersion: snapshot.SchemaVersion, MooXTag: "dev", MooXCommitSHA: "dev", SpaceID: "crypto",
			From: t0.Format(time.RFC3339), To: t0.Add(time.Duration(maxIdx+1) * time.Hour).Format(time.RFC3339),
			Datasets: []snapshot.DatasetManifest{{DatasetID: "kline_1h", Bar: "1h", File: bd.Path, HasCloseColumn: true, Columns: cols, Rows: bd.Rows}},
			Files:    []snapshot.FileDigest{bd, ud, td, pd},
		}, 0o644))
		return csvPath, snapDir
	}

	csvFull, snapFull := writeSnapAndCSV("full", numBars-1)
	_, snapCut := writeSnapAndCSV("cut", gapBar)

	var evalBuf bytes.Buffer
	require.NoError(t, tool.RunEval(tool.EvalOptions{
		Library: libPath, Input: csvFull, Freq: "1h", Workers: 1, FactorIDs: []string{"f_obs", "f_cur"},
	}, &evalBuf))
	evalRecs, err := csv.NewReader(&evalBuf).ReadAll()
	require.NoError(t, err)
	evalObs, evalCur := map[string]float64{}, map[string]float64{}
	for _, row := range evalRecs[1:] {
		k := row[0] + "|" + row[1]
		parseCell := func(s string) float64 {
			if s == "" {
				return math.NaN()
			}
			v, err := strconv.ParseFloat(s, 64)
			require.NoError(t, err)
			return v
		}
		evalObs[k] = parseCell(row[3])
		evalCur[k] = parseCell(row[4])
	}

	runSnapshot := func(snapDir string) (map[string]float64, map[string]float64) {
		fObs, err := factorexpr.Compile(obsSpec)
		require.NoError(t, err)
		fCur, err := factorexpr.Compile(curSpec)
		require.NoError(t, err)
		inputs := []factorexpr.ProgramInput{
			snapshot.ProgramInput("f_obs", "f_obs", fObs),
			snapshot.ProgramInput("f_cur", "f_cur", fCur),
		}
		prog, err := factorexpr.NewProgram(inputs)
		require.NoError(t, err)
		pad := prog.Lookback - 1
		loaded, err := snapshot.LoadDatasetPanel(snapDir, "kline_1h", "1h", snapshot.PanelLoadOptions{
			Columns: prog.Columns, Pad: pad, FillGaps: true,
		})
		require.NoError(t, err)
		res, err := exec.Run(context.Background(), prog, loaded.Built.Panel, exec.Options{
			Start: pad, End: pad + len(loaded.Times) - 1, Workers: 2,
			PresentOnly: snapshot.PresentOnlyForInputs(inputs),
		})
		require.NoError(t, err)
		outObs, outCur := map[string]float64{}, map[string]float64{}
		for s, key := range res.Series {
			for ti, atTime := range loaded.Times {
				if !loaded.Built.IsReal(s, ti) {
					continue
				}
				k := fmt.Sprintf("%s|%s", atTime.Format(time.RFC3339), key.Subject)
				outObs[k] = res.Value(0, s, pad+ti)
				outCur[k] = res.Value(1, s, pad+ti)
			}
		}
		return outObs, outCur
	}
	pqFullObs, pqFullCur := runSnapshot(snapFull)
	pqCutObs, pqCutCur := runSnapshot(snapCut)

	// 三端对拍（bar 4..11 全部真实行）：线上补算 == tool.RunEval == Parquet 快照，且 SOL 恢复后 bar 7..11 全部非 NaN。
	for k := range recalcObs {
		assertBitEqual(t, recalcObs[k], evalObs[k])
		assertBitEqual(t, recalcObs[k], pqFullObs[k])
		assertBitEqual(t, recalcCur[k], evalCur[k])
		assertBitEqual(t, recalcCur[k], pqFullCur[k])
	}
	for i := gapBar + 1; i < numBars; i++ {
		k := fmt.Sprintf("%s|SOL-USDT", t0.Add(time.Duration(i)*time.Hour).Format(time.RFC3339))
		require.False(t, math.IsNaN(pqFullObs[k]), "SOL 恢复后 bar %d 不得因 cs_ref 广播断裂而输出 NaN", i)
	}
	// 截断不变性（删除 > gapBar 未来行）：<= gapBar 的 observed 与 current 全部逐位不变。
	for k, vCut := range pqCutObs {
		assertBitEqual(t, pqFullObs[k], vCut)
		assertBitEqual(t, pqFullCur[k], pqCutCur[k])
	}
}
