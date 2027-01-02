package view

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/viewindex"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/client"
)

func changeRange(subject, freq string, start, end time.Time) *pb.DatasetChangeRange {
	return &pb.DatasetChangeRange{SubjectId: subject, Frequency: freq, StartTime: start.Format(time.RFC3339Nano), EndTime: end.Format(time.RFC3339Nano)}
}

// 回读计划：结束时间加一个频率步长（月按日历）；先按 max_age 截掉过期部分；同一标的相接的范围合并；
// 时间窗相同的标的合成一次读取，超过 100 个标的时不带标的。
func TestPlanFollowReads(t *testing.T) {
	svc := maxAgeService(t) // crypto 5m 保留 35 天，1d 永久
	t0 := maxAgeNow.Add(-time.Hour).Truncate(5 * time.Minute)

	t.Run("全市场一期不带标的", func(t *testing.T) {
		view := timeSeriesSpec("crypto", "k", "5m")
		var ranges []*pb.DatasetChangeRange
		for i := 0; i < 501; i++ {
			ranges = append(ranges, changeRange(fmt.Sprintf("S%03d", i), "5m", t0, t0))
		}
		reads := svc.planFollowReads(view, []*pb.DatasetChange{{Sequence: 1, Ranges: ranges}})
		require.Len(t, reads, 1)
		require.Nil(t, reads[0].subjects, "超过 100 个标的按时间索引读")
		require.Equal(t, t0, reads[0].start)
		require.Equal(t, t0.Add(5*time.Minute), reads[0].end, "开始等于结束的一期也要读到那一根")
	})

	t.Run("少量标的按 selector 读并合并相接范围", func(t *testing.T) {
		view := timeSeriesSpec("crypto", "k", "5m")
		reads := svc.planFollowReads(view, []*pb.DatasetChange{
			{Sequence: 1, Ranges: []*pb.DatasetChangeRange{changeRange("A", "5m", t0, t0.Add(5*time.Minute)), changeRange("B", "5m", t0, t0.Add(5*time.Minute)), changeRange("A", "1m", t0, t0)}},
			{Sequence: 2, Ranges: []*pb.DatasetChangeRange{changeRange("A", "5m", t0.Add(10*time.Minute), t0.Add(15*time.Minute))}},
		})
		require.Len(t, reads, 2, "频率不同的范围不读")
		require.Equal(t, []string{"B"}, reads[0].subjects)
		require.Equal(t, t0.Add(10*time.Minute), reads[0].end)
		require.Equal(t, []string{"A"}, reads[1].subjects, "A 的两段相接，合成一段")
		require.Equal(t, t0, reads[1].start)
		require.Equal(t, t0.Add(20*time.Minute), reads[1].end)
	})

	t.Run("max_age 截断过期部分", func(t *testing.T) {
		view := timeSeriesSpec("crypto", "k", "5m")
		cutoff := maxAgeNow.Add(-35 * 24 * time.Hour)
		reads := svc.planFollowReads(view, []*pb.DatasetChange{{Sequence: 1, Ranges: []*pb.DatasetChangeRange{
			changeRange("OLD", "5m", cutoff.Add(-48*time.Hour), cutoff.Add(-24*time.Hour)),
			changeRange("SPAN", "5m", cutoff.Add(-24*time.Hour), cutoff.Add(time.Hour)),
		}}})
		require.Len(t, reads, 1, "整段过期的范围不读")
		require.Equal(t, []string{"SPAN"}, reads[0].subjects)
		require.Equal(t, cutoff, reads[0].start)
	})

	t.Run("日线与月线的结束时间", func(t *testing.T) {
		day := time.Date(2026, 1, 30, 0, 0, 0, 0, time.UTC)
		reads := svc.planFollowReads(timeSeriesSpec("crypto", "k", "1d"), []*pb.DatasetChange{{Sequence: 1, Ranges: []*pb.DatasetChangeRange{changeRange("A", "1d", day, day)}}})
		require.Len(t, reads, 1)
		require.Equal(t, day.Add(24*time.Hour), reads[0].end)
		month := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		reads = svc.planFollowReads(timeSeriesSpec("crypto", "k", "1mo"), []*pb.DatasetChange{{Sequence: 1, Ranges: []*pb.DatasetChangeRange{changeRange("A", "1mo", month, month)}}})
		require.Len(t, reads, 1)
		require.Equal(t, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), reads[0].end, "月线按日历加一个月")
	})

	t.Run("偏移频率按基础周期步进并合并相接范围与截断 max_age", func(t *testing.T) {
		view := timeSeriesSpec("crypto", "k_offset", "1h@15m")
		bar0 := maxAgeNow.Add(-3 * time.Hour).Truncate(time.Hour).Add(15 * time.Minute)
		bar1 := bar0.Add(time.Hour)
		require.Equal(t, bar0.Add(time.Hour), followRangeEnd("1h@15m", bar0), "1h@15m 的结束时间应加 1h 而非 1ns")

		// crypto 1h 推导的 View max_age 为 417 天（10008h），早于 cutoff 的旧偏移变更同样被截断。
		cutoff := maxAgeNow.Add(-10008 * time.Hour)
		reads := svc.planFollowReads(view, []*pb.DatasetChange{
			{Sequence: 1, Ranges: []*pb.DatasetChangeRange{
				changeRange("A", "1h@15m", bar0, bar0),
				changeRange("OLD", "1h@15m", cutoff.Add(-48*time.Hour), cutoff.Add(-24*time.Hour)),
			}},
			{Sequence: 2, Ranges: []*pb.DatasetChangeRange{changeRange("A", "1h@15m", bar1, bar1)}},
		})
		require.Len(t, reads, 1, "过期范围被截断，A 的相邻两根 1h@15m 合并为一次回读")
		require.Equal(t, []string{"A"}, reads[0].subjects)
		require.Equal(t, bar0, reads[0].start)
		require.Equal(t, bar1.Add(time.Hour), reads[0].end)
	})
}

