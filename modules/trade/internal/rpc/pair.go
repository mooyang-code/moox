package rpc

import (
	"context"
	"fmt"
	"strings"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
)

const (
	// maxPairFills、maxPairFunding 是一次计算最多读的成交与模拟盘资金费条数，超过时收益算不全，如实标明。
	maxPairFills   = 50000
	maxPairFunding = 50000
	// pairFundingWindow 是实盘资金费流水最长能查多久。
	pairFundingWindow = 90 * 24 * time.Hour
)

// pairMatchTolerance 是成交累计数量与实际持仓允许的相对差（相对历史最大持仓）：现货手续费、零头会差一点点。
var pairMatchTolerance = shared.MustDecimal("0.001")

// ListPairs 列出组合的配对：两条腿的持仓、比例、状态，和从最早一笔还留着的成交起的资金费、价差、手续费。
func (s *ConsoleServer) ListPairs(ctx context.Context, req *tradepb.ListPairsReq) (*tradepb.ListPairsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListPairsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Store == nil || s.ExecutionServer == nil || s.Pairs == nil {
		return &tradepb.ListPairsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	st := s.Store.ReadOnly()
	logical, err := st.GetLogicalAccount(ctx, spaceID, req.GetLogicalAccountId())
	if err != nil {
		return &tradepb.ListPairsRsp{RetInfo: errorInfo(err)}, nil
	}
	views, err := s.Pairs(ctx, spaceID, logical.LogicalAccountID)
	if err != nil {
		return &tradepb.ListPairsRsp{RetInfo: errorInfo(err)}, nil
	}
	rsp := &tradepb.ListPairsRsp{RetInfo: success(), SettlementAsset: logical.SettlementAsset}
	if len(views) == 0 {
		return rsp, nil
	}
	instruments := make([]string, 0, 2*len(views))
	for _, view := range views {
		instruments = append(instruments, view.Long.InstrumentID, view.Short.InstrumentID)
	}
	records, truncated, err := st.ListFillsOfInstruments(ctx, spaceID, logical.LogicalAccountID, instruments, maxPairFills)
	if err != nil {
		return &tradepb.ListPairsRsp{RetInfo: errorInfo(err)}, nil
	}
	fills := make(map[string][]store.FillRecord)
	for _, record := range records {
		fills[record.InstrumentID] = append(fills[record.InstrumentID], record)
	}
	var funding pairFunding
	if len(records) > 0 {
		funding = s.pairFunding(ctx, st, spaceID, logical.LogicalAccountID, time.UnixMilli(records[0].TradedAt).UTC())
	}
	for _, view := range views {
		pair := pairToPB(view)
		if err := pairPerformance(pair, view, fills, funding, logical.SettlementAsset, truncated); err != nil {
			return &tradepb.ListPairsRsp{RetInfo: errorInfo(err)}, nil
		}
		rsp.Pairs = append(rsp.Pairs, pair)
	}
	return rsp, nil
}

var pairStates = map[targetapp.PairState]tradepb.PairState{
	targetapp.PairStateNormal: tradepb.PairState_PAIR_STATE_NORMAL, targetapp.PairStateOpening: tradepb.PairState_PAIR_STATE_OPENING,
	targetapp.PairStateUnbalanced: tradepb.PairState_PAIR_STATE_UNBALANCED, targetapp.PairStateCooling: tradepb.PairState_PAIR_STATE_COOLING,
	targetapp.PairStateSuspended: tradepb.PairState_PAIR_STATE_SUSPENDED, targetapp.PairStateClosing: tradepb.PairState_PAIR_STATE_CLOSING,
	targetapp.PairStateClosed: tradepb.PairState_PAIR_STATE_CLOSED, targetapp.PairStateUnknown: tradepb.PairState_PAIR_STATE_UNKNOWN,
}

func pairToPB(view targetapp.PairView) *tradepb.Pair {
	pair := &tradepb.Pair{
		PairId: view.ID, Long: pairLegToPB(view.Long), Short: pairLegToPB(view.Short), State: pairStates[view.State],
		TargetRatio: view.TargetRatio.RoundDown(6).String(),
	}
	if !view.CoolingUntil.IsZero() {
		pair.CoolingUntil = view.CoolingUntil.UnixMilli()
	}
	if ratio := view.ActualRatio(); ratio != nil {
		pair.ActualRatio = decimalText(ratio.RoundDown(6))
	}
	return pair
}

func pairLegToPB(leg targetapp.PairLegView) *tradepb.PairLeg {
	out := &tradepb.PairLeg{InstrumentId: leg.InstrumentID}
	if leg.PositionKnown {
		out.Position = decimalText(leg.Position)
	}
	if leg.Price != nil {
		out.Price = decimalText(*leg.Price)
	}
	if notional := leg.Notional(); notional != nil {
		out.Notional = decimalText(*notional)
	}
	return out
}

func decimalText(value shared.Decimal) *string {
	text := value.String()
	return &text
}

// pairFunding 是组合成员账户的资金费流水；from 是取全了的起点，note 是取不全的原因。
type pairFunding struct {
	entries []exchange.LedgerEntry
	from    time.Time
	note    string
}

func (s *ConsoleServer) pairFunding(ctx context.Context, st *store.Store, spaceID, logicalAccountID string, start time.Time) pairFunding {
	end := time.Now().UTC()
	if earliest := end.Add(-pairFundingWindow); start.Before(earliest) {
		start = earliest
	}
	result := pairFunding{from: start}
	members, err := st.ListLogicalAccountMembers(ctx, spaceID, logicalAccountID, true)
	if err != nil {
		result.note = "成员账户读取失败，资金费没有取到"
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, ledgerQueryTimeout)
	defer cancel()
	for _, member := range members {
		account, err := st.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			result.note = "成员账户读取失败，资金费没有取到"
			return result
		}
		if !account.SupportsMarket(string(exchange.MarketTypeSwap)) {
			continue
		}
		if account.ExecutionMode == string(exchange.ExecutionModePaper) {
			records, total, err := st.ListPaperFundingFees(ctx, spaceID, account.TradingAccountID, start.UnixMilli(), end.UnixMilli(), maxPairFunding)
			switch {
			case err != nil:
				result.note = "资金费记录读取失败"
			case total > int64(len(records)):
				result.note = "资金费记录太多，没有取全"
			case account.Exchange != string(exchange.ExchangeBinance):
				result.note = strings.ToUpper(account.Exchange) + " 模拟盘暂不结算资金费"
			}
			for _, record := range records {
				amount, err := shared.ParseDecimal(record.Amount)
				if err != nil {
					result.note = "资金费记录无法解析"
					continue
				}
				result.entries = append(result.entries, exchange.LedgerEntry{
					ExchangeSymbol: record.ExchangeSymbol, Asset: record.Asset, Amount: amount, Time: time.UnixMilli(record.SettledAt).UTC(),
				})
			}
			continue
		}
		source, err := s.ledgerSource(account.TradingAccountID)
		if err != nil {
			result.note = fmt.Sprintf("资金费没有取到：%v", err)
			continue
		}
		entries, complete, _, err := fundingEntries(ctx, source, start, end)
		switch {
		case err != nil:
			result.note = "资金费流水查询失败"
		case !complete:
			result.note = "资金费流水太多，没有取全"
		}
		result.entries = append(result.entries, entries...)
	}
	return result
}

