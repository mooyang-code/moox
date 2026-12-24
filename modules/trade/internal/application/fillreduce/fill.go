// Package fillreduce 把成交、撤单确认归并进本地账本（订单累计与终态、资金预留、持仓投影）；名字里的 reduce 是“归并”，与减仓无关。
package fillreduce

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
)

type FillOrigin string

var ErrDuplicateFill = errors.New("重复的成交")

const (
	OriginPrivateSocket FillOrigin = "private_stream"
	OriginRESTSnapshot  FillOrigin = "rest_sync"
	OriginPaperMatcher  FillOrigin = "paper_matcher"
)

type Source struct {
	SpaceID          string
	TradingAccountID string
	Kind             FillOrigin
}

// AwaitingBalanceReason 是成交释放预留后、余额快照尚未确认期间持久化的账户未就绪原因。
const AwaitingBalanceReason = "成交待余额同步确认"

type Reducer struct {
	Store   *store.Store
	Now     func() time.Time
	Enqueue func(string)
}

// FinishOrderTx 在调用方的事务里按给定终态结束订单：写终态和结束时间、清零剩余资金预留、升版本；
// rejectCode / reason 非空时覆盖订单对应的结构化错误码与原因字段，为空则保持原值。
// 本地强制结束订单（标的下架、交易所拒单或过期、收盘撤单）都走这里，调用方负责事先确认订单还没结束。
func (r *Reducer) FinishOrderTx(tx *store.Tx, record store.OrderRecord, next order.State, rejectCode order.RejectCode, reason string) error {
	expected := record.Version
	record.State = string(next)
	if rejectCode != order.RejectCodeNone {
		record.RejectCode = string(rejectCode)
	}
	if reason != "" {
		record.RejectReason = reason
	}
	record.RemainingReservedQuantity = "0"
	record.FinishedAt = r.now().UnixMilli()
	record.Version++
	return tx.UpdateOrder(record, expected)
}

func (r *Reducer) ConfirmCancel(
	ctx context.Context,
	spaceID string,
	orderID string,
) error {
	if r == nil || r.Store == nil || strings.TrimSpace(spaceID) == "" ||
		strings.TrimSpace(orderID) == "" {
		return errors.New("trade: invalid cancel confirmation")
	}
	return r.Store.Transaction(ctx, func(tx *store.Tx) error {
		record, err := tx.GetOrder(spaceID, orderID)
		if err != nil {
			return err
		}
		state := order.State(record.State)
		// 已经结束的订单（含刚被同轮成交补成已成交的）不再迁移：交易所说它没了，本地已经有结论。
		if state.Terminal() {
			return nil
		}
		quantity, err := shared.ParseDecimal(record.Quantity)
		if err != nil {
			return fmt.Errorf("trade: corrupted order quantity")
		}
		filled, err := shared.ParseDecimal(record.FilledQuantity)
		if err != nil {
			return fmt.Errorf("trade: corrupted filled quantity")
		}
		aggregate := order.Order{
			ID: shared.OrderID(record.OrderID),
			Spec: order.OrderSpec{
				ClientOrderSpec: order.ClientOrderSpec{Quantity: quantity},
			},
			FilledQuantity: filled, State: state, Version: record.Version,
		}
		expectedVersion := aggregate.Version
		if err := aggregate.ConfirmCancel(); err != nil {
			return err
		}
		record.State = string(aggregate.State)
		record.Version = aggregate.Version
		record.RemainingReservedQuantity = "0"
		record.FinishedAt = r.now().UnixMilli()
		return tx.UpdateOrder(record, expectedVersion)
	})
}

