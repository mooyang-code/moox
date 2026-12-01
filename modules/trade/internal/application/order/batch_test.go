package order

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type batchAdapterSource struct{ adapter execution.ExecutionAdapter }

func (s batchAdapterSource) Adapter(string) (execution.ExecutionAdapter, error) {
	return s.adapter, nil
}

// barrierAdapter 等到同一批的请求全部到齐才返回：串行发送时第一个请求会一直等到超时。
type barrierAdapter struct {
	*adapterStub
	mu          sync.Mutex
	want        int
	calls       int
	inFlight    int
	maxInFlight int
	ready       chan struct{}
	errs        map[string]error
	status      exchange.OrderStatus
}

func (a *barrierAdapter) PlaceOrder(_ context.Context, request exchange.OrderRequest) (exchange.Order, error) {
	a.mu.Lock()
	a.calls++
	a.inFlight++
	if a.inFlight > a.maxInFlight {
		a.maxInFlight = a.inFlight
	}
	if a.calls == a.want {
		close(a.ready)
	}
	a.mu.Unlock()
	select {
	case <-a.ready:
	case <-time.After(2 * time.Second):
	}
	a.mu.Lock()
	a.inFlight--
	err := a.errs[request.ClientOrderID]
	a.mu.Unlock()
	if err != nil {
		return exchange.Order{}, err
	}
	status := a.status
	if status == "" {
		status = exchange.OrderStatusOpen
	}
	return exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "exchange-" + request.ClientOrderID, Status: status}, nil
}

func batchService(t *testing.T, count int) (*Service, *barrierAdapter, []string) {
	t.Helper()
	service, _, stub := newTestService(t)
	adapter := &barrierAdapter{adapterStub: stub, want: count, ready: make(chan struct{}), errs: map[string]error{}}
	service.Adapters = batchAdapterSource{adapter: adapter}
	next := 0
	service.NewOrderID = func() string { next++; return fmt.Sprintf("order-%d", next) }
	ids := make([]string, 0, count)
	for index := 0; index < count; index++ {
		spec := testSpec(service.now())
		spec.ClientOrderID = fmt.Sprintf("client-%d", index)
		placed, err := service.Place(context.Background(), "space-1", spec)
		require.NoError(t, err)
		ids = append(ids, string(placed.ID))
	}
	return service, adapter, ids
}

// 一批子单并发发往交易所，账户锁不跨请求。
func TestSubmitBatchSendsConcurrently(t *testing.T) {
	service, adapter, ids := batchService(t, 3)
	results, err := service.SubmitBatch(context.Background(), "space-1", ids)
	require.NoError(t, err)
	require.Len(t, results, 3)
	for _, result := range results {
		require.NoError(t, result.Err)
		require.Equal(t, orderdomain.Open, result.Order.State)
	}
	require.Equal(t, 3, adapter.maxInFlight)
}

// 部分拒单、部分限流、部分结果未知：各自只影响自己那一笔。
func TestSubmitBatchIsolatesPerOrderOutcomes(t *testing.T) {
	service, adapter, ids := batchService(t, 4)
	adapter.errs["client-1"] = &exchange.Error{Kind: exchange.ErrorRejected}
	adapter.errs["client-2"] = &exchange.Error{Kind: exchange.ErrorOrderRateLimited}
	adapter.errs["client-3"] = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	results, err := service.SubmitBatch(context.Background(), "space-1", ids)
	require.NoError(t, err)
	states := map[string]orderdomain.State{}
	for _, result := range results {
		states[result.OrderID] = result.Order.State
	}
	require.Equal(t, orderdomain.Open, states[ids[0]])
	require.Equal(t, orderdomain.Rejected, states[ids[1]])
	require.Equal(t, orderdomain.Pending, states[ids[2]], "限流确定未受理，回到待提交")
	require.Equal(t, orderdomain.SubmitUnknown, states[ids[3]])
	record, getErr := service.Store.GetOrder(context.Background(), "space-1", ids[2])
	require.NoError(t, getErr)
	require.Zero(t, record.SubmittedAt)
}

