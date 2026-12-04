package jetstream

import (
	"context"
	"regexp"
	"testing"

	"github.com/mooyang-code/moox/packages/tracecontext"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/plugin"
)

// observerWriter 把 zap 观察器的 core 交给 tRPC 的默认 logger，测试里检查日志字段。
type observerWriter struct{ core zapcore.Core }

func (observerWriter) Type() string { return "log" }

func (w observerWriter) Setup(_ string, decoder plugin.Decoder) error {
	output := decoder.(*log.Decoder)
	output.Core, output.ZapLevel = w.core, zap.NewAtomicLevelAt(zapcore.DebugLevel)
	return nil
}

func observeLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	log.RegisterWriter("jetstream_observer", observerWriter{core: core})
	previous := log.GetDefaultLogger()
	log.SetLogger(log.NewZapLog(log.Config{{Writer: "jetstream_observer"}}))
	t.Cleanup(func() { log.SetLogger(previous) })
	return logs
}

// 每条消息在自己的追踪号下处理：号取消息头（没有就生成），日志另带 event_id；
// 处理函数与 ActionReporter 拿到同一个号，批内被连带退回、没进处理函数的消息也用它自己的号上报。
func TestRunnerHandlesEachDeliveryUnderItsTraceID(t *testing.T) {
	logs := observeLogs(t)
	var actions []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	traced, untraced, pending := runnerDelivery(&actions, nil), runnerDelivery(&actions, nil), runnerDelivery(&actions, nil)
	traced.TraceID, traced.RawMessageID = "trace-1", "evt-1"
	untraced.RawMessageID = "evt-2"
	pending.TraceID, pending.RawMessageID = "trace-3", "evt-3"
	handled, reported := map[string]string{}, map[string]string{}
	handler := DeliveryHandlerFunc(func(ctx context.Context, delivery *Delivery) HandlerResult {
		handled[delivery.RawMessageID] = tracecontext.FromContext(ctx)
		log.InfoContextf(ctx, "处理")
		if delivery == untraced {
			return HandlerResult{Decision: RETRY}
		}
		return HandlerResult{Decision: ACK}
	})
	reporter := actionReporterFunc(func(ctx context.Context, delivery *Delivery, _ HandlerResult, _ error) {
		reported[delivery.RawMessageID] = tracecontext.FromContext(ctx)
		if len(reported) == 3 {
			cancel()
		}
	})
	consumer := &runnerFakeConsumer{batches: [][]*Delivery{{traced, untraced, pending}}}
	if err := NewRunner(consumer, handler, RunnerConfig{ActionReporter: reporter}).Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	if handled["evt-1"] != "trace-1" || reported["evt-1"] != "trace-1" {
		t.Fatalf("带号的消息：处理 %q、上报 %q", handled["evt-1"], reported["evt-1"])
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(handled["evt-2"]) || reported["evt-2"] != handled["evt-2"] {
		t.Fatalf("没带号的消息应生成新号且处理与上报一致：%q %q", handled["evt-2"], reported["evt-2"])
	}
	if _, ok := handled["evt-3"]; ok || reported["evt-3"] != "trace-3" {
		t.Fatalf("连带退回的消息应只上报、用自己的号：%v %q", handled, reported["evt-3"])
	}
	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("日志条数 = %d，要 2", len(entries))
	}
	for i, want := range []struct{ trace, event string }{{"trace-1", "evt-1"}, {handled["evt-2"], "evt-2"}} {
		fields := entries[i].ContextMap()
		if fields[tracecontext.Field] != want.trace || fields["event_id"] != want.event {
			t.Fatalf("第 %d 条日志字段 = %v，要 trace_id=%s event_id=%s", i, fields, want.trace, want.event)
		}
	}
}
