package engine

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/localdata"
	"github.com/mooyang-code/moox/modules/factor/internal/observability"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"github.com/mooyang-code/moox/modules/factor/internal/recalcexec"
	"github.com/mooyang-code/moox/modules/factor/internal/seriesstore"
	"github.com/mooyang-code/moox/modules/factor/internal/seriessync"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/modules/factor/internal/tasklock"
	"github.com/mooyang-code/moox/modules/factor/internal/trigger/eventconsumer"
	"github.com/mooyang-code/moox/modules/factor/internal/watermark"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/factorexpr/tool"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// offsetMemStorage 按真实时间（xx:15）与完整频率字符串（1h@15m）模拟 Storage 后端，
// 供 storageio.NewAxis 包装后做端到端测试。
type offsetMemStorage struct {
	mu            sync.Mutex
	spaceID       string
	sourceDataset string
	resultDataset string
	freq          string
	subjects      []string
	// bars[subject][realDataTimeUnix] = close
	bars map[string]map[int64]float64
	// results[subject][realDataTimeUnix][field] = value
	results map[string]map[int64]map[string]any
	// markers[realPeriodTimeUnix] = marker
	markers map[int64]storageio.PeriodMarker
	// changes 按序号递增保存真实时间的变更日志。
	changes []storageio.Change
	seq     uint64
}

func newOffsetMemStorage(sourceDataset, resultDataset, freq string, subjects []string) *offsetMemStorage {
	return &offsetMemStorage{
		spaceID:       "crypto",
		sourceDataset: sourceDataset,
		resultDataset: resultDataset,
		freq:          freq,
		subjects:      append([]string(nil), subjects...),
		bars:          map[string]map[int64]float64{},
		results:       map[string]map[int64]map[string]any{},
		markers:       map[int64]storageio.PeriodMarker{},
	}
}

func (m *offsetMemStorage) setBar(subject string, realAt time.Time, closeVal float64, recordChange bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bars[subject] == nil {
		m.bars[subject] = map[int64]float64{}
	}
	realAt = realAt.UTC()
	m.bars[subject][realAt.Unix()] = closeVal
	if recordChange {
		m.seq++
		m.changes = append(m.changes, storageio.Change{
			Sequence:  m.seq,
			DatasetID: m.sourceDataset,
			Ranges: []storageio.ChangeRange{{
				Subject: subject,
				Freq:    m.freq,
				Start:   realAt,
				End:     realAt,
			}},
		})
	}
}

func (m *offsetMemStorage) GetDataset(_ context.Context, spaceID, datasetID string) (storageio.DatasetInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return storageio.DatasetInfo{
		SpaceID:   spaceID,
		DatasetID: datasetID,
		Freq:      m.freq,
		Retention: "720h",
		DataKind:  storageio.DataKindTimeSeries,
		Status:    storageio.DatasetStatusActive,
	}, nil
}

func (m *offsetMemStorage) ListColumns(_ context.Context, _, _ string) ([]storageio.ColumnInfo, error) {
	return []storageio.ColumnInfo{{
		ColumnName: "close",
		ValueType:  storageio.ColumnTypeDouble,
		Status:     storageio.ColumnStatusActive,
	}}, nil
}

func (m *offsetMemStorage) DatasetColumns(_ context.Context, _, _ string) ([]string, error) {
	return []string{"close"}, nil
}

func (m *offsetMemStorage) CreateResultDataset(context.Context, storageio.ResultDatasetSpec) error {
	return nil
}

func (m *offsetMemStorage) UpsertColumns(context.Context, string, string, []storageio.ColumnInfo) error {
	return nil
}

func (m *offsetMemStorage) DeleteDataset(context.Context, string, string) error { return nil }

func (m *offsetMemStorage) SetDatasetSubjectTags(context.Context, string, string, []string) error {
	return nil
}

func (m *offsetMemStorage) ListDatasetSubjects(_ context.Context, _, _ string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.subjects...), nil
}

