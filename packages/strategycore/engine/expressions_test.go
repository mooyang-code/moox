package engine

import (
	"math"
	"testing"
)

// zscore 与样本的量级无关：极大或极小的有限值不能因为中间量溢出或下溢而全部变成 0。
func TestZScoreIsScaleInvariant(t *testing.T) {
	sample := []uint32{0, 1, 2}
	out := make([]float64, 3)
	for _, scale := range []float64{1, 1e160, 1e300, 1e-160} {
		denseZScore(sample, []float64{1 * scale, 2 * scale, 3 * scale}, out)
		if math.Abs(out[0]+math.Sqrt(1.5)) > 1e-9 || math.Abs(out[1]) > 1e-9 || math.Abs(out[2]-math.Sqrt(1.5)) > 1e-9 {
			t.Fatalf("量级 %g 下 denseZScore 不符：%v", scale, out)
		}
	}
	denseZScore(sample, []float64{1e160, 1e160, 1e160}, out)
	if out[0] != 0 || out[1] != 0 || out[2] != 0 {
		t.Fatalf("零方差应为 0：%v", out)
	}
	denseZScore(sample, []float64{math.Inf(1), 1, 2}, out)
	if !math.IsNaN(out[1]) {
		t.Fatalf("含非有限值的样本不能产生有限分数：%v", out)
	}
}
