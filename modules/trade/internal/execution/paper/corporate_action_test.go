package paper

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/ashare"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/hkex"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/stretchr/testify/require"
)

type fakeCorporateActionMarket struct {
	execution.PublicMarketData
	snapshots    map[string]execution.CorporateActionSnapshot
	snapErr      map[string]error
	prevCloses   map[string]execution.PrevDailyClose
	prevCloseErr map[string]error
	snapCalls    int
	prevCalls    int
	callOrder    []string
}

func (m *fakeCorporateActionMarket) GetCorporateActionSnapshot(_ context.Context, key exchange.SymbolKey) (execution.CorporateActionSnapshot, error) {
	m.snapCalls++
	m.callOrder = append(m.callOrder, "snap:"+key.Symbol)
	if err := m.snapErr[key.Symbol]; err != nil {
		return execution.CorporateActionSnapshot{}, err
	}
	snap, ok := m.snapshots[key.Symbol]
	if !ok {
		return execution.CorporateActionSnapshot{}, errors.New("no snapshot")
	}
	return snap, nil
}

func (m *fakeCorporateActionMarket) GetPrevTradingDayClose(_ context.Context, instrumentID string, _ string) (execution.PrevDailyClose, error) {
	m.prevCalls++
	m.callOrder = append(m.callOrder, "prev:"+instrumentID)
	if err := m.prevCloseErr[instrumentID]; err != nil {
		return execution.PrevDailyClose{}, err
	}
	p, ok := m.prevCloses[instrumentID]
	if !ok {
		return execution.PrevDailyClose{}, errors.New("no prev close")
	}
	return p, nil
}

func seedASharePaperAccount(t *testing.T, holdings map[string]struct {
	qty   string
	price string
	at    time.Time
}) (*store.Store, store.TradingAccountRecord) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, addASharePaperAccount(t, db, "paper-cn-1", holdings)
}

// addASharePaperAccount 在 stockcn 空间建一个 A 股模拟账户，并按 holdings 用一笔买入成交建好每只股票的持仓。
func addASharePaperAccount(t *testing.T, db *store.Store, accountID string, holdings map[string]struct {
	qty   string
	price string
	at    time.Time
}) store.TradingAccountRecord {
	t.Helper()
	account := store.TradingAccountRecord{
		SpaceID: "stockcn", TradingAccountID: accountID, Name: "A 股模拟盘 " + accountID, Exchange: "ashare",
		Markets: []string{"equity"}, ExecutionMode: "PAPER", Environment: "PRODUCTION",
		SettlementAsset: "CNY", Status: "ENABLED",
		PaperConfig: &store.PaperAccountConfigRecord{
			SpaceID: "stockcn", TradingAccountID: accountID,
			InitialBalance: "10000000", MakerFeeRate: "0.00025", TakerFeeRate: "0.00025", SlippageBPS: "0",
		},
	}
	require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(account); err != nil {
			return err
		}
		for symbol, hold := range holdings {
			if err := tx.UpsertInstrument(store.InstrumentRecord{
				Exchange: "ashare", Environment: "PRODUCTION", MarketType: "equity",
				ExchangeSymbol: symbol, InstrumentID: symbol, BaseAsset: symbol,
				QuoteAsset: "CNY", SettlementAsset: "CNY",
				ExchangeQuantityStep: "100", MinExchangeQuantity: "100", PriceTick: "0.01", Status: "TRADING",
			}); err != nil {
				return err
			}
			id := accountID + "-" + symbol
			orderID := "ord-" + id
			limitPrice := hold.price
			if err := tx.CreateOrder(store.OrderRecord{
				SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
				OrderID: orderID, ClientOrderID: "cli-" + id, ExchangeOrderID: "ex-" + id,
				MarketType: "equity", InstrumentID: symbol, ExchangeSymbol: symbol,
				Side: "BUY", OrderType: "LIMIT", TimeInForce: "IOC", LimitPrice: &limitPrice,
				Quantity: hold.qty, ReferencePrice: hold.price, State: "FILLED",
				OwnerType: "EXTERNAL", OwnerID: "t1", CreatedAt: hold.at, UpdatedAt: hold.at,
			}); err != nil {
				return err
			}
			if _, err := tx.InsertFill(store.FillRecord{
				SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
				FillID: "fill-" + id, OrderID: orderID, ExchangeOrderID: "ex-" + id,
				ExchangeTradeID: "tr-" + id, MarketType: "equity", InstrumentID: symbol,
				ExchangeSymbol: symbol, Side: "BUY", Quantity: hold.qty, Price: hold.price,
				Fee: "0", FeeAsset: "CNY", RealizedPnL: "0", SettlementAsset: "CNY",
				TradedAt: hold.at.UnixMilli(),
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return account
}

func appendEquityFill(t *testing.T, db *store.Store, account store.TradingAccountRecord, id, symbol, side, qty, price string, at time.Time) {
	t.Helper()
	require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
		limitPrice := price
		if err := tx.CreateOrder(store.OrderRecord{
			SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
			OrderID: "ord-" + id, ClientOrderID: "cli-" + id, ExchangeOrderID: "ex-" + id,
			MarketType: "equity", InstrumentID: symbol, ExchangeSymbol: symbol,
			Side: side, OrderType: "LIMIT", TimeInForce: "IOC", LimitPrice: &limitPrice,
			Quantity: qty, ReferencePrice: price, State: "FILLED",
			OwnerType: "EXTERNAL", OwnerID: id, CreatedAt: at, UpdatedAt: at,
		}); err != nil {
			return err
		}
		_, err := tx.InsertFill(store.FillRecord{
			SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
			FillID: "fill-" + id, OrderID: "ord-" + id, ExchangeOrderID: "ex-" + id,
			ExchangeTradeID: "tr-" + id, MarketType: "equity", InstrumentID: symbol,
			ExchangeSymbol: symbol, Side: side, Quantity: qty, Price: price,
			Fee: "0", FeeAsset: "CNY", RealizedPnL: "0", SettlementAsset: "CNY",
			TradedAt: at.UnixMilli(),
		})
		return err
	}))
}

