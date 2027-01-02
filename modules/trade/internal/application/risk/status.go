package risk

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/risk/margin"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

// RuleStatus 是一条规则的生效设置与当前值。
type RuleStatus struct {
	Effective risksettings.Effective
	Readings  RuleReadings
}

// EventStatus 是一条触发记录；清仓规则的未解除记录带上清仓动作状态（还没发起为空）。
type EventStatus struct {
	store.RiskEventRecord
	FlattenStatus string
}

// Status 是一个组合当前的风控状况。
type Status struct {
	Logical    store.LogicalAccountRecord
	Restricted bool
	Rules      []RuleStatus
	Events     []EventStatus
	// Latest 是最后一个权益点；还没有权益点时为 nil。
	Latest        *Point
	SettingsError string
	// DataError 是开着规则却读不到数据的原因，和 risk_unreadable 告警同一判断；正常时为空。
	DataError string
	// MarginApplicable 报告保证金率风控对这个组合是否生效。
	MarginApplicable bool
	// TotalRestriction 是本空间该环境全部组合风控限制开仓的原因；没有时为空。
	TotalRestriction string
}

// StatusQuery 过滤风控状况查询。
type StatusQuery struct {
	SpaceID, LogicalAccountID string
	// Environment 为空表示全部环境（PAPER、TESTNET、PRODUCTION）。
	Environment string
}

