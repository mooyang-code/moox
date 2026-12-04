package events

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/tracecontext"
)

// 信封的 trace_id：合格的号原样写进去并随 MarshalMessage 的字节保存，不合格的丢掉。
func TestEncodeCarriesTraceID(t *testing.T) {
	registry, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	opts := PublishOptions{EventID: "evt-1", OccurredAt: time.Unix(1_700_000_000, 0), SpaceID: "space", SubjectID: "dataset", TraceID: "bf|job|ds|1m|BTC|1"}
	raw, err := registry.MarshalMessage(DatasetPeriodCompleted, periodPayload(1), opts)
	if err != nil {
		t.Fatal(err)
	}
	message, err := registry.UnmarshalMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if message.GetTraceId() != opts.TraceID {
		t.Fatalf("trace_id = %q", message.GetTraceId())
	}
	for _, bad := range []string{"", "a b", "追踪号"} {
		opts.TraceID = bad
		if got := mustEncode(t, registry, periodPayload(1), opts).GetTraceId(); got != "" {
			t.Fatalf("不合格的号 %q 应丢掉，得到 %q", bad, got)
		}
	}
}

// Publish 没填 TraceID 时取上下文里的号，显式填的优先；信封与消息头是同一个号。
// PublishMessage 的消息头取信封里存的号，不取 relay 这一轮上下文里的号。
func TestPublisherWritesTraceHeader(t *testing.T) {
	registry, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	client := &captureClient{}
	publisher, err := NewPublisher(client, registry)
	if err != nil {
		t.Fatal(err)
	}
	opts := PublishOptions{EventID: "evt-1", OccurredAt: time.Unix(1_700_000_000, 0), SpaceID: "space", SubjectID: "dataset"}
	ctx := tracecontext.Start(context.Background(), "request-1")
	for _, tc := range []struct{ explicit, want string }{{"", "request-1"}, {"explicit-1", "explicit-1"}} {
		opts.TraceID = tc.explicit
		if _, err := publisher.Publish(ctx, DatasetPeriodCompleted, periodPayload(1), opts); err != nil {
			t.Fatal(err)
		}
		message, _, err := DecodeRaw(registry, client.body, client.subject, "evt-1", client.contentType)
		if err != nil {
			t.Fatal(err)
		}
		if client.traceID != tc.want || message.GetTraceId() != tc.want {
			t.Fatalf("消息头 %q、信封 %q，要 %q", client.traceID, message.GetTraceId(), tc.want)
		}
	}

	opts.TraceID = "stored-1"
	stored := mustEncode(t, registry, periodPayload(1), opts)
	if _, err := publisher.PublishMessage(tracecontext.Start(context.Background(), "relay-round"), stored); err != nil {
		t.Fatal(err)
	}
	if client.traceID != "stored-1" {
		t.Fatalf("PublishMessage 消息头 = %q，要信封里的 stored-1", client.traceID)
	}
}