func (m *offsetMemStorage) ReadWindow(_ context.Context, req storageio.ReadRequest) (map[string]*storageio.Frame, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.Freq != m.freq {
		return nil, fmt.Errorf("unexpected freq %q (want %q)", req.Freq, m.freq)
	}
	out := make(map[string]*storageio.Frame, len(req.Subjects))
	for _, subject := range req.Subjects {
		frame := &storageio.Frame{
			SubjectID: subject,
			Columns:   append([]string{"data_time", "series_tag"}, req.Columns...),
		}
		var times []int64
		for ts := range m.bars[subject] {
			at := time.Unix(ts, 0).UTC()
			if !at.Before(req.Start.UTC()) && at.Before(req.End.UTC()) {
				times = append(times, ts)
			}
		}
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		for _, ts := range times {
			row := []any{time.Unix(ts, 0).UTC(), ""}
			for _, col := range req.Columns {
				if col == "close" {
					row = append(row, m.bars[subject][ts])
				} else {
					row = append(row, nil)
				}
			}
			frame.Rows = append(frame.Rows, row)
		}
		out[subject] = frame
	}
	return out, nil
}

func (m *offsetMemStorage) EarliestPeriod(_ context.Context, _, _, freq string, subjects, _ []string) (time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if freq != m.freq {
		return time.Time{}, false, fmt.Errorf("unexpected freq %q", freq)
	}
	var earliest int64
	found := false
	for _, subject := range subjects {
		for ts := range m.bars[subject] {
			if !found || ts < earliest {
				earliest, found = ts, true
			}
		}
	}
	if !found {
		return time.Time{}, false, nil
	}
	return time.Unix(earliest, 0).UTC(), true, nil
}

func (m *offsetMemStorage) ReadDatasetChanges(_ context.Context, _, _ string, cursor *storageio.ChangeCursor, fromHead bool, _ int) (storageio.Changes, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := storageio.ChangeCursor{StoreID: "mem", Sequence: m.seq}
	if fromHead {
		return storageio.Changes{Next: next}, nil
	}
	var after uint64
	if cursor != nil {
		after = cursor.Sequence
	}
	var out []storageio.Change
	for _, ch := range m.changes {
		if ch.Sequence > after {
			copied := storageio.Change{Sequence: ch.Sequence, DatasetID: ch.DatasetID}
			copied.Ranges = append([]storageio.ChangeRange(nil), ch.Ranges...)
			out = append(out, copied)
		}
	}
	return storageio.Changes{Changes: out, Next: next}, nil
}

func (m *offsetMemStorage) WriteRows(_ context.Context, _, datasetID string, rows []storageio.ResultRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if datasetID != m.resultDataset {
		return fmt.Errorf("unexpected result dataset %q", datasetID)
	}
	for _, row := range rows {
		if m.results[row.SubjectID] == nil {
			m.results[row.SubjectID] = map[int64]map[string]any{}
		}
		ts := row.DataTime.UTC().Unix()
		if m.results[row.SubjectID][ts] == nil {
			m.results[row.SubjectID][ts] = map[string]any{}
		}
		for k, v := range row.Fields {
			m.results[row.SubjectID][ts][k] = v
		}
	}
	return nil
}

func (m *offsetMemStorage) ReportComputed(_ context.Context, marker storageio.PeriodMarker) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markers[marker.PeriodTime] = marker
	return nil
}

func (m *offsetMemStorage) ComputedExists(_ context.Context, _, _ string, periodTime int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.markers[periodTime]
	return ok, nil
}

func (m *offsetMemStorage) ComputedUniverse(_ context.Context, _, _ string, periodTime int64) (storageio.Universe, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	marker, ok := m.markers[periodTime]
	if !ok {
		return storageio.Universe{}, false, nil
	}
	return storageio.Universe{Subjects: append([]string(nil), marker.UniverseSubjects...)}, true, nil
}

