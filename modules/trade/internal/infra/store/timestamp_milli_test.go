package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

const minUnixMilli int64 = 1_000_000_000_000

func assertMilliColumn(t *testing.T, s *Store, table, column, where string, args ...any) int64 {
	t.Helper()
	var row struct {
		Value int64  `gorm:"column:v"`
		Kind  string `gorm:"column:k"`
	}
	query := fmt.Sprintf("SELECT %s AS v, typeof(%s) AS k FROM %s WHERE %s", column, column, table, where)
	require.NoError(t, s.db.Raw(query, args...).Scan(&row).Error, "table=%s col=%s", table, column)
	require.Equal(t, "integer", row.Kind, "table=%s col=%s 应存为 INTEGER", table, column)
	require.GreaterOrEqual(t, row.Value, minUnixMilli, "table=%s col=%s 应为 Unix 毫秒量级", table, column)
	return row.Value
}

func TestTradeTablesStoreUnixMilliTimestampsOnCreateAndUpdate(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	nowMS := time.Now().UTC().UnixMilli()

	// 1. t_trading_accounts + t_paper_account_configs (PAPER 账户同时落两张表)
	paper := testAccount()
	paper.TradingAccountID = "acc-paper-milli"
	paper.Name = "Paper Milli"
	paper.Markets = []string{"swap"}
	paper.MarginMode = "CROSS"
	paper.ExecutionMode = "PAPER"
	paper.Environment = ""
	paper.CredentialSecretID = ""
	paper.CreatedAt = time.Time{}
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateTradingAccount(paper)
	}))
	assertMilliColumn(t, s, "t_trading_accounts", "c_ctime", "c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID)
	accMtimeBefore := assertMilliColumn(t, s, "t_trading_accounts", "c_mtime", "c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID)
	assertMilliColumn(t, s, "t_paper_account_configs", "c_ctime", "c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID)

	// 触发器验证：将 c_mtime 回拨后做一次不显式改 c_mtime 的 UPDATE，确认触发器刷成当前 Unix 毫秒
	require.NoError(t, s.db.Exec("UPDATE t_trading_accounts SET c_mtime = 1000 WHERE c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID).Error)
	require.NoError(t, s.db.Exec("UPDATE t_trading_accounts SET c_last_error = 'tick' WHERE c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID).Error)
	accMtimeAfter := assertMilliColumn(t, s, "t_trading_accounts", "c_mtime", "c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID)
	require.GreaterOrEqual(t, accMtimeAfter, accMtimeBefore)

	gotAcc, err := s.GetTradingAccount(ctx, paper.SpaceID, paper.TradingAccountID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotAcc.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, gotAcc.UpdatedAt.UnixMilli(), minUnixMilli)

	// 2. t_logical_accounts + t_logical_account_members + t_logical_account_targets
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.CreateLogicalAccount(LogicalAccountRecord{
			SpaceID: paper.SpaceID, LogicalAccountID: "logical-milli", Name: "Logical Milli",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "初始化",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(LogicalAccountMemberRecord{
			SpaceID: paper.SpaceID, LogicalAccountID: "logical-milli",
			TradingAccountID: paper.TradingAccountID, Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		_, _, err := tx.AcceptLogicalAccountTarget(LogicalAccountTargetRecord{
			SpaceID: paper.SpaceID, LogicalAccountID: "logical-milli", TargetID: "target-milli",
			InstanceID: "inst-1", SessionID: "sess-1", SessionStartedAt: nowMS - 1_000,
			StrategyID: "strat-1", BarEndTime: nowMS, ValidUntil: nowMS + 60_000,
			Targets: []InstrumentQuantity{}, Status: "PENDING", AcceptedAt: nowMS,
		})
		return err
	}))
	assertMilliColumn(t, s, "t_logical_accounts", "c_ctime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")
	assertMilliColumn(t, s, "t_logical_accounts", "c_mtime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")
	assertMilliColumn(t, s, "t_logical_account_members", "c_ctime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")
	assertMilliColumn(t, s, "t_logical_account_members", "c_mtime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")
	assertMilliColumn(t, s, "t_logical_account_targets", "c_mtime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetLogicalAccountName(paper.SpaceID, "logical-milli", "Logical Milli Renamed")
	}))
	assertMilliColumn(t, s, "t_logical_accounts", "c_mtime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")

	gotLogical, err := s.GetLogicalAccount(ctx, paper.SpaceID, "logical-milli")
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotLogical.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, gotLogical.UpdatedAt.UnixMilli(), minUnixMilli)

	members, err := s.ListLogicalAccountMembers(ctx, paper.SpaceID, "logical-milli", false)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.GreaterOrEqual(t, members[0].CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, members[0].UpdatedAt.UnixMilli(), minUnixMilli)

	gotTarget, err := s.GetLogicalAccountTarget(ctx, paper.SpaceID, "logical-milli")
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotTarget.UpdatedAt.UnixMilli(), minUnixMilli)

	// 3. t_trade_instruments
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertInstrument(InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap",
			InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "1", ContractValueAsset: "BTC",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001",
			PriceTick: "0.1", MinNotional: "5", Status: "TRADING", ExchangeUpdatedAt: nowMS,
		})
	}))
	assertMilliColumn(t, s, "t_trade_instruments", "c_mtime", "c_exchange = ? AND c_exchange_symbol = ?", "binance", "BTCUSDT")

	// 4. t_trade_orders + t_order_fills + t_trading_positions
	order := OrderRecord{
		SpaceID: paper.SpaceID, OrderID: "ord-milli-1", TradingAccountID: paper.TradingAccountID,
		ClientOrderID: "cli-milli-1", Exchange: "binance", MarketType: "swap",
		InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "MARKET", Side: "BUY", PositionSide: "NET",
		Quantity: "1", ReferencePrice: "50000", ReferencePriceAt: nowMS,
		OwnerType: "OPERATOR", OwnerID: "op-1", LogicalAccountID: "logical-milli",
		State: "OPEN", Version: 1,
	}
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.CreateOrder(order); err != nil {
			return err
		}
		_, err := tx.InsertFill(FillRecord{
			SpaceID: paper.SpaceID, FillID: "fill-milli-1", ExchangeTradeID: "trd-1",
			OrderID: order.OrderID, ExchangeOrderID: "ex-1", TradingAccountID: paper.TradingAccountID,
			Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
			Side: "BUY", PositionSide: "NET", Price: "50000", Quantity: "1",
			Fee: "0.1", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0",
			Role: "TAKER", TradedAt: nowMS, LogicalAccountID: "logical-milli",
		})
		if err != nil {
			return err
		}
		return tx.UpsertPosition(PositionRecord{
			SpaceID: paper.SpaceID, TradingAccountID: paper.TradingAccountID,
			MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
			PositionSide: "NET", SignedQuantity: "1", EntryPrice: "50000", MarkPrice: "50100",
			Leverage: "1", MarginMode: "CROSS", UsedMargin: "50000", UnrealizedPnL: "100",
			RealizedPnL: "0", ExchangeUpdatedAt: nowMS,
		})
	}))
	assertMilliColumn(t, s, "t_trade_orders", "c_ctime", "c_space_id = ? AND c_order_id = ?", paper.SpaceID, order.OrderID)
	assertMilliColumn(t, s, "t_trade_orders", "c_mtime", "c_space_id = ? AND c_order_id = ?", paper.SpaceID, order.OrderID)
	assertMilliColumn(t, s, "t_order_fills", "c_ctime", "c_space_id = ? AND c_fill_id = ?", paper.SpaceID, "fill-milli-1")
	assertMilliColumn(t, s, "t_trading_positions", "c_mtime", "c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID)

	gotOrder, err := s.GetOrder(ctx, paper.SpaceID, order.OrderID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotOrder.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, gotOrder.UpdatedAt.UnixMilli(), minUnixMilli)

	fills, _, err := s.ListFills(ctx, paper.SpaceID, FillQuery{OrderID: order.OrderID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, fills, 1)
	require.GreaterOrEqual(t, fills[0].CreatedAt.UnixMilli(), minUnixMilli)

	gotPos, found, err := s.GetPosition(ctx, paper.SpaceID, paper.TradingAccountID, exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), "NET")
	require.NoError(t, err)
	require.True(t, found)
	require.GreaterOrEqual(t, gotPos.UpdatedAt.UnixMilli(), minUnixMilli)

	// 5. t_account_equity_points + t_logical_account_equity_points
	upnl := "100"
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.UpsertAccountEquityPoint(EquityPointRecord{
			SpaceID: paper.SpaceID, TradingAccountID: paper.TradingAccountID,
			BucketTime: nowMS, Equity: "100000", AvailableFunds: "50000", UsedMargin: "50000", UnrealizedPnL: &upnl,
			SourceTime: nowMS,
		}); err != nil {
			return err
		}
		return tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: paper.SpaceID, LogicalAccountID: "logical-milli",
			BucketTime: nowMS, Equity: "100000", AvailableFunds: "50000", UsedMargin: "50000", UnrealizedPnL: &upnl,
			SourceTime: nowMS,
		})
	}))
	assertMilliColumn(t, s, "t_account_equity_points", "c_mtime", "c_space_id = ? AND c_trading_account_id = ?", paper.SpaceID, paper.TradingAccountID)
	assertMilliColumn(t, s, "t_logical_account_equity_points", "c_mtime", "c_space_id = ? AND c_logical_account_id = ?", paper.SpaceID, "logical-milli")

	// 6. t_trade_wallet_transfers
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.InsertWalletTransfer(WalletTransferRecord{
			SpaceID: paper.SpaceID, TransferID: "xfer-milli-1", TradingAccountID: paper.TradingAccountID,
			LogicalAccountID: "logical-milli", TargetID: "target-milli",
			Direction: TransferToSpot, Asset: "USDT", Amount: "100",
			ClientRef: "ref-milli-1", State: TransferStatePending, RequestedAt: nowMS,
		}); err != nil {
			return err
		}
		return tx.UpdateWalletTransfer(paper.SpaceID, "xfer-milli-1", "ex-xfer-1", TransferStateCompleted, TransferFailureNone, "", nowMS+10)
	}))
	assertMilliColumn(t, s, "t_trade_wallet_transfers", "c_ctime", "c_space_id = ? AND c_transfer_id = ?", paper.SpaceID, "xfer-milli-1")
	assertMilliColumn(t, s, "t_trade_wallet_transfers", "c_mtime", "c_space_id = ? AND c_transfer_id = ?", paper.SpaceID, "xfer-milli-1")

	// 7. t_cashflows + t_portfolio_tags + t_portfolio_tag_members + t_portfolio_digest_schedules
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.InsertCashflow(CashflowRecord{
			SpaceID: paper.SpaceID, CashflowID: "cf-milli-1", LogicalAccountID: "logical-milli",
			Source: CashflowSourceManual, Asset: "USDT", Amount: "100", Value: "100",
			ValuationSource: ValuationManualInput, OccurredAt: nowMS, Status: CashflowStatusConfirmed,
		}); err != nil {
			return err
		}
		note := "updated"
		if _, err := tx.UpdateCashflow(paper.SpaceID, "cf-milli-1", nil, &note); err != nil {
			return err
		}
		if err := tx.CreatePortfolioTag(PortfolioTagRecord{
			SpaceID: paper.SpaceID, TagID: "tag-milli-1", Name: "标签毫秒测试",
		}); err != nil {
			return err
		}
		if _, err := tx.UpdatePortfolioTag(paper.SpaceID, "tag-milli-1", "标签毫秒测试改名", "desc", "#165dff"); err != nil {
			return err
		}
		if err := tx.SetPortfolioTagMembers(paper.SpaceID, "tag-milli-1", []string{"logical-milli"}); err != nil {
			return err
		}
		if _, err := tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID: paper.SpaceID, ScheduleID: "sch-milli-1",
			ScopeType: DigestScopeLogicalAccount, ScopeID: "logical-milli",
			Enabled: true, Timezone: "Asia/Shanghai", SendTime: "08:00",
		}); err != nil {
			return err
		}
		return tx.MarkDigestScheduleSent(paper.SpaceID, "sch-milli-1", "2026-12-01")
	}))
	assertMilliColumn(t, s, "t_cashflows", "c_ctime", "c_space_id = ? AND c_cashflow_id = ?", paper.SpaceID, "cf-milli-1")
	assertMilliColumn(t, s, "t_cashflows", "c_mtime", "c_space_id = ? AND c_cashflow_id = ?", paper.SpaceID, "cf-milli-1")
	assertMilliColumn(t, s, "t_portfolio_tags", "c_ctime", "c_space_id = ? AND c_tag_id = ?", paper.SpaceID, "tag-milli-1")
	assertMilliColumn(t, s, "t_portfolio_tags", "c_mtime", "c_space_id = ? AND c_tag_id = ?", paper.SpaceID, "tag-milli-1")
	assertMilliColumn(t, s, "t_portfolio_tag_members", "c_ctime", "c_space_id = ? AND c_tag_id = ?", paper.SpaceID, "tag-milli-1")
	assertMilliColumn(t, s, "t_portfolio_digest_schedules", "c_ctime", "c_space_id = ? AND c_schedule_id = ?", paper.SpaceID, "sch-milli-1")
	assertMilliColumn(t, s, "t_portfolio_digest_schedules", "c_mtime", "c_space_id = ? AND c_schedule_id = ?", paper.SpaceID, "sch-milli-1")

	gotCF, err := s.GetCashflow(ctx, paper.SpaceID, "cf-milli-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotCF.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, gotCF.UpdatedAt.UnixMilli(), minUnixMilli)

	gotTag, err := s.GetPortfolioTag(ctx, paper.SpaceID, "tag-milli-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotTag.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, gotTag.UpdatedAt.UnixMilli(), minUnixMilli)

	gotSch, err := s.GetDigestSchedule(ctx, paper.SpaceID, "sch-milli-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, gotSch.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, gotSch.UpdatedAt.UnixMilli(), minUnixMilli)
}

func TestListOrdersFiltersTimeRangeAtMillisecondPrecision(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	acc := testAccount()
	acc.Markets = []string{"swap"}
	acc.MarginMode = "CROSS"
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateTradingAccount(acc)
	}))

	baseMS := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	createOrderAt := func(id string, ctimeMS int64) {
		t.Helper()
		require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
			return tx.CreateOrder(OrderRecord{
				SpaceID: acc.SpaceID, OrderID: id, TradingAccountID: acc.TradingAccountID,
				ClientOrderID: "cli-" + id, Exchange: "binance", MarketType: "swap",
				InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
				OrderType: "MARKET", Side: "BUY", PositionSide: "NET",
				Quantity: "1", ReferencePrice: "50000", ReferencePriceAt: ctimeMS,
				OwnerType: "EXTERNAL", OwnerID: "ext", State: "OPEN", Version: 1,
			})
		}))
		require.NoError(t, s.db.Exec(
			"UPDATE t_trade_orders SET c_ctime = ? WHERE c_space_id = ? AND c_order_id = ?",
			ctimeMS, acc.SpaceID, id,
		).Error)
	}

	// 同一秒内相差 200ms 的三笔订单：验证毫秒级范围过滤不再按秒截断
	createOrderAt("ord-100", baseMS+100)
	createOrderAt("ord-300", baseMS+300)
	createOrderAt("ord-700", baseMS+700)

	orders, total, err := s.ListOrders(ctx, acc.SpaceID, OrderQuery{
		TradingAccountID: acc.TradingAccountID,
		StartTime:        baseMS + 200,
		EndTime:          baseMS + 500,
		Limit:            10,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, orders, 1)
	require.Equal(t, "ord-300", orders[0].OrderID)
	require.Equal(t, baseMS+300, orders[0].CreatedAt.UnixMilli())
}

