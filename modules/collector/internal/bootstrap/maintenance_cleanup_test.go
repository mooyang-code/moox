package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/mooyang-code/moox/packages/seriesset"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type absenceRetentionDatasets struct {
	infos map[string]storagesource.DatasetInfo
	errs  map[string]error
}

func (f absenceRetentionDatasets) GetDataset(_ context.Context, _, datasetID string) (storagesource.DatasetInfo, error) {
	if err, ok := f.errs[datasetID]; ok {
		return storagesource.DatasetInfo{}, err
	}
	info, ok := f.infos[datasetID]
	if !ok {
		return storagesource.DatasetInfo{}, fmt.Errorf("%w: %s", storagesource.ErrNotFound, datasetID)
	}
	return info, nil
}

func TestCleanupSpaceSourceAbsencesRespectsDatasetRetention(t *testing.T) {
	dbm, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbm.Close() })
	require.NoError(t, dbm.ApplySchema(schema.AllSQL()))

	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	shortCutoff := now.Add(-30 * 24 * time.Hour)

	require.NoError(t, dbm.Backfill().AddAbsences(ctx, []store.SourceAbsence{
		// ds_short (保留 720h = 30 天)：超保留期 -> 删除；跨边界与保留期内 -> 保留。
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "BTC", From: shortCutoff.Add(-2 * time.Hour), To: shortCutoff.Add(-time.Hour), Bars: 60},
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "ETH", From: shortCutoff.Add(-time.Hour), To: shortCutoff.Add(time.Hour), Bars: 120},
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "SOL", From: shortCutoff.Add(time.Hour), To: shortCutoff.Add(2 * time.Hour), Bars: 60},
		// ds_forever (永久保留)：再久也不删。
		{SpaceID: "crypto", DatasetID: "ds_forever", Frequency: "1d", SubjectID: "BTC", From: now.Add(-3650 * 24 * time.Hour), To: now.Add(-3649 * 24 * time.Hour), Bars: 1},
		// ds_unknown (未配置保留期)：不删。
		{SpaceID: "crypto", DatasetID: "ds_unknown", Frequency: "1h", SubjectID: "BTC", From: now.Add(-365 * 24 * time.Hour), To: now.Add(-364 * 24 * time.Hour), Bars: 24},
		// ds_missing (Storage 已不存在)：跳过且不报错、不误删。
		{SpaceID: "crypto", DatasetID: "ds_missing", Frequency: "1m", SubjectID: "BTC", From: shortCutoff.Add(-5 * time.Hour), To: shortCutoff.Add(-4 * time.Hour), Bars: 60},
		// ds_other_space：另一空间，不受本次 crypto 清理影响。
		{SpaceID: "stockus", DatasetID: "ds_short", Frequency: "1m", SubjectID: "AAPL", From: shortCutoff.Add(-5 * time.Hour), To: shortCutoff.Add(-4 * time.Hour), Bars: 60},
	}))

	datasets := absenceRetentionDatasets{
		infos: map[string]storagesource.DatasetInfo{
			"ds_short":   {Retention: "720h"},
			"ds_forever": {Retention: "forever"},
			"ds_unknown": {Retention: ""},
		},
	}

	deleted, err := cleanupSpaceSourceAbsences(ctx, dbm.Backfill(), datasets, "crypto", now)
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted)

	shortLeft, err := dbm.Backfill().AbsencesIn(ctx, "crypto", "ds_short", "1m", nil, shortCutoff.Add(-24*time.Hour), now)
	require.NoError(t, err)
	require.Len(t, shortLeft, 2)
	require.Equal(t, []string{"ETH", "SOL"}, []string{shortLeft[0].SubjectID, shortLeft[1].SubjectID})

	foreverLeft, err := dbm.Backfill().AbsencesIn(ctx, "crypto", "ds_forever", "1d", nil, now.Add(-4000*24*time.Hour), now)
	require.NoError(t, err)
	require.Len(t, foreverLeft, 1)

	unknownLeft, err := dbm.Backfill().AbsencesIn(ctx, "crypto", "ds_unknown", "1h", nil, now.Add(-400*24*time.Hour), now)
	require.NoError(t, err)
	require.Len(t, unknownLeft, 1)

	missingLeft, err := dbm.Backfill().AbsencesIn(ctx, "crypto", "ds_missing", "1m", nil, shortCutoff.Add(-24*time.Hour), now)
	require.NoError(t, err)
	require.Len(t, missingLeft, 1)

	otherSpaceLeft, err := dbm.Backfill().AbsencesIn(ctx, "stockus", "ds_short", "1m", nil, shortCutoff.Add(-24*time.Hour), now)
	require.NoError(t, err)
	require.Len(t, otherSpaceLeft, 1)
}

