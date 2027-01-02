package risk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

// staleAfter 是开着规则的组合权益点多久没更新算读不到数据。
const staleAfter = 10 * time.Minute

// Attention 返回告警要用的两组明细：breached 是未解除的触发记录（组合与全部组合，含只告警），unreadable 是开着规则
// 却读不到数据或设置读不出来的情况。明细只写名称、规则和状态，不带亏损数字：带变化的数字会让指标序列不断
// 增长。部分组合读取失败时返回已得到的结果和错误。
func (s *Service) Attention(ctx context.Context, now time.Time) (breached, unreadable []string, err error) {
	if s == nil || s.Store == nil {
		return nil, nil, errors.New("风控服务未配置")
	}
	logicals, err := s.reads().ListAllLogicalAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	events, err := s.reads().ListRiskEvents(ctx, store.RiskEventQuery{ActiveOnly: true})
	if err != nil {
		return nil, nil, err
	}
	active := make(map[string][]store.RiskEventRecord, len(events))
	for _, event := range events {
		key := event.SpaceID + "\x00" + event.LogicalAccountID
		active[key] = append(active[key], event)
	}
	var errs []error
	staleReported := make(map[string]bool)
	for _, logical := range logicals {
		for _, event := range active[logical.SpaceID+"\x00"+logical.LogicalAccountID] {
			rule := risksettings.Rule(event.Rule)
			// 策略组合因保证金减仓暂停时，这条记录已经由带减仓状态的 margin_ratio_low 上报。
			if rule.Margin() && event.Action == string(risksettings.ActionPauseReduce) && logical.Pause().Margin() {
				continue
			}
			status, statusErr := s.eventStatus(ctx, event)
			if statusErr != nil {
				errs = append(errs, fmt.Errorf("组合 %s：%w", logical.Name, statusErr))
			}
			breached = append(breached, logical.Name+"："+rule.Label()+rule.Breach()+"（"+status+"）")
		}
		problem, readErr := s.unreadable(ctx, logical, now)
		if readErr != nil {
			errs = append(errs, fmt.Errorf("组合 %s：%w", logical.Name, readErr))
		}
		if problem != "" {
			unreadable = append(unreadable, logical.Name+"："+problem)
			staleReported[logical.SpaceID+"\x00"+logical.LogicalAccountID] = problem == staleEquityText
		}
	}
	activeTotals, err := s.reads().ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{ActiveOnly: true})
	if err != nil {
		return breached, unreadable, errors.Join(append(errs, err)...)
	}
	for _, key := range totalKeys(logicals, activeTotals) {
		totalBreached, totalUnreadable, err := s.totalAttention(ctx, logicals, key, staleReported, now)
		breached, unreadable = append(breached, totalBreached...), append(unreadable, totalUnreadable...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", totalScopeLabel(key.spaceID, key.environment, key.settlementAsset), err))
		}
	}
	return breached, unreadable, errors.Join(errs...)
}

// totalAttention 是一个（空间，环境，结算币）分桶全部组合风控的告警明细；组合自己已经报过停更的不重复报。
func (s *Service) totalAttention(ctx context.Context, logicals []store.LogicalAccountRecord, key totalKey,
	staleReported map[string]bool, now time.Time,
) (breached, unreadable []string, err error) {
	prefix := totalScopeLabel(key.spaceID, key.environment, key.settlementAsset) + "："
	events, err := s.reads().ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{
		SpaceID: key.spaceID, Environment: key.environment, SettlementAsset: key.settlementAsset, ActiveOnly: true,
	})
	if err != nil {
		return nil, nil, err
	}
	var errs []error
	for _, event := range events {
		status, statusErr := s.totalEventText(ctx, logicals, event)
		if statusErr != nil {
			errs = append(errs, statusErr)
		}
		rule := risksettings.Rule(event.Rule)
		breached = append(breached, prefix+rule.Label()+rule.Breach()+"（"+status+"）")
	}
	settings, err := s.totalSettings(ctx, key.spaceID, key.environment, key.settlementAsset)
	if errors.Is(err, ErrSettingsUnreadable) {
		return breached, []string{prefix + "风控设置读不出来"}, errors.Join(errs...)
	}
	if err != nil {
		return breached, nil, errors.Join(append(errs, err)...)
	}
	if len(risksettings.Enabled(settings.effective)) == 0 {
		return breached, nil, errors.Join(errs...)
	}
	for _, logical := range logicals {
		if logical.SpaceID != key.spaceID || logical.Environment != key.environment || logical.SettlementAsset != key.settlementAsset {
			continue
		}
		if staleReported[logical.SpaceID+"\x00"+logical.LogicalAccountID] {
			continue
		}
		accounts, err := s.enabledAccounts(ctx, logical)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		stale, err := s.staleEquity(ctx, logical, accounts, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if stale {
			unreadable = append(unreadable, prefix+logical.Name+staleEquityText)
		}
	}
	return breached, unreadable, errors.Join(errs...)
}