// readyPublisherFake 记下每次发布的就绪事件。
type readyPublisherFake struct {
	payloads []*eventpb.ViewDataReady
	opts     []events.PublishOptions
}

func (p *readyPublisherFake) Publish(_ context.Context, event events.Event, payload proto.Message, opts events.PublishOptions) (*jetstream.PublishAck, error) {
	p.payloads = append(p.payloads, proto.Clone(payload).(*eventpb.ViewDataReady))
	p.opts = append(p.opts, opts)
	return &jetstream.PublishAck{Stream: event.Stream(), Sequence: uint64(len(p.payloads))}, nil
}

// 跟随路径由完成标记组装的就绪事件：周期记录判定与写入方上报两种来源的各字段与事件 ID；subject_id 是数据集 ID。
func TestFollowReadyEventFromMarker(t *testing.T) {
	occurredAt := time.Date(2026, 8, 7, 0, 1, 0, 0, time.UTC)
	cases := []struct {
		name    string
		spec    *viewSpec
		payload *eventpb.DatasetPeriodCompleted
		want    *eventpb.ViewDataReady
		eventID string
	}{
		{
			name: "周期记录判定",
			spec: timeSeriesSpec("quant", "kline", "1m"),
			payload: &eventpb.DatasetPeriodCompleted{
				DatasetId: "kline", Frequency: "1m", PeriodTime: 1786032000, Status: "degraded", Source: "tracker", SnapshotRef: "universe:kline:1m",
				UniverseSubjectIds: []string{"ETH-USDT", "BTC-USDT", "BTC-USDT"}, FailedSubjects: []string{"ETH-USDT"}, CompletedAt: occurredAt.UnixMilli(),
			},
			want: &eventpb.ViewDataReady{
				CompletionEventId: "marker-tracker", DatasetId: "kline", Status: "degraded",
				Frequency: "1m", PeriodTime: 1786032000, FailedSubjects: []string{"ETH-USDT"}, ReadyAt: occurredAt.UnixMilli(),
				UniverseSubjectIds: []string{"BTC-USDT", "ETH-USDT"},
			},
			eventID: stableViewEventID("data-ready", "quant", "kline", "1m", "1786032000"),
		},
		{
			name: "写入方上报",
			spec: timeSeriesSpec("quant", "factor-results", "1m"),
			payload: &eventpb.DatasetPeriodCompleted{
				DatasetId: "factor-results", Frequency: "1m", PeriodTime: 1786032000, Status: "complete", Source: "producer",
				UniverseSubjectIds: []string{"ETH-USDT", "BTC-USDT"}, CompletedAt: occurredAt.UnixMilli(), CauseEventId: "cause-1",
				DetailType: "test.Detail.v1", Detail: []byte("detail"),
			},
			want: &eventpb.ViewDataReady{
				CompletionEventId: "marker-producer", DatasetId: "factor-results", Status: "complete",
				Frequency: "1m", PeriodTime: 1786032000, ReadyAt: occurredAt.UnixMilli(),
				UniverseSubjectIds: []string{"ETH-USDT", "BTC-USDT"}, DetailType: "test.Detail.v1", Detail: []byte("detail"),
			},
			eventID: stableViewEventID("data-ready", "marker-producer", "factor-results"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := proto.Marshal(tc.payload)
			require.NoError(t, err)
			marker, err := proto.Marshal(&eventpb.EventMessage{EventId: "marker-" + tc.payload.GetSource(), SpaceId: "quant", OccurredAt: occurredAt.UnixMilli(), Payload: raw})
			require.NoError(t, err)
			publisher := &readyPublisherFake{}
			svc := newTestService(map[string]viewindex.Engine{"duckdb": &queryEngine{}})
			svc.readyPublisher = publisher
			runtime := testRuntime(svc, tc.spec)
			require.NoError(t, svc.publishFollowMarker(context.Background(), runtime.ref, &pb.DatasetChange{Sequence: 9, Marker: marker}))
			require.Len(t, publisher.payloads, 1)
			require.True(t, proto.Equal(tc.want, publisher.payloads[0]), "想要=%v\n实际=%v", tc.want, publisher.payloads[0])
			require.Equal(t, events.PublishOptions{EventID: tc.eventID, OccurredAt: occurredAt, SpaceID: "quant", SubjectID: tc.spec.DatasetID}, publisher.opts[0])
		})
	}
}

