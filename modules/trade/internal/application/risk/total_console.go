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

// 全部组合风控给管理台和命令行的接口：按（空间，环境，结算币）分桶读写设置、当前值、解除触发记录。

// TotalSettingsView 是一个（空间，环境，结算币）分桶的全部组合风控设置。
type TotalSettingsView struct {
	Environment     string
	SettlementAsset string
	// Effective 按 risksettings.TotalRules() 的顺序。
	Effective []risksettings.Effective
}

// TotalEventStatus 是一条全部组合记录；清仓规则的未解除记录带上同分桶各组合清仓进度的汇总。
type TotalEventStatus struct {
	store.RiskTotalEventRecord
	// FlattenStatus：RUNNING 有组合在清仓，PARTIAL 有组合没清完，COMPLETED 都清完了；空表示还有组合没开始。
	FlattenStatus string
	// FlattenIncomplete 是清仓部分完成或失败的组合名。
	FlattenIncomplete []string
}

// TotalStatus 是一个（空间，环境，结算币）分桶全部组合风控的当前状况。
type TotalStatus struct {
	Environment string
	// SettlementAsset 是该分桶的结算币（也是合计与上限金额的单位）。
	SettlementAsset string
	Restricted      bool
	// Rules 的数值单位是 SettlementAsset；没开启的规则也给当前值。
	Rules  []RuleStatus
	Events []TotalEventStatus
	// Latest 是最近一次合计的权益与时刻；没有数据时为 nil。
	Latest *Point
	// Accounts 是计入合计的组合数。
	Accounts      int
	StaleAccounts []string
	SettingsError string
}

// TotalSettings 读一个（空间，环境，结算币）分桶的全部组合设置。
func (s *Service) TotalSettings(ctx context.Context, spaceID, environment, settlementAsset string) (TotalSettingsView, error) {
	if s == nil || s.Store == nil {
		return TotalSettingsView{}, errors.New("风控服务未配置")
	}
	asset, err := validTotalScope(spaceID, environment, settlementAsset)
	if err != nil {
		return TotalSettingsView{}, err
	}
	settings, err := s.totalSettings(ctx, spaceID, environment, asset)
	if err != nil {
		return TotalSettingsView{}, err
	}
	return TotalSettingsView{Environment: environment, SettlementAsset: asset, Effective: settings.effective}, nil
}

// UpdateTotalSettings 整份替换一个（空间，环境，结算币）分桶的全部组合设置。生效设置变了的规则，它未解除的只告警记录结束，
// 下一轮按新设置重新判断；已经限制开仓的记录不受影响。
func (s *Service) UpdateTotalSettings(ctx context.Context, spaceID, environment, settlementAsset string, document risksettings.Document) error {
	if s == nil || s.Store == nil {
		return errors.New("风控服务未配置")
	}
	asset, err := validTotalScope(spaceID, environment, settlementAsset)
	if err != nil {
		return err
	}
	settings, encodedRules, err := risksettings.CanonicalTotal(document)
	if err != nil {
		return fmt.Errorf("%w: %s", store.ErrInvalidRecord, err.Error())
	}
	after := risksettings.TotalEffective(settings)
	now := s.now().UnixMilli()
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		previous, err := readTotalSettings(tx.GetRiskTotalSettings, spaceID, environment, asset)
		if err != nil && !errors.Is(err, ErrSettingsUnreadable) {
			return err
		}
		if len(settings) == 0 {
			if err := tx.DeleteRiskTotalSettings(spaceID, environment, asset); err != nil {
				return err
			}
		} else if err := tx.PutRiskTotalSettings(store.RiskTotalSettingsRecord{
			SpaceID: spaceID, Environment: environment, SettlementAsset: asset, RulesJSON: encodedRules,
		}); err != nil {
			return err
		}
		return releaseStaleTotalAlerts(tx, spaceID, environment, asset, previous, after, now)
	})
}

// releaseStaleTotalAlerts 结束生效设置变了的规则上未解除的只告警记录。
func releaseStaleTotalAlerts(tx *store.Tx, spaceID, environment, settlementAsset string, previous totalSettings,
	after []risksettings.Effective, now int64,
) error {
	active, err := tx.ListRiskTotalEvents(store.RiskTotalEventQuery{
		SpaceID: spaceID, Environment: environment, SettlementAsset: settlementAsset, ActiveOnly: true,
	})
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
	_, err = tx.ReleaseRiskTotalEvents(spaceID, environment, settlementAsset, ids, store.RiskReleaseSettings, "风控设置已修改", now)
	return err
}

