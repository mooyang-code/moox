package risk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/rs/xid"
	"trpc.group/trpc-go/trpc-go/log"
)

// 全部组合风控：同一空间、同一环境的组合合计，只看当日亏损；当日起点、时区和交易时段和单个组合一样，金额按空间
// 交易所的计价币。每个组合按单组合口径各算起点和亏损再相加：当天新建的组合只计它自己的盈亏，带进来的本金不会
// 掩盖别的组合的亏损。

// totalScope 是全部组合规则在告警和限制原因里的前缀。
const totalScope = "全部组合"

// TotalEnvironments 是全部组合风控区分的环境。
func TotalEnvironments() []string {
	return []string{
		string(exchange.AccountEnvironmentPaper),
		string(exchange.AccountEnvironmentTestnet),
		string(exchange.AccountEnvironmentProduction),
	}
}

func validTotalEnvironment(environment string) error {
	if !slices.Contains(TotalEnvironments(), environment) {
		return fmt.Errorf("%w: 环境 %q 不支持", store.ErrInvalidRecord, environment)
	}
	return nil
}

func validTotalScope(spaceID, environment string) error {
	if strings.TrimSpace(spaceID) == "" {
		return fmt.Errorf("%w: 缺少空间", store.ErrInvalidRecord)
	}
	return validTotalEnvironment(environment)
}

func environmentLabel(environment string) string {
	switch exchange.AccountEnvironment(environment) {
	case exchange.AccountEnvironmentPaper:
		return "模拟盘"
	case exchange.AccountEnvironmentTestnet:
		return "测试网"
	default:
		return "实盘"
	}
}

// totalMarket 返回一个空间在全部组合风控里的名称和计价币。合计与上限金额按计价币，按别的币种结算的组合不计入合计。
func totalMarket(spaceID string) (label, currency string) {
	switch spaceID {
	case "crypto":
		return "加密", "USDT"
	case "stockcn":
		return "A 股", "CNY"
	case "stockhk":
		return "港股", "HKD"
	case "stockus":
		return "美股", "USD"
	default:
		return spaceID, "USDT"
	}
}

// totalScopeLabel 是告警和日志里的范围名，例如“全部组合（A 股模拟盘）”。
func totalScopeLabel(spaceID, environment string) string {
	label, _ := totalMarket(spaceID)
	return totalScope + "（" + label + environmentLabel(environment) + "）"
}

// totalFlattenActionID 是全部组合记录对某个组合清仓的动作号。
func totalFlattenActionID(eventID, logicalAccountID string) string {
	return flattenActionPrefix + eventID + "-" + logicalAccountID
}

// totalSettings 是一个空间、环境读出来的全部组合设置及其原文。
type totalSettings struct {
	row       store.RiskTotalSettingsRecord
	effective []risksettings.Effective
}

type totalSettingsReader func(spaceID, environment string) (store.RiskTotalSettingsRecord, bool, error)

func readTotalSettings(read totalSettingsReader, spaceID, environment string) (totalSettings, error) {
	row, _, err := read(spaceID, environment)
	if err != nil {
		return totalSettings{}, err
	}
	settings, err := risksettings.ParseTotal(row.RulesJSON)
	if err != nil {
		return totalSettings{row: row}, fmt.Errorf("%w（全部组合）：%w", ErrSettingsUnreadable, err)
	}
	return totalSettings{row: row, effective: risksettings.TotalEffective(settings)}, nil
}

func (s *Service) totalSettings(ctx context.Context, spaceID, environment string) (totalSettings, error) {
	return readTotalSettings(func(space, env string) (store.RiskTotalSettingsRecord, bool, error) {
		return s.reads().GetRiskTotalSettings(ctx, space, env)
	}, spaceID, environment)
}

// totalMember 是一个计入合计的组合。
type totalMember struct {
	input Input
	flows flowIndex
}

// totalData 是一个空间、环境一次合计用的数据。
type totalData struct {
	location *time.Location
	members  []totalMember
	// excluded 是按别的币种结算、没有计入的组合（带结算币）；stale 是超过 10 分钟没有新权益数据的组合。
	excluded, stale []string
	// inSession 报告现在有没有计入的组合在交易时段内（全天交易的组合恒为真）。
	inSession bool
}

