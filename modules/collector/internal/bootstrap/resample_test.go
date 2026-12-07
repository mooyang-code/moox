package bootstrap

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	collectorresample "github.com/mooyang-code/moox/modules/collector/internal/resample"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/stretchr/testify/require"
)

type bootstrapResampleSource struct {
	subjects []string
}

func (s bootstrapResampleSource) GetDataset(_ context.Context, spaceID, _ string) (storagesource.DatasetInfo, error) {
	info := storagesource.DatasetInfo{
		Alignment:   "epoch_utc",
		SubjectTags: []string{"tag"},
		ColumnTypes: map[string]storagepb.FieldValueType{
			"open":   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"high":   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"low":    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"close":  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		},
	}
	if spaceID == "stockcn" {
		info.Alignment = "session"
		info.Attributes = map[string]string{"calendar": "cn_stock"}
	}
	return info, nil
}

func (s bootstrapResampleSource) ResolveSubjects(context.Context, string, []string) ([]domain.Subject, error) {
	out := make([]domain.Subject, len(s.subjects))
	for i, id := range s.subjects {
		out[i] = domain.Subject{SubjectID: id}
	}
	return out, nil
}

type bootstrapResampleStorage struct {
	mu       sync.Mutex
	rows     map[string]*storagepb.Row
	reported []*storagepb.DatasetPeriodCompletedMarker
}

func newBootstrapResampleStorage() *bootstrapResampleStorage {
	return &bootstrapResampleStorage{rows: map[string]*storagepb.Row{}}
}

func bootstrapRowKeyText(key *storagepb.RowKey) string {
	ts := key.GetTimeSeries()
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s", key.GetSpaceId(), key.GetDatasetId(), ts.GetSubjectId(), ts.GetFrequency(), ts.GetDataTime(), ts.GetSeriesTag())
}

func (s *bootstrapResampleStorage) putOHLCV(space, dataset, subject, freq, tag string, at time.Time) {
	double := func(name string, value float64) *storagepb.FieldValue {
		return &storagepb.FieldValue{FieldId: name, Value: &storagepb.TypedValue{Value: &storagepb.TypedValue_DoubleValue{DoubleValue: value}}}
	}
	row := &storagepb.Row{
		Key: &storagepb.RowKey{
			SpaceId: space, DatasetId: dataset,
			Kind: &storagepb.RowKey_TimeSeries{TimeSeries: &storagepb.TimeSeriesRowKey{
				SubjectId: subject, Frequency: freq, DataTime: at.UTC().Format(time.RFC3339Nano), SeriesTag: tag,
			}},
		},
		Fields: []*storagepb.FieldValue{double("open", 1), double("high", 2), double("low", 0.5), double("close", 1.5), double("volume", 10)},
	}
	s.mu.Lock()
	s.rows[bootstrapRowKeyText(row.GetKey())] = row
	s.mu.Unlock()
}

func (s *bootstrapResampleStorage) ReadRows(_ context.Context, keys []*storagepb.RowKey, _ []string) ([]*storagepb.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*storagepb.Row
	for _, key := range keys {
		if row, ok := s.rows[bootstrapRowKeyText(key)]; ok {
			out = append(out, &storagepb.Row{Key: key, Fields: row.GetFields()})
		}
	}
	return out, nil
}

func (s *bootstrapResampleStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range rows {
		s.rows[bootstrapRowKeyText(row.GetKey())] = row
	}
	return nil
}

func (s *bootstrapResampleStorage) GetPeriodMarker(_ context.Context, _, datasetID, causeEventID string, periodTime int64) (*storagepb.DatasetPeriodCompletedMarker, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, marker := range s.reported {
		if marker.GetDatasetId() == datasetID && marker.GetCauseEventId() == causeEventID && marker.GetPeriodTime() == periodTime {
			return marker, true, nil
		}
	}
	return nil, false, nil
}

func (s *bootstrapResampleStorage) ReportPeriodCompleted(_ context.Context, _ string, marker *storagepb.DatasetPeriodCompletedMarker) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reported = append(s.reported, marker)
	return nil
}

// M4：模块处于 StagePaused 时 resampleRuntime.tick 跳过兜底检查；进入 StageResuming/StageRunning 后照常运行，
// 且仍跳过手工暂停（PausedSpaces）的空间。
func TestResampleRuntimeTickSkipsFallbackWhileSystemOrSpacePaused(t *testing.T) {
	life, _, db := newLifecycleFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 10, 17, 30, 0, time.UTC)

	storage := newBootstrapResampleStorage()
	params := `{"source_dataset_id":"dataset_src","source_frequency":"5m","source_series_tag":"venue:binance","target_frequency":"15m"}`
	for _, tc := range []struct {
		space, taskID, targetID string
	}{
		{"crypto", "task-crypto", "dataset_crypto_15m"},
		{"sandbox", "task-sandbox", "dataset_sandbox_15m"},
	} {
		require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
			SpaceID: tc.space, TaskID: tc.taskID, DataType: "kline_resample", CollectParams: params,
			Enabled: true, ResultDatasetID: tc.targetID, PrepareState: domain.PrepareStateReady,
		}))
		for at := time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC); at.Before(time.Date(2026, 10, 21, 10, 15, 0, 0, time.UTC)); at = at.Add(5 * time.Minute) {
			storage.putOHLCV(tc.space, "dataset_src", "BTC", "5m", "venue:binance", at)
		}
	}

	engine := &collectorresample.Engine{Primary: storage, Markers: storage, State: db.Resample(), Now: func() time.Time { return now }}
	rt := &resampleRuntime{
		cfg:  KlineResampleConfig{ScanTimeout: 5 * time.Second},
		life: life,
		now:  func() time.Time { return now },
		fallback: &collectorresample.Fallback{
			Tasks:        db.Tasks(),
			Source:       bootstrapResampleSource{subjects: []string{"BTC"}},
			SystemPaused: func() bool { return collectionStopped(life) },
			PausedSpaces: db.FetchPlans().PausedSpaces,
			Engine:       engine,
			Config:       collectorresample.FallbackConfig{LookbackBars: 1},
		},
	}

	// 1. 全局 StagePaused：跳过全部空间的 fallback。
	_, err := life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause, PauseKind: lifecycle.PauseSystem, ManualRelease: true})
	require.NoError(t, err)
	require.Equal(t, lifecycle.StagePaused, life.Stage())
	rt.tick(ctx)
	require.Empty(t, storage.reported, "全局 StagePaused 时不执行兜底检查")

	// 2. 手工暂停 sandbox，进入 StageResuming：crypto 正常兜底，sandbox 跳过。
	require.NoError(t, db.FetchPlans().SetPaused(ctx, "sandbox", true))
	_, err = life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdResume, PauseKind: lifecycle.PauseSystem, ManualRelease: true})
	require.NoError(t, err)
	require.Equal(t, lifecycle.StageResuming, life.Stage())
	rt.tick(ctx)
	require.Len(t, storage.reported, 1, "StageResuming 时仅未暂停空间执行兜底")
	require.Equal(t, "dataset_crypto_15m", storage.reported[0].GetDatasetId())

	// 3. 放行至 StageRunning 并解除 sandbox 手工暂停：sandbox 也正常兜底。
	_, err = life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdRelease})
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().SetPaused(ctx, "sandbox", false))
	rt.tick(ctx)
	require.Len(t, storage.reported, 2)
	require.Equal(t, "dataset_sandbox_15m", storage.reported[1].GetDatasetId())
}