// TotalStatuses 返回一个空间的全部组合风控状况（按环境与结算币分桶）：
// environment 为空时返回三个环境；settlementAsset 为空时返回每个环境下空间默认结算币以及所有存在组合、设置或未解除记录的结算币分桶。
func (s *Service) TotalStatuses(ctx context.Context, spaceID, environment, settlementAsset string) ([]TotalStatus, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New("风控服务未配置")
	}
	if strings.TrimSpace(spaceID) == "" {
		return nil, fmt.Errorf("%w: 缺少空间", store.ErrInvalidRecord)
	}
	environments := TotalEnvironments()
	if environment != "" {
		if err := validTotalEnvironment(environment); err != nil {
			return nil, err
		}
		environments = []string{environment}
	}
	var filterAsset string
	if settlementAsset != "" {
		var err error
		filterAsset, err = normalizeTotalSettlementAsset(settlementAsset)
		if err != nil {
			return nil, err
		}
	}
	logicals, err := s.Store.ListAllLogicalAccounts(ctx)
	if err != nil {
		return nil, err
	}
	savedSettings, err := s.Store.ListRiskTotalSettings(ctx, spaceID, environment)
	if err != nil {
		return nil, err
	}
	activeEvents, err := s.Store.ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{
		SpaceID: spaceID, Environment: environment, SettlementAsset: filterAsset, ActiveOnly: true,
	})
	if err != nil {
		return nil, err
	}
	now := s.now()
	_, defaultAsset := totalMarket(spaceID)
	statuses := make([]TotalStatus, 0, len(environments))
	for _, env := range environments {
		var assets []string
		if filterAsset != "" {
			assets = []string{filterAsset}
		} else {
			assets = totalBucketAssets(spaceID, env, defaultAsset, logicals, savedSettings, activeEvents)
		}
		for _, asset := range assets {
			status, err := s.totalStatus(ctx, logicals, spaceID, env, asset, now)
			if err != nil {
				return nil, err
			}
			statuses = append(statuses, status)
		}
	}
	return statuses, nil
}

// totalBucketAssets 汇总一个（空间，环境）下所有应展示的结算币分桶：默认结算币置顶，其余按字母序排列。
func totalBucketAssets(
	spaceID, environment, defaultAsset string,
	logicals []store.LogicalAccountRecord,
	settings []store.RiskTotalSettingsRecord,
	events []store.RiskTotalEventRecord,
) []string {
	seen := map[string]struct{}{defaultAsset: {}}
	for _, logical := range logicals {
		if logical.SpaceID == spaceID && logical.Environment == environment && logical.SettlementAsset != "" {
			seen[logical.SettlementAsset] = struct{}{}
		}
	}
	for _, row := range settings {
		if row.SpaceID == spaceID && row.Environment == environment && row.SettlementAsset != "" {
			seen[row.SettlementAsset] = struct{}{}
		}
	}
	for _, event := range events {
		if event.SpaceID == spaceID && event.Environment == environment && event.SettlementAsset != "" {
			seen[event.SettlementAsset] = struct{}{}
		}
	}
	assets := make([]string, 0, len(seen))
	for asset := range seen {
		if asset != defaultAsset {
			assets = append(assets, asset)
		}
	}
	slices.Sort(assets)
	return append([]string{defaultAsset}, assets...)
}

func (s *Service) totalStatus(ctx context.Context, logicals []store.LogicalAccountRecord, spaceID, environment, settlementAsset string,
	now time.Time,
) (TotalStatus, error) {
	status := TotalStatus{Environment: environment, SettlementAsset: settlementAsset}
	active, err := s.Store.ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{
		SpaceID: spaceID, Environment: environment, SettlementAsset: settlementAsset, ActiveOnly: true,
	})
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
	settings, err := s.totalSettings(ctx, spaceID, environment, settlementAsset)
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
	released, err := s.Store.LastRiskTotalReleaseTimes(ctx, spaceID, environment, settlementAsset)
	if err != nil {
		return TotalStatus{}, err
	}
	data, err := s.loadTotal(ctx, logicals, spaceID, environment, settlementAsset, now)
	if err != nil {
		return TotalStatus{}, err
	}
	status.Accounts, status.StaleAccounts = len(data.members), data.stale
	for _, item := range settings.effective {
		evaluation := data.evaluate(item.Rule, released[string(item.Rule)], now)
		if current := evaluation.Current; current != nil && item.Rule == risksettings.RuleDailyLossAmount {
			status.Latest = &Point{BucketTime: current.PointTime, Equity: current.Equity, Degraded: evaluation.degraded}
		}
		status.Rules = append(status.Rules, RuleStatus{Effective: item, Readings: evaluation.RuleReadings})
	}
	return status, nil
}

// TotalEventStatus 给全部组合清仓记录补上同分桶各组合清仓进度的汇总；没有启用成员的组合不清仓，不计入。
func (s *Service) TotalEventStatus(ctx context.Context, logicals []store.LogicalAccountRecord, event store.RiskTotalEventRecord) (TotalEventStatus, error) {
	entry := TotalEventStatus{RiskTotalEventRecord: event}
	if !event.Active() || event.Action != string(risksettings.ActionPauseFlatten) {
		return entry, nil
	}
	var running, waiting, total int
	for _, logical := range logicals {
		if logical.SpaceID != event.SpaceID || logical.Environment != event.Environment || logical.SettlementAsset != event.SettlementAsset {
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

// ReleaseTotal 按记录 ID 人工解除一个（空间，环境，结算币）分桶的全部组合记录：ID 必须都未解除；
// 解除限制开仓记录时，本分桶内任何组合有清仓类动作在进行就拒绝（和单个组合一样）。解除后各策略组合仍要分别恢复自动执行。
func (s *Service) ReleaseTotal(ctx context.Context, spaceID, environment, settlementAsset string, eventIDs []string, note string) error {
	if s == nil || s.Store == nil {
		return errors.New("风控服务未配置")
	}
	asset, err := validTotalScope(spaceID, environment, settlementAsset)
	if err != nil {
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
		active, err := tx.ListRiskTotalEvents(store.RiskTotalEventQuery{
			SpaceID: spaceID, Environment: environment, SettlementAsset: asset, ActiveOnly: true,
		})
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
				if logical.SpaceID != spaceID || logical.Environment != environment || logical.SettlementAsset != asset {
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
		_, err = tx.ReleaseRiskTotalEvents(spaceID, environment, asset, ids, store.RiskReleaseUser, note, now)
		return err
	})
}
