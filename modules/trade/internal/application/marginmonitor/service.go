// Package marginmonitor 是交易计划 4.7 的保证金率监控：币安与 OKX 实盘账户的保证金率跌到阈值以下时，暂停组合并发起按比例减仓（REDUCE），
// 币安普通账户再把现货钱包的 USDT 归集回合约钱包，前后都告警，由用户确认安全后手动恢复。
// 自主下单组合没有自动执行，减仓不暂停组合；上一次风控减仓结束后比值仍不高于阈值就再减一次。
//
// 口径（币安、OKX 生产环境、已启用且就绪的实盘永续账户）：
//   - 币安普通账户（BINANCE_STANDARD）：交易所总权益 ÷ 合约持仓名义，不高于阈值（默认 0.5）时触发。总权益取账户快照的 ExchangeEquity：
//     现货快照不填这个字段，多市场合并时相加，所以普通账户上它就是合约接口的 totalMarginBalance（钱包余额 + 未实现盈亏 + 多资产模式下的抵押，
//     正是币安决定强平的口径，保证金币手工划到合约钱包的部分也算在内）。持仓名义 = Σ 持仓数量绝对值 × 标记价（没有标记价用开仓均价）。
//     计划 4.6 的“策略权益不用交易所总权益”指的是换算目标的权益，不是这里的风控读数。
//   - 币安统一账户（BINANCE_PORTFOLIO_MARGIN）与 OKX 统一账户（OKX_UNIFIED）：
//     uniMMR / mgnRatio 低于阈值（默认 1.5）时触发；交易所给了 uniMMR（币安 papi account 的 uniMMR 或 OKX 的 mgnRatio，
//     写在快照的 UniMMR）就直接用它比阈值，只有它为空才退回折算后有效保证金权益（ExchangeEquity）÷ 维持保证金（MaintenanceMargin）：
//   - 币安统一账户：accountEquity ÷ accountMaintMargin；
//   - OKX 跨币种/组合保证金（acctLv=3/4）：顶层折算后权益 adjEq ÷ 顶层维持保证金 mmr（绝不用未打折的 totalEq）；
//   - OKX 合约/单币种保证金（acctLv=2）：结算币全仓权益（details[USDT].eq - isoEq）÷ details[USDT].mmr。
//   - 分母为零或数据缺失（没有持仓、维持保证金或有效保证金权益没填、快照太久没更新）一律不触发：数据不全时不能凭空减仓。
//     普通账户的总权益填了但不大于 0（亏光甚至穿仓）是最危险的情况，有合约持仓就触发。
//   - 没就绪的账户这一轮不判断，但快照太久没更新的告警照发。
//   - 账户类型还没有检测写入（依赖交易所检测任务 T5）的实盘永续账户不监控、告警一次。
//   - 测试网和模拟盘不监控。
package marginmonitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	operatordomain "github.com/mooyang-code/moox/modules/trade/internal/domain/operator"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"trpc.group/trpc-go/trpc-go/log"
)

// emptyReduceRetry 是自主下单组合上一次风控减仓一笔都没减时，再次发起前要等的时间。
const emptyReduceRetry = time.Hour

// reducedNothing 报告一次已完成的减仓是否没有登记任何减仓目标。
func reducedNothing(action store.OperatorActionRecord) bool {
	if action.Status != string(operatordomain.StatusCompleted) || action.ResultJSON == nil {
		return false
	}
	var result struct {
		ReduceTargets map[string]string `json:"reduce_targets"`
	}
	return json.Unmarshal([]byte(*action.ResultJSON), &result) == nil && len(result.ReduceTargets) == 0
}

// Reduce 发起按比例减仓（先按 pause 暂停组合（自主下单组合不暂停）、撤全部订单，再把现货和合约同比例减掉）；pause.Reason 同时记作动作原因。
type Reduce func(ctx context.Context, spaceID, actionID, logicalAccountID string, ratio shared.Decimal, pause store.Pause) (store.OperatorActionRecord, error)

// Pause 只暂停组合（有下架清仓在跑时减仓排不进去，先把组合停住；或改写“减仓待执行”的原因）。
// 条件更新：只有组合当前的暂停来源与减仓状态仍是 expected（零值表示仍在自动执行）时才改成 pause，返回是否改了。
type Pause func(ctx context.Context, spaceID, logicalAccountID string, expected, pause store.Pause) (bool, error)

