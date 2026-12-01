package observability

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
)

// 视图只在输出提交时刷新水位指标，Storage 重启后要等下一次提交才重新出现：上报进程还在时，序列静默多久都不算
// “生产端停止上报”（2026-11-30 v0.0.5 升级后，休市的 A 股日线、美股 5m 报了 producer stale），由 K 线到达判断；
// 上报进程整体停了才算。
func TestOverviewJudgesViewSilenceByReporterProcess(t *testing.T) {
	now := time.Now().UTC()
	view := func(id, freq string) string {
		return fmt.Sprintf(`{"dataset_id":"dataset_%s","freq":"%s","space_id":"crypto"}`, id, freq)
	}
	seedView := func(db *gorm.DB, instance, id, freq string, silent time.Duration, bar time.Duration) {
		watermark := now.Truncate(bar).Add(-bar)
		seen := now.Add(-silent)
		seedOverviewMetricForInstance(t, db, "wm-"+id, "storage-view", instance, "moox_storage_view_output_watermark_timestamp_seconds", view(id, freq), float64(watermark.Unix()), seen)
		seedOverviewMetricForInstance(t, db, "arr-"+id, "storage-view", instance, "moox_storage_view_output_arrival_timestamp_seconds", view(id, freq), float64(watermark.Add(bar+time.Second).Unix()), seen)
	}
	query := openOverviewWithStorage(t, &goneMetadata{}, func(db *gorm.DB) {
		// 重启后的新进程在上报，但这几个视图还没有新提交。
		require.NoError(t, db.Create(&monmetrics.MetricService{ServiceName: "storage-view", NodeID: "storage", InstanceID: "storage-view@storage", BootID: "new", LastSeenAt: now.UnixMilli(), CreatedAt: now.UnixMilli()}).Error)
		seedView(db, "storage-view@storage", "hour_quiet", "1h", 40*time.Minute, time.Hour)
		seedView(db, "storage-view@storage", "hour_long_quiet", "1h", 6*time.Hour, time.Hour)
		seedView(db, "storage-view@storage", "minute_quiet", "1m", 10*time.Minute, time.Minute)
		// 这个上报进程已经停了。
		seedView(db, "storage-view@old", "hour_dead", "1h", 2*time.Hour, time.Hour)
	})
	got, err := (Builder{Metrics: query, Inventory: cryptoInventory, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).Build(t.Context(), "")
	require.NoError(t, err)
	reasons := map[string]string{}
	for _, item := range got.Datasets {
		reasons[item.DatasetID] = item.Reason
	}
	require.NotEqual(t, "producer stale", reasons["dataset_hour_quiet"])
	require.NotEqual(t, "producer stale", reasons["dataset_hour_long_quiet"], "上报进程在，静默几小时也不是停止上报")
	require.NotEqual(t, "producer stale", reasons["dataset_minute_quiet"])
	require.Equal(t, "producer stale", reasons["dataset_hour_dead"], "上报进程停了才算停止上报")
}

// 交易所市场休市时重启 Storage：视图从周五收盘起没有新提交，周六上报进程在，应判正常而不是停止上报或迟到。
func TestOverviewQuietStockViewAfterRestartIsNormal(t *testing.T) {
	cst := time.FixedZone("Asia/Shanghai", 8*60*60)
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, cst).UTC() // 周六
	lastBar := time.Date(2026, 11, 27, 14, 55, 0, 0, cst).UTC()
	seen := time.Date(2026, 11, 27, 15, 0, 5, 0, cst).UTC()
	labels := `{"dataset_id":"dataset_stockcn_kline_5m","freq":"5m","space_id":"stockcn"}`
	query := openOverviewWithStorage(t, &goneMetadata{}, func(db *gorm.DB) {
		require.NoError(t, db.Create(&monmetrics.MetricService{ServiceName: "storage-view", NodeID: "storage", InstanceID: "storage-view@storage", BootID: "new", LastSeenAt: now.UnixMilli(), CreatedAt: now.UnixMilli()}).Error)
		seedOverviewMetricForInstance(t, db, "wm-cn", "storage-view", "storage-view@storage", "moox_storage_view_output_watermark_timestamp_seconds", labels, float64(lastBar.Unix()), seen)
		seedOverviewMetricForInstance(t, db, "arr-cn", "storage-view", "storage-view@storage", "moox_storage_view_output_arrival_timestamp_seconds", labels, float64(seen.Unix()), seen)
	})
	inventory := staticInventory{{SpaceID: "stockcn", MarketID: "stockcn", CalendarID: "cn_stock", Timezone: "Asia/Shanghai", Sessions: []string{"09:30-11:30", "13:00-15:00"}}}
	got, err := (Builder{Metrics: query, Inventory: inventory, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).Build(t.Context(), "stockcn")
	require.NoError(t, err)
	require.Len(t, got.Datasets, 1)
	require.Equal(t, "healthy", got.Datasets[0].Status, got.Datasets[0].Reason)
	require.Equal(t, "normal", got.Datasets[0].Reason)
}
