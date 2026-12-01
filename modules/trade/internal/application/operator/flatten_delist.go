package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

// 下架限时清仓入口：不暂停组合、限定单一标的（与可选交易所）、按截止时刻停止、标的解除禁止时中止并唤醒目标。

type DelistFlattenCommand struct {
	SpaceID          string
	ActionID         string
	LogicalAccountID string
	// InstrumentID 是本次要下架清仓的内部标的 ID（必填）：撤单、平仓、剩余统计都只看它。
	InstrumentID string
	// Exchange 非空时只处理组合里属于这个交易所的成员（内部标的 ID 跨交易所同名，混合交易所的组合不能误平另一家）。
	Exchange string
	Reason   string
	// DeadlineAt 是下架清仓的截止时间（毫秒，下架定时任务按下架时间传入）；大于 0 时到点不再下单，动作记 PARTIAL。
	DeadlineAt int64
}

type DelistFlattenResult struct {
	Action           store.OperatorActionRecord
	Accounts         []FlattenAccountResult
	AttemptStartedAt int64
	// Unblocked 为真表示下架清仓因为标的已解除禁止而提前结束：动作记 COMPLETED，调用方不要重试。
	Unblocked           bool
	FinishingStatus     string
	FinishingSince      int64
	ManualCheckOrderIDs []string
}

type delistFlattenRequest struct {
	LogicalAccountID string `json:"logical_account_id"`
	InstrumentID     string `json:"instrument_id"`
	Exchange         string `json:"exchange,omitempty"`
	DeadlineAt       int64  `json:"deadline_at,omitempty"`
}

func delistFlattenResultFromState(state flattenRunState) DelistFlattenResult {
	return DelistFlattenResult{
		Action:              state.action,
		Accounts:            state.progress.Accounts,
		AttemptStartedAt:    state.progress.AttemptStartedAt,
		Unblocked:           state.progress.Unblocked,
		FinishingStatus:     state.progress.FinishingStatus,
		FinishingSince:      state.progress.FinishingSince,
		ManualCheckOrderIDs: state.progress.ManualCheckOrderIDs,
	}
}

func decodeDelistFlattenRequest(action store.OperatorActionRecord) (DelistFlattenCommand, error) {
	var request delistFlattenRequest
	if err := json.Unmarshal([]byte(action.RequestJSON), &request); err != nil {
		return DelistFlattenCommand{}, err
	}
	return DelistFlattenCommand{
		SpaceID:          action.SpaceID,
		ActionID:         action.ActionID,
		LogicalAccountID: action.LogicalAccountID,
		InstrumentID:     request.InstrumentID,
		Exchange:         request.Exchange,
		Reason:           action.Reason,
		DeadlineAt:       request.DeadlineAt,
	}, nil
}

func (s *Service) DelistFlattenLogicalAccount(
	ctx context.Context,
	command DelistFlattenCommand,
) (DelistFlattenResult, error) {
	if err := s.validate(); err != nil {
		return DelistFlattenResult{}, err
	}
	plan, err := s.newDelistFlattenPlan(command)
	if err != nil {
		return DelistFlattenResult{}, err
	}
	state, err := s.runFlatten(ctx, plan)
	return delistFlattenResultFromState(state), err
}

