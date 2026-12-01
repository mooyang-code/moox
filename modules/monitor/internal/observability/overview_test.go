package observability

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/config"
	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/marketclock"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDatasetStatusDistinguishesMissingStaleAndEmpty(t *testing.T) {
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	key := datasetKey{producer: "collector", spaceID: "mooxsys", datasetID: "market_1m", freq: "1m"}
	policy := testRealtimePolicy()
	inventory := float64(now.Unix())

	missing := datasetStatus(now, key, datasetValues{interval: 60, inventory: inventory}, policy, cryptoClock)
	if missing.Status != "unknown" || missing.Reason != "尚未上报" {
		t.Fatalf("missing = %+v", missing)
	}
	stale := datasetStatus(now, key, datasetValues{
		interval: 60, lastRun: float64(now.Add(-10 * time.Minute).Unix()),
		lastSuccess: float64(now.Add(-10 * time.Minute).Unix()), output: float64(now.Add(-10 * time.Minute).Unix()),
		inventory: inventory,
	}, policy, cryptoClock)
	if stale.Status != "stale" || stale.Reason != "run stale" || stale.WaitingBars != 9 {
		t.Fatalf("stale = %+v", stale)
	}
	empty := datasetStatus(now, key, datasetValues{
		interval: 60, inventory: inventory, lastRun: float64(now.Unix()), lastSuccess: float64(now.Unix()),
	}, policy, cryptoClock)
	if empty.Status != "healthy" || empty.Reason != "正常但空结果" {
		t.Fatalf("empty = %+v", empty)
	}
	producerStale := datasetStatus(now, key, datasetValues{
		reporterStale: true, inventory: inventory, lastRun: float64(now.Unix()), lastSuccess: float64(now.Unix()),
	}, policy, cryptoClock)
	if producerStale.Status != "stale" || producerStale.Reason != "producer stale" {
		t.Fatalf("producer stale = %+v", producerStale)
	}
}

func TestDatasetTolerancesWhenIntervalIsShorterThanFrequency(t *testing.T) {
	for _, freq := range []string{"1h", "1H"} {
		key := datasetKey{spaceID: "crypto", datasetID: "market_kline", freq: freq}
		runLag, successLag, lateness := datasetTolerances(key, 60, testRealtimePolicy())
		if runLag != 2*time.Minute+30*time.Second {
			t.Fatalf("%s run lag = %s", freq, runLag)
		}
		if successLag != 3*time.Minute+30*time.Second {
			t.Fatalf("%s success lag = %s", freq, successLag)
		}
		if lateness != time.Hour {
			t.Fatalf("%s lateness = %s", freq, lateness)
		}
	}
}

// 允许迟到只按周期分级，不随期望间隔放大：应收的最新一根已按交易日历确定，周末、长假不会被算成迟到。日线及以上为 1 个周期。
func TestDatasetLatenessDoesNotScaleWithExpectedInterval(t *testing.T) {
	key := datasetKey{spaceID: "stockcn", datasetID: "strategy_signal", freq: "1d"}
	_, _, lateness := datasetTolerances(key, (40 * time.Hour).Seconds(), testRealtimePolicy())
	if lateness != 24*time.Hour {
		t.Fatalf("lateness = %s", lateness)
	}
}

func TestDatasetTolerancesMatchFrequencyAliasesInOverrides(t *testing.T) {
	policy := testRealtimePolicy()
	policy.Overrides = []config.RealtimeTimeSeriesOverride{{
		SpaceID: "crypto", DatasetID: "market_kline", Frequency: "1h", Lateness: 90 * time.Minute,
	}}

	_, _, watermarkLag := datasetTolerances(
		datasetKey{spaceID: "crypto", datasetID: "market_kline", freq: "1h"},
		60,
		policy,
	)

	if watermarkLag != 90*time.Minute {
		t.Fatalf("watermark lag = %s", watermarkLag)
	}
}

func TestDatasetStatusRejectsStaleInventory(t *testing.T) {
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	got := datasetStatus(now, datasetKey{producer: "collector", spaceID: "crypto", datasetID: "market_kline", freq: "1m"}, datasetValues{
		interval: 60, inventory: float64(now.Add(-11 * time.Minute).Unix()),
		lastRun: float64(now.Unix()), lastSuccess: float64(now.Unix()),
	}, testRealtimePolicy(), cryptoClock)
	if got.Status != "unknown" || got.Reason != "inventory_stale" {
		t.Fatalf("status = %+v", got)
	}
}

