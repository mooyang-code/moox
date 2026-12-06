package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/mooyang-code/moox/packages/seriesset"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func timelineEntry(space, dataset string, p int64, subjects ...string) SeriesTimelineEntry {
	entry := SeriesTimelineEntry{SpaceID: space, DatasetID: dataset, Frequency: "1m", EffectiveFrom: p, LatenessS: 15}
	for _, subject := range subjects {
		entry.Series = append(entry.Series, seriesset.Series{SubjectID: subject})
	}
	if len(subjects) > 0 {
		entry.SeriesHash, entry.OutputFields = "hash", []string{"open", "close"}
	}
	return entry
}

// 按写入先后读出；同一生效点重复写入时后写的覆盖先写的并排到最后；空列表读成 nil；只读指定空间；关库重开后内容不变。
func TestSeriesTimelineListsInWriteOrderAndSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "collector.db")
	db, err := Open(&Options{Path: path})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	plans := db.FetchPlans()

	record, err := plans.Create(ctx, "crypto", `{"v":1}`, "{}")
	require.NoError(t, err)
	require.NoError(t, plans.Update(ctx, record.ID, FetchPlanApplying, "{}", "",
		timelineEntry("crypto", "a", 100, "BTC-USDT", "ETH-USDT"),
		timelineEntry("crypto", "b", 100, "BTC-USDT"),
	))
	require.NoError(t, plans.Update(ctx, record.ID, FetchPlanApplying, "{}", "", timelineEntry("crypto", "a", 100, "BTC-USDT"), timelineEntry("crypto", "a", 200)))
	other, err := plans.Create(ctx, "stockcn", `{"v":1}`, "{}", timelineEntry("stockcn", "a", 100))
	require.NoError(t, err)
	require.NotZero(t, other.ID)
	want := []SeriesTimelineEntry{
		timelineEntry("crypto", "b", 100, "BTC-USDT"),
		timelineEntry("crypto", "a", 100, "BTC-USDT"),
		timelineEntry("crypto", "a", 200),
	}
	got, err := db.SeriesTimeline().ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Nil(t, got[2].Series, "停止行的空序列读成 nil")
	require.Nil(t, got[2].OutputFields)
	require.NoError(t, db.Close())

	reopened, err := Open(&Options{Path: path})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	got, err = reopened.SeriesTimeline().ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, want, got, "重启后时间线不变")
}

// 时间线行与计划记录同一个事务：计划写不进去（已有未生效计划、计划已生效）时时间线行也不写；时间线行不合法时进度也不保存。
func TestSeriesTimelineIsWrittenWithThePlanRecord(t *testing.T) {
	ctx := context.Background()
	db := openPlanTestStore(t)
	plans, timeline := db.FetchPlans(), db.SeriesTimeline()

	open, err := plans.Create(ctx, "crypto", `{"v":1}`, "{}", timelineEntry("crypto", "gone", 100))
	require.NoError(t, err)
	// 一个空间只有一份未生效计划：新计划不能取代它，带来的停止行随事务回滚。
	_, err = plans.Create(ctx, "crypto", `{"v":2}`, "{}", timelineEntry("crypto", "other", 200))
	require.ErrorIs(t, err, ErrFetchPlanOpen)
	got, err := timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, []SeriesTimelineEntry{timelineEntry("crypto", "gone", 100)}, got)

	// 时间线行不合法：进度与行一起回滚。
	require.Error(t, plans.Update(ctx, open.ID, FetchPlanApplying, `{"registered":{"a|1m":true}}`, "", timelineEntry("crypto", "a", 0, "BTC-USDT")))
	record, err := plans.Open(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, FetchPlanPending, record.Status)
	require.Equal(t, "{}", record.Progress)

	require.NoError(t, plans.Update(ctx, open.ID, FetchPlanApplying, `{"registered":{"a|1m":true}}`, "", timelineEntry("crypto", "a", 100, "BTC-USDT")))
	require.NoError(t, plans.Update(ctx, open.ID, FetchPlanApplied, "{}", ""))
	// 已生效的计划不再更新，带来的行也不写。
	require.ErrorIs(t, plans.Update(ctx, open.ID, FetchPlanApplied, "{}", "", timelineEntry("crypto", "late", 300, "BTC-USDT")), gorm.ErrRecordNotFound)
	got, err = timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, []SeriesTimelineEntry{timelineEntry("crypto", "gone", 100), timelineEntry("crypto", "a", 100, "BTC-USDT")}, got)
}

