package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/stretchr/testify/require"
)

type fakePlanGateway struct {
	mu      sync.Mutex
	failErr error
	reports []*pb.ReportStreamPeriodsReq
	onCall  func()
}

func (g *fakePlanGateway) Invoke(_ context.Context, service, method string, request, response any) error {
	g.mu.Lock()
	failErr := g.failErr
	onCall := g.onCall
	if service == StreamCollectorService && method == "ReportStreamPeriods" {
		req := request.(*pb.ReportStreamPeriodsReq)
		if failErr == nil {
			g.reports = append(g.reports, req)
		}
		if rsp, ok := response.(*pb.ReportStreamPeriodsRsp); ok {
			rsp.RetInfo = &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}
		}
	}
	g.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	return failErr
}

func (g *fakePlanGateway) setFail(err error) {
	g.mu.Lock()
	g.failErr = err
	g.mu.Unlock()
}

func (g *fakePlanGateway) allReports() []*pb.ReportStreamPeriodsReq {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]*pb.ReportStreamPeriodsReq, len(g.reports))
	copy(out, g.reports)
	return out
}

func sampleFundingFix(symbol string, hour, updatedAt time.Time, oldVal, newVal float64) marketfetch.FundingFix {
	return marketfetch.FundingFix{
		Market:         "binance-swap",
		ProviderSymbol: symbol,
		Hour:           hour,
		UpdatedAt:      updatedAt,
		OldValue:       oldVal,
		NewValue:       newVal,
	}
}

// 只有资金费更正、没有周期统计和疑似下架时，Agent.flush 仍会上报（覆盖纯 local 拉取模式）。
func TestAgentFlushReportsFundingFixesWithoutStatsOrSuspects(t *testing.T) {
	gw := &fakePlanGateway{}
	client := &PlanClient{Gateway: gw, SpaceID: "crypto", InstanceID: "hk-1"}
	agent := NewAgent(client, nil, nil)

	// 全部为空时不发起 RPC。
	agent.flush(context.Background())
	require.Empty(t, gw.allReports())

	hour := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	updatedAt := hour.Add(55 * time.Minute)
	agent.CollectFundingFix(sampleFundingFix("BTCUSDT", hour, updatedAt, 0, 0.00012))
	agent.flush(context.Background())

	reports := gw.allReports()
	require.Len(t, reports, 1)
	require.Empty(t, reports[0].GetPeriods())
	require.Empty(t, reports[0].GetSuspects())
	require.Len(t, reports[0].GetFundingFixes(), 1)
	got := reports[0].GetFundingFixes()[0]
	require.Equal(t, "binance-swap", got.GetMarket())
	require.Equal(t, "BTCUSDT", got.GetProviderSymbol())
	require.Equal(t, hour.UnixMilli(), got.GetHour())
	require.Equal(t, updatedAt.UnixMilli(), got.GetUpdatedAt())
	require.InDelta(t, 0.0, got.GetOldValue(), 1e-15)
	require.InDelta(t, 0.00012, got.GetNewValue(), 1e-15)

	// 上报成功后清空缓冲，再次 flush 不重复发送。
	agent.flush(context.Background())
	require.Len(t, gw.allReports(), 1)
}

// 上报失败时把本次未发送成功的更正放回队列头（维持先后顺序），下次成功时一并上报。
func TestAgentFlushRequeuesFundingFixesOnFailureInOrder(t *testing.T) {
	gw := &fakePlanGateway{failErr: errors.New("gateway down")}
	client := &PlanClient{Gateway: gw, SpaceID: "crypto", InstanceID: "hk-1"}
	agent := NewAgent(client, nil, nil)

	hour := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	updatedAt := hour.Add(55 * time.Minute)
	agent.CollectFundingFix(sampleFundingFix("BTCUSDT", hour, updatedAt, 0, 0.0001))
	agent.CollectFundingFix(sampleFundingFix("ETHUSDT", hour, updatedAt, 0, 0.0002))

	// 模拟上报在途期间又有新更正到达，验证放回顺序（旧在前、新在后）。
	var once sync.Once
	gw.onCall = func() {
		once.Do(func() {
			agent.CollectFundingFix(sampleFundingFix("SOLUSDT", hour, updatedAt, 0, 0.0003))
		})
	}
	agent.flush(context.Background())
	require.Empty(t, gw.allReports(), "上报失败未落到服务端")

	gw.setFail(nil)
	gw.onCall = nil
	agent.flush(context.Background())

	reports := gw.allReports()
	require.Len(t, reports, 1)
	fixes := reports[0].GetFundingFixes()
	require.Len(t, fixes, 3)
	require.Equal(t, "BTCUSDT", fixes[0].GetProviderSymbol())
	require.Equal(t, "ETHUSDT", fixes[1].GetProviderSymbol())
	require.Equal(t, "SOLUSDT", fixes[2].GetProviderSymbol())
}

