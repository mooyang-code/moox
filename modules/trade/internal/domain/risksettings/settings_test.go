package risksettings

import (
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/stretchr/testify/require"
)

func TestParseRejectsInvalidDocuments(t *testing.T) {
	cases := map[string]string{
		"不是对象":          `[]`,
		"null":          `null`,
		"未知规则":          `{"daily_loss":{"enabled":false}}`,
		"规则名大小写不对":      `{"Drawdown":{"enabled":false}}`,
		"规则是 null":      `{"drawdown":null}`,
		"规则里有未知键":       `{"drawdown":{"enabled":false,"limits":"0.1"}}`,
		"规则键大小写不对":      `{"drawdown":{"Enabled":false}}`,
		"缺 enabled":     `{"drawdown":{"limit":"0.1","action":"PAUSE"}}`,
		"开启缺上限":         `{"drawdown":{"enabled":true,"action":"PAUSE"}}`,
		"开启缺动作":         `{"drawdown":{"enabled":true,"limit":"0.1"}}`,
		"动作不支持":         `{"drawdown":{"enabled":true,"limit":"0.1","action":"STOP"}}`,
		"比例等于 1":        `{"drawdown":{"enabled":true,"limit":"1","action":"PAUSE"}}`,
		"比例大于 1":        `{"daily_loss_ratio":{"enabled":true,"limit":"5","action":"PAUSE"}}`,
		"上限为 0":         `{"daily_loss_amount":{"enabled":true,"limit":"0","action":"PAUSE"}}`,
		"上限为负":          `{"daily_loss_amount":{"enabled":true,"limit":"-1","action":"PAUSE"}}`,
		"上限不是数字":        `{"daily_loss_amount":{"enabled":true,"limit":"1e3","action":"PAUSE"}}`,
		"上限是数字类型":       `{"daily_loss_amount":{"enabled":true,"limit":100,"action":"PAUSE"}}`,
		"关闭但上限越界":       `{"drawdown":{"enabled":false,"limit":"2"}}`,
		"亏损规则选减仓":       `{"drawdown":{"enabled":true,"limit":"0.1","action":"PAUSE_REDUCE"}}`,
		"不减仓却填比例":       `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"PAUSE","reduce_ratio":"0.1"}}`,
		"减仓比例等于 1":      `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"PAUSE_REDUCE","reduce_ratio":"1"}}`,
		"减仓比例为 0":       `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"PAUSE_REDUCE","reduce_ratio":"0"}}`,
		"保证金率大于 10":     `{"margin_ratio":{"enabled":true,"limit":"10.1","action":"PAUSE"}}`,
		"保证金率为 0":       `{"margin_ratio":{"enabled":true,"limit":"0","action":"PAUSE"}}`,
		"uniMMR 等于 1":   `{"unified_mmr":{"enabled":true,"limit":"1","action":"PAUSE"}}`,
		"uniMMR 超过 100": `{"unified_mmr":{"enabled":true,"limit":"101","action":"PAUSE"}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(raw)
			require.Error(t, err)
		})
	}
}

func TestParseAcceptsEmptyAndDisabled(t *testing.T) {
	for _, raw := range []string{"", "  ", "{}"} {
		settings, err := Parse(raw)
		require.NoError(t, err)
		require.Empty(t, settings)
		enabled := Enabled(Merge(settings, nil))
		require.Equal(t, []Rule{RuleMarginRatio, RuleUnifiedMMR}, []Rule{enabled[0].Rule, enabled[1].Rule}, "出厂只开保证金规则")
		require.Len(t, enabled, 2)
	}
	settings, err := Parse(`{"drawdown":{"enabled":false}}`)
	require.NoError(t, err)
	require.False(t, settings[RuleDrawdown].Enabled)
}

func TestCanonicalNormalizesLimits(t *testing.T) {
	_, encoded, err := Canonical(Document{
		RuleDrawdown:        {Enabled: true, Limit: "0.200", Action: ActionPauseFlatten},
		RuleDailyLossAmount: {Enabled: true, Limit: " 5000.0 ", Action: ActionAlert},
		RuleDailyLossRatio:  {Enabled: false},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"daily_loss_amount":{"enabled":true,"limit":"5000","action":"ALERT"},`+
		`"daily_loss_ratio":{"enabled":false},"drawdown":{"enabled":true,"limit":"0.2","action":"PAUSE_FLATTEN"}}`, encoded)
	settings, err := Parse(encoded)
	require.NoError(t, err)
	require.Equal(t, "0.2", settings[RuleDrawdown].Limit.String())
	require.Equal(t, ActionPauseFlatten, settings[RuleDrawdown].Action)

	_, _, err = Canonical(Document{Rule("other"): {Enabled: false}})
	require.Error(t, err)
}