var cryptoClock = spaceClock{clock: marketclock.ContinuousClock()}

func testRealtimePolicy() config.RealtimeTimeSeriesPolicy {
	return config.RealtimeTimeSeriesPolicy{Defaults: config.RealtimeTimeSeriesDefaults{
		RunMissedIntervals: 2, SuccessMissedIntervals: 3, MinuteLateness: 10 * time.Minute, HourLateness: time.Hour,
	}}
}

func TestOverviewSortsAbnormalRowsFirst(t *testing.T) {
	now := time.Now().UTC()
	overview := Overview{
		Services: []ServiceStatus{
			{ServiceName: "healthy-service", Status: "healthy", LastSeenAt: now},
			{ServiceName: "failed-service", Status: "stale", LastSeenAt: now.Add(-time.Minute)},
		},
		Datasets: []DatasetFrequencyStatus{
			{DatasetID: "ok", Status: "healthy"},
			{DatasetID: "late", Status: "stale"},
		},
	}
	sortOverview(&overview)
	if overview.Services[0].Status != "stale" || overview.Datasets[0].Status != "stale" {
		t.Fatalf("abnormal rows were not first: %+v", overview)
	}
}

func TestDatasetStatusUsesMetricObservationAsLastReport(t *testing.T) {
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	reportedAt := now.Add(-30 * time.Second)
	got := datasetStatus(now, datasetKey{producer: "collector", spaceID: "crypto", datasetID: "bars", freq: "1m"}, datasetValues{
		interval: 60, lastRun: float64(now.Unix()), lastSuccess: float64(now.Unix()), reportedAt: reportedAt,
	}, testRealtimePolicy(), cryptoClock)
	if !got.LastReportedAt.Equal(reportedAt) {
		t.Fatalf("last report = %s, want %s", got.LastReportedAt, reportedAt)
	}
}

func TestBuilderDeduplicatesServiceBootHistory(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	query, repositories := openOverviewState(t, func(db *gorm.DB) {
		for _, service := range []monmetrics.MetricService{
			{
				ServiceName: "collector", InstanceID: "collector@node-a", BootID: "boot-old",
				NodeID: "node-a", LastSeenAt: now.Add(-10 * time.Minute).UnixMilli(),
			},
			{
				ServiceName: "collector", InstanceID: "collector@node-a", BootID: "boot-new",
				NodeID: "node-a", LastSeenAt: now.UnixMilli(),
			},
		} {
			if err := db.Create(&service).Error; err != nil {
				t.Fatal(err)
			}
		}
	})
	seedServiceTopology(t, repositories, "node-a", "collector", true)
	got, err := (Builder{
		Metrics: query, Topology: repositories.Topology,
	}).buildForTest(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Services) != 1 || got.Services[0].ReporterStatus != "healthy" ||
		!got.Services[0].LastSeenAt.Equal(now) {
		t.Fatalf("services = %+v", got.Services)
	}
}

func TestBuilderNotReadyReportMarksComponentDown(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	query, repositories := openOverviewState(t, func(db *gorm.DB) {
		if err := db.Create(&monmetrics.MetricService{
			ServiceName: "storage-primary", InstanceID: "storage@node-a", BootID: "boot-a",
			NodeID: "node-a", LastSeenAt: now.UnixMilli(), Readiness: monmetrics.ReadinessNotReady, NotReadyReason: "数据库不可用",
		}).Error; err != nil {
			t.Fatal(err)
		}
	})
	seedServiceTopology(t, repositories, "node-a", "storage-primary", true)
	got, err := (Builder{Metrics: query, Topology: repositories.Topology}).buildForTest(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Services) != 1 || got.Services[0].Status != "down" ||
		!strings.Contains(got.Services[0].Reason, "数据库不可用") ||
		got.Services[0].ReporterStatus != "healthy" || got.Services[0].Readiness != monmetrics.ReadinessNotReady {
		t.Fatalf("services = %+v", got.Services)
	}
}

// 登记了部署却从没上报过的组件按“从未上报”处理，不论目录里的功能观测标记（不再有豁免）；已启用的部署状态记为 down。
func TestBuilderTreatsEveryDeploymentWithoutReportAsMissing(t *testing.T) {
	for _, componentID := range []string{"factor-mgr", "egress-proxy", "archive-mgr"} {
		query, repositories := openOverviewState(t, func(*gorm.DB) {})
		seedServiceTopology(t, repositories, "node-b", componentID, true)
		got, err := (Builder{Metrics: query, Topology: repositories.Topology}).buildForTest(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Services) != 1 || got.Services[0].Status != "down" ||
			got.Services[0].ReporterStatus != "missing" ||
			!strings.Contains(got.Services[0].Reason, "reporter missing") {
			t.Fatalf("%s services = %+v", componentID, got.Services)
		}
	}
}

