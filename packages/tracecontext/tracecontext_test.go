package tracecontext

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/filter"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/plugin"
)

var newID = regexp.MustCompile(`^[0-9a-f]{16}$`)

// observerWriter 是测试用的日志输出：把 zap 观察器的 core 交给 tRPC 的默认 logger。
type observerWriter struct{ core zapcore.Core }

func (observerWriter) Type() string { return "log" }

func (w observerWriter) Setup(_ string, decoder plugin.Decoder) error {
	output := decoder.(*log.Decoder)
	output.Core, output.ZapLevel = w.core, zap.NewAtomicLevelAt(zapcore.DebugLevel)
	return nil
}

// observe 把默认 logger 换成观察器，测试结束时换回来。
func observe(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	log.RegisterWriter("tracecontext_observer", observerWriter{core: core})
	previous := log.GetDefaultLogger()
	log.SetLogger(log.NewZapLog(log.Config{{Writer: "tracecontext_observer"}}))
	t.Cleanup(func() { log.SetLogger(previous) })
	return logs
}

// fieldValues 返回一条日志里某个键的全部取值（同名字段出现几次就有几个）。
func fieldValues(entry observer.LoggedEntry, key string) []string {
	var values []string
	for _, field := range entry.Context {
		if field.Key == key {
			values = append(values, field.String)
		}
	}
	return values
}

func requestContext(t *testing.T, metadata codec.MetaData) context.Context {
	t.Helper()
	ctx, msg := codec.WithNewMessage(context.Background())
	msg.WithServerMetaData(metadata)
	return ctx
}

// runFilter 让请求经过过滤器，返回交给处理函数的上下文。
func runFilter(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	var got context.Context
	if _, err := serverFilter(ctx, nil, func(ctx context.Context, _ interface{}) (interface{}, error) {
		got = ctx
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestNewAndValid(t *testing.T) {
	first, second := New(), New()
	if !newID.MatchString(first) || first == second {
		t.Fatalf("新号应是不同的 16 位十六进制：%q %q", first, second)
	}
	for _, id := range []string{first, "1f0c8d6e-3b1a-4c55-9d1e-0123456789ab", "bf|job-1|ds-1|1m|BTC-USDT|1733270400", strings.Repeat("x", MaxLength)} {
		if !Valid(id) {
			t.Errorf("%q 应合格", id)
		}
	}
	for _, id := range []string{"", strings.Repeat("x", MaxLength+1), "a b", " a", "a\t", "追踪号", "a\x7f"} {
		if Valid(id) {
			t.Errorf("%q 不应合格", id)
		}
	}
}

func TestFilterRegistered(t *testing.T) {
	if filter.GetServer(FilterName) == nil {
		t.Fatalf("过滤器 %s 没有注册", FilterName)
	}
}

// 在已带号的上下文（Start 建的，或经过滤器的请求）上再调 Start，输出只有一个 trace_id 字段，就是新的号。
func TestStartOnTracedContextLogsOneTraceID(t *testing.T) {
	logs := observe(t)
	first := Start(context.Background(), "first")
	second := Start(first, "second", "event_id", "event-1")
	log.InfoContextf(second, "处理")
	request := runFilter(t, requestContext(t, codec.MetaData{Header: []byte("from-request")}))
	log.InfoContextf(Start(request, ""), "请求里另起一轮")

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("日志条数 = %d，要 2", len(entries))
	}
	if got := fieldValues(entries[0], Field); len(got) != 1 || got[0] != "second" {
		t.Fatalf("trace_id 字段 = %v，要只有一个 second", got)
	}
	if got := fieldValues(entries[0], "event_id"); len(got) != 1 || got[0] != "event-1" {
		t.Fatalf("event_id 字段 = %v", got)
	}
	if got := fieldValues(entries[1], Field); len(got) != 1 || !newID.MatchString(got[0]) {
		t.Fatalf("trace_id 字段 = %v，要只有一个新号", got)
	}
	if FromContext(second) != "second" || FromContext(first) != "first" {
		t.Fatalf("FromContext = %q / %q", FromContext(second), FromContext(first))
	}
	// 调用位置指向写日志的这一行，不是 trpc-go 的 log.go。
	if !strings.Contains(entries[0].Caller.File, "tracecontext_test.go") {
		t.Fatalf("调用位置 = %s", entries[0].Caller.File)
	}
}

// Start 得到的上下文不带 base 消息里的元数据与 logger，取消与上下文值照常传过来。
func TestStartDropsBaseMessageAndKeepsCancellation(t *testing.T) {
	type valueKey struct{}
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), valueKey{}, "kept"))
	base, msg := codec.WithNewMessage(parent)
	msg.WithServerMetaData(codec.MetaData{Header: []byte("old-trace")})
	msg.WithClientMetaData(codec.MetaData{Header: []byte("old-trace")})
	base = log.WithContextFields(base, Field, "old-trace")

	ctx := Start(base, "")
	got := FromContext(ctx)
	if !newID.MatchString(got) {
		t.Fatalf("没给号时应生成新号，得到 %q", got)
	}
	next := codec.Message(ctx)
	if len(next.ServerMetaData()) != 0 || len(next.ClientMetaData()) != 0 {
		t.Fatalf("新消息不应带 base 的元数据：%v %v", next.ServerMetaData(), next.ClientMetaData())
	}
	if next.Logger() == msg.Logger() {
		t.Fatal("新消息不应沿用 base 的 logger")
	}
	if ctx.Value(valueKey{}) != "kept" {
		t.Fatal("base 的上下文值丢了")
	}
	cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("base 取消后新上下文没有取消")
	}
}