// 覆盖任务 5.2 & 5.3 核心场景：现金分红、送转、无除权（<= 0.005）、两阶段热缓存读取顺序、市值连续、总成本不变、重启幂等与流水。
func TestPaperCorporateActionsDividendSplitNoOpIdempotencyAndLedger(t *testing.T) {
	buyAt := beijingTime("2026-12-01 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"002653.XSHE": {qty: "1000", price: "50", at: buyAt},  // 现金分红：60.26 -> 59.73 => 1008
		"301688.XSHE": {qty: "500", price: "40", at: buyAt},   // 10送转10：40.00 -> 20.00 => 1000
		"600380.XSHG": {qty: "1000", price: "9.8", at: buyAt}, // 无除权（差 0.005 边界内）
	})

	now := beijingTime("2026-12-02 09:18:00")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"002653.XSHE": {PrevClose: shared.MustDecimal("59.73"), QuoteTime: beijingTime("2026-12-02 09:15:03")},
			"301688.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:15:03")},
			"600380.XSHG": {PrevClose: shared.MustDecimal("9.80"), QuoteTime: beijingTime("2026-12-02 09:15:03")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"002653.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("60.26")},
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
			"600380.XSHG": {TradeDate: "2026-12-01", Price: shared.MustDecimal("9.805")},
		},
	}

	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 2, adjusted)
	// 验证两阶段执行：所有候选标的的快照先读完（命中 2 秒预取热缓存），再发任何一次新浪 P0 请求。
	require.Equal(t, []string{
		"snap:002653.XSHE", "snap:301688.XSHE", "snap:600380.XSHG",
		"prev:002653.XSHE", "prev:301688.XSHE", "prev:600380.XSHG",
	}, market.callOrder)

	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1008", bal.Totals["002653.XSHE"].String())
	require.Equal(t, "1000", bal.Totals["301688.XSHE"].String())
	require.Equal(t, "1000", bal.Totals["600380.XSHG"].String())

	beforeMV := shared.MustDecimal("1000").Mul(shared.MustDecimal("60.26"))
	afterMV := bal.Totals["002653.XSHE"].Mul(shared.MustDecimal("59.73"))
	require.True(t, beforeMV.Sub(afterMV).Abs().Cmp(shared.MustDecimal("59.73")) < 0, "分红调整后市值差必须小于 1 股价值")

	sumDiv, found, err := db.GetInstrumentSummary(context.Background(), account.SpaceID, account.TradingAccountID, exchange.NewSymbolKey(exchange.MarketTypeEquity, "002653.XSHE"))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "1008", sumDiv.Quantity.String())
	require.Equal(t, "50000", sumDiv.Cost.String(), "总成本必须保持不变")

	sumSplit, found, err := db.GetInstrumentSummary(context.Background(), account.SpaceID, account.TradingAccountID, exchange.NewSymbolKey(exchange.MarketTypeEquity, "301688.XSHE"))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "1000", sumSplit.Quantity.String())
	require.Equal(t, "20000", sumSplit.Cost.String(), "送转后总成本不变，均价自动减半")
	require.Equal(t, "20", sumSplit.AverageCost().String())

	// 同实例第二轮不再发请求。
	prevSnapCalls := market.snapCalls
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	require.Equal(t, prevSnapCalls, market.snapCalls)

	// 模拟重启（新建 Adapter）：t_paper_corporate_actions 主键防重复。
	restarted := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return beijingTime("2026-12-02 09:22:00") }}
	adjusted, err = restarted.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	balAfterRestart, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1008", balAfterRestart.Totals["002653.XSHE"].String())

	// 资金流水可见：Type=OTHER、ExchangeType=CORPORATE_ACTION；swap 查询不包含；翻页截断正确。
	page, err := restarted.ListLedger(context.Background(), exchange.LedgerQuery{
		Market: exchange.MarketTypeEquity,
		Start:  beijingTime("2026-12-01 00:00:00"),
		End:    beijingTime("2026-12-02 23:59:59"),
		Limit:  10,
	})
	require.NoError(t, err)
	require.False(t, page.HasMore)
	require.Len(t, page.Entries, 2)
	byAsset := map[string]exchange.LedgerEntry{}
	for _, entry := range page.Entries {
		require.Equal(t, exchange.LedgerOther, entry.Type)
		require.Equal(t, "CORPORATE_ACTION", entry.ExchangeType)
		require.Equal(t, exchange.MarketTypeEquity, entry.Market)
		require.Contains(t, entry.Info, "除权除息调整")
		byAsset[entry.Asset] = entry
	}
	require.Equal(t, "8", byAsset["002653.XSHE"].Amount.String())
	require.Equal(t, "500", byAsset["301688.XSHE"].Amount.String())

	truncatedPage, err := restarted.ListLedger(context.Background(), exchange.LedgerQuery{
		Market: exchange.MarketTypeUnspecified,
		Start:  beijingTime("2026-12-01 00:00:00"),
		End:    beijingTime("2026-12-02 23:59:59"),
		Limit:  1,
	})
	require.NoError(t, err)
	require.True(t, truncatedPage.HasMore)
	require.Len(t, truncatedPage.Entries, 1)

	swapPage, err := restarted.ListLedger(context.Background(), exchange.LedgerQuery{
		Market: exchange.MarketTypeSwap,
		Start:  beijingTime("2026-12-01 00:00:00"),
		End:    beijingTime("2026-12-02 23:59:59"),
		Limit:  10,
	})
	require.NoError(t, err)
	require.Empty(t, swapPage.Entries)
}