func TestBuilderIgnoresDatasetEnabledFromSupersededFactorBoot(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 30, 0, 0, time.UTC)
	oldBoot := "af0221ff-91e9-4cb2-b1e3-00d434de7bf1"
	newBoot := "200c376c-2528-4ac9-a17b-f443b3fa49c0"
	retired := `{"dataset_id":"dataset_factor_binance_kline_1m","freq":"1m","space_id":"crypto"}`
	live := `{"dataset_id":"dataset_factor_binance_kline_1m","freq":"1m","space_id":"crypto"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		require.NoError(t, db.Create([]monmetrics.MetricService{
			{
				ServiceName: "factor-mgr", InstanceID: "factor-mgr@control", NodeID: "control",
				BootID: oldBoot, Version: "sha256:old", LastSeenAt: now.UnixMilli(), CreatedAt: now.Add(-72 * time.Hour).UnixMilli(),
			},
			{
				ServiceName: "factor-mgr", InstanceID: "factor-mgr@control", NodeID: "control",
				BootID: newBoot, Version: "sha256:new", LastSeenAt: now.Add(-time.Second).UnixMilli(), CreatedAt: now.Add(-time.Minute).UnixMilli(),
			},
		}).Error)
		seedOverviewMetricForInstance(t, db, "retired-enabled", "factor-mgr", "factor-mgr@control", "moox_factor_dataset_enabled", retired, 1, now)
		require.NoError(t, db.Model(&monmetrics.MetricSeries{}).Where("c_series_id = ?", "retired-enabled").Updates(map[string]any{
			"c_message_id": oldBoot + "-00000000000000009261",
		}).Error)
		seedOverviewMetricForInstance(t, db, "retired-interval", "factor-mgr", "factor-mgr@control", "moox_factor_dataset_expected_interval_seconds", retired, 60, now)
		seedOverviewMetricForInstance(t, db, "retired-run", "factor-mgr", "factor-mgr@control", "moox_factor_dataset_last_run_timestamp_seconds", retired, float64(now.Add(-3*24*time.Hour).Unix()), now)
		seedOverviewMetricForInstance(t, db, "live-enabled", "factor-mgr", "factor-mgr@control", "moox_factor_dataset_enabled", live, 1, now)
		require.NoError(t, db.Model(&monmetrics.MetricSeries{}).Where("c_series_id = ?", "live-enabled").Updates(map[string]any{
			"c_message_id": newBoot + "-00000000000000000007",
		}).Error)
		seedOverviewMetricForInstance(t, db, "live-interval", "factor-mgr", "factor-mgr@control", "moox_factor_dataset_expected_interval_seconds", live, 60, now)
		seedOverviewMetricForInstance(t, db, "inventory", "factor-mgr", "factor-mgr@control", "moox_factor_dataset_inventory_last_success_timestamp_seconds", `{}`, float64(now.Unix()), now)
	})
	got, err := (Builder{Metrics: query, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).buildForTest(t.Context(), "crypto")
	require.NoError(t, err)
	var ids []string
	for _, item := range got.Datasets {
		if item.Producer == "factor" {
			ids = append(ids, item.DatasetID)
		}
	}
	require.Equal(t, []string{"dataset_factor_binance_kline_1m"}, ids)
}

func TestBuilderIncludesStorageCommitFactsWithoutEnabledInventory(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	labels := `{"dataset_id":"market_kline","freq":"1m","space_id":"crypto"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		seedOverviewMetric(t, db, "collector-enabled", "moox_collector_dataset_enabled", labels, 1, now)
		seedOverviewMetric(t, db, "collector-interval", "moox_collector_dataset_expected_interval_seconds", labels, 300, now)
		seedOverviewMetric(t, db, "collector-inventory", "moox_collector_dataset_inventory_last_success_timestamp_seconds", `{}`, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "collector-run", "moox_collector_dataset_last_run_timestamp_seconds", labels, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "collector-success", "moox_collector_dataset_last_success_timestamp_seconds", labels, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "collector-output", "moox_collector_dataset_output_watermark_timestamp_seconds", labels, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "factor-enabled", "moox_factor_dataset_enabled", labels, 1, now)
		seedOverviewMetric(t, db, "factor-interval", "moox_factor_dataset_expected_interval_seconds", labels, 600, now)
		seedOverviewMetric(t, db, "factor-inventory", "moox_factor_dataset_inventory_last_success_timestamp_seconds", `{}`, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "factor-run", "moox_factor_dataset_last_run_timestamp_seconds", labels, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "factor-success", "moox_factor_dataset_last_success_timestamp_seconds", labels, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "factor-output", "moox_factor_dataset_output_watermark_timestamp_seconds", labels, float64(now.Unix()), now)
		storageAt := now.Add(-3 * time.Minute)
		seedOverviewMetric(t, db, "storage-run", "moox_storage_dataset_last_run_timestamp_seconds", labels, float64(storageAt.Unix()), now)
		seedOverviewMetric(t, db, "storage-success", "moox_storage_dataset_last_success_timestamp_seconds", labels, float64(storageAt.Unix()), now)
		seedOverviewMetric(t, db, "storage-output", "moox_storage_dataset_output_watermark_timestamp_seconds", labels, float64(storageAt.Unix()), now)
	})
	got, err := (Builder{Metrics: query, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).buildForTest(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	var storageRow *DatasetFrequencyStatus
	for i := range got.Datasets {
		if got.Datasets[i].Producer == "storage" {
			storageRow = &got.Datasets[i]
		}
	}
	if len(got.Datasets) != 3 || storageRow == nil ||
		storageRow.DatasetID != "market_kline" || storageRow.Status != "healthy" {
		t.Fatalf("Storage fact row = %+v", got.Datasets)
	}
}

func TestBuilderReportsStorageViewWatermarkAsIndependentDataset(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 0, 0, 0, time.UTC)
	watermark := now.Add(-20 * time.Minute)
	// 指标目录按规范化（键排序）的标签 JSON 匹配同一身份的序列。
	labels := `{"dataset_id":"dataset_crypto_kline_1m_factor","freq":"1m","space_id":"crypto"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		seedOverviewMetricForInstance(t, db, "factor-view-watermark", "storage-view", "storage-view@control", "moox_storage_view_output_watermark_timestamp_seconds", labels, float64(watermark.Unix()), now)
		seedOverviewMetricForInstance(t, db, "factor-view-arrival", "storage-view", "storage-view@control", "moox_storage_view_output_arrival_timestamp_seconds", labels, float64(watermark.Add(time.Minute+4*time.Second).Unix()), now)
	})
	got, err := (Builder{Metrics: query, Inventory: cryptoInventory, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).buildForTest(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Datasets) != 1 {
		t.Fatalf("datasets = %+v", got.Datasets)
	}
	row := got.Datasets[0]
	if row.Producer != "storage_view" || row.DatasetID != "dataset_crypto_kline_1m_factor" || row.Freq != "1m" || row.Status != "stale" {
		t.Fatalf("storage view status = %+v", row)
	}
	// 水位 14:40 那根 14:41 收线，之后的 14:41 那根 14:42 收线，到 15:00 已等待 18 分钟；视图写完的时刻作为到达时间。
	if !row.OutputWatermarkAt.Equal(watermark) || row.WaitingBars != 19 || row.OverdueSeconds != int64((18*time.Minute).Seconds()) {
		t.Fatalf("storage view watermark = %+v", row)
	}
	if !row.DelayKnown || row.DelaySeconds != 4 {
		t.Fatalf("storage view arrival = %+v", row)
	}
	if !row.LateConfirmed || !row.ExpectedBarAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("storage view expected bar = %+v", row)
	}
}

// 水位是生产者在上报那一刻的快照：预期 K 线在那次上报之后才收线，还不知道它是否已到，不判过期。
func TestBuilderDoesNotCountBarsClosedAfterTheLastReport(t *testing.T) {
	// 指标目录按真实时钟判断上报是否中断，所以用当前时间：整分 + 40 秒，上一次上报在整分前 5 秒。
	minute := time.Now().UTC().Truncate(time.Minute)
	now, reported := minute.Add(40*time.Second), minute.Add(-5*time.Second)
	labels := `{"dataset_id":"dataset_crypto_kline_1m","freq":"1m","space_id":"crypto"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		seedOverviewMetricForInstance(t, db, "view-watermark", "storage-view", "storage-view@control", "moox_storage_view_output_watermark_timestamp_seconds", labels, float64(minute.Add(-2*time.Minute).Unix()), reported)
	})
	policy := testRealtimePolicy()
	policy.Defaults.MinuteLateness = 30 * time.Second
	got, err := (Builder{Metrics: query, Inventory: cryptoInventory, Now: func() time.Time { return now }, Policy: policy}).buildForTest(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, got.Datasets, 1)
	row := got.Datasets[0]
	require.Equal(t, "healthy", row.Status, row.Reason)
	require.Equal(t, 1, row.WaitingBars)
	require.EqualValues(t, 40, row.OverdueSeconds, "已晚按当前时间算，超过允许迟到但还没有收线后的上报，不判过期")
	require.False(t, row.LateConfirmed)
	require.True(t, row.ExpectedBarAt.Equal(minute.Add(-time.Minute)))
}

