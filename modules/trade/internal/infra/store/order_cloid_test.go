package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func hyperliquidOrderRecord(orderID, clientID, cloid string) OrderRecord {
	limitPrice := "100000"
	return OrderRecord{
		SpaceID: "crypto", OrderID: orderID, TradingAccountID: "hl-1",
		ClientOrderID: clientID, ExchangeCloid: cloid,
		Exchange: string(exchange.ExchangeHyperliquid), MarketType: "swap",
		InstrumentID: "BTC-USDC-SWAP", ExchangeSymbol: "BTC",
		OrderType: "LIMIT", TimeInForce: "IOC", Side: "BUY", PositionSide: "NET",
		Quantity: "0.1", LimitPrice: &limitPrice, ReferencePrice: "100000", ReferencePriceAt: 1000,
		OwnerType: "OPERATOR", OwnerID: "op-1", LogicalAccountID: "la-usdc",
		State: "SUBMIT_UNKNOWN", FilledQuantity: "0", AveragePrice: "0",
		ReservedAsset: "USDC", ReservedQuantity: "1000", RemainingReservedQuantity: "1000",
		Version: 1,
	}
}

func seedHyperliquidAccount(t *testing.T, s *Store) {
	t.Helper()
	require.NoError(t, s.Transaction(context.Background(), func(tx *Tx) error {
		if err := tx.CreateTradingAccount(TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "hl-1", Name: "HL实盘",
			Exchange: string(exchange.ExchangeHyperliquid), Markets: []string{"swap"},
			ExecutionMode: "LIVE", Environment: "PRODUCTION", CredentialSecretID: "sec-hl-1",
			SettlementAsset: "USDC", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-usdc", Name: "HL组合",
			Environment: "PRODUCTION", SettlementAsset: "USDC", PauseReason: "configure",
		}); err != nil {
			return err
		}
		return tx.PutLogicalAccountMember(LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-usdc", TradingAccountID: "hl-1",
			Enabled: true, Priority: 1,
		})
	}))
}

func TestOrderExchangeCloidBidirectionalPersistenceAndRestartRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "trade.db")
	s, err := Open(dbPath)
	require.NoError(t, err)
	seedHyperliquidAccount(t, s)

	clientID := "moox-hl-client-001"
	cloid := exchange.DeriveCloid(clientID)
	require.Len(t, cloid, exchange.CloidLength)
	require.True(t, exchange.ValidCloid(cloid))

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateOrder(hyperliquidOrderRecord("ord-1", clientID, strings.ToUpper(cloid)))
	}))

	// 按 client_order_id 查出的订单应持久化规范化小写 exchange_cloid。
	byClient, err := s.GetOrderByClientID(ctx, "crypto", "hl-1", "swap", clientID)
	require.NoError(t, err)
	require.Equal(t, cloid, byClient.ExchangeCloid)

	// 按 exchange_cloid 反向查订单（忽略输入大小写）。
	gotOrder, err := s.GetOrderByExchangeCloid(ctx, "crypto", "hl-1", strings.ToUpper(cloid))
	require.NoError(t, err)
	require.Equal(t, "ord-1", gotOrder.OrderID)
	require.Equal(t, clientID, gotOrder.ClientOrderID)
	require.Equal(t, cloid, gotOrder.ExchangeCloid)

	// 事务内反向查单与成交回查同样生效。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		inTx, txErr := tx.GetOrderByExchangeCloid("crypto", "hl-1", cloid)
		require.NoError(t, txErr)
		require.Equal(t, "ord-1", inTx.OrderID)

		matched, matchedErr := tx.FindOrderForFill("crypto", "hl-1", cloid, "", exchange.NewSymbolKey("swap", "BTC"))
		require.NoError(t, matchedErr)
		require.Equal(t, "ord-1", matched.OrderID)
		return nil
	}))

	// 同账户重复 cloid 被唯一索引拦截，返回 ErrConflict。
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateOrder(hyperliquidOrderRecord("ord-dup", "other-client", cloid))
	})
	require.ErrorIs(t, err, ErrConflict)

	// 非法 cloid 格式在写入前被拒绝。
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateOrder(hyperliquidOrderRecord("ord-bad", "bad-client", "0x1234"))
	})
	require.ErrorIs(t, err, ErrInvalidRecord)

	// 多个空 cloid 订单可以并存（例如 Binance / OKX 订单）。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.CreateOrder(hyperliquidOrderRecord("ord-empty-1", "empty-1", "")); err != nil {
			return err
		}
		return tx.CreateOrder(hyperliquidOrderRecord("ord-empty-2", "empty-2", ""))
	}))

	// 模拟进程重启：关闭并重新打开 SQLite 文件，验证重启后双向映射仍完整可反查对账。
	require.NoError(t, s.Close())
	reopened, err := Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	recovered, err := reopened.GetOrderByExchangeCloid(ctx, "crypto", "hl-1", cloid)
	require.NoError(t, err)
	require.Equal(t, "ord-1", recovered.OrderID)
	require.Equal(t, clientID, recovered.ClientOrderID)
	require.Equal(t, cloid, recovered.ExchangeCloid)

	recoveredByClient, err := reopened.GetOrderByClientID(ctx, "crypto", "hl-1", "swap", clientID)
	require.NoError(t, err)
	require.Equal(t, cloid, recoveredByClient.ExchangeCloid)

	_, err = reopened.GetOrderByExchangeCloid(ctx, "crypto", "hl-1", "0x"+strings.Repeat("f", 32))
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestFindOrderForFillCloidWhitespaceConflictAndQueryPlan(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	seedHyperliquidAccount(t, s)

	clientID := "moox-hl-fill-001"
	cloid := exchange.DeriveCloid(clientID)
	rec := hyperliquidOrderRecord("ord-fill-1", clientID, cloid)
	rec.ExchangeOrderID = "hl-oid-100"
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateOrder(rec)
	}))

	// 验证 GetOrderByExchangeCloid 使用部分唯一索引 ux_t_trade_orders_exchange_cloid，避免全表扫描。
	var plans []struct {
		Detail string `gorm:"column:detail"`
	}
	require.NoError(t, s.DBForTest().Raw(
		"EXPLAIN QUERY PLAN "+queryOrderByExchangeCloid,
		"crypto", "hl-1", cloid,
	).Scan(&plans).Error)
	joinedPlan := ""
	for _, p := range plans {
		joinedPlan += p.Detail + "\n"
	}
	require.Contains(t, joinedPlan, "ux_t_trade_orders_exchange_cloid", "应走部分唯一索引点查")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		// 带首尾空白 + 大写 cloid（仅传 clientOrderID 或同时传匹配的 exchangeOrderID）不得误报 ErrConflict。
		paddedUpperCloid := "  " + strings.ToUpper(cloid) + "  "
		matched, matchErr := tx.FindOrderForFill("crypto", "hl-1", paddedUpperCloid, "", exchange.NewSymbolKey("swap", "BTC"))
		require.NoError(t, matchErr)
		require.Equal(t, "ord-fill-1", matched.OrderID)

		matchedBoth, matchErr := tx.FindOrderForFill("crypto", "hl-1", paddedUpperCloid, "hl-oid-100", exchange.NewSymbolKey("swap", "BTC"))
		require.NoError(t, matchErr)
		require.Equal(t, "ord-fill-1", matchedBoth.OrderID)

		// 相同 cloid 但交易所订单号冲突时返回 ErrConflict。
		_, conflictErr := tx.FindOrderForFill("crypto", "hl-1", paddedUpperCloid, "hl-oid-999", exchange.NewSymbolKey("swap", "BTC"))
		require.ErrorIs(t, conflictErr, ErrConflict)

		// 相同 cloid 但标的不匹配时不得跨标的误匹配。
		_, wrongSymbolErr := tx.FindOrderForFill("crypto", "hl-1", paddedUpperCloid, "", exchange.NewSymbolKey("swap", "ETH"))
		require.ErrorIs(t, wrongSymbolErr, ErrInvalidRecord)
		return nil
	}))
}

