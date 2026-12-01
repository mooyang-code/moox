package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// 保证金风控按比例减仓入口：暂停组合、按各持仓算一次目标数量并落库、收敛到目标数量。

type ReduceCommand struct {
	SpaceID          string
	ActionID         string
	LogicalAccountID string
	Reason           string
	// ReduceRatio 必须在 (0, 1) 内，表示按这个比例减仓。
	ReduceRatio shared.Decimal
	// PauseAs 是动作进入运行时暂停组合写入的暂停状态（保证金率风控减仓传 store.MarginPause(store.MarginReduced)）；
	// 零值按人工暂停记，原因取 Reason。工作线程恢复运行中动作时不再覆写暂停状态。
	PauseAs store.Pause
}

type ReduceResult struct {
	Action           store.OperatorActionRecord
	Accounts         []FlattenAccountResult
	AttemptStartedAt int64
	// ReduceTargets 是减仓发起时写定的各持仓目标数量（键：执行账户|标的 ID），之后各轮都收敛到它。
	ReduceTargets map[string]string
	// ReduceDone 是已经算过减仓目标的执行账户：每个账户的目标只在第一次算，之后沿用。
	ReduceDone          []string
	FinishingStatus     string
	FinishingSince      int64
	ManualCheckOrderIDs []string
}

type reduceRequest struct {
	LogicalAccountID string `json:"logical_account_id"`
	ReduceRatio      string `json:"reduce_ratio"`
}

func reduceResultFromState(state flattenRunState) ReduceResult {
	return ReduceResult{
		Action:              state.action,
		Accounts:            state.progress.Accounts,
		AttemptStartedAt:    state.progress.AttemptStartedAt,
		ReduceTargets:       state.progress.ReduceTargets,
		ReduceDone:          state.progress.ReduceDone,
		FinishingStatus:     state.progress.FinishingStatus,
		FinishingSince:      state.progress.FinishingSince,
		ManualCheckOrderIDs: state.progress.ManualCheckOrderIDs,
	}
}

func decodeReduceRequest(action store.OperatorActionRecord) (ReduceCommand, error) {
	var request reduceRequest
	if err := json.Unmarshal([]byte(action.RequestJSON), &request); err != nil {
		return ReduceCommand{}, err
	}
	ratio, err := shared.ParseDecimal(request.ReduceRatio)
	if err != nil {
		return ReduceCommand{}, err
	}
	return ReduceCommand{
		SpaceID:          action.SpaceID,
		ActionID:         action.ActionID,
		LogicalAccountID: action.LogicalAccountID,
		Reason:           action.Reason,
		ReduceRatio:      ratio,
	}, nil
}

func (s *Service) ReduceLogicalAccount(
	ctx context.Context,
	command ReduceCommand,
) (ReduceResult, error) {
	if err := s.validate(); err != nil {
		return ReduceResult{}, err
	}
	plan, err := s.newReducePlan(command)
	if err != nil {
		return ReduceResult{}, err
	}
	state, err := s.runFlatten(ctx, plan)
	return reduceResultFromState(state), err
}

func (s *Service) newReducePlan(command ReduceCommand) (*flattenPlan, error) {
	if blank(command.SpaceID) || blank(command.ActionID) ||
		blank(command.LogicalAccountID) || blank(command.Reason) {
		return nil, ErrInvalidCommand
	}
	if command.ReduceRatio.Cmp(shared.Zero()) <= 0 || command.ReduceRatio.Cmp(shared.MustDecimal("1")) >= 0 {
		return nil, fmt.Errorf("%w: 减仓比例必须在 0 到 1 之间", ErrInvalidCommand)
	}
	ratioText := command.ReduceRatio.String()
	requestBytes, err := json.Marshal(reduceRequest{
		LogicalAccountID: command.LogicalAccountID,
		ReduceRatio:      ratioText,
	})
	if err != nil {
		return nil, err
	}
	pause := command.PauseAs
	if pause.Source == "" {
		pause = store.UserPause(strings.TrimSpace(command.Reason))
	}
	return &flattenPlan{
		spaceID:          command.SpaceID,
		actionID:         command.ActionID,
		logicalAccountID: command.LogicalAccountID,
		actionType:       store.ActionReduce,
		source:           store.ActionSourceMargin,
		reason:           strings.TrimSpace(command.Reason),
		requestJSON:      string(requestBytes),
		pause:            &pause,
		conflicts:        conflictsWithAnyFlatten,
		reuseRunning: func(other store.OperatorActionRecord) (flattenRunState, bool, error) {
			var request reduceRequest
			_ = json.Unmarshal([]byte(other.RequestJSON), &request)
			if other.ActionType == store.ActionReduce && request.ReduceRatio == ratioText {
				return runningFlattenState(other), true, nil
			}
			return flattenRunState{action: other}, true, ErrLogicalAccountBusy
		},
		prepareScope: func(_ context.Context, _ []store.LogicalAccountMemberRecord, previous flattenProgress, state *flattenRunState) (flattenScope, error) {
			// 减仓的目标数量每个账户只算一次：在账户撤单、确认、同步之后算好并落库，再下子单；
			// 之后各轮（包括 FAILED、PARTIAL 后用同一个动作号重放和重启恢复）都沿用，不会再减一次。
			if len(previous.ReduceDone) > 0 || len(previous.ReduceTargets) > 0 {
				state.progress.ReduceTargets = previous.ReduceTargets
				state.progress.ReduceDone = previous.ReduceDone
			}
			targets, decodeErr := decodeTargets(state.progress.ReduceTargets)
			if decodeErr != nil {
				return flattenScope{}, decodeErr
			}
			for _, accountID := range state.progress.ReduceDone {
				targets[scopeKey(accountID, "")] = shared.Zero()
			}
			scope := flattenScope{
				reducing: true,
				targets:  targets,
				ensureTargets: func(callCtx context.Context, tradingAccountID string, settings fundsettings.Settings) error {
					marker := scopeKey(tradingAccountID, "")
					if _, done := targets[marker]; done {
						return nil
					}
					computed, calcErr := s.reduceTargetsForAccount(callCtx, command.SpaceID, command.ReduceRatio, tradingAccountID, settings)
					if calcErr != nil {
						return calcErr
					}
					for key, value := range computed {
						targets[key] = value
					}
					targets[marker] = shared.Zero()
					state.progress.ReduceTargets = encodeTargets(targets)
					state.progress.ReduceDone = appendUnique(state.progress.ReduceDone, tradingAccountID)
					return s.persistFlattenProgress(callCtx, state, store.ActionStatusRunning)
				},
			}
			return scope, nil
		},
		orderPolicy: standardFlattenOrderPolicy(),
	}, nil
}

