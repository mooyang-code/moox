package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/stretchr/testify/require"
)

func TestEstimateChunkMemoryGrowsWithPeriodsAndIgnoresUncompilable(t *testing.T) {
	factors := []domain.FactorDef{
		testPipelineFactor("short", domain.FactorTypeTimeSeries, 5, false),
		testPipelineFactor("long", domain.FactorTypeTimeSeries, 200, false),
	}
	one, err := EstimateChunkMemory(domain.AsMembers(factors...), nil, 500, 1, 6)
	require.NoError(t, err)
	many, err := EstimateChunkMemory(domain.AsMembers(factors...), nil, 500, 500, 6)
	require.NoError(t, err)
	require.Positive(t, one.Total())
	require.Greater(t, many.Total(), one.Total())
	require.Greater(t, many.Assemble, one.Assemble)
	// 回看窗口是常驻的列式窗口，不再计入读取；读取项只随目标周期数增长（目标区间的行）。
	require.Equal(t, int64(500*1*(2+6))*frameCellBytes, one.Read)
	require.Equal(t, int64(500*500*(2+6))*frameCellBytes, many.Read)
	// 回看 200 的节点要在 200 期窗口上计算：实时一期的计算内存也不小。
	require.Greater(t, one.Compute, int64(500*199*8))

	broken := domain.FactorDef{FactorID: "broken", Spec: "output: nope(close)\n"}
	withBroken, err := EstimateChunkMemory(domain.AsMembers(append(factors, broken)...), nil, 500, 500, 6)
	require.NoError(t, err)
	require.Equal(t, many, withBroken)
	empty, err := EstimateChunkMemory(domain.AsMembers(broken), nil, 500, 500, 6)
	require.NoError(t, err)
	require.Zero(t, empty.Total())
}

// 内存估算与执行同一口径（审查 FA1）：默认 ema(span=20) 固定成员按自己参数下的 208 根网格估算，不是定义按 warmup 上限的
// 50000 根；可变成员没给快照时仍按最坏情况。
func TestEstimateChunkMemoryUsesPlanLookback(t *testing.T) {
	ema := domain.MustDefinition("ema", "ema", "params:\n  span: {type: int, min: 2, max: 4825, default: 20}\n  warmup: {type: int, min: 0, max: 50000, default: 0}\noutput: ema(close, span, warmup)\n")
	fixed := domain.MemberDef{Key: "ema", Factor: ema, Kind: domain.MemberKindFixed, Params: map[string]float64{"span": 20, "warmup": 0}}
	got, err := EstimateChunkMemory([]domain.MemberDef{fixed}, nil, 500, 1, 0)
	require.NoError(t, err)
	program, err := newProgram([]domain.MemberDef{fixed}, "")
	require.NoError(t, err)
	want, err := exec.EstimateMemory(program, nil, 500, 208, 207, 207)
	require.NoError(t, err)
	require.Equal(t, want.Total(), got.Compute, "网格是 208 根")

	variable := fixed
	variable.Kind = domain.MemberKindVar
	worst, err := EstimateChunkMemory([]domain.MemberDef{variable}, nil, 500, 1, 0)
	require.NoError(t, err)
	require.Greater(t, worst.Compute, 100*got.Compute, "可变成员没给快照时按 50000 根")
}

// 可变成员给了快照：网格仍按定义的最坏回看（与执行建网格相同），节点的需求区间按快照里出现过的取值（默认值与每个覆盖标的）。
func TestEstimateChunkMemoryUsesSnapshotValues(t *testing.T) {
	mean := domain.MustDefinition("pmean", "pmean", "params:\n  w: {type: int, min: 2, max: 400, default: 10}\noutput: ts_mean(abs(close), w)\n")
	tuned := domain.MemberDef{Key: "m", Factor: mean, Kind: domain.MemberKindVar}
	worst, err := EstimateChunkMemory([]domain.MemberDef{tuned}, nil, 500, 10, 0)
	require.NoError(t, err)
	snapshot := map[string]domain.ParamSnapshot{"m": {"w": {Default: 10, Overrides: map[string]float64{"BTC": 30}}}}
	got, err := EstimateChunkMemory([]domain.MemberDef{tuned}, snapshot, 500, 10, 0)
	require.NoError(t, err)
	require.Less(t, got.Compute, worst.Compute)

	program, err := newProgram([]domain.MemberDef{tuned}, "")
	require.NoError(t, err)
	values := map[string][]float64{factorexpr.ParamSlot(tuned.ProgramKey(""), "w"): {10, 30}}
	want, err := exec.EstimateMemory(program, values, 500, 399+10, 399, 408)
	require.NoError(t, err)
	require.Equal(t, want.Total(), got.Compute)
}

