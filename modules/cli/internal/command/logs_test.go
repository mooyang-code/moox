package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	logcenterpb "github.com/mooyang-code/moox/modules/logcenter/proto/logcentergen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// logsFakeRow 是替身日志中心里的一行：arrive 是它可查到的时刻（上报攒批与落盘的延迟）。
type logsFakeRow struct {
	row    *logcenterpb.LogRow
	arrive time.Time
}

// logsFakeGateway 按日志中心的规则回答 Query：时间范围 [start, end)、按（时间、序号）排序、从游标之后取、多取一行判断 has_more。
// 游标就是“时间/序号”，序号全局唯一。
type logsFakeGateway struct {
	now     func() time.Time
	rows    []logsFakeRow
	queries []*logcenterpb.QueryReq
	// queryRsp 不为空时 Query 直接回它（带管道的 LogsQL 的结果）。
	queryRsp  *logcenterpb.QueryRsp
	hits      *logcenterpb.HitsReq
	hitsRsp   *logcenterpb.HitsRsp
	facets    *logcenterpb.FacetsReq
	facetsRsp *logcenterpb.FacetsRsp
	failNext  int
	closed    bool
}

func (g *logsFakeGateway) Invoke(_ context.Context, service, method string, req, rsp any) error {
	if service != logCenterSvc {
		return fmt.Errorf("unexpected service %s", service)
	}
	switch method {
	case "Hits":
		g.hits = proto.Clone(req.(proto.Message)).(*logcenterpb.HitsReq)
		proto.Merge(rsp.(proto.Message), g.hitsRsp)
		return nil
	case "Facets":
		g.facets = proto.Clone(req.(proto.Message)).(*logcenterpb.FacetsReq)
		proto.Merge(rsp.(proto.Message), g.facetsRsp)
		return nil
	case "Query":
	default:
		return fmt.Errorf("unexpected method %s", method)
	}
	q := proto.Clone(req.(proto.Message)).(*logcenterpb.QueryReq)
	g.queries = append(g.queries, q)
	if g.failNext > 0 {
		g.failNext--
		return errors.New("网关连接中断")
	}
	if g.queryRsp != nil {
		proto.Merge(rsp.(proto.Message), g.queryRsp)
		return nil
	}
	asc := q.GetOrder() == "asc"
	var matched []*logcenterpb.LogRow
	for _, item := range g.rows {
		at := item.row.GetLoggedAt()
		if at < q.GetStartAt() || at >= q.GetEndAt() || (g.now != nil && item.arrive.After(g.now())) {
			continue
		}
		if q.GetCursor() != "" {
			c := logsCompare(item.row.GetCursor(), q.GetCursor())
			if asc && c <= 0 || !asc && c >= 0 {
				continue
			}
		}
		matched = append(matched, item.row)
	}
	slices.SortFunc(matched, func(a, b *logcenterpb.LogRow) int {
		if asc {
			return logsCompare(a.GetCursor(), b.GetCursor())
		}
		return logsCompare(b.GetCursor(), a.GetCursor())
	})
	limit := int(q.GetLimit())
	if limit == 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	out := rsp.(*logcenterpb.QueryRsp)
	out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
	out.Logsql = "fake"
	out.NextCursor = q.GetCursor()
	if len(matched) > limit {
		matched, out.HasMore = matched[:limit], true
	}
	out.Rows = matched
	if len(matched) > 0 {
		out.NextCursor = matched[len(matched)-1].GetCursor()
	}
	return nil
}
func (g *logsFakeGateway) Close() error { g.closed = true; return nil }
func (g *logsFakeGateway) Forward(context.Context, string, string, int, []byte) ([]byte, error) {
	return nil, nil
}

func logsCursor(at int64, seq uint64) string { return fmt.Sprintf("%d/%d", at, seq) }

func logsCompare(a, b string) int {
	var at1, at2 int64
	var seq1, seq2 uint64
	fmt.Sscanf(a, "%d/%d", &at1, &seq1)
	fmt.Sscanf(b, "%d/%d", &at2, &seq2)
	if at1 != at2 {
		return compareInt(at1, at2)
	}
	return compareInt(int64(seq1), int64(seq2))
}

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func useLogsGateway(t *testing.T, gateway *logsFakeGateway, now time.Time) {
	t.Helper()
	previous, previousTime := openCommandGateway, logsTime
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	logsTime.now = func() time.Time { return now }
	t.Cleanup(func() { openCommandGateway, logsTime = previous, previousTime })
}

func runLogsCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newLogsCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SetContext(t.Context())
	err := cmd.Execute()
	return out.String(), err
}

func TestLogsQueryMapsEveryFlagToTheStructuredFilter(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	at := time.Date(2026, 12, 4, 8, 30, 0, 123_000_000, time.UTC).UnixMilli()
	gateway := &logsFakeGateway{rows: []logsFakeRow{{row: &logcenterpb.LogRow{
		LoggedAt: at, Level: "error", Component: "trade", Host: "trading", Boot: "b1", Seq: 7, TraceId: "t1",
		Caller: "trade/order.go:88", Event: "e1", Message: "下单被拒", Fields: map[string]string{"k": "v"}, Cursor: logsCursor(at, 7),
	}}}}
	useLogsGateway(t, gateway, now)
	out, err := runLogsCommand(t, "query",
		"--component", "trade, collector", "--component", "trade", "--host", "trading", "--level", "error,warn",
		"--important", "--keyword", " 下单 ", "--caller", "trade/", "--event", "e1", "--trace", "t1",
		"--field", "k=v", "--field", "expr=a=b",
		"--start", "2026-12-04T08:00:00+00:00", "--end", "2026-12-04T09:00", "--limit", "50", "--order", "asc", "--cursor", " c0 ")
	require.NoError(t, err)
	require.Len(t, gateway.queries, 1)
	req := gateway.queries[0]
	assert.Equal(t, time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC).UnixMilli(), req.GetStartAt())
	assert.Equal(t, time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC).UnixMilli(), req.GetEndAt())
	assert.Equal(t, uint32(50), req.GetLimit())
	assert.Equal(t, "asc", req.GetOrder())
	assert.Equal(t, "c0", req.GetCursor())
	assert.True(t, proto.Equal(&logcenterpb.Filter{
		Components: []string{"trade", "collector"}, Hosts: []string{"trading"}, Levels: []string{"error", "warn"},
		Important: true, Keyword: "下单", Caller: "trade/", Event: "e1", TraceId: "t1",
		Fields: map[string]string{"k": "v", "expr": "a=b"},
	}, req.GetFilter()), "%v", req.GetFilter())
	assert.True(t, gateway.closed)

	var printed struct {
		LogSQL     string    `json:"logsql"`
		Rows       []logsRow `json:"rows"`
		NextCursor string    `json:"next_cursor"`
		HasMore    bool      `json:"has_more"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &printed))
	assert.Equal(t, "fake", printed.LogSQL)
	require.Len(t, printed.Rows, 1)
	assert.Equal(t, "2026-12-04T08:30:00.123Z", printed.Rows[0].Time)
	assert.Equal(t, logsRow{
		Time: "2026-12-04T08:30:00.123Z", LoggedAt: at, Level: "error", Component: "trade", Host: "trading", Boot: "b1", Seq: 7,
		TraceID: "t1", Caller: "trade/order.go:88", Event: "e1", Message: "下单被拒", Fields: map[string]string{"k": "v"}, Cursor: logsCursor(at, 7),
	}, printed.Rows[0])
	assert.Equal(t, logsCursor(at, 7), printed.NextCursor)
	assert.False(t, printed.HasMore)
}

func TestLogsQueryDefaultsToTheLastHourNewestFirst(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	gateway := &logsFakeGateway{}
	useLogsGateway(t, gateway, now)
	out, err := runLogsCommand(t, "query")
	require.NoError(t, err)
	req := gateway.queries[0]
	assert.Equal(t, now.Add(-time.Hour).UnixMilli(), req.GetStartAt())
	assert.Equal(t, now.UnixMilli(), req.GetEndAt())
	assert.Equal(t, "desc", req.GetOrder())
	assert.Equal(t, uint32(100), req.GetLimit())
	assert.True(t, proto.Equal(&logcenterpb.Filter{}, req.GetFilter()))
	assert.Contains(t, out, `"rows": []`)

	// 只给 --end 时往前推 --since
	_, err = runLogsCommand(t, "query", "--since", "30m", "--end", "2026-12-04T08:00:00Z")
	require.NoError(t, err)
	req = gateway.queries[1]
	end := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	assert.Equal(t, end.Add(-30*time.Minute).UnixMilli(), req.GetStartAt())
	assert.Equal(t, end.UnixMilli(), req.GetEndAt())
}

// 翻页：第一次按 --since 查，之后把输出的 start、end 原样传回 --start、--end。两次运行之间隔多久都是同一个范围，
// 毫秒不丢，翻完与范围内的行逐一相同，范围外的（更早的、之后新到的）一行也不带。
func TestLogsQueryPagesWithTheEchoedRange(t *testing.T) {
	start := time.Date(2026, 12, 4, 9, 0, 0, 437_000_000, time.UTC)
	now := start.Add(time.Hour)
	gateway := &logsFakeGateway{}
	var want []string
	for i := -2; i < 30; i++ {
		at := start.Add(time.Duration(i) * 150 * time.Second)
		seq := uint64(i + 10)
		row := &logcenterpb.LogRow{LoggedAt: at.UnixMilli(), Seq: seq, Cursor: logsCursor(at.UnixMilli(), seq)}
		gateway.rows = append(gateway.rows, logsFakeRow{row: row})
		if !at.Before(start) && at.Before(now) {
			want = append(want, row.GetCursor())
		}
	}
	slices.Reverse(want)
	useLogsGateway(t, gateway, now)
	clock := now
	logsTime.now = func() time.Time { return clock }

	type page struct {
		Start      string    `json:"start"`
		End        string    `json:"end"`
		Rows       []logsRow `json:"rows"`
		NextCursor string    `json:"next_cursor"`
		HasMore    bool      `json:"has_more"`
	}
	read := func(args ...string) page {
		t.Helper()
		out, err := runLogsCommand(t, append([]string{"query", "--limit", "5"}, args...)...)
		require.NoError(t, err)
		var p page
		require.NoError(t, json.Unmarshal([]byte(out), &p))
		return p
	}
	p := read()
	assert.Equal(t, "2026-12-04T09:00:00.437Z", p.Start)
	assert.Equal(t, "2026-12-04T10:00:00.437Z", p.End)
	var got []string
	for {
		for _, row := range p.Rows {
			got = append(got, row.Cursor)
		}
		if !p.HasMore {
			break
		}
		// 两次运行之间隔了 10 分钟，又有新日志进来，范围也不动
		clock = clock.Add(10 * time.Minute)
		next := read("--start", p.Start, "--end", p.End, "--cursor", p.NextCursor)
		assert.Equal(t, p.Start, next.Start)
		assert.Equal(t, p.End, next.End)
		p = next
	}
	assert.Equal(t, want, got)
	require.Len(t, gateway.queries, 5)
	for _, q := range gateway.queries {
		assert.Equal(t, start.UnixMilli(), q.GetStartAt())
		assert.Equal(t, now.UnixMilli(), q.GetEndAt())
	}
}

func TestLogsCommandsRejectBadFlagsBeforeConnecting(t *testing.T) {
	gateway := &logsFakeGateway{}
	useLogsGateway(t, gateway, time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"query", "--since", "2h", "--start", "2026-12-04"}, "--since 与 --start 只能给一个"},
		{[]string{"query", "--order", "newest"}, "--order 只能是 desc 或 asc"},
		{[]string{"query", "--field", "account"}, `--field "account" 要写成 键=值`},
		{[]string{"query", "--field", "=1"}, "要写成 键=值"},
		{[]string{"query", "--start", "2026-12-04T09:00", "--end", "2026-12-04T08:00"}, "终点要晚于起点"},
		{[]string{"query", "--start", "昨天"}, "--start 需要 RFC3339 时间"},
		{[]string{"query", "--since", "0s"}, "--since 要大于 0"},
		// 翻页要固定范围：--since（含默认的 1h）按每次运行的时刻算，会移动
		{[]string{"query", "--cursor", "c1"}, "--cursor 不能和 --since 一起用"},
		{[]string{"query", "--cursor", "c1", "--since", "2h"}, "--cursor 不能和 --since 一起用"},
		{[]string{"query", "--cursor", "c1", "--end", "2026-12-04T08:00"}, "--cursor 不能和 --since 一起用"},
		{[]string{"hits", "--since", "1h", "--start", "2026-12-04"}, "--since 与 --start 只能给一个"},
		{[]string{"facets", "--since", "1h", "--start", "2026-12-04"}, "--since 与 --start 只能给一个"},
		{[]string{"facets", "--field", "x"}, "要写成 键=值"},
		{[]string{"tail", "--since", "-1m"}, "--since 要大于 0"},
		{[]string{"tail", "--field", "x"}, "要写成 键=值"},
	} {
		_, err := runLogsCommand(t, tc.args...)
		require.Error(t, err, tc.args)
		assert.Contains(t, err.Error(), tc.want, tc.args)
	}
	assert.Empty(t, gateway.queries, "参数不合法时不连网关")
}

func TestLogsQuerySurfacesBusinessErrors(t *testing.T) {
	useLogsGateway(t, &logsFakeGateway{}, time.Now())
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		return &logsRetGateway{}, nil
	}
	t.Cleanup(func() { openCommandGateway = previous })
	_, err := runLogsCommand(t, "query", "--level", "debug")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "查询日志中心")
	assert.Contains(t, err.Error(), "级别只能是")
}

type logsRetGateway struct{ logsFakeGateway }

func (g *logsRetGateway) Invoke(_ context.Context, _, _ string, _, rsp any) error {
	rsp.(*logcenterpb.QueryRsp).RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: "级别只能是 info、warn、error、fatal"}
	return nil
}

func TestLogsHitsPrintsBuckets(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour).UnixMilli()
	gateway := &logsFakeGateway{hitsRsp: &logcenterpb.HitsRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Step: 60_000, Total: 5, Logsql: "fake",
		Buckets: []*logcenterpb.HitBucket{{StartAt: start, Info: 1, Warn: 1, Error: 2, Fatal: 1, Total: 5}},
	}}
	useLogsGateway(t, gateway, now)
	out, err := runLogsCommand(t, "hits", "--component", "trade", "--important")
	require.NoError(t, err)
	require.NotNil(t, gateway.hits)
	assert.Equal(t, start, gateway.hits.GetStartAt())
	assert.Equal(t, now.UnixMilli(), gateway.hits.GetEndAt())
	assert.True(t, proto.Equal(&logcenterpb.Filter{Components: []string{"trade"}, Important: true}, gateway.hits.GetFilter()))
	var printed struct {
		Start   string           `json:"start"`
		End     string           `json:"end"`
		Step    int64            `json:"step"`
		Total   int              `json:"total"`
		Buckets []map[string]any `json:"buckets"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &printed))
	assert.Equal(t, "2026-12-04T09:00:00.000Z", printed.Start)
	assert.Equal(t, "2026-12-04T10:00:00.000Z", printed.End)
	assert.Equal(t, int64(60_000), printed.Step)
	assert.Equal(t, 5, printed.Total)
	require.Len(t, printed.Buckets, 1)
	assert.Equal(t, "2026-12-04T09:00:00.000Z", printed.Buckets[0]["time"])
	assert.EqualValues(t, 2, printed.Buckets[0]["error"])
}