type errPublisher struct {
	err   error
	calls int
}

func (p *errPublisher) Publish(context.Context, events.Event, proto.Message, events.PublishOptions) (*jetstream.PublishAck, error) {
	p.calls++
	return nil, p.err
}

// 就绪事件发布超时：返回错误让跟随器停在这条标记上重试，并在后台重连发布器；超过消息上限这类确定性错误记日志跳过。
func TestFollowReadyPublishErrors(t *testing.T) {
	spec := timeSeriesSpec("quant", "factor-results", "1m")
	ref := spec.ref()
	raw, err := proto.Marshal(&eventpb.DatasetPeriodCompleted{
		DatasetId: "factor-results", Frequency: "1m", PeriodTime: 1786032000, Status: "complete", Source: "producer",
		CauseEventId: "cause-1", CompletedAt: time.Unix(1786032060, 0).UnixMilli(),
	})
	require.NoError(t, err)
	marker, err := proto.Marshal(&eventpb.EventMessage{EventId: "marker-1", SpaceId: "quant", OccurredAt: time.Unix(1786032060, 0).UnixMilli(), Payload: raw})
	require.NoError(t, err)
	newService := func(publisher ReadyEventPublisher) *Service {
		svc := newTestService(map[string]viewindex.Engine{"duckdb": &queryEngine{}})
		svc.readyPublisher = publisher
		testRuntime(svc, spec)
		return svc
	}

	timeout := &errPublisher{err: fmt.Errorf("发布：%w", jetstream.ErrPublishTimeout)}
	svc := newService(timeout)
	reconnected := make(chan struct{}, 1)
	svc.readyReconnect = func(context.Context) error {
		reconnected <- struct{}{}
		return nil
	}
	err = svc.publishFollowMarker(context.Background(), ref, &pb.DatasetChange{Sequence: 7, Marker: marker})
	require.ErrorIs(t, err, jetstream.ErrPublishTimeout, "超时要返回错误，跟随器停在这条标记上重试")
	select {
	case <-reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("发布超时后没有重连发布器")
	}

	tooLarge := &errPublisher{err: fmt.Errorf("发布：%w", nats.ErrMaxPayload)}
	svc = newService(tooLarge)
	svc.readyReconnect = func(context.Context) error {
		t.Error("确定性错误不应重连")
		return nil
	}
	require.NoError(t, svc.publishFollowMarker(context.Background(), ref, &pb.DatasetChange{Sequence: 8, Marker: marker}), "确定性错误跳过这条标记")
	require.Equal(t, 1, tooLarge.calls)
}

