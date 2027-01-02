package operator

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

const flattenActionTimeout = 30 * time.Minute

// FlattenCommand 是整组或单个执行账户清仓的命令：人工清仓，或亏损风控的清仓。
type FlattenCommand struct {
	SpaceID          string
	ActionID         string
	LogicalAccountID string
	// TradingAccountID 非空时只平组合里的这一个执行账户，其他成员的单和仓不动。
	TradingAccountID string
	Reason           string
	// RiskEventID 非空表示亏损风控发起的清仓：动作来源记 RISK，不写暂停（触发时已处理），
	// 登记时再确认这条触发记录没有解除。
	RiskEventID string
}

// ErrRiskEventReleased 表示风控清仓对应的触发记录已经解除，不再清仓。
var ErrRiskEventReleased = errors.New("风控触发记录已解除，不再清仓")

type RemainingPosition struct {
	InstrumentID string `json:"instrument_id,omitempty"`
	Asset        string `json:"asset,omitempty"`
	Quantity     string `json:"quantity"`
	Reason       string `json:"reason"`
	// final 为真表示重试也平不掉（见 flattenReason）。
	final bool
}

// flattenReason 是一条剩余仓位的原因。final 为真表示同样的条件下重试只会得到同样的结果：
// 无可交易标的、数量不符合交易所规则、零成交就终结的子单、永久校验错误等；没列为终结的一律可重试。
type flattenReason struct {
	text  string
	final bool
}

// flattenFinal 标记终结类错误，本轮只剩这类错误和终结原因时清仓直接结束为部分完成。
type flattenFinal struct{ error }

func (e flattenFinal) Unwrap() error { return e.error }

func isFlattenFinal(err error) bool {
	_, final := err.(flattenFinal)
	return final
}

type FlattenAccountResult struct {
	TradingAccountID string              `json:"trading_account_id"`
	Status           string              `json:"status"`
	ChildOrderIDs    []string            `json:"child_order_ids,omitempty"`
	Remaining        []RemainingPosition `json:"remaining_positions,omitempty"`
	// Dust 是下不了单的现货零头，不算剩余，不阻止完成。
	Dust  []RemainingPosition `json:"dust_positions,omitempty"`
	Error string              `json:"error,omitempty"`
	// Unblocked 为真表示下架清仓发现标的已被解除禁止而提前结束（不算失败）。
	Unblocked bool `json:"unblocked,omitempty"`
	cause     error
	// decided 为真时由 retry 决定动作是否继续；否则按 cause 是否只有业务错误判断。
	decided bool
	retry   bool
	// pacingUntil 是下架清仓下一笔 IOC 最早能下的时间（零值表示没有）：一笔 IOC 发出后记成现在加间隔，间隔未到被挡住时记成间隔结束。
	pacingUntil time.Time
	// pacedOnly 为真表示这一轮只被“间隔未到”挡住、什么都没做。
	pacedOnly bool
	// quotes 是本轮现货清仓拿到的报价（按资产），收尾判断零头时复用，不再逐个请求。
	quotes map[string]shared.Decimal
	// unblocking 为真表示下架清仓发现标的已解除禁止，正在等本动作的撤单确认：过了截止时间也不能把它压成 PARTIAL。
	unblocking bool
}

// FlattenResult 是人工清仓的结果。
type FlattenResult struct {
	Action   store.OperatorActionRecord
	Accounts []FlattenAccountResult
	// AttemptStartedAt 是这一轮执行的起点（毫秒）：被拒和连续未成交的统计只看起点之后创建的子单，
	// 同一个动作号在 FAILED、PARTIAL 之后重试时会重新记，让重试真的重新来过。
	AttemptStartedAt int64
	// FinishingStatus 非空表示动作已经定了要以这个状态结束（PARTIAL、FAILED 等），只是本动作还有子单在解析或丢弃失败：
	// 动作先保持运行，之后每次恢复只收拾子单、不再下单，收拾完才落成这个状态。
	FinishingStatus string
	// FinishingSince 是进入收尾的时间（毫秒）：满 flattenFinishingTimeout 仍收拾不完就不再等，照常落成 FinishingStatus，
	// 没收拾掉的子单记进 ManualCheckOrderIDs。落库保存，重启后照样从这个时间算。
	FinishingSince int64
	// ManualCheckOrderIDs 是动作结束时没能收拾掉的子单（收尾超时仍解析不出、交易所确认标的不存在），
	// 动作不再管它们，要人工到交易所核对。
	ManualCheckOrderIDs []string
}

