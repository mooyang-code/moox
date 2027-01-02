package rpc

import (
	"context"
	"strings"

	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
)

// 全部组合风控接口：按请求的空间、环境与结算币分桶。

func (s *ConsoleServer) GetTotalRiskSettings(ctx context.Context, req *tradepb.GetTotalRiskSettingsReq) (*tradepb.GetTotalRiskSettingsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetTotalRiskSettingsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	reader, err := s.riskReader()
	if err != nil {
		return &tradepb.GetTotalRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	view, err := reader.TotalSettings(ctx, spaceID, string(environmentFromPB(req.GetEnvironment())), req.GetSettlementAsset())
	if err != nil {
		return &tradepb.GetTotalRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.GetTotalRiskSettingsRsp{RetInfo: success(), Settings: totalRiskSettingsToPB(view)}, nil
}

func (s *ConsoleServer) UpdateTotalRiskSettings(ctx context.Context, req *tradepb.UpdateTotalRiskSettingsReq) (*tradepb.UpdateTotalRiskSettingsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.UpdateTotalRiskSettingsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Risk == nil {
		return &tradepb.UpdateTotalRiskSettingsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	document := make(risksettings.Document, len(req.GetRules()))
	for _, rule := range req.GetRules() {
		document[risksettings.Rule(rule.GetRule())] = risksettings.RuleDocument{
			Enabled: rule.GetEnabled(), Limit: strings.TrimSpace(rule.GetLimit()), Action: risksettings.Action(rule.GetAction()),
			ReduceRatio: strings.TrimSpace(rule.GetReduceRatio()),
		}
	}
	environment := string(environmentFromPB(req.GetEnvironment()))
	settlementAsset := req.GetSettlementAsset()
	if err := s.Risk.UpdateTotalSettings(ctx, spaceID, environment, settlementAsset, document); err != nil {
		return &tradepb.UpdateTotalRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	view, err := s.Risk.TotalSettings(ctx, spaceID, environment, settlementAsset)
	if err != nil {
		return &tradepb.UpdateTotalRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.UpdateTotalRiskSettingsRsp{RetInfo: success(), Settings: totalRiskSettingsToPB(view)}, nil
}

func (s *ConsoleServer) ListTotalRiskStatus(ctx context.Context, req *tradepb.ListTotalRiskStatusReq) (*tradepb.ListTotalRiskStatusRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListTotalRiskStatusRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	reader, err := s.riskReader()
	if err != nil {
		return &tradepb.ListTotalRiskStatusRsp{RetInfo: errorInfo(err)}, nil
	}
	statuses, err := reader.TotalStatuses(ctx, spaceID, string(environmentFromPB(req.GetEnvironment())), req.GetSettlementAsset())
	if err != nil {
		return &tradepb.ListTotalRiskStatusRsp{RetInfo: errorInfo(err)}, nil
	}
	values := make([]*tradepb.TotalRiskStatus, 0, len(statuses))
	for _, status := range statuses {
		values = append(values, totalRiskStatusToPB(status))
	}
	return &tradepb.ListTotalRiskStatusRsp{RetInfo: success(), Statuses: values}, nil
}

func (s *ConsoleServer) ListTotalRiskEvents(ctx context.Context, req *tradepb.ListTotalRiskEventsReq) (*tradepb.ListTotalRiskEventsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListTotalRiskEventsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	reader, err := s.riskReader()
	if err != nil {
		return &tradepb.ListTotalRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	page := pageFromPB(req.GetPage())
	query := store.RiskTotalEventQuery{
		SpaceID: spaceID, Environment: string(environmentFromPB(req.GetEnvironment())),
		SettlementAsset: strings.ToUpper(strings.TrimSpace(req.GetSettlementAsset())),
		ActiveOnly:      req.GetActiveOnly(),
		Limit:           page.size, Offset: page.offset,
	}
	total, err := reader.Store.CountRiskTotalEvents(ctx, query)
	if err != nil {
		return &tradepb.ListTotalRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	events, err := reader.Store.ListRiskTotalEvents(ctx, query)
	if err != nil {
		return &tradepb.ListTotalRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	logicals, err := reader.Store.ListAllLogicalAccounts(ctx)
	if err != nil {
		return &tradepb.ListTotalRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	values := make([]*tradepb.TotalRiskEvent, 0, len(events))
	for _, event := range events {
		entry, err := reader.TotalEventStatus(ctx, logicals, event)
		if err != nil {
			return &tradepb.ListTotalRiskEventsRsp{RetInfo: errorInfo(err)}, nil
		}
		values = append(values, totalRiskEventToPB(entry))
	}
	return &tradepb.ListTotalRiskEventsRsp{RetInfo: success(), Events: values, PageResult: pageResult(page, total)}, nil
}

func (s *ConsoleServer) ReleaseTotalRiskEvents(ctx context.Context, req *tradepb.ReleaseTotalRiskEventsReq) (*tradepb.ReleaseTotalRiskEventsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ReleaseTotalRiskEventsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Risk == nil {
		return &tradepb.ReleaseTotalRiskEventsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	err = s.Risk.ReleaseTotal(ctx, spaceID, string(environmentFromPB(req.GetEnvironment())), req.GetSettlementAsset(), req.GetEventIds(), req.GetNote())
	return &tradepb.ReleaseTotalRiskEventsRsp{RetInfo: errorInfo(err)}, nil
}

func totalRiskSettingsToPB(view riskapp.TotalSettingsView) *tradepb.TotalRiskSettings {
	rules := make([]*tradepb.RiskRule, 0, len(view.Effective))
	for _, item := range view.Effective {
		rules = append(rules, riskRuleToPB(item.Rule, item.Setting, false))
	}
	return &tradepb.TotalRiskSettings{
		Environment: environmentToPB(view.Environment), SettlementAsset: view.SettlementAsset, Rules: rules,
	}
}

func totalRiskEventToPB(entry riskapp.TotalEventStatus) *tradepb.TotalRiskEvent {
	return &tradepb.TotalRiskEvent{
		Environment: environmentToPB(entry.Environment), SettlementAsset: entry.SettlementAsset,
		Event: &tradepb.RiskEvent{
			EventId: entry.EventID, Rule: entry.Rule, Action: entry.Action, Limit: entry.Limit, Observed: entry.Observed,
			BaseTime: entry.BaseTime, BaseEquity: entry.BaseEquity, NetCashflow: entry.NetCashflow, Equity: entry.Equity,
			Degraded: entry.Degraded, TriggeredAt: entry.TriggeredAt, ReleasedAt: entry.ReleasedAt,
			ReleaseSource: entry.ReleaseSource, ReleaseNote: entry.ReleaseNote, FlattenStatus: entry.FlattenStatus,
		},
		FlattenIncomplete: entry.FlattenIncomplete,
	}
}

func totalRiskStatusToPB(status riskapp.TotalStatus) *tradepb.TotalRiskStatus {
	value := &tradepb.TotalRiskStatus{
		Environment: environmentToPB(status.Environment), SettlementAsset: status.SettlementAsset, Restricted: status.Restricted,
		AccountCount: int32(status.Accounts), StaleAccounts: status.StaleAccounts,
		SettingsError: status.SettingsError,
	}
	if status.Latest != nil {
		value.LatestEquity, value.LatestTime = status.Latest.Equity.String(), status.Latest.BucketTime
		value.Degraded = status.Latest.Degraded
	}
	for _, rule := range status.Rules {
		value.Rules = append(value.Rules, riskRuleStatusToPB(rule))
	}
	for _, event := range status.Events {
		value.ActiveEvents = append(value.ActiveEvents, totalRiskEventToPB(event))
	}
	return value
}