func (r *Reducer) ApplyFill(
	ctx context.Context,
	fill exchange.Fill,
	source Source,
) (bool, error) {
	if err := validateFillInput(r, fill, source); err != nil {
		recordFillResult(source.Kind, false, err)
		return false, err
	}

	applied := false
	duplicate := false
	err := r.Store.Transaction(ctx, func(tx *store.Tx) error {
		record, err := tx.FindOrderForFill(
			source.SpaceID,
			source.TradingAccountID,
			fill.ClientOrderID,
			fill.ExchangeOrderID,
			exchange.SymbolKey{Market: fill.Market, Symbol: fill.ExchangeSymbol},
		)
		if err != nil {
			return err
		}
		if err := r.applyFillTx(ctx, tx, record, fill, source); err != nil {
			if errors.Is(err, ErrDuplicateFill) {
				duplicate = true
				return nil
			}
			return err
		}
		applied = !duplicate
		return nil
	})
	recordFillResult(source.Kind, applied, err)
	if err == nil && applied && r.Enqueue != nil {
		r.Enqueue(source.TradingAccountID)
	}
	return applied, err
}

// ApplyFillToOrderTx is the transaction-aware entry point used by the paper
// matcher. The matcher owns the SQLite transaction and therefore must not
// call ApplyFill, which would attempt to open a nested transaction on the
// single-connection store.
func (r *Reducer) ApplyFillToOrderTx(
	ctx context.Context,
	tx *store.Tx,
	record store.OrderRecord,
	fill exchange.Fill,
	source Source,
) error {
	if err := validateFillInput(r, fill, source); err != nil {
		return err
	}
	return r.applyFillTx(ctx, tx, record, fill, source)
}

func (r *Reducer) applyFillTx(
	_ context.Context,
	tx *store.Tx,
	record store.OrderRecord,
	fill exchange.Fill,
	source Source,
) error {
	if tx == nil {
		return errors.New("trade: Fill reducer transaction is required")
	}
	if fill.Market != exchange.MarketType(record.MarketType) {
		return fmt.Errorf("trade: Fill 市场 %q 与订单市场 %q 不一致", fill.Market, record.MarketType)
	}
	if fill.ExchangeOrderID != "" && record.ExchangeOrderID == "" {
		record.ExchangeOrderID = fill.ExchangeOrderID
	}
	fillID := canonicalFillID(source.TradingAccountID, fill)
	inserted, err := tx.InsertFill(store.FillRecord{
		SpaceID: source.SpaceID, FillID: fillID,
		ExchangeTradeID: fill.ExchangeTradeID, OrderID: record.OrderID,
		ExchangeOrderID:  fill.ExchangeOrderID,
		TradingAccountID: source.TradingAccountID,
		Exchange:         record.Exchange, MarketType: record.MarketType,
		InstrumentID: record.InstrumentID, ExchangeSymbol: fill.ExchangeSymbol,
		Side:         string(fill.Side),
		PositionSide: string(fill.PositionSide), Price: fill.Price.String(),
		Quantity: fill.Quantity.String(), Fee: fill.Fee.String(),
		FeeAsset: fill.FeeAsset, SettlementAsset: fill.SettlementAsset,
		RealizedPnL: fill.RealizedPnL.String(), Role: fill.LiquidityRole,
		TradedAt: fill.TradedAt.UnixMilli(),
	})
	if err != nil || !inserted {
		if err == nil && !inserted {
			return ErrDuplicateFill
		}
		return err
	}
	instrument, err := tx.GetInstrumentByIDForAccount(source.SpaceID, source.TradingAccountID, record.InstrumentID)
	if err != nil {
		return err
	}
	priceTick, err := shared.ParseDecimal(instrument.PriceTick)
	if err != nil {
		return fmt.Errorf("trade: corrupted instrument price tick")
	}
	expectedVersion := record.Version
	if source.Kind == OriginPaperMatcher {
		executionPrice := fill.Price.String()
		record.PaperExecutionPrice = &executionPrice
	}
	if err := applyOrderFill(&record, fillID, fill, priceTick.Scale()); err != nil {
		return err
	}
	if order.State(record.State).Terminal() && record.FinishedAt == 0 {
		record.FinishedAt = fill.TradedAt.UnixMilli()
	}
	if _, err := consumeReservation(&record, fill); err != nil {
		return err
	}
	if _, err := takeUnusedReservation(&record); err != nil {
		return err
	}
	if !exchange.RuleFor(record.MarketType).PositionFromBalance {
		if err := projectSwapPosition(tx, record, fill, priceTick.Scale(), source.Kind == OriginPaperMatcher); err != nil {
			return err
		}
	}
	if err := tx.UpdateOrder(record, expectedVersion); err != nil {
		return err
	}
	return markBalancePendingForLiveFill(tx, source, fill)
}