var _ storageio.Backend = (*offsetMemStorage)(nil)

type offsetTaskLocator struct {
	task domain.EngineTask
}

func (l *offsetTaskLocator) EnabledTasksByDataset(_ context.Context, spaceID, datasetID, freq string) ([]domain.EngineTask, error) {
	if l.task.Task.SpaceID == spaceID && l.task.Task.SourceDatasetID == datasetID && l.task.Task.Freq == freq {
		return []domain.EngineTask{l.task}, nil
	}
	return nil, nil
}

func (l *offsetTaskLocator) EnabledTask(_ context.Context, taskID string) (domain.EngineTask, bool, error) {
	if l.task.Task.TaskID == taskID {
		return l.task, true, nil
	}
	return domain.EngineTask{}, false, nil
}

func (l *offsetTaskLocator) FilterSubjects(context.Context) ([]string, error) { return nil, nil }

func (l *offsetTaskLocator) TaskByID(taskID string) (domain.EngineTask, TaskLookup) {
	if l.task.Task.TaskID == taskID {
		return l.task, TaskFound
	}
	return domain.EngineTask{}, TaskGone
}

func offsetPeriodDelivery(t *testing.T, eventID, datasetID, freq string, realPeriod time.Time, universe []string) *jetstream.Delivery {
	t.Helper()
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	payload := &eventpb.DatasetPeriodCompleted{
		DatasetId: datasetID, Frequency: freq, PeriodTime: realPeriod.Unix(), Status: "complete",
		Source: "producer", CauseEventId: "resample:" + datasetID + ":" + strconv.FormatInt(realPeriod.Unix(), 10),
		UniverseSubjectIds: universe,
		CompletedAt:        realPeriod.Add(time.Hour).UnixMilli(),
	}
	raw, err := registry.MarshalMessage(events.DatasetPeriodCompleted, payload, events.PublishOptions{
		EventID: eventID, OccurredAt: realPeriod.Add(time.Hour), SpaceID: "crypto", SubjectID: datasetID,
	})
	require.NoError(t, err)
	subject, err := registry.RenderSubject(events.DatasetPeriodCompleted, "crypto", datasetID)
	require.NoError(t, err)
	return &jetstream.Delivery{Subject: subject, RawData: raw, RawMessageID: eventID, ContentType: events.ContentType}
}