func TestMergeOverridesWholeRule(t *testing.T) {
	defaults := Settings{
		RuleDailyLossRatio: {Enabled: true, Limit: shared.MustDecimal("0.05"), Action: ActionPause},
		RuleDrawdown:       {Enabled: true, Limit: shared.MustDecimal("0.2"), Action: ActionPauseFlatten},
	}
	overrides := Settings{
		// 组合把回撤关掉：整条覆盖，不沿用默认的上限和动作。
		RuleDrawdown:        {Enabled: false},
		RuleDailyLossAmount: {Enabled: true, Limit: shared.MustDecimal("100"), Action: ActionAlert},
	}
	merged := Merge(defaults, overrides)
	require.Len(t, merged, 5)
	require.Equal(t, []Rule{RuleDailyLossRatio, RuleDailyLossAmount, RuleDrawdown, RuleMarginRatio, RuleUnifiedMMR},
		[]Rule{merged[0].Rule, merged[1].Rule, merged[2].Rule, merged[3].Rule, merged[4].Rule})
	require.False(t, merged[0].Overridden)
	require.True(t, merged[0].Setting.Enabled)
	require.True(t, merged[1].Overridden)
	require.True(t, merged[2].Overridden)
	require.False(t, merged[2].Setting.Enabled)
	require.Equal(t, shared.Decimal{}, merged[2].Setting.Limit)
	enabled := Enabled(merged)
	require.Len(t, enabled, 4)
	require.Equal(t, Builtin(RuleMarginRatio), merged[3].Setting, "没写的保证金规则用内置默认")
	require.False(t, merged[3].Overridden)
}

// 保证金规则：内置默认开启、减仓 10%；减仓比例只在 PAUSE_REDUCE 时出现，缺省补 0.1。
func TestMarginRuleDefaultsAndReduceRatio(t *testing.T) {
	builtin := Builtin(RuleUnifiedMMR)
	require.True(t, builtin.Enabled)
	require.Equal(t, "1.5", builtin.Limit.String())
	require.Equal(t, ActionPauseReduce, builtin.Action)
	require.Equal(t, "0.1", builtin.ReduceRatio.String())
	require.Equal(t, "0.5", Builtin(RuleMarginRatio).Limit.String())
	require.False(t, Builtin(RuleDrawdown).Enabled)

	_, encoded, err := Canonical(Document{
		RuleMarginRatio: {Enabled: true, Limit: "0.6", Action: ActionPauseReduce},
		RuleUnifiedMMR:  {Enabled: true, Limit: "2.0", Action: ActionPauseFlatten},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"margin_ratio":{"enabled":true,"limit":"0.6","action":"PAUSE_REDUCE","reduce_ratio":"0.1"},`+
		`"unified_mmr":{"enabled":true,"limit":"2","action":"PAUSE_FLATTEN"}}`, encoded)

	settings, err := Parse(`{"margin_ratio":{"enabled":false}}`)
	require.NoError(t, err)
	require.False(t, Merge(settings, nil)[3].Setting.Enabled, "写了关闭就关闭")
}

func TestActionSeverityAndRestriction(t *testing.T) {
	require.False(t, ActionAlert.Restricts())
	require.True(t, ActionPause.Restricts())
	require.True(t, ActionPauseReduce.Restricts())
	require.True(t, ActionPauseFlatten.Restricts())
	require.Less(t, ActionAlert.Severity(), ActionPause.Severity())
	require.Less(t, ActionPause.Severity(), ActionPauseReduce.Severity())
	require.Less(t, ActionPauseReduce.Severity(), ActionPauseFlatten.Severity())
	require.False(t, Action("STOP").Valid())
}