// markBalancePendingForLiveFill 在成交入账的同一事务内抬高待余额确认水位并关闭准入：
// 成交已经释放订单预留，而余额快照还没有反映这笔支出，确认之前同一笔资金不能再被本地下单检查放行。
// 无论成交来自私有流还是 REST 补录，都与成交入账、预留释放原子完成，重放不会漏掉水位。
func markBalancePendingForLiveFill(tx *store.Tx, source Source, fill exchange.Fill) error {
	if source.Kind == OriginPaperMatcher {
		return nil
	}
	account, err := tx.GetTradingAccount(source.SpaceID, source.TradingAccountID)
	if err != nil {
		return err
	}
	if account.ExecutionMode == string(exchange.ExecutionModePaper) {
		return nil
	}
	// 水位只记在这笔成交所属市场的钱包上：合约成交不会让现货钱包一直等不到确认。
	wallet := account.WalletFor(string(fill.Market))
	if err := tx.RaiseBalancePending(source.SpaceID, source.TradingAccountID, wallet, fill.TradedAt.UnixMilli()); err != nil {
		return err
	}
	return tx.UpdateTradingAccountReadiness(
		source.SpaceID, source.TradingAccountID, false, fill.TradedAt.UnixMilli(), AwaitingBalanceReason,
	)
}

func validateFillInput(r *Reducer, fill exchange.Fill, source Source) error {
	if r == nil || r.Store == nil {
		return errors.New("trade: Fill reducer store is required")
	}
	if strings.TrimSpace(source.SpaceID) == "" ||
		strings.TrimSpace(source.TradingAccountID) == "" ||
		(source.Kind != OriginPrivateSocket && source.Kind != OriginRESTSnapshot && source.Kind != OriginPaperMatcher) {
		return errors.New("trade: invalid Fill source")
	}
	if strings.TrimSpace(fill.ExchangeTradeID) == "" ||
		strings.TrimSpace(fill.ExchangeSymbol) == "" ||
		!fill.Market.Valid() ||
		(strings.TrimSpace(fill.ClientOrderID) == "" &&
			strings.TrimSpace(fill.ExchangeOrderID) == "") ||
		!fill.Side.Valid() ||
		fill.Quantity.Cmp(shared.Zero()) <= 0 ||
		fill.Price.Cmp(shared.Zero()) <= 0 {
		return errors.New("trade: incomplete normalized Fill")
	}
	if fill.TradedAt.IsZero() || fill.TradedAt.UnixMilli() <= 0 {
		return errors.New("trade: Fill traded time is required")
	}
	if fill.Fee.Cmp(shared.Zero()) != 0 && strings.TrimSpace(fill.FeeAsset) == "" {
		return errors.New("trade: Fill fee asset is required")
	}
	return nil
}

// canonicalFillID 是成交的本地主键：账户:市场:代码:成交号。币安现货和合约的成交号是两套独立序列，必须带市场。
func canonicalFillID(accountID string, fill exchange.Fill) string {
	return accountID + ":" + string(fill.Market) + ":" + fill.ExchangeSymbol + ":" + fill.ExchangeTradeID
}

