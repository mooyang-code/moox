package metrics

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	metricspb "github.com/mooyang-code/moox/packages/metricspb"
	"gorm.io/gorm"
)

func openIngestStore(t *testing.T) (*store.Store, *MetricMessageStore) {
	t.Helper()
	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	requireNoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	requireNoError(t, mgr.ApplySchema(schema.SQL()))
	return mgr, metricMessageStoreForTest(t, mgr)
}

// 同一份上报重复提交（网关超时后重发）不多出数据，最新值不变；更新的上报照常推进最新值。
func TestCommitIngestRepeatedReportIsIdempotentAndKeepsNewestLatest(t *testing.T) {
	_, r := openIngestStore(t)
	at := time.Unix(10, 0).UTC()
	report := &metricspb.MetricReport{ServiceName: "svc", InstanceId: "i", BootId: "b", Sequence: 1}
	s := Sample{SeriesID: "series", ServiceName: "svc", InstanceID: "i", MetricName: "g", MetricType: "gauge", Value: 1, ObservedAt: at, MessageID: "b-1"}
	requireNoError(t, r.CommitIngest(context.Background(), at, report, []Sample{s}))
	requireNoError(t, r.CommitIngest(context.Background(), at.Add(time.Second), report, []Sample{s}))
	var count int64
	requireNoError(t, r.db.Model(&MetricSeries{}).Count(&count).Error)
	if count != 1 {
		t.Fatalf("重复提交后序列数 %d，应为 1", count)
	}
	latest, err := r.GetLatest(context.Background(), "series")
	requireNoError(t, err)
	if latest.Value != 1 || latest.ObservedAt != at.UnixMilli() {
		t.Fatalf("重复提交改了最新值：%+v", latest)
	}

	report.Sequence = 2
	s.Value, s.ObservedAt, s.MessageID = 2, at.Add(30*time.Second), "b-2"
	requireNoError(t, r.CommitIngest(context.Background(), s.ObservedAt, report, []Sample{s}))
	latest, err = r.GetLatest(context.Background(), "series")
	requireNoError(t, err)
	if latest.Value != 2 || latest.ObservedAt != s.ObservedAt.UnixMilli() {
		t.Fatalf("最新值没有推进：%+v", latest)
	}
}

func TestCommitIngestDoesNotMoveSeriesLastSeenBackwards(t *testing.T) {
	mgr, r := openIngestStore(t)
	report := &metricspb.MetricReport{ServiceName: "svc", InstanceId: "i", BootId: "b"}
	newSample := func(at time.Time, id string) Sample {
		return Sample{SeriesID: "series", ServiceName: "svc", InstanceID: "i", MetricName: "g", MetricType: "gauge", Value: 1, ObservedAt: at, MessageID: id}
	}
	newest := time.Unix(20, 0).UTC()
	requireNoError(t, r.CommitIngest(context.Background(), time.Now(), report, []Sample{newSample(newest, "new")}))
	requireNoError(t, r.CommitIngest(context.Background(), time.Now(), report, []Sample{newSample(newest.Add(-time.Minute), "old")}))
	var series MetricSeries
	var queryErr error
	_, err := store.WithDatabase(mgr, func(db *gorm.DB) struct{} {
		queryErr = db.Where("c_series_id = ?", "series").First(&series).Error
		return struct{}{}
	})
	requireNoError(t, err)
	requireNoError(t, queryErr)
	if series.LastSeenAt != newest.UnixMilli() {
		t.Fatalf("series last_seen_at=%d, want %d", series.LastSeenAt, newest.UnixMilli())
	}
}

func TestCommitIngestDoesNotMoveDatasetWatermarkBackwardsAfterRestart(t *testing.T) {
	_, r := openIngestStore(t)
	report := &metricspb.MetricReport{ServiceName: "factor", InstanceId: "factor@node-a", BootId: "boot-a"}
	name := "moox_factor_dataset_output_watermark_timestamp_seconds"
	requireNoError(t, r.CommitIngest(context.Background(), time.Now(), report, []Sample{{SeriesID: "watermark", ServiceName: "factor", InstanceID: "factor@node-a", MetricName: name, MetricType: "gauge", Value: 200, ObservedAt: time.Unix(20, 0).UTC(), MessageID: "new"}}))
	requireNoError(t, r.CommitIngest(context.Background(), time.Now(), report, []Sample{{SeriesID: "watermark", ServiceName: "factor", InstanceID: "factor@node-a", MetricName: name, MetricType: "gauge", Value: 100, ObservedAt: time.Unix(21, 0).UTC(), MessageID: "restart"}}))
	latest, err := r.GetLatest(context.Background(), "watermark")
	requireNoError(t, err)
	if latest.Value != 200 {
		t.Fatalf("watermark regressed to %v", latest.Value)
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// 上报方的最后上报时间记收到上报的时刻，只前进不后退。
func TestCommitIngestRecordsProducerLastSeenAndNeverMovesBackwards(t *testing.T) {
	mgr, r := openIngestStore(t)
	report := &metricspb.MetricReport{ServiceName: "eventbus", InstanceId: "eventbus@control", BootId: "boot-a", NodeId: "control"}
	lastSeen := func() time.Time {
		t.Helper()
		var service MetricService
		var queryErr error
		_, err := store.WithDatabase(mgr, func(db *gorm.DB) struct{} {
			queryErr = db.Where("c_service_name = ?", "eventbus").First(&service).Error
			return struct{}{}
		})
		requireNoError(t, err)
		requireNoError(t, queryErr)
		return time.UnixMilli(service.LastSeenAt).UTC()
	}

	recent := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Millisecond)
	requireNoError(t, r.CommitIngest(context.Background(), recent, report, nil))
	if got := lastSeen(); !got.Equal(recent) {
		t.Fatalf("last_seen_at=%s, want the receive time %s", got, recent)
	}

	// 时间更早的提交不能把 last_seen 往回拨。
	requireNoError(t, r.CommitIngest(context.Background(), recent.Add(-time.Hour), report, nil))
	if got := lastSeen(); !got.Equal(recent) {
		t.Fatalf("an older commit moved last_seen_at back to %s", got)
	}
}