func TestCleanupSpaceSourceAbsencesContinuesOnTransientError(t *testing.T) {
	dbm, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbm.Close() })
	require.NoError(t, dbm.ApplySchema(schema.AllSQL()))

	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	oldFrom, oldTo := now.Add(-100*time.Hour), now.Add(-99*time.Hour)

	require.NoError(t, dbm.Backfill().AddAbsences(ctx, []store.SourceAbsence{
		{SpaceID: "crypto", DatasetID: "ds_a_err", Frequency: "1m", SubjectID: "BTC", From: oldFrom, To: oldTo, Bars: 60},
		{SpaceID: "crypto", DatasetID: "ds_b_ok", Frequency: "1m", SubjectID: "ETH", From: oldFrom, To: oldTo, Bars: 60},
	}))

	datasets := absenceRetentionDatasets{
		infos: map[string]storagesource.DatasetInfo{"ds_b_ok": {Retention: "24h"}},
		errs:  map[string]error{"ds_a_err": errors.New("storage rpc timeout")},
	}

	deleted, err := cleanupSpaceSourceAbsences(ctx, dbm.Backfill(), datasets, "crypto", now)
	require.Error(t, err)
	require.Equal(t, int64(1), deleted, "单个数据集读取失败不应阻断同空间其余数据集的清理")

	errLeft, err := dbm.Backfill().AbsencesIn(ctx, "crypto", "ds_a_err", "1m", nil, oldFrom.Add(-time.Hour), now)
	require.NoError(t, err)
	require.Len(t, errLeft, 1, "读取失败的数据集不得误删")

	okLeft, err := dbm.Backfill().AbsencesIn(ctx, "crypto", "ds_b_ok", "1m", nil, oldFrom.Add(-time.Hour), now)
	require.NoError(t, err)
	require.Empty(t, okLeft)
}

