package localexec

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	marketserverless "github.com/mooyang-code/moox/modules/collector/internal/serverless/market_data"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/stretchr/testify/require"
)

// traceHandler 记下每次执行时上下文里的链路号。
func traceHandler(traces *[]string, mu *sync.Mutex) func() *marketfetch.Handler {
	return func() *marketfetch.Handler {
		return &marketfetch.Handler{
			NewStorage: func() (marketfetch.Storage, error) { return nopStorage{}, nil },
			Execute: func(ctx context.Context, request marketfetch.Request, _ marketfetch.Storage) (*marketfetch.BatchCompleted, error) {
				mu.Lock()
				*traces = append(*traces, tracecontext.FromContext(ctx))
				mu.Unlock()
				return &marketfetch.BatchCompleted{BatchID: request.BatchID, Status: "succeeded"}, nil
			},
		}
	}
}

// 执行端的链路号：上下文已有号就沿用，不被请求的 request_id 覆盖；没有号时用 request_id（补采时就是块 ID）。
func TestMarketFetchEntriesKeepUpstreamTraceThenUseRequestID(t *testing.T) {
	var mu sync.Mutex
	var traces []string
	t.Setenv("MOOX_SPACE_ID", "crypto")
	t.Setenv("MOOX_SCF_FUNCTION_NAME", FunctionName("crypto"))
	cloud := &marketserverless.Handler{NewMarketFetch: traceHandler(&traces, &mu)}
	_, err := cloud.HandleRequest(context.Background(), backfillEvent(t))
	require.NoError(t, err)
	_, err = cloud.HandleRequest(tracecontext.Start(context.Background(), "upstream-1"), backfillEvent(t))
	require.NoError(t, err)

	t.Setenv("MOOX_SPACE_ID", "")
	executor := New([]string{"crypto"}, 2, traceHandler(&traces, &mu))
	rsp, err := executor.Invoke(tracecontext.Start(context.Background(), "bf|1"), &pb.InvokeMarketFetchReq{SpaceId: "crypto", Event: backfillEvent(t)})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, []string{"bf|1", "upstream-1", "bf|1"}, traces)
}

// 本地定时拉取一个市场的一次拉取是一轮：号就是拼出的 RequestID，切开的几次请求共用它。
func TestSchedulerRunUsesRequestIDAsTraceID(t *testing.T) {
	var mu sync.Mutex
	var traces []string
	executor := New([]string{"crypto"}, 2, traceHandler(&traces, &mu))
	subjects := make([]marketfetch.PlanSubject, 0, 250)
	for i := 0; i < 250; i++ {
		subjects = append(subjects, marketfetch.PlanSubject{ID: "S" + string(rune('A'+i/26%26)) + string(rune('A'+i%26)) + "-USDT", Index: uint32(i)})
	}
	plan := &marketfetch.Plan{V: 1, Executor: marketfetch.PlanExecutorLocal, Fetch: marketfetch.PlanFetch{Concurrency: 8},
		Market:   marketfetch.PlanMarket{MarketID: "crypto", InstrumentType: "spot", Provider: "binance", SourceID: "spot_http", MarketType: "spot"},
		Datasets: []marketfetch.PlanDataset{{DatasetID: "bars_1m", Frequency: "1m", LatenessS: 600, Copies: []marketfetch.PlanCopy{{From: 1000, Hash: "h", Count: 250, Subjects: subjects}}}}}
	require.NoError(t, plan.Validate())
	scheduled := time.Now().UTC().Truncate(time.Minute)
	NewScheduler(executor, "crypto").run(context.Background(), "local-crypto-binance-spot", plan, scheduled)
	want := "local-crypto-binance-spot-" + scheduled.Format("200601021504")
	require.Equal(t, []string{want, want}, traces, "250 个标的切成两次请求，共用这一轮的号")
}