// totalEventText 是一条全部组合未解除记录的现状。
func (s *Service) totalEventText(ctx context.Context, logicals []store.LogicalAccountRecord, event store.RiskTotalEventRecord) (string, error) {
	switch {
	case event.Action == string(risksettings.ActionAlert):
		if event.Degraded {
			return "只告警，有持仓取不到价，算出的亏损可能偏大", nil
		}
		return "只告警", nil
	case event.Action != string(risksettings.ActionPauseFlatten):
		if event.Degraded {
			return "已限制开仓，没有自动清仓；有持仓取不到价，请人工确认", nil
		}
		return "已限制开仓", nil
	}
	entry, err := s.TotalEventStatus(ctx, logicals, event)
	if err != nil {
		return "已限制开仓", err
	}
	switch entry.FlattenStatus {
	case store.ActionStatusRunning:
		return "清仓中", nil
	case store.ActionStatusPartial:
		return "清仓未完成，需要人工处理", nil
	case store.ActionStatusCompleted:
		return "已清仓，限制开仓中", nil
	default:
		return "已限制开仓，等待清仓", nil
	}
}

// eventStatus 是一条未解除记录的现状。
func (s *Service) eventStatus(ctx context.Context, event store.RiskEventRecord) (string, error) {
	switch {
	case event.Action == string(risksettings.ActionAlert):
		if event.Degraded {
			return "只告警，有持仓取不到价，算出的亏损可能偏大", nil
		}
		return "只告警", nil
	case event.Action == string(risksettings.ActionPauseReduce):
		return "已限制开仓，按设置减仓", nil
	case event.Action != string(risksettings.ActionPauseFlatten):
		if event.Degraded {
			return "已限制开仓，没有自动清仓；有持仓取不到价，请人工确认", nil
		}
		return "已限制开仓", nil
	}
	action, err := s.reads().GetOperatorAction(ctx, event.SpaceID, flattenActionID(event.EventID))
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return "已限制开仓，等待清仓", nil
	case err != nil:
		return "已限制开仓", err
	case action.Status == store.ActionStatusRunning:
		return "清仓中", nil
	case action.Status == store.ActionStatusCompleted:
		return "已清仓，限制开仓中", nil
	default:
		return "清仓未完成，需要人工处理", nil
	}
}

// unreadable 返回风控读不到数据的原因；没有问题返回空串。设置读不出来总是上报；权益数据只对开着亏损规则的组合看
// （保证金规则按账户快照判断，快照过期另有日志告警），没有启用成员、不在交易时段的组合不报。
func (s *Service) unreadable(ctx context.Context, logical store.LogicalAccountRecord, now time.Time) (string, error) {
	rows, err := readRows(func(id string) (store.RiskSettingsRecord, bool, error) {
		return s.reads().GetRiskSettings(ctx, logical.SpaceID, id)
	}, logical.LogicalAccountID)
	if err != nil {
		// 读库出错与内容读不出来分开：前者下一轮重试，后者要人改设置。
		return "", err
	}
	effective, rulesErr := rows.merge()
	if _, limitsErr := rows.limits(); rulesErr != nil || limitsErr != nil {
		return "风控设置读不出来", nil
	}
	if !slices.ContainsFunc(risksettings.Enabled(effective), func(item risksettings.Effective) bool { return !item.Rule.Margin() }) {
		return "", nil
	}
	accounts, err := s.enabledAccounts(ctx, logical)
	if err != nil {
		return "", err
	}
	stale, err := s.staleEquity(ctx, logical, accounts, now)
	if err != nil || !stale {
		return "", err
	}
	return staleEquityText, nil
}

const staleEquityText = "超过 10 分钟没有新的权益数据"

// staleEquity 报告组合的权益数据是否停更：没有启用成员、不在交易时段的组合不算。
func (s *Service) staleEquity(ctx context.Context, logical store.LogicalAccountRecord, accounts []store.TradingAccountRecord, now time.Time) (bool, error) {
	if len(accounts) == 0 || !s.inSession(accounts, now) {
		return false, nil
	}
	latest, found, err := s.reads().LatestEquityPointAtOrBefore(ctx, logical.SpaceID, logical.LogicalAccountID, now.UnixMilli())
	if err != nil {
		return false, err
	}
	since := logical.CreatedAt
	if found {
		since = time.UnixMilli(latest.BucketTime)
	}
	return now.Sub(since) > staleAfter, nil
}
