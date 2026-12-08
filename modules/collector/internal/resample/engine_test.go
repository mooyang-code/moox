package resample

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketstorage"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

// fakeStorage 是内存里的 Primary 与完成标记存储：按行键保存行，记录每次写入与上报的标记。
type fakeStorage struct {
	mu        sync.Mutex
	rows      map[string]*storagepb.Row
	upserts   [][]*storagepb.Row
	markers   map[string]*storagepb.DatasetPeriodCompletedMarker
	reported  []*storagepb.DatasetPeriodCompletedMarker
	reportErr error
	readErr   error
	// afterUpsert 非空时，下一次写入成功后调用一次。
	afterUpsert func()
}

func newFakeStorage() *fakeStorage {
	return &fakeStorage{rows: map[string]*storagepb.Row{}, markers: map[string]*storagepb.DatasetPeriodCompletedMarker{}}
}

func markerKey(spaceID, datasetID, causeEventID string, periodTime int64) string {
	return fmt.Sprintf("%s|%s|%s|%d", spaceID, datasetID, causeEventID, periodTime)
}

func keyText(key *storagepb.RowKey) string {
	series := key.GetTimeSeries()
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s", key.GetSpaceId(), key.GetDatasetId(), series.GetSubjectId(), series.GetFrequency(), series.GetDataTime(), series.GetSeriesTag())
}

func (f *fakeStorage) ReadRows(_ context.Context, keys []*storagepb.RowKey, _ []string) ([]*storagepb.Row, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	var out []*storagepb.Row
	for _, key := range keys {
		if row, ok := f.rows[keyText(key)]; ok {
			out = append(out, &storagepb.Row{Key: key, Fields: row.GetFields()})
		}
	}
	return out, nil
}

func (f *fakeStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts = append(f.upserts, rows)
	for _, row := range rows {
		f.rows[keyText(row.GetKey())] = row
	}
	if hook := f.afterUpsert; hook != nil {
		f.afterUpsert = nil
		f.mu.Unlock()
		hook()
		f.mu.Lock()
	}
	return nil
}

func (f *fakeStorage) GetPeriodMarker(_ context.Context, spaceID, datasetID, causeEventID string, periodTime int64) (*storagepb.DatasetPeriodCompletedMarker, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	marker, ok := f.markers[markerKey(spaceID, datasetID, causeEventID, periodTime)]
	return marker, ok, nil
}

func (f *fakeStorage) ReportPeriodCompleted(_ context.Context, spaceID string, marker *storagepb.DatasetPeriodCompletedMarker) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reportErr != nil {
		return f.reportErr
	}
	f.reported = append(f.reported, marker)
	f.markers[markerKey(spaceID, marker.GetDatasetId(), marker.GetCauseEventId(), marker.GetPeriodTime())] = marker
	return nil
}

// putMarker 直接放一份完成标记（模拟另一路已经上报过这一期）。
func (f *fakeStorage) putMarker(task *Task, bucket barclock.Bucket, universe, failed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	marker := periodMarker(task, bucket, uniqueSorted(universe), failed, time.Unix(0, 0).UTC())
	f.markers[markerKey(task.Spec.SpaceID, marker.GetDatasetId(), marker.GetCauseEventId(), marker.GetPeriodTime())] = marker
}

func (f *fakeStorage) putSource(space, dataset, subject, freq, tag string, at time.Time, open, high, low, closeValue, volume, quote float64, trades int64) {
	row := &storagepb.Row{
		Key:    rowKey(space, dataset, subject, freq, at, tag),
		Fields: []*storagepb.FieldValue{doubleField("open", open), doubleField("high", high), doubleField("low", low), doubleField("close", closeValue), doubleField("volume", volume), doubleField("quote_volume", quote), intField("trade_num", trades)},
	}
	f.rows[keyText(row.GetKey())] = row
}

func (f *fakeStorage) target(space, dataset, subject, freq, tag string, at time.Time) *storagepb.Row {
	return f.rows[keyText(rowKey(space, dataset, subject, freq, at, tag))]
}

func closeOf(row *storagepb.Row) float64 {
	for _, field := range row.GetFields() {
		if field.GetFieldId() == "close" {
			return field.GetValue().GetDoubleValue()
		}
	}
	return -1
}

func openState(t *testing.T) *store.Store {
	t.Helper()
	mgr, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	require.NoError(t, mgr.ApplySchema(schema.AllSQL()))
	return mgr
}

