package rpc

import (
	"context"
	"fmt"
	"testing"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

func pairLegView(instrumentID, position, price string) targetapp.PairLegView {
	view := targetapp.PairLegView{InstrumentID: instrumentID, Position: shared.MustDecimal(position), PositionKnown: true}
	if price != "" {
		value := shared.MustDecimal(price)
		view.Price = &value
	}
	return view
}

func pairFill(instrumentID, side, quantity, price, fee, feeAsset string, at int64) store.FillRecord {
	market := string(exchange.MarketOfInstrumentID(instrumentID))
	return store.FillRecord{FillID: instrumentID + side, InstrumentID: instrumentID, MarketType: market, ExchangeSymbol: exchange.CoinOf(instrumentID) + "USDT",
		Side: side, Quantity: quantity, Price: price, Fee: fee, FeeAsset: feeAsset, TradedAt: at}
}

func performanceOf(t *testing.T, long, short targetapp.PairLegView, funding accountFunding, truncated bool, records ...store.FillRecord) *tradepb.Pair {
	t.Helper()
	fills := map[string][]store.FillRecord{}
	for _, record := range records {
		fills[record.InstrumentID] = append(fills[record.InstrumentID], record)
	}
	pair := &tradepb.Pair{}
	require.NoError(t, pairPerformance(pair, targetapp.PairView{Long: long, Short: short}, fills, map[string]accountFunding{"": funding}, "USDT", truncated))
	return pair
}

// 现货多、永续空：价格涨 10%，两条腿相抵，价差为 0。现货成交没有已实现盈亏，不能靠它算。
func TestPairPerformanceSpotSwap(t *testing.T) {
	funding := accountFunding{from: time.UnixMilli(1), entries: []exchange.LedgerEntry{
		{ExchangeSymbol: "BTCUSDT", Asset: "USDT", Amount: shared.MustDecimal("3"), Time: time.UnixMilli(1500)},
		{ExchangeSymbol: "BTCUSDT", Asset: "USDT", Amount: shared.MustDecimal("9"), Time: time.UnixMilli(500)}, // 建仓之前，不算
		{ExchangeSymbol: "ETHUSDT", Asset: "USDT", Amount: shared.MustDecimal("9"), Time: time.UnixMilli(1500)},
	}}
	open := []store.FillRecord{
		pairFill("BTC-USDT-SPOT", "BUY", "10", "100", "1", "USDT", 1000),
		pairFill("BTC-USDT-SWAP", "SELL", "10", "100", "0.5", "USDT", 1001),
	}
	held := performanceOf(t, pairLegView("BTC-USDT-SPOT", "10", "110"), pairLegView("BTC-USDT-SWAP", "-10", "110"), funding, false, open...)
	require.Equal(t, int64(1000), held.GetSince())
	require.Equal(t, []string{"3", "0", "1.5", "1.5"}, []string{held.GetFunding(), held.GetSpread(), held.GetFee(), held.GetNet()})
	require.Empty(t, held.GetNote())

	closed := performanceOf(t, pairLegView("BTC-USDT-SPOT", "0", ""), pairLegView("BTC-USDT-SWAP", "0", ""), funding, false, append(open,
		pairFill("BTC-USDT-SPOT", "SELL", "10", "111", "1", "USDT", 2000), pairFill("BTC-USDT-SWAP", "BUY", "10", "110", "0.5", "USDT", 2001))...)
	require.Equal(t, "10", closed.GetSpread(), "已平仓的不需要现价：现货赚 110，永续亏 100")
	require.Equal(t, "10", closed.GetNet())
}

// 现货买入用买到的币付手续费：持仓少了这部分，折成手续费，不算进价差；BNB 抵扣的手续费单独列。
func TestPairPerformanceFeeAssets(t *testing.T) {
	pair := performanceOf(t, pairLegView("BTC-USDT-SPOT", "9.99", "100"), pairLegView("BTC-USDT-SWAP", "-10", "100"), accountFunding{from: time.UnixMilli(1)}, false,
		pairFill("BTC-USDT-SPOT", "BUY", "10", "100", "0.01", "BTC", 1000), pairFill("BTC-USDT-SWAP", "SELL", "10", "100", "0.002", "BNB", 1000))
	require.Equal(t, []string{"0", "0", "1", "-1"}, []string{pair.GetFunding(), pair.GetSpread(), pair.GetFee(), pair.GetNet()})
	require.Len(t, pair.GetOtherFees(), 1)
	require.Equal(t, "BNB", pair.GetOtherFees()[0].GetAsset())
}

// 算不全时留空并说明，不能给出一个错的数。
func TestPairPerformanceIncomplete(t *testing.T) {
	open := pairFill("BTC-USDT-SWAP", "BUY", "10", "100", "1", "USDT", 1000)
	other := pairFill("ETH-USDT-SWAP", "SELL", "10", "100", "1", "USDT", 1000)
	short := pairLegView("ETH-USDT-SWAP", "-10", "100")
	from := accountFunding{from: time.UnixMilli(1)}

	cleaned := performanceOf(t, pairLegView("BTC-USDT-SWAP", "25", "100"), short, from, false, open, other)
	require.Nil(t, cleaned.Spread)
	require.Nil(t, cleaned.Net)
	require.Equal(t, "2", cleaned.GetFee())
	require.Contains(t, cleaned.GetNote(), "BTC-USDT-SWAP 的持仓与留着的成交对不上")

	noPrice := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", ""), short, from, false, open, other)
	require.Nil(t, noPrice.Spread)
	require.Contains(t, noPrice.GetNote(), "取不到现价")

	noFunding := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, accountFunding{from: time.UnixMilli(1), note: "资金费流水查询失败"}, false, open, other)
	require.Nil(t, noFunding.Funding)
	require.Nil(t, noFunding.Net)
	require.Equal(t, "0", noFunding.GetSpread())

	late := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, accountFunding{from: time.UnixMilli(5000)}, false, open, other)
	require.Nil(t, late.Funding)
	require.Contains(t, late.GetNote(), "90 天")
	// 流水没取全的那一段早于这一对的起点时，不影响它。
	require.Equal(t, "0", performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, accountFunding{from: time.UnixMilli(900)}, false, open, other).GetFunding())

	truncated := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, from, true, open, other)
	require.Nil(t, truncated.Spread)
	require.Nil(t, truncated.Funding)
	empty := performanceOf(t, pairLegView("BTC-USDT-SWAP", "0", ""), pairLegView("ETH-USDT-SWAP", "0", ""), from, false)
	require.Zero(t, empty.GetSince())
	require.Nil(t, empty.Fee)
}