// 未知结果批量解析：同一订单在窗口（默认 2 分钟）内只查两次（第一次机会和窗口到期时）。
func TestResolveUnknownBatchLimitsLookups(t *testing.T) {
	service, adapter, ids := batchService(t, 1)
	adapter.errs["client-0"] = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	_, err := service.SubmitBatch(context.Background(), "space-1", ids)
	require.NoError(t, err)
	stub := adapter.adapterStub
	stub.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	base := time.Unix(1_700_000_000, 0)
	now := base
	service.Now = func() time.Time { return now }
	for range 5 {
		_, err := service.ResolveUnknownBatch(context.Background(), "space-1", ids)
		require.NoError(t, err)
		now = now.Add(time.Second)
	}
	require.Equal(t, 1, stub.getCalls)
	now = base.Add(121 * time.Second)
	_, err = service.ResolveUnknownBatch(context.Background(), "space-1", ids)
	require.NoError(t, err)
	require.Equal(t, 2, stub.getCalls)
}

// 有成交的回执由会话做防抖同步，批后不直接同步；会话不支持时才直接同步。
func TestSubmitBatchRequestsSessionSyncInsteadOfSyncing(t *testing.T) {
	for _, handled := range []bool{true, false} {
		service, adapter, ids := batchService(t, 2)
		adapter.status = exchange.OrderStatusFilled
		syncer := &syncerStub{}
		service.Syncer = syncer
		requested := 0
		service.RequestSync = func(string) bool { requested++; return handled }
		_, err := service.SubmitBatch(context.Background(), "space-1", ids)
		require.NoError(t, err)
		require.Equal(t, 1, requested, "同一账户只请求一次")
		if handled {
			require.Zero(t, syncer.calls)
		} else {
			require.Equal(t, 1, syncer.calls)
		}
	}
}

type accountEligibilityMap map[string]store.TradingAccountRecord

func (m accountEligibilityMap) ExecutionEligibility(_ context.Context, tradingAccountID string) (store.TradingAccountRecord, error) {
	return m[tradingAccountID], nil
}

type perOrderAdapter struct {
	*adapterStub
	place func(context.Context, exchange.OrderRequest) (exchange.Order, error)
}

func (a *perOrderAdapter) PlaceOrder(ctx context.Context, request exchange.OrderRequest) (exchange.Order, error) {
	return a.place(ctx, request)
}