func TestLogsFacetsPrintsValues(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	gateway := &logsFakeGateway{facetsRsp: &logcenterpb.FacetsRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Logsql: "fake",
		Facets: []*logcenterpb.Facet{
			{Field: "component", Values: []*logcenterpb.FacetValue{{Value: "trade", Hits: 7}, {Value: "admin", Hits: 2}}},
			{Field: "caller"},
		},
	}}
	useLogsGateway(t, gateway, now)
	out, err := runLogsCommand(t, "facets", "--level", "error", "--since", "2h")
	require.NoError(t, err)
	require.NotNil(t, gateway.facets)
	assert.Equal(t, now.Add(-2*time.Hour).UnixMilli(), gateway.facets.GetStartAt())
	assert.Equal(t, now.UnixMilli(), gateway.facets.GetEndAt())
	assert.True(t, proto.Equal(&logcenterpb.Filter{Levels: []string{"error"}}, gateway.facets.GetFilter()))
	var printed struct {
		Start  string `json:"start"`
		LogsQL string `json:"logsql"`
		Facets []struct {
			Field  string `json:"field"`
			Values []struct {
				Value string `json:"value"`
				Hits  uint64 `json:"hits"`
			} `json:"values"`
		} `json:"facets"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &printed))
	assert.Equal(t, "2026-12-04T08:00:00.000Z", printed.Start)
	assert.Equal(t, "fake", printed.LogsQL)
	require.Len(t, printed.Facets, 2)
	assert.Equal(t, "component", printed.Facets[0].Field)
	require.Len(t, printed.Facets[0].Values, 2)
	assert.Equal(t, "trade", printed.Facets[0].Values[0].Value)
	assert.EqualValues(t, 7, printed.Facets[0].Values[0].Hits)
	assert.Empty(t, printed.Facets[1].Values)
}

// logs tail 用替身验证不重不漏：日志陆续到达（各自晚 0～4 秒才查得到，同一毫秒有多行），中间有一次超过一页的突发和一次请求失败，
// 输出的应当正好是开头最近的 --limit 行加上之后的每一行，按时间正序，没有重复也没有遗漏。
func TestLogsTailPrintsEveryRowOnceInOrder(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	now := start
	random := rand.New(rand.NewSource(7))
	gateway := &logsFakeGateway{now: func() time.Time { return now }}
	var seq uint64
	add := func(at time.Time) {
		seq++
		ms := at.UnixMilli()
		gateway.rows = append(gateway.rows, logsFakeRow{
			row:    &logcenterpb.LogRow{LoggedAt: ms, Seq: seq, Level: "info", Component: "c", Host: "h", Message: fmt.Sprint(seq), Cursor: logsCursor(ms, seq)},
			arrive: at.Add(time.Duration(random.Intn(4000)) * time.Millisecond),
		})
	}
	// 开头之前的 30 分钟，每 7 秒一行
	for at := start.Add(-30 * time.Minute); at.Before(start); at = at.Add(7 * time.Second) {
		add(at)
	}
	// 之后的一分钟里每 300 毫秒一行，每秒的第一行同一毫秒再来一行
	for at := start; at.Before(start.Add(time.Minute)); at = at.Add(300 * time.Millisecond) {
		add(at)
		if at.Nanosecond() == 0 {
			add(at)
		}
	}
	// 第 20 秒的一次突发：2500 行落在 200 毫秒里，一次取不完
	for i := 0; i < 2500; i++ {
		add(start.Add(20*time.Second + time.Duration(i%200)*time.Millisecond))
	}

	rounds := 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := logsClock{
		now: func() time.Time { return now },
		wait: func(ctx context.Context, d time.Duration) error {
			rounds++
			if rounds == 15 {
				gateway.failNext = 1
			}
			if now.Sub(start) > time.Minute+logsTailLag+logsTailInterval {
				cancel()
				return ctx.Err()
			}
			now = now.Add(d)
			return nil
		},
	}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })

	var out, errOut bytes.Buffer
	flags := logsTailFlags{Since: time.Hour, Limit: 20, logsFilterFlags: logsFilterFlags{Components: []string{"c"}}}
	require.NoError(t, runLogsTail(ctx, &out, &errOut, flags, clock))
	assert.True(t, gateway.closed)
	assert.Contains(t, errOut.String(), "取新日志失败")

	// 期望：开头 [start-1h, start-5s) 里最新的 20 行，之后排在它们后面的全部行
	all := make([]*logcenterpb.LogRow, 0, len(gateway.rows))
	for _, item := range gateway.rows {
		all = append(all, item.row)
	}
	slices.SortFunc(all, func(a, b *logcenterpb.LogRow) int { return logsCompare(a.GetCursor(), b.GetCursor()) })
	backlogEnd := start.Add(-logsTailLag).UnixMilli()
	first := slices.IndexFunc(all, func(row *logcenterpb.LogRow) bool { return row.GetLoggedAt() >= backlogEnd }) - 20
	var want []string
	for _, row := range all[first:] {
		want = append(want, row.GetCursor())
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var row logsRow
		require.NoError(t, json.Unmarshal([]byte(line), &row), line)
		got = append(got, row.Cursor)
	}
	require.Equal(t, len(want), len(got))
	assert.Equal(t, want, got)
	// 每次请求都带着条件，轮询按正序、只取 5 秒以前的
	for _, q := range gateway.queries[1:] {
		assert.Equal(t, "asc", q.GetOrder())
		assert.Equal(t, []string{"c"}, q.GetFilter().GetComponents())
		assert.LessOrEqual(t, q.GetEndAt(), now.Add(-logsTailLag).UnixMilli())
	}
	assert.Equal(t, "desc", gateway.queries[0].GetOrder())
	assert.Equal(t, uint32(20), gateway.queries[0].GetLimit())
}

func TestLogsTailWithoutBacklogStartsFromNow(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	now := start
	gateway := &logsFakeGateway{now: func() time.Time { return now }}
	for i, at := range []time.Time{start.Add(-time.Minute), start.Add(-time.Second), start.Add(time.Second)} {
		ms := at.UnixMilli()
		gateway.rows = append(gateway.rows, logsFakeRow{row: &logcenterpb.LogRow{LoggedAt: ms, Seq: uint64(i + 1), Cursor: logsCursor(ms, uint64(i+1))}, arrive: at})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := logsClock{now: func() time.Time { return now }, wait: func(ctx context.Context, d time.Duration) error {
		if now.Sub(start) >= 10*time.Second {
			cancel()
			return ctx.Err()
		}
		now = now.Add(d)
		return nil
	}}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })
	var out bytes.Buffer
	require.NoError(t, runLogsTail(ctx, &out, &bytes.Buffer{}, logsTailFlags{Since: time.Hour}, clock))
	// --limit 0 不打印开头，只输出“现在 − 5 秒”之后的行：开头那一分钟前的行不输出，4 秒前与之后的都输出
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], logsCursor(start.Add(-time.Second).UnixMilli(), 2))
	assert.Contains(t, lines[1], logsCursor(start.Add(time.Second).UnixMilli(), 3))
}

func TestLogsqlPipes(t *testing.T) {
	for _, tc := range []struct {
		text  string
		pipes []string
		pages bool
	}{
		{"", nil, true},
		{"level:error component:=trade", nil, true},
		// 补采的块 ID、正则、单引号与反引号里的 | 都不是管道
		{`trace_id:="bf|task|ds|5m|BTC|1700000000"`, nil, true},
		{`_msg:~"err|warn"`, nil, true},
		{`'a|b' ` + "`c|d`", nil, true},
		{`"转义的 \" 引号 | 仍在串里"`, nil, true},
		{"level:error # 注释里的 | 不算\ncomponent:=trade", nil, true},
		{"level:error | fields _time, _msg", []string{"fields"}, true},
		{"* | keep _msg | FIELDS _msg", []string{"keep", "fields"}, true},
		{"level:error | stats by (component) count() as n | sort by (n desc) limit 5", []string{"stats", "sort"}, false},
		{"*|limit 10", []string{"limit"}, false},
		{"* | fields _msg | level:error", []string{"fields", "level"}, false},
		{`* | "省略 filter 的过滤"`, []string{""}, false},
	} {
		assert.Equal(t, tc.pipes, logsqlPipes(tc.text), tc.text)
		assert.Equal(t, tc.pages, logsqlPages(tc.text), tc.text)
	}
}

func TestLogsLogsQLArgumentRules(t *testing.T) {
	gateway := &logsFakeGateway{}
	useLogsGateway(t, gateway, time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"query", "level:error", "--component", "trade"}, "LogsQL 与条件参数 --component 不能同时用"},
		{[]string{"query", "level:error", "--important=false"}, "LogsQL 与条件参数 --important 不能同时用"},
		{[]string{"query", "--field", "k=v", "level:error"}, "LogsQL 与条件参数 --field 不能同时用"},
		{[]string{"hits", "level:error", "--trace", "t1"}, "LogsQL 与条件参数 --trace 不能同时用"},
		{[]string{"facets", "level:error", "--level", "warn"}, "LogsQL 与条件参数 --level 不能同时用"},
		{[]string{"tail", "level:error", "--keyword", "x"}, "LogsQL 与条件参数 --keyword 不能同时用"},
		{[]string{"query", "level:error", "component:=trade"}, "LogsQL 要作为一个参数传入"},
		{[]string{"tail", "a", "b"}, "LogsQL 要作为一个参数传入"},
		// 带管道的查询不翻页
		{[]string{"query", "* | stats count()", "--start", "2026-12-04", "--cursor", "c1"}, "不能带 --cursor"},
		// tail 只收过滤条件
		{[]string{"tail", "level:error | fields _msg"}, "logs tail 的 LogsQL 只能是过滤条件，不能带管道"},
		{[]string{"tail", "* | stats count()"}, "不能带管道"},
	} {
		_, err := runLogsCommand(t, tc.args...)
		require.Error(t, err, tc.args)
		assert.Contains(t, err.Error(), tc.want, tc.args)
	}
	assert.Empty(t, gateway.queries, "参数不合法时不连网关")
	assert.Nil(t, gateway.hits)
	assert.Nil(t, gateway.facets)
}

// 纯过滤的 LogsQL（可以带 fields）照旧按页输出；以 - 开头的 LogsQL 写在 -- 之后；只有空白的位置参数等于没给。
func TestLogsQuerySendsLogsQL(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	at := now.Add(-time.Minute).UnixMilli()
	gateway := &logsFakeGateway{rows: []logsFakeRow{{row: &logcenterpb.LogRow{LoggedAt: at, Seq: 1, Level: "error", Message: "m", Cursor: logsCursor(at, 1)}}}}
	useLogsGateway(t, gateway, now)
	out, err := runLogsCommand(t, "query", "--since", "2h", "--order", "asc", "--limit", "5", " level:error | fields _msg ")
	require.NoError(t, err)
	req := gateway.queries[0]
	assert.Equal(t, "level:error | fields _msg", req.GetLogsql())
	assert.Nil(t, req.GetFilter())
	assert.Equal(t, now.Add(-2*time.Hour).UnixMilli(), req.GetStartAt())
	assert.Equal(t, "asc", req.GetOrder())
	assert.Equal(t, uint32(5), req.GetLimit())
	var printed map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &printed))
	assert.Equal(t, logsCursor(at, 1), printed["next_cursor"])
	assert.Equal(t, false, printed["has_more"])
	assert.Equal(t, logsCursor(at, 1), printed["rows"].([]any)[0].(map[string]any)["cursor"])

	_, err = runLogsCommand(t, "query", "--since", "1h", "--", "-component:=storage-view level:error")
	require.NoError(t, err)
	assert.Equal(t, "-component:=storage-view level:error", gateway.queries[1].GetLogsql())

	_, err = runLogsCommand(t, "query", "  ", "--component", "trade")
	require.NoError(t, err)
	assert.Empty(t, gateway.queries[2].GetLogsql())
	assert.Equal(t, []string{"trade"}, gateway.queries[2].GetFilter().GetComponents())
}

// 带管道的 LogsQL 一次返回：行结果只输出 rows（行不带游标），统计结果输出 columns 与 table，都没有 next_cursor、has_more。
func TestLogsQueryPipedOutputs(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	at := now.Add(-time.Minute).UnixMilli()
	gateway := &logsFakeGateway{queryRsp: &logcenterpb.QueryRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Logsql: "level:error | sort by (_time) limit 1",
		Rows: []*logcenterpb.LogRow{{LoggedAt: at, Level: "error", Component: "trade", Host: "trading", Message: "下单被拒"}},
	}}
	useLogsGateway(t, gateway, now)
	out, err := runLogsCommand(t, "query", "level:error | sort by (_time) limit 1")
	require.NoError(t, err)
	assert.Equal(t, "level:error | sort by (_time) limit 1", gateway.queries[0].GetLogsql())
	var rows map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &rows))
	assert.ElementsMatch(t, []string{"start", "end", "logsql", "rows"}, slices.Collect(maps.Keys(rows)))
	assert.NotContains(t, string(rows["rows"]), `"cursor"`)
	assert.Contains(t, string(rows["rows"]), `"message": "下单被拒"`)

	gateway.queryRsp = &logcenterpb.QueryRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Logsql: "* | stats by (component) count() as n",
		Columns: []string{"component", "n"},
		Table:   []*logcenterpb.TableRow{{Values: []string{"trade", "7"}}, {Values: []string{"admin", "2"}}},
	}
	out, err = runLogsCommand(t, "query", "* | stats by (component) count() as n", "--start", "2026-12-04T08:00", "--end", "2026-12-04T09:00")
	require.NoError(t, err)
	var table struct {
		Start   string     `json:"start"`
		End     string     `json:"end"`
		LogsQL  string     `json:"logsql"`
		Columns []string   `json:"columns"`
		Table   [][]string `json:"table"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &table))
	assert.Equal(t, "2026-12-04T08:00:00.000Z", table.Start)
	assert.Equal(t, "2026-12-04T09:00:00.000Z", table.End)
	assert.Equal(t, "* | stats by (component) count() as n", table.LogsQL)
	assert.Equal(t, []string{"component", "n"}, table.Columns)
	assert.Equal(t, [][]string{{"trade", "7"}, {"admin", "2"}}, table.Table)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &keys))
	assert.ElementsMatch(t, []string{"start", "end", "logsql", "columns", "table"}, slices.Collect(maps.Keys(keys)))

	// 没有分组结果时 table 是空数组
	gateway.queryRsp = &logcenterpb.QueryRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Columns: []string{"component", "n"}}
	out, err = runLogsCommand(t, "query", "* | stats by (component) count() as n")
	require.NoError(t, err)
	assert.Contains(t, out, `"table": []`)
}

