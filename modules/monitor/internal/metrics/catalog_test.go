package metrics

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBoundedPage(t *testing.T) {
	offset, limit := boundedPage(-1, 0)
	assert.Equal(t, 0, offset)
	assert.Equal(t, 50, limit)
	offset, limit = boundedPage(10, 1000)
	assert.Equal(t, 10, offset)
	assert.Equal(t, 500, limit)
}

func TestCurrentBootIDsPrefersNewestCtimeAmongFreshBoots(t *testing.T) {
	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })
	require.NoError(t, mgr.ApplySchema(schema.SQL()))
	messageStore := metricMessageStoreForTest(t, mgr)
	now := time.Date(2026, 9, 15, 12, 30, 0, 0, time.UTC)
	require.NoError(t, messageStore.db.Create([]MetricService{
		{
			ServiceName: "factor-mgr", InstanceID: "factor-mgr@control", NodeID: "control",
			BootID: "old-boot", Version: "old", LastSeenAt: now.UnixMilli(), CreatedAt: now.Add(-72 * time.Hour).UnixMilli(),
		},
		{
			ServiceName: "factor-mgr", InstanceID: "factor-mgr@control", NodeID: "control",
			BootID: "new-boot", Version: "new", LastSeenAt: now.Add(-time.Second).UnixMilli(), CreatedAt: now.Add(-time.Minute).UnixMilli(),
		},
		{
			ServiceName: "factor-mgr", InstanceID: "factor-mgr@control", NodeID: "control",
			BootID: "stale-boot", Version: "stale", LastSeenAt: now.Add(-time.Hour).UnixMilli(), CreatedAt: now.Add(-time.Hour).UnixMilli(),
		},
	}).Error)

	got, err := NewCatalog(messageStore).CurrentBootIDs(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, "new-boot", got[ReporterInstanceKey("factor-mgr", "factor-mgr@control")])
}

func TestListServicesCountsLogicalInstancesInsteadOfBootHistory(t *testing.T) {
	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })
	require.NoError(t, mgr.ApplySchema(schema.SQL()))
	messageStore := metricMessageStoreForTest(t, mgr)
	now := time.Now().UTC().Truncate(time.Second)
	boots := make([]MetricService, 1001)
	for i := range boots {
		boots[i] = MetricService{
			ServiceName: "monitor", InstanceID: "monitor@node-a", NodeID: "node-a",
			BootID: fmt.Sprintf("boot-%04d", i), LastSeenAt: now.Add(time.Duration(i) * time.Second).UnixMilli(),
		}
	}
	require.NoError(t, messageStore.db.CreateInBatches(boots, 100).Error)

	rows, total, err := NewCatalog(messageStore).ListServicesAt(context.Background(), events.SystemSpaceID, 0, 10, now.Add(1001*time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, rows, 1)
	require.Equal(t, "boot-1000", rows[0].BootID)
}

func TestCanonicalJSON(t *testing.T) {
	assert.Equal(t, `{"a":1}`, canonicalJSON(`{"a":1}`))
	assert.Equal(t, "not-json", canonicalJSON("not-json"))
}

func TestMetricCatalogNoDataAfter(t *testing.T) {
	c := NewCatalog(nil)
	assert.Equal(t, 2*time.Minute, c.NoDataAfter())
	c.SetNoDataAfter(5 * time.Minute)
	assert.Equal(t, 5*time.Minute, c.NoDataAfter())
}

func TestListSeriesByPrefixAndByNames(t *testing.T) {
	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })
	require.NoError(t, mgr.ApplySchema(schema.SQL()))
	messageStore := metricMessageStoreForTest(t, mgr)
	nowMs := time.Now().UTC().Truncate(time.Millisecond).UnixMilli()
	require.NoError(t, messageStore.db.Create([]MetricSeries{
		{ServiceName: "factor-mgr", InstanceID: "factor-mgr@a", SeriesID: "s1", MetricName: "moox_factor_dataset_enabled", LabelsJSON: `{"dataset_id":"d1"}`, Value: 1, ObservedAt: nowMs, LastSeenAt: nowMs},
		{ServiceName: "factor-mgr", InstanceID: "factor-mgr@a", SeriesID: "s2", MetricName: "moox_factor_dataset_last_run_timestamp_seconds", LabelsJSON: `{"dataset_id":"d1"}`, Value: 100, ObservedAt: nowMs, LastSeenAt: nowMs},
		{ServiceName: "factor-mgr", InstanceID: "factor-mgr@a", SeriesID: "s3", MetricName: "mooxXfactor_dataset_enabled", LabelsJSON: `{}`, Value: 1, ObservedAt: nowMs, LastSeenAt: nowMs},
		{ServiceName: "factor-mgr", InstanceID: "factor-mgr@a", SeriesID: "s4", MetricName: "moox_factor_other", LabelsJSON: `{}`, Value: 1, ObservedAt: nowMs, LastSeenAt: nowMs},
		{ServiceName: "collector", InstanceID: "collector@a", SeriesID: "s5", MetricName: "moox_factor_dataset_enabled", LabelsJSON: `{}`, Value: 1, ObservedAt: nowMs, LastSeenAt: nowMs},
	}).Error)

	catalog := NewCatalog(messageStore)
	names, total, err := catalog.ListNames(context.Background(), "factor-mgr", 0, 10)
	require.NoError(t, err)
	require.EqualValues(t, 4, total)
	require.Len(t, names, 4)
	assert.Equal(t, nowMs, names[0].LastSeenAt.UnixMilli())

	byPrefix, err := catalog.ListSeriesByPrefix(context.Background(), "factor-mgr", "moox_factor_dataset_", 10)
	require.NoError(t, err)
	require.Len(t, byPrefix, 2)
	assert.Equal(t, []string{"s1", "s2"}, []string{byPrefix[0].SeriesID, byPrefix[1].SeriesID})
	assert.Equal(t, float64(100), byPrefix[1].Value)

	_, err = catalog.ListSeriesByPrefix(context.Background(), "factor-mgr", "moox_factor_dataset_", 1)
	require.Error(t, err)
	_, err = catalog.ListSeriesByPrefix(context.Background(), "factor-mgr", "", 10)
	require.Error(t, err)

	byNames, err := catalog.ListSeriesByNames(context.Background(), "factor-mgr", []string{"moox_factor_dataset_enabled", "moox_factor_other"}, 10)
	require.NoError(t, err)
	require.Len(t, byNames, 2)
	assert.Equal(t, []string{"s1", "s4"}, []string{byNames[0].SeriesID, byNames[1].SeriesID})

	_, err = catalog.ListSeriesByNames(context.Background(), "factor-mgr", []string{"moox_factor_dataset_enabled", "moox_factor_other"}, 1)
	require.Error(t, err)
	empty, err := catalog.ListSeriesByNames(context.Background(), "factor-mgr", nil, 10)
	require.NoError(t, err)
	require.Empty(t, empty)
}
