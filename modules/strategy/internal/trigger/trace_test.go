package trigger

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap/zaptest/observer"
	"trpc.group/trpc-go/trpc-go/log"

	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
)

// 求值日志带这条消息的链路号与 event_id；结果落库之后的日志（ok 的耗时、skipped 的跳过）另带 result_id。
func TestHandleLogsCarryTraceAndResultID(t *testing.T) {
	logs := tracetest.Observe(t)
	h := newHarness(t, rankDSL, nil)
	h.handler.Logf = log.InfoContextf
	h.frame(2, map[string]map[string]float64{"A": {"m": 1}})
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	deliver := func(n int, trace string) {
		message, payload := h.event(n, map[string]string{"f": "h1"})
		ctx := tracecontext.Start(context.Background(), trace, "event_id", message.GetEventId())
		expectAck(t, h.handler.Handle(ctx, message, payload))
	}
	deliver(2, "trace-ok")
	deliver(1, "trace-late") // 乱序：skipped(out_of_order)

	find := func(snippet string) observer.LoggedEntry {
		t.Helper()
		matched := logs.FilterMessageSnippet(snippet).All()
		if len(matched) != 1 {
			t.Fatalf("含“%s”的日志 %d 条，要 1 条：%v", snippet, len(matched), logs.All())
		}
		return matched[0]
	}
	for _, tc := range []struct{ snippet, trace, event, result string }{
		{"耗时", "trace-ok", "event-2", h.resultAt(2).ResultID},
		{"跳过", "trace-late", "event-1", h.resultAt(1).ResultID},
	} {
		entry := find(tc.snippet)
		for key, want := range map[string]string{tracecontext.Field: tc.trace, "event_id": tc.event, "result_id": tc.result} {
			if got := tracetest.Values(entry, key); len(got) != 1 || got[0] != want {
				t.Fatalf("“%s”日志的 %s = %v，要 %s", tc.snippet, key, got, want)
			}
		}
	}
	for _, entry := range logs.All() {
		if !strings.Contains(entry.Message, "耗时") && !strings.Contains(entry.Message, "跳过") && len(tracetest.Values(entry, "result_id")) > 0 {
			t.Fatalf("result_id 只加在结果落库之后的日志上：%s", entry.Message)
		}
	}
}
