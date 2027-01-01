package panel

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
)

func TestFillRuleResolution(t *testing.T) {
	require.Equal(t, FillPrevClose, DefaultFillRule("open"))
	require.Equal(t, FillPrevClose, DefaultFillRule("HIGH"))
	require.Equal(t, FillPrevClose, DefaultFillRule("low"))
	require.Equal(t, FillPrevClose, DefaultFillRule("close"))
	require.Equal(t, FillZero, DefaultFillRule("volume"))
	require.Equal(t, FillZero, DefaultFillRule("quote_volume"))
	require.Equal(t, FillZero, DefaultFillRule("trades"))
	require.Equal(t, FillZero, DefaultFillRule("taker_buy_quote_volume"))
	require.Equal(t, FillPrev, DefaultFillRule("funding_rate"))
	require.Equal(t, FillPrev, DefaultFillRule("adj_factor"))

	require.Equal(t, FillZero, ResolveFillRule("funding_rate", "zero"))
	require.Equal(t, FillPrev, ResolveFillRule("close", " PREV "))
	require.Equal(t, FillPrevClose, ResolveFillRule("custom_px", "prev_close"))
	require.Equal(t, FillZero, ResolveFillRule("volume", "unknown"))
}

func TestBuilderSparseFillAndTwoLayerPresence(t *testing.T) {
	keys := []exec.SeriesKey{
		{Subject: "BTC-USDT", Tag: "spot"},
		{Subject: "BTC-USDT", Tag: "swap"},
	}
	b, err := NewBuilder(Options{
		Times:          6,
		Pad:            2,
		Columns:        []string{"open", "close", "volume", "funding_rate", FilledColumn},
		Series:         keys,
		FillGaps:       true,
		HasCloseColumn: true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"open", "close", "volume", "funding_rate", FilledColumn}, b.Columns())
	require.Equal(t, keys, b.Series())

	spotIdx, ok := b.SeriesIndex(keys[0])
	require.True(t, ok)
	swapIdx, ok := b.SeriesIndex(keys[1])
	require.True(t, ok)

	// spot 有 t=1 和 t=4，内部 t=2,3 应填充，t=0 和 t=5 在 [firstReal,lastReal] 外保持缺失。
	require.NoError(t, b.AddRow(spotIdx, 1, []float64{100, 105, 50, 0.001, 99}, 105))
	require.NoError(t, b.AddRow(spotIdx, 4, []float64{110, 112, 80, 0.002, 99}, 112))
	// swap 仅有 t=2 和 t=3，验证同标的不同 series_tag 互相独立填充。
	require.NoError(t, b.AddRow(swapIdx, 2, []float64{200, 202, 10, -0.001, 0}, 202))
	require.NoError(t, b.AddRow(swapIdx, 3, []float64{205, 206, 20, -0.002, 0}, 206))

	built := b.Build()
	// t=0 和 t=5 两个网格时刻全市场无真实行。
	require.Equal(t, 2, built.EmptyGridPeriods)
	require.Equal(t, 2, built.Pad)
	require.Equal(t, 6, built.Times)

	// 外部留白与边界外：两层掩码均为 false。
	for _, ti := range []int{0, 5} {
		require.False(t, built.Panel.Present(spotIdx, ti+2))
		require.False(t, built.IsReal(spotIdx, ti))
	}
	// 真实行：两层掩码均为 true，is_filled 被强制写为 0。
	for _, ti := range []int{1, 4} {
		require.True(t, built.Panel.Present(spotIdx, ti+2))
		require.True(t, built.IsReal(spotIdx, ti))
		require.Equal(t, 0.0, built.Panel.Value(4, spotIdx, ti+2))
	}
	// 内部填充行 t=2,3：exec.Panel Present=true、is_filled=1，但 RealPresent=false。
	for _, ti := range []int{2, 3} {
		require.True(t, built.Panel.Present(spotIdx, ti+2))
		require.False(t, built.IsReal(spotIdx, ti))
		require.Equal(t, 105.0, built.Panel.Value(0, spotIdx, ti+2), "open 取上一期 close")
		require.Equal(t, 105.0, built.Panel.Value(1, spotIdx, ti+2), "close 取上一期 close")
		require.Equal(t, 0.0, built.Panel.Value(2, spotIdx, ti+2), "volume 填 0")
		require.Equal(t, 0.001, built.Panel.Value(3, spotIdx, ti+2), "funding_rate 取前值")
		require.Equal(t, 1.0, built.Panel.Value(4, spotIdx, ti+2), "is_filled 为 1")
	}
	// swap 的 t=1 与 t=4 未受 spot 影响。
	require.False(t, built.Panel.Present(swapIdx, 1+2))
	require.False(t, built.Panel.Present(swapIdx, 4+2))
	require.True(t, built.IsReal(swapIdx, 2))
	require.True(t, built.IsReal(swapIdx, 3))
}

