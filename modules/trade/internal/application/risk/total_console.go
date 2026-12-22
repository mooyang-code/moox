package risk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

// 全部组合风控给管理台和命令行的接口：读写设置、当前读数、解除触发记录。

// TotalSettingsView 是一个空间、环境的全部组合风控设置。
type TotalSettingsView struct {
	Environment string
	// Effective 按 risksettings.TotalRules() 的顺序。
	Effective []risksettings.Effective
}

// TotalEventStatus 是一条全部组合记录；清仓规则的未解除记录带上各组合清仓进度的汇总。
type TotalEventStatus struct {
	store.RiskTotalEventRecord
	// FlattenStatus：RUNNING 有组合在清仓，PARTIAL 有组合没清完，COMPLETED 都清完了；空表示还有组合没开始。
	FlattenStatus string
	// FlattenIncomplete 是清仓部分完成或失败的组合名。
	FlattenIncomplete []string
}

// TotalStatus 是一个空间、环境全部组合风控的当前状况。
type TotalStatus struct {
	Environment string
	// Currency 是合计与上限金额的计价币。
	Currency   string
	Restricted bool
	// Rules 的读数单位是 Currency；没开启的规则也给当前值。
	Rules  []RuleStatus
	Events []TotalEventStatus
	// Latest 是最近一次合计的权益与时刻；没有数据时为 nil。
	Latest *Point
	// Accounts 是计入合计的组合数；ExcludedAccounts 是按别的币种结算、没有计入的组合。
	Accounts         int
	ExcludedAccounts []string
	StaleAccounts    []string
	SettingsError    string
}

// TotalSettings 读一个空间、环境的全部组合设置。
func (s *Service) TotalSettings(ctx context.Context, spaceID, environment string) (TotalSettingsView, error) {
	if s == nil || s.Store == nil {
		return TotalSettingsView{}, errors.New("风控服务未配置")
	}
	if err := validTotalScope(spaceID, environment); err != nil {
		return TotalSettingsView{}, err
	}
	settings, err := s.totalSettings(ctx, spaceID, environment)
	if err != nil {
		return TotalSettingsView{}, err
	}
	return TotalSettingsView{Environment: environment, Effective: settings.effective}, nil
}

// UpdateTotalSettings 整份替换一个空间、环境的全部组合设置。生效设置变了的规则，它未解除的只告警记录结束，
// 下一轮按新设置重新判断；已经限制开仓的记录不受影响。
func (s *Service) UpdateTotalSettings(ctx context.Context, spaceID, environment string, document risksettings.Document) error {
	if s == nil || s.Store == nil {
		return errors.New("风控服务未配置")
	}
	if err := validTotalScope(spaceID, environment); err != nil {
		return err
	}
	settings, encodedRules, err := risksettings.CanonicalTotal(document)
	if err != nil {
		return fmt.Errorf("%w: %s", store.ErrInvalidRecord, err.Error())
	}
	after := risksettings.TotalEffective(settings)
	now := s.now().UnixMilli()
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		previous, err := readTotalSettings(tx.GetRiskTotalSettings, spaceID, environment)
		if err != nil && !errors.Is(err, ErrSettingsUnreadable) {
			return err
		}
		if len(settings) == 0 {
			if err := tx.DeleteRiskTotalSettings(spaceID, environment); err != nil {
				return err
			}
		} else if err := tx.PutRiskTotalSettings(store.RiskTotalSettingsRecord{
			SpaceID: spaceID, Environment: environment, RulesJSON: encodedRules,
		}); err != nil {
			return err
		}
		return releaseStaleTotalAlerts(tx, spaceID, environment, previous, after, now)
	})
}

// releaseStaleTotalAlerts 结束生效设置变了的规则上未解除的只告警记录。
func releaseStaleTotalAlerts(tx *store.Tx, spaceID, environment string, previous totalSettings,
	after []risksettings.Effective, now int64,
) error {
	active, err := tx.ListRiskTotalEvents(store.RiskTotalEventQuery{SpaceID: spaceID, Environment: environment, ActiveOnly: true})
	if err != nil {
		return err
	}
	var ids []string
	for _, event := range active {
		if event.Action != string(risksettings.ActionAlert) {
			continue
		}
		rule := risksettings.Rule(event.Rule)
		old, oldOK := findSetting(previous.effective, rule)
		current, currentOK := findSetting(after, rule)
		if oldOK && currentOK && old.Enabled == current.Enabled && old.Action == current.Action && old.Limit.Cmp(current.Limit) == 0 {
			continue
		}
		ids = append(ids, event.EventID)
	}
	if len(ids) == 0 {
		return nil
	}
	_, err = tx.ReleaseRiskTotalEvents(spaceID, environment, ids, store.RiskReleaseSettings, "风控设置已修改", now)
	return err
}

