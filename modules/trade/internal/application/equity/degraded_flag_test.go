package equity

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func latestPoint(t *testing.T, tradeStore *store.Store) store.EquityPointRecord {
	t.Helper()
	points, err := allLogicalEquityPoints(tradeStore)
	require.NoError(t, err)
	require.NotEmpty(t, points)
	return points[len(points)-1]
}

// 权益点的降级标记：按 0 计、按最近成交价计记 1；用不超龄的最后已知价顶上的不记。
func TestSampleAccountMarksDegradedPoints(t *testing.T) {
	tradeStore := seedDelistingAccount(t, "TRADING")
	adapter := &delistingPriceAdapter{at: time.UnixMilli(sourceMillisDegraded + 1)}
	now := time.UnixMilli(sourceMillisDegraded + 2)
	service := &Service{Store: tradeStore, Adapters: equityTestAdapters{adapter: adapter}, Now: func() time.Time { return now }}
	require.NoError(t, service.SampleAccount(context.Background(), "account-1"))
	require.False(t, latestPoint(t, tradeStore).Degraded)

	// DEAD 下架但最后已知价还没超龄：不算降级。
	adapter.delisted = true
	require.NoError(t, service.SampleAccount(context.Background(), "account-1"))
	require.False(t, latestPoint(t, tradeStore).Degraded)

	// 没有最后已知价时 DEAD 按 0 计：记降级。
	fresh := &Service{Store: tradeStore, Adapters: equityTestAdapters{adapter: adapter}, Now: func() time.Time { return now }}
	require.NoError(t, fresh.SampleAccount(context.Background(), "account-1"))
	require.True(t, latestPoint(t, tradeStore).Degraded)

	// 恢复报价后同一分钟桶覆盖回未降级。
	adapter.delisted = false
	require.NoError(t, service.SampleAccount(context.Background(), "account-1"))
	require.False(t, latestPoint(t, tradeStore).Degraded)
}

func TestSampleAccountMarksLastFillValuationDegraded(t *testing.T) {
	tradeStore := seedDelistingAccount(t, "BREAK")
	haltFill(t, tradeStore)
	adapter := &delistingPriceAdapter{at: time.UnixMilli(sourceMillisDegraded + 1)}
	service := &Service{Store: tradeStore, Adapters: equityTestAdapters{adapter: adapter}, Now: func() time.Time { return time.UnixMilli(sourceMillisDegraded + 2) }}
	require.NoError(t, service.SampleAccount(context.Background(), "account-1"))
	require.True(t, latestPoint(t, tradeStore).Degraded, "停止交易的资产按最近成交价计")
}
