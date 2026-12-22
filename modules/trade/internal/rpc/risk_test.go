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

// 全部组合接口按空间隔离；请求校验放行的规则要和领域里的全部组合规则一致。
func TestTotalRiskEndpoints(t *testing.T) {
	tradeStore := openRPCStore(t)
	server := &ConsoleServer{Store: tradeStore, Risk: &riskapp.Service{Store: tradeStore}}
	ctx := spacecontext.WithSpaceID(context.Background(), "crypto")
	limits := map[risksettings.Rule]string{risksettings.RuleDailyLossRatio: "0.05", risksettings.RuleDailyLossAmount: "100"}
	var rules []*tradepb.RiskRule
	for _, rule := range risksettings.TotalRules() {
		require.Contains(t, limits, rule, "新增规则要在这里补一个合法的上限")
		rules = append(rules, &tradepb.RiskRule{Rule: string(rule), Enabled: true, Limit: limits[rule], Action: string(risksettings.ActionPauseFlatten)})
	}
	paper := tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER

	rsp, err := server.UpdateTotalRiskSettings(ctx, &tradepb.UpdateTotalRiskSettingsReq{Environment: paper, Rules: rules})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())

	read, err := server.GetTotalRiskSettings(ctx, &tradepb.GetTotalRiskSettingsReq{Environment: paper})
	require.NoError(t, err)
	require.Len(t, read.GetSettings().GetRules(), len(rules))
	for i, rule := range read.GetSettings().GetRules() {
		require.Equal(t, rules[i].GetRule(), rule.GetRule())
		require.Equal(t, rules[i].GetLimit(), rule.GetLimit(), rule.GetRule())
		require.Equal(t, rules[i].GetAction(), rule.GetAction(), rule.GetRule())
	}

	statuses, err := server.ListTotalRiskStatus(ctx, &tradepb.ListTotalRiskStatusReq{})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, statuses.GetRetInfo().GetCode(), statuses.GetRetInfo().GetMsg())
	require.Len(t, statuses.GetStatuses(), 3, "不指定环境时三个都给")
	require.Equal(t, paper, statuses.GetStatuses()[0].GetEnvironment())
	require.Len(t, statuses.GetStatuses()[0].GetRules(), len(rules))
	require.Equal(t, "USDT", statuses.GetStatuses()[0].GetCurrency())

	// 设置按空间分开：A 股空间没有设置；没带空间的请求拒绝。
	stock, err := server.GetTotalRiskSettings(spacecontext.WithSpaceID(context.Background(), "stockcn"),
		&tradepb.GetTotalRiskSettingsReq{Environment: paper})
	require.NoError(t, err)
	for _, rule := range stock.GetSettings().GetRules() {
		require.False(t, rule.GetEnabled(), rule.GetRule())
	}
	missing, err := server.GetTotalRiskSettings(context.Background(), &tradepb.GetTotalRiskSettingsReq{Environment: paper})
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, missing.GetRetInfo().GetCode())

	events, err := server.ListTotalRiskEvents(ctx, &tradepb.ListTotalRiskEventsReq{Environment: paper})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, events.GetRetInfo().GetCode(), events.GetRetInfo().GetMsg())
	require.Empty(t, events.GetEvents())

	released, err := server.ReleaseTotalRiskEvents(ctx, &tradepb.ReleaseTotalRiskEventsReq{
		Environment: paper, EventIds: []string{"missing"}, Note: "解除",
	})
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, released.GetRetInfo().GetCode())
	require.Contains(t, released.GetRetInfo().GetMsg(), "记录不存在或已经解除")

	invalid, err := server.UpdateTotalRiskSettings(ctx, &tradepb.UpdateTotalRiskSettingsReq{
		Environment: paper, Rules: []*tradepb.RiskRule{{Rule: string(risksettings.RuleDrawdown)}},
	})
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, invalid.GetRetInfo().GetCode())
	unspecified, err := server.GetTotalRiskSettings(ctx, &tradepb.GetTotalRiskSettingsReq{})
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, unspecified.GetRetInfo().GetCode(), "读设置要指定环境")
}