func TestBuilderAggregatesDatasetInstances(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	labels := `{"dataset_id":"market_kline","freq":"1m","space_id":"crypto"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		for _, instance := range []struct {
			id        string
			seenAt    time.Time
			lastRun   time.Time
			inventory time.Time
		}{
			{id: "collector-a", seenAt: now.Add(-10 * time.Minute), lastRun: now.Add(-10 * time.Minute), inventory: now.Add(-10 * time.Minute)},
			{id: "collector-b", seenAt: now, lastRun: now, inventory: now},
		} {
			seedOverviewMetricForInstance(t, db, instance.id+"-enabled", "collector", instance.id, "moox_collector_dataset_enabled", labels, 1, instance.seenAt)
			seedOverviewMetricForInstance(t, db, instance.id+"-interval", "collector", instance.id, "moox_collector_dataset_expected_interval_seconds", labels, 60, instance.seenAt)
			seedOverviewMetricForInstance(t, db, instance.id+"-inventory", "collector", instance.id, "moox_collector_dataset_inventory_last_success_timestamp_seconds", `{}`, float64(instance.inventory.Unix()), instance.seenAt)
			seedOverviewMetricForInstance(t, db, instance.id+"-run", "collector", instance.id, "moox_collector_dataset_last_run_timestamp_seconds", labels, float64(instance.lastRun.Unix()), instance.seenAt)
			seedOverviewMetricForInstance(t, db, instance.id+"-success", "collector", instance.id, "moox_collector_dataset_last_success_timestamp_seconds", labels, float64(instance.lastRun.Unix()), instance.seenAt)
			seedOverviewMetricForInstance(t, db, instance.id+"-output", "collector", instance.id, "moox_collector_dataset_output_watermark_timestamp_seconds", labels, float64(instance.lastRun.Unix()), instance.seenAt)
		}
	})
	got, err := (Builder{
		Metrics: query, Now: func() time.Time { return now }, Policy: testRealtimePolicy(),
	}).buildForTest(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Datasets) != 1 || got.Datasets[0].Status != "healthy" ||
		!got.Datasets[0].LastRunAt.Equal(now) {
		t.Fatalf("datasets = %+v", got.Datasets)
	}
}

func TestDatasetFrequencyLimitReturnsErrorInsteadOfTruncating(t *testing.T) {
	err := ensureDatasetLimit(MaxDatasetFrequencyStatuses + 1)
	if err == nil || !strings.Contains(err.Error(), "exceed limit 1000") {
		t.Fatalf("limit error = %v", err)
	}
}

func TestBuilderReturnsBoundedEmptyOverviewWhenSourcesAreDisabled(t *testing.T) {
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	got, err := (Builder{Now: func() time.Time { return now }}).buildForTest(t.Context(), "mooxsys")
	if err != nil {
		t.Fatal(err)
	}
	if !got.GeneratedAt.Equal(now) || len(got.Services) != 0 || len(got.Hosts) != 0 || len(got.Datasets) != 0 {
		t.Fatalf("overview = %+v", got)
	}
}

func openOverviewMetrics(t *testing.T, seed func(*gorm.DB)) *monmetrics.QueryService {
	t.Helper()
	query, _ := openOverviewState(t, seed)
	return query
}

func openOverviewState(t *testing.T, seed func(*gorm.DB)) (*monmetrics.QueryService, *store.Repositories) {
	t.Helper()
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.ApplySchema(schema.SQL()); err != nil {
		t.Fatal(err)
	}
	query, err := store.WithDatabase(manager, func(db *gorm.DB) *monmetrics.QueryService {
		seed(db)
		return monmetrics.NewQueryService(monmetrics.NewMetricMessageStore(db), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	return query, manager.Repositories()
}

func seedOverviewMetric(t *testing.T, db *gorm.DB, id, name, labels string, value float64, observedAt time.Time) {
	t.Helper()
	seedOverviewMetricForInstance(t, db, id, "fixture-reporter", "fixture-reporter@node-a", name, labels, value, observedAt)
}

func seedOverviewMetricForInstance(
	t *testing.T,
	db *gorm.DB,
	id, serviceName, instanceID, name, labels string,
	value float64,
	observedAt time.Time,
) {
	t.Helper()
	observedMs := observedAt.UTC().UnixMilli()
	if err := db.Create(&monmetrics.MetricSeries{
		ServiceName: serviceName, InstanceID: instanceID, SeriesID: id,
		MetricName: name, MetricType: "gauge", LabelsJSON: labels, LastSeenAt: observedMs,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Clauses(metricLatestUpsert).Create(&monmetrics.MetricSeries{
		SeriesID: id, ServiceName: serviceName, InstanceID: instanceID,
		MetricName: name, MetricType: "gauge", LabelsJSON: labels, Value: value, ObservedAt: observedMs,
	}).Error; err != nil {
		t.Fatal(err)
	}
}

func seedServiceTopology(t *testing.T, repositories *store.Repositories, hostID, componentID string, enabled bool) {
	t.Helper()
	catalog, err := servicecatalog.LoadEmbedded()
	require.NoError(t, err)
	status := servicecatalog.Enabled
	if !enabled {
		status = servicecatalog.Disabled
	}
	snapshot := domain.TopologySnapshot{Catalog: catalog, ObservedAt: time.Now().UTC(), Hosts: []domain.TopologyHost{{HostID: hostID, Address: "host.example.test", Status: servicecatalog.Enabled}}, Deployments: []domain.TopologyDeployment{{HostID: hostID, ComponentID: componentID, Status: status}}}
	require.NoError(t, repositories.Topology.Reconcile(t.Context(), snapshot))
}

// 生产者按设计只产出部分结果（历史不足、预热）时，数据集显示降级与“积累中”，而不是“尚无成功运行 / 成功过期”；
// 只有部分结果仍按期出现才算积累，部分结果也断了就回到原来的判断，停掉的生产者不会被误当成积累。
func TestDatasetStatusReportsWarmingWhilePartialRunsKeepArriving(t *testing.T) {
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	key := datasetKey{producer: "factor", spaceID: "crypto", datasetID: "dataset_factor_1m", freq: "1m"}
	policy := testRealtimePolicy()
	at := func(ago time.Duration) float64 { return float64(now.Add(-ago).Unix()) }
	base := datasetValues{interval: 60, inventory: float64(now.Unix()), lastRun: at(10 * time.Second)}

	never := base
	never.lastPartial = at(10 * time.Second)
	got := datasetStatus(now, key, never, policy, cryptoClock)
	require.Equal(t, "degraded", got.Status)
	require.Equal(t, DatasetReasonWarming, got.Reason, "从未成功过但部分结果在持续产出")
	require.Equal(t, now.Add(-10*time.Second), got.LastPartialAt)

	afterSuccess := base
	afterSuccess.lastSuccess, afterSuccess.lastPartial = at(2*time.Hour), at(10*time.Second)
	got = datasetStatus(now, key, afterSuccess, policy, cryptoClock)
	require.Equal(t, DatasetReasonWarming, got.Reason, "原来成功过、数据重置后重新积累")

	recovered := base
	recovered.lastSuccess, recovered.lastPartial = at(10*time.Second), at(5*time.Minute)
	got = datasetStatus(now, key, recovered, policy, cryptoClock)
	require.Equal(t, "healthy", got.Status, "最近一次是成功就恢复健康")

	partialStopped := base
	partialStopped.lastSuccess, partialStopped.lastPartial = at(3*time.Hour), at(30*time.Minute)
	got = datasetStatus(now, key, partialStopped, policy, cryptoClock)
	require.Equal(t, "success stale", got.Reason, "部分结果也断了，回到成功过期")

	producerStopped := datasetValues{interval: 60, inventory: float64(now.Unix()), lastRun: at(10 * time.Minute), lastPartial: at(10 * time.Minute)}
	got = datasetStatus(now, key, producerStopped, policy, cryptoClock)
	require.Equal(t, "run stale", got.Reason, "生产者停了仍然是 stale，不会被当成积累")

	noPartial := base
	got = datasetStatus(now, key, noPartial, policy, cryptoClock)
	require.Equal(t, "尚无成功运行", got.Reason, "没有部分结果上报时保持原样")
}

// 生产者因上游历史补齐暂停（enabled 指标为 -1）：数据集显示为 disabled、原因 history_seeding，带展示名；
// 一般暂停（enabled 为 0）仍不出现在数据集里。
func TestBuilderShowsHistorySeedingPausedDatasetAsPending(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	seeding := `{"dataset_id":"inst_a","freq":"5m","space_id":"stockus"}`
	plain := `{"dataset_id":"inst_b","freq":"5m","space_id":"stockus"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		seedOverviewMetricForInstance(t, db, "seeding-enabled", "strategy", "strategy@control", "moox_strategy_dataset_enabled", seeding, -1, now)
		seedOverviewMetricForInstance(t, db, "seeding-info", "strategy", "strategy@control", "moox_strategy_dataset_info", `{"dataset_id":"inst_a","freq":"5m","name":"均线（a）","space_id":"stockus"}`, 1, now)
		seedOverviewMetricForInstance(t, db, "plain-enabled", "strategy", "strategy@control", "moox_strategy_dataset_enabled", plain, 0, now)
	})
	got, err := (Builder{Metrics: query, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).Build(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, got.Datasets, 1, "一般暂停的数据集不出现，历史补齐暂停的显示为待生效")
	item := got.Datasets[0]
	require.Equal(t, "strategy", item.Producer)
	require.Equal(t, "inst_a", item.DatasetID)
	require.Equal(t, "disabled", item.Status)
	require.Equal(t, DatasetReasonHistorySeeding, item.Reason)
	require.Equal(t, "均线（a）", item.DisplayName)
}