// flattenProgress 是清仓这一族动作落库的进度 JSON（t_operator_actions.c_result_json）。
type flattenProgress struct {
	Accounts            []FlattenAccountResult `json:"accounts"`
	Unblocked           bool                   `json:"unblocked,omitempty"`
	AttemptStartedAt    int64                  `json:"attempt_started_at,omitempty"`
	ReduceTargets       map[string]string      `json:"reduce_targets,omitempty"`
	ReduceDone          []string               `json:"reduce_done_accounts,omitempty"`
	FinishingStatus     string                 `json:"finishing_status,omitempty"`
	FinishingSince      int64                  `json:"finishing_since,omitempty"`
	ManualCheckOrderIDs []string               `json:"manual_check_child_order_ids,omitempty"`
}

type flattenRunState struct {
	action   store.OperatorActionRecord
	progress flattenProgress
}

type flattenRequest struct {
	LogicalAccountID string `json:"logical_account_id"`
	TradingAccountID string `json:"trading_account_id,omitempty"`
	RiskEventID      string `json:"risk_event_id,omitempty"`
}

// flattenOrderPolicy 描述不同清仓来源在下单策略上的差异（尝试序号口径、下单前检查、限价 IOC 与发单间隔）。
type flattenOrderPolicy struct {
	countAllFinished bool
	forceLimitIOC    bool
	checkAttempt     func(history flattenChildHistory, instrument store.InstrumentRecord, side exchange.Side, quote Quote) error
	onSubmitted      func(result *FlattenAccountResult)
}

func standardFlattenOrderPolicy() flattenOrderPolicy {
	return flattenOrderPolicy{
		checkAttempt: func(history flattenChildHistory, instrument store.InstrumentRecord, side exchange.Side, quote Quote) error {
			if exchange.RuleFor(instrument.MarketType).QuoteGuards {
				return checkStockFlattenAttempt(history, side, quote)
			}
			return checkFlattenAttempt(history)
		},
	}
}

// flattenPlan 把三种清仓来源（人工清仓、保证金减仓、下架限时清仓）的差异收敛到各自入口构造的执行计划里，
// 底层 runFlatten 只跑一套公共执行步骤（锁、冲突检查、撤活跃单、发平仓单、对账终态）。
type flattenPlan struct {
	spaceID          string
	actionID         string
	logicalAccountID string
	actionType       string
	source           string
	reason           string
	requestJSON      string

	pause *store.Pause
	// precondition 在登记动作的事务里检查是否仍要清仓；只在重新登记时调用，工作线程续跑运行中的动作不查。
	precondition    func(tx *store.Tx) error
	conflicts       func(other store.OperatorActionRecord) bool
	reuseRunning    func(other store.OperatorActionRecord) (flattenRunState, bool, error)
	selectMembers   func(ctx context.Context, members []store.LogicalAccountMemberRecord) ([]store.LogicalAccountMemberRecord, error)
	prepareScope    func(ctx context.Context, members []store.LogicalAccountMemberRecord, previous flattenProgress, state *flattenRunState) (flattenScope, error)
	pastDeadline    func() bool
	unblockedAll    func(ctx context.Context, members []store.LogicalAccountMemberRecord) bool
	stopIfUnblocked func(ctx context.Context, tradingAccountID string, result *FlattenAccountResult) bool
	orderPolicy     flattenOrderPolicy
	onTerminal      func()

	attemptStart int64
}

func (p *flattenPlan) isPastDeadline() bool {
	return p.pastDeadline != nil && p.pastDeadline()
}

func (p *flattenPlan) isUnblockedAll(ctx context.Context, members []store.LogicalAccountMemberRecord) bool {
	return p.unblockedAll != nil && p.unblockedAll(ctx, members)
}

func flattenResultFromState(state flattenRunState) FlattenResult {
	return FlattenResult{
		Action:              state.action,
		Accounts:            state.progress.Accounts,
		AttemptStartedAt:    state.progress.AttemptStartedAt,
		FinishingStatus:     state.progress.FinishingStatus,
		FinishingSince:      state.progress.FinishingSince,
		ManualCheckOrderIDs: state.progress.ManualCheckOrderIDs,
	}
}

