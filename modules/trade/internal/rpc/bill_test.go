package rpc

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
)

type billAdapter struct {
	execution.ExecutionAdapter
	supported bool
	query     exchange.BillQuery
}

func (a *billAdapter) Supports(capability string) bool {
	return capability == execution.CapabilityBills && a.supported
}
func (a *billAdapter) ListBills(_ context.Context, query exchange.BillQuery) (exchange.BillPage, error) {
	a.query = query
	return exchange.BillPage{HasMore: true, Entries: []exchange.BillEntry{{
		ID: "1:FUNDING_FEE", Time: time.UnixMilli(1_000), Type: exchange.BillFundingFee, ExchangeType: "FUNDING_FEE",
		Asset: "USDT", Amount: shared.MustDecimal("-0.3"), ExchangeSymbol: "BTCUSDT",
	}}}, nil
}

type adapterMap map[string]execution.ExecutionAdapter

func (m adapterMap) Adapter(id string) (execution.ExecutionAdapter, error) {
	if adapter, ok := m[id]; ok {
		return adapter, nil
	}
	return nil, errors.New("no session")
}

func billServer(t *testing.T, adapters adapterMap) *ConsoleServer {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tradeStore.Close() })
	if err := tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "paper", Exchange: "binance", Markets: []string{"swap"},
			ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
		})
	}); err != nil {
		t.Fatal(err)
	}
	return &ConsoleServer{Store: tradeStore, Adapters: adapters}
}

func TestListAccountBillsDefaultsAndMapping(t *testing.T) {
	adapter := &billAdapter{supported: true}
	server := billServer(t, adapterMap{"account-1": adapter})
	rsp, err := server.ListAccountBills(spacecontext.WithSpaceID(context.Background(), "space-1"),
		&tradepb.ListAccountBillsReq{TradingAccountId: "account-1"})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetRetInfo().GetCode() != tradepb.ErrorCode_SUCCESS || !rsp.GetHasMore() || len(rsp.GetEntries()) != 1 {
		t.Fatalf("rsp = %+v", rsp)
	}
	entry := rsp.GetEntries()[0]
	if entry.GetType() != "FUNDING_FEE" || entry.GetAmount() != "-0.3" || entry.GetTime() != 1_000 {
		t.Fatalf("entry = %+v", entry)
	}
	if adapter.query.Limit != defaultBillLimit || adapter.query.End.Sub(adapter.query.Start) != defaultBillWindow {
		t.Fatalf("query = %+v", adapter.query)
	}
}

func TestListAccountBillsUnsupportedAndUnavailable(t *testing.T) {
	for name, adapters := range map[string]adapterMap{
		"unsupported": {"account-1": &billAdapter{supported: false}},
		"no session":  {},
	} {
		server := billServer(t, adapters)
		rsp, _ := server.ListAccountBills(spacecontext.WithSpaceID(context.Background(), "space-1"),
			&tradepb.ListAccountBillsReq{TradingAccountId: "account-1"})
		if rsp.GetRetInfo().GetCode() != tradepb.ErrorCode_INVALID_PARAM {
			t.Fatalf("%s: rsp = %+v", name, rsp)
		}
	}
	// 其他空间的账户查不到。
	server := billServer(t, adapterMap{"account-1": &billAdapter{supported: true}})
	rsp, _ := server.ListAccountBills(spacecontext.WithSpaceID(context.Background(), "space-2"),
		&tradepb.ListAccountBillsReq{TradingAccountId: "account-1"})
	if rsp.GetRetInfo().GetCode() != tradepb.ErrorCode_NOT_FOUND {
		t.Fatalf("other space rsp = %+v", rsp)
	}
}

func TestBillsCapabilityOnlyFalseWhenExchangeHasNoBills(t *testing.T) {
	if billCapability(nil) != true || billCapability(errBillUnavailable) != true || billCapability(errServiceUnavailable) != true {
		t.Fatal("没有错误、会话未就绪、服务不可用都不算不支持流水")
	}
	if billCapability(errBillUnsupported) {
		t.Fatal("交易所没有流水接口时应该是不支持")
	}
}

func TestGetExecutionCapabilitiesBillsFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		adapters adapterMap
		want     bool
	}{
		"支持":          {adapterMap{"account-1": &billAdapter{supported: true}}, true},
		"交易所没有流水接口":   {adapterMap{"account-1": &billAdapter{supported: false}}, false},
		"会话还没建立不算不支持": {adapterMap{}, true},
	} {
		server := billServer(t, tc.adapters)
		registry := execution.NewRegistry()
		registry.Register(execution.ExchangeDescriptor{Exchange: exchange.ExchangeBinance, OrderTypes: testDescriptor.OrderTypes}, func(exchange.AccountConfig) (execution.PublicMarketData, error) {
			return nil, nil
		}, nil)
		server.Exchanges = registry
		rsp, err := server.GetExecutionCapabilities(spacecontext.WithSpaceID(context.Background(), "space-1"),
			&tradepb.GetExecutionCapabilitiesReq{TradingAccountId: "account-1"})
		if err != nil {
			t.Fatal(err)
		}
		if got := rsp.GetCapabilities().GetBills(); got != tc.want {
			t.Fatalf("%s: bills = %v, want %v", name, got, tc.want)
		}
	}
}