// 端到端覆盖两条核心路径：
//  1. 实时事件（freq="1h@15m", period_time=xx:15）触发因子计算，结果 data_time 与完成标记均落在 xx:15；
//  2. 上游补写变更（freq="1h@15m", range=08:15）经 Follow 命中并触发受影响回看窗口（08:15~10:15）重算。
func TestOffsetEndToEndRealtimeEventAndStorageChangeRecompute(t *testing.T) {
	ctx := context.Background()
	const (
		freq          = "1h@15m"
		sourceDataset = "dataset_kline_1h15m"
		resultDataset = "dataset_factor_off"
	)
	subjects := []string{"BTC", "ETH"}
	rawStorage := newOffsetMemStorage(sourceDataset, resultDataset, freq, subjects)

	at := func(hour int) time.Time {
		return time.Date(2026, 10, 8, hour, 15, 0, 0, time.UTC)
	}
	// 写入 07:15、08:15、09:15 三根源 K 线。
	rawStorage.setBar("BTC", at(7), 10, false)
	rawStorage.setBar("BTC", at(8), 20, false)
	rawStorage.setBar("BTC", at(9), 30, false)
	rawStorage.setBar("ETH", at(7), 100, false)
	rawStorage.setBar("ETH", at(8), 200, false)
	rawStorage.setBar("ETH", at(9), 300, false)

	axisStorage := storageio.NewAxis(rawStorage)
	sstore, err := seriesstore.Open(seriesstore.Options{Dir: t.TempDir(), BlockCacheBytes: 8 << 20, DisableSync: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sstore.Close() })

	now := at(10).Add(time.Minute) // 10:16，09:15~10:15 已收盘
	data := localdata.New(localdata.Config{
		Store:   sstore,
		Storage: axisStorage,
		Now:     func() time.Time { return now },
	})

	ma3 := domain.MustDefinition("ma3", "三期均值", "output: ts_mean(close, 3)\n")
	rank := domain.MustDefinition("rank", "截面排名", "output: cs_rank(close)\n")
	task := domain.EngineTask{
		Task: domain.FactorTask{
			TaskID: "ftask_off", SpaceID: "crypto", Name: "偏移任务",
			SourceDatasetID: sourceDataset, Freq: freq, ResultDatasetID: resultDataset,
			Status: domain.TaskStatusEnabled,
		},
		Members:     domain.AsMembers(ma3, rank),
		ResultReady: true,
	}
	require.NoError(t, data.Prepare(ctx, task, subjects))
	_, err = data.BackfillTask(ctx, task, subjects, 10, nil)
	require.NoError(t, err)

	pipeRunner := pipeline.NewRunner(axisStorage, data, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 2})
	runs := newRunTracker()
	metrics, err := observability.NewMetrics(prometheus.NewRegistry())
	require.NoError(t, err)
	measured := &measuredRunner{inner: pipeRunner, metrics: metrics, health: NewHealth(time.Minute), runs: runs}
	wm, err := watermark.Open(filepath.Join(t.TempDir(), "wm.json"))
	require.NoError(t, err)
	cont, err := eventconsumer.NewContinuity(eventconsumer.ContinuityConfig{Store: wm, Local: data, MaxMissingRatio: 0.5})
	require.NoError(t, err)

	locator := &offsetTaskLocator{task: task}
	locks := tasklock.New()
	handler, err := eventconsumer.NewHandler(locator, axisStorage, measured, locks, eventconsumer.HandlerConfig{Continuity: cont})
	require.NoError(t, err)
	t.Cleanup(handler.Close)

	// 1. 实时事件 09:15 触发计算。
	res := handler.Handle(ctx, offsetPeriodDelivery(t, "evt-0915", sourceDataset, freq, at(9), subjects))
	require.Equal(t, jetstream.ACK, res.Decision, res.Err)

	// 验证写回 Storage 的结果行 data_time 在 09:15（真实时间），值精确匹配。
	require.InDelta(t, 20.0, rawStorage.results["BTC"][at(9).Unix()]["ma3"], 1e-12)
	require.InDelta(t, 200.0, rawStorage.results["ETH"][at(9).Unix()]["ma3"], 1e-12)
	require.InDelta(t, 0.5, rawStorage.results["BTC"][at(9).Unix()]["rank"], 1e-12)
	require.InDelta(t, 1.0, rawStorage.results["ETH"][at(9).Unix()]["rank"], 1e-12)

	// 验证完成标记在真实时间 09:15 且保留完整频率 1h@15m。
	marker, ok := rawStorage.markers[at(9).Unix()]
	require.True(t, ok, "结果完成标记应落在真实时间 09:15")
	require.Equal(t, freq, marker.Frequency)
	require.Equal(t, "complete", marker.Status)

	// 验证 runTracker 上报的真实 LastPeriodTime 为 09:15，在 10:16 时滞后 0 根（最新已收盘就是 09:15）。
	summaries := runs.all(at(10).Add(time.Minute))
	require.Len(t, summaries, 1)
	require.Equal(t, at(9).Unix(), summaries[0].LastPeriodTime)
	require.Zero(t, summaries[0].LagSeconds)

	// 10:15 源 K 线到达并触发实时事件。
	rawStorage.setBar("BTC", at(10), 40, false)
	rawStorage.setBar("ETH", at(10), 400, false)
	now = at(11).Add(time.Minute)
	res = handler.Handle(ctx, offsetPeriodDelivery(t, "evt-1015", sourceDataset, freq, at(10), subjects))
	require.Equal(t, jetstream.ACK, res.Decision, res.Err)
	require.InDelta(t, 30.0, rawStorage.results["BTC"][at(10).Unix()]["ma3"], 1e-12)
	require.InDelta(t, 300.0, rawStorage.results["ETH"][at(10).Unix()]["ma3"], 1e-12)
	require.Contains(t, rawStorage.markers, at(10).Unix())

	// 不对齐的整点事件（11:00）必须被拒绝。
	badTime := time.Date(2026, 10, 8, 11, 0, 0, 0, time.UTC)
	res = handler.Handle(ctx, offsetPeriodDelivery(t, "evt-bad", sourceDataset, freq, badTime, subjects))
	require.Equal(t, jetstream.TERM, res.Decision)

	// 2. 上游补写变更（freq="1h@15m", BTC 08:15 close 从 20 改为 50）触发重算。
	rawStorage.setBar("BTC", at(8), 50, true)
	exec := recalcexec.NewExecutor(pipeRunner, recalcexec.WithLocks(locks))
	follower := &seriesFollower{
		data:    data,
		sets:    locator,
		source:  axisStorage,
		exec:    exec,
		periods: committedThrough{cont},
		chunk:   10,
	}
	follower.tick(ctx)

	// BTC 08:15 改为 50 后：
	//   - 09:15 的 ma3 = (10 + 50 + 30) / 3 = 30
	//   - 10:15 的 ma3 = (50 + 30 + 40) / 3 = 40
	require.InDelta(t, 30.0, rawStorage.results["BTC"][at(9).Unix()]["ma3"], 1e-12, "09:15 必须因 08:15 补写变更而重算")
	require.InDelta(t, 40.0, rawStorage.results["BTC"][at(10).Unix()]["ma3"], 1e-12, "10:15 在回看窗口内必须同步重算")
	// 不允许出现整点（xx:00）的错位结果行。
	for ts := range rawStorage.results["BTC"] {
		require.Equal(t, 15, time.Unix(ts, 0).UTC().Minute(), "所有写回的结果行 data_time 必须落在 xx:15")
	}
}

