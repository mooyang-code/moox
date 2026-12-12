package primarystore

import (
	"context"
	"testing"
	"time"

	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// 写入方报告的周期完成：明细是不透明字节，Storage 按字节原样保存、查询和发布，不解析；重报幂等（链路号不同也一样），内容不同报冲突。
// 事件信封带第一次报告那次请求的链路号。
func TestDatasetPeriodCompletedMarkerRoundTripPreservesOpaqueDetail(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	datasets := newTestDatasetCache(t, []*pb.Dataset{{SpaceId: "quant", DatasetId: "result", Status: "active"}}, nil)
	service, err := New(Options{Store: store, Datasets: datasets})
	require.NoError(t, err)
	marker := &pb.DatasetPeriodCompletedMarker{
		DatasetId: "result", Frequency: "1m", PeriodTime: 1786032000,
		Status: "degraded", UniverseSubjectIds: []string{"ETH", "BTC"}, FailedSubjects: []string{"ETH"},
		CauseEventId: "source-ready", CompletedAt: time.Unix(1786032001, 0).UnixMilli(),
		DetailType: "test.Detail.v1", Detail: []byte{0x0a, 0x00, 0xff, 0x7f},
	}
	row := &pb.Row{
		Key:    &pb.RowKey{SpaceId: "quant", DatasetId: "result", Kind: &pb.RowKey_Record{Record: &pb.RecordRowKey{RecordId: "row", Version: "1"}}},
		Fields: []*pb.FieldValue{{FieldId: "value", Value: &pb.TypedValue{Value: &pb.TypedValue_IntValue{IntValue: 1}}}},
	}
	err = store.UpsertFields(ctx, "quant", "result", []*pb.Row{row})
	require.NoError(t, err)
	var eventID string
	for attempt, traceID := range []string{"report-1", "report-2"} {
		appended, err := service.ReportDatasetPeriodCompleted(tracecontext.Start(ctx, traceID), &pb.ReportDatasetPeriodCompletedReq{SpaceId: "quant", Marker: marker})
		require.NoError(t, err)
		require.Equal(t, pb.ErrorCode_SUCCESS, appended.GetRetInfo().GetCode(), "ret_info=%v", appended.GetRetInfo())
		if attempt == 0 {
			eventID = appended.GetEventId()
		}
		require.Equal(t, eventID, appended.GetEventId())
	}
	got, err := service.GetDatasetPeriodCompleted(ctx, &pb.GetDatasetPeriodCompletedReq{SpaceId: "quant", DatasetId: "result", CauseEventId: "source-ready", PeriodTime: marker.GetPeriodTime()})
	require.NoError(t, err)
	require.True(t, got.GetFound())
	require.Equal(t, eventID, got.GetEventId())
	require.True(t, proto.Equal(marker, got.GetMarker()), "marker changed on readback: %v", got.GetMarker())
	page, err := store.ReadMarkerChanges(ctx, 0, 100)
	require.NoError(t, err)
	require.Len(t, page.Markers, 1, "幂等重报不再追加待转发的事件；行写入不产生事件")
	prepared := page.Markers[0].Data
	publishable, err := store.MarkerPublishable(prepared)
	require.NoError(t, err)
	require.True(t, publishable)
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	subject, err := registry.RenderSubject(events.DatasetPeriodCompleted, "quant", "result")
	require.NoError(t, err)
	message, payload, err := events.DecodeDatasetPeriodCompleted(registry, prepared, subject, eventID)
	require.NoError(t, err)
	require.Equal(t, "report-1", message.GetTraceId())
	require.Equal(t, "producer", payload.GetSource())
	require.Equal(t, marker.GetFailedSubjects(), payload.GetFailedSubjects())
	require.Equal(t, marker.GetDetail(), payload.GetDetail(), "明细字节原样进入事件")
	changed := proto.Clone(marker).(*pb.DatasetPeriodCompletedMarker)
	changed.Detail = []byte("changed")
	conflict, err := service.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "quant", Marker: changed})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_CONFLICT, conflict.GetRetInfo().GetCode())
}

// 通不过事件校验的完成标记是无效请求（INVALID_PARAM），不是内部错误：写入方据此不重试；也不写出任何事件。
func TestDatasetPeriodCompletedMarkerRejectsInvalidMarkersWithoutEvent(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	datasets := newTestDatasetCache(t, []*pb.Dataset{{SpaceId: "quant", DatasetId: "result", Status: "active"}}, nil)
	service, err := New(Options{Store: store, Datasets: datasets})
	require.NoError(t, err)
	base := &pb.DatasetPeriodCompletedMarker{
		DatasetId: "result", Frequency: "1m", PeriodTime: 1786032000,
		Status: "complete", UniverseSubjectIds: []string{"ETH"},
		CauseEventId: "source-ready", CompletedAt: time.Unix(1786032001, 0).UnixMilli(),
		DetailType: "test.Detail.v1", Detail: []byte("opaque"),
	}
	for _, tc := range []struct {
		name   string
		mutate func(*pb.DatasetPeriodCompletedMarker)
	}{
		{name: "missing cause_event_id", mutate: func(marker *pb.DatasetPeriodCompletedMarker) { marker.CauseEventId = "" }},
		{name: "detail without a type", mutate: func(marker *pb.DatasetPeriodCompletedMarker) { marker.DetailType = "" }},
		{name: "failed subject outside the universe", mutate: func(marker *pb.DatasetPeriodCompletedMarker) {
			marker.Status = "degraded"
			marker.FailedSubjects = []string{"BTC"}
		}},
		{name: "complete with failed subjects", mutate: func(marker *pb.DatasetPeriodCompletedMarker) { marker.FailedSubjects = []string{"ETH"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := proto.Clone(base).(*pb.DatasetPeriodCompletedMarker)
			tc.mutate(marker)
			rsp, err := service.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "quant", Marker: marker})
			require.NoError(t, err)
			require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "ret_info=%v", rsp.GetRetInfo())
			page, err := store.ReadMarkerChanges(ctx, 0, 100)
			require.NoError(t, err)
			require.Empty(t, page.Markers)
		})
	}
}

