package rpc

import (
	"context"
	"strings"

	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
)

// 风控接口：设置、各组合当前读数、触发记录与人工解除。恢复策略组合走 ResumeLogicalAccount。

// riskReader 是读接口用的风控服务：只读连接，读数与后台判断用同一套计算。
func (s *ConsoleServer) riskReader() (*riskapp.Service, error) {
	if s.Risk == nil || s.Store == nil {
		return nil, errServiceUnavailable
	}
	reader := *s.Risk
	reader.Store = s.Store.ReadOnly()
	return &reader, nil
}

func (s *ConsoleServer) GetRiskSettings(ctx context.Context, req *tradepb.GetRiskSettingsReq) (*tradepb.GetRiskSettingsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetRiskSettingsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	reader, err := s.riskReader()
	if err != nil {
		return &tradepb.GetRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	view, err := reader.Settings(ctx, spaceID, strings.TrimSpace(req.GetLogicalAccountId()))
	if err != nil {
		return &tradepb.GetRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.GetRiskSettingsRsp{RetInfo: success(), Settings: riskSettingsToPB(view)}, nil
}

func (s *ConsoleServer) UpdateRiskSettings(ctx context.Context, req *tradepb.UpdateRiskSettingsReq) (*tradepb.UpdateRiskSettingsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.UpdateRiskSettingsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Risk == nil {
		return &tradepb.UpdateRiskSettingsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	document := make(risksettings.Document, len(req.GetRules()))
	for _, rule := range req.GetRules() {
		document[risksettings.Rule(rule.GetRule())] = risksettings.RuleDocument{
			Enabled: rule.GetEnabled(), Limit: strings.TrimSpace(rule.GetLimit()), Action: risksettings.Action(rule.GetAction()),
			ReduceRatio: strings.TrimSpace(rule.GetReduceRatio()),
		}
	}
	logicalAccountID := strings.TrimSpace(req.GetLogicalAccountId())
	if err := s.Risk.UpdateSettings(ctx, spaceID, logicalAccountID, document, riskLimitsFromPB(req.GetLimits())); err != nil {
		return &tradepb.UpdateRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	view, err := s.Risk.Settings(ctx, spaceID, logicalAccountID)
	if err != nil {
		return &tradepb.UpdateRiskSettingsRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.UpdateRiskSettingsRsp{RetInfo: success(), Settings: riskSettingsToPB(view)}, nil
}

func (s *ConsoleServer) ListRiskStatus(ctx context.Context, req *tradepb.ListRiskStatusReq) (*tradepb.ListRiskStatusRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListRiskStatusRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	reader, err := s.riskReader()
	if err != nil {
		return &tradepb.ListRiskStatusRsp{RetInfo: errorInfo(err)}, nil
	}
	statuses, err := reader.Statuses(ctx, riskapp.StatusQuery{
		SpaceID: spaceID, LogicalAccountID: strings.TrimSpace(req.GetLogicalAccountId()),
		Environment: string(environmentFromPB(req.GetEnvironment())),
	})
	if err != nil {
		return &tradepb.ListRiskStatusRsp{RetInfo: errorInfo(err)}, nil
	}
	values := make([]*tradepb.RiskStatus, 0, len(statuses))
	for _, status := range statuses {
		values = append(values, riskStatusToPB(status))
	}
	return &tradepb.ListRiskStatusRsp{RetInfo: success(), Statuses: values}, nil
}

func (s *ConsoleServer) ListRiskEvents(ctx context.Context, req *tradepb.ListRiskEventsReq) (*tradepb.ListRiskEventsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListRiskEventsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	reader, err := s.riskReader()
	if err != nil {
		return &tradepb.ListRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	page := pageFromPB(req.GetPage())
	query := store.RiskEventQuery{
		SpaceID: spaceID, LogicalAccountID: strings.TrimSpace(req.GetLogicalAccountId()), ActiveOnly: req.GetActiveOnly(),
		Limit: page.size, Offset: page.offset,
	}
	total, err := reader.Store.CountRiskEvents(ctx, query)
	if err != nil {
		return &tradepb.ListRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	events, err := reader.Store.ListRiskEvents(ctx, query)
	if err != nil {
		return &tradepb.ListRiskEventsRsp{RetInfo: errorInfo(err)}, nil
	}
	values := make([]*tradepb.RiskEvent, 0, len(events))
	for _, event := range events {
		entry, err := reader.EventStatus(ctx, event)
		if err != nil {
			return &tradepb.ListRiskEventsRsp{RetInfo: errorInfo(err)}, nil
		}
		values = append(values, riskEventToPB(entry))
	}
	return &tradepb.ListRiskEventsRsp{RetInfo: success(), Events: values, PageResult: pageResult(page, total)}, nil
}

func (s *ConsoleServer) ReleaseRiskEvents(ctx context.Context, req *tradepb.ReleaseRiskEventsReq) (*tradepb.ReleaseRiskEventsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ReleaseRiskEventsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Risk == nil {
		return &tradepb.ReleaseRiskEventsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	err = s.Risk.Release(ctx, spaceID, strings.TrimSpace(req.GetLogicalAccountId()), req.GetEventIds(), req.GetNote())
	return &tradepb.ReleaseRiskEventsRsp{RetInfo: errorInfo(err)}, nil
}

func riskRuleToPB(rule risksettings.Rule, setting risksettings.Setting, overridden bool) *tradepb.RiskRule {
	value := &tradepb.RiskRule{Rule: string(rule), Enabled: setting.Enabled, Action: string(setting.Action), Overridden: overridden}
	if !setting.Limit.IsZero() {
		value.Limit = setting.Limit.String()
	}
	if !setting.ReduceRatio.IsZero() {
		value.ReduceRatio = setting.ReduceRatio.String()
	}
	return value
}

func riskLimitsFromPB(value *tradepb.RiskLimits) risksettings.LimitsDocument {
	return risksettings.LimitsDocument{
		MaxSymbolWeight: strings.TrimSpace(value.GetMaxSymbolWeight()),
		MaxGrossWeight:  strings.TrimSpace(value.GetMaxGrossWeight()),
		MaxLeverage:     strings.TrimSpace(value.GetMaxLeverage()),
		HourlyCapSpot:   value.GetHourlyCapSpot(),
		HourlyCapSwap:   value.GetHourlyCapSwap(),
	}
}

func riskLimitsToPB(limits risksettings.Limits) *tradepb.RiskLimits {
	value := limits.Document()
	return &tradepb.RiskLimits{
		MaxSymbolWeight: value.MaxSymbolWeight, MaxGrossWeight: value.MaxGrossWeight, MaxLeverage: value.MaxLeverage,
		HourlyCapSpot: value.HourlyCapSpot, HourlyCapSwap: value.HourlyCapSwap,
	}
}

// riskRulesToPB 按固定顺序列出设置里写了的规则。
func riskRulesToPB(settings risksettings.Settings) []*tradepb.RiskRule {
	var values []*tradepb.RiskRule
	for _, rule := range risksettings.Rules() {
		if setting, ok := settings[rule]; ok {
			values = append(values, riskRuleToPB(rule, setting, false))
		}
	}
	return values
}

func riskSettingsToPB(view riskapp.SettingsView) *tradepb.RiskSettings {
	effective := make([]*tradepb.RiskRule, 0, len(view.Effective))
	for _, item := range view.Effective {
		effective = append(effective, riskRuleToPB(item.Rule, item.Setting, item.Overridden))
	}
	return &tradepb.RiskSettings{
		Defaults: riskRulesToPB(view.Defaults), Overrides: riskRulesToPB(view.Overrides), Effective: effective,
		DefaultLimits: riskLimitsToPB(view.DefaultLimits), OverrideLimits: riskLimitsToPB(view.OverrideLimits),
		EffectiveLimits: riskLimitsToPB(view.EffectiveLimits),
	}
}

func riskEventToPB(entry riskapp.EventStatus) *tradepb.RiskEvent {
	return &tradepb.RiskEvent{
		EventId: entry.EventID, LogicalAccountId: entry.LogicalAccountID, Rule: entry.Rule, Action: entry.Action,
		Limit: entry.Limit, Observed: entry.Observed, BaseTime: entry.BaseTime, BaseEquity: entry.BaseEquity,
		NetCashflow: entry.NetCashflow, Equity: entry.Equity, Degraded: entry.Degraded, TriggeredAt: entry.TriggeredAt,
		ReleasedAt: entry.ReleasedAt, ReleaseSource: entry.ReleaseSource, ReleaseNote: entry.ReleaseNote,
		FlattenStatus: entry.FlattenStatus,
	}
}

func riskStatusToPB(status riskapp.Status) *tradepb.RiskStatus {
	value := &tradepb.RiskStatus{
		LogicalAccountId: status.Logical.LogicalAccountID, Name: status.Logical.Name,
		Environment: environmentToPB(status.Logical.Environment), ControlMode: controlModeToPB(status.Logical.ControlMode),
		SettlementAsset: status.Logical.SettlementAsset, Restricted: status.Restricted, SettingsError: status.SettingsError,
		DataError: status.DataError, MarginApplicable: status.MarginApplicable, TotalRestriction: status.TotalRestriction,
	}
	if status.Latest != nil {
		value.LatestEquity, value.LatestTime = status.Latest.Equity.String(), status.Latest.BucketTime
		value.Degraded = status.Latest.Degraded
	}
	for _, rule := range status.Rules {
		value.Rules = append(value.Rules, riskRuleStatusToPB(rule))
	}
	for _, event := range status.Events {
		value.ActiveEvents = append(value.ActiveEvents, riskEventToPB(event))
	}
	return value
}

func riskRuleStatusToPB(rule riskapp.RuleStatus) *tradepb.RiskRuleStatus {
	entry := &tradepb.RiskRuleStatus{
		Setting: riskRuleToPB(rule.Effective.Rule, rule.Effective.Setting, rule.Effective.Overridden),
		Since:   rule.Readings.Since,
	}
	if reading := rule.Readings.Current; reading != nil {
		entry.Current, entry.PointTime = reading.Value.String(), reading.PointTime
		entry.BaseTime, entry.BaseEquity = reading.BaseTime, reading.BaseEquity.String()
		entry.NetCashflow, entry.Equity = reading.NetCashflow.String(), reading.Equity.String()
	}
	return entry
}