// SubmitBatch 关准入路径必须持有对应账户的 accountLock，与 SetReady/同步等准入写入互斥。
func TestSubmitBatchCloseReadinessAcquiresAccountLock(t *testing.T) {
	ctx := context.Background()
	service, db, stub := newTestService(t)
	now := service.now()

	account1 := executableAccount(exchange.MarketTypeSpot)
	account2 := executableAccount(exchange.MarketTypeSpot)
	account2.TradingAccountID = "account-2"
	account2.Name = "secondary"
	account2.CredentialSecretID = "secret-2"
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.UpdateTradingAccountReadiness("space-1", account1.TradingAccountID, true, now.UnixMilli(), ""); err != nil {
			return err
		}
		if err := tx.CreateTradingAccount(account2); err != nil {
			return err
		}
		if err := tx.UpdateTradingAccountReadiness("space-1", account2.TradingAccountID, true, now.UnixMilli(), ""); err != nil {
			return err
		}
		if err := tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("setup")); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1",
			TradingAccountID: account2.TradingAccountID, Enabled: true, Priority: 2,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))

	service.Validator.Accounts = accountEligibilityMap{
		account1.TradingAccountID: account1,
		account2.TradingAccountID: account2,
	}
	next := 0
	service.NewOrderID = func() string { next++; return fmt.Sprintf("batch-order-%d", next) }

	spec1 := testSpec(now)
	spec1.TradingAccountID = account1.TradingAccountID
	spec1.ClientOrderID = "client-filled"
	order1, err := service.Place(ctx, "space-1", spec1)
	require.NoError(t, err)

	spec2 := testSpec(now)
	spec2.TradingAccountID = account2.TradingAccountID
	spec2.ClientOrderID = "client-open"
	order2, err := service.Place(ctx, "space-1", spec2)
	require.NoError(t, err)

	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	service.Adapters = batchAdapterSource{adapter: &perOrderAdapter{
		adapterStub: stub,
		place: func(_ context.Context, req exchange.OrderRequest) (exchange.Order, error) {
			if req.ClientOrderID == "client-filled" {
				return exchange.Order{
					Market:          exchange.MarketTypeSpot,
					ExchangeOrderID: "ex-filled",
					Status:          exchange.OrderStatusPartiallyFilled,
					FilledQuantity:  shared.MustDecimal("0.01"),
					UpdatedAt:       now,
				}, nil
			}
			close(secondStarted)
			<-releaseSecond
			return exchange.Order{
				Market:          exchange.MarketTypeSpot,
				ExchangeOrderID: "ex-open",
				Status:          exchange.OrderStatusOpen,
			}, nil
		},
	}}

	type batchOutcome struct {
		results []BatchResult
		err     error
	}
	done := make(chan batchOutcome, 1)
	go func() {
		res, submitErr := service.SubmitBatch(ctx, "space-1", []string{string(order1.ID), string(order2.ID)})
		done <- batchOutcome{results: res, err: submitErr}
	}()

	// 等第一笔带成交的订单完成回执落库（deliverSubmit 已释放 account-1 锁）且第二笔进入发送阶段。
	<-secondStarted
	require.Eventually(t, func() bool {
		rec, getErr := db.GetOrder(ctx, "space-1", string(order1.ID))
		return getErr == nil && rec.State == string(orderdomain.Open)
	}, time.Second, time.Millisecond)

	// 在整批发送结束前抢先持住 account-1 锁；此时 account-1 尚未关闭准入。
	unlockAccount1, err := db.LockTradingAccountContext(ctx, account1.TradingAccountID)
	require.NoError(t, err)
	before, err := db.GetTradingAccountByID(ctx, account1.TradingAccountID)
	require.NoError(t, err)
	require.True(t, before.Ready)

	// 放行第二笔订单，整批进入关准入阶段；因 account-1 锁被持有，必须等待而不能无锁写库。
	close(releaseSecond)
	select {
	case outcome := <-done:
		unlockAccount1()
		t.Fatalf("SubmitBatch closed readiness without waiting for accountLock: %+v", outcome)
	case <-time.After(50 * time.Millisecond):
	}
	stillHeld, err := db.GetTradingAccountByID(ctx, account1.TradingAccountID)
	require.NoError(t, err)
	require.True(t, stillHeld.Ready, "持锁期间准入不能被修改")

	// 释放 account-1 锁后，关准入继续完成。
	unlockAccount1()
	select {
	case outcome := <-done:
		require.NoError(t, outcome.err)
		require.Len(t, outcome.results, 2)
	case <-time.After(time.Second):
		t.Fatal("SubmitBatch did not finish after releasing accountLock")
	}

	after, err := db.GetTradingAccountByID(ctx, account1.TradingAccountID)
	require.NoError(t, err)
	require.False(t, after.Ready)
	require.Equal(t, fillreduce.AwaitingBalanceReason, after.LastError)
}

func TestCloseBatchAccountReadinessHonorsLockDeadline(t *testing.T) {
	ctx := context.Background()
	service, db, _ := newTestService(t)
	now := service.now()
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness("space-1", "account-1", true, now.UnixMilli(), "")
	}))

	unlock, err := db.LockTradingAccountContext(ctx, "account-1")
	require.NoError(t, err)
	defer unlock()

	shortCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	err = service.closeBatchAccountReadiness(shortCtx, "space-1", "account-1")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	after, err := db.GetTradingAccountByID(ctx, "account-1")
	require.NoError(t, err)
	require.True(t, after.Ready)
}