// loadTotal 读出一个空间、环境全部组合当日的权益点与现金流。
func (s *Service) loadTotal(ctx context.Context, logicals []store.LogicalAccountRecord, spaceID, environment string,
	now time.Time,
) (totalData, error) {
	location, err := dayLocation(spaceID)
	if err != nil {
		return totalData{}, err
	}
	_, currency := totalMarket(spaceID)
	data := totalData{location: location}
	for _, logical := range logicals {
		if logical.SpaceID != spaceID || logical.Environment != environment {
			continue
		}
		if logical.SettlementAsset != currency {
			data.excluded = append(data.excluded, logical.Name+"（"+logical.SettlementAsset+"）")
			continue
		}
		accounts, err := s.enabledAccounts(ctx, logical)
		if err != nil {
			return totalData{}, err
		}
		data.inSession = data.inSession || s.inSession(accounts, now)
		stale, err := s.staleEquity(ctx, logical, accounts, now)
		if err != nil {
			return totalData{}, err
		}
		if stale {
			data.stale = append(data.stale, logical.Name)
		}
		input, err := s.input(ctx, logical, []risksettings.Rule{risksettings.RuleDailyLossAmount}, nil, 0, now)
		if err != nil {
			return totalData{}, fmt.Errorf("组合 %s：%w", logical.Name, err)
		}
		if len(input.Points) == 0 {
			continue
		}
		data.members = append(data.members, totalMember{input: input, flows: newFlowIndex(input.Cashflows)})
	}
	return data, nil
}

// totalRule 是一条全部组合规则的合计读数。
type totalRule struct {
	RuleReadings
	// degraded 表示当前读数里有组合是当天才出现的降级估值。
	degraded bool
}

// memberReading 是一个组合对某条规则的读数：亏损金额、起点权益、净流入与当前权益。
type memberReading struct {
	current, previous *Reading
	points            []Point
	dayStartDegraded  bool
}

func (m memberReading) degraded(bucket int64) bool {
	index := sort.Search(len(m.points), func(i int) bool { return m.points[i].BucketTime >= bucket })
	return !m.dayStartDegraded && index < len(m.points) && m.points[index].BucketTime == bucket && m.points[index].Degraded
}

// evaluate 合计一条规则的读数；releasedAt 是这条规则最近一次人工解除时刻。当前值取各组合最新的读数，上一次值取
// 各组合自己的上一个读数（只有一个读数的沿用当前值）：某个组合一次异常读数、之后没有新点时不会被两次都计进去。
// 两点确认看的是合计而不是每个组合，两个组合在相邻两分钟各出一次异常读数时仍可能触发。两次值的时刻取全部读数里
// 最近的两个，超限要求它们都在确认窗口内。
func (d totalData) evaluate(rule risksettings.Rule, releasedAt int64, now time.Time) totalRule {
	dayStart := DayStart(now, d.location)
	result := totalRule{RuleReadings: RuleReadings{Rule: rule, Since: max(dayStart, releasedAt)}}
	readings := make([]memberReading, 0, len(d.members))
	var last int64
	for _, member := range d.members {
		input := member.input
		input.ReleasedAt = map[risksettings.Rule]int64{risksettings.RuleDailyLossAmount: releasedAt}
		own := dailyReadings(input, member.flows, risksettings.RuleDailyLossAmount, dayStart)
		if own.Current == nil && own.Since > dayStart {
			// 解除后还没有新点（取不到数）：按最后一个点计，亏损为 0，权益仍进分母。
			point := input.Points[len(input.Points)-1]
			own.Current = &Reading{
				PointTime: point.BucketTime, BaseTime: point.BucketTime, BaseEquity: point.Equity,
				NetCashflow: shared.Zero(), Equity: point.Equity,
			}
		}
		if own.Current == nil {
			continue
		}
		item := memberReading{current: own.Current, previous: own.Previous, points: input.Points}
		if index, ok := dayBaseIndex(input.Points, dayStart); ok {
			_, item.dayStartDegraded = dailyBase(input.Points, index, member.flows)
		}
		readings = append(readings, item)
		last = max(last, own.Current.PointTime)
	}
	if len(readings) == 0 {
		return result
	}
	var previous int64
	for _, item := range readings {
		for _, reading := range []*Reading{item.current, item.previous} {
			if reading != nil && reading.PointTime < last {
				previous = max(previous, reading.PointTime)
			}
		}
	}
	sum := func(bucket int64, pick func(memberReading) *Reading) *Reading {
		base, net, equity := shared.Zero(), shared.Zero(), shared.Zero()
		for _, item := range readings {
			reading := pick(item)
			base = base.Add(reading.BaseEquity)
			net = net.Add(reading.NetCashflow)
			equity = equity.Add(reading.Equity)
		}
		value := base.Add(net).Sub(equity)
		if rule == risksettings.RuleDailyLossRatio {
			denominator := base
			if net.Cmp(shared.Zero()) > 0 {
				denominator = denominator.Add(net)
			}
			if denominator.Cmp(shared.Zero()) <= 0 {
				return nil
			}
			value = performance.RoundHalfUp(value.Div(denominator), ratioScale)
		}
		return &Reading{PointTime: bucket, Value: value, BaseTime: result.Since, BaseEquity: base, NetCashflow: net, Equity: equity}
	}
	result.Current = sum(last, func(item memberReading) *Reading { return item.current })
	if previous > 0 {
		result.Previous = sum(previous, func(item memberReading) *Reading { return cmp.Or(item.previous, item.current) })
	}
	result.degraded = slices.ContainsFunc(readings, func(item memberReading) bool {
		return item.degraded(item.current.PointTime)
	})
	return result
}