// 重新登记改写已生效计划，并在同一个事务里删掉该空间的全部时间线行；目标不是已生效计划、或该空间有未生效的计划时什么都不动。
func TestReregisterAppliedPlanDeletesTheSpaceTimeline(t *testing.T) {
	ctx := context.Background()
	db := openPlanTestStore(t)
	plans, timeline := db.FetchPlans(), db.SeriesTimeline()
	applied, err := plans.Create(ctx, "crypto", `{"v":1}`, "{}")
	require.NoError(t, err)
	require.NoError(t, plans.Update(ctx, applied.ID, FetchPlanApplied, "{}", "", timelineEntry("crypto", "a", 100, "BTC-USDT"), timelineEntry("crypto", "retired", 50)))
	other, err := plans.Create(ctx, "stockcn", `{"v":1}`, "{}")
	require.NoError(t, err)
	require.NoError(t, plans.Update(ctx, other.ID, FetchPlanApplied, "{}", "", timelineEntry("stockcn", "a", 100, "600000.XSHG")))
	open, err := plans.Create(ctx, "crypto", `{"v":2}`, "{}")
	require.NoError(t, err)

	require.ErrorIs(t, plans.ReregisterAppliedPlan(ctx, open.ID, `{"v":3}`), gorm.ErrRecordNotFound, "未生效的计划不能这样改写")
	got, err := timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, got, 2, "拒绝时时间线不动")

	// 调用方在事务外查过“没有未生效计划”之后，对账器又建了新计划（open）：事务里复查到它，拒绝并保留时间线与计划内容。
	require.NoError(t, plans.Update(ctx, open.ID, FetchPlanApplying, "{}", "", timelineEntry("crypto", "a", 200, "BTC-USDT", "ETH-USDT")))
	require.ErrorIs(t, plans.ReregisterAppliedPlan(ctx, applied.ID, `{"v":"cleared"}`), ErrFetchPlanOpen)
	got, err = timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, got, 3, "新计划刚写的时间线行没有被删")
	require.Equal(t, `{"v":1}`, plansOf(t, plans, "crypto")[0].Plan, "拒绝时已生效计划不改写")

	// 新计划生效后它就是最近一份已生效的计划（更早的那份已删掉），重新登记改写它。
	require.NoError(t, plans.Update(ctx, open.ID, FetchPlanApplied, "{}", ""))
	require.ErrorIs(t, plans.ReregisterAppliedPlan(ctx, applied.ID, `{"v":"cleared"}`), gorm.ErrRecordNotFound, "更早的已生效计划已经删掉")
	require.NoError(t, plans.ReregisterAppliedPlan(ctx, open.ID, `{"v":"cleared"}`))
	got, err = timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Empty(t, got, "该空间的时间线全部删掉，包括已退役的数据集")
	kept, err := timeline.ListBySpace(ctx, "stockcn")
	require.NoError(t, err)
	require.Len(t, kept, 1)
	require.Equal(t, `{"v":"cleared"}`, plansOf(t, plans, "crypto")[0].Plan)
}