// Collect 把普通账户现货钱包里的资金归集回合约钱包；pending 为真表示还没完成，下一轮再调（实现须幂等）。
// idempotencyKey 是这次风控事件的幂等键（风控减仓的动作号，形如 margin-<组合>-<时间>）：风控划转没有目标（target_id 为空串），
// 实现必须按它做幂等（按引用号查全部划转记录，不限时间），不能只按（组合、空目标、方向）判断，否则第二次风控事件的归集会被当成已经做过。
type Collect func(ctx context.Context, spaceID, logicalAccountID, idempotencyKey string, accounts []store.TradingAccountRecord) (pending bool, err error)

// 默认的快照最长允许年龄：账户同步间隔是 30 秒，超过这个时间没更新说明数据不可信，不据此减仓。
const defaultMaxSnapshotAge = 3 * time.Minute

// marginActionAcknowledged 报告组合是否已显式确认了这次保证金风控减仓动作：
// 恢复事务会原子写入当前最新风控动作号 c_acked_margin_action_id；
// 仅按动作号精确匹配，不比较墙钟时间，杜绝同秒恢复失效或 NTP 时钟回拨导致的误确认。
func marginActionAcknowledged(logical store.LogicalAccountRecord, action store.OperatorActionRecord) bool {
	return logical.AckedMarginActionID != "" && logical.AckedMarginActionID == action.ActionID
}

// collectGiveUpAfter：风控减仓动作结束这么久、库里还没有它的任何归集记录，就不再归集。
// “没有可归集资金”不落记录，进程内的“已处理”重启就丢；不设期限，重启后会对很久以前的减仓再归集一次，
// 把用户这期间手动放进现货钱包的 USDT 划回合约钱包。已有记录的按引用号接着做，不受这个期限限制。
const collectGiveUpAfter = 24 * time.Hour

type Service struct {
	Store   *store.Store
	Reduce  Reduce
	Pause   Pause
	Collect Collect
	Now     func() time.Time
	// MaxSnapshotAge 是账户快照的最长允许年龄，默认 3 分钟。
	MaxSnapshotAge time.Duration

	mu sync.Mutex
	// collected 是已经归集完成（或无需归集、被放弃）的风控减仓动作号：只是进程内的缓存，权威状态在划转记录里。
	collected map[string]struct{}
	warned    map[string]struct{}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) maxSnapshotAge() time.Duration {
	if s.MaxSnapshotAge > 0 {
		return s.MaxSnapshotAge
	}
	return defaultMaxSnapshotAge
}

func (s *Service) warnOnce(key, message string) {
	s.mu.Lock()
	if s.warned == nil || len(s.warned) >= 1000 {
		s.warned = make(map[string]struct{})
	}
	_, repeated := s.warned[key]
	s.warned[key] = struct{}{}
	s.mu.Unlock()
	if !repeated {
		log.Warnf("交易关注项：%s", message)
	}
}

// Reading 是一个执行账户这一轮的保证金率读数。
type Reading struct {
	AccountName string
	// Unified 为真表示统一账户口径（总权益 ÷ 维持保证金），否则是普通账户口径（总权益 ÷ 合约持仓名义）。
	Unified   bool
	Value     shared.Decimal
	Threshold shared.Decimal
	Triggered bool
	// FromUniMMR 为真表示 Value 直接取自交易所给的 uniMMR；Computed 是用总权益 ÷ 维持保证金自己算的值（算不出来为零），
	// 两个值都写进日志，V3 实测时对照。
	FromUniMMR bool
	Computed   shared.Decimal
}

// Describe 只用在日志里（比值是变化的数字，不进暂停原因和告警详情）。
func (r Reading) Describe() string {
	if r.Unified {
		source := "总权益 ÷ 维持保证金（交易所没给 uniMMR）"
		if r.FromUniMMR {
			source = "交易所的 uniMMR"
		}
		return fmt.Sprintf("%s：%s %.4f 低于阈值 %s（自己用 accountEquity ÷ accountMaintMargin 算 %.4f）", r.AccountName, source, r.Value.Float64(), r.Threshold, r.Computed.Float64())
	}
	return fmt.Sprintf("%s：总权益 ÷ 持仓名义 = %.4f，不高于阈值 %s", r.AccountName, r.Value.Float64(), r.Threshold)
}

// inScope 报告账户是否是监控关心的账户：实盘生产环境、已启用、开通了永续（不管类型是否已知、是否就绪）。
func inScope(account store.TradingAccountRecord) bool {
	return account.ExecutionMode == string(exchange.ExecutionModeLive) && account.Environment == string(exchange.AccountEnvironmentProduction) &&
		account.Status == string(exchange.AccountStatusEnabled) && account.SupportsMarket(string(exchange.MarketTypeSwap))
}

