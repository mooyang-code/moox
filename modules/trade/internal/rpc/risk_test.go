package rpc

import (
	"context"
	"testing"

	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

// 管理台保存默认设置时会把全部规则一起提交：请求校验放行的规则要和领域里的规则一致，漏一条就整份保存不了。
func TestUpdateRiskSettingsSavesEveryRule(t *testing.T) {
	tradeStore := openRPCStore(t)
	server := &ConsoleServer{Store: tradeStore, Risk: &riskapp.Service{Store: tradeStore}}
	ctx := spacecontext.WithSpaceID(context.Background(), "space-1")
	limits := map[risksettings.Rule]string{
		risksettings.RuleDailyLossRatio: "0.05", risksettings.RuleDailyLossAmount: "100", risksettings.RuleDrawdown: "0.2",
		risksettings.RuleMarginRatio: "0.6", risksettings.RuleUnifiedMMR: "2",
	}
	var rules []*tradepb.RiskRule
	for _, rule := range risksettings.Rules() {
		require.Contains(t, limits, rule, "新增规则要在这里补一个合法的上限")
		value := &tradepb.RiskRule{Rule: string(rule), Enabled: true, Limit: limits[rule], Action: string(risksettings.ActionPause)}
		if rule.Margin() {
			value.Action, value.ReduceRatio = string(risksettings.ActionPauseReduce), "0.2"
		}
		rules = append(rules, value)
	}

	rsp, err := server.UpdateRiskSettings(ctx, &tradepb.UpdateRiskSettingsReq{
		Rules: rules, Limits: &tradepb.RiskLimits{MaxSymbolWeight: "0.5"},
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())

	read, err := server.GetRiskSettings(ctx, &tradepb.GetRiskSettingsReq{})
	require.NoError(t, err)
	require.Len(t, read.GetSettings().GetEffective(), len(rules))
	for i, rule := range read.GetSettings().GetEffective() {
		require.Equal(t, rules[i].GetRule(), rule.GetRule())
		require.Equal(t, rules[i].GetLimit(), rule.GetLimit(), rule.GetRule())
		require.Equal(t, rules[i].GetAction(), rule.GetAction(), rule.GetRule())
		require.Equal(t, rules[i].GetReduceRatio(), rule.GetReduceRatio(), rule.GetRule())
	}
	require.Equal(t, "0.5", read.GetSettings().GetEffectiveLimits().GetMaxSymbolWeight())
}