type pairPrices map[string]string

func (p pairPrices) LatestPrice(ctx context.Context, _ string, key exchange.SymbolKey) (targetapp.Quote, error) {
	if _, cached := exchange.CachedQuotesOnly(ctx); !cached {
		return targetapp.Quote{}, fmt.Errorf("页面查询只能读报价缓存")
	}
	return targetapp.Quote{Price: shared.MustDecimal(p[key.Symbol]), UpdatedAt: time.Now()}, nil
}

// pairEnv 是一个真实库加 ListPairs 的环境：ANUU 多、ANT 空，两条腿各持有 10 与 -5，资金费每次 ANUU 付 1、ANT 收 3。
type pairEnv struct {
	t      *testing.T
	store  *store.Store
	server *ConsoleServer
	seq    int
}

func newPairEnv(t *testing.T) *pairEnv {
	env := &pairEnv{t: t, store: openRPCStore(t)}
	env.write(func(tx *store.Tx) error {
		for _, base := range []string{"ANUU", "ANT"} {
			if err := tx.UpsertInstrument(store.InstrumentRecord{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: base + "USDT", InstrumentID: base + "-USDT-SWAP",
				BaseAsset: base, QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: true, ContractValue: "1", ContractValueAsset: base,
				PriceTick: "0.01", ExchangeQuantityStep: "0.01", MinExchangeQuantity: "0.01", Status: "TRADING",
			}); err != nil {
				return err
			}
		}
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical", Environment: "PAPER",
			SettlementAsset: "USDT", ControlMode: "STRATEGY", PauseReason: "x"})
	})
	env.member("account-a", true)
	executor := &targetapp.Executor{Store: env.store, Prices: pairPrices{"ANUUUSDT": "40", "ANTUSDT": "160"}, Now: time.Now}
	env.server = &ConsoleServer{Store: env.store, ExecutionServer: &ExecutionServer{Store: env.store, Pairs: executor.PairViews}, Adapters: adapterMap{}}
	unlock := env.store.LockLogicalAccount("space-1", "logical-1")
	defer unlock()
	now := time.Now()
	_, accepted, err := env.store.AcceptLogicalAccountTargetWithHistoryLocked(context.Background(), store.TargetHistoryRecord{
		SpaceID: "space-1", TargetID: "t1", LogicalAccountID: "logical-1", InstanceID: "i", SessionID: "s", SessionStartedAt: 1, StrategyID: "x",
		BarEndTime: now.UnixMilli(), ValidUntil: now.Add(time.Hour).UnixMilli(), RequestHash: "h", Equity: "1000", EquitySourceTime: 1, ReferencePricesJSON: "{}", RecordedAt: now.UnixMilli(),
		WeightsJSON:         `[{"instrument_id":"ANUU-USDT-SWAP","target_weight":"0.4","pair_id":"p"},{"instrument_id":"ANT-USDT-SWAP","target_weight":"-0.8","pair_id":"p"}]`,
		QuantityTargetsJSON: `[{"instrument_id":"ANUU-USDT-SWAP","quantity":"10","pair_id":"p"},{"instrument_id":"ANT-USDT-SWAP","quantity":"-5","pair_id":"p"}]`,
	})
	require.NoError(t, err)
	require.True(t, accepted)
	return env
}

