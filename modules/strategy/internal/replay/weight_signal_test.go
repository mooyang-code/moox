package replay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/trigger"
	"github.com/stretchr/testify/require"
)

// TestReplayWeightSignalEndToEnd 验证 weight.method: signal 在完整回放链路（含多空配对、非对称连续信号、
// 跨期翻号、单侧全非正留现金、cap 封顶与次根开盘成交）中的端到端行为与 summary_json.notes 落盘。
func TestReplayWeightSignalEndToEnd(t *testing.T) {
	dslYAML := `name: replay_weight_signal
market: { select: swap, prefer: swap }
rules:
  - id: long_sig
    type: rank
    side: long
    score: "alpha"
    select: { top: 10000 }
    weight: { total: 0.5, method: signal, cap: 0.4 }
  - id: short_sig
    type: rank
    side: short
    score: "alpha"
    select: { bottom: 10000 }
    weight: { total: 0.5, method: signal, cap: 0.4 }
portfolio:
  leverage: 1
  max_missing: 1
`
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// 每根动态信号：
	// step 0: A=+3, B=+1, C=-4 -> 多头 A=+0.375, B=+0.125；空头仅 C 负且 cap=0.4 -> C=-0.4（落盘 cap 留现金 note）
	// step 1: A=-3, B=-1, C=+4 -> 跨期翻号：多头仅 C=+0.4（cap），空头 A=-0.375, B=-0.125
	// step 2: A=-2, B=-2, C=0  -> 多头全非正留现金（落盘“不大于 0”note），空头 A=-0.25, B=-0.25
	// step 3: A=+2, B=+2, C=-2 -> 无单标的超 cap：多头 A=+0.25, B=+0.25；空头仅 C=-0.4（cap）
	alphas := []map[string]float64{
		{"A-USDT": 3, "B-USDT": 1, "C-USDT": -4},
		{"A-USDT": -3, "B-USDT": -1, "C-USDT": 4},
		{"A-USDT": -2, "B-USDT": -2, "C-USDT": 0},
		{"A-USDT": 2, "B-USDT": 2, "C-USDT": -2},
		{"A-USDT": 2, "B-USDT": 2, "C-USDT": -2},
	}
	client := &pr1aRichClient{
		marketType: "swap",
		bar:        "1h",
		subjects:   []string{"A-USDT", "B-USDT", "C-USDT"},
		columns:    []string{"open", "close", "alpha"},
		origin:     start,
		days:       5,
		stepDur:    time.Hour,
		valueFn: func(subject string, step int) map[string]float64 {
			idx := min(step, len(alphas)-1)
			base := 100.0 + float64(step)
			if subject == "C-USDT" {
				base = 100.0 - float64(step)*0.5
			}
			return map[string]float64{"open": base - 0.2, "close": base, "alpha": alphas[idx][subject]}
		},
	}

	repo := openStore(t)
	strategy, err := dsl.Parse([]byte(dslYAML))
	require.NoError(t, err)
	tasks := map[string]store.ReplayTask{
		"swap": {FactorTaskID: "ftask_sig", DatasetID: "dataset_sig", ViewGeneration: "idx"},
	}
	resolved, _, err := input.Resolve(context.Background(), client, "crypto", input.TaskIDs(map[string]string{"swap": "ftask_sig"}), strategy)
	require.NoError(t, err)

	job := store.Replay{
		ReplayID:    "r_sig",
		DSLYaml:     dslYAML,
		DSLHash:     dsl.Hash([]byte(dslYAML)),
		Calendar:    resolved.Calendar,
		Bar:         resolved.Bar,
		SpaceID:     "crypto",
		Tasks:       tasks,
		FillMode:    store.ReplayFillNextOpen,
		StartTime:   start,
		EndTime:     start.Add(4 * time.Hour),
		SwapFeeBps:  5,
		SlippageBps: 5,
		Factors:     resolved.Factors,
		CreatedAt:   start,
	}
	require.NoError(t, repo.CreateReplay(context.Background(), job))
	claimed, found, err := repo.ClaimNextReplay(context.Background(), start)
	require.NoError(t, err)
	require.True(t, found)

	(&Runner{Store: repo, Client: client, ChunkBars: 2, InitialEquity: 100}).Execute(context.Background(), claimed)

	done, err := repo.GetReplay(context.Background(), "r_sig")
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)

	bars := barsOf(t, repo, "r_sig")
	require.Len(t, bars, 4)

	decodeMap := func(bar store.ReplayBar) map[string]string {
		targets, decErr := trigger.DecodeTargets(bar.TargetsJSON)
		require.NoError(t, decErr)
		got := make(map[string]string, len(targets))
		for _, tgt := range targets {
			got[tgt.InstrumentID] = tgt.TargetWeight
		}
		return got
	}
	summaryNotes := func(bar store.ReplayBar) []string {
		var s struct {
			Decision struct {
				Notes []string `json:"notes"`
			} `json:"decision"`
		}
		require.NoError(t, json.Unmarshal([]byte(bar.SummaryJSON), &s))
		return s.Decision.Notes
	}

	require.Equal(t, map[string]string{"A-USDT": "0.375", "B-USDT": "0.125", "C-USDT": "-0.4"}, decodeMap(bars[0]))
	require.NotEmpty(t, summaryNotes(bars[0]))
	require.Contains(t, summaryNotes(bars[0])[0], "仅有 1 个正信号标的")

	require.Equal(t, map[string]string{"A-USDT": "-0.375", "B-USDT": "-0.125", "C-USDT": "0.4"}, decodeMap(bars[1]))
	require.NotEmpty(t, summaryNotes(bars[1]))
	require.Contains(t, summaryNotes(bars[1])[0], "仅有 1 个正信号标的")

	require.Equal(t, map[string]string{"A-USDT": "-0.25", "B-USDT": "-0.25"}, decodeMap(bars[2]))
	require.NotEmpty(t, summaryNotes(bars[2]))
	require.Contains(t, summaryNotes(bars[2])[0], "对全部 3 个选中标的不大于 0")
	require.Contains(t, summaryNotes(bars[2])[0], "组合净敞口将偏离 0")

	require.Equal(t, map[string]string{"A-USDT": "0.25", "B-USDT": "0.25", "C-USDT": "-0.4"}, decodeMap(bars[3]))
}