func TestBuilderCloseColumnAbsentAndCloseZeroOverride(t *testing.T) {
	key := exec.SeriesKey{Subject: "ETH-USDT"}

	// 场景 1：close 不在面板列中，但源数据集含 close 列且 close 被覆盖为 FillZero：
	// 第 1 根填充行 open 应取 bar0 的 close=100，随后 nextClose 推进为 0，第 2 根填充行 open 应取 0。
	b, err := NewBuilder(Options{
		Times:          4,
		Columns:        []string{"open", FilledColumn},
		Series:         []exec.SeriesKey{key},
		FillGaps:       true,
		HasCloseColumn: true,
		CloseFillRule:  FillZero,
	})
	require.NoError(t, err)
	require.NoError(t, b.AddRow(0, 0, []float64{95, 0}, 100))
	require.NoError(t, b.AddRow(0, 3, []float64{108, 0}, 110))
	built := b.Build()
	require.Equal(t, 100.0, built.Panel.Value(0, 0, 1))
	require.Equal(t, 0.0, built.Panel.Value(0, 0, 2))
	require.Equal(t, 1.0, built.Panel.Value(1, 0, 1))
	require.Equal(t, 1.0, built.Panel.Value(1, 0, 2))
	require.False(t, built.IsReal(0, 1))
	require.False(t, built.IsReal(0, 2))

	// 场景 2：源数据集含 close 列且 bar0 的 close 为 NaN：FillPrevClose 必须传播 NaN，不退回 open 前值。
	bNaN, err := NewBuilder(Options{
		Times:          3,
		Columns:        []string{"open"},
		Series:         []exec.SeriesKey{key},
		FillGaps:       true,
		HasCloseColumn: true,
	})
	require.NoError(t, err)
	require.NoError(t, bNaN.AddRow(0, 0, []float64{95}, math.NaN()))
	require.NoError(t, bNaN.AddRow(0, 2, []float64{99}, 100))
	builtNaN := bNaN.Build()
	require.True(t, builtNaN.Panel.Present(0, 1))
	require.True(t, math.IsNaN(builtNaN.Panel.Value(0, 0, 1)))

	// 场景 3：源数据集不含 close 列（HasCloseColumn=false）：FillPrevClose 退回本列前值。
	bNoClose, err := NewBuilder(Options{
		Times:          3,
		Columns:        []string{"open"},
		Series:         []exec.SeriesKey{key},
		FillGaps:       true,
		HasCloseColumn: false,
	})
	require.NoError(t, err)
	require.NoError(t, bNoClose.AddRow(0, 0, []float64{95}, math.NaN()))
	require.NoError(t, bNoClose.AddRow(0, 2, []float64{99}, math.NaN()))
	builtNoClose := bNoClose.Build()
	require.Equal(t, 95.0, builtNoClose.Panel.Value(0, 0, 1))
}

func TestBuilderNoFillGapsMode(t *testing.T) {
	key := exec.SeriesKey{Subject: "SOL-USDT"}
	b, err := NewBuilder(Options{
		Times:          3,
		Columns:        []string{"close", FilledColumn},
		Series:         []exec.SeriesKey{key},
		FillGaps:       false,
		HasCloseColumn: true,
	})
	require.NoError(t, err)
	require.NoError(t, b.AddRow(0, 0, []float64{50, 0}, 50))
	require.NoError(t, b.AddRow(0, 2, []float64{55, 0}, 55))
	built := b.Build()
	require.False(t, built.Panel.Present(0, 1))
	require.False(t, built.IsReal(0, 1))
	require.True(t, math.IsNaN(built.Panel.Value(0, 0, 1)))
	require.Equal(t, 1, built.EmptyGridPeriods)
}