// CA4：维护轮按各数据集在 Storage 的保留期清理标的时间线——早于“现在 − 保留期”的行只留生效点最晚的一行作基线；
// 永久保留（1d）、保留期未知与 Storage 已不存在的数据集都不清理。
func TestCleanupSpaceSeriesTimelineRespectsDatasetRetention(t *testing.T) {
	dbm, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbm.Close() })
	require.NoError(t, dbm.ApplySchema(schema.AllSQL()))

	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	day := func(n int) int64 { return now.Add(time.Duration(-n) * 24 * time.Hour).Unix() }
	entry := func(dataset, frequency string, from int64) store.SeriesTimelineEntry {
		return store.SeriesTimelineEntry{SpaceID: "crypto", DatasetID: dataset, Frequency: frequency, EffectiveFrom: from,
			SeriesHash: "hash", Series: []seriesset.Series{{SubjectID: "BTC-USDT"}}, OutputFields: []string{"open"}}
	}
	_, err = dbm.FetchPlans().Create(ctx, "crypto", `{"v":1}`, "{}",
		// ds_short 保留 720h（30 天）：45 天、40 天前的行超出保留期，只留 40 天前那一行作基线。
		entry("ds_short", "5m", day(45)), entry("ds_short", "5m", day(40)), entry("ds_short", "5m", day(10)),
		// ds_forever 永久保留：再久也不删。
		entry("ds_forever", "1d", day(3650)), entry("ds_forever", "1d", day(1)),
		// ds_unknown 没有配置保留期：不删。
		entry("ds_unknown", "1h", day(400)), entry("ds_unknown", "1h", day(1)),
		// ds_missing 在 Storage 已不存在：跳过且不报错、不误删。
		entry("ds_missing", "1m", day(400)), entry("ds_missing", "1m", day(1)),
	)
	require.NoError(t, err)
	// 另一个空间不受本次 crypto 清理影响。
	_, err = dbm.FetchPlans().Create(ctx, "stockus", `{"v":1}`, "{}",
		store.SeriesTimelineEntry{SpaceID: "stockus", DatasetID: "ds_short", Frequency: "5m", EffectiveFrom: day(400), SeriesHash: "hash",
			Series: []seriesset.Series{{SubjectID: "AAPL"}}, OutputFields: []string{"open"}},
		store.SeriesTimelineEntry{SpaceID: "stockus", DatasetID: "ds_short", Frequency: "5m", EffectiveFrom: day(1), SeriesHash: "hash",
			Series: []seriesset.Series{{SubjectID: "AAPL"}}, OutputFields: []string{"open"}})
	require.NoError(t, err)

	datasets := absenceRetentionDatasets{infos: map[string]storagesource.DatasetInfo{
		"ds_short": {Retention: "720h"}, "ds_forever": {Retention: "forever"}, "ds_unknown": {Retention: ""},
	}}
	deleted, err := cleanupSpaceSeriesTimeline(ctx, dbm.SeriesTimeline(), datasets, "crypto", now)
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted)

	left, err := dbm.SeriesTimeline().ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	var kept []string
	for _, row := range left {
		kept = append(kept, fmt.Sprintf("%s|%d", row.DatasetID, row.EffectiveFrom))
	}
	require.ElementsMatch(t, []string{
		fmt.Sprintf("ds_short|%d", day(40)), fmt.Sprintf("ds_short|%d", day(10)),
		fmt.Sprintf("ds_forever|%d", day(3650)), fmt.Sprintf("ds_forever|%d", day(1)),
		fmt.Sprintf("ds_unknown|%d", day(400)), fmt.Sprintf("ds_unknown|%d", day(1)),
		fmt.Sprintf("ds_missing|%d", day(400)), fmt.Sprintf("ds_missing|%d", day(1)),
	}, kept)

	other, err := dbm.SeriesTimeline().ListBySpace(ctx, "stockus")
	require.NoError(t, err)
	require.Len(t, other, 2)

	// 读取数据集失败时不误删，错误照常上报。
	failing := absenceRetentionDatasets{infos: datasets.infos, errs: map[string]error{"ds_short": errors.New("storage unavailable")}}
	deleted, err = cleanupSpaceSeriesTimeline(ctx, dbm.SeriesTimeline(), failing, "crypto", now)
	require.ErrorContains(t, err, "storage unavailable")
	require.Zero(t, deleted)
	left, err = dbm.SeriesTimeline().ListBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, left, 8)
}

func TestObserveCollectorMaintenanceSpaceExportsNewTableMetrics(t *testing.T) {
	dbm, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbm.Close() })
	require.NoError(t, dbm.ApplySchema(schema.AllSQL()))

	reg := prometheus.NewRegistry()
	metrics := fetchplan.NewControlMetrics(reg)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	require.NoError(t, observeCollectorMaintenanceSpace(context.Background(), dbm, metrics, "crypto", now, map[string]int64{
		"subject_exclusions": 3,
		"source_absences":    5,
		"series_timeline":    7,
	}))

	families, err := reg.Gather()
	require.NoError(t, err)
	deleted := map[string]float64{}
	observedTables := map[string]bool{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			var table string
			for _, label := range m.GetLabel() {
				if label.GetName() == "table" {
					table = label.GetValue()
				}
			}
			switch family.GetName() {
			case "moox_collector_maintenance_deleted_rows":
				deleted[table] = m.GetGauge().GetValue()
			case "moox_collector_store_rows":
				observedTables[table] = true
			}
		}
	}
	require.Equal(t, 3.0, deleted["subject_exclusions"])
	require.Equal(t, 5.0, deleted["source_absences"])
	require.Equal(t, 7.0, deleted["series_timeline"])
	for _, kind := range store.OperationalTableKinds {
		require.True(t, observedTables[kind], "moox_collector_store_rows 缺少受监控大表标签 %q", kind)
	}
}