func (e *pairEnv) write(fn func(*store.Tx) error) {
	e.t.Helper()
	require.NoError(e.t, e.store.Transaction(context.Background(), fn))
}

func (e *pairEnv) exec(statement string, args ...any) {
	e.t.Helper()
	require.NoError(e.t, e.store.DBForTest().Exec(statement, args...).Error)
}

func (e *pairEnv) member(accountID string, create bool) {
	e.t.Helper()
	e.write(func(tx *store.Tx) error {
		if create {
			if err := tx.CreateTradingAccount(store.TradingAccountRecord{SpaceID: "space-1", TradingAccountID: accountID, Name: accountID, Exchange: "binance",
				Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true}); err != nil {
				return err
			}
		}
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: accountID, Enabled: true, Priority: 1})
	})
	e.exec(`INSERT OR IGNORE INTO t_paper_asset_balances (c_space_id, c_trading_account_id, c_asset, c_total) VALUES ('space-1', ?, 'USDT', '10000')`, accountID)
}

func daysAgo(days int) time.Time { return time.Now().Add(-time.Duration(days) * 24 * time.Hour) }

func (e *pairEnv) fill(accountID, base, side, quantity, price string, at time.Time) {
	e.t.Helper()
	e.seq++
	id := fmt.Sprintf("o%d", e.seq)
	e.write(func(tx *store.Tx) error {
		if err := tx.CreateOrder(store.OrderRecord{SpaceID: "space-1", TradingAccountID: accountID, OrderID: id, ClientOrderID: id, Exchange: "binance", MarketType: "swap",
			ExchangeSymbol: base + "USDT", InstrumentID: base + "-USDT-SWAP", OrderType: "MARKET", Side: side, PositionSide: "NET", Quantity: quantity, ReferencePrice: price,
			OwnerType: "OPERATOR", OwnerID: id, LogicalAccountID: "logical-1", State: "OPEN", Version: 1}); err != nil {
			return err
		}
		_, err := tx.InsertFill(store.FillRecord{SpaceID: "space-1", TradingAccountID: accountID, FillID: id, ExchangeTradeID: id, OrderID: id, Exchange: "binance", MarketType: "swap",
			InstrumentID: base + "-USDT-SWAP", ExchangeSymbol: base + "USDT", Side: side, PositionSide: "NET", Price: price, Quantity: quantity, Fee: "1", FeeAsset: "USDT",
			SettlementAsset: "USDT", TradedAt: at.UnixMilli()})
		return err
	})
}

func (e *pairEnv) position(accountID, base, quantity string) {
	e.t.Helper()
	e.write(func(tx *store.Tx) error {
		return tx.UpsertPosition(store.PositionRecord{SpaceID: "space-1", TradingAccountID: accountID, MarketType: "swap", InstrumentID: base + "-USDT-SWAP",
			ExchangeSymbol: base + "USDT", PositionSide: "NET", SignedQuantity: quantity, EntryPrice: "1", MarkPrice: "1", Leverage: "2", MarginMode: "CROSS", ExchangeUpdatedAt: 1})
	})
}

