package rpc

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/ingest"
	"github.com/mooyang-code/moox/modules/logcenter/internal/query"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	logcenterpb "github.com/mooyang-code/moox/modules/logcenter/proto/logcentergen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/errs"
)

type env struct {
	svc       *Service
	ingester  *ingest.Ingester
	rejecting bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store, err := storage.Open(t.TempDir(), storage.Options{NoSync: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	e := &env{}
	e.ingester = ingest.New(ingest.Options{
		Write:         store.Write,
		Rejecting:     func() bool { return e.rejecting },
		FlushInterval: 10 * time.Millisecond,
	})
	t.Cleanup(e.ingester.Close)
	e.svc = New(e.ingester, query.New(store, query.Options{}))
	return e
}

func batch(seq uint64, now time.Time) *logshippb.IngestReq {
	return &logshippb.IngestReq{Component: "trade", Host: "overseas", Boot: "b1", BatchSeq: seq, Records: []*logshippb.LogRecord{
		{LoggedAt: now.UnixMilli(), Level: "info", Message: "first", Seq: 1, TraceId: "t1", Fields: map[string]string{"symbol": "BTC-USDT"}},
		{LoggedAt: now.UnixMilli() + 1, Level: "error", Message: "second", Seq: 2},
		{LoggedAt: now.UnixMilli() + 2, Level: "verbose", Message: "dropped", Seq: 3},
	}}
}

func TestIngestQueryHits(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now()

	rsp, err := e.svc.Ingest(ctx, batch(1, now))
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.EqualValues(t, 2, rsp.GetAccepted())
	require.EqualValues(t, 1, rsp.GetDropped())
	require.False(t, rsp.GetDuplicate())

	rsp, err = e.svc.Ingest(ctx, batch(1, now))
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.True(t, rsp.GetDuplicate())

	start, end := now.Add(-time.Minute).UnixMilli(), now.Add(time.Minute).UnixMilli()
	q, err := e.svc.Query(ctx, &logcenterpb.QueryReq{StartAt: start, EndAt: end, Order: "asc"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, q.GetRetInfo().GetCode())
	require.Len(t, q.GetRows(), 2)
	first := q.GetRows()[0]
	require.Equal(t, "trade", first.GetComponent())
	require.Equal(t, "overseas", first.GetHost())
	require.Equal(t, "b1", first.GetBoot())
	require.EqualValues(t, 1, first.GetSeq())
	require.Equal(t, "t1", first.GetTraceId())
	require.Equal(t, map[string]string{"symbol": "BTC-USDT"}, first.GetFields())
	require.NotEmpty(t, first.GetCursor())
	require.Equal(t, q.GetRows()[1].GetCursor(), q.GetNextCursor())
	require.False(t, q.GetHasMore())

	// 从第一行的游标之后接着取。
	q, err = e.svc.Query(ctx, &logcenterpb.QueryReq{StartAt: start, EndAt: end, Order: "asc", Cursor: first.GetCursor()})
	require.NoError(t, err)
	require.Len(t, q.GetRows(), 1)
	require.Equal(t, "second", q.GetRows()[0].GetMessage())

	h, err := e.svc.Hits(ctx, &logcenterpb.HitsReq{StartAt: start, EndAt: end, Filter: &logcenterpb.Filter{Levels: []string{"error"}}})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, h.GetRetInfo().GetCode())
	require.EqualValues(t, 1, h.GetTotal())
	require.Equal(t, `_time:[`, h.GetLogsql()[:7])
	var errors uint32
	for _, b := range h.GetBuckets() {
		errors += b.GetError()
	}
	require.EqualValues(t, 1, errors)
}

func TestIngestErrors(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now()

	bad := batch(1, now)
	bad.Host = ""
	rsp, err := e.svc.Ingest(ctx, bad)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())

	e.rejecting = true
	rsp, err = e.svc.Ingest(ctx, batch(1, now))
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_LOG_STORAGE_FULL, rsp.GetRetInfo().GetCode())

	// 正在退出：tRPC 框架错误“服务不存在”，上报端按通道问题重发。
	e.ingester.Close()
	_, err = e.svc.Ingest(ctx, batch(2, now))
	require.Error(t, err)
	require.EqualValues(t, errs.RetServerNoService, errs.Code(err))
}

func TestQueryErrors(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now()
	start, end := now.Add(-time.Minute).UnixMilli(), now.UnixMilli()
	for _, req := range []*logcenterpb.QueryReq{
		{StartAt: start, EndAt: end, Order: "newest"},
		{StartAt: end, EndAt: start},
		{StartAt: start, EndAt: end, Cursor: "not-a-cursor"},
		{StartAt: start, EndAt: end, Filter: &logcenterpb.Filter{Levels: []string{"debug"}}},
		{StartAt: start, EndAt: end, Filter: &logcenterpb.Filter{Fields: map[string]string{"_time": "1"}}},
	} {
		rsp, err := e.svc.Query(ctx, req)
		require.NoError(t, err)
		require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "%v", req)
	}
	h, err := e.svc.Hits(ctx, &logcenterpb.HitsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, h.GetRetInfo().GetCode())

	require.Equal(t, commonpb.ErrorCode_QUERY_SHAPE_UNSUPPORTED, retErr(query.ErrTimeout).GetCode())
	require.Equal(t, commonpb.ErrorCode_QUERY_SHAPE_UNSUPPORTED, retErr(query.ErrTooLarge).GetCode())
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, retErr(context.Canceled).GetCode())
}
