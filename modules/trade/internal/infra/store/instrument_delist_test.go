package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

func swapTestInstrument(ex, env, symbol, id, base, status string, updatedAt int64) InstrumentRecord {
	return InstrumentRecord{
		Exchange: ex, Environment: env, MarketType: "swap",
		ExchangeSymbol: symbol, InstrumentID: id,
		BaseAsset: base, QuoteAsset: "USDT", SettlementAsset: "USDT",
		Linear: true, ContractValue: "1", ContractValueAsset: base,
		ExchangeQuantityStep: "1", MinExchangeQuantity: "1",
		PriceTick: "0.01", MinNotional: "5",
		Status: status, ExchangeUpdatedAt: updatedAt,
	}
}

// RetireMissingInstruments 只将同场所仍标为可交易、且本次全量列表不再返回的标的置为 DELISTED：
// 保留行不删除、不改动其他状态/其他场所、空列表不误杀，并立即失效缓存。
func TestRetireMissingInstrumentsAndCacheInvalidation(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		for _, rec := range []InstrumentRecord{
			swapTestInstrument("okx", "PRODUCTION", "BTC-USDT-SWAP", "BTC-USDT-SWAP", "BTC", exchange.StatusLive, 1000),
			swapTestInstrument("okx", "PRODUCTION", "PNUT-USDT-SWAP", "PNUT-USDT-SWAP", "PNUT", exchange.StatusLive, 1000),
			swapTestInstrument("okx", "PRODUCTION", "OLD-USDT-SWAP", "OLD-USDT-SWAP", "OLD", "suspend", 1000),
			swapTestInstrument("binance", "PRODUCTION", "PNUTUSDT", "PNUT-USDT-SWAP", "PNUT", exchange.StatusTrading, 1000),
			swapTestInstrument("okx", "TESTNET", "PNUT-USDT-SWAP", "PNUT-USDT-SWAP", "PNUT", exchange.StatusLive, 1000),
		} {
			if err := tx.UpsertInstrument(rec); err != nil {
				return err
			}
		}
		return nil
	}))

	// 预热缓存，确认失效生效。
	cached, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, cached.Status)

	// 空列表绝不误杀。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		retired, err := tx.RetireMissingInstruments("okx", "PRODUCTION", "swap", nil, 2000)
		require.NoError(t, err)
		require.Empty(t, retired)
		return nil
	}))
	stillLive, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, stillLive.Status)

	// 回滚时不污染缓存。
	abort := errors.New("abort")
	require.ErrorIs(t, s.Transaction(ctx, func(tx *Tx) error {
		retired, err := tx.RetireMissingInstruments("okx", "PRODUCTION", "swap", map[string]struct{}{"BTC-USDT-SWAP": {}}, 2000)
		require.NoError(t, err)
		require.Equal(t, []string{"PNUT-USDT-SWAP"}, retired)
		return abort
	}), abort)
	afterRollback, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, afterRollback.Status)

	// 正式提交：仅 okx PRODUCTION swap 中缺失的 PNUT-USDT-SWAP 变为 DELISTED。
	var retired []string
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		var retireErr error
		retired, retireErr = tx.RetireMissingInstruments("okx", "PRODUCTION", "swap", map[string]struct{}{"BTC-USDT-SWAP": {}}, 3000)
		return retireErr
	}))
	require.Equal(t, []string{"PNUT-USDT-SWAP"}, retired)

	pnut, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, pnut.Status)
	require.Equal(t, int64(3000), pnut.ExchangeUpdatedAt)

	btc, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "BTC-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, btc.Status)

	oldRec, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "OLD-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, "suspend", oldRec.Status, "已有非可交易状态原样保留")

	binanceRec, err := s.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "PNUTUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusTrading, binanceRec.Status, "其他交易所不受影响")

	testnetRec, err := s.GetInstrumentInEnvironment(ctx, "okx", "TESTNET", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, testnetRec.Status, "其他环境不受影响")
}

// MarkInstrumentDelisted 仅对可交易状态行生效并失效缓存，重复调用幂等返回 false。
func TestMarkInstrumentDelistedIsIdempotentAndInvalidatesCache(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertInstrument(swapTestInstrument("okx", "PRODUCTION", "PNUT-USDT-SWAP", "PNUT-USDT-SWAP", "PNUT", exchange.StatusLive, 1000))
	}))

	rec, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, rec.Status)

	updated, err := s.MarkInstrumentDelisted(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP", 2500)
	require.NoError(t, err)
	require.True(t, updated)

	rec, err = s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, rec.Status)
	require.Equal(t, int64(2500), rec.ExchangeUpdatedAt)

	updated, err = s.MarkInstrumentDelisted(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP", 3000)
	require.NoError(t, err)
	require.False(t, updated)
}

// 缺失数量超过分片上限（200）时能正确分批更新；updatedAt 为 0 时保留原有 c_exchange_updated_at；
// 空 scope 即使 presentSymbols 为空也必须返回参数错误。
func TestRetireMissingInstrumentsChunksOver200AndPreservesUpdatedAtWhenZero(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		_, err := tx.RetireMissingInstruments("", "PRODUCTION", "swap", nil, 0)
		require.ErrorIs(t, err, ErrInvalidRecord)
		for i := range 250 {
			base := fmt.Sprintf("COIN%03d", i)
			sym := base + "-USDT-SWAP"
			if err := tx.UpsertInstrument(swapTestInstrument("okx", "PRODUCTION", sym, sym, base, exchange.StatusLive, 1234)); err != nil {
				return err
			}
		}
		return nil
	}))

	present := make(map[string]struct{}, 5)
	for i := range 5 {
		present[fmt.Sprintf("COIN%03d-USDT-SWAP", i)] = struct{}{}
	}
	var retired []string
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		var err error
		retired, err = tx.RetireMissingInstruments("okx", "PRODUCTION", "swap", present, 0)
		return err
	}))
	require.Len(t, retired, 245)

	kept, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "COIN000-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, kept.Status)

	gone, err := s.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "COIN249-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, gone.Status)
	require.Equal(t, int64(1234), gone.ExchangeUpdatedAt, "updatedAt 为 0 时保留原有交易所更新时间")
}