func TestLogsHitsAndFacetsSendLogsQL(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	gateway := &logsFakeGateway{
		hitsRsp:   &logcenterpb.HitsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}},
		facetsRsp: &logcenterpb.FacetsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}},
	}
	useLogsGateway(t, gateway, now)
	_, err := runLogsCommand(t, "hits", "{component=\"trade\"} level:error | stats count()")
	require.NoError(t, err)
	assert.Equal(t, `{component="trade"} level:error | stats count()`, gateway.hits.GetLogsql())
	assert.Nil(t, gateway.hits.GetFilter())
	_, err = runLogsCommand(t, "facets", "level:error", "--since", "30m")
	require.NoError(t, err)
	assert.Equal(t, "level:error", gateway.facets.GetLogsql())
	assert.Nil(t, gateway.facets.GetFilter())
	assert.Equal(t, now.Add(-30*time.Minute).UnixMilli(), gateway.facets.GetStartAt())
}

// 一轮取完（没有 has_more）就把起点推到这一轮的终点：长时间没有新的匹配行时，每次查询的窗口仍只有一个轮询间隔。
func TestLogsTailAdvancesWindowWhenNothingMatches(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	now := start
	gateway := &logsFakeGateway{now: func() time.Time { return now }}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := logsClock{now: func() time.Time { return now }, wait: func(ctx context.Context, d time.Duration) error {
		if now.Sub(start) >= time.Hour {
			cancel()
			return ctx.Err()
		}
		now = now.Add(d)
		return nil
	}}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })
	require.NoError(t, runLogsTail(ctx, &bytes.Buffer{}, &bytes.Buffer{}, logsTailFlags{Since: time.Hour}, clock))
	require.Greater(t, len(gateway.queries), 1000)
	for i, q := range gateway.queries {
		assert.Equal(t, logsTailInterval.Milliseconds(), q.GetEndAt()-q.GetStartAt(), "第 %d 次查询的窗口", i)
		assert.Empty(t, q.GetCursor())
		if i > 0 {
			assert.Equal(t, gateway.queries[i-1].GetEndAt(), q.GetStartAt(), "接着上一轮的终点取，不重不漏")
		}
	}

	// 有新行时照常输出，之后的起点推到那一轮的终点。
	gateway.queries = nil
	ms := now.Add(time.Second).UnixMilli()
	gateway.rows = append(gateway.rows, logsFakeRow{row: &logcenterpb.LogRow{LoggedAt: ms, Seq: 1, Cursor: logsCursor(ms, 1)}, arrive: now.Add(time.Second)})
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	stop := now.Add(20 * time.Second)
	clock.wait = func(ctx context.Context, d time.Duration) error {
		if !now.Before(stop) {
			cancel2()
			return ctx.Err()
		}
		now = now.Add(d)
		return nil
	}
	var out bytes.Buffer
	require.NoError(t, runLogsTail(ctx2, &out, &bytes.Buffer{}, logsTailFlags{Since: time.Hour}, clock))
	assert.Equal(t, 1, strings.Count(out.String(), logsCursor(ms, 1)), "新行只输出一次")
	last := gateway.queries[len(gateway.queries)-1]
	assert.Equal(t, logsTailInterval.Milliseconds(), last.GetEndAt()-last.GetStartAt())
}

// tail 的每一次请求都带着 LogsQL。
func TestLogsTailSendsLogsQLEveryRound(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	now := start
	gateway := &logsFakeGateway{now: func() time.Time { return now }}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := logsClock{now: func() time.Time { return now }, wait: func(ctx context.Context, d time.Duration) error {
		if now.Sub(start) >= 10*time.Second {
			cancel()
			return ctx.Err()
		}
		now = now.Add(d)
		return nil
	}}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })
	flags := logsTailFlags{Since: time.Hour, Limit: 5, logsFilterFlags: logsFilterFlags{LogsQL: `trace_id:="bf|t|ds|5m|BTC|1"`}}
	require.NoError(t, runLogsTail(ctx, &bytes.Buffer{}, &bytes.Buffer{}, flags, clock))
	require.Greater(t, len(gateway.queries), 2)
	for _, q := range gateway.queries {
		assert.Equal(t, `trace_id:="bf|t|ds|5m|BTC|1"`, q.GetLogsql())
		assert.Nil(t, q.GetFilter())
	}
}