// TimelineStats 与 ListBySpaceAfter / ListBySpaceWithBounds 按 c_id 精确反映写入、增量追加与清空重登记。
func TestSeriesTimelineStatsAndIncrementalQuery(t *testing.T) {
	ctx := context.Background()
	db := openPlanTestStore(t)
	plans, timeline := db.FetchPlans(), db.SeriesTimeline()

	count, minID, maxID, err := timeline.TimelineStats(ctx, "crypto")
	require.NoError(t, err)
	require.Zero(t, count)
	require.Zero(t, minID)
	require.Zero(t, maxID)

	rec, err := plans.Create(ctx, "crypto", `{"v":1}`, "{}", timelineEntry("crypto", "a", 100, "BTC-USDT"))
	require.NoError(t, err)
	count, minID, maxID, err = timeline.TimelineStats(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Positive(t, minID)
	require.Equal(t, minID, maxID)

	require.NoError(t, plans.Update(ctx, rec.ID, FetchPlanApplied, "{}", "", timelineEntry("crypto", "a", 200, "BTC-USDT", "ETH-USDT")))
	delta, lastID, err := timeline.ListBySpaceAfter(ctx, "crypto", maxID)
	require.NoError(t, err)
	require.Equal(t, []SeriesTimelineEntry{timelineEntry("crypto", "a", 200, "BTC-USDT", "ETH-USDT")}, delta)
	require.Greater(t, lastID, maxID)

	all, gotMin, gotMax, err := timeline.ListBySpaceWithBounds(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, all, 2)
	require.Equal(t, minID, gotMin)
	require.Equal(t, lastID, gotMax)
}

// CA4：按保留期清理旧行——每个（数据集、频率）分组只留生效点最晚的那一行作基线，保留期内的行不动；
// HistoryGroups 只报行数多于一行的分组；重写分组的最后一行（生产唯一的重写形态）后 c_id 的先后仍与生效点一致。
func TestSeriesTimelineDeleteBeforeKeepsOneBaselineRow(t *testing.T) {
	ctx := context.Background()
	db, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	plans, timeline := db.FetchPlans(), db.SeriesTimeline()

	record, err := plans.Create(ctx, "crypto", `{"v":1}`, "{}",
		timelineEntry("crypto", "a", 100, "BTC-USDT"),
		timelineEntry("crypto", "a", 200, "BTC-USDT", "ETH-USDT"),
		timelineEntry("crypto", "a", 300, "ETH-USDT"),
		timelineEntry("crypto", "a", 500, "SOL-USDT"),
		timelineEntry("crypto", "b", 100, "BTC-USDT"),
	)
	require.NoError(t, err)
	// 重写分组 a 的最后一行（生效点 500）：它拿到最大的 c_id，排在分组 b 的那一行后面，分组内的生效点仍然随 c_id 递增。
	require.NoError(t, plans.Update(ctx, record.ID, FetchPlanApplying, "{}", "", timelineEntry("crypto", "a", 500, "SOL-USDT", "BTC-USDT")))

	groups, err := timeline.HistoryGroups(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, []SeriesTimelineGroup{{DatasetID: "a", Frequency: "1m"}}, groups, "只有一行的分组 b 不用清理")

	// 截止点 400：生效点 100、200 删掉，300 作为基线保留，400 之后的照常保留。
	deleted, err := timeline.DeleteBefore(ctx, "crypto", "a", "1m", 400)
	require.NoError(t, err)
	require.Equal(t, int64(2), deleted)
	got, err := timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, []SeriesTimelineEntry{
		timelineEntry("crypto", "a", 300, "ETH-USDT"),
		timelineEntry("crypto", "b", 100, "BTC-USDT"),
		timelineEntry("crypto", "a", 500, "SOL-USDT", "BTC-USDT"),
	}, got)

	// 再清理一次：基线那一行不会被删掉。
	deleted, err = timeline.DeleteBefore(ctx, "crypto", "a", "1m", 400)
	require.NoError(t, err)
	require.Zero(t, deleted)

	// 停采行（空序列）同样可以当基线。
	require.NoError(t, plans.Update(ctx, record.ID, FetchPlanApplying, "{}", "", timelineEntry("crypto", "a", 600)))
	deleted, err = timeline.DeleteBefore(ctx, "crypto", "a", "1m", 1000)
	require.NoError(t, err)
	require.Equal(t, int64(2), deleted)
	got, err = timeline.ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, []SeriesTimelineEntry{timelineEntry("crypto", "b", 100, "BTC-USDT"), timelineEntry("crypto", "a", 600)}, got)
}
