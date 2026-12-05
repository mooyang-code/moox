package rpc

import (
	"context"
	"errors"
	"io"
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

// LogsQL：纯过滤照常翻页；带管道一次返回行结果或统计结果表；Hits、Facets 只用过滤部分；与结构化条件二选一。
func TestLogsQL(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now()
	_, err := e.svc.Ingest(ctx, batch(1, now))
	require.NoError(t, err)
	start, end := now.Add(-time.Minute).UnixMilli(), now.Add(time.Minute).UnixMilli()

	q, err := e.svc.Query(ctx, &logcenterpb.QueryReq{StartAt: start, EndAt: end, Logsql: " component:=trade  level:=error ", Limit: 1})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, q.GetRetInfo().GetCode())
	require.Len(t, q.GetRows(), 1)
	require.Equal(t, "second", q.GetRows()[0].GetMessage())
	cursor := q.GetNextCursor()
	require.NotEmpty(t, cursor)
	require.Equal(t, "component:=trade level:=error", q.GetLogsql())
	require.Empty(t, q.GetColumns())

	q, err = e.svc.Query(ctx, &logcenterpb.QueryReq{StartAt: start, EndAt: end, Logsql: "* | stats by (level) count() as n"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, q.GetRetInfo().GetCode())
	require.Equal(t, []string{"level", "n"}, q.GetColumns())
	require.Len(t, q.GetTable(), 2)
	require.Equal(t, []string{"error", "1"}, q.GetTable()[0].GetValues())
	require.Equal(t, []string{"info", "1"}, q.GetTable()[1].GetValues())
	require.Empty(t, q.GetRows())
	require.Empty(t, q.GetNextCursor())
	require.False(t, q.GetHasMore())

	q, err = e.svc.Query(ctx, &logcenterpb.QueryReq{StartAt: start, EndAt: end, Logsql: "* | sort by (_time) limit 1 | fields symbol"})
	require.NoError(t, err)
	require.Len(t, q.GetRows(), 1)
	require.Equal(t, map[string]string{"symbol": "BTC-USDT"}, q.GetRows()[0].GetFields())
	require.Empty(t, q.GetRows()[0].GetMessage())
	require.Empty(t, q.GetRows()[0].GetCursor())

	h, err := e.svc.Hits(ctx, &logcenterpb.HitsReq{StartAt: start, EndAt: end, Logsql: "level:=error | stats count()"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, h.GetRetInfo().GetCode())
	require.EqualValues(t, 1, h.GetTotal())
	require.Equal(t, "level:=error", h.GetLogsql())

	f, err := e.svc.Facets(ctx, &logcenterpb.FacetsReq{StartAt: start, EndAt: end, Logsql: "* | limit 1"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, f.GetRetInfo().GetCode())
	require.Len(t, f.GetFacets(), 5)
	require.Equal(t, "component", f.GetFacets()[0].GetField())
	require.Equal(t, "trade", f.GetFacets()[0].GetValues()[0].GetValue())
	require.EqualValues(t, 2, f.GetFacets()[0].GetValues()[0].GetHits())
	require.Equal(t, "level", f.GetFacets()[2].GetField())
	require.Len(t, f.GetFacets()[2].GetValues(), 2)

	for _, req := range []*logcenterpb.QueryReq{
		{StartAt: start, EndAt: end, Logsql: "error", Filter: &logcenterpb.Filter{Levels: []string{"error"}}},
		{StartAt: start, EndAt: end, Logsql: "error |"},
		{StartAt: start, EndAt: end, Logsql: "* | sort by (_time)"},
		{StartAt: start, EndAt: end, Logsql: "* | stats count()", Cursor: cursor}, // 带管道的查询不翻页
		{StartAt: start, EndAt: end, Logsql: "error OR _time:5m"},
	} {
		rsp, err := e.svc.Query(ctx, req)
		require.NoError(t, err)
		require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "%v", req)
		require.NotEmpty(t, rsp.GetRetInfo().GetMsg())
	}
	h, err = e.svc.Hits(ctx, &logcenterpb.HitsReq{StartAt: start, EndAt: end, Logsql: "error", Filter: &logcenterpb.Filter{Keyword: "x"}})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, h.GetRetInfo().GetCode())
	f, err = e.svc.Facets(ctx, &logcenterpb.FacetsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, f.GetRetInfo().GetCode())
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
	require.Equal(t, errs.ErrorTypeFramework, frameType(err))
}

// 落盘失败、请求时限已到都返回 tRPC 框架错误（不是业务错误），上报端按通道问题重发，不会丢掉这一批。
func TestIngestChannelErrors(t *testing.T) {
	now := time.Now()
	failed := make(chan int, 1)
	failing := ingest.New(ingest.Options{
		Write:          func([]storage.Row) error { return errors.New("disk I/O error") },
		MaxBufferBytes: 1, // 每批进缓冲就立即落盘
		Exit:           func(code int) { failed <- code },
		Stderr:         io.Discard,
	})
	t.Cleanup(failing.Close)
	_, err := New(failing, nil).Ingest(context.Background(), batch(1, now))
	require.Error(t, err)
	require.EqualValues(t, errs.RetServerNoService, errs.Code(err))
	require.Equal(t, errs.ErrorTypeFramework, frameType(err))
	require.Equal(t, 1, <-failed)

	slow := ingest.New(ingest.Options{Write: func([]storage.Row) error { return nil }, FlushInterval: time.Hour})
	t.Cleanup(slow.Close)
	expired, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, ctx := range []context.Context{expired, canceled} {
		_, err := New(slow, nil).Ingest(ctx, batch(1, now))
		require.Error(t, err)
		require.EqualValues(t, errs.RetServerTimeout, errs.Code(err))
		require.Equal(t, errs.ErrorTypeFramework, frameType(err))
	}
}

// 查询范围的上界（现在 + FutureHorizon）要宽于写入对未来时间的容忍，否则刚写入的行会被截掉。
func TestQueryHorizonCoversIngestWindow(t *testing.T) {
	require.Less(t, ingest.FutureWindow, query.FutureHorizon)
}

func frameType(err error) int {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Type
	}
	return -1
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
	require.Equal(t, commonpb.ErrorCode_QUERY_SHAPE_UNSUPPORTED, retErr(query.ErrResultTooLarge).GetCode())
	require.Equal(t, commonpb.ErrorCode_QUERY_SHAPE_UNSUPPORTED, retErr(query.ErrTooManyGroups).GetCode())
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, retErr(context.Canceled).GetCode())
}
