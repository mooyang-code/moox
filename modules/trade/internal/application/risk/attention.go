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

// Attention 返回告警要用的两组明细：breached 是有未解除触发记录的组合（含只告警），unreadable 是开着规则却读不到
// 数据或设置读不出来的组合。明细只写组合名、规则和状态，不带亏损数字：带变化的数字会让指标序列不断增长。
// 部分组合读取失败时返回已得到的结果和错误。
func (s *Service) Attention(ctx context.Context, now time.Time) (breached, unreadable []string, err error) {
	if s == nil || s.Store == nil {
		return nil, nil, errors.New("风控服务未配置")
	}
	logicals, err := s.Store.ListAllLogicalAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	events, err := s.Store.ListRiskEvents(ctx, store.RiskEventQuery{ActiveOnly: true})
	if err != nil {
		return nil, nil, err
	}
	active := make(map[string][]store.RiskEventRecord, len(events))
	for _, event := range events {
		key := event.SpaceID + "\x00" + event.LogicalAccountID
		active[key] = append(active[key], event)
	}
	var errs []error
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
		}
	}
	return breached, unreadable, errors.Join(errs...)
}

// eventStatus 是一条未解除记录的现状。
func (s *Service) eventStatus(ctx context.Context, event store.RiskEventRecord) (string, error) {
	switch {
	case event.Action == string(risksettings.ActionAlert):
		if event.Degraded {
			return "只告警，有持仓取不到价，读数可能偏大", nil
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
	action, err := s.Store.GetOperatorAction(ctx, event.SpaceID, flattenActionID(event.EventID))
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
		return s.Store.GetRiskSettings(ctx, logical.SpaceID, id)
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
	if err != nil || len(accounts) == 0 || !s.inSession(accounts, now) {
		return "", err
	}
	latest, found, err := s.Store.LatestEquityPointAtOrBefore(ctx, logical.SpaceID, logical.LogicalAccountID, now.UnixMilli())
	if err != nil {
		return "", err
	}
	since := logical.CreatedAt
	if found {
		since = time.UnixMilli(latest.BucketTime)
	}
	if now.Sub(since) <= staleAfter {
		return "", nil
	}
	return "超过 10 分钟没有新的权益数据", nil
}