// 数据集不存在返回 NOT_FOUND、已停用返回 INVALID_PARAM、元数据快照未就绪返回 INNER_ERR。
func TestDatasetPeriodCompletedMarkerMapsDatasetErrorsViaRetInfo(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	datasets := newTestDatasetCache(t, []*pb.Dataset{
		{SpaceId: "quant", DatasetId: "disabled", Status: "disabled"},
	}, nil)
	service, err := New(Options{Store: store, Datasets: datasets})
	require.NoError(t, err)

	validMarker := func(datasetID string) *pb.DatasetPeriodCompletedMarker {
		return &pb.DatasetPeriodCompletedMarker{
			DatasetId: datasetID, Frequency: "1m", PeriodTime: 1786032000,
			Status: "complete", UniverseSubjectIds: []string{"ETH"},
			CauseEventId: "source-ready", CompletedAt: time.Unix(1786032001, 0).UnixMilli(),
		}
	}

	reportMissing, err := service.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "quant", Marker: validMarker("missing")})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, reportMissing.GetRetInfo().GetCode())

	getMissing, err := service.GetDatasetPeriodCompleted(ctx, &pb.GetDatasetPeriodCompletedReq{
		SpaceId: "quant", DatasetId: "missing", CauseEventId: "source-ready", PeriodTime: 1786032000,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, getMissing.GetRetInfo().GetCode())

	reportDisabled, err := service.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "quant", Marker: validMarker("disabled")})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, reportDisabled.GetRetInfo().GetCode())

	getDisabled, err := service.GetDatasetPeriodCompleted(ctx, &pb.GetDatasetPeriodCompletedReq{
		SpaceId: "quant", DatasetId: "disabled", CauseEventId: "source-ready", PeriodTime: 1786032000,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, getDisabled.GetRetInfo().GetCode())

	reportEmpty, err := service.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "", Marker: validMarker("missing")})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, reportEmpty.GetRetInfo().GetCode())

	// 快照未初始化时归为内部错误（可重试）。
	noSnapSvc, err := New(Options{Store: store})
	require.NoError(t, err)
	reportNoSnap, err := noSnapSvc.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "quant", Marker: validMarker("missing")})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, reportNoSnap.GetRetInfo().GetCode())

	getNoSnap, err := noSnapSvc.GetDatasetPeriodCompleted(ctx, &pb.GetDatasetPeriodCompletedReq{
		SpaceId: "quant", DatasetId: "missing", CauseEventId: "source-ready", PeriodTime: 1786032000,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, getNoSnap.GetRetInfo().GetCode())
}

// 合成偏移数据集（1h@15m）上报 xx:15 的写入方完成标记能完整保存、回读并解码。
func TestDatasetPeriodCompletedMarkerSupportsOffsetBarFrequency(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	datasets := newTestDatasetCache(t, []*pb.Dataset{{
		SpaceId: "crypto", DatasetId: "kline_1h_15m", Status: "active",
		DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1h@15m", Alignment: "epoch_utc",
	}}, nil)
	service, err := New(Options{Store: store, Datasets: datasets})
	require.NoError(t, err)

	periodAt15 := time.Date(2026, 12, 11, 8, 15, 0, 0, time.UTC)
	marker := &pb.DatasetPeriodCompletedMarker{
		DatasetId: "kline_1h_15m", Frequency: "1h@15m", PeriodTime: periodAt15.Unix(),
		Status: "complete", UniverseSubjectIds: []string{"BTC-USDT", "ETH-USDT"},
		CauseEventId: "resample-cause-1", CompletedAt: periodAt15.Add(time.Hour + 2*time.Second).UnixMilli(),
	}
	rsp, err := service.ReportDatasetPeriodCompleted(ctx, &pb.ReportDatasetPeriodCompletedReq{SpaceId: "crypto", Marker: marker})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())

	got, err := service.GetDatasetPeriodCompleted(ctx, &pb.GetDatasetPeriodCompletedReq{
		SpaceId: "crypto", DatasetId: "kline_1h_15m", CauseEventId: "resample-cause-1", PeriodTime: periodAt15.Unix(),
	})
	require.NoError(t, err)
	require.True(t, got.GetFound())
	require.Equal(t, "1h@15m", got.GetMarker().GetFrequency())
	require.Equal(t, periodAt15.Unix(), got.GetMarker().GetPeriodTime())
}