func applyOrderFill(
	record *store.OrderRecord,
	fillID string,
	fill exchange.Fill,
	priceScale int,
) error {
	quantity, err := shared.ParseDecimal(record.Quantity)
	if err != nil || quantity.Cmp(shared.Zero()) <= 0 {
		return fmt.Errorf("trade: corrupted order quantity")
	}
	filled, err := shared.ParseDecimal(record.FilledQuantity)
	if err != nil {
		return fmt.Errorf("trade: corrupted filled quantity")
	}
	averagePrice, err := shared.ParseDecimal(record.AveragePrice)
	if err != nil {
		return fmt.Errorf("trade: corrupted average price")
	}
	aggregate := order.Order{
		ID: shared.OrderID(record.OrderID),
		Spec: order.OrderSpec{
			ClientOrderSpec: order.ClientOrderSpec{Quantity: quantity},
		},
		ExchangeOrderID:  record.ExchangeOrderID,
		FilledQuantity:   filled,
		AverageFillPrice: averagePrice,
		AppliedFills:     make(map[shared.FillID]shared.Decimal),
		State:            order.State(record.State),
		Version:          record.Version,
	}
	// 待提交的订单收到成交，说明交易所已经受理了它（重发前的请求其实成功了）：先认领成挂单，再入账。
	if aggregate.State == order.Pending {
		if err := aggregate.Claim(fill.ExchangeOrderID); err != nil {
			return err
		}
	}
	applyFill := aggregate.ApplyFill
	if order.IsSyntheticOrderID(record.OrderID) {
		applyFill = aggregate.ApplySyntheticFill
	}
	if err := applyFill(order.Fill{
		ID: shared.FillID(fillID), Quantity: fill.Quantity,
	}); err != nil {
		return err
	}
	aggregate.AverageFillPrice, err = divideRounded(
		averagePrice.Mul(filled).Add(fill.Price.Mul(fill.Quantity)),
		aggregate.FilledQuantity,
		priceScale+averagePriceExtraScale,
	)
	if err != nil {
		return err
	}
	// 合成外部订单收到后到的成交会放大数量；其余订单数量不变，保持库里的原样。
	if aggregate.Spec.Quantity.Cmp(quantity) != 0 {
		record.Quantity = aggregate.Spec.Quantity.String()
	}
	record.FilledQuantity = aggregate.FilledQuantity.String()
	record.ExchangeOrderID = aggregate.ExchangeOrderID
	record.AveragePrice = aggregate.AverageFillPrice.String()
	record.State = string(aggregate.State)
	// 一次入账只写一次库：认领加入账在领域模型里是两次迁移，库里的乐观锁版本只加一。
	record.Version++
	return nil
}

func consumeReservation(
	record *store.OrderRecord,
	fill exchange.Fill,
) (shared.Decimal, error) {
	remaining, err := shared.ParseDecimal(record.RemainingReservedQuantity)
	if err != nil {
		return shared.Decimal{}, fmt.Errorf("trade: corrupted remaining reservation")
	}
	reserved, err := shared.ParseDecimal(record.ReservedQuantity)
	if err != nil {
		return shared.Decimal{}, fmt.Errorf("trade: corrupted reservation")
	}
	orderQuantity, err := shared.ParseDecimal(record.Quantity)
	if err != nil || orderQuantity.IsZero() {
		return shared.Decimal{}, fmt.Errorf("trade: corrupted order quantity")
	}

	used := fill.Quantity
	switch {
	case !exchange.MarketType(record.MarketType).Valid():
		return shared.Decimal{}, errors.New("trade: unsupported Fill market type")
	case exchange.RuleFor(record.MarketType).UsesMargin:
		if record.ReduceOnly {
			used = shared.Zero()
		} else {
			used = reserved.Mul(fill.Quantity).Div(orderQuantity)
		}
	case fill.Side == exchange.SideBuy:
		used = fill.Quantity.Mul(fill.Price)
	}
	if used.Cmp(remaining) > 0 {
		used = remaining
	}
	record.RemainingReservedQuantity = remaining.Sub(used).String()
	return used, nil
}