// monitored 报告账户是否是被监控的类型（币安普通账户、币安统一账户、OKX 统一账户），不管是否就绪：
// 没就绪的账户虽然这一轮不判断，快照太久没更新的告警照发。
func monitored(account store.TradingAccountRecord) bool {
	if !inScope(account) {
		return false
	}
	switch exchange.AccountMode(account.AccountMode) {
	case exchange.AccountModeBinanceStandard, exchange.AccountModeBinancePortfolioMargin:
		return account.Exchange == string(exchange.ExchangeBinance)
	case exchange.AccountModeOKXUnified:
		return account.Exchange == string(exchange.ExchangeOKX)
	}
	return false
}

// unsupportedNote 说明范围内的账户为什么没有被监控（固定文字，没有被跳过时为空串）。
func unsupportedNote(account store.TradingAccountRecord) string {
	if !inScope(account) {
		return ""
	}
	if exchange.AccountMode(account.AccountMode) == exchange.AccountModeUnspecified {
		return "账户类型还没有检测写入（依赖交易所检测），保证金率监控对这个账户不生效"
	}
	return ""
}

// Evaluate 算出一个账户的保证金率读数；数据不全（分母为零、没有持仓、有效保证金权益没填）时 ok 为假，不触发。
func Evaluate(account store.TradingAccountRecord, positions []store.PositionRecord, settings fundsettings.Settings) (Reading, bool) {
	reading := Reading{AccountName: account.Name}
	equity := parseOrZero(account.Snapshot.ExchangeEquity)
	if exchange.AccountMode(account.AccountMode) != exchange.AccountModeBinanceStandard {
		reading.Unified, reading.Threshold = true, settings.UnifiedMMRThreshold
		maintenance := parseOrZero(account.Snapshot.MaintenanceMargin)
		// 有效保证金权益为 0 可能是字段缺失（落库默认 "0"），不据此计算；非零（含穿仓负值）且维持保证金 > 0 时可算出比值。
		if !equity.IsZero() && maintenance.Cmp(shared.Zero()) > 0 {
			reading.Computed = equity.Div(maintenance)
		}
		// 优先用交易所给的 uniMMR（币安 papi account 的 uniMMR / OKX 的 mgnRatio）：
		// 它的分子已按抵押率打折并计入挂单浮亏/强平费，比自己算的更准；交易所没给时才退回折算后有效保证金权益 ÷ 维持保证金。
		if uni := parseOrZero(account.Snapshot.UniMMR); !uni.IsZero() {
			reading.Value, reading.FromUniMMR = uni, true
		} else if !reading.Computed.IsZero() {
			reading.Value = reading.Computed
		} else {
			return reading, false
		}
		reading.Triggered = reading.Value.Cmp(reading.Threshold) < 0
		return reading, true
	}
	// 总权益没填不判断；填了但不大于 0（亏光甚至穿仓）是最危险的情况，有合约持仓就要触发。
	if strings.TrimSpace(account.Snapshot.ExchangeEquity) == "" {
		return reading, false
	}
	reading.Threshold = settings.MarginRatioThreshold
	notional := shared.Zero()
	for _, position := range positions {
		if position.MarketType != string(exchange.MarketTypeSwap) {
			continue
		}
		quantity := parseOrZero(position.SignedQuantity).Abs()
		if quantity.IsZero() {
			continue
		}
		price := parseOrZero(position.MarkPrice)
		if price.Cmp(shared.Zero()) <= 0 {
			price = parseOrZero(position.EntryPrice)
		}
		notional = notional.Add(quantity.Mul(price))
	}
	if notional.Cmp(shared.Zero()) <= 0 {
		return reading, false
	}
	reading.Value = equity.Div(notional)
	reading.Triggered = reading.Value.Cmp(reading.Threshold) <= 0
	return reading, true
}

func parseOrZero(raw string) shared.Decimal {
	if raw == "" {
		return shared.Zero()
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero()
	}
	return value
}

