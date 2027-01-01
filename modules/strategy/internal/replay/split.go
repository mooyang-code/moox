package replay

import (
	"encoding/json"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

// EvaluateSplit 基于已落盘的回放周期曲线，按 splitTime 即时切分 IS（bar_end_time <= split_time）与 OOS（bar_end_time > split_time），
// 委托 packages/strategycore/sim.EvaluateSplit 以统一口径重算两段绩效与一致性比值。
func EvaluateSplit(job store.Replay, bars []store.ReplayBar, splitTime time.Time) (sim.SplitEvaluation, error) {
	initialEquity := 1.0
	var bankruptAt time.Time
	if len(job.MetricsJSON) > 0 {
		var saved struct {
			InitialEquity float64   `json:"initial_equity"`
			BankruptAt    time.Time `json:"bankrupt_at"`
		}
		if err := json.Unmarshal(job.MetricsJSON, &saved); err == nil {
			if saved.InitialEquity > 0 {
				initialEquity = saved.InitialEquity
			}
			bankruptAt = saved.BankruptAt
		}
	}
	samples := make([]sim.BarSample, len(bars))
	for i, b := range bars {
		samples[i] = sim.BarSample{
			BarEndTime: b.BarEndTime,
			Status:     b.Status,
			Equity:     b.Equity,
			Turnover:   b.Turnover,
		}
	}
	return sim.EvaluateSplit(sim.SplitInput{
		Bar:           job.Bar,
		Calendar:      job.Calendar,
		FillMode:      job.FillMode,
		InitialEquity: initialEquity,
		BankruptAt:    bankruptAt,
	}, samples, splitTime)
}