func sourceInfoForSpace(space string) storagesource.DatasetInfo {
	switch space {
	case "stockcn":
		return storagesource.DatasetInfo{
			Alignment:   "session",
			Attributes:  map[string]string{"calendar": "cn_stock"},
			ColumnTypes: stockColumnTypes(),
		}
	case "crypto":
		return storagesource.DatasetInfo{
			Alignment:   "epoch_utc",
			ColumnTypes: cryptoColumnTypes(),
		}
	default:
		return storagesource.DatasetInfo{
			Alignment:   "epoch_utc",
			ColumnTypes: ohlcvColumnTypes(),
		}
	}
}

func makeTask(t *testing.T, space, source, target string) *Task {
	t.Helper()
	return makeTaskWithSource(t, space, source, target, sourceInfoForSpace(space))
}

func makeTaskWithSource(t *testing.T, space, source, target string, info storagesource.DatasetInfo) *Task {
	t.Helper()
	params := `{"source_dataset_id":"dataset_src","source_frequency":"` + source + `","source_series_tag":"venue:binance","target_frequency":"` + target + `"}`
	task, err := NewTaskForSource(domain.CollectionTask{SpaceID: space, TaskID: "task", DataType: "kline_resample", CollectParams: params, Enabled: true, ResultDatasetID: "dataset_task"}, info)
	require.NoError(t, err)
	return task
}

func utc(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed.UTC()
}

func TestRunBucketAggregatesFiveMinuteBarsIntoFortyFiveMinutes(t *testing.T) {
	storage := newFakeStorage()
	task := makeTask(t, "crypto", "5m", "45m")
	bucket, _, err := task.Clock.BucketAt(utc("2026-10-21T09:50:00Z"))
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-21T09:45:00Z"), bucket.Start)
	for index := 0; index < 9; index++ {
		at := bucket.Start.Add(time.Duration(index) * 5 * time.Minute)
		for _, subject := range []string{"BTC", "ETH"} {
			price := float64(100 + index)
			storage.putSource("crypto", "dataset_src", subject, "5m", "venue:binance", at, price, price+5, price-5, price+1, 2, 20, 3)
		}
	}
	// ETH 缺一根：被跳过，不输出半根。
	delete(storage.rows, keyText(rowKey("crypto", "dataset_src", "ETH", "5m", bucket.Start.Add(20*time.Minute), "venue:binance")))

	engine := &Engine{Primary: storage}
	result, err := engine.RunBucket(context.Background(), task, bucket, []string{"BTC", "ETH"})
	require.NoError(t, err)
	require.Equal(t, 1, result.Written)
	require.Len(t, result.Skipped, 1)
	require.Equal(t, "ETH", result.Skipped[0].SubjectID)

	row := storage.target("crypto", "dataset_task", "BTC", "45m", "venue:binance", bucket.Key)
	require.NotNil(t, row)
	var open, high, low, closeValue, volume, trades float64
	for _, field := range row.GetFields() {
		switch field.GetFieldId() {
		case "open":
			open = field.GetValue().GetDoubleValue()
		case "high":
			high = field.GetValue().GetDoubleValue()
		case "low":
			low = field.GetValue().GetDoubleValue()
		case "close":
			closeValue = field.GetValue().GetDoubleValue()
		case "volume":
			volume = field.GetValue().GetDoubleValue()
		case "trade_num":
			trades = float64(field.GetValue().GetIntValue())
		}
	}
	require.Equal(t, 100.0, open)
	require.Equal(t, 113.0, high, "最后一根 high = 108+5")
	require.Equal(t, 95.0, low)
	require.Equal(t, 109.0, closeValue)
	require.Equal(t, 18.0, volume)
	require.Equal(t, 27.0, trades)
	require.Nil(t, storage.target("crypto", "dataset_task", "ETH", "45m", "venue:binance", bucket.Key))
}