// totalKey 是全部组合风控的范围：一个空间、一个环境。
type totalKey struct{ spaceID, environment string }

// totalKeys 按空间、环境列出有组合账户的范围。
func totalKeys(logicals []store.LogicalAccountRecord) []totalKey {
	var keys []totalKey
	for _, logical := range logicals {
		if key := (totalKey{logical.SpaceID, logical.Environment}); !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// checkTotals 按空间、环境判断全部组合规则：结束前一天的只告警记录，超限就写记录并暂停这个空间、环境里仍在自动
// 执行的策略组合。单个范围出错不影响其他范围。
func (s *Service) checkTotals(ctx context.Context, logicals []store.LogicalAccountRecord) error {
	var errs []error
	for _, key := range totalKeys(logicals) {
		if err := s.checkTotal(ctx, logicals, key.spaceID, key.environment); err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", totalScopeLabel(key.spaceID, key.environment), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) checkTotal(ctx context.Context, logicals []store.LogicalAccountRecord, spaceID, environment string) error {
	now := s.now()
	active, err := s.reads().ListRiskTotalEvents(ctx, store.RiskTotalEventQuery{SpaceID: spaceID, Environment: environment, ActiveOnly: true})
	if err != nil {
		return err
	}
	active, rollErr := s.rollTotalDay(ctx, spaceID, environment, active, now)
	settings, err := s.totalSettings(ctx, spaceID, environment)
	if err != nil {
		return errors.Join(rollErr, err)
	}
	var pending []risksettings.Effective
	for _, item := range risksettings.Enabled(settings.effective) {
		if !slices.ContainsFunc(active, func(event store.RiskTotalEventRecord) bool { return event.Rule == string(item.Rule) }) {
			pending = append(pending, item)
		}
	}
	if len(pending) == 0 {
		return rollErr
	}
	released, err := s.reads().LastRiskTotalReleaseTimes(ctx, spaceID, environment)
	if err != nil {
		return errors.Join(rollErr, err)
	}
	manualAt, err := s.reads().LatestManualCashflowAtByEnvironment(ctx, spaceID, environment)
	if err != nil {
		return errors.Join(rollErr, err)
	}
	data, err := s.loadTotal(ctx, logicals, spaceID, environment, now)
	if err != nil {
		return errors.Join(rollErr, err)
	}
	// 和单个组合一样，不在交易时段的不判断。
	if !data.inSession {
		return rollErr
	}
	seen := totalBasis{row: settings.row, released: released, manualAt: manualAt}
	errs := []error{rollErr}
	for _, item := range pending {
		evaluation := data.evaluate(item.Rule, released[string(item.Rule)], now)
		if !evaluation.Breached(item.Setting.Limit, now) {
			continue
		}
		errs = append(errs, s.triggerTotal(ctx, spaceID, environment, item, evaluation, seen, now))
	}
	return errors.Join(errs...)
}

// rollTotalDay 结束前一天留下的全部组合只告警记录，返回仍未解除的记录。
func (s *Service) rollTotalDay(ctx context.Context, spaceID, environment string, active []store.RiskTotalEventRecord,
	now time.Time,
) ([]store.RiskTotalEventRecord, error) {
	location, err := dayLocation(spaceID)
	if err != nil {
		return active, err
	}
	dayStart := DayStart(now, location)
	var ids []string
	remaining := make([]store.RiskTotalEventRecord, 0, len(active))
	for _, event := range active {
		if event.Action == string(risksettings.ActionAlert) && event.TriggeredAt < dayStart {
			ids = append(ids, event.EventID)
			continue
		}
		remaining = append(remaining, event)
	}
	if len(ids) == 0 {
		return active, nil
	}
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		_, err := tx.ReleaseRiskTotalEvents(spaceID, environment, ids, store.RiskReleaseDayRoll, "跨日自动结束", now.UnixMilli())
		return err
	}); err != nil {
		return active, err
	}
	return remaining, nil
}

// totalBasis 是一次合计判断依据的、用户可能同时改动的数据。
type totalBasis struct {
	row      store.RiskTotalSettingsRecord
	released map[string]int64
	manualAt int64
}

func (b totalBasis) unchanged(tx *store.Tx, spaceID, environment string) (bool, error) {
	row, _, err := tx.GetRiskTotalSettings(spaceID, environment)
	if err != nil {
		return false, err
	}
	released, err := tx.LastRiskTotalReleaseTimes(spaceID, environment)
	if err != nil {
		return false, err
	}
	manualAt, err := tx.LatestManualCashflowAtByEnvironment(spaceID, environment)
	if err != nil {
		return false, err
	}
	same := row.RulesJSON == b.row.RulesJSON && manualAt == b.manualAt
	if !same || len(released) != len(b.released) {
		return false, nil
	}
	for rule, at := range released {
		if b.released[rule] != at {
			return false, nil
		}
	}
	return true, nil
}

// triggerTotal 写一条全部组合触发记录；动作限制开仓时同时暂停这个空间、环境里仍在自动执行的策略组合。
func (s *Service) triggerTotal(ctx context.Context, spaceID, environment string,
	item risksettings.Effective, evaluation totalRule, seen totalBasis, now time.Time,
) error {
	action := item.Setting.Action
	// 当天才出现的估值降级可能让亏损是假的，不自动清仓。
	if evaluation.degraded && action == risksettings.ActionPauseFlatten {
		action = risksettings.ActionPause
	}
	reading := *evaluation.Current
	event := store.RiskTotalEventRecord{
		EventID: xid.New().String(), SpaceID: spaceID, Environment: environment, Rule: string(item.Rule), Action: string(action),
		Limit: item.Setting.Limit.String(), Observed: reading.Value.String(),
		BaseTime: reading.BaseTime, BaseEquity: reading.BaseEquity.String(),
		NetCashflow: reading.NetCashflow.String(), Equity: reading.Equity.String(),
		Degraded: evaluation.degraded, TriggeredAt: now.UnixMilli(),
	}
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		ok, err := seen.unchanged(tx, spaceID, environment)
		if err != nil {
			return err
		}
		if !ok {
			return errBasisChanged
		}
		if err := tx.InsertRiskTotalEvent(event); err != nil {
			return err
		}
		if !action.Restricts() {
			return nil
		}
		// 在事务里整批暂停：本轮开始之后才建好、恢复的策略组合也要停下（策略目标单只靠暂停挡住）。
		return tx.PauseActiveStrategyLogicalAccounts(spaceID, environment,
			store.RiskPause(totalScope+item.Rule.Label()+item.Rule.Breach()))
	})
	if errors.Is(err, errBasisChanged) || errors.Is(err, store.ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	_, currency := totalMarket(spaceID)
	log.WarnContextf(ctx, "风控触发：%s%s 读数 %s（上限 %s），起点权益 %s、净流入 %s、当前权益 %s %s，动作 %s",
		totalScopeLabel(spaceID, environment), item.Rule.Label(), event.Observed, event.Limit,
		event.BaseEquity, event.NetCashflow, event.Equity, currency, event.Action)
	return nil
}