// 回归 Major #1：
// 1) 停牌期间除权：停牌日即使腾讯快照日期已翻到今天，也必须跳过（不记 pending、不告警、不调整），复牌当日再一次性调整；
// 2) 除权次日新浪日线接口滞后（仍返回除权前旧日线）：P0 交易日早于上次已调日期，严禁跨日重复倍增持仓。
func TestPaperCorporateActionsHaltedExDivAndLaggedSinaNeverDoubleAdjust(t *testing.T) {
	buyAt := beijingTime("2026-12-01 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"002129.XSHE": {qty: "1000", price: "20", at: buyAt}, // 12-02 除权日停牌、12-03 复牌
		"301688.XSHE": {qty: "500", price: "40", at: buyAt},  // 12-02 正常除权调整，12-03 新浪日线滞后仍返回 12-01
	})

	now := beijingTime("2026-12-02 09:20:00")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			// 停牌股在 12-02 腾讯字段 30 也翻到 12-02，且 Halted=true。
			"002129.XSHE": {PrevClose: shared.MustDecimal("10.00"), QuoteTime: beijingTime("2026-12-02 09:15:00"), Halted: true},
			"301688.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:15:00"), Halted: false},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"002129.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("20.00")},
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
		},
	}

	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted, "停牌日仅调整未停牌的 301688，停牌股 002129 跳过")
	require.Empty(t, adapter.corporateActions.pending, "停牌股跳过不记 pending 也不触发收盘告警")

	// 12-02 收盘后不告警。
	now = beijingTime("2026-12-02 15:01:00")
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	require.False(t, adapter.corporateActions.closeAlerted)

	// 次日 12-03：002129 复牌（Halted=false），基准大盘股 601398 已更新到 12-02 证实新浪日线未整体滞后，
	// 因此完成 002129 一次性调整 1000 -> 2000；
	// 301688 若新浪日线滞后仍返回 2026-12-01（< 上次已调日期 2026-12-02），严禁再次翻倍！
	now = beijingTime("2026-12-03 09:20:00")
	market.snapshots["002129.XSHE"] = execution.CorporateActionSnapshot{PrevClose: shared.MustDecimal("10.00"), QuoteTime: beijingTime("2026-12-03 09:15:00"), Halted: false}
	market.snapshots["301688.XSHE"] = execution.CorporateActionSnapshot{PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-03 09:15:00"), Halted: false}
	market.prevCloses["601398.XSHG"] = execution.PrevDailyClose{TradeDate: "2026-12-02", Price: shared.MustDecimal("6.10")}
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted, "12-03 仅一次性调整复牌的 002129，滞后的 301688 绝不重复翻倍")

	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "2000", bal.Totals["002129.XSHE"].String(), "停牌复牌当天精确调整一次")
	require.Equal(t, "1000", bal.Totals["301688.XSHE"].String(), "新浪滞后绝不从 1000 翻倍成 2000")

	// 直接调存储层验证数据库级兜底保护：PrevCloseDate < lastTradeDate 必须返回 applied=false。
	_, applied, err := db.ApplyPaperCorporateAction(context.Background(), store.PaperCorporateActionApply{
		SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
		InstrumentID: "301688.XSHE", TradeDate: "2026-12-03", PrevCloseDate: "2026-12-01",
		PrevClose: shared.MustDecimal("40.00"), ExRefPrice: shared.MustDecimal("20.00"),
		AdjustedAt: now,
	})
	require.NoError(t, err)
	require.False(t, applied)
}

