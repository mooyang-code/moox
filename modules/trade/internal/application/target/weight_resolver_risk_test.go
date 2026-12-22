package target

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
)

// resolveUnderLimits 按价格 100、权益 2000 换算一份目标（权重 0.5 即 10 个币）。
func resolveUnderLimits(t *testing.T, fixture *targetFixture, targets ...*eventpb.InstrumentWeightTarget) (WeightConversion, error) {
	t.Helper()
	resolver := WeightResolver{Store: fixture.store, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return fixture.now }}
	return resolver.Resolve(context.Background(), &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-limit", LogicalAccountId: "logical-1", InstanceId: "runner-1", SessionId: "session-1", StrategyId: "strategy-1",
		BarEndTime: time.UnixMilli(1000).UnixMilli(), ValidUntil: time.UnixMilli(61000).UnixMilli(), Targets: targets,
	}, "space-1")
}

func limitTarget(instrumentID, market, weight string, hold bool) *eventpb.InstrumentWeightTarget {
	return &eventpb.InstrumentWeightTarget{InstrumentId: instrumentID, MarketType: market, TargetWeight: weight, Hold: hold}
}

// 超过单标的权重或总权重上限的目标整份拒绝；只减仓的目标不受限。
func TestWeightResolverChecksRiskLimits(t *testing.T) {
	btc := func(weight string) *eventpb.InstrumentWeightTarget {
		return limitTarget("BTC-USDT-SWAP", "swap", weight, false)
	}
	heldETH := limitTarget("ETH-USDT-SWAP", "swap", "0.4", true)
	cases := []struct {
		name     string
		limits   string
		position string
		targets  []*eventpb.InstrumentWeightTarget
		rejected string
	}{
		{name: "上限内照常换算", limits: `{"max_symbol_weight":"0.5","max_gross_weight":"0.5"}`, targets: []*eventpb.InstrumentWeightTarget{btc("0.5")}},
		{name: "单标的超限", limits: `{"max_symbol_weight":"0.3"}`, targets: []*eventpb.InstrumentWeightTarget{btc("0.5")}, rejected: "单标的权重超过上限 0.3"},
		{name: "做空超限按绝对值", limits: `{"max_symbol_weight":"0.3"}`, targets: []*eventpb.InstrumentWeightTarget{btc("-0.5")}, rejected: "单标的权重超过上限 0.3"},
		{name: "总权重算上保持标的预留", limits: `{"max_gross_weight":"0.8"}`, targets: []*eventpb.InstrumentWeightTarget{btc("0.5"), heldETH}, rejected: "总权重超过上限 0.8"},
		{name: "保持标的不按单标的上限", limits: `{"max_symbol_weight":"0.3"}`, targets: []*eventpb.InstrumentWeightTarget{btc("0.2"), heldETH}},
		{name: "超限但只减仓", limits: `{"max_gross_weight":"0.1"}`, position: "10", targets: []*eventpb.InstrumentWeightTarget{btc("0.4")}},
		{name: "超限且要加仓", limits: `{"max_gross_weight":"0.1"}`, position: "10", targets: []*eventpb.InstrumentWeightTarget{btc("0.6")}, rejected: "总权重超过上限 0.1"},
		{name: "超限且反向开仓", limits: `{"max_gross_weight":"0.1"}`, position: "10", targets: []*eventpb.InstrumentWeightTarget{btc("-0.4")}, rejected: "总权重超过上限 0.1"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			fixture := newTargetFixture(t, exchange.MarketTypeSwap)
			fixture.setRiskLimits(t, item.limits)
			if item.position != "" {
				fixture.position(t, "account-a", "BTCUSDT", item.position)
			}
			_, err := resolveUnderLimits(t, fixture, item.targets...)
			if item.rejected == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrRiskLimit)
			require.ErrorIs(t, err, ErrPermanent)
			require.Equal(t, "超过风控下单前上限："+item.rejected, err.Error())
		})
	}
}

// 现货按受管余额判断只减仓。
func TestWeightResolverRiskLimitsCountManagedSpotHoldings(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSpot)
	// 当前目标里有过这个标的，BTC 才算受管资产。
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SPOT", Quantity: "10"}})
	fixture.setBalance(t, "account-a", "BTC", "10")
	fixture.setRiskLimits(t, `{"max_symbol_weight":"0.1"}`)
	spot := func(weight string) *eventpb.InstrumentWeightTarget {
		return limitTarget("BTC-USDT-SPOT", "spot", weight, false)
	}

	_, err := resolveUnderLimits(t, fixture, spot("0.4"))
	require.NoError(t, err, "8 个不超过现有 10 个")

	_, err = resolveUnderLimits(t, fixture, spot("0.6"))
	require.ErrorIs(t, err, ErrRiskLimit)
}

// 上限读不出来时不能当成没设置：返回可重投的错误。
func TestWeightResolverRetriesWhenRiskLimitsAreUnreadable(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.setRiskLimits(t, `{"max_symbol_weight":"abc"}`)

	_, err := resolveUnderLimits(t, fixture, limitTarget("BTC-USDT-SWAP", "swap", "0.1", false))

	require.ErrorIs(t, err, store.ErrRiskLimitsUnreadable)
	require.NotErrorIs(t, err, ErrPermanent)
}
