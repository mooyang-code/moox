package bootstrap

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/stretchr/testify/require"
)

// 补采执行端看任务的采集方式；任务已删除、只保留了数据时按空间的默认采集方式，crypto 默认推送，补采走本地执行端。
func TestBackfillExecutorFollowsTheTaskOrTheSpaceDefault(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "spot-scf", TaskName: "spot-scf", DataType: domain.DataTypeKline, Ingest: domain.IngestSCF, Enabled: true,
		CollectParams: `{"frequency":"1m"}`, ResultDatasetID: "ds_scf",
	}))
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "swap-funding-scf", TaskName: "swap-funding-scf", DataType: domain.DataTypeKline, Ingest: domain.IngestSCF, Enabled: true,
		CollectParams: `{"frequency":"15m","output_fields":["close","funding_rate"]}`, ResultDatasetID: "ds_funding_scf",
	}))
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "swap-funding-count-scf", TaskName: "swap-funding-count-scf", DataType: domain.DataTypeKline, Ingest: domain.IngestSCF, Enabled: true,
		CollectParams: `{"frequency":"1h","output_fields":["close","funding_count"]}`, ResultDatasetID: "ds_funding_count_scf",
	}))
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "swap-oi-scf", TaskName: "swap-oi-scf", DataType: domain.DataTypeKline, Ingest: domain.IngestSCF, Enabled: true,
		CollectParams: `{"frequency":"1h","output_fields":["close","open_interest"]}`, ResultDatasetID: "ds_oi_scf",
	}))
	executor := backfillExecutor(db.Tasks(), markets.DefaultIngest)

	for _, item := range []struct{ space, dataset, want, why string }{
		{"crypto", "ds_scf", marketfetch.PlanExecutorSCF, "任务写明 scf"},
		{"crypto", "ds_funding_scf", marketfetch.PlanExecutorLocal, "选了 funding_rate 固定走本地执行端"},
		{"crypto", "ds_funding_count_scf", marketfetch.PlanExecutorLocal, "仅选 funding_count 同样固定走本地执行端"},
		{"crypto", "ds_oi_scf", marketfetch.PlanExecutorLocal, "选了 open_interest 同样固定走本地执行端"},
		{"crypto", "ds_deleted", marketfetch.PlanExecutorLocal, "任务已删除：crypto 默认推送"},
		{"stockcn", "ds_deleted", marketfetch.PlanExecutorSCF, "任务已删除：A 股默认云函数"},
	} {
		got, err := executor(ctx, item.space, item.dataset)
		require.NoError(t, err)
		require.Equal(t, item.want, got, item.why)
	}
}

type stubFundingFixSubmitter struct {
	calls  atomic.Int32
	result []string
}

func (s *stubFundingFixSubmitter) SubmitFundingFixes(_ context.Context, _ string, _ []marketfetch.FundingFix) ([]string, error) {
	s.calls.Add(1)
	return s.result, nil
}

// 资金费更正回调在模块暂停或空间手工暂停时不建作业、不唤醒；正常运行时提交建作业并立刻唤醒补采循环。
func TestFundingFixHandlerRespectsPauseAndWakesBackfills(t *testing.T) {
	life, _, db := newLifecycleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	process := &Runtime{ctx: ctx, cancel: cancel}
	submitter := &stubFundingFixSubmitter{result: []string{"job-1"}}
	var woke atomic.Int32
	handler := newFundingFixHandler(life, db.FetchPlans(), process, submitter, func() { woke.Add(1) })

	fixes := []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT",
		Hour: time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 10, 21, 8, 55, 0, 0, time.UTC),
	}}

	// 1. 模块暂停时不建作业。
	_, err := life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause, PauseKind: lifecycle.PauseSystem})
	require.NoError(t, err)
	handler("crypto", fixes)
	process.workers.Wait()
	require.Zero(t, submitter.calls.Load())
	require.Zero(t, woke.Load())

	_, err = life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdResume})
	require.NoError(t, err)

	// 2. 空间手工暂停时不建作业。
	require.NoError(t, db.FetchPlans().SetPaused(ctx, "crypto", true))
	handler("crypto", fixes)
	process.workers.Wait()
	require.Zero(t, submitter.calls.Load())
	require.Zero(t, woke.Load())

	// 3. 正常运行且建出作业后立刻唤醒补采循环。
	require.NoError(t, db.FetchPlans().SetPaused(ctx, "crypto", false))
	handler("crypto", fixes)
	process.workers.Wait()
	require.EqualValues(t, 1, submitter.calls.Load())
	require.EqualValues(t, 1, woke.Load())
}
