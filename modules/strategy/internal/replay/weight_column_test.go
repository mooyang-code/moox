package replay

import (
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/trigger"
	"github.com/stretchr/testify/require"
)

// 端到端回放验证 weight.method: column：按列比例配权在回放链路里正确解析必需列并产出精确比例权重。
func TestReplayWeightColumnEndToEnd(t *testing.T) {
	dslYAML := `name: replay_weight_column
rules:
  - id: r
    type: rank
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column, column: close }
portfolio:
  max_missing: 1
`
	repo := openStore(t)
	client := &fakeClient{marketType: "spot"}
	job := startReplay(t, repo, "r_col", dslYAML, 3)
	(&Runner{Store: repo, Client: client, ChunkBars: 2, InitialEquity: 100}).Execute(context.Background(), job)

	done, err := repo.GetReplay(context.Background(), "r_col")
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)

	bars := barsOf(t, repo, "r_col")
	require.Len(t, bars, 3)
	targets, err := trigger.DecodeTargets(bars[0].TargetsJSON)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	// A 和 B 价格不同，按 close 列配权必然不等权（区别于 equal 的 0.5/0.5）。
	require.NotEqual(t, targets[0].TargetWeight, targets[1].TargetWeight)
	require.NotEqual(t, "0", targets[0].TargetWeight)
	require.NotEqual(t, "0", targets[1].TargetWeight)
}
