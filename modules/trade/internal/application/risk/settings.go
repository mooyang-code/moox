package risk

import (
	"context"
	"errors"
	"fmt"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// SettingsView 是空间默认或一个组合的风控设置。
type SettingsView struct {
	// Defaults 是空间默认，Overrides 是组合覆盖（只查空间默认时为空）。
	Defaults, Overrides risksettings.Settings
	// Effective 是按规则合并后的生效设置，按 risksettings.Rules() 的顺序。
	Effective []risksettings.Effective
}

// Settings 读风控设置；logicalAccountID 为空时只返回空间默认。
func (s *Service) Settings(ctx context.Context, spaceID, logicalAccountID string) (SettingsView, error) {
	if s == nil || s.Store == nil {
		return SettingsView{}, errors.New("亏损风控服务未配置")
	}
	if logicalAccountID != "" {
		if _, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID); err != nil {
			return SettingsView{}, err
		}
	}
	defaults, err := s.parsedSettings(ctx, spaceID, "")
	if err != nil {
		return SettingsView{}, fmt.Errorf("空间默认%w", err)
	}
	overrides := risksettings.Settings{}
	if logicalAccountID != "" {
		overrides, err = s.parsedSettings(ctx, spaceID, logicalAccountID)
		if err != nil {
			return SettingsView{}, fmt.Errorf("组合覆盖%w", err)
		}
	}
	return SettingsView{Defaults: defaults, Overrides: overrides, Effective: risksettings.Merge(defaults, overrides)}, nil
}

func (s *Service) parsedSettings(ctx context.Context, spaceID, logicalAccountID string) (risksettings.Settings, error) {
	row, _, err := s.Store.GetRiskSettings(ctx, spaceID, logicalAccountID)
	if err != nil {
		return nil, err
	}
	settings, err := risksettings.Parse(row.RulesJSON)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrSettingsUnreadable, err)
	}
	return settings, nil
}

// UpdateSettings 改空间默认（logicalAccountID 为空）或一个组合的覆盖。文档里没有的规则：默认里表示关闭，覆盖里表示
// 跟随默认；覆盖全部清空时删掉这一行。生效设置变了的规则，它未解除的只告警记录结束，下一轮按新设置重新判断；
// 已经限制开仓的记录不受改设置影响。
func (s *Service) UpdateSettings(ctx context.Context, spaceID, logicalAccountID string, document risksettings.Document) error {
	if s == nil || s.Store == nil {
		return errors.New("亏损风控服务未配置")
	}
	settings, encoded, err := risksettings.Canonical(document)
	if err != nil {
		return fmt.Errorf("%w: %s", store.ErrInvalidRecord, err.Error())
	}
	var affected []string
	if logicalAccountID == "" {
		logicals, err := s.Store.ListLogicalAccounts(ctx, spaceID)
		if err != nil {
			return err
		}
		for _, logical := range logicals {
			affected = append(affected, logical.LogicalAccountID)
		}
	} else {
		affected = []string{logicalAccountID}
	}
	now := s.now().UnixMilli()
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if logicalAccountID != "" {
			if _, err := tx.GetLogicalAccount(spaceID, logicalAccountID); err != nil {
				return err
			}
		}
		before := make(map[string][]risksettings.Effective, len(affected))
		for _, id := range affected {
			before[id] = effectiveInTx(tx, spaceID, id)
		}
		if len(settings) == 0 {
			if err := tx.DeleteRiskSettings(spaceID, logicalAccountID); err != nil {
				return err
			}
		} else if err := tx.PutRiskSettings(store.RiskSettingsRecord{
			SpaceID: spaceID, LogicalAccountID: logicalAccountID, RulesJSON: encoded,
		}); err != nil {
			return err
		}
		for _, id := range affected {
			if err := releaseStaleAlerts(tx, spaceID, id, before[id], effectiveInTx(tx, spaceID, id), now); err != nil {
				return err
			}
		}
		return nil
	})
}

// effectiveInTx 读一个组合的生效设置；原来的设置读不出来时返回 nil（按全部规则都变了处理，改设置本来就是为了修它）。
func effectiveInTx(tx *store.Tx, spaceID, logicalAccountID string) []risksettings.Effective {
	current, err := readSettings(func(id string) (store.RiskSettingsRecord, bool, error) {
		return tx.GetRiskSettings(spaceID, id)
	}, logicalAccountID)
	if err != nil {
		return nil
	}
	return current.effective
}

// releaseStaleAlerts 结束生效设置变了的规则上未解除的只告警记录。
func releaseStaleAlerts(tx *store.Tx, spaceID, logicalAccountID string, before, after []risksettings.Effective, now int64) error {
	active, err := tx.ListRiskEvents(store.RiskEventQuery{SpaceID: spaceID, LogicalAccountID: logicalAccountID, ActiveOnly: true})
	if err != nil {
		return err
	}
	var ids []string
	for _, event := range active {
		if event.Action != string(risksettings.ActionAlert) {
			continue
		}
		rule := risksettings.Rule(event.Rule)
		old, oldOK := findSetting(before, rule)
		current, currentOK := findSetting(after, rule)
		if oldOK && currentOK && old.Enabled == current.Enabled && old.Action == current.Action && old.Limit.Cmp(current.Limit) == 0 {
			continue
		}
		ids = append(ids, event.EventID)
	}
	if len(ids) == 0 {
		return nil
	}
	_, err = tx.ReleaseRiskEvents(spaceID, logicalAccountID, ids, store.RiskReleaseSettings, "风控设置已修改", now)
	return err
}

func findSetting(effective []risksettings.Effective, rule risksettings.Rule) (risksettings.Setting, bool) {
	for _, item := range effective {
		if item.Rule == rule {
			return item.Setting, true
		}
	}
	return risksettings.Setting{}, false
}
