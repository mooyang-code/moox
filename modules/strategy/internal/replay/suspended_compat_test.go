package replay

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
)

type suspendedSubjectClient struct {
	upstream.Client
	suspendedID string
}

func (c *suspendedSubjectClient) ListDatasetSubjects(ctx context.Context, spaceID, datasetID string) ([]frame.Subject, error) {
	subjects, err := c.Client.ListDatasetSubjects(ctx, spaceID, datasetID)
	if err != nil {
		return nil, err
	}
	out := make([]frame.Subject, len(subjects))
	for i, s := range subjects {
		if s.SubjectID == c.suspendedID {
			s.Suspended = true
		}
		out[i] = s
	}
	return out, nil
}

// 线上 View 回放、因子现算回放与策略池预热均不应受标的“当前停牌”标记影响，历史结果必须与未停牌时完全一致。
func TestOnlineReplayAndPoolWarmupIgnoreCurrentSuspendedFlag(t *testing.T) {
	ctx := context.Background()

	t.Run("view_replay", func(t *testing.T) {
		runOne := func(suspendB bool) (store.Replay, []store.ReplayBar) {
			repo := openStore(t)
			var cli upstream.Client = &fakeClient{marketType: "spot"}
			if suspendB {
				cli = &suspendedSubjectClient{Client: cli, suspendedID: "B"}
			}
			runner := &Runner{Store: repo, Client: cli, ChunkBars: 4, InitialEquity: 100}
			job := startReplay(t, repo, "view_susp", goldenDSLTop2, 8)
			runner.Execute(ctx, job)
			got, err := repo.GetReplay(ctx, "view_susp")
			require.NoError(t, err)
			require.Equal(t, store.ReplaySucceeded, got.Status)
			return got, barsOf(t, repo, "view_susp")
		}
		normalJob, normalBars := runOne(false)
		suspJob, suspBars := runOne(true)
		require.Equal(t, normalJob.MetricsJSON, suspJob.MetricsJSON)
		require.Equal(t, len(normalBars), len(suspBars))
		for i := range normalBars {
			require.Equal(t, normalBars[i].TargetsJSON, suspBars[i].TargetsJSON)
			require.Equal(t, normalBars[i].Equity, suspBars[i].Equity)
		}
	})

	t.Run("compute_replay", func(t *testing.T) {
		runOne := func(suspendB bool) (store.Replay, []store.ReplayBar) {
			repo := openStore(t)
			base := &fakeClient{marketType: "spot"}
			var cli upstream.Client = base
			if suspendB {
				cli = &suspendedSubjectClient{Client: base, suspendedID: "B"}
			}
			eng := &fakeEngine{data: base}
			runner := &Runner{Store: repo, Client: cli, Engine: eng, ChunkBars: 4, InitialEquity: 100}
			job := startComputeReplay(t, repo, cli, "comp_susp", goldenDSLTop2, 8)
			runner.Execute(ctx, job)
			got, err := repo.GetReplay(ctx, "comp_susp")
			require.NoError(t, err)
			require.Equal(t, store.ReplaySucceeded, got.Status, "err=%s", got.Error)
			return got, barsOf(t, repo, "comp_susp")
		}
		normalJob, normalBars := runOne(false)
		suspJob, suspBars := runOne(true)
		require.Equal(t, normalJob.MetricsJSON, suspJob.MetricsJSON)
		require.Equal(t, len(normalBars), len(suspBars))
		for i := range normalBars {
			require.Equal(t, normalBars[i].TargetsJSON, suspBars[i].TargetsJSON)
			require.Equal(t, normalBars[i].Equity, suspBars[i].Equity)
		}
	})

	t.Run("pool_warmup", func(t *testing.T) {
		runOne := func(suspendB bool) PoolRunResult {
			var cli upstream.Client = &fakeClient{marketType: "spot"}
			if suspendB {
				cli = &suspendedSubjectClient{Client: cli, suspendedID: "B"}
			}
			member := memberDef(t, "a", "spot")
			pooled, cfg := buildPool(t, cli, []string{"ftask_a"}, "  allocation: {method: fixed, ratios: {a: 1}}\n  fees: {spot_bps: 10, swap_bps: 5}\n", member)
			res, err := RunPool(ctx, runOf(cli, pooled, cfg, 2, 10))
			require.NoError(t, err)
			return res
		}
		normalRes := runOne(false)
		suspRes := runOne(true)
		require.Equal(t, normalRes.Bars, suspRes.Bars)
		require.Equal(t, normalRes.State, suspRes.State)
	})
}