func TestRunBucketIsIdempotentForRepeatedExecution(t *testing.T) {
	storage := newFakeStorage()
	task := makeTask(t, "crypto", "5m", "15m")
	bucket, _, _ := task.Clock.BucketAt(utc("2026-10-21T10:01:00Z"))
	for index := 0; index < 3; index++ {
		storage.putSource("crypto", "dataset_src", "BTC", "5m", "venue:binance", bucket.Start.Add(time.Duration(index)*5*time.Minute), 1, 2, 0.5, float64(index), 1, 1, 1)
	}
	engine := &Engine{Primary: storage}
	for i := 0; i < 3; i++ {
		result, err := engine.RunBucket(context.Background(), task, bucket, []string{"BTC"})
		require.NoError(t, err)
		require.Equal(t, 1, result.Written)
	}
	require.Len(t, storage.rows, 4, "3 根源 + 1 根目标，重复执行写的是同一行")
	require.Equal(t, 2.0, closeOf(storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", bucket.Key)))
}

func TestRunBucketAStockHourlyUsesTradingSessionBars(t *testing.T) {
	storage := newFakeStorage()
	task := makeTask(t, "stockcn", "1m", "1h")
	// 北京时间 10:30–11:30 的桶（02:30Z 起）正好 60 根 1m；11:30 之后是午休。
	bucket, ok, err := task.Clock.BucketAt(utc("2026-10-21T02:45:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, utc("2026-10-21T02:30:00Z"), bucket.Start)
	for index := 0; index < 60; index++ {
		storage.putSource("stockcn", "dataset_src", "600000", "1m", "venue:binance", bucket.Start.Add(time.Duration(index)*time.Minute), 10, 11, 9, 10+float64(index)/100, 100, 1000, 5)
	}
	engine := &Engine{Primary: storage}
	result, err := engine.RunBucket(context.Background(), task, bucket, []string{"600000"})
	require.NoError(t, err)
	require.Equal(t, 1, result.Written)
	row := storage.target("stockcn", "dataset_task", "600000", "1h", "venue:binance", bucket.Key)
	require.NotNil(t, row)
	require.InDelta(t, 10.59, closeOf(row), 1e-9)

	// 缺一根就不输出。
	delete(storage.rows, keyText(rowKey("stockcn", "dataset_src", "600000", "1m", bucket.Start.Add(7*time.Minute), "venue:binance")))
	delete(storage.rows, keyText(rowKey("stockcn", "dataset_task", "600000", "1h", bucket.Key, "venue:binance")))
	result, err = engine.RunBucket(context.Background(), task, bucket, []string{"600000"})
	require.NoError(t, err)
	require.Equal(t, 0, result.Written)
	require.Len(t, result.Skipped, 1)
}

type fakeAbsences struct{ absences []store.SourceAbsence }

func (f fakeAbsences) AbsencesIn(_ context.Context, _, _, _ string, subjects []string, from, to time.Time) ([]store.SourceAbsence, error) {
	var out []store.SourceAbsence
	for _, absence := range f.absences {
		if absence.From.Before(to) && absence.To.After(from) {
			out = append(out, absence)
		}
	}
	return out, nil
}

func TestRunBucketTreatsConfirmedSourceAbsencesAsNotExpected(t *testing.T) {
	storage := newFakeStorage()
	task := makeTask(t, "crypto", "5m", "15m")
	bucket, _, _ := task.Clock.BucketAt(utc("2026-10-21T10:01:00Z"))
	// 中间一根行情源确认没有。
	for _, index := range []int{0, 2} {
		storage.putSource("crypto", "dataset_src", "BTC", "5m", "venue:binance", bucket.Start.Add(time.Duration(index)*5*time.Minute), 1, 2, 0.5, float64(index), 1, 1, 1)
	}
	absence := store.SourceAbsence{SubjectID: "BTC", From: bucket.Start.Add(5 * time.Minute), To: bucket.Start.Add(10 * time.Minute)}
	engine := &Engine{Primary: storage, Absences: fakeAbsences{absences: []store.SourceAbsence{absence}}}
	result, err := engine.RunBucket(context.Background(), task, bucket, []string{"BTC"})
	require.NoError(t, err)
	require.Equal(t, 1, result.Written, "行情源确认没有的 K 线不计入应有数量")

	// 整个桶都确认没有（例如停牌）：不产出，也不算失败。
	other, _, _ := task.Clock.BucketAt(utc("2026-10-21T11:01:00Z"))
	engine.Absences = fakeAbsences{absences: []store.SourceAbsence{{SubjectID: "BTC", From: other.Start, To: other.End}}}
	result, err = engine.RunBucket(context.Background(), task, other, []string{"BTC"})
	require.NoError(t, err)
	require.Zero(t, result.Written)
	require.Len(t, result.Skipped, 1)
	require.Contains(t, result.Skipped[0].Reason, "确认行情源没有")
}

func TestRunBucketPropagatesSourceReadFailure(t *testing.T) {
	storage := newFakeStorage()
	storage.readErr = errors.New("storage down")
	task := makeTask(t, "crypto", "5m", "15m")
	bucket, _, _ := task.Clock.BucketAt(utc("2026-10-21T10:01:00Z"))
	_, err := (&Engine{Primary: storage}).RunBucket(context.Background(), task, bucket, []string{"BTC"})
	require.ErrorContains(t, err, "storage down")
}

func completeFixture(t *testing.T, now time.Time) (*Engine, *fakeStorage, *Task, barclock.Bucket, *store.Store) {
	t.Helper()
	mgr := openState(t)
	storage := newFakeStorage()
	task := makeTask(t, "crypto", "5m", "15m")
	bucket, _, _ := task.Clock.BucketAt(now.Add(-10 * time.Minute))
	for index := 0; index < 3; index++ {
		for _, subject := range []string{"BTC", "ETH", "SOL"} {
			storage.putSource("crypto", "dataset_src", subject, "5m", "venue:binance", bucket.Start.Add(time.Duration(index)*5*time.Minute), 1, 2, 0.5, 1, 1, 1, 1)
		}
	}
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Absences: mgr.Backfill(), Now: func() time.Time { return now }}
	return engine, storage, task, bucket, mgr
}

// 事件主路径：没有标记时先写行再上报完成标记；全集取自源事件，源失败与合不出的标的都记进失败名单，状态是 degraded；
// 这一路不记补写通知（标记本身就是下游的通知）。
func TestCompleteBucketWritesRowsThenReportsMarker(t *testing.T) {
	now := utc("2026-10-21T10:16:00Z")
	engine, storage, task, bucket, mgr := completeFixture(t, now)
	ctx := context.Background()
	// XRP 在全集里但没有源数据：合不出，记为失败。
	result, err := engine.CompleteBucket(ctx, task, bucket, []string{"BTC", "ETH", "SOL", "XRP"}, []string{"SOL"})
	require.NoError(t, err)
	require.Equal(t, 2, result.Written)
	require.Len(t, result.Skipped, 1)
	require.Equal(t, "XRP", result.Skipped[0].SubjectID)

	require.Len(t, storage.upserts, 1, "先写行")
	require.Len(t, storage.reported, 1, "再上报标记")
	marker := storage.reported[0]
	require.Equal(t, "dataset_task", marker.GetDatasetId())
	require.Equal(t, "15m", marker.GetFrequency())
	require.Equal(t, bucket.Key.Unix(), marker.GetPeriodTime())
	require.Equal(t, "resample:dataset_task:"+strconv.FormatInt(bucket.Key.Unix(), 10), marker.GetCauseEventId())
	require.Equal(t, []string{"BTC", "ETH", "SOL", "XRP"}, marker.GetUniverseSubjectIds())
	require.Equal(t, []string{"SOL", "XRP"}, marker.GetFailedSubjects())
	require.Equal(t, "degraded", marker.GetStatus())
	require.Equal(t, now.UnixMilli(), marker.GetCompletedAt())

	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, notices, "上报完成标记的那次写入不记补写通知")
}

// 全集里每个标的都失败时照样上报（状态 degraded，失败名单是全集）：下游据此知道这一期到此为止，不必干等。
func TestCompleteBucketReportsEvenWhenEveryoneFails(t *testing.T) {
	now := utc("2026-10-21T10:16:00Z")
	engine, storage, task, bucket, _ := completeFixture(t, now)
	result, err := engine.CompleteBucket(context.Background(), task, bucket, []string{"BTC", "ETH"}, []string{"BTC", "ETH"})
	require.NoError(t, err)
	require.Zero(t, result.Written)
	require.Empty(t, storage.upserts)
	require.Len(t, storage.reported, 1)
	require.Equal(t, "degraded", storage.reported[0].GetStatus())
	require.Equal(t, []string{"BTC", "ETH"}, storage.reported[0].GetFailedSubjects())
}

// 已有标记（事件重投，或兜底检查先上报了）：只补标记里算失败的标的，记补写通知，不再上报。
func TestCompleteBucketWithExistingMarkerOnlyFillsFailedSubjects(t *testing.T) {
	now := utc("2026-10-21T10:16:00Z")
	engine, storage, task, bucket, mgr := completeFixture(t, now)
	ctx := context.Background()
	storage.putMarker(task, bucket, []string{"BTC", "ETH", "SOL"}, []string{"SOL"})

	result, err := engine.CompleteBucket(ctx, task, bucket, []string{"BTC", "ETH", "SOL"}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Written, "只补标记里失败的 SOL")
	require.Empty(t, storage.reported, "已有标记不再上报")
	require.Len(t, storage.upserts, 1)
	require.Equal(t, "SOL", storage.upserts[0][0].GetKey().GetTimeSeries().GetSubjectId())

	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, "SOL", notices[0].SubjectID)
	require.Equal(t, store.NoticeOriginResample, notices[0].Origin)
}

// 上报撞上 CONFLICT（另一路刚写下这一期的标记）：按已上报处理，这次写的行记补写通知。
func TestCompleteBucketTreatsMarkerConflictAsReported(t *testing.T) {
	now := utc("2026-10-21T10:16:00Z")
	engine, storage, task, bucket, mgr := completeFixture(t, now)
	ctx := context.Background()
	storage.reportErr = fmt.Errorf("%w: 已有内容不同的标记", marketstorage.ErrPeriodMarkerConflict)

	result, err := engine.CompleteBucket(ctx, task, bucket, []string{"BTC", "ETH"}, nil)
	require.NoError(t, err)
	require.Equal(t, 2, result.Written)
	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Len(t, notices, 2, "撞上已有标记时这次写的行记补写通知")
}

// 上报失败（不是 CONFLICT）要报错让事件重试：行已经写入，重试是幂等的。
func TestCompleteBucketPropagatesReportFailure(t *testing.T) {
	now := utc("2026-10-21T10:16:00Z")
	engine, storage, task, bucket, _ := completeFixture(t, now)
	storage.reportErr = errors.New("storage down")
	result, err := engine.CompleteBucket(context.Background(), task, bucket, []string{"BTC"}, nil)
	require.ErrorContains(t, err, "storage down")
	require.Equal(t, 1, result.Written)
}

// 历史作业只写行并记补写通知，不碰完成标记。
func TestRunBucketNeverTouchesMarkers(t *testing.T) {
	now := utc("2026-10-21T10:16:00Z")
	engine, storage, task, bucket, mgr := completeFixture(t, now)
	ctx := context.Background()
	result, err := engine.RunBucket(ctx, task, bucket, []string{"BTC", "ETH"})
	require.NoError(t, err)
	require.Equal(t, 2, result.Written)
	require.Empty(t, storage.reported)
	require.Empty(t, storage.markers)
	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Len(t, notices, 2)
	require.Empty(t, notices[0].JobID, "单桶补写的通知不带作业号")
}

func TestNewTaskRejectsPeriodsThatDoNotDivideTheSession(t *testing.T) {
	params := `{"source_dataset_id":"dataset_src","source_frequency":"1m","source_series_tag":"venue:x","target_frequency":"45m"}`
	_, err := NewTaskForSource(
		domain.CollectionTask{SpaceID: "stockcn", TaskID: "task", DataType: "kline_resample", CollectParams: params, ResultDatasetID: "dataset_task"},
		storagesource.DatasetInfo{Alignment: "session", Attributes: map[string]string{"calendar": "cn_stock"}, ColumnTypes: stockColumnTypes()},
	)
	require.ErrorContains(t, err, "不能整除")
	_, err = NewTaskForSource(
		domain.CollectionTask{SpaceID: "stockjp", TaskID: "task", DataType: "kline_resample", CollectParams: params, ResultDatasetID: "dataset_task"},
		storagesource.DatasetInfo{Alignment: "session", Attributes: map[string]string{"calendar": "jp_stock"}, ColumnTypes: ohlcvColumnTypes()},
	)
	require.ErrorContains(t, err, "交易日历")
}

// 任意 5 列 OHLCV 外部导入数据集（位于自定义空间，无 quote_volume/trade_num/amount）均可直接合成。
func TestRunBucketResamplesPlainFiveColumnOHLCVInCustomSpace(t *testing.T) {
	storage := newFakeStorage()
	task := makeTaskWithSource(t, "sandbox", "5m", "15m", storagesource.DatasetInfo{
		Alignment:   "epoch_utc",
		ColumnTypes: ohlcvColumnTypes(),
	})
	bucket, _, err := task.Clock.BucketAt(utc("2026-10-21T10:01:00Z"))
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		at := bucket.Start.Add(time.Duration(i) * 5 * time.Minute)
		row := &storagepb.Row{
			Key: rowKey("sandbox", "dataset_src", "EXT1", "5m", at, "venue:binance"),
			Fields: []*storagepb.FieldValue{
				doubleField("open", 10+float64(i)), doubleField("high", 15+float64(i)),
				doubleField("low", 8-float64(i)), doubleField("close", 11+float64(i)),
				doubleField("volume", 100),
			},
		}
		storage.rows[keyText(row.GetKey())] = row
	}
	engine := &Engine{Primary: storage}
	result, err := engine.RunBucket(context.Background(), task, bucket, []string{"EXT1"})
	require.NoError(t, err)
	require.Equal(t, 1, result.Written)

	target := storage.target("sandbox", "dataset_task", "EXT1", "15m", "venue:binance", bucket.Key)
	require.NotNil(t, target)
	require.Len(t, target.GetFields(), 5, "目标只输出源数据集实际具备的 5 列 OHLCV")
	require.Equal(t, 13.0, closeOf(target))
}