func TestUpdateOrderPreservesExchangeCloidAndAllowsSingleBackfill(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	seedHyperliquidAccount(t, s)

	cloid1 := exchange.DeriveCloid("moox-hl-imm-1")
	cloidOther := exchange.DeriveCloid("moox-hl-imm-other")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateOrder(hyperliquidOrderRecord("ord-imm", "moox-hl-imm-1", cloid1))
	}))

	// 1. UpdateOrder 传入空 ExchangeCloid 不得清空已落库的 c_exchange_cloid。
	current, err := s.GetOrder(ctx, "crypto", "ord-imm")
	require.NoError(t, err)
	v1 := current.Version
	current.State = "OPEN"
	current.ExchangeOrderID = "hl-oid-imm"
	current.ExchangeCloid = ""
	current.Version++
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpdateOrder(current, v1)
	}))
	afterEmpty, err := s.GetOrder(ctx, "crypto", "ord-imm")
	require.NoError(t, err)
	require.Equal(t, cloid1, afterEmpty.ExchangeCloid)

	// 2. UpdateOrder 传入另一个合法 ExchangeCloid 必须返回 ErrConflict 且保持已落库的 c_exchange_cloid 不变。
	v2 := afterEmpty.Version
	afterEmpty.ExchangeCloid = cloidOther
	afterEmpty.Version++
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpdateOrder(afterEmpty, v2)
	})
	require.ErrorIs(t, err, ErrConflict)
	afterDifferent, err := s.GetOrder(ctx, "crypto", "ord-imm")
	require.NoError(t, err)
	require.Equal(t, cloid1, afterDifferent.ExchangeCloid)
	require.Equal(t, v2, afterDifferent.Version)

	// 3. 创建时 c_exchange_cloid 为空的订单允许通过 UpdateOrder 回填一次（自动转小写），回填后不可再修改。
	cloidBackfill := exchange.DeriveCloid("moox-hl-backfill-1")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreateOrder(hyperliquidOrderRecord("ord-bf", "moox-hl-backfill-1", ""))
	}))
	bfRec, err := s.GetOrder(ctx, "crypto", "ord-bf")
	require.NoError(t, err)
	require.Empty(t, bfRec.ExchangeCloid)
	bfV1 := bfRec.Version
	bfRec.ExchangeCloid = strings.ToUpper(cloidBackfill)
	bfRec.Version++
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpdateOrder(bfRec, bfV1)
	}))
	bfAfter, err := s.GetOrder(ctx, "crypto", "ord-bf")
	require.NoError(t, err)
	require.Equal(t, cloidBackfill, bfAfter.ExchangeCloid)

	// 回填后再次尝试覆写成不同非空值返回 ErrConflict 并保持原值。
	bfV2 := bfAfter.Version
	bfAfter.ExchangeCloid = cloidOther
	bfAfter.Version++
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpdateOrder(bfAfter, bfV2)
	})
	require.ErrorIs(t, err, ErrConflict)
	bfFinal, err := s.GetOrder(ctx, "crypto", "ord-bf")
	require.NoError(t, err)
	require.Equal(t, cloidBackfill, bfFinal.ExchangeCloid)
	require.Equal(t, bfV2, bfFinal.Version)
}
