package outbox

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	strategystore "github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
)

type runtimeTestStore struct {
	mu        sync.Mutex
	row       strategystore.Result
	published bool
}

func (s *runtimeTestStore) ListPendingResults(_ context.Context, limit int) ([]strategystore.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.published || s.row.ResultID == "" || limit <= 0 || s.row.PublishStatus != strategystore.PublishPending {
		return nil, nil
	}
	return []strategystore.Result{s.row}, nil
}
func (s *runtimeTestStore) PreparePendingResult(_ context.Context, resultID string, _ time.Time) (strategystore.Result, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.ResultID != resultID || s.row.PublishStatus != strategystore.PublishPending {
		return strategystore.Result{}, false, nil
	}
	return s.row, true, nil
}
func (s *runtimeTestStore) TransitionPublishStatus(_ context.Context, resultID string, from, to strategystore.PublishStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.ResultID == resultID && s.row.PublishStatus == from {
		s.row.PublishStatus = to
		s.published = to == strategystore.PublishSent
	}
	return nil
}
func (s *runtimeTestStore) PendingOutboxStats(context.Context) (strategystore.OutboxStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.published || s.row.ResultID == "" {
		return strategystore.OutboxStats{}, nil
	}
	return strategystore.OutboxStats{PendingCount: 1, OldestPending: s.row.CreatedAt}, nil
}
func (s *runtimeTestStore) isPublished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.published
}

type runtimeTestClient struct {
	ready atomic.Bool
	ids   chan string
}

func newRuntimeTestClient() *runtimeTestClient {
	client := &runtimeTestClient{ids: make(chan string, 4)}
	client.ready.Store(true)
	return client
}
func (c *runtimeTestClient) Ready() bool                    { return c.ready.Load() }
func (c *runtimeTestClient) Close() error                   { c.ready.Store(false); return nil }
func (c *runtimeTestClient) EventPublisher() EventPublisher { return runtimeEventPublisher{client: c} }

type runtimeEventPublisher struct {
	client *runtimeTestClient
}

func strategyEventData(id string) ([]byte, error) {
	registry, err := events.DefaultRegistry()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	bar := now.UnixMilli()
	validUntil := now.Add(time.Hour).UnixMilli()
	return registry.MarshalMessage(events.LogicalAccountTargetWeightRequested, &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: id, InstanceId: "runner-1", StrategyId: "strategy-1", SessionId: "session-1", SessionStartedAt: 1_000, LogicalAccountId: "logical-1", BarEndTime: bar, ValidUntil: validUntil,
		Targets: []*eventpb.InstrumentWeightTarget{{
			InstrumentId: "BTC-USDT", MarketType: "spot", TargetWeight: "1",
		}},
	}, events.PublishOptions{EventID: id, OccurredAt: time.Now().UTC(), SpaceID: "space", SubjectID: "logical-1"})
}

func (p runtimeEventPublisher) PublishMessage(_ context.Context, message *eventpb.EventMessage) (*jetstream.PublishAck, error) {
	if p.client == nil || !p.client.ready.Load() {
		return nil, errors.New("disconnected")
	}
	p.client.ids <- message.GetEventId()
	return &jetstream.PublishAck{}, nil
}

// 有新结果时 Wake 立即投递，不等轮询间隔。
func TestRuntimeWakePublishesImmediately(t *testing.T) {
	store := &runtimeTestStore{}
	client := newRuntimeTestClient()
	runtime, err := NewRuntime(RuntimeConfig{
		Store: store, InstanceID: "strategy-test", RelayInterval: time.Hour, ReconnectInterval: time.Millisecond, BatchSize: 10,
		Probe:     func(context.Context, JetStreamClient) error { return nil },
		Connector: func(context.Context) (JetStreamClient, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	eventually(t, time.Second, runtime.Connected)
	data, err := strategyEventData("run-1")
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.row = strategystore.Result{ResultID: "run-1", EventData: data, PublishStatus: strategystore.PublishPending, CreatedAt: time.Now()}
	store.mu.Unlock()
	runtime.Wake()
	eventually(t, time.Second, store.isPublished)
}

func TestRuntimeReconnectsAndCatchesUpPendingOutbox(t *testing.T) {
	data, err := strategyEventData("run-1")
	if err != nil {
		t.Fatal(err)
	}
	store := &runtimeTestStore{row: strategystore.Result{ResultID: "run-1", EventData: data, PublishStatus: strategystore.PublishPending, CreatedAt: time.Now().Add(-time.Minute)}}
	client := newRuntimeTestClient()
	var attempts atomic.Int32
	runtime, err := NewRuntime(RuntimeConfig{
		Store: store, InstanceID: "strategy-test", RelayInterval: 5 * time.Millisecond,
		ReconnectInterval: 5 * time.Millisecond, BatchSize: 10,
		Probe: func(context.Context, JetStreamClient) error { return nil },
		Connector: func(context.Context) (JetStreamClient, error) {
			if attempts.Add(1) < 3 {
				return nil, errors.New("broker unavailable")
			}
			return client, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	eventually(t, time.Second, func() bool { return runtime.Connected() && store.isPublished() })
	select {
	case id := <-client.ids:
		if id != "run-1" {
			t.Fatalf("消息 ID 不符：%q", id)
		}
	default:
		t.Fatal("待投递的结果没有发布")
	}
}

func TestRuntimeDetectsBrokerLossAndReconnects(t *testing.T) {
	store := &runtimeTestStore{}
	first := newRuntimeTestClient()
	second := newRuntimeTestClient()
	var attempts atomic.Int32
	runtime, err := NewRuntime(RuntimeConfig{
		Store: store, RelayInterval: 5 * time.Millisecond, ReconnectInterval: 5 * time.Millisecond, BatchSize: 1,
		Probe: func(context.Context, JetStreamClient) error { return nil },
		Connector: func(context.Context) (JetStreamClient, error) {
			if attempts.Add(1) == 1 {
				return first, nil
			}
			return second, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, runtime.Connected)
	first.ready.Store(false)
	eventually(t, time.Second, func() bool { return attempts.Load() >= 2 && runtime.Connected() })
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if second.Ready() {
		t.Fatal("运行时关闭后客户端仍保持连接")
	}
}

func TestRuntimeCloseBeforeStartRejectsLateStart(t *testing.T) {
	runtime, err := NewRuntime(RuntimeConfig{
		Store: &runtimeTestStore{}, RelayInterval: time.Millisecond, ReconnectInterval: time.Millisecond, BatchSize: 1,
		Connector: func(context.Context) (JetStreamClient, error) { return newRuntimeTestClient(), nil },
		Probe:     func(context.Context, JetStreamClient) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err == nil {
		t.Fatal("已关闭的运行时不应重新启动")
	}
}

func TestRuntimeDoesNotReportConnectedUntilPublishProbeSucceeds(t *testing.T) {
	probeAllowed := atomic.Bool{}
	runtime, err := NewRuntime(RuntimeConfig{
		Store: &runtimeTestStore{}, RelayInterval: time.Millisecond, ReconnectInterval: time.Millisecond, BatchSize: 1,
		Connector: func(context.Context) (JetStreamClient, error) { return newRuntimeTestClient(), nil },
		Probe: func(context.Context, JetStreamClient) error {
			if !probeAllowed.Load() {
				return errors.New("stream or ACL unavailable")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	time.Sleep(10 * time.Millisecond)
	if runtime.Connected() {
		t.Fatal("发布探针完成前运行时不应报告就绪")
	}
	probeAllowed.Store(true)
	eventually(t, time.Second, runtime.Connected)
}

func eventually(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("条件未满足")
}
