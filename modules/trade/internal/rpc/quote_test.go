package rpc

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

type quoteAdapter struct {
	execution.ExecutionAdapter
	key exchange.SymbolKey
}

func (a *quoteAdapter) GetQuote(_ context.Context, key exchange.SymbolKey) (execution.MarketQuote, error) {
	a.key = key
	return execution.MarketQuote{Ask: shared.MustDecimal("101.5"), Last: shared.MustDecimal("101"), SourceTime: time.UnixMilli(5000)}, nil
}

// 报价按账户自己的交易所代码取，标的可以省略市场后缀；没有的价写空串，不写 0。
func TestGetInstrumentQuote(t *testing.T) {
	ctx := spacecontext.WithSpaceID(context.Background(), "space-1")
	tradeStore := openRPCStore(t)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "paper-1", Name: "paper", Exchange: "binance", Markets: []string{"spot"},
			ExecutionMode: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
		}); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			InstrumentID: "BTC-USDT-SPOT", Exchange: "binance", MarketType: "spot", Environment: "PRODUCTION", ExchangeSymbol: "BTCUSDT",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT", ContractValue: "1", PriceTick: "0.01",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", MinNotional: "5", Status: "TRADING", ExchangeUpdatedAt: 1,
		})
	}))
	adapter := &quoteAdapter{}
	handler := &ConsoleServer{Store: tradeStore, Adapters: singleLedgerSource{adapter: adapter}}
	rsp, err := handler.GetInstrumentQuote(ctx, &tradepb.GetInstrumentQuoteReq{TradingAccountId: "paper-1", InstrumentId: "btc-usdt"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, exchange.NewSymbolKey("spot", "BTCUSDT"), adapter.key)
	require.Equal(t, []string{"", "101.5", "101"}, []string{rsp.GetBid(), rsp.GetAsk(), rsp.GetLast()})
	require.EqualValues(t, 5000, rsp.GetSourceTime())

	missing, err := handler.GetInstrumentQuote(ctx, &tradepb.GetInstrumentQuoteReq{TradingAccountId: "paper-1", InstrumentId: "ETH-USDT"})
	require.NoError(t, err)
	require.Equal(t, "这个账户没有该标的", missing.GetRetInfo().GetMsg())
	noAccount, err := handler.GetInstrumentQuote(ctx, &tradepb.GetInstrumentQuoteReq{TradingAccountId: "nope", InstrumentId: "ETH-USDT"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_NOT_FOUND, noAccount.GetRetInfo().GetCode())
	require.NotContains(t, noAccount.GetRetInfo().GetMsg(), "record not found")
}

// 限制里有全部组合的记录时单独标出来：页面据此指到风控管理页，不靠原因里的文字。
func TestApplyRiskRestrictionMarksTotalScope(t *testing.T) {
	own := &tradepb.LogicalAccount{}
	applyRiskRestriction(own, []store.RiskEventRecord{{Rule: "drawdown", Action: "PAUSE"}}, nil)
	require.True(t, own.GetRiskRestricted())
	require.False(t, own.GetRiskTotalRestricted())

	total := &tradepb.LogicalAccount{}
	applyRiskRestriction(total, nil, []store.RiskTotalEventRecord{{Rule: "daily_loss_ratio", Action: "PAUSE"}})
	require.True(t, total.GetRiskRestricted())
	require.True(t, total.GetRiskTotalRestricted())
}