func (s *Service) newDelistFlattenPlan(command DelistFlattenCommand) (*flattenPlan, error) {
	if blank(command.SpaceID) || blank(command.ActionID) ||
		blank(command.LogicalAccountID) || blank(command.Reason) ||
		blank(command.InstrumentID) {
		return nil, ErrInvalidCommand
	}
	instrumentID := strings.TrimSpace(command.InstrumentID)
	exchangeName := strings.TrimSpace(command.Exchange)
	requestBytes, err := json.Marshal(delistFlattenRequest{
		LogicalAccountID: command.LogicalAccountID,
		InstrumentID:     instrumentID,
		Exchange:         exchangeName,
		DeadlineAt:       command.DeadlineAt,
	})
	if err != nil {
		return nil, err
	}
	plan := &flattenPlan{
		spaceID:          command.SpaceID,
		actionID:         command.ActionID,
		logicalAccountID: command.LogicalAccountID,
		actionType:       store.ActionDelistFlatten,
		source:           store.ActionSourceDelist,
		reason:           strings.TrimSpace(command.Reason),
		requestJSON:      string(requestBytes),
		// 下架清仓只处理单个标的，不暂停组合自动执行。
		pause: nil,
		conflicts: func(other store.OperatorActionRecord) bool {
			if !slices.Contains(flattenActionTypes, other.ActionType) {
				return false
			}
			if other.ActionType != store.ActionDelistFlatten {
				return true
			}
			var request delistFlattenRequest
			_ = json.Unmarshal([]byte(other.RequestJSON), &request)
			return request.InstrumentID == instrumentID && request.Exchange == exchangeName
		},
		reuseRunning: func(store.OperatorActionRecord) (flattenRunState, bool, error) {
			// 下架清仓遇到别的动作号正在平同一个标的：返回忙，不返回别人的动作（新号没有创建，调用方稍后再试）。
			// 演练（只看模拟盘）和真实下架同时平同一个模拟盘组合时会遇到。
			return flattenRunState{}, true, ErrLogicalAccountBusy
		},
		prepareScope: func(ctx context.Context, members []store.LogicalAccountMemberRecord, _ flattenProgress, state *flattenRunState) (flattenScope, error) {
			// 只平一个标的时，标的要能在被选中的成员里解析到：解析不到不能静默当作平完了。
			if err := s.requireInstrumentInMembers(ctx, command.SpaceID, instrumentID, members); err != nil {
				return flattenScope{}, errors.Join(err, s.persistFlattenProgress(ctx, state, store.ActionStatusFailed))
			}
			return flattenScope{instrumentID: instrumentID}, nil
		},
		pastDeadline: func() bool {
			return command.DeadlineAt > 0 && s.clock().UnixMilli() >= command.DeadlineAt
		},
		unblockedAll: func(ctx context.Context, members []store.LogicalAccountMemberRecord) bool {
			return s.unblockedEverywhere(ctx, command.SpaceID, instrumentID, members)
		},
		stopIfUnblocked: func(ctx context.Context, tradingAccountID string, result *FlattenAccountResult) bool {
			return s.stopIfUnblocked(ctx, command.SpaceID, command.ActionID, instrumentID, tradingAccountID, result)
		},
		orderPolicy: flattenOrderPolicy{
			countAllFinished: true,
			forceLimitIOC:    true,
			checkAttempt: func(history flattenChildHistory, _ store.InstrumentRecord, _ exchange.Side, _ Quote) error {
				return s.checkDelistAttempt(history)
			},
			onSubmitted: func(result *FlattenAccountResult) {
				// IOC 单发出后马上就结束了：下一笔最早时间直接记成现在加间隔，下一轮先睡再同步，不用再多跑一轮被间隔挡住的空轮。
				if interval := s.delistAttemptInterval(); interval > 0 {
					if until := s.clock().Add(interval); until.After(result.pacingUntil) {
						result.pacingUntil = until
					}
				}
			},
		},
		onTerminal: func() {
			// 下架清仓结束（完成、部分完成、失败）后唤醒目标：已收敛、已阻塞的目标不被定时器扫描，
			// 不唤醒的话周期长的策略要等下一份目标才恢复（解除禁止提前结束时尤其如此）。
			if s.Wake != nil {
				s.Wake()
			}
		},
	}
	if exchangeName != "" {
		plan.selectMembers = func(ctx context.Context, members []store.LogicalAccountMemberRecord) ([]store.LogicalAccountMemberRecord, error) {
			// 只处理这个交易所的成员；发起之后成员被移出或换了交易所，没有可处理的就按失败结束。
			selected := members[:0]
			for _, member := range members {
				account, accountErr := s.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
				if accountErr != nil {
					return nil, accountErr
				}
				if account.Exchange == exchangeName {
					selected = append(selected, member)
				}
			}
			if len(selected) == 0 {
				return nil, ErrNotInLogicalAccount
			}
			return selected, nil
		}
	}
	return plan, nil
}