type batchCaptureEngine struct {
	*queryEngine
	batches []viewindex.ViewIndexWriteBatch
	err     error
}

func (e *batchCaptureEngine) Write(_ context.Context, _ string, batch viewindex.ViewIndexWriteBatch) error {
	e.batches = append(e.batches, batch)
	return e.err
}

type hookRangeReader struct {
	onRead func()
	rows   []*pb.Row
}

func (r *hookRangeReader) ReadTimeSeriesRows(_ context.Context, _ *pb.ReadTimeSeriesRowsReq, _ ...client.Option) (*pb.ReadTimeSeriesRowsRsp, error) {
	if r.onRead != nil {
		r.onRead()
	}
	return &pb.ReadTimeSeriesRowsRsp{
		RetInfo:    &pb.RetInfo{Code: pb.ErrorCode_SUCCESS},
		Rows:       r.rows,
		PageResult: &pb.PageResult{HasMore: false},
	}, nil
}

// 抓数期间如果原地加列推进了 ViewVersion，writeFollowRows 仍把抓数时的 ViewVersion/SchemaHash 传给引擎，
// 由引擎的版本冲突检查拒绝并让跟随器自然重试，避免用旧列集合覆盖新版本并推进游标。
func TestApplyFollowRowsPassesFetchTimeViewVersionToWrite(t *testing.T) {
	engine := &batchCaptureEngine{queryEngine: &queryEngine{}}
	svc := newTestService(map[string]viewindex.Engine{"duckdb": engine})
	spec := timeSeriesSpec("crypto", "kline", "1m", "close")
	schemaV1 := viewindex.ViewIndexSchema{
		SpaceID: "crypto", DatasetID: "kline", ViewVersion: 1, Engine: "duckdb",
		Columns: spec.Columns, SchemaHash: "hash-v1",
	}
	rt := prepareActiveIndex(t, svc, spec, schemaV1)

	t0 := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	rowKey := &pb.RowKey{
		SpaceId: "crypto", DatasetId: "kline",
		Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
			SubjectId: "BTC-USDT", Frequency: "1m", DataTime: t0.Format(time.RFC3339Nano),
		}},
	}
	svc.primaryRange = &hookRangeReader{
		onRead: func() {
			// 模拟回读 Primary 期间原地加列推进了 runtime.schema 到 v2。
			rt.mu.Lock()
			rt.schema = viewindex.ViewIndexSchema{
				SpaceID: "crypto", DatasetID: "kline", ViewVersion: 2, Engine: "duckdb",
				Columns:    timeSeriesSpec("crypto", "kline", "1m", "close", "volume").Columns,
				SchemaHash: "hash-v2",
			}
			rt.publishReadStateLocked()
			rt.mu.Unlock()
		},
		rows: []*pb.Row{{
			Key:    rowKey,
			Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 100}}}},
		}},
	}

	wrote, err := svc.applyFollowRows(
		context.Background(),
		spec.ref(),
		[]*pb.DatasetChange{{Sequence: 10, Ranges: []*pb.DatasetChangeRange{changeRange("BTC-USDT", "1m", t0, t0)}}},
		viewindex.ChangeCursor{StoreID: "store-1", Sequence: 10},
	)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Len(t, engine.batches, 1)
	require.Equal(t, uint64(1), engine.batches[0].ViewRevision, "应传抓数时的 ViewVersion 而非锁内的新版本")
	require.Equal(t, "hash-v1", engine.batches[0].ViewSchemaHash, "应传抓数时的 SchemaHash")
}
