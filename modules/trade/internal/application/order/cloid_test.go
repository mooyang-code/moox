package order

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func TestHyperliquidPlaceAndResolveUnknownByCloidFill(t *testing.T) {
	ctx := context.Background()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })

	now := time.Unix(1_700_000_000, 0)
	account := store.TradingAccountRecord{
		SpaceID: "crypto", TradingAccountID: "hl-acc-1", Name: "HL实盘",
		Exchange: string(exchange.ExchangeHyperliquid), Markets: []string{"swap"},
		ExecutionMode: "LIVE", Environment: "PRODUCTION", CredentialSecretID: "sec-hl-1",
		SettlementAsset: "USDC", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		LeverageSettings: store.LeverageSettings{"BTC-USDC-SWAP": "5"},
		Snapshot: store.TradingAccountSnapshot{
			AvailableFunds: "10000", Equity: "10000",
			ExchangeUpdatedAt: now.UnixMilli(),
		},
	}
	instrument := exchange.Instrument{
		Exchange: exchange.ExchangeHyperliquid, MarketType: exchange.MarketTypeSwap,
		InstrumentID: "BTC-USDC-SWAP", ExchangeSymbol: "BTC",
		BaseAsset: "BTC", QuoteAsset: "USDC", SettlementAsset: "USDC",
		Linear: true, ContractValue: shared.MustDecimal("1"), ContractValueAsset: "BTC",
		ExchangeQuantityStep: shared.MustDecimal("0.001"), MinExchangeQuantity: shared.MustDecimal("0.001"),
		PriceTick: shared.MustDecimal("0.1"), MinNotional: shared.MustDecimal("10"),
		Status: "TRADING",
	}

	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(account); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-hl-1", Name: "HL组合",
			Environment: "PRODUCTION", SettlementAsset: "USDC", PauseReason: "init",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-hl-1", TradingAccountID: "hl-acc-1",
			Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount("crypto", "la-hl-1"); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: string(instrument.Exchange), Environment: "PRODUCTION",
			MarketType: string(instrument.MarketType), ExchangeSymbol: instrument.ExchangeSymbol,
			InstrumentID: instrument.InstrumentID, BaseAsset: instrument.BaseAsset,
			QuoteAsset: instrument.QuoteAsset, SettlementAsset: instrument.SettlementAsset,
			Linear: instrument.Linear, ContractValue: instrument.ContractValue.String(),
			ContractValueAsset:   instrument.ContractValueAsset,
			ExchangeQuantityStep: instrument.ExchangeQuantityStep.String(),
			MinExchangeQuantity:  instrument.MinExchangeQuantity.String(),
			PriceTick:            instrument.PriceTick.String(), MinNotional: instrument.MinNotional.String(),
			Status: instrument.Status,
		})
	}))

	adapter := &adapterStub{}
	service := &Service{
		Store: tradeStore,
		Validator: Validator{
			Accounts:         accountEligibilityStub{account: account},
			Instruments:      instrumentSourceStub{instrument: instrument},
			Positions:        positionSourceStub{},
			Now:              func() time.Time { return now },
			MaxReferenceAge:  time.Minute,
			MaxChildNotional: shared.MustDecimal("10000"),
		},
		Adapters:   adapterSourceStub{adapter: adapter},
		NewOrderID: func() string { return "ord-hl-e2e-1" },
		Now:        func() time.Time { return now },
	}

	limitPrice := shared.MustDecimal("10000")
	clientID := "moox-hl-e2e-client-1"
	wantCloid := exchange.DeriveCloid(clientID)

	placed, err := service.Place(ctx, "crypto", orderdomain.OrderSpec{
		ClientOrderSpec: orderdomain.ClientOrderSpec{
			TradingAccountID: "hl-acc-1", ClientOrderID: clientID,
			InstrumentID: "BTC-USDC-SWAP", Type: exchange.OrderTypeLimit,
			FillPolicy: exchange.FillPolicyIOC, Side: exchange.SideBuy,
			PositionSide: exchange.PositionSideNet, Quantity: shared.MustDecimal("0.05"),
			LimitPrice: &limitPrice,
		},
		ReferencePrice:   shared.MustDecimal("10000"),
		ReferencePriceAt: now,
		Owner: orderdomain.OrderOwner{
			Type: orderdomain.OwnerOperator, OwnerID: "op-hl-1", LogicalAccountID: "la-hl-1",
		},
	})
	require.NoError(t, err)
	require.Equal(t, wantCloid, placed.ExchangeCloid, "Place 必须为 Hyperliquid 自动派生 128-bit cloid")

	stored, err := tradeStore.GetOrder(ctx, "crypto", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, wantCloid, stored.ExchangeCloid)

	// 模拟下单遇未知网络错误进入 SUBMIT_UNKNOWN。
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	submitted, err := service.Submit(ctx, "crypto", string(placed.ID))
	require.Error(t, err)
	require.Equal(t, orderdomain.SubmitUnknown, submitted.State)

	// 模拟重启/对账：GetOrder 明确确认查不到（IOC 已立刻成交消失），ListRecentFills 仅回传大写+空白的 cloid 与交易所订单号。
	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	adapter.fills = []exchange.Fill{{
		Market:          exchange.MarketTypeSwap,
		ExchangeTradeID: "hl-fill-999",
		ExchangeOrderID: "hl-oid-999",
		ClientOrderID:   "  " + strings.ToUpper(wantCloid) + "  ",
		ExchangeSymbol:  "BTC",
		Side:            exchange.SideBuy,
		PositionSide:    exchange.PositionSideNet,
		Price:           shared.MustDecimal("10000"),
		Quantity:        shared.MustDecimal("0.05"),
		TradedAt:        now.Add(time.Second),
	}}

	resolved, err := service.ResolveUnknown(ctx, "crypto", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, resolved.State)
	require.Equal(t, "hl-oid-999", resolved.ExchangeOrderID)
	require.Equal(t, wantCloid, resolved.ExchangeCloid)

	// 通过 cloid 反向查单可准确找回该订单与交易所单号。
	byCloid, err := tradeStore.GetOrderByExchangeCloid(ctx, "crypto", "hl-acc-1", wantCloid)
	require.NoError(t, err)
	require.Equal(t, string(placed.ID), byCloid.OrderID)
	require.Equal(t, "hl-oid-999", byCloid.ExchangeOrderID)
}