// 端到端路径 3：本地导入（WriteSeries）与 Storage 读回（seriessync + storageio.Axis）
// 对 1h@15m 使用完全相同的本地存储键与轴上时间，对账零差异。
func TestOffsetLocalWriteMatchesStorageSyncKeys(t *testing.T) {
	ctx := context.Background()
	const (
		freq      = "1h@15m"
		datasetID = "dataset_kline_1h15m"
	)
	rawStorage := newOffsetMemStorage(datasetID, "dataset_factor_off", freq, []string{"BTC"})
	at := func(hour int) time.Time {
		return time.Date(2026, 10, 8, hour, 15, 0, 0, time.UTC)
	}
	rawStorage.setBar("BTC", at(7), 100, false)
	rawStorage.setBar("BTC", at(8), 110, false)
	rawStorage.setBar("BTC", at(9), 120, false)
	axisStorage := storageio.NewAxis(rawStorage)

	sstore, err := seriesstore.Open(seriesstore.Options{Dir: t.TempDir(), BlockCacheBytes: 8 << 20, DisableSync: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sstore.Close() })

	data := localdata.New(localdata.Config{Store: sstore, Storage: axisStorage})
	writer := newLocalWriter(data, axisStorage)

	// 传入未对齐的整点 07:00 必须报错。
	badReq := &factorpb.WriteSeriesReq{
		SpaceId: "crypto", DatasetId: datasetID, Frequency: freq, SubjectId: "BTC",
		From:  time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC).Format(time.RFC3339),
		To:    time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Times: []int64{at(7).Unix()}, Tags: []string{""},
		Cols: map[string]*factorpb.SeriesColumn{"close": {Null: []bool{false}, F: []float64{100}}},
	}
	badRsp := post(t, writer, badReq)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, badRsp.GetRetInfo().GetCode())

	// 传入对齐的 07:15~10:15 本地导入成功，返回的边界格式化为真实时间 xx:15。
	req := &factorpb.WriteSeriesReq{
		SpaceId: "crypto", DatasetId: datasetID, Frequency: freq, SubjectId: "BTC",
		From:  at(7).Format(time.RFC3339),
		To:    at(10).Format(time.RFC3339),
		Times: []int64{at(7).Unix(), at(8).Unix(), at(9).Unix()},
		Tags:  []string{"", "", ""},
		Cols:  map[string]*factorpb.SeriesColumn{"close": {Null: []bool{false, false, false}, F: []float64{100, 110, 120}}},
	}
	rsp := post(t, writer, req)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.EqualValues(t, 3, rsp.GetWritten())
	require.Equal(t, at(7).Format(time.RFC3339), rsp.GetEarliest())
	require.Equal(t, at(9).Format(time.RFC3339), rsp.GetLatest())

	bounds, err := control(writer).GetSeriesBounds(ctx, &factorpb.GetSeriesBoundsReq{
		SpaceId: "crypto", DatasetId: datasetID, Frequency: freq, SubjectId: "BTC",
	})
	require.NoError(t, err)
	require.True(t, bounds.GetExists())
	require.Equal(t, at(7).Format(time.RFC3339), bounds.GetEarliest())
	require.Equal(t, at(9).Format(time.RFC3339), bounds.GetLatest())

	// 与含相同数据的 Storage 对账：键与轴上时间戳完全一致，零替换。
	syncer := &seriessync.Syncer{Store: sstore, Storage: axisStorage}
	spec := seriessync.Spec{
		Source: seriesstore.Source{SpaceID: "crypto", DatasetID: datasetID, Freq: freq},
		Fields: []seriesstore.Field{{Name: "close", Type: seriesstore.TypeFloat64, Fill: seriesstore.FillPrevClose}},
	}
	reconciled, err := syncer.Reconcile(ctx, spec, []string{"BTC"}, nil)
	require.NoError(t, err)
	require.Empty(t, reconciled.Replaced, "本地导入与 Storage 读回的键和轴上时间必须逐行一致")
}