// 交易时段的日线：完成标记的期取桶的键（交易日零点），cause 与期一致，与真实收盘时刻 bucket.End 无关。
func TestCompleteBucketSessionDailyReportsOnBucketKey(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	task := makeTask(t, "stockcn", "1h", "1d")
	// 2026-10-21 周三 A 股日线：Key = 00:00Z，真实收盘 End = 07:00Z（北京时间 15:00）。
	bucket, ok, err := task.Clock.BucketAt(utc("2026-10-21T02:00:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, utc("2026-10-21T00:00:00Z"), bucket.Key)
	require.Equal(t, utc("2026-10-21T07:00:00Z"), bucket.End)
	for _, at := range []time.Time{
		utc("2026-10-21T01:30:00Z"), utc("2026-10-21T02:30:00Z"),
		utc("2026-10-21T05:00:00Z"), utc("2026-10-21T06:00:00Z"),
	} {
		row := &storagepb.Row{
			Key: rowKey("stockcn", "dataset_src", "600000", "1h", at, "venue:binance"),
			Fields: []*storagepb.FieldValue{
				doubleField("open", 10), doubleField("high", 11), doubleField("low", 9),
				doubleField("close", 10.5), doubleField("volume", 100), doubleField("amount", 1000),
			},
		}
		storage.rows[keyText(row.GetKey())] = row
	}
	completedAt := bucket.End.Add(time.Minute)
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return completedAt }}

	result, err := engine.CompleteBucket(context.Background(), task, bucket, []string{"600000"}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Written)
	require.Len(t, storage.reported, 1)
	marker := storage.reported[0]
	require.Equal(t, bucket.Key.Unix(), marker.GetPeriodTime())
	require.Equal(t, "resample:dataset_task:"+strconv.FormatInt(bucket.Key.Unix(), 10), marker.GetCauseEventId())
	require.Equal(t, "complete", marker.GetStatus())
	require.Equal(t, "1d", marker.GetFrequency())
}