// RunAll 检查所有空间的所有组合账户；单个组合失败不影响其他组合。
func (s *Service) RunAll(ctx context.Context) error {
	if s == nil || s.Store == nil {
		return errors.New("trade marginmonitor: service is not configured")
	}
	accounts, err := s.Store.ListAllTradingAccounts(ctx)
	if err != nil {
		return err
	}
	spaces := make(map[string]struct{})
	for _, account := range accounts {
		spaces[account.SpaceID] = struct{}{}
	}
	ordered := make([]string, 0, len(spaces))
	for spaceID := range spaces {
		ordered = append(ordered, spaceID)
	}
	sort.Strings(ordered)
	var runErrors []error
	for _, spaceID := range ordered {
		logicals, err := s.Store.ListLogicalAccounts(ctx, spaceID)
		if err != nil {
			runErrors = append(runErrors, err)
			continue
		}
		for _, logical := range logicals {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.RunLogicalAccount(ctx, logical); err != nil {
				runErrors = append(runErrors, fmt.Errorf("组合 %s：%w", logical.LogicalAccountID, err))
			}
		}
	}
	return errors.Join(runErrors...)
}

// RunLogicalAccount 对一个组合账户检查一遍：先把上次触发后还没做完的归集做完，再判断这一轮要不要触发。
func (s *Service) RunLogicalAccount(ctx context.Context, logical store.LogicalAccountRecord) error {
	if logical.ExecutionMode() != string(exchange.ExecutionModeLive) {
		return nil
	}
	settings, err := s.Store.ResolveFundSettings(logical)
	if err != nil {
		// 排除字段读不出来：设置不可信，监控也无法知道阈值，告警后跳过（执行器同样不下单）。
		s.warnOnce("settings|"+logical.LogicalAccountID, fmt.Sprintf("组合 %s 的资金设置无法解析，保证金率监控跳过：%v", logical.LogicalAccountID, err))
		return nil
	}
	if settings.MarginMonitorDisabled {
		return nil
	}
	members, err := s.Store.ListLogicalAccountMembers(ctx, logical.SpaceID, logical.LogicalAccountID, false)
	if err != nil {
		return err
	}
	accounts := make([]store.TradingAccountRecord, 0, len(members))
	for _, member := range members {
		account, err := s.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return err
		}
		if note := unsupportedNote(account); note != "" {
			s.warnOnce("unsupported|"+account.TradingAccountID, fmt.Sprintf("执行账户 %s：%s", account.Name, note))
		}
		accounts = append(accounts, account)
	}
	if err := s.collectAfterReduce(ctx, logical, accounts); err != nil {
		log.Warnf("交易关注项：组合 %s 触发风控后的资金归集失败，下一轮重试：%v", logical.LogicalAccountID, err)
	}
	if err := s.noteReduceOutcome(ctx, logical); err != nil {
		return err
	}
	// 整组清仓和减仓在跑时，它们自己会暂停组合，这一轮不叠加；下架清仓不暂停组合，下面照常触发（减仓排不进去时先暂停）。
	running, err := s.Store.ListRunningOperatorActions(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return err
	}
	for _, action := range running {
		if action.ActionType == string(operatordomain.ActionFlatten) || action.ActionType == string(operatordomain.ActionReduce) {
			return nil
		}
	}
	// 上一次风控减仓之后，组合要恢复过（用户确认安全后手动恢复，时间记在库里，重启不丢）才会再触发：用户在暂停期间人工下单、撤单、
	// 清仓会把暂停来源改成人工，比值仍低也不会再自动减一次。例外：风控先把组合暂停、减仓还没排进去（减仓状态是“减仓待执行”）时要补减仓。
	// 自主下单组合没有恢复这一步：上一次风控减仓已经结束（还在跑的上面已经返回）就照常判断，比值仍不高于阈值就再减一次。
	// 例外：上一次减仓一笔都没减（持仓太小，按比例算出的量不足最小下单量），一小时内不再发起，免得每分钟白撤一次用户的挂单。
	last, err := s.lastMarginAction(ctx, logical)
	if err != nil {
		return err
	}
	if last != nil {
		if logical.ControlMode != "MANUAL" {
			if logical.MarginReduceState != store.MarginReducePending && !marginActionAcknowledged(logical, *last) {
				return nil
			}
		} else if reducedNothing(*last) && s.now().Sub(last.UpdatedAt) < emptyReduceRetry {
			s.warnOnce("reduce-empty|"+last.ActionID, fmt.Sprintf("组合 %s 的持仓太小，按比例减不动，保证金率仍然偏低，请手动处理", logical.LogicalAccountID))
			return nil
		}
	}
	var triggered []Reading
	safe := false // 有账户读出了数、且没跌破阈值
	for _, account := range accounts {
		if !monitored(account) {
			continue
		}
		if age := s.now().Sub(time.UnixMilli(account.LastSyncAt)); account.LastSyncAt <= 0 || age > s.maxSnapshotAge() {
			s.warnOnce("stale|"+account.TradingAccountID, fmt.Sprintf("执行账户 %s 的快照太久没有更新，保证金率监控这一轮跳过", account.Name))
			continue
		}
		if !account.Ready {
			continue
		}
		positions, err := s.Store.ListPositions(ctx, account.SpaceID, account.TradingAccountID, exchange.SymbolKey{})
		if err != nil {
			return err
		}
		reading, ok := Evaluate(account, positions, settings)
		if ok && reading.Unified {
			log.Debugf("交易关注项：统一账户 %s 的保证金率读数 %.4f（交易所 uniMMR：%t，自己算 %.4f）", account.Name, reading.Value.Float64(), reading.FromUniMMR, reading.Computed.Float64())
		}
		if ok && reading.Triggered {
			triggered = append(triggered, reading)
		} else if ok {
			safe = true
		}
	}
	if len(triggered) == 0 {
		// “减仓待执行”期间保证金率又回到了安全线：减仓不会再做，原因不能一直写“待执行”，改成“没有减仓、等待确认后恢复”。
		if safe && logical.MarginReduceState == store.MarginReducePending && s.Pause != nil {
			// 只有仍是“减仓待执行”时才改写：读到组合之后用户可能已经恢复或人工暂停。
			_, err := s.Pause(ctx, logical.SpaceID, logical.LogicalAccountID, store.MarginPause(store.MarginReducePending), store.MarginPause(store.MarginUnreduced))
			return err
		}
		return nil
	}
	return s.trigger(ctx, logical, settings, triggered)
}

