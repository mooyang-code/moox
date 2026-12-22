package margin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"trpc.group/trpc-go/trpc-go/log"
)

// emptyReduceRetry 是自主下单组合上一次风控减仓一笔都没减时，再次发起前要等的时间。
const emptyReduceRetry = time.Hour

// reducedNothing 报告一次已完成的减仓是否没有登记任何减仓目标。
func reducedNothing(action store.OperatorActionRecord) bool {
	if action.Status != store.ActionStatusCompleted || action.ResultJSON == nil {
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

// DefaultMaxSnapshotAge 是账户快照的默认最长允许年龄：账户同步间隔是 30 秒，超过这个时间没更新说明数据不可信，不据此判断。
const DefaultMaxSnapshotAge = 3 * time.Minute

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

// Service 执行保证金率触发后的动作。何时触发、比例多少由调用方决定。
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

// SnapshotAge 返回账户快照的最长允许年龄。
func (s *Service) SnapshotAge() time.Duration {
	if s.MaxSnapshotAge > 0 {
		return s.MaxSnapshotAge
	}
	return DefaultMaxSnapshotAge
}

// WarnOnce 只告警一次，避免每分钟重复刷同一条日志。
func (s *Service) WarnOnce(key, message string) {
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

// PositionReader 读账户的持仓。
type PositionReader interface {
	ListPositions(ctx context.Context, spaceID, tradingAccountID string, symbol exchange.SymbolKey) ([]store.PositionRecord, error)
}

// Readings 返回监控范围内、快照新鲜且就绪的账户的读数；快照太久没更新的账户单独返回（这一轮不判断）。
func Readings(ctx context.Context, reader PositionReader, accounts []store.TradingAccountRecord, now time.Time, maxAge time.Duration) ([]Reading, []store.TradingAccountRecord, error) {
	var readings []Reading
	var stale []store.TradingAccountRecord
	for _, account := range accounts {
		if !account.MarginMonitored() {
			continue
		}
		if age := now.Sub(time.UnixMilli(account.LastSyncAt)); account.LastSyncAt <= 0 || age > maxAge {
			stale = append(stale, account)
			continue
		}
		if !account.Ready {
			continue
		}
		positions, err := reader.ListPositions(ctx, account.SpaceID, account.TradingAccountID, exchange.SymbolKey{})
		if err != nil {
			return nil, nil, err
		}
		if reading, ok := Read(account, positions); ok {
			readings = append(readings, reading)
		}
	}
	return readings, stale, nil
}

// Readings 取这一轮判断用的读数，顺带告警不受监控和快照过期的账户。
func (s *Service) Readings(ctx context.Context, accounts []store.TradingAccountRecord) ([]Reading, error) {
	for _, account := range accounts {
		if note := UnsupportedNote(account); note != "" {
			s.WarnOnce("unsupported|"+account.TradingAccountID, fmt.Sprintf("执行账户 %s：%s", account.Name, note))
		}
	}
	readings, stale, err := Readings(ctx, s.Store, accounts, s.now(), s.SnapshotAge())
	if err != nil {
		return nil, err
	}
	for _, account := range stale {
		s.WarnOnce("stale|"+account.TradingAccountID, fmt.Sprintf("执行账户 %s 的快照太久没有更新，保证金率监控这一轮跳过", account.Name))
	}
	for _, reading := range readings {
		if reading.Rule.Unified() {
			log.Debugf("交易关注项：统一账户 %s 的保证金率读数 %.4f（交易所 uniMMR：%t，自己算 %.4f）", reading.AccountName, reading.Value.Float64(), reading.FromUniMMR, reading.Computed.Float64())
		}
	}
	return readings, nil
}

// FollowUp 做完上一次风控减仓的后续：归集和减仓结果改写。归集失败只告警，下一轮重试。
func (s *Service) FollowUp(ctx context.Context, logical store.LogicalAccountRecord, accounts []store.TradingAccountRecord) error {
	if err := s.collectAfterReduce(ctx, logical, accounts); err != nil {
		log.Warnf("交易关注项：组合 %s 触发风控后的资金归集失败，下一轮重试：%v", logical.LogicalAccountID, err)
	}
	return s.noteReduceOutcome(ctx, logical)
}

// running 报告整组清仓或减仓是否在跑：它们自己会暂停组合，这时不叠加；下架清仓不暂停组合，照常触发（减仓排不进去时先暂停）。
func (s *Service) running(ctx context.Context, logical store.LogicalAccountRecord) (bool, error) {
	actions, err := s.Store.ListRunningOperatorActions(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return false, err
	}
	for _, action := range actions {
		if action.ActionType == store.ActionFlatten || action.ActionType == store.ActionReduce {
			return true, nil
		}
	}
	return false, nil
}

// Deleverage 按比例减仓。上一次风控减仓之后，策略组合要恢复过（用户确认安全后手动恢复，时间记在库里，重启不丢）才会再减：
// 用户在暂停期间人工下单、撤单、清仓会把暂停来源改成人工，比值仍低也不会再自动减一次。例外：风控先把组合暂停、减仓还没排进去
// （减仓状态是“减仓待执行”）时要补减仓。自主下单组合没有恢复这一步：上一次风控减仓已经结束就照常减，比值仍低就再减一次；
// 上一次一笔都没减（持仓太小，按比例算出的量不足最小下单量）时一小时内不再发起，免得每分钟白撤一次用户的挂单。
func (s *Service) Deleverage(ctx context.Context, logical store.LogicalAccountRecord, ratio shared.Decimal, detail string) error {
	if busy, err := s.running(ctx, logical); err != nil || busy {
		return err
	}
	last, err := s.lastMarginAction(ctx, logical)
	if err != nil {
		return err
	}
	if last != nil {
		if logical.ControlMode != string(store.ControlManual) {
			if logical.MarginReduceState != store.MarginReducePending && !marginActionAcknowledged(logical, *last) {
				return nil
			}
		} else if reducedNothing(*last) && s.now().Sub(last.UpdatedAt) < emptyReduceRetry {
			s.WarnOnce("reduce-empty|"+last.ActionID, fmt.Sprintf("组合 %s 的持仓太小，按比例减不动，保证金率仍然偏低，请手动处理", logical.LogicalAccountID))
			return nil
		}
	}
	return s.launch(ctx, logical, ratio, detail)
}

// Recover 在“减仓待执行”期间保证金率又回到安全线时改写暂停原因：减仓不会再做，原因不能一直写“待执行”。
func (s *Service) Recover(ctx context.Context, logical store.LogicalAccountRecord) error {
	if logical.MarginReduceState != store.MarginReducePending || s.Pause == nil {
		return nil
	}
	if busy, err := s.running(ctx, logical); err != nil || busy {
		return err
	}
	// 只有仍是“减仓待执行”时才改写：读到组合之后用户可能已经恢复或人工暂停。
	_, err := s.Pause(ctx, logical.SpaceID, logical.LogicalAccountID, store.MarginPause(store.MarginReducePending), store.MarginPause(store.MarginUnreduced))
	return err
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
	case store.ActionStatusFailed:
		outcome = store.MarginReduceFailed
	case store.ActionStatusPartial:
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

func (s *Service) launch(ctx context.Context, logical store.LogicalAccountRecord, ratio shared.Decimal, detail string) error {
	if s.Reduce == nil {
		return errors.New("保证金率风控的减仓服务未配置")
	}
	actionID := fmt.Sprintf("margin-%s-%s", logical.LogicalAccountID, s.now().UTC().Format("20060102T150405.000"))
	_, err := s.Reduce(ctx, logical.SpaceID, actionID, logical.LogicalAccountID, ratio, store.MarginPause(store.MarginReduced))
	if errors.Is(err, operatorapp.ErrLogicalAccountBusy) {
		// 减仓排不进去（有下架清仓在跑，或拿不到组合锁）：组合还在自动执行时先暂停停住，下一轮再试减仓。
		if logical.IsActive() && s.Pause != nil {
			// 只在组合仍在自动执行时暂停：读到组合之后用户可能已经人工暂停，不覆盖人工原因。
			paused, pauseErr := s.Pause(ctx, logical.SpaceID, logical.LogicalAccountID, store.Pause{}, store.MarginPause(store.MarginReducePending))
			if pauseErr != nil {
				return pauseErr
			}
			if paused {
				log.Warnf("交易关注项：组合 %s 保证金率过低（%s），已暂停；组合忙，减仓下一轮再做", logical.LogicalAccountID, detail)
				return nil
			}
			// 没报错但没暂停成功：组合在我们动手前被别处并发改写了暂停状态，落到下面统一处理，不能悄悄 return nil。
		}
		// 自主下单组合本就不暂停，已经人工暂停或刚被并发改写暂停状态的组合不覆盖暂停原因；但这些情况同样是
		// “这一轮减仓被下架清仓占锁或拿不到组合锁推迟了”。已经按保证金率风控暂停为 MarginReducePending 的组合，
		// 交易关注项扫描（attention.go 的 margin_ratio_low）会持续上报，这里用 Info 做进展轨迹即可；
		// 其余情况（自主下单、人工暂停、刚被并发改写）扫描报不到，必须用 Warn，不能毫无痕迹。
		message := fmt.Sprintf("交易关注项：组合 %s 保证金率过低（%s），减仓这一轮因组合忙（下架清仓在跑或拿不到组合锁）推迟，下一轮再试", logical.LogicalAccountID, detail)
		if logical.Pause().Margin() && logical.MarginReduceState == store.MarginReducePending {
			log.Info(message)
		} else {
			log.Warn(message)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// 动作发出之后才说话：组合忙时没暂停，不能先说“已暂停并减仓”。比值只进日志，不进暂停原因和告警详情。
	if logical.ControlMode == string(store.ControlManual) {
		log.Warnf("交易关注项：自主下单组合 %s 保证金率过低（%s），已按 %s 减仓（不暂停组合）", logical.LogicalAccountID, strings.TrimSpace(detail), ratio)
		return nil
	}
	log.Warnf("交易关注项：组合 %s 保证金率过低（%s），已暂停并按 %s 减仓", logical.LogicalAccountID, strings.TrimSpace(detail), ratio)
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
	if err != nil || action == nil || action.Status == store.ActionStatusRunning {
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
		if account.MarginMonitorScope() && exchange.AccountMode(account.AccountMode) == exchange.AccountModeBinanceStandard && account.HasBalanceMarket() {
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
			s.WarnOnce("collect-give-up|"+action.ActionID, fmt.Sprintf("组合 %s 的风控减仓 %s 于 %s 结束，已超过 %d 小时且没有归集记录，不再归集；如现货钱包里还有 USDT，请手动划回合约钱包",
				logical.LogicalAccountID, action.ActionID, action.UpdatedAt.Format("2006-01-02 15:04:05"), int(collectGiveUpAfter.Hours())))
			s.markCollected(action.ActionID)
			return nil
		}
	}
	if len(standard) > 0 {
		if s.Collect == nil {
			return errors.New("保证金率风控的归集服务未配置")
		}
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