// 有空间在历史补齐中、或补齐结束不到 24 小时：storage-view 上报的“View 跟随数据变更落后”记为正常（原因里保留落后的对象），
// 超过 24 小时恢复告警。关注项不带空间，这段时间里别的空间的 View 落后同样不告警（已知差别）。
func TestViewFollowAttentionRelaxedWhileAndAfterSeeding(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	memory := &SeedingMemory{}
	build := func(at time.Time, seeding bool) BusinessStatus {
		query := openOverviewMetrics(t, func(db *gorm.DB) {
			seedOverviewMetricForInstance(t, db, "view-follow", "storage-view", "storage-view@storage", "moox_attention_active",
				`{"kind":"view_follow_lagging","name":"View 跟随数据变更落后","severity":"critical","detail":"stockus/kline_5m 自 08:00 起没有追上"}`, 1, at)
			if seeding {
				seedOverviewMetricForInstance(t, db, "seeding-enabled", "strategy", "strategy@control", "moox_strategy_dataset_enabled", `{"dataset_id":"inst_a","freq":"5m","space_id":"stockus"}`, -1, at)
			}
		})
		overview, err := (Builder{Metrics: query, Now: func() time.Time { return at }, Seeding: memory, Policy: testRealtimePolicy()}).buildForTest(t.Context(), "")
		require.NoError(t, err)
		for _, item := range overview.BusinessChecks {
			if item.CheckID == "attention:storage-view:view_follow_lagging" {
				return item
			}
		}
		t.Fatal("没有 View 跟随的关注项")
		return BusinessStatus{}
	}
	item := build(now, true)
	require.Equal(t, "healthy", item.Status, "补齐中不告警")
	require.Contains(t, item.Reason, "stockus")
	require.Contains(t, item.Reason, "stockus/kline_5m", "原因里保留落后的对象")
	item = build(now.Add(23*time.Hour), false)
	require.Equal(t, "healthy", item.Status, "补齐结束后 24 小时内仍不告警")
	item = build(now.Add(25*time.Hour), false)
	require.Equal(t, "down", item.Status, "超过 24 小时恢复告警")
	// K 线新鲜度按同一份记忆判断（SetSeeding(memory.Active)）：只认记下过补齐的空间，宽限同为 24 小时。
	require.True(t, memory.Active("stockus", now.Add(23*time.Hour)))
	require.False(t, memory.Active("crypto", now))
	require.False(t, memory.Active("stockus", now.Add(25*time.Hour)))
}