// noteReduceOutcome 风控减仓结束但没有做完（FAILED、PARTIAL）时，把减仓状态如实改写：只在仍是“已减仓”时改。
func (s *Service) noteReduceOutcome(ctx context.Context, logical store.LogicalAccountRecord) error {
	if logical.MarginReduceState != store.MarginReduced || s.Pause == nil {
		return nil
	}
	action, err := s.lastMarginAction(ctx, logical)
	if err != nil || action == nil {
		return err
	}
	var outcome store.MarginReduceState
	switch action.Status {
	case string(operatordomain.StatusFailed):
		outcome = store.MarginReduceFailed
	case string(operatordomain.StatusPartial):
		outcome = store.MarginReducePartial
	default:
		return nil
	}
	changed, err := s.Pause(ctx, logical.SpaceID, logical.LogicalAccountID, store.MarginPause(store.MarginReduced), store.MarginPause(outcome))
	if changed {
		log.Warnf("交易关注项：组合 %s 的风控减仓 %s 结束状态为 %s，减仓状态已改写", logical.LogicalAccountID, action.ActionID, action.Status)
	}
	return err
}

// lastMarginAction 返回组合最近一次风控发起的减仓动作，没有则为 nil。
func (s *Service) lastMarginAction(ctx context.Context, logical store.LogicalAccountRecord) (*store.OperatorActionRecord, error) {
	return s.Store.LastMarginReduceAction(ctx, logical.SpaceID, logical.LogicalAccountID)
}