// ErrNotInLogicalAccount 表示执行账户不属于任何组合账户：MooX 只通过组合账户交易，这样的账户没有可平的仓。
var ErrNotInLogicalAccount = errors.New("执行账户不属于任何组合账户")

// FlattenTradingAccount 只平组合账户里的一个执行账户：撤这个账户的单、平这个账户的仓，组合账户照样暂停（自主下单组合不暂停）。
// 同组合只允许一个运行中清仓、锁的短超时、终结与可重试的分类，都和组合清仓相同。
func (s *Service) FlattenTradingAccount(ctx context.Context, command FlattenCommand) (FlattenResult, error) {
	if err := s.validate(); err != nil {
		return FlattenResult{}, err
	}
	if blank(command.TradingAccountID) {
		return FlattenResult{}, ErrInvalidCommand
	}
	logical, _, err := s.Store.FindLogicalAccountMembership(ctx, command.SpaceID, command.TradingAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return FlattenResult{}, ErrNotInLogicalAccount
	}
	if err != nil {
		return FlattenResult{}, err
	}
	command.LogicalAccountID = logical.LogicalAccountID
	return s.FlattenLogicalAccount(ctx, command)
}

// decodeFlattenRequest 从动作的请求 JSON 恢复清仓命令（工作线程恢复时用）。
func decodeFlattenRequest(action store.OperatorActionRecord) (FlattenCommand, error) {
	var request flattenRequest
	if err := json.Unmarshal([]byte(action.RequestJSON), &request); err != nil {
		return FlattenCommand{}, err
	}
	return FlattenCommand{
		SpaceID:          action.SpaceID,
		ActionID:         action.ActionID,
		LogicalAccountID: action.LogicalAccountID,
		TradingAccountID: request.TradingAccountID,
		Reason:           action.Reason,
		RiskEventID:      request.RiskEventID,
	}, nil
}

func (s *Service) FlattenLogicalAccount(
	ctx context.Context,
	command FlattenCommand,
) (FlattenResult, error) {
	if err := s.validate(); err != nil {
		return FlattenResult{}, err
	}
	plan, err := s.newManualFlattenPlan(command)
	if err != nil {
		return FlattenResult{}, err
	}
	state, err := s.runFlatten(ctx, plan)
	return flattenResultFromState(state), err
}

