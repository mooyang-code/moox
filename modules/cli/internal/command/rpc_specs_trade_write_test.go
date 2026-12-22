package command

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsPaperExecutionMode(t *testing.T) {
	for _, value := range []any{"EXECUTION_MODE_PAPER", "PAPER", "paper", "1", float64(1)} {
		if !isPaperExecutionMode(value) {
			t.Errorf("isPaperExecutionMode(%#v) = false, want true", value)
		}
	}
	for _, value := range []any{"EXECUTION_MODE_LIVE", "LIVE", "2", float64(2), "", nil, 0} {
		if isPaperExecutionMode(value) {
			t.Errorf("isPaperExecutionMode(%#v) = true, want false", value)
		}
	}
}

func TestMergeRiskRulesKeepsOtherRules(t *testing.T) {
	settings := map[string]any{
		"overrides": []any{
			map[string]any{"rule": "daily_loss_ratio", "enabled": true, "limit": "0.05", "action": "PAUSE", "overridden": true},
			map[string]any{"rule": "drawdown", "enabled": true, "limit": "0.2", "action": "ALERT"},
		},
		"effective": []any{map[string]any{"rule": "daily_loss_ratio"}, map[string]any{"rule": "daily_loss_amount"}, map[string]any{"rule": "drawdown"}},
	}
	merged, err := mergeRiskRules(settings, "overrides", []any{
		map[string]any{"rule": "daily_loss_amount", "enabled": true, "limit": "500", "action": "PAUSE"},
		map[string]any{"rule": "drawdown", "follow_default": true},
	})
	require.NoError(t, err)
	assert.Equal(t, []any{
		map[string]any{"rule": "daily_loss_ratio", "enabled": true, "limit": "0.05", "action": "PAUSE"},
		map[string]any{"rule": "daily_loss_amount", "enabled": true, "limit": "500", "action": "PAUSE"},
	}, merged)

	_, err = mergeRiskRules(settings, "overrides", []any{map[string]any{"rule": "daily_loss"}})
	require.ErrorContains(t, err, "不认识的规则")
	_, err = mergeRiskRules(settings, "overrides", []any{map[string]any{"rule": "drawdown", "follow_default": "true"}})
	require.ErrorContains(t, err, "只能是 true 或 false")
}
