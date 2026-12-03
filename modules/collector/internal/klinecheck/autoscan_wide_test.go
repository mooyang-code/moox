package klinecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

// 全市场数据集某一根整体缺失（标的数超过旧的 2000 分块、5000 缺口上限）时，自动补采要能建出作业，
// 不能因为缺口集中在一个时刻、缩小时间窗口也分不开而永久卡住。
func TestAutoScanSubmitsJobWhenOneBarIsMissingForThousandsOfSubjects(t *testing.T) {
	const subjectCount = 5500
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	const slot = 5 * time.Minute
	now := time.Now().UTC().Add(slot).Truncate(slot).Add(3 * time.Minute)
	base := now.Add(-time.Hour)
	subjects := make([]string, subjectCount)
	for i := range subjects {
		subjects[i] = fmt.Sprintf("S%04d-USDT", i)
	}
	options := fetchplan.PlanOptions{SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}}, DefaultLatenessS: 15, Fetch: marketfetch.PlanFetch{Concurrency: 5}}
	desired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{{
		Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds", Frequency: "1m",
		Subjects: subjects,
	}}, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: base})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(context.Background(), "crypto", string(raw), "{}")
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().Update(context.Background(), record.ID, store.FetchPlanApplied, "{}", "", appliedTimeline("crypto", string(raw))...))

	// 生效点之后的第 10 分钟那根，所有标的都没有。
	hole := base.Add(10 * time.Minute)
	rows := &fakeRows{missing: map[string]map[int64]bool{}}
	for _, subject := range subjects {
		rows.missing[subject] = map[int64]bool{hole.Unix(): true}
	}
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill(), Now: func() time.Time { return now }}
	backfiller := &Backfiller{
		Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Invoker: &healingInvoker{rows: rows}, BaseCtx: context.Background(), Now: func() time.Time { return now },
		Functions: func(string) FunctionProvider { return fakeFunctions{} },
	}

	ctx := context.Background()
	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	jobs, err := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, jobs, 1, "缺口集中在同一根时也要建出自动补采作业")
	require.Equal(t, "auto", jobs[0].Source)
	status, err := backfiller.Status(ctx, jobs[0].JobID)
	require.NoError(t, err)
	require.Equal(t, subjectCount, status.Counts[store.BackfillQueued], "每个标的一个分块")
}
