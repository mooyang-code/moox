package outbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-go/log"

	strategystore "github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
)

// traceSteps 按顺序记下连接、探测、发布各步与当时上下文里的链路号。
type traceSteps struct {
	mu    sync.Mutex
	steps []string
	ids   []string
}

func (s *traceSteps) record(ctx context.Context, step string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steps = append(s.steps, step)
	s.ids = append(s.ids, tracecontext.FromContext(ctx))
}

func (s *traceSteps) snapshot() ([]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.steps...), append([]string(nil), s.ids...)
}

type traceClient struct{ steps *traceSteps }

func (c traceClient) Ready() bool                    { return true }
func (c traceClient) Close() error                   { return nil }
func (c traceClient) EventPublisher() EventPublisher { return c }
func (c traceClient) PublishMessage(ctx context.Context, _ *eventpb.EventMessage) (*jetstream.PublishAck, error) {
	c.steps.record(ctx, "publish")
	return &jetstream.PublishAck{}, nil
}

// 出站运行时每一轮一个链路号：同一轮的连接、探测、发布与日志同号，相邻两轮不同。
func TestRuntimeStartsTracePerRound(t *testing.T) {
	logs := tracetest.Observe(t)
	data, err := strategyEventData("run-1")
	if err != nil {
		t.Fatal(err)
	}
	store := &runtimeTestStore{row: strategystore.Result{ResultID: "run-1", EventData: data, PublishStatus: strategystore.PublishPending, CreatedAt: time.Now()}}
	steps := &traceSteps{}
	connects := 0
	runtime, err := NewRuntime(RuntimeConfig{
		Store: store, InstanceID: "strategy-test", RelayInterval: time.Millisecond, ReconnectInterval: time.Millisecond, BatchSize: 10,
		Probe: func(ctx context.Context, _ JetStreamClient) error { steps.record(ctx, "probe"); return nil },
		Connector: func(ctx context.Context) (JetStreamClient, error) {
			steps.record(ctx, "connect")
			if connects++; connects == 1 {
				return nil, errors.New("broker unavailable")
			}
			return traceClient{steps: steps}, nil
		},
		Logf: log.WarnContextf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	logged := func(text string) []string {
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, text) {
				return tracetest.Values(entry, tracecontext.Field)
			}
		}
		return nil
	}
	eventually(t, time.Second, func() bool { return store.isPublished() && logged("策略目标投递已恢复") != nil })
	_ = runtime.Close()

	names, ids := steps.snapshot()
	if strings.Join(names, ",") != "connect,connect,probe,publish" {
		t.Fatalf("步骤不符：%v", names)
	}
	first, second := ids[0], ids[1]
	if !tracecontext.Valid(first) || !tracecontext.Valid(second) || first == second {
		t.Fatalf("相邻两轮应各有一个不同的号：%q %q", first, second)
	}
	if ids[2] != second || ids[3] != second {
		t.Fatalf("同一轮的连接、探测、发布应同号：%v", ids)
	}
	if got := logged("策略出站连接 EventBus 失败"); len(got) != 1 || got[0] != first {
		t.Fatalf("连接失败的日志应只带第一轮的号：%v", got)
	}
	if got := logged("策略目标投递已恢复"); len(got) != 1 || got[0] != second {
		t.Fatalf("恢复的日志应只带第二轮的号：%v", got)
	}
}