func TestCreateOrderTimestampDoesNotLagGoClock(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	acc := testAccount()
	acc.Markets = []string{"swap"}
	acc.MarginMode = "CROSS"
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateTradingAccount(acc)
	}))

	// 连续 50 次在读取 Go UnixMilli 后立刻 CreateOrder，验证 c_ctime/c_mtime 不会因 SQLite julianday 浮点截断倒挂 -1ms。
	for i := 0; i < 50; i++ {
		beforeMS := time.Now().UTC().UnixMilli()
		id := fmt.Sprintf("ord-clock-%02d", i)
		require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
			return tx.CreateOrder(OrderRecord{
				SpaceID: acc.SpaceID, OrderID: id, TradingAccountID: acc.TradingAccountID,
				ClientOrderID: "cli-" + id, Exchange: "binance", MarketType: "swap",
				InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
				OrderType: "MARKET", Side: "BUY", PositionSide: "NET",
				Quantity: "1", ReferencePrice: "50000", ReferencePriceAt: beforeMS,
				OwnerType: "EXTERNAL", OwnerID: "ext", State: "OPEN", Version: 1,
			})
		}))
		got, err := s.GetOrder(ctx, acc.SpaceID, id)
		require.NoError(t, err)
		require.GreaterOrEqual(t, got.CreatedAt.UnixMilli(), beforeMS, "iteration=%d c_ctime 不得早于调用前 Go 毫秒时钟", i)
		require.GreaterOrEqual(t, got.UpdatedAt.UnixMilli(), beforeMS, "iteration=%d c_mtime 不得早于调用前 Go 毫秒时钟", i)
	}
}

