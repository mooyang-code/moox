package snapshot

import (
	"bytes"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
)

type rawTestBarRecord struct {
	BarStart  int64    `parquet:"bar_start"`
	SubjectID string   `parquet:"subject_id"`
	SeriesTag string   `parquet:"series_tag"`
	Close     *float64 `parquet:"close,optional"`
	Open      *float64 `parquet:"open,optional"`
	Volume    *float64 `parquet:"volume,optional"`
	AllNull   *float64 `parquet:"all_null,optional"`
}

func ptrF64(v float64) *float64 { return &v }

func writeRawTestParquet(t *testing.T, path string, rows []rawTestBarRecord) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	w := parquet.NewGenericWriter[rawTestBarRecord](f)
	_, err = w.Write(rows)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
}

func assertLoadedPanelsBitExact(t *testing.T, cols []string, want, got *LoadedPanel) {
	t.Helper()
	require.Equal(t, want.Times, got.Times)
	require.Equal(t, want.Built.Pad, got.Built.Pad)
	require.Equal(t, want.Built.Times, got.Built.Times)
	require.Equal(t, want.Built.EmptyGridPeriods, got.Built.EmptyGridPeriods)
	require.Equal(t, want.Built.RealPresent, got.Built.RealPresent)

	wp, gp := want.Built.Panel, got.Built.Panel
	require.Equal(t, wp.Series(), gp.Series())
	numS := len(wp.Series())
	totalT := want.Built.Times + want.Built.Pad
	for _, cname := range cols {
		wc, wok := wp.ColumnIndex(cname)
		gc, gok := gp.ColumnIndex(cname)
		require.True(t, wok, "want missing col %s", cname)
		require.True(t, gok, "got missing col %s", cname)
		require.Equal(t, wc, gc)
	}
	for s := 0; s < numS; s++ {
		for ti := 0; ti < totalT; ti++ {
			require.Equal(t, wp.Present(s, ti), gp.Present(s, ti), "Present mismatch s=%d t=%d", s, ti)
			require.Equal(t, wp.Filled(s, ti), gp.Filled(s, ti), "Filled mismatch s=%d t=%d", s, ti)
			for c := range cols {
				wv := wp.Value(c, s, ti)
				gv := gp.Value(c, s, ti)
				if math.IsNaN(wv) {
					require.True(t, math.IsNaN(gv), "expected NaN at c=%d s=%d t=%d, got %v", c, s, ti, gv)
				} else {
					require.Equal(t, math.Float64bits(wv), math.Float64bits(gv), "float bits mismatch c=%d s=%d t=%d", c, s, ti)
				}
			}
		}
	}
}