func (s *Service) trigger(ctx context.Context, logical store.LogicalAccountRecord, settings fundsettings.Settings, readings []Reading) error {
	detail := ""
	for _, reading := range readings {
		if detail != "" {
			detail += "；"
		}
		detail += reading.Describe()
	}
	actionID := fmt.Sprintf("margin-%s-%s", logical.LogicalAccountID, s.now().UTC().Format("20060102T150405.000"))
	_, err := s.Reduce(ctx, logical.SpaceID, actionID, logical.LogicalAccountID, settings.MarginReduceRatio, store.MarginPause(store.MarginReduced))
	if errors.Is(err, operatorapp.ErrLogicalAccountBusy) {
		// 减仓排不进去（有下架清仓在跑，或拿不到组合锁）：先把组合暂停停住，下一轮再试减仓。
		if logical.IsActive() && s.Pause != nil {
			// 只在组合仍在自动执行时暂停：读到组合之后用户可能已经人工暂停，不覆盖人工原因。
			paused, pauseErr := s.Pause(ctx, logical.SpaceID, logical.LogicalAccountID, store.Pause{}, store.MarginPause(store.MarginReducePending))
			if pauseErr != nil || !paused {
				return pauseErr
			}
			log.Warnf("交易关注项：组合 %s 保证金率过低（%s），已暂停；组合忙，减仓下一轮再做", logical.LogicalAccountID, detail)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// 动作发出之后才说话：组合忙时没暂停，不能先说“已暂停并减仓”。比值只进日志，不进暂停原因和告警详情。
	if logical.ControlMode == "MANUAL" {
		log.Warnf("交易关注项：自主下单组合 %s 保证金率过低（%s），已按 %s 减仓（不暂停组合）", logical.LogicalAccountID, detail, settings.MarginReduceRatio)
		return nil
	}
	log.Warnf("交易关注项：组合 %s 保证金率过低（%s），已暂停并按 %s 减仓", logical.LogicalAccountID, detail, settings.MarginReduceRatio)
	return nil
}

// collectAfterReduce 把风控减仓做完之后的归集做完：普通账户的现货卖出所得在现货钱包里，要划回合约钱包补保证金。
// 看组合最近一次风控减仓动作：减仓还在跑就等；动作之后组合恢复过就不再为它归集；其余都按这个动作的动作号归集。
// 不看暂停状态（撤单、外部成交、人工下单、手动暂停都会改写它）；这个动作是否已经归集完成、是否被交易所拒到放弃，
// 由 Collect 按引用号查全部划转记录得出（不限时间，重启不丢），这里的 collected 只是进程内的缓存，省掉每分钟重复查余额。
// 动作结束超过 collectGiveUpAfter 且库里没有它的任何归集记录时不再归集。
// 归集的账户有一个没就绪就先不记完成，下一轮再来。
func (s *Service) collectAfterReduce(ctx context.Context, logical store.LogicalAccountRecord, accounts []store.TradingAccountRecord) error {
	action, err := s.lastMarginAction(ctx, logical)
	if err != nil || action == nil || action.Status == string(operatordomain.StatusRunning) {
		return err
	}
	// 动作之后组合恢复过（用户确认安全后恢复，时间与已确认动作号记在库里）：旧动作的归集不再做，下一次风控触发有新的动作号。
	if marginActionAcknowledged(logical, *action) {
		return nil
	}
	s.mu.Lock()
	_, done := s.collected[action.ActionID]
	s.mu.Unlock()
	if done {
		return nil
	}
	var standard []store.TradingAccountRecord
	for _, account := range accounts {
		if inScope(account) && exchange.AccountMode(account.AccountMode) == exchange.AccountModeBinanceStandard && account.HasBalanceMarket() {
			if !account.Ready {
				return nil // 账户这一分钟没就绪：不记完成，下一轮再归集
			}
			standard = append(standard, account)
		}
	}
	if len(standard) > 0 && s.now().Sub(action.UpdatedAt) > collectGiveUpAfter {
		recorded, err := s.hasCollectRecords(ctx, logical.SpaceID, action.ActionID, standard)
		if err != nil {
			return err
		}
		if !recorded {
			s.warnOnce("collect-give-up|"+action.ActionID, fmt.Sprintf("组合 %s 的风控减仓 %s 于 %s 结束，已超过 %d 小时且没有归集记录，不再归集；如现货钱包里还有 USDT，请手动划回合约钱包",
				logical.LogicalAccountID, action.ActionID, action.UpdatedAt.Format("2006-01-02 15:04:05"), int(collectGiveUpAfter.Hours())))
			s.markCollected(action.ActionID)
			return nil
		}
	}
	if len(standard) > 0 {
		pending, err := s.Collect(ctx, logical.SpaceID, logical.LogicalAccountID, action.ActionID, standard)
		if err != nil || pending {
			return err
		}
	}
	s.markCollected(action.ActionID)
	return nil
}

func (s *Service) markCollected(actionID string) {
	s.mu.Lock()
	if s.collected == nil {
		s.collected = make(map[string]struct{})
	}
	s.collected[actionID] = struct{}{}
	s.mu.Unlock()
}

// hasCollectRecords 报告这个风控减仓动作在给定账户上是否有过归集记录（按引用号前缀查，不限时间）。
func (s *Service) hasCollectRecords(ctx context.Context, spaceID, actionID string, accounts []store.TradingAccountRecord) (bool, error) {
	for _, account := range accounts {
		rows, err := s.Store.ListWalletTransfersByRefPrefix(ctx, spaceID, account.TradingAccountID, fmt.Sprintf("%s:%s:", actionID, store.TransferToFutures))
		if err != nil {
			return false, err
		}
		if len(rows) > 0 {
			return true, nil
		}
	}
	return false, nil
}