func TestOperatorActionRecordZeroTimestampsRemainZero(t *testing.T) {
	rec := operatorActionRecord(operatorActionRow{
		SpaceID:          "space-1",
		ActionID:         "act-zero",
		LogicalAccountID: "logical-1",
		ActionType:       ActionFlatten,
		Status:           ActionStatusRunning,
		CreatedAt:        0,
		UpdatedAt:        0,
	})
	require.True(t, rec.CreatedAt.IsZero())
	require.True(t, rec.UpdatedAt.IsZero())
}

func TestAccountSnapshotZeroTimestampsDoNotProduceSentinelOrEpoch(t *testing.T) {
	stored := SnapshotFromExchange(exchange.AccountSnapshot{
		WalletUpdatedAt: map[exchange.Wallet]time.Time{
			exchange.WalletSpot: {},
		},
	})
	require.Zero(t, stored.ExchangeUpdatedAt, "零值 ExchangeUpdatedAt 不得写成 -62135596800000")
	require.Zero(t, stored.WalletUpdatedAt[string(exchange.WalletSpot)], "零值 WalletUpdatedAt 不得写成 -62135596800000")

	roundTrip := stored.ToExchange()
	require.True(t, roundTrip.ExchangeUpdatedAt.IsZero(), "0 不得还原成 1970-01-01")
	require.True(t, roundTrip.WalletUpdatedAt[exchange.WalletSpot].IsZero(), "0 不得还原成 1970-01-01")
}
