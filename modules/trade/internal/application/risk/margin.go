package risk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/risk/margin"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/rs/xid"
	"trpc.group/trpc-go/trpc-go/log"
)

// marginBreach 是一条超限的保证金规则：数值最低的一个和全部超限账户的说明。
type marginBreach struct {
	item   risksettings.Effective
	worst  margin.Reading
	detail string
}

// RunMargin 每分钟检查各实盘组合的保证金率：超限时写触发记录，按动作暂停、减仓或清仓。单个组合出错不影响其他组合。
func (s *Service) RunMargin(ctx context.Context) error {
	if s == nil || s.Store == nil || s.Margin == nil {
		return errors.New("保证金率风控服务未配置")
	}
	logicals, err := s.reads().ListAllLogicalAccounts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, logical := range logicals {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := s.checkMargin(ctx, logical); err != nil {
			errs = append(errs, fmt.Errorf("组合 %s：%w", logical.Name, err))
		}
	}
	return errors.Join(errs...)
}

// checkMargin 对一个组合账户检查一遍：先做完上次减仓的归集，再判断、记录、执行最重的动作。只对实盘组合判断。
func (s *Service) checkMargin(ctx context.Context, logical store.LogicalAccountRecord) error {
	if logical.ExecutionMode() != string(exchange.ExecutionModeLive) {
		return nil
	}
	accounts, err := s.enabledAccounts(ctx, logical)
	if err != nil {
		return err
	}
	if err := s.Margin.FollowUp(ctx, logical, accounts); err != nil {
		return err
	}
	rows, err := readRows(func(id string) (store.RiskSettingsRecord, bool, error) {
		return s.reads().GetRiskSettings(ctx, logical.SpaceID, id)
	}, logical.LogicalAccountID)
	if err != nil {
		return err
	}
	rules := marginRules(rows)
	if len(rules) == 0 {
		return nil
	}
	readings, err := s.Margin.Readings(ctx, accounts)
	if err != nil {
		return err
	}
	breached, safe := marginBreaches(rules, readings)
	if len(breached) == 0 {
		if safe {
			return s.Margin.Recover(ctx, logical)
		}
		return nil
	}
	now := s.now()
	active, err := s.activeEvents(ctx, logical)
	if err != nil {
		return err
	}
	released, err := s.reads().LastRiskReleaseTimes(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return err
	}
	// 动作重的先记：同一轮里清仓与减仓都要时，组合按清仓的原因暂停，不写成减仓待执行。
	slices.SortStableFunc(breached, func(a, b marginBreach) int {
		return b.item.Setting.Action.Severity() - a.item.Setting.Action.Severity()
	})
	var errs []error
	for _, breach := range breached {
		if _, ok := activeEvent(active, breach.item.Rule); ok {
			continue
		}
		errs = append(errs, s.recordMargin(ctx, logical, breach, rows, released, now))
	}
	// 记录和暂停刚写过，重读组合和记录再决定动作。
	logical, err = s.reads().GetLogicalAccount(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	active, err = s.activeEvents(ctx, logical)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	// 有清仓记录时不按比例减仓：清仓覆盖减仓，先减仓会占住组合的动作，清仓要等减仓结束才能发起。
	// 读不到全部组合的记录时照常减仓（朝降低风险的方向）。
	flattening, err := s.hasFlattenRecord(ctx, logical, active)
	if err != nil {
		errs = append(errs, err)
	}
	if ratio := reduceRatio(breached, active); !flattening && ratio.Cmp(shared.Zero()) > 0 {
		details := make([]string, 0, len(breached))
		for _, breach := range breached {
			details = append(details, breach.detail)
		}
		errs = append(errs, s.Margin.Deleverage(ctx, logical, ratio, strings.Join(details, "；")))
	}
	// 触发后马上撤开仓挂单、发起清仓，不等下一轮。
	errs = append(errs, s.enforce(ctx, logical))
	return errors.Join(errs...)
}

// marginRules 返回开启的保证金规则。设置读不出来时按内置默认照常保护，读不出来本身由告警上报。
func marginRules(rows settingsRows) []risksettings.Effective {
	effective, err := rows.merge()
	if err != nil {
		effective = risksettings.Merge(nil, nil)
	}
	return slices.DeleteFunc(risksettings.Enabled(effective), func(item risksettings.Effective) bool { return !item.Rule.Margin() })
}

// marginBreaches 按规则归并超限的账户；safe 表示有账户读出了数、且没有超过对应规则的阈值。
func marginBreaches(rules []risksettings.Effective, readings []margin.Reading) (breached []marginBreach, safe bool) {
	for _, item := range rules {
		var found *marginBreach
		for _, reading := range readings {
			if reading.Rule != item.Rule {
				continue
			}
			if !reading.Breached(item.Setting.Limit) {
				safe = true
				continue
			}
			detail := reading.Describe(item.Setting.Limit)
			if found == nil {
				found = &marginBreach{item: item, worst: reading, detail: detail}
				continue
			}
			found.detail += "；" + detail
			if reading.Value.Cmp(found.worst.Value) < 0 {
				found.worst = reading
			}
		}
		if found != nil {
			breached = append(breached, *found)
		}
	}
	return breached, safe
}

func activeEvent(active []store.RiskEventRecord, rule risksettings.Rule) (store.RiskEventRecord, bool) {
	index := slices.IndexFunc(active, func(event store.RiskEventRecord) bool { return event.Rule == string(rule) })
	if index < 0 {
		return store.RiskEventRecord{}, false
	}
	return active[index], true
}

// hasFlattenRecord 报告组合有没有未解除的清仓记录：自己任一规则的，或所在空间、环境、结算币分桶全部组合的。
func (s *Service) hasFlattenRecord(ctx context.Context, logical store.LogicalAccountRecord, active []store.RiskEventRecord) (bool, error) {
	if slices.ContainsFunc(active, func(event store.RiskEventRecord) bool {
		return event.Action == string(risksettings.ActionPauseFlatten)
	}) {
		return true, nil
	}
	totals, err := s.reads().ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{
		SpaceID: logical.SpaceID, Environment: logical.Environment, SettlementAsset: logical.SettlementAsset, ActiveOnly: true,
	})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(totals, func(event store.RiskTotalEventRecord) bool {
		return event.Action == string(risksettings.ActionPauseFlatten)
	}), nil
}