// settle 给一个账户在 from 到 to 天前每天记一次资金费。
func (e *pairEnv) settle(accountID string, from, to int) {
	e.t.Helper()
	for day := from; day >= to; day-- {
		for base, amount := range map[string]string{"ANUU": "-1", "ANT": "3"} {
			e.exec(`INSERT INTO t_paper_funding_fees (c_space_id, c_trading_account_id, c_exchange_symbol, c_settled_at, c_funding_rate, c_mark_price, c_quantity, c_amount, c_asset)
				VALUES ('space-1', ?, ?, ?, '0', '1', '1', ?, 'USDT')`, accountID, base+"USDT", daysAgo(day).Add(time.Hour).UnixMilli(), amount)
		}
	}
}

func (e *pairEnv) pair() *tradepb.Pair {
	e.t.Helper()
	rsp, err := e.server.ListPairs(spacecontext.WithSpaceID(context.Background(), "space-1"), &tradepb.ListPairsReq{LogicalAccountId: "logical-1"})
	require.NoError(e.t, err)
	require.Equal(e.t, tradepb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Len(e.t, rsp.GetPairs(), 1)
	return rsp.GetPairs()[0]
}

// 从库里走完整条路。成交清理后两条腿留下的最早一笔不同：资金费要用同一个起点，不能只算到一条腿的；
// 一条腿一笔都不剩时不给数，并说明原因。模拟盘的资金费是本地记录，不受 90 天限制。
func TestListPairsAfterFillsCleaned(t *testing.T) {
	env := newPairEnv(t)
	env.fill("account-a", "ANUU", "BUY", "9", "40", daysAgo(100))
	env.fill("account-a", "ANT", "SELL", "5", "160", daysAgo(100))
	env.fill("account-a", "ANUU", "BUY", "1", "40", daysAgo(10))
	env.fill("account-a", "ANT", "SELL", "1", "160", daysAgo(6))
	env.fill("account-a", "ANT", "BUY", "1", "170", daysAgo(5))
	env.position("account-a", "ANUU", "10")
	env.position("account-a", "ANT", "-5")
	env.settle("account-a", 100, 1)

	whole := env.pair()
	require.Equal(t, tradepb.PairState_PAIR_STATE_NORMAL, whole.GetState())
	require.Equal(t, []string{"2", "200", "-10", "5", "185", ""}, []string{whole.GetActualRatio(), whole.GetFunding(), whole.GetSpread(), whole.GetFee(), whole.GetNet(), whole.GetNote()})

	env.exec("DELETE FROM t_order_fills WHERE c_traded_at < ?", daysAgo(50).UnixMilli())
	partly := env.pair()
	require.Equal(t, "20", partly.GetFunding(), "10 天里两条腿每天净收 2，不能从各自的第一笔算起")
	require.Nil(t, partly.Spread)
	require.Nil(t, partly.Net)
	require.Contains(t, partly.GetNote(), "只含起算时间之后的")

	env.exec("DELETE FROM t_order_fills WHERE c_instrument_id = 'ANUU-USDT-SWAP'")
	oneLeg := env.pair()
	require.Nil(t, oneLeg.Funding, "只剩一条腿的成交，给出来就是单边的资金费")
	require.Contains(t, oneLeg.GetNote(), "ANUU-USDT-SWAP 有持仓但没有成交明细")

	env.exec("DELETE FROM t_order_fills")
	none := env.pair()
	require.Zero(t, none.GetSince())
	require.Contains(t, none.GetNote(), "ANT-USDT-SWAP 有持仓但没有成交明细")
}

// 组合换过执行账户：原来那个账户收付的资金费也算；没有启用的成员时照样能看已平仓的配对。
func TestListPairsAcrossAccounts(t *testing.T) {
	env := newPairEnv(t)
	env.fill("account-a", "ANUU", "BUY", "10", "40", daysAgo(10))
	env.fill("account-a", "ANT", "SELL", "5", "160", daysAgo(10))
	env.settle("account-a", 10, 6)
	env.fill("account-a", "ANUU", "SELL", "10", "40", daysAgo(5))
	env.fill("account-a", "ANT", "BUY", "5", "160", daysAgo(5))
	env.exec("DELETE FROM t_logical_account_members")
	closed := env.pair()
	require.Equal(t, tradepb.PairState_PAIR_STATE_CLOSED, closed.GetState())
	require.Equal(t, "10", closed.GetFunding())

	env.member("account-b", true)
	env.fill("account-b", "ANUU", "BUY", "10", "40", daysAgo(4))
	env.fill("account-b", "ANT", "SELL", "5", "160", daysAgo(4))
	env.position("account-b", "ANUU", "10")
	env.position("account-b", "ANT", "-5")
	env.settle("account-b", 4, 1)
	moved := env.pair()
	require.Equal(t, []string{"18", "0", "6", "12"}, []string{moved.GetFunding(), moved.GetSpread(), moved.GetFee(), moved.GetNet()})

	env.settle("account-a", 3, 1)
	require.Equal(t, "18", env.pair().GetFunding(), "离开组合之后的资金费是别处的，不能算进来")
	env.settle("account-b", 9, 6)
	require.Equal(t, "18", env.pair().GetFunding(), "加入组合之前的资金费是别处的，不能算进来")
	env.exec("DELETE FROM t_order_fills WHERE c_trading_account_id = 'account-b'")
	cleaned := env.pair()
	require.Nil(t, cleaned.Funding, "现在的成员一笔成交都不剩，不知道它从什么时候开始持有")
	require.Contains(t, cleaned.GetNote(), "分不清各自从什么时候算起")
}

// incomeAdapter 模拟交易所资金流水：每次返回窗口内最新的一页，days 是哪几天前有资金费；endless 时永远翻不完。
type incomeAdapter struct {
	ledgerAdapter
	days    []int
	endless bool
}

func (a *incomeAdapter) ListLedger(_ context.Context, query exchange.LedgerQuery) (exchange.LedgerPage, error) {
	for _, day := range a.days {
		if at := daysAgo(day); at.Before(query.End) && !at.Before(query.Start) {
			return exchange.LedgerPage{HasMore: a.endless || day != a.days[len(a.days)-1], Entries: []exchange.LedgerEntry{{
				ID: fmt.Sprint(day), Time: at, Type: exchange.LedgerFundingFee, Asset: "USDT", Amount: shared.MustDecimal("1"), ExchangeSymbol: "ANTUSDT"}}}, nil
		}
	}
	return exchange.LedgerPage{}, nil
}

// 实盘资金费翻交易所流水：没翻完、或早于 90 天的那一段记进 from，由每一对按自己的起点判断；会话不在时写明原因。
func TestPairFundingFromExchange(t *testing.T) {
	env := newPairEnv(t)
	env.exec("UPDATE t_trading_accounts SET c_execution_mode = 'LIVE', c_live_environment = 'PRODUCTION', c_credential_secret_id = 'secret'")
	fetch := func(source adapterMap, day int) accountFunding {
		env.server.Adapters = source
		record := pairFill("ANT-USDT-SWAP", "SELL", "5", "160", "0", "USDT", daysAgo(day).UnixMilli())
		record.TradingAccountID = "account-a"
		funding, err := env.server.pairFunding(context.Background(), env.store.ReadOnly(), "space-1", "logical-1", []store.FillRecord{record})
		require.NoError(t, err)
		require.Len(t, funding, 1)
		return funding["account-a"]
	}
	income := func(endless bool, days ...int) adapterMap {
		return adapterMap{"account-a": &incomeAdapter{ledgerAdapter: ledgerAdapter{supported: true}, days: days, endless: endless}}
	}
	complete := fetch(income(false, 1, 2, 3), 10)
	require.Empty(t, complete.note)
	require.Len(t, complete.entries, 3)
	require.WithinDuration(t, daysAgo(10), complete.from, time.Minute)

	partial := fetch(income(true, 1, 2, 3, 4, 5, 6, 7), 10)
	require.Empty(t, partial.note)
	require.WithinDuration(t, daysAgo(fundingMaxPages), partial.from, time.Minute, "只有这之后的取全了")

	require.WithinDuration(t, daysAgo(90), fetch(income(false, 1), 120).from, time.Minute)
	require.Contains(t, fetch(adapterMap{}, 10).note, "没有取到")
}

// 资金费只看成交过这一对的账户；成交不完整时按整对判断，只有一个永续账户才算得出来。
func TestPairFundingByAccount(t *testing.T) {
	entry := func(symbol string, at int64) exchange.LedgerEntry {
		return exchange.LedgerEntry{ExchangeSymbol: symbol, Amount: shared.MustDecimal("1"), Time: time.UnixMilli(at)}
	}
	fill := func(accountID, instrumentID, side, quantity string, at int64) store.FillRecord {
		record := pairFill(instrumentID, side, quantity, "1", "0", "USDT", at)
		record.TradingAccountID = accountID
		return record
	}
	run := func(long, short targetapp.PairLegView, funding map[string]accountFunding, records ...store.FillRecord) *tradepb.Pair {
		t.Helper()
		fills := map[string][]store.FillRecord{}
		for _, record := range records {
			fills[record.InstrumentID] = append(fills[record.InstrumentID], record)
		}
		pair := &tradepb.Pair{}
		require.NoError(t, pairPerformance(pair, targetapp.PairView{Long: long, Short: short}, fills, funding, "USDT", false))
		return pair
	}
	leg := func(instrumentID, position string, holders ...string) targetapp.PairLegView {
		view := pairLegView(instrumentID, position, "1")
		view.Holders = holders
		return view
	}
	const btc, eth, spot = "BTC-USDT-SWAP", "ETH-USDT-SWAP", "BTC-USDT-SPOT"
	from := time.UnixMilli(1000)

	// 已在旧账户上平仓：新成员取不到流水、在别处收过同一个合约的资金费，都不影响它。
	closed := []store.FillRecord{fill("old", btc, "BUY", "1", 1000), fill("old", eth, "SELL", "1", 1000), fill("old", btc, "SELL", "1", 3000), fill("old", eth, "BUY", "1", 3000)}
	funding := map[string]accountFunding{
		"old": {from: from, entries: []exchange.LedgerEntry{entry("BTCUSDT", 2000)}},
		"new": {from: from, note: "账户 new 的资金费没有取到", entries: []exchange.LedgerEntry{entry("BTCUSDT", 2000)}},
	}
	pair := run(leg(btc, "0"), leg(eth, "0"), funding, closed...)
	require.Equal(t, "1", pair.GetFunding())
	require.Empty(t, pair.GetNote())
	// 换到新账户重新建仓：各算各的起点，新账户的流水只要盖住自己的起点就够。
	funding["new"] = accountFunding{from: time.UnixMilli(3500), entries: []exchange.LedgerEntry{entry("BTCUSDT", 3600), entry("BTCUSDT", 5000)}}
	pair = run(leg(btc, "1", "new"), leg(eth, "-1", "new"), funding, append(closed, fill("new", btc, "BUY", "1", 4000), fill("new", eth, "SELL", "1", 4000))...)
	require.Equal(t, "2", pair.GetFunding())
	require.Empty(t, pair.GetNote())

	// 现货、永续分在两个账户，永续较早的成交已清理：只有一个永续账户，从这一对的起点算，不能从它留下的第一笔算。
	funding = map[string]accountFunding{"swap": {from: from, entries: []exchange.LedgerEntry{entry("BTCUSDT", 2000), entry("BTCUSDT", 7000)}}}
	pair = run(leg(spot, "9", "spot"), leg(btc, "-9", "swap"), funding, fill("spot", spot, "BUY", "9", 1000), fill("swap", btc, "SELL", "1", 6000))
	require.Equal(t, "2", pair.GetFunding())

	// 两个永续账户各拿一条腿，成交清理后留下的第一笔不同：给出来会有一段只含一条腿的。
	funding = map[string]accountFunding{"a": {from: from}, "b": {from: from}}
	pair = run(leg(btc, "9", "a"), leg(eth, "-9", "b"), funding, fill("a", btc, "BUY", "1", 1000), fill("b", eth, "SELL", "1", 6000))
	require.Nil(t, pair.Funding)
	require.Contains(t, pair.GetNote(), "用过多个执行账户")
}