// pairPerformance 填一对的收益：每条腿都按“期末持仓 × 现价 + 卖出成交额 − 买入成交额”算价差，现货、永续、已平仓、持仓中同一个公式。
// 不能累加成交上的已实现盈亏：现货成交的那一列恒为 0，对冲持平的一对会显示成大额亏损。
func pairPerformance(pair *tradepb.Pair, view targetapp.PairView, fills map[string][]store.FillRecord, funding pairFunding, settlement string, truncated bool) error {
	spread, fee, received := shared.Zero(), shared.Zero(), shared.Zero()
	others := map[string]shared.Decimal{}
	var notes []string
	spreadKnown := !truncated
	if truncated {
		notes = append(notes, "成交太多，没有读全")
	}
	for _, leg := range []targetapp.PairLegView{view.Long, view.Short} {
		records := fills[leg.InstrumentID]
		if len(records) == 0 {
			if !leg.Position.IsZero() || !leg.PositionKnown {
				spreadKnown = false
			}
			continue
		}
		first := records[0].TradedAt
		if pair.Since == 0 || first < pair.Since {
			pair.Since = first
		}
		result, err := legPerformance(leg, records, settlement)
		if err != nil {
			return err
		}
		fee = fee.Add(result.fee)
		for asset, amount := range result.others {
			others[asset] = others[asset].Add(amount)
		}
		switch {
		case !leg.PositionKnown:
			spreadKnown = false
		case !result.matched:
			spreadKnown = false
			notes = append(notes, leg.InstrumentID+" 的持仓与留着的成交对不上（较早的成交明细已清理，或账户里原来就有持仓）")
		case leg.Price == nil && !leg.Position.IsZero():
			spreadKnown = false
			notes = append(notes, leg.InstrumentID+" 取不到现价")
		case !leg.Position.IsZero():
			spread = spread.Add(result.cash).Add(leg.Position.Mul(*leg.Price))
		default:
			spread = spread.Add(result.cash)
		}
		if exchange.MarketType(records[0].MarketType) != exchange.MarketTypeSwap {
			continue
		}
		for _, entry := range funding.entries {
			if entry.ExchangeSymbol == records[0].ExchangeSymbol && entry.Time.UnixMilli() >= first {
				received = received.Add(entry.Amount)
			}
		}
	}
	if pair.Since == 0 {
		return nil
	}
	if funding.note == "" && pair.Since < funding.from.UnixMilli() {
		funding.note = "资金费只能查最近 90 天"
	}
	if funding.note != "" {
		notes = append(notes, funding.note)
	} else {
		pair.Funding = decimalText(received)
	}
	pair.Fee = decimalText(fee)
	if spreadKnown {
		pair.Spread = decimalText(spread)
	}
	if spreadKnown && pair.Funding != nil {
		pair.Net = decimalText(received.Add(spread).Sub(fee))
	}
	pair.OtherFees = pnlAmountsToPB(store.SortedAmounts(others))
	pair.Note = strings.Join(notes, "；")
	return nil
}

