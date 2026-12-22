package risksettings

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTotalRulesOnlyDailyLoss(t *testing.T) {
	_, encoded, err := CanonicalTotal(Document{
		RuleDailyLossRatio:  {Enabled: true, Limit: "0.05", Action: ActionPause},
		RuleDailyLossAmount: {Enabled: false},
	})
	require.NoError(t, err)
	settings, err := ParseTotal(encoded)
	require.NoError(t, err)
	effective := TotalEffective(settings)
	require.Len(t, effective, 2)
	require.Equal(t, RuleDailyLossRatio, effective[0].Rule)
	require.True(t, effective[0].Setting.Enabled)
	require.False(t, effective[1].Setting.Enabled)

	for name, document := range map[string]Document{
		"回撤":    {RuleDrawdown: {Enabled: false}},
		"保证金率":  {RuleMarginRatio: {Enabled: true, Limit: "0.5", Action: ActionPause}},
		"不支持减仓": {RuleDailyLossRatio: {Enabled: true, Limit: "0.05", Action: ActionPauseReduce}},
		"开启缺上限": {RuleDailyLossAmount: {Enabled: true, Action: ActionPause}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := CanonicalTotal(document)
			require.Error(t, err)
		})
	}
	_, err = ParseTotal(`{"drawdown":{"enabled":false}}`)
	require.ErrorContains(t, err, "全部组合只支持")
}
