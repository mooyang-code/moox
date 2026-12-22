package operator

import (
	"context"
	"testing"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func riskEvent(t *testing.T, fixture *operatorFixture, eventID string) {
	t.Helper()
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertRiskEvent(store.RiskEventRecord{
			SpaceID: "space-1", EventID: eventID, LogicalAccountID: "logical-1", Rule: "daily_loss_ratio", Action: "PAUSE_FLATTEN",
			Limit: "0.05", Observed: "0.1", BaseEquity: "100", NetCashflow: "0", Equity: "90", TriggeredAt: 1,
		})
	}))
}

func riskFlattenCommand() FlattenCommand {
	return FlattenCommand{
		SpaceID: "space-1", ActionID: "risk-event-1", LogicalAccountID: "logical-1",
		Reason: "亏损风控清仓：当日亏损比例", RiskEventID: "event-1",
	}
}

func TestRiskFlattenKeepsPauseAndRecordsSource(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "2")
	riskEvent(t, fixture, "event-1")
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.RiskPause("当日亏损比例达到上限"))
	}))

	result, err := fixture.service().FlattenLogicalAccount(context.Background(), riskFlattenCommand())

	require.NoError(t, err)
	require.Equal(t, store.ActionSourceRisk, result.Action.Source)
	logical, err := fixture.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, store.RiskPause("当日亏损比例达到上限"), logical.Pause(), "风控清仓不改暂停来源")

	// 工作线程续跑运行中的动作同样不写暂停。
	require.Equal(t, store.ActionStatusRunning, result.Action.Status)
	action, err := fixture.store.GetOperatorAction(context.Background(), "space-1", "risk-event-1")
	require.NoError(t, err)
	require.NoError(t, fixture.service().ResumeOperatorAction(context.Background(), action))
	logical, err = fixture.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, store.RiskPause("当日亏损比例达到上限"), logical.Pause())
}

func TestRiskFlattenStopsWhenEventReleasedOrBusy(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	riskEvent(t, fixture, "event-1")
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		_, err := tx.ReleaseRiskEvents("space-1", "logical-1", []string{"event-1"}, store.RiskReleaseUser, "恢复", 2)
		return err
	}))

	_, err := fixture.service().FlattenLogicalAccount(context.Background(), riskFlattenCommand())

	require.ErrorIs(t, err, ErrRiskEventReleased)
	_, err = fixture.store.GetOperatorAction(context.Background(), "space-1", "risk-event-1")
	require.Error(t, err, "刚解除时不登记清仓动作")

	riskEvent(t, fixture, "event-2")
	_, _, err = fixture.store.CreateOperatorAction(context.Background(), store.OperatorActionRecord{
		SpaceID: "space-1", ActionID: "manual-flatten", LogicalAccountID: "logical-1", ActionType: store.ActionFlatten,
		Reason: "人工清仓", RequestJSON: `{"logical_account_id":"logical-1"}`, Status: store.ActionStatusRunning,
	})
	require.NoError(t, err)
	command := riskFlattenCommand()
	command.ActionID, command.RiskEventID = "risk-event-2", "event-2"
	_, err = fixture.service().FlattenLogicalAccount(context.Background(), command)
	require.ErrorIs(t, err, ErrLogicalAccountBusy, "组合在做别的清仓时下一轮再发起")
}

func TestCancelOpeningOrdersOnlyCancelsManualAndSystemOpenings(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.order(t, activeOrder(fixture, "manual-open", "OPERATOR"))
	reduce := activeOrder(fixture, "manual-reduce", "OPERATOR")
	reduce.Side, reduce.ReduceOnly = "SELL", true
	fixture.order(t, reduce)
	fixture.order(t, activeOrder(fixture, "target-open", "TARGET"))

	require.NoError(t, fixture.service().CancelOpeningOrders(context.Background(), "space-1", "logical-1"))

	require.Contains(t, fixture.trace, "cancel:manual-open")
	require.NotContains(t, fixture.trace, "cancel:manual-reduce")
	require.NotContains(t, fixture.trace, "cancel:target-open")
}

// hangingCancel 模拟交易所撤单一直没有回应。
type hangingCancel struct {
	*operatorOrderStub
	calls *int
}

func (h hangingCancel) Cancel(ctx context.Context, _, _ string) (orderdomain.Order, error) {
	*h.calls++
	<-ctx.Done()
	return orderdomain.Order{}, ctx.Err()
}

func TestCancelOpeningOrdersStopsAtDeadline(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.order(t, activeOrder(fixture, "manual-1", "OPERATOR"))
	fixture.order(t, activeOrder(fixture, "manual-2", "OPERATOR"))
	service := fixture.service()
	calls := 0
	service.Orders = hangingCancel{operatorOrderStub: fixture.orders, calls: &calls}
	service.FlattenTimeout = 50 * time.Millisecond

	err := service.CancelOpeningOrders(context.Background(), "space-1", "logical-1")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "下一轮再撤")
	require.Equal(t, 1, calls, "超过期限后不再继续撤")
}