type legResult struct {
	// cash 是卖出成交额 − 买入成交额；matched 报告成交累计的数量与实际持仓对得上。
	cash    shared.Decimal
	fee     shared.Decimal
	others  map[string]shared.Decimal
	matched bool
}

func legPerformance(leg targetapp.PairLegView, records []store.FillRecord, settlement string) (legResult, error) {
	result := legResult{cash: shared.Zero(), fee: shared.Zero(), others: map[string]shared.Decimal{}}
	quantity, peak := shared.Zero(), shared.Zero()
	coin := exchange.CoinOf(leg.InstrumentID)
	for _, record := range records {
		var values [3]shared.Decimal
		for index, text := range []string{record.Price, record.Quantity, record.Fee} {
			value, err := shared.ParseDecimal(text)
			if err != nil {
				return legResult{}, fmt.Errorf("成交 %s 的金额无法解析：%w", record.FillID, err)
			}
			values[index] = value
		}
		price, signed, paid := values[0], values[1], values[2]
		if record.Side == string(exchange.SideSell) {
			signed = signed.Neg()
		}
		quantity = quantity.Add(signed)
		result.cash = result.cash.Sub(signed.Mul(price))
		switch {
		case paid.IsZero():
		case record.FeeAsset == settlement:
			result.fee = result.fee.Add(paid)
		case record.FeeAsset == coin && exchange.MarketType(record.MarketType) != exchange.MarketTypeSwap:
			// 现货买入用买到的币付手续费：持仓少了这么多，按成交价折成手续费，不算进价差。
			quantity = quantity.Sub(paid)
			result.cash, result.fee = result.cash.Add(paid.Mul(price)), result.fee.Add(paid.Mul(price))
		default:
			result.others[record.FeeAsset] = result.others[record.FeeAsset].Add(paid)
		}
		if quantity.Abs().Cmp(peak) > 0 {
			peak = quantity.Abs()
		}
	}
	result.matched = leg.PositionKnown && quantity.Sub(leg.Position).Abs().Cmp(peak.Mul(pairMatchTolerance)) <= 0
	return result, nil
}
