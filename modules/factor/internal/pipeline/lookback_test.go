package pipeline

import (
	"testing"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestPlanLookbackUsesFixedParamsUnlessSnapshotGiven(t *testing.T) {
	ema := domain.MustDefinition("ema", "ema", "params:\n  span: {type: int, min: 2, max: 4825, default: 20}\n  warmup: {type: int, min: 0, max: 50000, default: 0}\noutput: ema(close, span, warmup)\n")
	fixed := domain.MemberDef{Key: "ema", Factor: ema, Kind: domain.MemberKindFixed, Params: map[string]float64{"span": 20, "warmup": 0}}
	members := []domain.MemberDef{fixed}

	// 固定成员按自己的参数备数据。
	require.Equal(t, 208, planLookback(members, nil))
	// 试算把请求参数作为快照传给固定成员：参数可能比成员自己的长，按定义的最坏情况。
	snapshot := map[string]domain.ParamSnapshot{"ema": {"span": {Default: 100}}}
	require.Equal(t, 50000, planLookback(members, snapshot))
	// 可变成员一律按最坏情况。
	variable := fixed
	variable.Kind = domain.MemberKindVar
	require.Equal(t, 50000, planLookback([]domain.MemberDef{variable}, nil))
	require.Equal(t, 1, planLookback(nil, nil))
}