// 更正缓冲超过 1000 条（含写入溢出与失败放回溢出）时丢弃最旧记录、保留最新的 1000 条且维持顺序。
func TestAgentFundingFixesBufferDropsOldestAbove1000(t *testing.T) {
	gw := &fakePlanGateway{}
	client := &PlanClient{Gateway: gw, SpaceID: "crypto", InstanceID: "hk-1"}
	agent := NewAgent(client, nil, nil)

	hour := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	updatedAt := hour.Add(55 * time.Minute)

	// 1. 直接写入 1005 条：丢最旧 5 条（SYM-0000..SYM-0004），留 SYM-0005..SYM-1004。
	for i := 0; i < maxBufferedFundingFixes+5; i++ {
		agent.CollectFundingFix(sampleFundingFix(fmt.Sprintf("SYM-%04d", i), hour, updatedAt, 0, float64(i+1)*1e-6))
	}
	// 2. 令本次 flush 失败，且在途新写入 10 条（SYM-1005..SYM-1014）：合并 1010 条后应再丢最旧 10 条，留 SYM-0015..SYM-1014。
	gw.setFail(errors.New("temporary error"))
	var once sync.Once
	gw.onCall = func() {
		once.Do(func() {
			for i := maxBufferedFundingFixes + 5; i < maxBufferedFundingFixes+15; i++ {
				agent.CollectFundingFix(sampleFundingFix(fmt.Sprintf("SYM-%04d", i), hour, updatedAt, 0, float64(i+1)*1e-6))
			}
		})
	}
	agent.flush(context.Background())
	require.Empty(t, gw.allReports())

	gw.setFail(nil)
	gw.onCall = nil
	agent.flush(context.Background())

	reports := gw.allReports()
	require.Len(t, reports, 1)
	fixes := reports[0].GetFundingFixes()
	require.Len(t, fixes, maxBufferedFundingFixes)
	require.Equal(t, "SYM-0015", fixes[0].GetProviderSymbol())
	require.Equal(t, fmt.Sprintf("SYM-%04d", maxBufferedFundingFixes+14), fixes[maxBufferedFundingFixes-1].GetProviderSymbol())
}

type scriptedFundingSource struct {
	mu    sync.Mutex
	rates []marketdata.FundingRate
	calls int
}

func (s *scriptedFundingSource) FundingRates(_ context.Context, _ string, _, _ time.Time) ([]marketdata.FundingRate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	out := make([]marketdata.FundingRate, len(s.rates))
	copy(out, s.rates)
	return out, nil
}

func (s *scriptedFundingSource) setRates(rates []marketdata.FundingRate) {
	s.mu.Lock()
	s.rates = rates
	s.mu.Unlock()
}

func (s *scriptedFundingSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type localFundingClock struct{ clock *FakeClock }

func (c localFundingClock) Now() time.Time { return c.clock.Now() }
func (c localFundingClock) AfterFunc(d time.Duration, f func()) func() bool {
	return c.clock.AfterFunc(d, f).Stop
}

// 纯 local 模式（无推送连接、无周期统计）：Runtime.Apply 启用资金费缓存后，H+55m 复核发现更正，
// 经回调进入 Agent 并由 flush 上报至 Collector。
func TestLocalModeRuntimePipesFundingFixToAgentFlush(t *testing.T) {
	hour := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	clock := NewFakeClock(hour.Add(3 * time.Minute))
	source := &scriptedFundingSource{}
	cache := marketfetch.NewFundingCache(source, localFundingClock{clock})
	cache.SetMarket("binance-swap")

	runtime := NewRuntime(RuntimeConfig{
		Clock:      clock,
		SpaceID:    "crypto",
		Providers:  map[string]Provider{},
		FundingFor: func(marketfetch.PlanMarket) *marketfetch.FundingCache { return cache },
	})
	gw := &fakePlanGateway{}
	agent := NewAgent(&PlanClient{Gateway: gw, SpaceID: "crypto", InstanceID: "hk-local"}, runtime, nil)

	localPlan := &marketfetch.Plan{
		V:        1,
		Executor: marketfetch.PlanExecutorLocal,
		Fetch:    marketfetch.PlanFetch{Concurrency: 1},
		Market:   marketfetch.PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"},
		Datasets: []marketfetch.PlanDataset{{
			DatasetID:    "ds_15m",
			Frequency:    "15m",
			LatenessS:    20,
			OutputFields: []string{"close", domain.FieldFundingRate},
			Copies:       []marketfetch.PlanCopy{{From: hour.Add(-time.Hour).Unix(), Hash: "h", Count: 1, Subjects: []marketfetch.PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
		}},
	}
	require.NoError(t, runtime.Apply([]PlanItem{{Name: "local-crypto-binance-swap", Executor: marketfetch.PlanExecutorLocal, Market: "binance-swap", Plan: localPlan}}))
	// Activate(1h) 取 07:00 与 08:00 两个槽，首次都为空（结算 0）。
	require.Eventually(t, func() bool { return source.count() == 2 }, time.Second, time.Millisecond)

	// H+55m（08:55）晚公布记录出现：BTCUSDT 在 08:00 结算 0.00025。
	source.setRates([]marketdata.FundingRate{{ProviderSymbol: "BTCUSDT", FundingTime: hour, Rate: 0.00025}})
	clock.Advance(52 * time.Minute)
	require.Eventually(t, func() bool { return source.count() == 3 }, time.Second, time.Millisecond)

	require.Eventually(t, func() bool {
		agent.flush(context.Background())
		return len(gw.allReports()) == 1
	}, time.Second, 5*time.Millisecond)

	reports := gw.allReports()
	require.Len(t, reports[0].GetFundingFixes(), 1)
	fix := reports[0].GetFundingFixes()[0]
	require.Equal(t, "binance-swap", fix.GetMarket())
	require.Equal(t, "BTCUSDT", fix.GetProviderSymbol())
	require.Equal(t, hour.UnixMilli(), fix.GetHour())
	require.Equal(t, hour.Add(55*time.Minute).UnixMilli(), fix.GetUpdatedAt())
	require.InDelta(t, 0.0, fix.GetOldValue(), 1e-15)
	require.InDelta(t, 0.00025, fix.GetNewValue(), 1e-15)
}