// 回归 Major #2：盘中兜底调整时精确还原开盘前过夜持仓（currentTotal - todayBought + todaySold）：
// - 开盘部分卖出旧仓位后再兜底 -> 按完整过夜持仓发全额红股；
// - 开盘清仓旧仓位后再兜底 -> 余额为 0 仍能发全额红股并同步标的汇总；
// - 先卖后买再兜底 -> 按真实过夜持仓计算，不丢红利；
// - 纯当日除权后新买 -> 不调整。
func TestPaperCorporateActionsIntradayFallbackReconstructsOpeningHoldingsAcrossBuysAndSells(t *testing.T) {
	prevDay := beijingTime("2026-12-01 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"301688.XSHE": {qty: "1000", price: "40", at: prevDay},                             // 09:31 卖 600（剩 400）-> 10送10 应得 +1000 -> 1400
		"601091.XSHG": {qty: "1000", price: "40", at: prevDay},                             // 09:31 清仓 1000（剩 0）-> 10送10 应得 +1000 -> 1000
		"300723.XSHE": {qty: "1000", price: "40", at: prevDay},                             // 09:31 卖 600 + 09:32 买 600（剩 1000）-> 过夜 1000 -> +1000 -> 2000
		"002653.XSHE": {qty: "1000", price: "60", at: prevDay},                             // 09:32 加买 500（剩 1500）-> 仅过夜 1000 调 +8 -> 1508
		"301080.XSHE": {qty: "500", price: "78.7", at: beijingTime("2026-12-02 09:31:00")}, // 纯当日除权后新买 -> 不调
	})
	appendEquityFill(t, db, account, "sell-partial", "301688.XSHE", "SELL", "600", "20", beijingTime("2026-12-02 09:31:00"))
	appendEquityFill(t, db, account, "sell-all", "601091.XSHG", "SELL", "1000", "20", beijingTime("2026-12-02 09:31:00"))
	appendEquityFill(t, db, account, "sell-churn", "300723.XSHE", "SELL", "600", "20", beijingTime("2026-12-02 09:31:00"))
	appendEquityFill(t, db, account, "buy-churn", "300723.XSHE", "BUY", "600", "20.1", beijingTime("2026-12-02 09:32:00"))
	appendEquityFill(t, db, account, "buy-add", "002653.XSHE", "BUY", "500", "59.5", beijingTime("2026-12-02 09:32:00"))

	now := beijingTime("2026-12-02 09:35:00")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"301688.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:34:00")},
			"601091.XSHG": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:34:00")},
			"300723.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:34:00")},
			"002653.XSHE": {PrevClose: shared.MustDecimal("59.73"), QuoteTime: beijingTime("2026-12-02 09:34:00")},
			"301080.XSHE": {PrevClose: shared.MustDecimal("78.70"), QuoteTime: beijingTime("2026-12-02 09:34:00")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
			"601091.XSHG": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
			"300723.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
			"002653.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("60.26")},
			"301080.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("79.00")},
		},
	}

	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 4, adjusted)

	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1400", bal.Totals["301688.XSHE"].String(), "部分卖出后补发完整 1000 股红股")
	require.Equal(t, "1000", bal.Totals["601091.XSHG"].String(), "清仓后仍补发完整 1000 股红股")
	require.Equal(t, "2000", bal.Totals["300723.XSHE"].String(), "先卖后买仍按真实过夜 1000 股补发 +1000")
	require.Equal(t, "1508", bal.Totals["002653.XSHE"].String(), "加买不重复计入，仅过夜 1000 股增 8 股")
	require.Equal(t, "500", bal.Totals["301080.XSHE"].String(), "纯当日新买持仓不调整")

	// 清仓后再补发红股，标的汇总表数量也必须与余额同步（总成本维持 0）。
	sumCleared, found, err := db.GetInstrumentSummary(context.Background(), account.SpaceID, account.TradingAccountID, exchange.NewSymbolKey(exchange.MarketTypeEquity, "601091.XSHG"))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "1000", sumCleared.Quantity.String())
	require.Equal(t, "0", sumCleared.Cost.String())
}

// 回归 Medium #2：反向缩股（delta < 0）严守 afterTotal >= reserved（活跃卖单冻结量），绝不产生负余额；无冻结时同步缩减余额与汇总。
func TestPaperCorporateActionsReverseSplitGuardsActiveSellReservation(t *testing.T) {
	buyAt := beijingTime("2026-12-01 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"600519.XSHG": {qty: "1000", price: "10", at: buyAt},
	})
	// 挂一笔冻结 600 股的活跃卖单。
	require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
		limitPrice := "20"
		return tx.CreateOrder(store.OrderRecord{
			SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
			OrderID: "ord-open-sell", ClientOrderID: "cli-open-sell", ExchangeOrderID: "ex-open-sell",
			MarketType: "equity", InstrumentID: "600519.XSHG", ExchangeSymbol: "600519.XSHG",
			Side: "SELL", OrderType: "LIMIT", TimeInForce: "GTC", LimitPrice: &limitPrice,
			Quantity: "600", ReferencePrice: "20", State: "OPEN",
			ReservedAsset: "600519.XSHG", ReservedQuantity: "600", RemainingReservedQuantity: "600",
			OwnerType: "EXTERNAL", OwnerID: "open-sell",
		})
	}))

	// 2 合 1 缩股（P0=10 -> P1=20，afterTotal=500 < reserved=600）：必须拒绝并返回 ErrPaperCorporateActionReserved。
	_, applied, err := db.ApplyPaperCorporateAction(context.Background(), store.PaperCorporateActionApply{
		SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
		InstrumentID: "600519.XSHG", TradeDate: "2026-12-02", PrevCloseDate: "2026-12-01",
		PrevClose: shared.MustDecimal("10.00"), ExRefPrice: shared.MustDecimal("20.00"),
		AdjustedAt: beijingTime("2026-12-02 09:35:00"),
	})
	require.ErrorIs(t, err, tradingaccount.ErrPaperCorporateActionReserved)
	require.False(t, applied)

	// 取消冻结卖单后（reserved=0），允许缩股至 500，且总成本不变（均价翻倍）。
	require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
		order, getErr := tx.GetOrder("stockcn", "ord-open-sell")
		if getErr != nil {
			return getErr
		}
		return tx.CancelPaperOrder(order, order.Version, "", "test cancel")
	}))
	rec, applied, err := db.ApplyPaperCorporateAction(context.Background(), store.PaperCorporateActionApply{
		SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
		InstrumentID: "600519.XSHG", TradeDate: "2026-12-02", PrevCloseDate: "2026-12-01",
		PrevClose: shared.MustDecimal("10.00"), ExRefPrice: shared.MustDecimal("20.00"),
		AdjustedAt: beijingTime("2026-12-02 09:36:00"),
	})
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "500", rec.AfterQuantity)

	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "500", bal.Totals["600519.XSHG"].String())
	sum, found, err := db.GetInstrumentSummary(context.Background(), account.SpaceID, account.TradingAccountID, exchange.NewSymbolKey(exchange.MarketTypeEquity, "600519.XSHG"))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "500", sum.Quantity.String())
	require.Equal(t, "10000", sum.Cost.String())
}