// Statuses 返回各组合当前的数值、未解除记录与清仓进度。数值和后台判断用同一个计算函数；全部规则都给出当前值，
// 没开启的也算。保证金规则只有实盘组合算得出。
func (s *Service) Statuses(ctx context.Context, query StatusQuery) ([]Status, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("风控服务未配置")
	}
	var logicals []store.LogicalAccountRecord
	if query.LogicalAccountID != "" {
		logical, err := s.Store.GetLogicalAccount(ctx, query.SpaceID, query.LogicalAccountID)
		if err != nil {
			return nil, err
		}
		logicals = []store.LogicalAccountRecord{logical}
	} else {
		all, err := s.Store.ListLogicalAccounts(ctx, query.SpaceID)
		if err != nil {
			return nil, err
		}
		logicals = all
	}
	events, err := s.Store.ListRiskEvents(ctx, store.RiskEventQuery{SpaceID: query.SpaceID, LogicalAccountID: query.LogicalAccountID, ActiveOnly: true})
	if err != nil {
		return nil, err
	}
	active := make(map[string][]store.RiskEventRecord, len(events))
	for _, event := range events {
		active[event.LogicalAccountID] = append(active[event.LogicalAccountID], event)
	}
	totals, err := s.Store.ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{SpaceID: query.SpaceID, ActiveOnly: true})
	if err != nil {
		return nil, err
	}
	now := s.now()
	statuses := make([]Status, 0, len(logicals))
	for _, logical := range logicals {
		if query.Environment != "" && logical.Environment != query.Environment {
			continue
		}
		status, err := s.status(ctx, logical, active[logical.LogicalAccountID], now)
		if err != nil {
			return nil, err
		}
		if reason := RestrictionReason(nil, TotalEventsOf(totals, logical.SpaceID, logical.Environment, logical.SettlementAsset)); reason != "" {
			status.Restricted, status.TotalRestriction = true, reason
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func (s *Service) status(ctx context.Context, logical store.LogicalAccountRecord, active []store.RiskEventRecord, now time.Time) (Status, error) {
	status := Status{Logical: logical}
	effective := risksettings.Merge(nil, nil)
	settings, err := s.effectiveSettings(ctx, logical)
	switch {
	case err == nil:
		effective = settings.effective
		// 规则读得出、下单前上限读不出时同样按设置读不出来上报，不能当成数据停更。
		if _, limitsErr := settings.rows.limits(); limitsErr != nil {
			status.SettingsError = limitsErr.Error()
		}
	case errors.Is(err, ErrSettingsUnreadable):
		status.SettingsError = err.Error()
	default:
		return Status{}, err
	}
	released, err := s.Store.LastRiskReleaseTimes(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return Status{}, err
	}
	manualAt, err := s.Store.LatestManualCashflowAt(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return Status{}, err
	}
	input, err := s.input(ctx, logical, risksettings.LossRules(), released, manualAt, now)
	if err != nil {
		return Status{}, err
	}
	evaluation := Evaluate(input)
	marginReadings, applicable, err := s.marginReadings(ctx, logical, now)
	if err != nil {
		return Status{}, err
	}
	status.Latest, status.MarginApplicable = evaluation.Latest, applicable
	if status.SettingsError == "" {
		if status.DataError, err = s.unreadable(ctx, logical, now); err != nil {
			return Status{}, err
		}
	}
	for _, item := range effective {
		readings, _ := evaluation.Readings(item.Rule)
		if reading, ok := marginReadings[item.Rule]; ok {
			readings = RuleReadings{Rule: item.Rule, Current: &Reading{PointTime: reading.PointTime, Value: reading.Value}}
		}
		status.Rules = append(status.Rules, RuleStatus{Effective: item, Readings: readings})
	}
	for _, event := range active {
		entry, err := s.EventStatus(ctx, event)
		if err != nil {
			return Status{}, err
		}
		status.Restricted = status.Restricted || event.Restricting()
		status.Events = append(status.Events, entry)
	}
	return status, nil
}

// marginReadings 返回实盘组合各条保证金规则当前最低的数值（账户快照过期或未就绪的不算），以及保证金率风控对这个组合是否生效。
func (s *Service) marginReadings(ctx context.Context, logical store.LogicalAccountRecord, now time.Time) (map[risksettings.Rule]margin.Reading, bool, error) {
	if logical.ExecutionMode() != string(exchange.ExecutionModeLive) {
		return nil, false, nil
	}
	accounts, err := s.enabledAccounts(ctx, logical)
	if err != nil {
		return nil, false, err
	}
	applicable := slices.ContainsFunc(accounts, store.TradingAccountRecord.MarginMonitored)
	maxAge := margin.DefaultMaxSnapshotAge
	if s.Margin != nil {
		maxAge = s.Margin.SnapshotAge()
	}
	readings, _, err := margin.Readings(ctx, s.Store, accounts, now, maxAge)
	if err != nil {
		return nil, false, err
	}
	lowest := make(map[risksettings.Rule]margin.Reading, len(readings))
	for _, reading := range readings {
		if current, ok := lowest[reading.Rule]; !ok || reading.Value.Cmp(current.Value) < 0 {
			lowest[reading.Rule] = reading
		}
	}
	return lowest, applicable, nil
}

// EventStatus 给清仓规则的未解除记录补上清仓动作状态。
func (s *Service) EventStatus(ctx context.Context, event store.RiskEventRecord) (EventStatus, error) {
	entry := EventStatus{RiskEventRecord: event}
	if !event.Active() || event.Action != string(risksettings.ActionPauseFlatten) {
		return entry, nil
	}
	action, err := s.Store.GetOperatorAction(ctx, event.SpaceID, flattenActionID(event.EventID))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return entry, nil
	}
	if err != nil {
		return EventStatus{}, err
	}
	entry.FlattenStatus = action.Status
	return entry, nil
}

// TotalEventsOf 返回一个（空间，环境，结算币）分桶的全部组合记录。
func TotalEventsOf(events []store.RiskTotalEventRecord, spaceID, environment, settlementAsset string) []store.RiskTotalEventRecord {
	var result []store.RiskTotalEventRecord
	for _, event := range events {
		if event.SpaceID == spaceID && event.Environment == environment && event.SettlementAsset == settlementAsset {
			result = append(result, event)
		}
	}
	return result
}

// RestrictionReason 是组合限制开仓的一句话原因；没有限制开仓时返回空串。events 是组合的未解除记录，
// totals 是组合所在空间、环境的全部组合未解除记录。
func RestrictionReason(events []store.RiskEventRecord, totals []store.RiskTotalEventRecord) string {
	var reached, below []string
	for _, rule := range risksettings.Rules() {
		if !slices.ContainsFunc(events, func(event store.RiskEventRecord) bool {
			return event.Restricting() && event.Rule == string(rule)
		}) {
			continue
		}
		if rule.Margin() {
			below = append(below, rule.Label())
		} else {
			reached = append(reached, rule.Label())
		}
	}
	for _, rule := range risksettings.TotalRules() {
		if slices.ContainsFunc(totals, func(event store.RiskTotalEventRecord) bool {
			return event.Restricting() && event.Rule == string(rule)
		}) {
			reached = append(reached, totalScope+rule.Label())
		}
	}
	var parts []string
	for _, group := range []struct {
		labels []string
		breach string
	}{{reached, "达到上限"}, {below, "低于阈值"}} {
		if len(group.labels) > 0 {
			parts = append(parts, strings.Join(group.labels, "、")+group.breach)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "，") + "，限制开仓"
}