// reduceTargetsForAccount 为一个账户的减仓算出每个持仓的目标数量：减掉 ratio 比例（按交易所数量步长向下取整），
// 余下的就是目标。现货按受管资产的余额，合约按持仓；减不动一个最小数量的持仓（零头）不登记，不参与减仓。
// 调用方要在撤单确认和同步之后再算，在途子单的成交才不会让目标算偏。
func (s *Service) reduceTargetsForAccount(
	ctx context.Context,
	spaceID string,
	reduceRatio shared.Decimal,
	tradingAccountID string,
	settings fundsettings.Settings,
) (map[string]shared.Decimal, error) {
	targets := make(map[string]shared.Decimal)
	account, err := s.Store.GetTradingAccount(ctx, spaceID, tradingAccountID)
	if err != nil {
		return nil, err
	}
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		return nil, err
	}
	index := newInstrumentIndex(instruments, account.SettlementAsset)
	add := func(instrument store.InstrumentRecord, current shared.Decimal) error {
		step, minimum, ruleErr := instrument.BaseQuantityRules()
		if ruleErr != nil {
			return fmt.Errorf("标的 %s 的数量规则无法解析：%w", instrument.InstrumentID, ruleErr)
		}
		reduce := shared.FloorToStep(current.Abs().Mul(reduceRatio), step)
		// 现货零头和合约减仓量低于最小数量用同一个口径：减不动，不登记。
		if reduce.IsZero() || reduce.Cmp(minimum) < 0 {
			return nil
		}
		signed := reduce
		if current.IsNegative() {
			signed = reduce.Neg()
		}
		targets[scopeKey(account.TradingAccountID, instrument.InstrumentID)] = current.Sub(signed)
		return nil
	}
	if account.HasPositionMarket() {
		positions, err := s.Store.ListPositions(ctx, spaceID, account.TradingAccountID, exchange.SymbolKey{})
		if err != nil {
			return nil, err
		}
		for _, position := range positions {
			quantity, err := decimalOrZero(position.SignedQuantity)
			if err != nil {
				return nil, err
			}
			instrument, found := index.bySymbol[exchange.NewSymbolKey(position.MarketType, position.ExchangeSymbol)]
			// 套利底仓的永续对冲腿不参与清仓和减仓，与执行器一致：平掉它会留下没对冲的底仓现货。
			if quantity.IsZero() || !found || !exposure.Tradable(instrument, account.SettlementAsset) || settings.IsArbitrageBase(instrument.BaseAsset) {
				continue
			}
			if err := add(instrument, quantity); err != nil {
				return nil, err
			}
		}
	}
	if account.HasBalanceMarket() {
		managed, err := s.Store.ManagedAssets(ctx, spaceID, account.TradingAccountID)
		if err != nil {
			return nil, err
		}
		for _, balance := range account.SpotBalances() {
			if _, ok := managed[balance.Asset]; !ok || balance.Asset == account.SettlementAsset {
				continue
			}
			total, err := decimalOrZero(balance.Total)
			if err != nil {
				return nil, err
			}
			instrument, found := index.spot[balance.Asset]
			if total.Cmp(shared.Zero()) <= 0 || !found || !exposure.Tradable(instrument, account.SettlementAsset) {
				continue
			}
			if err := add(instrument, total); err != nil {
				return nil, err
			}
		}
	}
	return targets, nil
}

// encodeTargets / decodeTargets 把减仓目标存进动作结果里（键：执行账户|标的 ID，值为数量字符串）。
func encodeTargets(targets map[string]shared.Decimal) map[string]string {
	encoded := make(map[string]string, len(targets))
	for key, value := range targets {
		if strings.HasSuffix(key, "|") {
			continue // “已算过目标”的账户标记单独存放，不混进目标
		}
		encoded[key] = value.String()
	}
	if len(encoded) == 0 {
		return nil
	}
	return encoded
}

func decodeTargets(encoded map[string]string) (map[string]shared.Decimal, error) {
	targets := make(map[string]shared.Decimal, len(encoded))
	for key, raw := range encoded {
		value, err := shared.ParseDecimal(raw)
		if err != nil {
			return nil, fmt.Errorf("减仓目标 %s 不是合法数字：%w", key, err)
		}
		targets[key] = value
	}
	return targets, nil
}
