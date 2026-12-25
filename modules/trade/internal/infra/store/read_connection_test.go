package store

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

// 纯查询不占唯一的写连接：写事务进行中也能立即返回，看到的是事务之前已提交的数据。
func TestReadQueriesDoNotWaitForWriter(t *testing.T) {
	s := openTestStore(t)
	account := seedPaperSwapAccount(t, s)
	inside, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.Transaction(context.Background(), func(tx *Tx) error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	defer func() {
		close(release)
		require.NoError(t, <-done)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	space, id := account.SpaceID, account.TradingAccountID
	_, err := s.GetPaperBalanceSnapshot(ctx, space, id)
	require.NoError(t, err)
	_, err = s.PaperT1Bought(ctx, space, id, 0)
	require.NoError(t, err)
	_, err = s.PaperSwapActivity(ctx, space, id, 0)
	require.NoError(t, err)
	_, err = s.PaperOpeningEquityHoldings(ctx, space, id, "2026-12-24")
	require.NoError(t, err)
	_, _, err = s.GetPosition(ctx, space, id, exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), "NET")
	require.NoError(t, err)
	_, err = s.GetInstrumentByIDForAccount(ctx, space, id, "NONE")
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}
