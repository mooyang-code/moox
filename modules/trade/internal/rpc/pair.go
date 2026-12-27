package rpc

import (
	"context"
	"fmt"
	"slices"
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
	var funding map[string]accountFunding
	if len(records) > 0 {
		if funding, err = s.pairFunding(ctx, st, spaceID, logical.LogicalAccountID, records); err != nil {
			return &tradepb.ListPairsRsp{RetInfo: errorInfo(err)}, nil
		}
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

// accountFunding 是一个执行账户的资金费流水；早于 from 的没有取全（实盘最长查 90 天，或流水太多没翻完），note 是取不到的原因。
type accountFunding struct {
	entries []exchange.LedgerEntry
	from    time.Time
	note    string
}

// pairFunding 按执行账户分别取成交过永续的账户的资金费：还是启用成员的取到现在；已经离开组合的只取到它在这个组合的
// 最后一笔成交（离开前必须平仓），之后它可能在别的组合里交易同一个合约。
func (s *ConsoleServer) pairFunding(ctx context.Context, st *store.Store, spaceID, logicalAccountID string, records []store.FillRecord) (map[string]accountFunding, error) {
	members, err := st.ListLogicalAccountMembers(ctx, spaceID, logicalAccountID, false)
	if err != nil {
		return nil, err
	}
	start, now := time.UnixMilli(records[0].TradedAt).UTC(), time.Now().UTC()
	until := make(map[string]time.Time)
	for _, record := range records {
		if exchange.MarketType(record.MarketType) == exchange.MarketTypeSwap {
			until[record.TradingAccountID] = time.UnixMilli(record.TradedAt).UTC() // 成交按时间升序
		}
	}
	for _, member := range members {
		if _, traded := until[member.TradingAccountID]; traded {
			until[member.TradingAccountID] = now
		}
	}
	ctx, cancel := context.WithTimeout(ctx, ledgerQueryTimeout)
	defer cancel()
	result := make(map[string]accountFunding, len(until))
	for accountID, end := range until {
		account, err := st.GetTradingAccountByID(ctx, accountID)
		if err != nil {
			return nil, err
		}
		result[accountID] = s.accountFunding(ctx, st, account, start, end)
	}
	return result, nil
}

func (s *ConsoleServer) accountFunding(ctx context.Context, st *store.Store, account store.TradingAccountRecord, start, end time.Time) accountFunding {
	if account.ExecutionMode == string(exchange.ExecutionModePaper) {
		return paperFunding(ctx, st, account, start, end)
	}
	from := start
	if earliest := time.Now().UTC().Add(-pairFundingWindow); from.Before(earliest) {
		from = earliest
	}
	if !from.Before(end) {
		return accountFunding{from: from}
	}
	source, err := s.ledgerSource(account.TradingAccountID)
	if err != nil {
		return accountFunding{from: from, note: fmt.Sprintf("账户 %s 的资金费没有取到：%v", account.Name, err)}
	}
	entries, complete, oldest, err := fundingEntries(ctx, source, from, end)
	if err != nil {
		return accountFunding{from: from, note: fmt.Sprintf("账户 %s 的资金费流水查询失败", account.Name)}
	}
	if !complete {
		from = oldest
	}
	return accountFunding{from: from, entries: entries}
}

func paperFunding(ctx context.Context, st *store.Store, account store.TradingAccountRecord, start, end time.Time) accountFunding {
	result := accountFunding{from: start}
	records, total, err := st.ListPaperFundingFees(ctx, account.SpaceID, account.TradingAccountID, start.UnixMilli(), end.UnixMilli(), maxPairFunding)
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
	return result
}

// fundingStarts 给出一对里每个执行账户的资金费从什么时候算起，按两条腿里的永续一起判断。
// 成交与持仓对得上：每个账户从它在这一对里的第一笔成交算起，之前的是在别处交易的。
// 对不上（较早的成交已清理，或账户里原来就有持仓）：只有一个账户时从这一对的起点算；有多个就不知道各自是什么时候
// 开始持有的，返回空。
func fundingStarts(legs []targetapp.PairLegView, fills map[string][]store.FillRecord, matched map[string]bool, since int64) map[string]int64 {
	starts, accounts, complete := make(map[string]int64), make(map[string]bool), true
	for _, leg := range legs {
		if exchange.MarketOfInstrumentID(leg.InstrumentID) != exchange.MarketTypeSwap {
			continue
		}
		for _, record := range fills[leg.InstrumentID] {
			if at, ok := starts[record.TradingAccountID]; !ok || record.TradedAt < at {
				starts[record.TradingAccountID] = record.TradedAt
			}
			accounts[record.TradingAccountID] = true
		}
		for _, accountID := range leg.Holders {
			accounts[accountID] = true
		}
		complete = complete && matched[leg.InstrumentID]
	}
	switch {
	case complete:
		return starts
	case len(accounts) > 1:
		return nil
	}
	for accountID := range starts {
		starts[accountID] = since
	}
	return starts
}

// legFunding 汇总一条永续腿的资金费，每个成交过它的账户从 starts 里的时刻算起。
// 交易所代码按成交里出现过的匹配（换过交易所的，同一个标的有不同的代码）。取不全时返回原因。
func legFunding(records []store.FillRecord, funding map[string]accountFunding, starts map[string]int64) (shared.Decimal, []string) {
	symbols, traded := make(map[string]bool), make(map[string]bool)
	for _, record := range records {
		symbols[record.ExchangeSymbol], traded[record.TradingAccountID] = true, true
	}
	total := shared.Zero()
	var notes []string
	for accountID := range traded {
		account, since := funding[accountID], starts[accountID]
		switch {
		case account.note != "":
			notes = append(notes, account.note)
		case since < account.from.UnixMilli():
			notes = append(notes, "资金费流水只取到最近一段（最长 90 天）")
		}
		for _, entry := range account.entries {
			if symbols[entry.ExchangeSymbol] && entry.Time.UnixMilli() >= since {
				total = total.Add(entry.Amount)
			}
		}
	}
	return total, notes
}

// pairPerformance 填一对的收益：每条腿都按“期末持仓 × 现价 + 卖出成交额 − 买入成交额”算价差，现货、永续、已平仓、持仓中同一个公式。
// 不能累加成交上的已实现盈亏：现货成交的那一列恒为 0，对冲持平的一对会显示成大额亏损。
func pairPerformance(pair *tradepb.Pair, view targetapp.PairView, fills map[string][]store.FillRecord, funding map[string]accountFunding, settlement string, truncated bool) error {
	spread, fee, received := shared.Zero(), shared.Zero(), shared.Zero()
	others := map[string]shared.Decimal{}
	var notes []string
	spreadKnown, fundingKnown := !truncated, !truncated
	if truncated {
		notes = append(notes, "成交太多，没有读全")
	}
	legs := []targetapp.PairLegView{view.Long, view.Short}
	// 两条腿用同一个起点：成交清理后各自留下的最早一笔不同，分开算会有一段时间只含一条腿的资金费。
	for _, leg := range legs {
		if records := fills[leg.InstrumentID]; len(records) > 0 && (pair.Since == 0 || records[0].TradedAt < pair.Since) {
			pair.Since = records[0].TradedAt
		}
	}
	matched := make(map[string]bool, len(legs))
	for _, leg := range legs {
		records := fills[leg.InstrumentID]
		if len(records) == 0 {
			switch matched[leg.InstrumentID] = leg.PositionKnown && leg.Position.IsZero(); {
			case !leg.PositionKnown:
				spreadKnown, fundingKnown = false, false
				notes = append(notes, leg.InstrumentID+" 停牌，持仓读不到")
			case !leg.Position.IsZero():
				spreadKnown, fundingKnown = false, false
				notes = append(notes, leg.InstrumentID+" 有持仓但没有成交明细（已清理，或账户里原来就有持仓）")
			}
			continue
		}
		result, err := legPerformance(leg, records, settlement)
		if err != nil {
			return err
		}
		matched[leg.InstrumentID] = result.matched
		fee = fee.Add(result.fee)
		for asset, amount := range result.others {
			others[asset] = others[asset].Add(amount)
		}
		switch {
		case !leg.PositionKnown:
			spreadKnown = false
			notes = append(notes, leg.InstrumentID+" 停牌，持仓读不到")
		case !result.matched:
			spreadKnown = false
			notes = append(notes, leg.InstrumentID+" 的持仓与留着的成交对不上（较早的成交明细已清理，或账户里原来就有持仓），资金费只含起算时间之后的，手续费只含还留着的成交")
		case leg.Price == nil && !leg.Position.IsZero():
			spreadKnown = false
			notes = append(notes, leg.InstrumentID+" 取不到现价")
		case !leg.Position.IsZero():
			spread = spread.Add(result.cash).Add(leg.Position.Mul(*leg.Price))
		default:
			spread = spread.Add(result.cash)
		}
	}
	starts := fundingStarts(legs, fills, matched, pair.Since)
	if starts == nil {
		notes, fundingKnown = append(notes, "用过多个执行账户，成交又不完整，资金费分不清各自从什么时候算起"), false
	}
	for _, leg := range legs {
		if starts == nil || exchange.MarketOfInstrumentID(leg.InstrumentID) != exchange.MarketTypeSwap {
			continue
		}
		amount, missing := legFunding(fills[leg.InstrumentID], funding, starts)
		received = received.Add(amount)
		if len(missing) > 0 {
			notes, fundingKnown = append(notes, missing...), false
		}
	}
	if pair.Since == 0 {
		pair.Note = strings.Join(notes, "；")
		return nil
	}
	if fundingKnown {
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
	// 两条腿会报同一个原因，只写一次。
	slices.Sort(notes)
	pair.Note = strings.Join(slices.Compact(notes), "；")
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