// requireInstrumentInMembers 要求只平的标的至少能在一个被选中的成员的标的表里解析到：
// 任何成员都解析不到时不能静默当作平完了，按无效命令失败。
func (s *Service) requireInstrumentInMembers(ctx context.Context, spaceID, instrumentID string, members []store.LogicalAccountMemberRecord) error {
	for _, member := range members {
		_, err := s.Store.GetInstrumentByIDForAccount(ctx, spaceID, member.TradingAccountID, instrumentID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	return fmt.Errorf("%w: 标的 %s 在所有成员的标的表里都解析不到", ErrInvalidCommand, instrumentID)
}

// delistStillBlocked 报告下架清仓的标的在这个账户的交易所上是否仍在下架名单里。
// 账户的标的表里没有这个标的时，没有东西可平，按“仍在名单里”处理，由后面的流程自然结束。
func (s *Service) delistStillBlocked(ctx context.Context, spaceID, tradingAccountID, instrumentID string) (bool, error) {
	blocked, found, err := s.delistBlockState(ctx, spaceID, tradingAccountID, instrumentID)
	if err != nil {
		return false, err
	}
	return blocked || !found, nil
}

// delistBlockState 查标的在这个账户的交易所上是否在下架名单里；found 为假表示账户的标的表里没有这个标的。
func (s *Service) delistBlockState(ctx context.Context, spaceID, tradingAccountID, instrumentID string) (blocked, found bool, err error) {
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return false, false, err
	}
	instrument, err := s.Store.GetInstrumentByIDForAccount(ctx, spaceID, tradingAccountID, instrumentID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	set, err := s.Store.LoadBlockedSet(ctx)
	if err != nil {
		return false, false, err
	}
	return set.ContainsInstrument(account, instrument), true, nil
}

// unblockedEverywhere 报告下架清仓的标的是否已解除禁止：标的表里有这个标的的成员上都不在名单里了（至少有一个这样的成员）。
// 查名单失败算没解除。
func (s *Service) unblockedEverywhere(ctx context.Context, spaceID, instrumentID string, members []store.LogicalAccountMemberRecord) bool {
	present := 0
	for _, member := range members {
		blocked, found, err := s.delistBlockState(ctx, spaceID, member.TradingAccountID, instrumentID)
		if err != nil || found && blocked {
			return false
		}
		if found {
			present++
		}
	}
	return present > 0
}

// stopIfUnblocked 在下架清仓的每一轮开头先查名单：已经解除禁止就撤掉本动作的订单，撤单之后同步并确认它们都结束了，
// 账户才记 COMPLETED 并带“已解除禁止”标记（不记 FAILED 或 PARTIAL，免得下架定时任务把它当失败重发）。
// 撤单还没确认结束时这个账户这一轮到此为止（记运行中、可重试），下一轮接着确认：不能返回去继续下单，
// 也不能把还没结束的订单留给执行器（它会把这笔 OPERATOR 单当冲突、暂停组合）。
// 查名单失败时不停（按仍在名单里继续），错误留给后面的步骤；返回 true 表示这个账户这一轮不再往下做。
func (s *Service) stopIfUnblocked(
	ctx context.Context,
	spaceID string,
	actionID string,
	instrumentID string,
	tradingAccountID string,
	result *FlattenAccountResult,
) bool {
	blocked, err := s.delistStillBlocked(ctx, spaceID, tradingAccountID, instrumentID)
	if err != nil || blocked {
		return false
	}
	canceled, err := s.cancelOwnOrders(ctx, spaceID, tradingAccountID, actionID, result)
	if err == nil {
		err = s.syncAfterCancel(ctx, tradingAccountID, canceled)
	}
	if err == nil {
		err = s.confirmFlattenChildren(ctx, spaceID, actionID, tradingAccountID, result)
	}
	if err != nil {
		result.Status, result.decided, result.retry, result.unblocking = store.ActionStatusRunning, true, true, true
		// 只是还没做完：写进说明，不当作这次调用的错误（cause 留空）。
		result.Error, result.cause = "已解除禁止，撤单还没确认结束，下一轮继续："+err.Error(), nil
		return true
	}
	result.Status, result.Error, result.cause = store.ActionStatusCompleted, "", nil
	result.Unblocked, result.decided, result.retry = true, true, false
	return true
}

// cancelOwnOrders 撤掉本动作自己下的、还没结束的订单，返回是否撤了单。
func (s *Service) cancelOwnOrders(ctx context.Context, spaceID, tradingAccountID, actionID string, result *FlattenAccountResult) (bool, error) {
	records, err := s.Store.ListActiveOrdersForAccount(ctx, spaceID, tradingAccountID)
	if err != nil {
		return false, err
	}
	canceled := false
	var cancelErrors []error
	for _, current := range records {
		if orderdomain.State(current.State).Terminal() ||
			current.OwnerType != string(orderdomain.OwnerOperator) || current.OwnerID != actionID {
			continue
		}
		canceled = true
		result.ChildOrderIDs = appendUnique(result.ChildOrderIDs, current.OrderID)
		if err := s.stopOrder(ctx, current); err != nil {
			cancelErrors = append(cancelErrors, fmt.Errorf("撤单 %s 失败：%w", current.OrderID, err))
		}
	}
	return canceled, errors.Join(cancelErrors...)
}

// errDelistDeadlinePassed：已过下架时间（截止时间），不再下单也不再提交待提交的子单，属终结原因。
var errDelistDeadlinePassed = errors.New("已过下架时间，不再下单")

// notePacing 记下“间隔未到”要等到的时间；err 不是这个情况返回 false。
func (r *FlattenAccountResult) notePacing(err error) bool {
	var pacing delistPacingError
	if !errors.As(err, &pacing) {
		return false
	}
	if pacing.until.After(r.pacingUntil) {
		r.pacingUntil = pacing.until
	}
	r.pacedOnly = true
	return true
}

// delistSlippage 是伪市价单（下架清仓与股票清仓）的滑点：买入向上、卖出向下 3%。
var delistSlippage = shared.MustDecimal("0.03")

// delistLimitPrice 返回伪市价的限价：参考价 ×（1 ± 3%），买入向上、卖出向下取整到价格精度；价格精度不明时不取整。
func delistLimitPrice(reference shared.Decimal, side exchange.Side, priceTick string) shared.Decimal {
	one := shared.MustDecimal("1")
	tick, tickErr := shared.ParseDecimal(priceTick)
	validTick := tickErr == nil && tick.Cmp(shared.Zero()) > 0
	if side == exchange.SideBuy {
		price := reference.Mul(one.Add(delistSlippage))
		if validTick {
			floored := shared.FloorToStep(price, tick)
			if floored.Cmp(price) != 0 {
				price = floored.Add(tick)
			} else {
				price = floored
			}
		}
		return price
	}
	price := reference.Mul(one.Sub(delistSlippage))
	if validTick {
		price = shared.FloorToStep(price, tick)
	}
	return price
}

// delistPacingError 表示离上一笔 IOC 单结束太近，要等到 until 才能下下一笔：不算终结，也不是错误。
// 轮内循环见到它不能空转同步（每轮两次轻量同步，对币安现货加永续要发 3 个接口，会打满 IP 限频），直接睡到 until 再继续。
type delistPacingError struct{ until time.Time }

func (e delistPacingError) Error() string {
	return "下架清仓的限价单刚结束，间隔几秒再下下一笔"
}

// checkDelistAttempt 判断能不能再下一笔：最近一笔被交易所拒绝（同样的单再发还是拒绝），或这一轮连续 flattenMaxUnfilled 笔 IOC 一股都没成交
// （部分成交说明在推进，不算）是终结错误，这一轮停下；同一个动作号重试会重新来过。两笔之间至少隔 delistAttemptInterval。
func (s *Service) checkDelistAttempt(history flattenChildHistory) error {
	if history.lastRejected {
		return flattenFinal{fmt.Errorf("下架清仓的订单被交易所拒绝：%s", history.rejectReason)}
	}
	if history.unfilled >= flattenMaxUnfilled {
		return flattenFinal{fmt.Errorf("下架清仓连续 %d 次限价单（滑点 3%%）一股都没成交，需要人工处理", history.unfilled)}
	}
	if interval := s.delistAttemptInterval(); interval > 0 && !history.lastFinishedAt.IsZero() && s.clock().Sub(history.lastFinishedAt) < interval {
		return delistPacingError{until: history.lastFinishedAt.Add(interval)}
	}
	return nil
}

// defaultDelistAttemptInterval 是两笔下架清仓 IOC 单之间的最小间隔：薄盘口下一笔打完马上再打只会在同一个价位上空转。
const defaultDelistAttemptInterval = 3 * time.Second

func (s *Service) delistAttemptInterval() time.Duration {
	switch {
	case s.DelistAttemptInterval < 0:
		return 0
	case s.DelistAttemptInterval == 0:
		return defaultDelistAttemptInterval
	}
	return s.DelistAttemptInterval
}