// 覆盖任务 5.2 场景：快照还是上一日 -> 跳过并下一轮重试；P0 不可用 -> 重试并在收盘后告警一次后停调。
func TestPaperCorporateActionsStaleSnapshotRetryAndCloseAlert(t *testing.T) {
	buyAt := beijingTime("2026-12-01 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"002653.XSHE": {qty: "1000", price: "60", at: buyAt},
		"301080.XSHE": {qty: "1000", price: "79", at: buyAt},
	})

	now := beijingTime("2026-12-02 09:15:30")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"002653.XSHE": {PrevClose: shared.MustDecimal("60.26"), QuoteTime: beijingTime("2026-12-01 15:00:00")},
			"301080.XSHE": {PrevClose: shared.MustDecimal("79.00"), QuoteTime: beijingTime("2026-12-01 15:00:00")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"002653.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("60.26")},
		},
		prevCloseErr: map[string]error{
			"301080.XSHE": stockquote.ErrTimeout,
		},
	}

	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	require.Equal(t, 0, market.prevCalls, "快照未切到今天时不应发 P0 请求")
	require.Len(t, adapter.corporateActions.pending, 2)

	now = beijingTime("2026-12-02 09:16:00")
	market.snapshots["002653.XSHE"] = execution.CorporateActionSnapshot{PrevClose: shared.MustDecimal("59.73"), QuoteTime: beijingTime("2026-12-02 09:15:05")}
	market.snapshots["301080.XSHE"] = execution.CorporateActionSnapshot{PrevClose: shared.MustDecimal("78.70"), QuoteTime: beijingTime("2026-12-02 09:15:05")}
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted)
	require.Contains(t, adapter.corporateActions.pending, "301080.XSHE")
	require.NotContains(t, adapter.corporateActions.pending, "002653.XSHE")

	delete(market.prevCloseErr, "301080.XSHE")
	market.prevCloses["301080.XSHE"] = execution.PrevDailyClose{TradeDate: "2026-12-01", Price: shared.MustDecimal("79.00")}
	now = beijingTime("2026-12-02 15:01:00")
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	require.True(t, adapter.corporateActions.closeAlerted)
	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1008", bal.Totals["002653.XSHE"].String())
	require.Equal(t, "1000", bal.Totals["301080.XSHE"].String(), "收盘后不再调整")
}