// 键或值为空的字段、与 trace_id 同名的字段不加。
func TestStartSkipsEmptyAndReservedFields(t *testing.T) {
	logs := observe(t)
	log.InfoContextf(Start(context.Background(), "kept", "event_id", "", "", "x", Field, "other", "result_id", "r-1"), "处理")
	entry := logs.All()[0]
	if got := fieldValues(entry, Field); len(got) != 1 || got[0] != "kept" {
		t.Fatalf("trace_id 字段 = %v", got)
	}
	if len(entry.Context) != 2 || len(fieldValues(entry, "result_id")) != 1 {
		t.Fatalf("字段 = %v，要只有 trace_id 与 result_id", entry.Context)
	}
}

func TestStartReplacesInvalidID(t *testing.T) {
	if got := FromContext(Start(context.Background(), "a b")); !newID.MatchString(got) {
		t.Fatalf("不合格的号应换成新号，得到 %q", got)
	}
	if FromContext(context.Background()) != "" {
		t.Fatal("没有号的上下文应返回空")
	}
}

// 过滤器：上下文里已有号就沿用、什么都不加；元数据的键名不区分大小写；不合格或没有就生成。
func TestFilter(t *testing.T) {
	logs := observe(t)

	traced := Start(context.Background(), "kept")
	got := runFilter(t, traced)
	if FromContext(got) != "kept" || codec.Message(got).Logger() != codec.Message(traced).Logger() {
		t.Fatal("上下文已有号时应原样沿用，不再加字段")
	}

	for _, key := range []string{"X-Trace-Id", "x-trace-id", "X-TRACE-ID"} {
		got := runFilter(t, requestContext(t, codec.MetaData{key: []byte("bf|job|ds|1m|BTC|1")}))
		if FromContext(got) != "bf|job|ds|1m|BTC|1" {
			t.Fatalf("键 %s：号 = %q", key, FromContext(got))
		}
		log.InfoContextf(got, "请求")
	}
	for _, entry := range logs.All() {
		if values := fieldValues(entry, Field); len(values) != 1 || values[0] != "bf|job|ds|1m|BTC|1" {
			t.Fatalf("日志的 trace_id 字段 = %v", values)
		}
	}

	for _, metadata := range []codec.MetaData{{Header: []byte("bad id")}, {Header: []byte(strings.Repeat("x", MaxLength+1))}, nil} {
		got := runFilter(t, requestContext(t, metadata))
		if !newID.MatchString(FromContext(got)) {
			t.Fatalf("元数据 %v：应生成新号，得到 %q", metadata, FromContext(got))
		}
	}
}