func testStreamingDatasetManifest(file string, closeFill panel.FillRule) DatasetManifest {
	return DatasetManifest{
		DatasetID:      "ds_stream",
		MarketType:     "swap",
		Bar:            "1h",
		File:           file,
		HasCloseColumn: true,
		Columns: []ColumnSchema{
			{Name: "all_null", Type: ColumnTypeDouble, Fill: panel.FillPrev},
			{Name: "close", Type: ColumnTypeDouble, Fill: closeFill},
			{Name: "open", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
			{Name: "volume", Type: ColumnTypeDouble, Fill: panel.FillZero},
		},
	}
}

func TestTwoPassStreamingPanelLoaderParityAndEdgeCases(t *testing.T) {
	t0 := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	subjects := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT"}
	const numSteps = 36

	var ordered []rawTestBarRecord
	for step := 0; step < numSteps; step++ {
		// 跳过 step == 10 的全市场行以同时测试等距网格 EmptyGridPeriods 与 ObservedGrid 跳空语义。
		if step == 10 {
			continue
		}
		barMS := t0.Add(time.Duration(step) * time.Hour).UnixMilli()
		for si, subj := range subjects {
			// 为 ETH 留内部缺口（step 5, 6），并在 step 4 写入真实 close=244.5, open=240.0；
			// 为 SOL 在 step 14 写 NULL close，并在 step 15 留缺口以验证 NaN 传播。
			if si == 1 && (step == 5 || step == 6) {
				continue
			}
			if si == 2 && step == 15 {
				continue
			}
			cVal := ptrF64(float64(100*(si+1)) + float64(step)*1.25)
			if si == 1 && step == 4 {
				cVal = ptrF64(244.5)
			}
			if si == 2 && step == 14 {
				cVal = nil
			}
			oVal := ptrF64(float64(100*(si+1)) + float64(step)*1.25 - 2.0)
			if si == 1 && step == 4 {
				oVal = ptrF64(240.0)
			}
			vVal := ptrF64(float64(1000*(si+1) + step*10))
			ordered = append(ordered, rawTestBarRecord{
				BarStart:  barMS,
				SubjectID: subj,
				SeriesTag: "swap",
				Close:     cVal,
				Open:      oVal,
				Volume:    vVal,
				AllNull:   nil,
			})
		}
	}

	dir := t.TempDir()
	sortedPath := filepath.Join(dir, "sorted.parquet")
	shuffledPath := filepath.Join(dir, "shuffled.parquet")
	writeRawTestParquet(t, sortedPath, ordered)

	shuffled := append([]rawTestBarRecord(nil), ordered...)
	rng := rand.New(rand.NewPCG(20270102, 99))
	rng.Shuffle(len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})
	writeRawTestParquet(t, shuffledPath, shuffled)

	dsSorted := testStreamingDatasetManifest("sorted.parquet", panel.FillPrevClose)
	dsShuffled := testStreamingDatasetManifest("shuffled.parquet", panel.FillPrevClose)

	// 1. 乱序行 vs 有序行（含裁剪掉显式 close 列、保留空列 all_null 与虚拟列 is_filled）100% 逐位一致。
	prunedOpts := PanelLoadOptions{
		Columns:      []string{"open", "volume", "all_null", panel.FilledColumn},
		Pad:          4,
		FillGaps:     true,
		ObservedGrid: false,
	}
	wantPruned, err := LoadDatasetPanelFromSources(dsSorted, []PanelParquetSource{{Path: sortedPath, Dataset: dsSorted}}, prunedOpts)
	require.NoError(t, err)
	gotShuffled, err := LoadDatasetPanelFromSources(dsShuffled, []PanelParquetSource{{Path: shuffledPath, Dataset: dsShuffled}}, prunedOpts)
	require.NoError(t, err)
	assertLoadedPanelsBitExact(t, prunedOpts.Columns, wantPruned, gotShuffled)

	// 核验裁剪掉 close 列时，open（FillPrevClose）在缺口 step=5,6 处严格按 step=4 的真实 close=244.5 填充（绝不退回 open=240.0）！
	ethIdx, ok := gotShuffled.Built.Panel.SeriesIndex(gotShuffled.Built.Panel.Series()[1])
	require.True(t, ok)
	require.Equal(t, "ETH-USDT", gotShuffled.Built.Panel.Series()[ethIdx].Subject)
	openCol, _ := gotShuffled.Built.Panel.ColumnIndex("open")
	volCol, _ := gotShuffled.Built.Panel.ColumnIndex("volume")
	nullCol, _ := gotShuffled.Built.Panel.ColumnIndex("all_null")
	filledCol, _ := gotShuffled.Built.Panel.ColumnIndex(panel.FilledColumn)
	pad := prunedOpts.Pad

	require.True(t, gotShuffled.Built.IsReal(ethIdx, 4))
	require.Equal(t, 240.0, gotShuffled.Built.Panel.Value(openCol, ethIdx, 4+pad))
	require.Equal(t, 0.0, gotShuffled.Built.Panel.Value(filledCol, ethIdx, 4+pad))
	for _, gapStep := range []int{5, 6} {
		require.False(t, gotShuffled.Built.IsReal(ethIdx, gapStep))
		require.True(t, gotShuffled.Built.Panel.Filled(ethIdx, gapStep+pad))
		require.Equal(t, 244.5, gotShuffled.Built.Panel.Value(openCol, ethIdx, gapStep+pad))
		require.Equal(t, 0.0, gotShuffled.Built.Panel.Value(volCol, ethIdx, gapStep+pad))
		require.Equal(t, 1.0, gotShuffled.Built.Panel.Value(filledCol, ethIdx, gapStep+pad))
		require.True(t, math.IsNaN(gotShuffled.Built.Panel.Value(nullCol, ethIdx, gapStep+pad)))
	}

	// 核验 SOL 在 step=14 的 NULL close 在 step=15 缺口处正确向 FillPrevClose 列传播 NaN。
	solIdx := 2
	require.Equal(t, "SOL-USDT", gotShuffled.Built.Panel.Series()[solIdx].Subject)
	require.False(t, gotShuffled.Built.IsReal(solIdx, 15))
	require.True(t, math.IsNaN(gotShuffled.Built.Panel.Value(openCol, solIdx, 15+pad)))

	// 核验 CloseFillRule == FillZero 且裁剪 close 列时：第 1 个缺口取 prevClose=244.5，第 2 个连续缺口推进为 0。
	dsCloseZero := testStreamingDatasetManifest("shuffled.parquet", panel.FillZero)
	gotCloseZero, err := LoadDatasetPanelFromSources(dsCloseZero, []PanelParquetSource{{Path: shuffledPath, Dataset: dsCloseZero}}, prunedOpts)
	require.NoError(t, err)
	require.Equal(t, 244.5, gotCloseZero.Built.Panel.Value(openCol, ethIdx, 5+pad))
	require.Equal(t, 0.0, gotCloseZero.Built.Panel.Value(openCol, ethIdx, 6+pad))

	// 2. ObservedGrid=true 模式下乱序与有序完全一致，且跳过无真实行的 step=10。
	obsOpts := PanelLoadOptions{
		Columns:      []string{"close", "open", "volume", "all_null"},
		Pad:          2,
		FillGaps:     true,
		ObservedGrid: true,
	}
	wantObs, err := LoadDatasetPanelFromSources(dsSorted, []PanelParquetSource{{Path: sortedPath, Dataset: dsSorted}}, obsOpts)
	require.NoError(t, err)
	gotObs, err := LoadDatasetPanelFromSources(dsShuffled, []PanelParquetSource{{Path: shuffledPath, Dataset: dsShuffled}}, obsOpts)
	require.NoError(t, err)
	require.Len(t, gotObs.Times, numSteps-1)
	assertLoadedPanelsBitExact(t, obsOpts.Columns, wantObs, gotObs)

	// 3. 纯内存 io.ReaderAt + 双源 [MinBarStartMS, MaxBarStartMS) 无缝拼接（模拟研究段磁盘 + 加密封存段内存解密）逐位恒等。
	rawShuffledBytes, err := os.ReadFile(shuffledPath)
	require.NoError(t, err)
	memLoaded, err := LoadDatasetPanelFromSources(dsShuffled, []PanelParquetSource{{
		ReaderAt: bytes.NewReader(rawShuffledBytes),
		Size:     int64(len(rawShuffledBytes)),
		Dataset:  dsShuffled,
	}}, prunedOpts)
	require.NoError(t, err)
	assertLoadedPanelsBitExact(t, prunedOpts.Columns, wantPruned, memLoaded)

	sealMS := t0.Add(18 * time.Hour).UnixMilli()
	stitchedLoaded, err := LoadDatasetPanelFromSources(dsSorted, []PanelParquetSource{
		{
			Path:          sortedPath,
			Dataset:       dsSorted,
			MaxBarStartMS: &sealMS,
		},
		{
			ReaderAt:      bytes.NewReader(rawShuffledBytes),
			Size:          int64(len(rawShuffledBytes)),
			Dataset:       dsShuffled,
			MinBarStartMS: &sealMS,
		},
	}, prunedOpts)
	require.NoError(t, err)
	assertLoadedPanelsBitExact(t, prunedOpts.Columns, wantPruned, stitchedLoaded)

	// 4. 重复 (bar_start, subject_id, series_tag) 主键（即使跨 1024 行批次且乱序）必须立即报错拦截。
	var withDup []rawTestBarRecord
	for step := 0; step < 400; step++ {
		barMS := t0.Add(time.Duration(step) * time.Hour).UnixMilli()
		for si, subj := range subjects {
			withDup = append(withDup, rawTestBarRecord{
				BarStart:  barMS,
				SubjectID: subj,
				SeriesTag: "swap",
				Close:     ptrF64(float64(100 + si + step)),
				Open:      ptrF64(float64(99 + si + step)),
				Volume:    ptrF64(1000),
			})
		}
	}
	// 插入一条与首行完全相同 (bar_start, subject_id, series_tag) 的重复记录在末尾（间隔 > 1024 行）。
	dupRow := withDup[0]
	dupRow.Close = ptrF64(999999)
	withDup = append(withDup, dupRow)
	dupPath := filepath.Join(dir, "dup.parquet")
	writeRawTestParquet(t, dupPath, withDup)

	dsDup := testStreamingDatasetManifest("dup.parquet", panel.FillPrevClose)
	_, err = LoadDatasetPanelFromSources(dsDup, []PanelParquetSource{{Path: dupPath, Dataset: dsDup}}, prunedOpts)
	require.ErrorContains(t, err, "行情行主键重复")
}