func TestBuilderAddRunMatchesSparseObservedCrossSection(t *testing.T) {
	// 验证 AddRun（线上 serieswindow.View 路径）与 AddRow+FillGaps（离线 Parquet/CSV 路径）
	// 产出的 exec.Panel、RealPresent 与 observed 截面因子结果逐位一致。
	spec := `
cross_section_history: observed
output: cs_rank(ts_mean(close, 3)) + 0.1 * is_filled
`
	f, err := factorexpr.Compile(spec)
	require.NoError(t, err)
	prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
		{Key: "f1", FactorID: "f1", Factor: f, Universe: "observed"},
	})
	require.NoError(t, err)

	keys := []exec.SeriesKey{{Subject: "A"}, {Subject: "B"}, {Subject: "C"}}

	// 1. 稀疏路径（B 在 t=2 缺失，由 FillGaps 填成 t=1 的 close=202）
	sparse, err := NewBuilder(Options{
		Times:          5,
		Columns:        prog.Columns,
		Series:         keys,
		FillGaps:       true,
		HasCloseColumn: true,
	})
	require.NoError(t, err)
	// A: t=0..4 完整 [100, 101, 102, 103, 104]
	// B: t=0,1,3,4 [200, 202, _, 204, 205]（t=2 缺失 -> 填 202）
	// C: t=0..2 [300, 305, 310]（t=3,4 已下架）
	colVals := func(closeVal float64) []float64 {
		out := make([]float64, len(prog.Columns))
		for i, c := range prog.Columns {
			if c == "close" {
				out[i] = closeVal
			}
		}
		return out
	}
	for ti, v := range []float64{100, 101, 102, 103, 104} {
		require.NoError(t, sparse.AddRow(0, ti, colVals(v), v))
	}
	require.NoError(t, sparse.AddRow(1, 0, colVals(200), 200))
	require.NoError(t, sparse.AddRow(1, 1, colVals(202), 202))
	require.NoError(t, sparse.AddRow(1, 3, colVals(204), 204))
	require.NoError(t, sparse.AddRow(1, 4, colVals(205), 205))
	for ti, v := range []float64{300, 305, 310} {
		require.NoError(t, sparse.AddRow(2, ti, colVals(v), v))
	}
	builtSparse := sparse.Build()

	// 2. 连续段路径（模拟 seriesstore 已填完的连续数据）
	runB, err := NewBuilder(Options{
		Times:   5,
		Columns: prog.Columns,
		Series:  keys,
	})
	require.NoError(t, err)
	makeCols := func(closes []float64) [][]float64 {
		out := make([][]float64, len(prog.Columns))
		for i, c := range prog.Columns {
			if c == "close" {
				out[i] = closes
			}
		}
		return out
	}
	require.NoError(t, runB.AddRun(0, 0, makeCols([]float64{100, 101, 102, 103, 104}), []bool{false, false, false, false, false}))
	require.NoError(t, runB.AddRun(1, 0, makeCols([]float64{200, 202, 202, 204, 205}), []bool{false, false, true, false, false}))
	require.NoError(t, runB.AddRun(2, 0, makeCols([]float64{300, 305, 310}), []bool{false, false, false}))
	builtRun := runB.Build()

	// 断言两层存在掩码与面板全部单元逐位一致。
	require.Equal(t, builtSparse.RealPresent, builtRun.RealPresent)
	require.Equal(t, builtSparse.EmptyGridPeriods, builtRun.EmptyGridPeriods)
	for s := range keys {
		for ti := 0; ti < 5; ti++ {
			require.Equal(t, builtSparse.Panel.Present(s, ti), builtRun.Panel.Present(s, ti))
			for c := range prog.Columns {
				v1 := builtSparse.Panel.Value(c, s, ti)
				v2 := builtRun.Panel.Value(c, s, ti)
				if math.IsNaN(v1) {
					require.True(t, math.IsNaN(v2))
				} else {
					require.Equal(t, math.Float64bits(v1), math.Float64bits(v2))
				}
			}
		}
	}

	opts := exec.Options{Start: 2, End: 4, Workers: 1, PresentOnly: map[string]bool{"observed": true}}
	resSparse, err := exec.Run(context.Background(), prog, builtSparse.Panel, opts)
	require.NoError(t, err)
	resRun, err := exec.Run(context.Background(), prog, builtRun.Panel, opts)
	require.NoError(t, err)

	for s := range keys {
		for ti := 2; ti <= 4; ti++ {
			v1 := resSparse.Value(0, s, ti)
			v2 := resRun.Value(0, s, ti)
			if math.IsNaN(v1) {
				require.True(t, math.IsNaN(v2))
			} else {
				require.Equal(t, math.Float64bits(v1), math.Float64bits(v2))
			}
		}
	}
	// B 在 t=2 是内部填充行：Panel.Present=true 参与截面排名，但 IsReal=false 不应作为独立结果行输出。
	require.True(t, builtSparse.Panel.Present(1, 2))
	require.False(t, builtSparse.IsReal(1, 2))
	// Out-of-bounds IsReal returns false cleanly.
	require.False(t, builtSparse.IsReal(-1, 0))
	require.False(t, builtSparse.IsReal(0, 99))
}
