package localexec

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/stream"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/stretchr/testify/require"
)

// 本地定时拉取只取 local 项，按计划构造与 SCF 相同的周期提交请求；一个市场的全部标的超过单次上限时切开执行；不占补采的并发名额。
func TestSchedulerRunsLocalPlansWithoutProcessEnvironment(t *testing.T) {
	var mu sync.Mutex
	var observed []marketfetch.Request
	executor := New([]string{"crypto"}, 2, recordingHandler(&observed, &mu))
	scheduler := NewScheduler(executor, "crypto")
	subjects := make([]marketfetch.PlanSubject, 0, 250)
	for i := 0; i < 250; i++ {
		subjects = append(subjects, marketfetch.PlanSubject{ID: "S" + string(rune('A'+i/26%26)) + string(rune('A'+i%26)) + "-USDT", Index: uint32(i)})
	}
	plan := &marketfetch.Plan{V: 1, Executor: marketfetch.PlanExecutorLocal, Fetch: marketfetch.PlanFetch{Concurrency: 8},
		Market:   marketfetch.PlanMarket{MarketID: "crypto", InstrumentType: "spot", Provider: "binance", SourceID: "spot_http", MarketType: "spot"},
		Datasets: []marketfetch.PlanDataset{{DatasetID: "bars_1m", Frequency: "1m", LatenessS: 600, Copies: []marketfetch.PlanCopy{{From: 1000, Hash: "h", Count: 250, Subjects: subjects}}}}}
	require.NoError(t, plan.Validate())
	scheduler.Apply([]stream.PlanItem{{Executor: marketfetch.PlanExecutorStreaming, Plan: plan}, {Executor: marketfetch.PlanExecutorLocal, Plan: plan}})
	require.Len(t, scheduler.plans, 1)

	t.Setenv("MOOX_SPACE_ID", "")
	// 补采占满全部名额时，定时拉取照样执行，不排在补采后面。
	for range cap(executor.slots) {
		executor.slots <- struct{}{}
	}
	scheduled := time.Now().UTC().Truncate(time.Minute)
	response, err := executor.RunPlan(context.Background(), "crypto", plan, marketfetch.PlanRun{RequestID: "r", FunctionName: FunctionName("crypto") + "-spot", Scheduled: scheduled, Entry: scheduled})
	require.NoError(t, err)
	require.True(t, response.Success, response.Message)
	require.Len(t, observed, 2, "250 个标的切成两次请求")
	require.Len(t, observed[0].Items, marketfetch.MaxPlanItems)
	require.Len(t, observed[1].Items, 50)
	require.True(t, observed[0].RequirePeriodCommit)
	require.Len(t, observed[1].Targets, 50, "目标随条目切开")
}

// 本地执行端（RunPlan 与 Invoke）自动放行调用方预算（allowed_lateness_seconds > 60s 与补采 90s），不被 SCF 60 秒上限截断。
func TestLocalExecutorRespectsParentDeadlineAboveSCFCap(t *testing.T) {
	t.Setenv("MOOX_FETCH_TIMEOUT_SECONDS", "")
	var observedBudget time.Duration
	executor := New([]string{"crypto"}, 2, func() *marketfetch.Handler {
		return &marketfetch.Handler{
			NewStorage: func() (marketfetch.Storage, error) { return nopStorage{}, nil },
			Execute: func(ctx context.Context, _ marketfetch.Request, _ marketfetch.Storage) (*marketfetch.BatchCompleted, error) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				observedBudget = time.Until(deadline)
				return &marketfetch.BatchCompleted{Status: "succeeded"}, nil
			},
		}
	})
	scheduled := time.Now().UTC().Truncate(time.Minute)
	plan := &marketfetch.Plan{
		V: 1, Executor: marketfetch.PlanExecutorLocal,
		Fetch:  marketfetch.PlanFetch{Concurrency: 2},
		Market: marketfetch.PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"},
		Datasets: []marketfetch.PlanDataset{{
			DatasetID: "bars_oi_1m", Frequency: "1m", LatenessS: 300,
			Copies: []marketfetch.PlanCopy{{From: 1000, Hash: "h", Count: 1, Subjects: []marketfetch.PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
		}},
	}
	rsp, err := executor.RunPlan(context.Background(), "crypto", plan, marketfetch.PlanRun{
		RequestID: "r-local-budget", FunctionName: FunctionName("crypto") + "-binance-swap",
		Scheduled: scheduled, Entry: scheduled,
	})
	require.NoError(t, err)
	require.True(t, rsp.Success)
	require.Greater(t, observedBudget, 180*time.Second, "localexec.RunPlan 必须沿用 LatenessS=300s，不得被 60s 截断")

	// 本地补采 Invoke 传入 90s 超时上下文时，同样不被 SCF 60s 上限截断。
	observedBudget = 0
	bfCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	bfRsp, err := executor.Invoke(bfCtx, &pb.InvokeMarketFetchReq{SpaceId: "crypto", Event: backfillEvent(t)})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, bfRsp.GetRetInfo().GetCode())
	require.Greater(t, observedBudget, 75*time.Second, "localexec.Invoke 必须沿用补采 90s 截止时间，不得被 60s 截断")
}