// 端到端路径 4：离线 factorexpr/tool (--freq 1h@15m) 与线上因子引擎逐值一致。
func TestOffsetOfflineEvalMatchesOnlineEngineValueByValue(t *testing.T) {
	ctx := context.Background()
	const (
		freq          = "1h@15m"
		sourceDataset = "dataset_kline_1h15m"
		resultDataset = "dataset_factor_eval"
	)
	subjects := []string{"BTC", "ETH"}
	rawStorage := newOffsetMemStorage(sourceDataset, resultDataset, freq, subjects)

	base := time.Date(2026, 10, 8, 7, 15, 0, 0, time.UTC)
	prices := map[string][]float64{
		"BTC": {100, 105, 110, 108, 120, 132},
		"ETH": {10, 12, 11, 15, 18, 16},
	}
	var csvBuf bytes.Buffer
	csvBuf.WriteString("data_time,subject_id,series_tag,close\n")
	for _, subject := range subjects {
		for i, price := range prices[subject] {
			ts := base.Add(time.Duration(i) * time.Hour)
			rawStorage.setBar(subject, ts, price, false)
			fmt.Fprintf(&csvBuf, "%s,%s,,%g\n", ts.Format(time.RFC3339), subject, price)
		}
	}

	// 1. 线上因子引擎（storageio.Axis + localdata + pipeline.Runner）计算全区间。
	axisStorage := storageio.NewAxis(rawStorage)
	sstore, err := seriesstore.Open(seriesstore.Options{Dir: t.TempDir(), BlockCacheBytes: 8 << 20, DisableSync: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sstore.Close() })

	data := localdata.New(localdata.Config{
		Store:   sstore,
		Storage: axisStorage,
		Now:     func() time.Time { return base.Add(6*time.Hour + time.Minute) },
	})
	spec := "output: close / ts_mean(close, 3) - 1\n"
	def := domain.MustDefinition("bias3", "三期乖离", spec)
	task := domain.EngineTask{
		Task: domain.FactorTask{
			TaskID: "ftask_eval", SpaceID: "crypto", Name: "对齐验证",
			SourceDatasetID: sourceDataset, Freq: freq, ResultDatasetID: resultDataset,
			Status: domain.TaskStatusEnabled,
		},
		Members:     domain.AsMembers(def),
		ResultReady: true,
	}
	require.NoError(t, data.Prepare(ctx, task, subjects))
	_, err = data.BackfillTask(ctx, task, subjects, 10, nil)
	require.NoError(t, err)

	axis, err := periodclock.AxisFor("crypto", freq)
	require.NoError(t, err)
	axisStart, err := axis.ToAxis(base)
	require.NoError(t, err)
	axisEnd, err := axis.EndToAxis(base.Add(6 * time.Hour))
	require.NoError(t, err)

	runner := pipeline.NewRunner(axisStorage, data, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 2})
	_, err = runner.Run(ctx, pipeline.Plan{
		Mode: pipeline.ModeRecalc, Task: task.Task, Members: task.Members,
		TargetStart: axisStart, TargetEnd: axisEnd,
		Expected: subjects, Available: subjects, CarryColumns: []string{"close"},
	})
	require.NoError(t, err)

	// 2. 离线 factorexpr/tool (--freq 1h@15m) 求值。
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.yaml")
	inputPath := filepath.Join(dir, "bars.csv")
	require.NoError(t, os.WriteFile(libPath, []byte("- factor_id: bias3\n  name: 三期乖离\n  spec: |\n    output: close / ts_mean(close, 3) - 1\n"), 0o600))
	require.NoError(t, os.WriteFile(inputPath, csvBuf.Bytes(), 0o600))

	var evalOut bytes.Buffer
	require.NoError(t, tool.RunEval(tool.EvalOptions{
		Library: libPath, Input: inputPath, Freq: freq, FactorIDs: []string{"bias3"}, Workers: 2,
	}, &evalOut))

	// 3. 逐行逐值比对离线输出与线上写回 Storage 的结果。
	records, err := csv.NewReader(&evalOut).ReadAll()
	require.NoError(t, err)
	require.Equal(t, []string{"data_time", "subject_id", "series_tag", "bias3"}, records[0])
	require.Len(t, records, 1+len(subjects)*6)

	comparedNonNull := 0
	for _, rec := range records[1:] {
		ts, err := time.Parse(time.RFC3339, rec[0])
		require.NoError(t, err)
		require.Equal(t, 15, ts.Minute(), "离线输出时间必须在 xx:15")
		subject := rec[1]
		onlineVal, hasRow := rawStorage.results[subject][ts.Unix()]["bias3"]
		if rec[3] == "" {
			if hasRow {
				require.Nil(t, onlineVal, "暖机期双方都应为空")
			}
			continue
		}
		offlineVal, err := strconv.ParseFloat(rec[3], 64)
		require.NoError(t, err)
		require.True(t, hasRow, "线上结果缺少 %s %s", subject, rec[0])
		onlineFloat, ok := onlineVal.(float64)
		require.True(t, ok, "线上值不是 float64：%T", onlineVal)
		require.False(t, math.IsNaN(onlineFloat))
		require.InDelta(t, offlineVal, onlineFloat, 1e-12, "%s %s 离线与线上必须逐值一致", subject, rec[0])
		comparedNonNull++
	}
	require.Equal(t, len(subjects)*4, comparedNonNull, "6 根窗口 3 应有 4 根有效对比值 × 2 标的")
}
