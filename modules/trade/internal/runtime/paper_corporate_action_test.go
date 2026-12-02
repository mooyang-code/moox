package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/accountsync"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

type corporateActionAdjusterAdapter struct {
	scriptedSessionAdapter
	adjustCalls   atomic.Int32
	snapshotCalls atomic.Int32
}

func (a *corporateActionAdjusterAdapter) AdjustCorporateActions(context.Context) (int, error) {
	n := a.adjustCalls.Add(1)
	if n == 1 {
		return 0, errors.New("临时超时")
	}
	if n == 2 {
		return 1, nil
	}
	return 0, nil
}

func (a *corporateActionAdjusterAdapter) GetAccountSnapshot(ctx context.Context) (exchange.AccountSnapshot, error) {
	a.snapshotCalls.Add(1)
	return a.scriptedSessionAdapter.GetAccountSnapshot(ctx)
}

// 除权除息协程遇到错误继续重试；实际发生调整后立即触发一次账户同步，取消后干净退出。
func TestPaperCorporateActionsSurvivesErrorsAndSyncsOnAdjust(t *testing.T) {
	previous := paperCorporateActionInterval
	paperCorporateActionInterval = 10 * time.Millisecond
	t.Cleanup(func() { paperCorporateActionInterval = previous })

	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	adapter := &corporateActionAdjusterAdapter{}
	syncService := &accountsync.Service{
		Store:        tradeStore,
		Adapters:     sessionAdapterSource{adapter: adapter},
		Fills:        &fillreduce.Reducer{Store: tradeStore},
		SessionState: readySessionState(true),
	}
	session := &ExchangeSession{
		Account: account,
		Adapter: adapter,
		Sync:    syncService,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		session.runPaperCorporateActions(ctx)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for (adapter.adjustCalls.Load() < 3 || adapter.snapshotCalls.Load() < 1) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if adapter.adjustCalls.Load() < 3 {
		t.Fatalf("期望至少运行 3 轮，实际 %d", adapter.adjustCalls.Load())
	}
	if adapter.snapshotCalls.Load() != 1 {
		t.Fatalf("仅在有调整的那一轮立即同步一次，实际 snapshotCalls = %d", adapter.snapshotCalls.Load())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("取消后除权除息协程没有退出")
	}
}