func (s *Service) newManualFlattenPlan(command FlattenCommand) (*flattenPlan, error) {
	if blank(command.SpaceID) || blank(command.ActionID) ||
		blank(command.LogicalAccountID) || blank(command.Reason) {
		return nil, ErrInvalidCommand
	}
	targetAccountID := strings.TrimSpace(command.TradingAccountID)
	riskEventID := strings.TrimSpace(command.RiskEventID)
	requestBytes, err := json.Marshal(flattenRequest{
		LogicalAccountID: command.LogicalAccountID,
		TradingAccountID: targetAccountID,
		RiskEventID:      riskEventID,
	})
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(command.Reason)
	pause := store.UserPause(reason)
	plan := &flattenPlan{
		spaceID:          command.SpaceID,
		actionID:         command.ActionID,
		logicalAccountID: command.LogicalAccountID,
		actionType:       store.ActionFlatten,
		source:           store.ActionSourceUser,
		reason:           reason,
		requestJSON:      string(requestBytes),
		pause:            &pause,
		conflicts:        conflictsWithAnyFlatten,
		reuseRunning: func(other store.OperatorActionRecord) (flattenRunState, bool, error) {
			var request flattenRequest
			_ = json.Unmarshal([]byte(other.RequestJSON), &request)
			if other.ActionType == store.ActionFlatten && (request.TradingAccountID == "" || request.TradingAccountID == targetAccountID) {
				return runningFlattenState(other), true, nil
			}
			return flattenRunState{action: other}, true, ErrLogicalAccountBusy
		},
		orderPolicy: standardFlattenOrderPolicy(),
	}
	if riskEventID != "" {
		plan.source, plan.pause = store.ActionSourceRisk, nil
		plan.precondition = riskEventActive(command.SpaceID, command.LogicalAccountID, riskEventID)
		// 组合在做别的清仓时等它结束，由风控下一轮再发起，不把别人的动作当成自己的。
		plan.reuseRunning = func(other store.OperatorActionRecord) (flattenRunState, bool, error) {
			return flattenRunState{action: other}, true, ErrLogicalAccountBusy
		}
	}
	if targetAccountID != "" {
		plan.selectMembers = func(_ context.Context, members []store.LogicalAccountMemberRecord) ([]store.LogicalAccountMemberRecord, error) {
			selected := members[:0]
			for _, member := range members {
				if member.TradingAccountID == targetAccountID {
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

// riskEventActive 确认风控清仓对应的触发记录仍未解除：组合自己的记录，或组合所在环境的全部组合记录。
func riskEventActive(spaceID, logicalAccountID, eventID string) func(tx *store.Tx) error {
	return func(tx *store.Tx) error {
		event, err := tx.GetRiskEvent(spaceID, eventID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return totalRiskEventActive(tx, spaceID, logicalAccountID, eventID)
		}
		if err != nil {
			return err
		}
		if event.LogicalAccountID != logicalAccountID || !event.Active() {
			return ErrRiskEventReleased
		}
		return nil
	}
}

func totalRiskEventActive(tx *store.Tx, spaceID, logicalAccountID, eventID string) error {
	event, err := tx.GetRiskTotalEvent(spaceID, eventID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrRiskEventReleased
	}
	if err != nil {
		return err
	}
	logical, err := tx.GetLogicalAccount(spaceID, logicalAccountID)
	if err != nil {
		return err
	}
	if event.Environment != logical.Environment || event.SettlementAsset != logical.SettlementAsset || !event.Active() {
		return ErrRiskEventReleased
	}
	return nil
}

func (s *Service) runFlatten(
	ctx context.Context,
	plan *flattenPlan,
) (flattenRunState, error) {
	ctx, cancel := context.WithTimeout(ctx, s.flattenTimeout())
	defer cancel()
	now := s.clock().UTC()
	expectedAction := store.OperatorActionRecord{
		SpaceID:          plan.spaceID,
		ActionID:         plan.actionID,
		LogicalAccountID: plan.logicalAccountID,
		ActionType:       plan.actionType,
		Source:           plan.source,
		Reason:           plan.reason,
		RequestJSON:      plan.requestJSON,
		Status:           store.ActionStatusRunning,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	existing, found, err := s.existingAction(ctx, expectedAction)
	if err != nil {
		return flattenRunState{}, err
	}
	if found && existing.Status == store.ActionStatusCompleted {
		return decodeFlattenState(existing)
	}
	resuming := found && existing.Status == store.ActionStatusRunning
	// 同一组合只允许一个冲突的运行中清仓，否则两个清仓会互相撤对方的子单。运行中的清仓多半正持着锁，所以锁前先查一次；
	// 请求的动作本身正在运行（工作线程用原动作号恢复）时不查，否则遗留的两个运行中动作会互相指向对方。
	if !resuming {
		if other, ok, err := s.otherRunningFlatten(ctx, plan); err != nil || ok {
			return other, err
		}
	}
	lockCtx, lockCancel := context.WithTimeout(ctx, flattenLockWait)
	unlock, err := s.Store.LockLogicalAccountContext(lockCtx, plan.spaceID, plan.logicalAccountID)
	lockCancel()
	if err != nil {
		if resuming {
			// 运行中的动作由工作线程继续，调用方看到“运行中”即可。
			current, diagnosticErr := s.deferActionLock(ctx, existing, err)
			if _, deferred := diagnosticErr.(submissionDeferredError); deferred {
				diagnosticErr = nil
			}
			return flattenRunState{action: current}, diagnosticErr
		}
		return flattenRunState{action: existing}, ErrLogicalAccountBusy
	}
	defer unlock()
	existing, found, err = s.existingAction(ctx, expectedAction)
	if err != nil {
		return flattenRunState{action: existing}, err
	}
	if found && existing.Status == store.ActionStatusCompleted {
		return decodeFlattenState(existing)
	}
	// 已有动作的进度只解码这一次：起点、减仓目标、收尾状态都从它取。
	var previous flattenRunState
	if found {
		previous, _ = decodeFlattenState(existing)
	}
	// 锁内重读后动作仍在运行：把它置为运行的那次调用已在同一事务里写过暂停。工作线程恢复时不再重复写暂停，
	// 防止覆写风控减仓写入的暂停来源（MARGIN）和减仓状态。
	alreadyRunning := found && existing.Status == store.ActionStatusRunning
	// 锁前判定为恢复运行中动作、但等锁期间动作已落终态（COMPLETED/PARTIAL/FAILED）：不再重启，直接返回已落库终态。
	if resuming && !alreadyRunning {
		return previous, nil
	}
	var action store.OperatorActionRecord
	var other *store.OperatorActionRecord
	err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		// 锁内再查一次，防止两个请求同时通过锁前的检查；恢复自身动作时同样不查。
		if !alreadyRunning {
			for _, actionType := range flattenActionTypes {
				running, err := tx.RunningOperatorActionsOfType(plan.spaceID, plan.logicalAccountID, actionType)
				if err != nil {
					return err
				}
				for index := range running {
					if running[index].ActionID != plan.actionID && plan.conflicts(running[index]) {
						other = &running[index]
						return nil
					}
				}
			}
		}
		if !alreadyRunning && plan.precondition != nil {
			if err := plan.precondition(tx); err != nil {
				return err
			}
		}
		if !alreadyRunning && plan.pause != nil {
			if err := tx.PauseLogicalAccount(plan.spaceID, plan.logicalAccountID, *plan.pause); err != nil {
				return err
			}
		}
		var ensureErr error
		action, _, ensureErr = tx.EnsureOperatorAction(expectedAction)
		if ensureErr != nil {
			return ensureErr
		}
		if action.Status != store.ActionStatusRunning {
			action.Status = store.ActionStatusRunning
			action.LastError = ""
			action.UpdatedAt = s.clock().UTC()
			return tx.UpdateOperatorAction(action)
		}
		return nil
	})
	if err != nil {
		return flattenRunState{action: action}, err
	}
	if other != nil {
		state, _, err := plan.reuseRunning(*other)
		return state, err
	}
	members, err := s.Store.ListLogicalAccountMembers(
		ctx, plan.spaceID, plan.logicalAccountID, true,
	)
	if err != nil {
		return flattenRunState{action: action}, err
	}
	if plan.selectMembers != nil {
		members, err = plan.selectMembers(ctx, members)
		if err != nil {
			if errors.Is(err, ErrNotInLogicalAccount) {
				state := flattenRunState{action: action}
				return state, errors.Join(err, s.persistFlattenProgress(ctx, &state, store.ActionStatusFailed))
			}
			return flattenRunState{action: action}, err
		}
	}
	// 这一轮执行的起点：运行中的动作被工作线程反复恢复时沿用原来的起点；从 FAILED、PARTIAL 重新进入运行（同一个动作号重试）、
	// 或刚创建时记现在（Unix 毫秒，与 t_trade_orders.c_ctime 的毫秒粒度对齐）。
	attemptStart := s.clock().UnixMilli()
	if alreadyRunning {
		if previous.progress.AttemptStartedAt > 0 {
			attemptStart = previous.progress.AttemptStartedAt
		} else if !existing.CreatedAt.IsZero() {
			attemptStart = existing.CreatedAt.UnixMilli()
		}
	}
	plan.attemptStart = attemptStart
	state := flattenRunState{
		action: action,
		progress: flattenProgress{
			AttemptStartedAt: attemptStart,
			Accounts:         make([]FlattenAccountResult, 0, len(members)),
		},
	}
	var scope flattenScope
	if plan.prepareScope != nil {
		scope, err = plan.prepareScope(ctx, members, previous.progress, &state)
		if err != nil {
			return state, err
		}
	}
	// 上一次已经定了结局、只差收拾子单：这次只收拾，不再下单。上一轮记下的各账户进度、进入收尾的时间保留。
	if alreadyRunning && previous.progress.FinishingStatus != "" {
		state.progress.Accounts = previous.progress.Accounts
		state.progress.Unblocked = previous.progress.Unblocked
		state.progress.FinishingSince = previous.progress.FinishingSince
		_, err := s.finishFlatten(ctx, plan, members, &state, previous.progress.FinishingStatus)
		return state, err
	}
	// 过了截止时间（下架时间）：标的已经下架，不再下单，把动作按部分完成收尾；上一轮记下的各账户进度保留（同一个动作号重试也保留）。
	// 先看是否已解除禁止：解除了就走正常流程，由 stopIfUnblocked 撤单后记 COMPLETED 并带“已解除禁止”标记。
	if plan.isPastDeadline() && !plan.isUnblockedAll(ctx, members) {
		if len(previous.progress.Accounts) > 0 {
			state.progress.Accounts = previous.progress.Accounts
		}
		_, err := s.finishFlatten(ctx, plan, members, &state, store.ActionStatusPartial)
		return state, err
	}
	// 预算从收到请求算起，等锁用掉的时间要扣除，加上收尾不能超过网关的调用超时。
	budgetEnd, _ := ctx.Deadline()
	executable := 0
	var sharedErrors []error
	retry := false
	// stillRetrying 为真表示有账户要重试、而且不是“已解除禁止、等撤单确认”的：过了截止时间就该停了。
	stillRetrying := false
	for index, member := range members {
		// 每个账户分到剩余时间的一份，前面的账户耗尽预算时后面的账户仍能执行。
		deadline := time.Now().Add(time.Until(budgetEnd) / time.Duration(len(members)-index))
		accountResult, wasExecutable := s.flattenAccount(
			ctx, plan, scope, member.TradingAccountID, deadline,
		)
		// 本账户的预算到点时，正在做的数据库或接口调用会带着原样的超时错误回来：那是预算用完，不是共享的故障，
		// 记成本账户的预算错误（可重试），不能当作共享错误让整次调用失败。
		if accountResult.cause != nil && errors.Is(accountResult.cause, context.DeadlineExceeded) && !time.Now().Before(deadline) {
			accountResult.cause = &orderapp.AccountExecutionError{TradingAccountID: member.TradingAccountID, Operation: "flatten_budget", Err: accountResult.cause}
		}
		if wasExecutable {
			executable++
		}
		needsRetry := accountResult.retry
		if !accountResult.decided {
			needsRetry = accountResult.cause != nil && !submissionBusinessError(accountResult.cause)
		}
		if accountResult.cause != nil {
			if accountResult.Error == "" {
				accountResult.Error = accountResult.cause.Error()
			}
			if !allSubmissionErrors(accountResult.cause, func(err error) bool {
				return submissionAccountError(err) || submissionBusinessError(err) || isFlattenFinal(err)
			}) {
				sharedErrors = append(sharedErrors, accountResult.cause)
			}
		}
		if needsRetry {
			retry = true
			stillRetrying = stillRetrying || !accountResult.unblocking
			if accountResult.Status == store.ActionStatusCompleted {
				accountResult.Status = store.ActionStatusRunning
			}
		}
		state.progress.Accounts = append(state.progress.Accounts, accountResult)
		state.progress.Unblocked = state.progress.Unblocked || accountResult.Unblocked
		if err := s.persistFlattenProgress(ctx, &state, store.ActionStatusRunning); err != nil {
			return state, errors.Join(errors.Join(sharedErrors...), err)
		}
	}
	status := flattenStatus(state.progress.Accounts, executable)
	if retry {
		status = store.ActionStatusRunning
		// 账户一直异常时清仓不能永远运行，否则恢复自动执行会被挡住。剩余持仓已写入结果，要继续就重新发起。
		// 过了截止时间也停，但只剩“已解除禁止、等撤单确认”的账户时不停，让它们记 COMPLETED。
		if s.roundOlderThan(state.progress.AttemptStartedAt, flattenActionTimeout) || plan.isPastDeadline() && stillRetrying {
			status = store.ActionStatusPartial
		}
	}
	if _, err := s.finishFlatten(ctx, plan, members, &state, status); err != nil {
		return state, errors.Join(errors.Join(sharedErrors...), err)
	}
	return state, errors.Join(sharedErrors...)
}

// clock 返回当前时间（测试可以替换 Now）。
func (s *Service) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// roundOlderThan 判断这一轮执行（从 AttemptStartedAt 起）是否已经超过期限：同一个动作号在 FAILED、PARTIAL 之后重试要重新计时，
// 不能按动作创建时间算（创建很久之后的重试一次只跑一轮就记 PARTIAL）。
func (s *Service) roundOlderThan(attemptStartedAt int64, age time.Duration) bool {
	return s.clock().Sub(time.UnixMilli(attemptStartedAt)) >= age
}

// flattenLockWait 是清仓等组合账户锁的时长。锁是轮询抢占，目标执行器一整轮都持锁，太短实盘下容易报“正忙”。
const flattenLockWait = 2500 * time.Millisecond

// ErrLogicalAccountBusy 表示组合账户锁被占用，这次清仓没有执行。
var ErrLogicalAccountBusy = errors.New("组合账户正忙，稍后再发起清仓")

// otherRunningFlatten 返回同一组合里另一个与当前计划冲突的运行中清仓。
func (s *Service) otherRunningFlatten(ctx context.Context, plan *flattenPlan) (flattenRunState, bool, error) {
	running, err := s.Store.ListRunningOperatorActions(ctx, plan.spaceID, plan.logicalAccountID)
	if err != nil {
		return flattenRunState{}, false, err
	}
	for _, action := range running {
		if action.ActionID != plan.actionID && plan.conflicts(action) {
			return plan.reuseRunning(action)
		}
	}
	return flattenRunState{}, false, nil
}

// flattenActionTypes 是清仓这一族动作：整组清仓、按比例减仓、单标的下架清仓。
var flattenActionTypes = []string{
	store.ActionFlatten, store.ActionReduce, store.ActionDelistFlatten,
}

func conflictsWithAnyFlatten(other store.OperatorActionRecord) bool {
	return slices.Contains(flattenActionTypes, other.ActionType)
}

// runningFlattenState 返回运行中清仓已落库的进度；诊断信息不当作这次调用的错误。
func runningFlattenState(action store.OperatorActionRecord) flattenRunState {
	state, _ := decodeFlattenState(action)
	state.action = action
	return state
}

func (r *FlattenAccountResult) addError(err error) {
	r.Error = joinError(r.Error, err.Error())
	r.cause = errors.Join(r.cause, err)
}

func (s *Service) persistFlattenProgress(
	ctx context.Context,
	state *flattenRunState,
	status string,
) error {
	return s.persistFlattenProgressNote(ctx, state, status, "")
}

// persistFlattenProgressNote 落库清仓进度；note 非空时追加到 last_error（收尾时子单解析、丢弃失败的原因）。
func (s *Service) persistFlattenProgressNote(
	ctx context.Context,
	state *flattenRunState,
	status string,
	note string,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	data, err := json.Marshal(state.progress)
	if err != nil {
		return err
	}
	raw := string(data)
	action := state.action
	action.Status = status
	action.ResultJSON = &raw
	action.LastError = ""
	for _, account := range state.progress.Accounts {
		if account.Error != "" {
			action.LastError = joinError(
				action.LastError,
				account.TradingAccountID+": "+account.Error,
			)
		}
	}
	if note != "" {
		action.LastError = joinError(action.LastError, "收拾子单："+note)
	}
	if err := s.updateAction(ctx, action); err != nil {
		return err
	}
	state.action = action
	return nil
}

func decodeFlattenState(action store.OperatorActionRecord) (flattenRunState, error) {
	state := flattenRunState{action: action}
	if action.ResultJSON == nil {
		if action.LastError == "" {
			return state, nil
		}
		return state, errors.New(action.LastError)
	}
	if err := json.Unmarshal([]byte(*action.ResultJSON), &state.progress); err != nil {
		return state, err
	}
	return state, nil
}

func flattenStatus(accounts []FlattenAccountResult, executable int) string {
	if executable == 0 {
		return store.ActionStatusFailed
	}
	for _, account := range accounts {
		if account.Status != store.ActionStatusCompleted {
			return store.ActionStatusPartial
		}
	}
	return store.ActionStatusCompleted
}

func (s *Service) flattenTimeout() time.Duration {
	if s.FlattenTimeout > 0 {
		return s.FlattenTimeout
	}
	// 要小于网关给清仓接口的 12 秒调用超时（服务目录里这个方法的 timeout_ms），未完成的部分由工作线程继续。
	return 8 * time.Second
}

func decimalOrZero(raw string) (shared.Decimal, error) {
	if strings.TrimSpace(raw) == "" {
		return shared.Zero(), nil
	}
	return shared.ParseDecimal(raw)
}

func joinError(current, next string) string {
	if current == "" {
		return next
	}
	if next == "" {
		return current
	}
	return current + "; " + next
}

func appendUnique(values []string, value string) []string {
	for _, current := range values {
		if current == value {
			return values
		}
	}
	return append(values, value)
}