func takeUnusedReservation(record *store.OrderRecord) (shared.Decimal, error) {
	if record.State != string(order.Filled) {
		return shared.Zero(), nil
	}
	remaining, err := shared.ParseDecimal(record.RemainingReservedQuantity)
	if err != nil {
		return shared.Decimal{}, fmt.Errorf("trade: corrupted remaining reservation")
	}
	record.RemainingReservedQuantity = shared.Zero().String()
	return remaining, nil
}

func projectSwapPosition(
	tx *store.Tx,
	record store.OrderRecord,
	fill exchange.Fill,
	priceScale int,
	fromPaperMatcher bool,
) error {
	exchangeSymbol := record.ExchangeSymbol
	key := exchange.NewSymbolKey(record.MarketType, exchangeSymbol)
	// 迟到成交：权威持仓快照（含确认为空仓而删除留下的墓碑）已经覆盖到比这笔成交更晚的时间，成交数量已体现在快照里，
	// 不能再叠加（成交仍照常入账本）。不晚于覆盖时间即跳过（含同毫秒）：持仓版本时间就是最后一次变更（通常正是这笔成交）的时间，同毫秒的成交绝大多数已体现在快照里；
	// 极少数同毫秒多笔成交的误差由下一次权威快照校正。
	// paper 没有独立的交易所权威数据：它的持仓快照读的就是这张本地持仓表，成交由撮合器直接投影，
	// 不能用“外部快照覆盖时间”跳过（否则同毫秒的独立成交会永久漏掉，也没有后续快照能纠正）。
	if !fromPaperMatcher {
		covered, coveredErr := tx.PositionSnapshotCoveredUntil(record.SpaceID, record.TradingAccountID, key, string(exchange.PositionSideNet))
		if coveredErr != nil {
			return coveredErr
		}
		if covered > 0 && fill.TradedAt.UnixMilli() <= covered {
			return nil
		}
	}
	positionRecord, found, err := tx.GetPosition(
		record.SpaceID, record.TradingAccountID, key, string(exchange.PositionSideNet),
	)
	if err != nil {
		return err
	}
	if !found {
		account, err := tx.GetTradingAccount(record.SpaceID, record.TradingAccountID)
		if err != nil {
			return err
		}
		leverage := account.LeverageSettings[record.InstrumentID]
		// A wildcard leverage setting is a generic account fallback. Keep the
		// reducer independent of execution mode; Live and Paper both project the
		// same Position facts from a normalized Fill.
		if leverage == "" {
			leverage = account.LeverageSettings["*"]
		}
		if leverage == "" {
			return errors.New("trade: missing leverage for estimated Position")
		}
		positionRecord = store.PositionRecord{
			SpaceID: record.SpaceID, TradingAccountID: record.TradingAccountID,
			MarketType: record.MarketType, InstrumentID: record.InstrumentID, ExchangeSymbol: exchangeSymbol,
			PositionSide:   string(exchange.PositionSideNet),
			SignedQuantity: "0", EntryPrice: "0", MarkPrice: "0",
			Leverage: leverage, MarginMode: account.MarginMode,
			UsedMargin: "0", LiquidationPrice: "0",
			UnrealizedPnL: "0", RealizedPnL: "0",
		}
	}
	current, err := shared.ParseDecimal(positionRecord.SignedQuantity)
	if err != nil {
		return fmt.Errorf("trade: corrupted Position quantity")
	}
	entryPrice, err := shared.ParseDecimal(positionRecord.EntryPrice)
	if err != nil {
		return fmt.Errorf("trade: corrupted Position entry price")
	}
	realizedPnL, err := shared.ParseDecimal(positionRecord.RealizedPnL)
	if err != nil {
		return fmt.Errorf("trade: corrupted Position realized PnL")
	}
	delta := fill.Quantity
	if fill.Side == exchange.SideSell {
		delta = delta.Neg()
	}
	next := current.Add(delta)
	estimatedEntry, err := estimatedEntryPrice(
		current, entryPrice, delta, fill.Price, next, priceScale,
	)
	if err != nil {
		return err
	}
	positionRecord.EntryPrice = estimatedEntry.String()
	positionRecord.SignedQuantity = next.String()
	positionRecord.MarkPrice = fill.Price.String()
	if next.IsZero() {
		positionRecord.UsedMargin = "0"
		positionRecord.UnrealizedPnL = "0"
	} else {
		leverage, parseErr := shared.ParseDecimal(positionRecord.Leverage)
		if parseErr != nil || leverage.Cmp(shared.Zero()) <= 0 {
			return errors.New("trade: corrupted Position leverage")
		}
		positionRecord.UsedMargin = next.Abs().Mul(fill.Price).Div(leverage).String()
		positionRecord.UnrealizedPnL = fill.Price.Sub(estimatedEntry).Mul(next).String()
	}
	positionRecord.RealizedPnL = realizedPnL.Add(fill.RealizedPnL).String()
	if fill.TradedAt.UnixMilli() > positionRecord.ExchangeUpdatedAt {
		positionRecord.ExchangeUpdatedAt = fill.TradedAt.UnixMilli()
	}
	return tx.UpsertPosition(positionRecord)
}