// TotalStatuses 返回一个空间的全部组合风控状况；environment 为空时返回三个环境。
func (s *Service) TotalStatuses(ctx context.Context, spaceID, environment string) ([]TotalStatus, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("风控服务未配置")
	}
	environments := TotalEnvironments()
	if environment != "" {
		environments = []string{environment}
	}
	for _, item := range environments {
		if err := validTotalScope(spaceID, item); err != nil {
			return nil, err
		}
	}
	logicals, err := s.Store.ListAllLogicalAccounts(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	statuses := make([]TotalStatus, 0, len(environments))
	for _, item := range environments {
		status, err := s.totalStatus(ctx, logicals, spaceID, item, now)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func (s *Service) totalStatus(ctx context.Context, logicals []store.LogicalAccountRecord, spaceID, environment string,
	now time.Time,
) (TotalStatus, error) {
	_, currency := totalMarket(spaceID)
	status := TotalStatus{Environment: environment, Currency: currency}
	active, err := s.Store.ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{SpaceID: spaceID, Environment: environment, ActiveOnly: true})
	if err != nil {
		return TotalStatus{}, err
	}
	for _, event := range active {
		entry, err := s.TotalEventStatus(ctx, logicals, event)
		if err != nil {
			return TotalStatus{}, err
		}
		status.Restricted = status.Restricted || event.Restricting()
		status.Events = append(status.Events, entry)
	}
	settings, err := s.totalSettings(ctx, spaceID, environment)
	if errors.Is(err, ErrSettingsUnreadable) {
		status.SettingsError = err.Error()
		for _, item := range risksettings.TotalEffective(nil) {
			status.Rules = append(status.Rules, RuleStatus{Effective: item, Readings: RuleReadings{Rule: item.Rule}})
		}
		return status, nil
	}
	if err != nil {
		return TotalStatus{}, err
	}
	released, err := s.Store.LastRiskTotalReleaseTimes(ctx, spaceID, environment)
	if err != nil {
		return TotalStatus{}, err
	}
	data, err := s.loadTotal(ctx, logicals, spaceID, environment, now)
	if err != nil {
		return TotalStatus{}, err
	}
	status.Accounts, status.ExcludedAccounts, status.StaleAccounts = len(data.members), data.excluded, data.stale
	for _, item := range settings.effective {
		evaluation := data.evaluate(item.Rule, released[string(item.Rule)], now)
		if current := evaluation.Current; current != nil && item.Rule == risksettings.RuleDailyLossAmount {
			status.Latest = &Point{BucketTime: current.PointTime, Equity: current.Equity, Degraded: evaluation.degraded}
		}
		status.Rules = append(status.Rules, RuleStatus{Effective: item, Readings: evaluation.RuleReadings})
	}
	return status, nil
}

// TotalEventStatus 给全部组合清仓记录补上各组合清仓进度的汇总；没有启用成员的组合不清仓，不计入。
func (s *Service) TotalEventStatus(ctx context.Context, logicals []store.LogicalAccountRecord, event store.RiskTotalEventRecord) (TotalEventStatus, error) {
	entry := TotalEventStatus{RiskTotalEventRecord: event}
	if !event.Active() || event.Action != string(risksettings.ActionPauseFlatten) {
		return entry, nil
	}
	var running, waiting, total int
	for _, logical := range logicals {
		if logical.SpaceID != event.SpaceID || logical.Environment != event.Environment {
			continue
		}
		accounts, err := s.enabledAccounts(ctx, logical)
		if err != nil {
			return TotalEventStatus{}, err
		}
		if len(accounts) == 0 {
			continue
		}
		total++
		action, err := s.Store.GetOperatorAction(ctx, logical.SpaceID, totalFlattenActionID(event.EventID, logical.LogicalAccountID))
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			waiting++
		case err != nil:
			return TotalEventStatus{}, err
		case action.Status == store.ActionStatusRunning:
			running++
		case action.Status != store.ActionStatusCompleted:
			entry.FlattenIncomplete = append(entry.FlattenIncomplete, logical.Name)
		}
	}
	switch {
	case running > 0:
		entry.FlattenStatus = store.ActionStatusRunning
	case len(entry.FlattenIncomplete) > 0:
		entry.FlattenStatus = store.ActionStatusPartial
	case waiting == 0 && total > 0:
		entry.FlattenStatus = store.ActionStatusCompleted
	}
	return entry, nil
}

// ReleaseTotal 按记录 ID 人工解除一个空间、环境的全部组合记录：ID 必须都未解除；解除限制开仓记录时，这里任何组合
// 有清仓类动作在进行就拒绝（和单个组合一样）。解除后各策略组合仍要分别恢复自动执行。
func (s *Service) ReleaseTotal(ctx context.Context, spaceID, environment string, eventIDs []string, note string) error {
	if s == nil || s.Store == nil {
		return errors.New("风控服务未配置")
	}
	if err := validTotalScope(spaceID, environment); err != nil {
		return err
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return fmt.Errorf("%w: 解除说明不能为空", store.ErrInvalidRecord)
	}
	var ids []string
	for _, id := range eventIDs {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: 没有指定要解除的记录", store.ErrInvalidRecord)
	}
	logicals, err := s.Store.ListAllLogicalAccounts(ctx)
	if err != nil {
		return err
	}
	now := s.now().UnixMilli()
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		active, err := tx.ListRiskTotalEvents(store.RiskTotalEventQuery{SpaceID: spaceID, Environment: environment, ActiveOnly: true})
		if err != nil {
			return err
		}
		restricting := false
		for _, id := range ids {
			index := slices.IndexFunc(active, func(event store.RiskTotalEventRecord) bool { return event.EventID == id })
			if index < 0 {
				return fmt.Errorf("%w：记录不存在或已经解除，请刷新后重试", ErrReleaseRejected)
			}
			restricting = restricting || active[index].Restricting()
		}
		if restricting {
			for _, logical := range logicals {
				if logical.SpaceID != spaceID || logical.Environment != environment {
					continue
				}
				running, err := flattenRunning(tx, spaceID, logical.LogicalAccountID)
				if err != nil {
					return err
				}
				if running {
					return fmt.Errorf("%w：组合 %s 的清仓还在进行中，等它结束后再解除限制", ErrReleaseRejected, logical.Name)
				}
			}
		}
		_, err = tx.ReleaseRiskTotalEvents(spaceID, environment, ids, store.RiskReleaseUser, note, now)
		return err
	})
}