// reduceRatio 返回这一轮要减仓的比例：超限规则的记录和当前设置都是“暂停并减仓”时取比例最大的一个。改设置不会让
// 已有记录换一种更重的动作。不减仓时返回 0。
func reduceRatio(breached []marginBreach, active []store.RiskEventRecord) shared.Decimal {
	ratio := shared.Zero()
	for _, breach := range breached {
		event, ok := activeEvent(active, breach.item.Rule)
		if !ok || risksettings.Action(event.Action) != risksettings.ActionPauseReduce {
			continue
		}
		setting := breach.item.Setting
		if setting.Action == risksettings.ActionPauseReduce && setting.ReduceRatio.Cmp(ratio) > 0 {
			ratio = setting.ReduceRatio
		}
	}
	return ratio
}

// recordMargin 写一条保证金规则的触发记录。策略组合按动作暂停：减仓的先记成“减仓待执行”，减仓发出后改写。
func (s *Service) recordMargin(ctx context.Context, logical store.LogicalAccountRecord, breach marginBreach,
	seen settingsRows, released map[string]int64, now time.Time,
) error {
	rule, action := breach.item.Rule, breach.item.Setting.Action
	event := store.RiskEventRecord{
		SpaceID: logical.SpaceID, EventID: xid.New().String(), LogicalAccountID: logical.LogicalAccountID,
		Rule: string(rule), Action: string(action), Limit: breach.item.Setting.Limit.String(),
		Observed: breach.worst.Value.String(), TriggeredAt: now.UnixMilli(),
	}
	var pause store.Pause
	switch action {
	case risksettings.ActionPauseReduce:
		pause = store.MarginPause(store.MarginReducePending)
	case risksettings.ActionPause, risksettings.ActionPauseFlatten:
		pause = store.RiskPause(rule.Label() + rule.Breach())
	}
	written, err := s.record(ctx, logical, event, pause, func(tx *store.Tx) (bool, error) {
		return unchangedSince(tx, logical, seen, released)
	})
	if written {
		log.WarnContextf(ctx, "风控触发：组合 %s（%s）%s（%s），动作 %s", logical.Name, logical.LogicalAccountID, rule.Label(), breach.detail, action)
	}
	return err
}