func estimatedEntryPrice(
	current shared.Decimal,
	currentEntry shared.Decimal,
	delta shared.Decimal,
	fillPrice shared.Decimal,
	next shared.Decimal,
	priceScale int,
) (shared.Decimal, error) {
	if next.IsZero() {
		return shared.Zero(), nil
	}
	if current.IsZero() || current.IsNegative() != next.IsNegative() {
		return fillPrice, nil
	}
	if current.IsNegative() != delta.IsNegative() {
		return currentEntry, nil
	}
	return divideRounded(
		current.Abs().Mul(currentEntry).Add(delta.Abs().Mul(fillPrice)),
		next.Abs(),
		priceScale+averagePriceExtraScale,
	)
}

// averagePriceExtraScale 是均价比标的最小价位多保留的小数位数：每笔成交都取整到最小价位的话，反复加仓的误差会累积，
// 模拟盘没有交易所快照来纠正，盈亏会跟着偏。
const averagePriceExtraScale = 6

func divideRounded(
	numerator shared.Decimal,
	denominator shared.Decimal,
	scale int,
) (shared.Decimal, error) {
	if denominator.Cmp(shared.Zero()) <= 0 || scale < 0 {
		return shared.Decimal{}, errors.New("数值计算参数不合法：除数要大于 0、精度不能为负")
	}
	n := new(big.Rat)
	d := new(big.Rat)
	if _, ok := n.SetString(numerator.String()); !ok {
		return shared.Decimal{}, errors.New("数值格式不合法：被除数无法解析")
	}
	if _, ok := d.SetString(denominator.String()); !ok {
		return shared.Decimal{}, errors.New("数值格式不合法：除数无法解析")
	}
	value := new(big.Rat).Quo(n, d)
	factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	scaledNumerator := new(big.Int).Mul(value.Num(), factor)
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(scaledNumerator, value.Denom(), remainder)
	if new(big.Int).Mul(remainder, big.NewInt(2)).Cmp(value.Denom()) >= 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	raw := quotient.String()
	if scale > 0 {
		for len(raw) <= scale {
			raw = "0" + raw
		}
		raw = raw[:len(raw)-scale] + "." + raw[len(raw)-scale:]
		raw = strings.TrimRight(strings.TrimRight(raw, "0"), ".")
	}
	return shared.ParseDecimal(raw)
}

func recordFillResult(source FillOrigin, applied bool, err error) {
	result := "duplicate"
	if applied {
		result = "applied"
	}
	if err != nil {
		result = "error"
	}
	telemetry.Fills.WithLabelValues(string(source), result).Inc()
}

func (r *Reducer) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}