// 交易时段的日线补写通知从桶的键（交易日零点）算起、长一个周期，与完成标记和直采补写同口径，
// 不用真实开收盘时刻（下游按键在时间轴上定位，开盘时刻不是日线的格点）。
func TestRunBucketSessionDailyNoticeStartsAtBucketKey(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	task := makeTask(t, "stockcn", "1h", "1d")
	bucket, ok, err := task.Clock.BucketAt(utc("2026-10-21T02:00:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, utc("2026-10-21T01:30:00Z"), bucket.Start)
	for _, at := range []time.Time{
		utc("2026-10-21T01:30:00Z"), utc("2026-10-21T02:30:00Z"),
		utc("2026-10-21T05:00:00Z"), utc("2026-10-21T06:00:00Z"),
	} {
		storage.putSource("stockcn", "dataset_src", "600000", "1h", "venue:binance", at, 10, 11, 9, 10.5, 100, 1000, 5)
	}
	engine := &Engine{Primary: storage, State: mgr.Resample()}

	result, err := engine.RunBucket(context.Background(), task, bucket, []string{"600000"})
	require.NoError(t, err)
	require.Equal(t, 1, result.Written)
	notices, err := mgr.Resample().UnsealedNotices(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, utc("2026-10-21T00:00:00Z"), notices[0].Start.UTC())
	require.Equal(t, utc("2026-10-22T00:00:00Z"), notices[0].End.UTC())
	_, err = task.Clock.Ordinal(barclock.Bucket{Key: notices[0].Start})
	require.NoError(t, err, "通知起点要落在日线的格点上")
}

func TestWithoutTimes(t *testing.T) {
	base := utc("2026-10-21T10:00:00Z")
	times := []time.Time{base, base.Add(time.Minute), base.Add(2 * time.Minute)}
	got := withoutTimes(times, []time.Time{base.Add(time.Minute)})
	sorted := append([]time.Time(nil), got...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Before(sorted[j]) })
	require.Equal(t, []time.Time{base, base.Add(2 * time.Minute)}, sorted)
}