// 消除 N+1 回查后，健康概览对 t_monitor_metric_series 按前缀/集合批量读取并在内存组装：
// 数据集数量从 1 增至 20 时，SQL 查询次数保持常量 O(1)，不再随数据集数线性暴涨。
func TestBuilderBuildDatasetsUsesConstantSQLQueriesWithoutNPlusOne(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	run := func(datasetCount int) (Overview, int64) {
		manager, err := store.Open(filepath.Join(t.TempDir(), fmt.Sprintf("monitor-%d.db", datasetCount)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = manager.Close() })
		require.NoError(t, manager.ApplySchema(schema.SQL()))

		query, err := store.WithDatabase(manager, func(db *gorm.DB) *monmetrics.QueryService {
			seedOverviewMetricForInstance(t, db, "factor-inventory", "factor-mgr", "factor-mgr@control",
				"moox_factor_dataset_inventory_last_success_timestamp_seconds", `{}`, float64(now.Unix()), now)
			for i := 0; i < datasetCount; i++ {
				ds := fmt.Sprintf("dataset_factor_%02d", i)
				labels := fmt.Sprintf(`{"dataset_id":"%s","freq":"1m","space_id":"crypto"}`, ds)
				infoLabels := fmt.Sprintf(`{"dataset_id":"%s","freq":"1m","name":"因子 %02d","space_id":"crypto"}`, ds, i)
				ts := float64(now.Add(-time.Minute).Unix())
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-en-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_enabled", labels, 1, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-iv-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_expected_interval_seconds", labels, 60, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-run-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_last_run_timestamp_seconds", labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-ok-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_last_success_timestamp_seconds", labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-in-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_input_watermark_timestamp_seconds", labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-out-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_output_watermark_timestamp_seconds", labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("f-info-%d", i), "factor-mgr", "factor-mgr@control", "moox_factor_dataset_info", infoLabels, 1, now)

				seedOverviewMetricForInstance(t, db, fmt.Sprintf("s-run-%d", i), "storage-primary", "storage-primary@storage", "moox_storage_dataset_last_run_timestamp_seconds", labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("s-ok-%d", i), "storage-primary", "storage-primary@storage", "moox_storage_dataset_last_success_timestamp_seconds", labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("s-out-%d", i), "storage-primary", "storage-primary@storage", "moox_storage_dataset_output_watermark_timestamp_seconds", labels, ts, now)

				seedOverviewMetricForInstance(t, db, fmt.Sprintf("v-out-%d", i), "storage-view", "storage-view@storage", viewWatermarkMetric, labels, ts, now)
				seedOverviewMetricForInstance(t, db, fmt.Sprintf("v-arr-%d", i), "storage-view", "storage-view@storage", viewArrivalMetric, labels, float64(now.Add(2*time.Second).Unix()), now)
			}
			return monmetrics.NewQueryService(monmetrics.NewMetricMessageStore(db), nil)
		})
		require.NoError(t, err)

		var sqlQueries atomic.Int64
		_, err = store.WithDatabase(manager, func(db *gorm.DB) error {
			if cbErr := db.Callback().Query().Before("gorm:query").Register("test:count_overview_query", func(*gorm.DB) {
				sqlQueries.Add(1)
			}); cbErr != nil {
				return cbErr
			}
			return db.Callback().Raw().Before("gorm:raw").Register("test:count_overview_raw", func(*gorm.DB) {
				sqlQueries.Add(1)
			})
		})
		require.NoError(t, err)

		overview, err := (Builder{
			Metrics:   query,
			Inventory: cryptoInventory,
			Now:       func() time.Time { return now },
			Policy:    testRealtimePolicy(),
		}).Build(t.Context(), "")
		require.NoError(t, err)
		return overview, sqlQueries.Load()
	}

	one, queriesOne := run(1)
	twenty, queriesTwenty := run(20)
	require.Len(t, one.Datasets, 3)
	require.Len(t, twenty.Datasets, 60)
	require.Equal(t, queriesOne, queriesTwenty, "数据集从 1 增至 20 时 SQL 查询次数应保持常量（无 N+1）")
	require.LessOrEqual(t, queriesTwenty, int64(12), "20 个数据集（60 条视图/生产者行）应在少量批量查询内完成")

	var sawFactorName, sawViewDelay bool
	for _, item := range twenty.Datasets {
		require.Equal(t, "healthy", item.Status, "%s/%s reason=%s", item.Producer, item.DatasetID, item.Reason)
		if item.Producer == "factor" && item.DatasetID == "dataset_factor_19" && item.DisplayName == "因子 19" {
			sawFactorName = true
		}
		if item.Producer == "storage_view" && item.DatasetID == "dataset_factor_19" && item.DelayKnown && item.DelaySeconds == 2 {
			sawViewDelay = true
		}
	}
	require.True(t, sawFactorName, "批量组装应保留 _dataset_info 展示名称")
	require.True(t, sawViewDelay, "批量组装应保留 storage_view 到达延迟")
}