// 端到端链路测试（真实 stockfeed.Market + ashare + 录制腾讯快照与新浪日线）：
// 覆盖开盘后（09:35）取 P0 不拿到当天正在形成的日线，以及停牌多日后除权日复牌取停牌前最后一根收盘价。
func TestPaperCorporateActionsEndToEndWithRecordedFeedsPostOpenAndSuspendedResume(t *testing.T) {
	sinaRecorded, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "packages", "stockquote", "testdata", "sina_daily_sz002653.json"))
	require.NoError(t, err)
	tencentRecorded, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "packages", "stockquote", "testdata", "tencent_quote_exdiv.txt"))
	require.NoError(t, err)

	suspendedSnap := `v_sz000001="51~平安银行~000001~10.10~10.00~10.00~1000~500~500~10.09~10~0~0~0~0~0~0~0~0~10.10~10~0~0~0~0~0~0~0~0~~20261202093500~0.10~1.00~10.20~9.90~10.10/1000/10100~1000~101~0.1~5.0~~10.20~9.90~0.3~100~100~1.0~11.00~9.00~0.1~0~10.10~10.00~10.00";`
	tencentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tencentRecorded)
		_, _ = w.Write([]byte("\n" + suspendedSnap))
	}))
	defer tencentServer.Close()

	sinaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("symbol") {
		case "sz002653":
			_, _ = w.Write(sinaRecorded)
		case "sz000001":
			_, _ = w.Write([]byte(`[{"day":"2026-09-30","close":"12.100"},{"day":"2026-10-08","close":"12.500"},{"day":"2026-12-02","close":"10.100"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sinaServer.Close()

	tencentClient := stockquote.TencentClient{BaseURL: tencentServer.URL, HTTPClient: tencentServer.Client()}
	sinaClient := stockquote.SinaDailyClient{BaseURL: sinaServer.URL, HTTPClient: sinaServer.Client()}
	market := &stockfeed.Market{
		Exchange:       exchange.ExchangeAShare,
		Label:          "A 股",
		Quotes:         tencentClient.Snapshot,
		PrevDailyClose: sinaClient.PrevTradingDayClose,
	}
	marketAdapter := stockfeed.NewAdapter(market)
	require.NotNil(t, execution.CorporateActionsOf(marketAdapter), "A 股公共行情适配器必须声明支持除权除息检查")
	require.Nil(t, execution.CorporateActionsOf(stockfeed.NewAdapter(hkex.NewMarket(nil, nil))), "港股公共行情不声明除权除息能力")
	require.NotNil(t, execution.CorporateActionsOf(stockfeed.NewAdapter(ashare.NewMarket(nil, nil))), "ashare.NewMarket 默认挂载新浪日线")

	buyAt := beijingTime("2026-10-08 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"002653.XSHE": {qty: "1000", price: "60", at: buyAt},
		"000001.XSHE": {qty: "1000", price: "12.5", at: buyAt},
	})

	now := beijingTime("2026-12-02 09:35:00")
	adapter := &Adapter{Account: account, Store: db, MarketData: marketAdapter, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 2, adjusted)

	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1008", bal.Totals["002653.XSHE"].String(), "开盘后仍取 12-01 收盘 60.260，1000 -> 1008")
	require.Equal(t, "1250", bal.Totals["000001.XSHE"].String(), "停牌复牌取停牌前 12.500，1000 -> 1250")
}

// 非交易日、开盘前窗口之前（<09:15）均不发任何行情请求。
func TestPaperCorporateActionsSkipsNonTradingDayAndEarlyMorning(t *testing.T) {
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"002653.XSHE": {qty: "1000", price: "60", at: beijingTime("2026-10-09 10:00:00")},
	})
	market := &fakeCorporateActionMarket{}
	for _, ts := range []time.Time{
		beijingTime("2026-10-10 09:20:00"),
		beijingTime("2026-10-01 09:20:00"),
		beijingTime("2026-10-12 08:20:00"),
		beijingTime("2026-10-12 09:14:59"),
	} {
		adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return ts }}
		adjusted, err := adapter.AdjustCorporateActions(context.Background())
		require.NoError(t, err)
		require.Equal(t, 0, adjusted)
	}
	require.Zero(t, market.snapCalls)
	require.Zero(t, market.prevCalls)
}

// 回归对抗审查 M1：新浪日线整体滞后（缺少上一交易日 T-1，仅返回 T-2）时，
// 从未除权的正常持仓股绝不能因昨日正常涨跌被误判为除权或停牌复牌而错误增减股数；
// 而若大盘基准股已更新到 T-1，则单只停牌复牌股仍能正常完成调整。
func TestPaperCorporateActionsGlobalSinaLagNeverMisadjustsNormalStock(t *testing.T) {
	buyAt := beijingTime("2026-11-28 10:00:00")
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"600519.XSHG": {qty: "1000", price: "1500", at: buyAt}, // 正常股从未除权：11-30 收 1500，12-01 涨至 1530，12-02 无除权
	})

	now := beijingTime("2026-12-02 09:18:00")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"600519.XSHG": {PrevClose: shared.MustDecimal("1530.00"), QuoteTime: beijingTime("2026-12-02 09:15:00")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			// 新浪整体滞后：持仓股与基准股 601398 均停在 2026-11-30（早于上一交易日 2026-12-01）。
			"600519.XSHG": {TradeDate: "2026-11-30", Price: shared.MustDecimal("1500.00")},
			"601398.XSHG": {TradeDate: "2026-11-30", Price: shared.MustDecimal("6.00")},
		},
	}

	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted, "新浪整体滞后时绝不误调正常股")
	require.Contains(t, adapter.corporateActions.pending, "600519.XSHG")

	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1000", bal.Totals["600519.XSHG"].String())

	// 新浪补上 12-01 收盘 1530.00 后，下一轮确认无除权并清空 pending。
	now = beijingTime("2026-12-02 09:20:00")
	market.prevCloses["600519.XSHG"] = execution.PrevDailyClose{TradeDate: "2026-12-01", Price: shared.MustDecimal("1530.00")}
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	require.Empty(t, adapter.corporateActions.pending)
	bal, err = db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1000", bal.Totals["600519.XSHG"].String())

	// 反例对照：仅持有 1 只停牌复牌股，基准股 601398 已更新到 2026-12-01 -> 确认新浪未滞后，正常完成调整。
	db2, account2 := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"000001.XSHE": {qty: "1000", price: "12.5", at: beijingTime("2026-10-08 10:00:00")},
	})
	market2 := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"000001.XSHE": {PrevClose: shared.MustDecimal("10.00"), QuoteTime: beijingTime("2026-12-02 09:15:00")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"000001.XSHE": {TradeDate: "2026-10-08", Price: shared.MustDecimal("12.50")},
			"601398.XSHG": {TradeDate: "2026-12-01", Price: shared.MustDecimal("6.05")},
		},
	}
	adapter2 := &Adapter{Account: account2, Store: db2, MarketData: market2, Now: func() time.Time { return now }}
	adjusted, err = adapter2.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted)
	bal2, err := db2.GetPaperBalanceSnapshot(context.Background(), account2.SpaceID, account2.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1250", bal2.Totals["000001.XSHE"].String())
}

// 回归审查第 6 条：快照日期已是今天但时间早于 09:15（昨收价可能还没换成除权参考价）时不采信：
// 不调整、不记已检查、不请求新浪，记为等待；09:15 之后的快照到来时照常完成调整。
func TestPaperCorporateActionsIgnoresSnapshotBeforeAuctionStart(t *testing.T) {
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"301688.XSHE": {qty: "500", price: "40", at: beijingTime("2026-12-01 10:00:00")},
	})
	now := beijingTime("2026-12-02 09:16:00")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			// 时间已翻到今天，昨收价仍是除权前的 40.00。
			"301688.XSHE": {PrevClose: shared.MustDecimal("40.00"), QuoteTime: beijingTime("2026-12-02 09:10:00")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
		},
	}
	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, adjusted)
	require.Zero(t, market.prevCalls, "早于 09:15 的快照不进入取前收盘价阶段")
	require.Contains(t, adapter.corporateActions.pending, "301688.XSHE")
	require.NotContains(t, adapter.corporateActions.checked, "301688.XSHE", "不能记成当日已检查")

	now = beijingTime("2026-12-02 09:17:00")
	market.snapshots["301688.XSHE"] = execution.CorporateActionSnapshot{PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:15:05")}
	adjusted, err = adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted)
	require.Empty(t, adapter.corporateActions.pending)
	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1000", bal.Totals["301688.XSHE"].String())
}

// seedCorporateActionTarget 建 stockcn 空间的策略组合 logical-cn，把 accountIDs 都加为成员，
// 再按生产路径（AcceptLogicalAccountTargetWithHistoryLocked）写入一份当前目标与目标历史。
// refPrices 是换算参考价，形状与生产一致：按标的存参考价证据对象。
func seedCorporateActionTarget(t *testing.T, db *store.Store, accountIDs []string, targets []store.InstrumentQuantity, refPrices map[string]string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "stockcn", LogicalAccountID: "logical-cn", Name: "A 股组合",
			Environment: "PAPER", SettlementAsset: "CNY", PauseReason: "configure",
		}); err != nil {
			return err
		}
		for i, accountID := range accountIDs {
			if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
				SpaceID: "stockcn", LogicalAccountID: "logical-cn", TradingAccountID: accountID, Enabled: true, Priority: i + 1,
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	evidence := make(map[string]map[string]any, len(refPrices))
	for instrumentID, price := range refPrices {
		evidence[instrumentID] = map[string]any{
			"instrument_id": instrumentID, "trading_account_id": accountIDs[0], "exchange_symbol": instrumentID,
			"price": price, "updated_at": beijingTime("2026-12-01 15:00:00").UnixMilli(),
		}
	}
	pricesJSON, err := json.Marshal(evidence)
	require.NoError(t, err)
	quantitiesJSON, err := json.Marshal(targets)
	require.NoError(t, err)
	barEnd := beijingTime("2026-12-02 08:00:00").UnixMilli()
	// 接收时按真实时钟判断有效期，除权按假时钟（2026-12-02），有效期要同时晚于两者。
	validUntil := time.Now().Add(24 * time.Hour).UnixMilli()
	_, accepted, err := db.AcceptLogicalAccountTargetWithHistoryLocked(ctx, store.TargetHistoryRecord{
		SpaceID: "stockcn", TargetID: "target-1", LogicalAccountID: "logical-cn",
		InstanceID: "instance-1", SessionID: "session-1", SessionStartedAt: 1_000, StrategyID: "strategy-1",
		BarEndTime: barEnd, ValidUntil: validUntil, RequestHash: "hash-1", SignalTime: barEnd,
		WeightsJSON: "[]", Equity: "1000000", EquitySourceTime: barEnd,
		ReferencePricesJSON: string(pricesJSON), QuantityTargetsJSON: string(quantitiesJSON),
		RecordedAt: beijingTime("2026-12-02 08:05:00").UnixMilli(),
	})
	require.NoError(t, err)
	require.True(t, accepted)
}

// currentTargetQuantities 读回当前目标，按标的返回数量（保持标的记为 "hold"）。
func currentTargetQuantities(t *testing.T, db *store.Store) map[string]string {
	t.Helper()
	target, err := db.GetLogicalAccountTarget(context.Background(), "stockcn", "logical-cn")
	require.NoError(t, err)
	out := make(map[string]string, len(target.Targets))
	for _, item := range target.Targets {
		if item.Hold {
			out[item.InstrumentID] = "hold"
			continue
		}
		out[item.InstrumentID] = item.Quantity
	}
	return out
}

// historyReferenceAndQuantities 读回目标历史里各标的的参考价证据与数量。
func historyReferenceAndQuantities(t *testing.T, db *store.Store) (map[string]map[string]any, map[string]string) {
	t.Helper()
	history, err := db.GetAcceptedTargetHistory(context.Background(), "stockcn", "target-1")
	require.NoError(t, err)
	var prices map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(history.ReferencePricesJSON), &prices))
	var targets []store.InstrumentQuantity
	require.NoError(t, json.Unmarshal([]byte(history.QuantityTargetsJSON), &targets))
	quantities := make(map[string]string, len(targets))
	for _, item := range targets {
		quantities[item.InstrumentID] = item.Quantity
	}
	return prices, quantities
}

// 回归审查第 5 条（修法甲）：除权日前按 P0 换算的目标在持仓调整的同一事务里按 P0/P1 放大，避免 09:30 放行后卖掉送转股；
// 同一组合两个子账户都持有这只股票时各调一次持仓，但目标只放大一次（参考价改成 P1 后第二个子账户不再乘）；
// 保持标的、数量为 0 的标的、没有除权的标的都不动；现金分红按精确比例放大并按组合目标精度向下取整。
func TestPaperCorporateActionsScalesTargetOnceAcrossMembers(t *testing.T) {
	buyAt := beijingTime("2026-12-01 10:00:00")
	db, first := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"301688.XSHE": {qty: "500", price: "40", at: buyAt},    // 10 送转 10：40.00 -> 20.00
		"002653.XSHE": {qty: "1000", price: "60", at: buyAt},   // 现金分红：60.26 -> 59.73
		"600519.XSHG": {qty: "100", price: "1500", at: buyAt},  // 2 送 1 但目标是保持
		"000001.XSHE": {qty: "1000", price: "12.5", at: buyAt}, // 10 送转 10 但目标数量为 0
	})
	second := addASharePaperAccount(t, db, "paper-cn-2", map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"301688.XSHE": {qty: "1000", price: "40", at: buyAt},
	})
	seedCorporateActionTarget(t, db, []string{first.TradingAccountID, second.TradingAccountID}, []store.InstrumentQuantity{
		{InstrumentID: "000001.XSHE", Quantity: "0"},
		{InstrumentID: "002653.XSHE", Quantity: "1000"},
		{InstrumentID: "301688.XSHE", Quantity: "1500"},
		{InstrumentID: "600380.XSHG", Quantity: "700"},
		{InstrumentID: "600519.XSHG", Hold: true},
	}, map[string]string{
		"000001.XSHE": "12.5", "002653.XSHE": "60.26", "301688.XSHE": "40", "600380.XSHG": "9.8",
	})

	now := beijingTime("2026-12-02 09:18:00")
	quoteTime := beijingTime("2026-12-02 09:15:03")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"301688.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: quoteTime},
			"002653.XSHE": {PrevClose: shared.MustDecimal("59.73"), QuoteTime: quoteTime},
			"600519.XSHG": {PrevClose: shared.MustDecimal("1000.00"), QuoteTime: quoteTime},
			"000001.XSHE": {PrevClose: shared.MustDecimal("6.25"), QuoteTime: quoteTime},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
			"002653.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("60.26")},
			"600519.XSHG": {TradeDate: "2026-12-01", Price: shared.MustDecimal("1500.00")},
			"000001.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("12.50")},
		},
	}

	firstAdapter := &Adapter{Account: first, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := firstAdapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 4, adjusted)

	dividendScaled := shared.FloorToStep(shared.MustDecimal("1000").Mul(shared.MustDecimal("60.26")).Div(shared.MustDecimal("59.73")), store.LogicalTargetQuantityStep)
	want := map[string]string{
		"000001.XSHE": "0",
		"002653.XSHE": dividendScaled.String(),
		"301688.XSHE": "3000",
		"600380.XSHG": "700",
		"600519.XSHG": "hold",
	}
	require.Equal(t, want, currentTargetQuantities(t, db))
	require.Equal(t, "1008.873263016909425749", dividendScaled.String(), "现金分红按 P0/P1 精确放大，按组合目标精度向下取整")

	prices, historyQuantities := historyReferenceAndQuantities(t, db)
	require.Equal(t, "20", prices["301688.XSHE"]["price"], "放大后参考价改成除权参考价 P1")
	require.Equal(t, "59.73", prices["002653.XSHE"]["price"])
	require.Equal(t, "12.5", prices["000001.XSHE"]["price"], "数量为 0 的标的不动")
	require.Equal(t, "9.8", prices["600380.XSHG"]["price"])
	require.Equal(t, "paper-cn-1", prices["301688.XSHE"]["trading_account_id"], "证据的其他字段原样保留")
	require.Equal(t, float64(beijingTime("2026-12-01 15:00:00").UnixMilli()), prices["301688.XSHE"]["updated_at"])
	require.Equal(t, "3000", historyQuantities["301688.XSHE"], "历史里的数量与当前目标同步放大")
	require.Equal(t, dividendScaled.String(), historyQuantities["002653.XSHE"])
	require.Equal(t, "700", historyQuantities["600380.XSHG"])

	// 第二个子账户也持有 301688：持仓照常调整，目标不再放大。
	secondAdapter := &Adapter{Account: second, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err = secondAdapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted)
	bal, err := db.GetPaperBalanceSnapshot(context.Background(), second.SpaceID, second.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "2000", bal.Totals["301688.XSHE"].String())
	require.Equal(t, want, currentTargetQuantities(t, db), "同一组合第二个子账户除权时目标只放大一次")
	prices, historyQuantities = historyReferenceAndQuantities(t, db)
	require.Equal(t, "20", prices["301688.XSHE"]["price"])
	require.Equal(t, "3000", historyQuantities["301688.XSHE"])
}

// 回归审查第 5 条：目标换算时已是除权后价格（参考价就是 P1）时，除权调整持仓但不放大目标。
func TestPaperCorporateActionsKeepsTargetConvertedAtExRefPrice(t *testing.T) {
	db, account := seedASharePaperAccount(t, map[string]struct {
		qty   string
		price string
		at    time.Time
	}{
		"301688.XSHE": {qty: "500", price: "40", at: beijingTime("2026-12-01 10:00:00")},
	})
	seedCorporateActionTarget(t, db, []string{account.TradingAccountID}, []store.InstrumentQuantity{
		{InstrumentID: "301688.XSHE", Quantity: "1000"},
	}, map[string]string{"301688.XSHE": "20"})

	now := beijingTime("2026-12-02 09:18:00")
	market := &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"301688.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:15:03")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
		},
	}
	adapter := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	adjusted, err := adapter.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, adjusted)
	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1000", bal.Totals["301688.XSHE"].String())
	require.Equal(t, map[string]string{"301688.XSHE": "1000"}, currentTargetQuantities(t, db))
	prices, historyQuantities := historyReferenceAndQuantities(t, db)
	require.Equal(t, "20", prices["301688.XSHE"]["price"])
	require.Equal(t, "1000", historyQuantities["301688.XSHE"])
}
