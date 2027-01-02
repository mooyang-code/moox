package klinecheck

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"github.com/stretchr/testify/require"
)

// 夹具的“现在”正好是整分钟（1m 收线）：带 1m 避让的作业这一轮不认领，豁免的作业照常认领。
func TestTickSkipsJobsInsideAvoidWindow(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour), Avoid: "1m"}, store.BackfillSourceManual)
	require.NoError(t, err)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Empty(t, invoker.events, "窗口内不认领")
	require.Contains(t, backfiller.avoidWakeAt, "crypto", "窗口结束时安排再认领")
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillQueued, status.Job.Status)
	require.Equal(t, "1m", status.Job.Avoid)

	_, _, err = backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}, store.BackfillSourceAuto)
	require.NoError(t, err)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Len(t, invoker.events, 1, "豁免的作业照常认领")
}

func TestJobAvoidAutoFollowsRunningStrategies(t *testing.T) {
	backfiller := &Backfiller{}
	job := store.BackfillJob{Avoid: avoidwindow.Auto}
	require.True(t, backfiller.jobAvoid(job).Empty(), "还没算出正在运行的策略：不避让")
	spec, err := avoidwindow.Parse("5m")
	require.NoError(t, err)
	backfiller.SetRunningAvoid(spec)
	require.Equal(t, "5m", backfiller.jobAvoid(job).String())
	require.True(t, backfiller.jobAvoid(store.BackfillJob{}).Empty(), "空表示豁免")
}