func TestMaxPeriodsWithinNarrowsAndRejects(t *testing.T) {
	factors := []domain.FactorDef{testPipelineFactor("mean", domain.FactorTypeTimeSeries, 20, false)}
	full, err := EstimateChunkMemory(domain.AsMembers(factors...), nil, 500, 500, 6)
	require.NoError(t, err)
	got, err := MaxPeriodsWithin(domain.AsMembers(factors...), 500, 6, 500, full.Total())
	require.NoError(t, err)
	require.Equal(t, 500, got, "预算足够时不收窄")
	got, err = MaxPeriodsWithin(domain.AsMembers(factors...), 500, 6, 500, full.Total()/4)
	require.NoError(t, err)
	require.Less(t, got, 500)
	require.Positive(t, got)
	at, err := EstimateChunkMemory(domain.AsMembers(factors...), nil, 500, got, 6)
	require.NoError(t, err)
	require.LessOrEqual(t, at.Total(), full.Total()/4)
	next, err := EstimateChunkMemory(domain.AsMembers(factors...), nil, 500, got+1, 6)
	require.NoError(t, err)
	require.Greater(t, next.Total(), full.Total()/4, "取的是最大的可行周期数")
	_, err = MaxPeriodsWithin(domain.AsMembers(factors...), 500, 6, 500, 1024)
	require.ErrorIs(t, err, ErrMemoryBudget)
	got, err = MaxPeriodsWithin(domain.AsMembers(factors...), 500, 6, 500, 0)
	require.NoError(t, err)
	require.Equal(t, 500, got, "不限制")
}

// 实时周期估算超限：本期全部因子按计算失败处理，不尝试执行。
func TestComputeRejectsPeriodOverMemoryBudget(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	factor := testPipelineFactor("mean", domain.FactorTypeTimeSeries, 3, false)
	plan := computePlan(target, []domain.FactorDef{factor}, []string{"BTC", "ETH"})
	computation, err := newComputeRunner(Config{MaxMemory: 64}).Compute(context.Background(), plan, framesForBars(plan.Available, target, 3))
	require.NoError(t, err)
	require.ErrorIs(t, computation.Results[factor.FactorID]["BTC"].Err, ErrMemoryBudget)
	require.Equal(t, "degraded", computation.FactorStates[factor.FactorID].Status)

	computation, err = newComputeRunner(Config{MaxMemory: 1 << 30}).Compute(context.Background(), plan, framesForBars(plan.Available, target, 3))
	require.NoError(t, err)
	require.NoError(t, computation.Results[factor.FactorID]["BTC"].Err)
}

// 读取之前的预检：实时周期超限时不读取，本期全部因子按计算失败上报；补算超限以资源错误失败。
func TestRunPrechecksMemoryBeforeReading(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	subjects := []string{"BTC", "ETH"}
	clock := periodclock.Continuous{}
	store := newMemoryStorage(subjects, target, 10)
	runner := NewRunner(store, store.data(), clock, Config{MaxMemory: 64})
	plan, err := BuildLivePlan(clock, e2eLiveInput(target, subjects, []domain.FactorDef{e2eMean()}))
	require.NoError(t, err)
	outcome, err := runner.Run(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, "degraded", outcome.Status)
	require.Equal(t, 0, store.reads)
	require.Len(t, store.markers, 1)
	require.Equal(t, "degraded", store.markers[0].Factors[0].Status)

	recalc := plan
	recalc.Mode, recalc.TargetStart, recalc.TargetEnd, recalc.FrozenUniverse = ModeRecalc, target.Add(-5*time.Minute), target.Add(time.Minute), true
	_, err = runner.Run(context.Background(), recalc)
	require.ErrorIs(t, err, ErrMemoryBudget)
	require.Equal(t, 0, store.reads)
}

func TestCountSeriesCountsTags(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	loaded := framesForBars([]string{"BTC", "ETH"}, target, 2)
	loaded.Frames["BTC"].Rows = append(loaded.Frames["BTC"].Rows, []any{target, "venue:okx", 1.0})
	loaded = withView(t, loaded)
	require.Equal(t, 4, countSeries([]string{"BTC", "ETH", "SOL"}, loaded.View), "BTC 两个标签、ETH 一个、SOL 没有行按 1 条")
}
