package registry

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/eventbus/internal/broker"
	"github.com/mooyang-code/moox/modules/eventbus/internal/config"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
)

func TestReconcileCreateNoOpAndUnsafeChanges(t *testing.T) {
	c := repositoryConfig(t)
	for i := range c.Streams {
		c.Streams[i].MaxBytes = 1 << 20
	}
	c.Broker.StoreDir = t.TempDir()
	c.Broker.Port = freePort(t)
	b, err := broker.New(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown(context.Background())
	nc, err := nats.Connect(b.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(js, c)
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Streams != len(c.Streams) {
		t.Fatalf("result = %#v", result)
	}
	if _, err := r.Reconcile(ctx); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if _, err := js.AddConsumer("MOOX_TRADE", &nats.ConsumerConfig{Name: "keep", Durable: "keep", FilterSubject: "moox.event.trade.synthetic.obsolete.v1.>", AckPolicy: nats.AckExplicitPolicy}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile with consumer: %v", err)
	}
	if _, err := js.ConsumerInfo("MOOX_TRADE", "keep"); err != nil {
		t.Fatalf("consumer state was not preserved: %v", err)
	}
	collector := slices.IndexFunc(c.Streams, func(stream events.StreamSpec) bool { return stream.Name == events.StreamCollector })
	if collector < 0 {
		t.Fatal("MOOX_COLLECTOR is not declared")
	}
	if _, err := js.Publish("moox.event.collector.kline.backfilled.v1.crypto.dataset_src", []byte("backfilled")); err != nil {
		t.Fatal(err)
	}
	kept := append([]string(nil), c.Streams[collector].Subjects...)
	c.Streams[collector].Subjects = []string{"moox.event.collector.other.>"}
	if _, err := r.Reconcile(ctx); err == nil {
		t.Fatal("removal of a subject with stored messages was accepted")
	}
	// A subject without stored messages can be removed even though the stream
	// keeps messages under its other subjects.
	c.Streams[collector].Subjects = append(append([]string(nil), kept...), "moox.legacy.collector.>")
	if _, err := r.Reconcile(ctx); err != nil {
		t.Fatalf("add subject: %v", err)
	}
	c.Streams[collector].Subjects = kept
	if _, err := r.Reconcile(ctx); err != nil {
		t.Fatalf("removal of an empty subject was rejected: %v", err)
	}
	if info, err := js.StreamInfo(c.Streams[collector].Name); err != nil || len(info.Config.Subjects) != len(kept) {
		t.Fatalf("stream subjects after removal = %+v err=%v", info, err)
	}
}

func TestReconcileDoesNotCreateConsumers(t *testing.T) {
	c := repositoryConfig(t)
	for i := range c.Streams {
		c.Streams[i].MaxBytes = 1 << 20
	}
	c.Broker.StoreDir = t.TempDir()
	c.Broker.Port = freePort(t)
	b, err := broker.New(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown(context.Background())
	nc, err := nats.Connect(b.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := nc.JetStream()
	r, _ := New(js, c)
	if _, err := r.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, stream := range c.Streams {
		info, err := js.StreamInfo(stream.Name)
		if err != nil {
			t.Fatal(err)
		}
		if info.State.Consumers != 0 {
			t.Fatalf("stream %s consumers=%d", stream.Name, info.State.Consumers)
		}
	}
}

func TestSubjectPatternOverlapHonorsGreaterThanSemantics(t *testing.T) {
	if subjectPatternsOverlap("foo.>", "foo") {
		t.Fatal("foo.> must not match bare foo")
	}
	if !subjectPatternsOverlap("foo.>", "foo.bar") {
		t.Fatal("foo.> should overlap foo.bar")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func TestEnabledTopics(t *testing.T) {
	assert.Greater(t, enabledTopics(), 0)
}

func TestSubjectRemoved(t *testing.T) {
	assert.Equal(t, []string{"b"}, removedSubjects([]string{"a", "b"}, []string{"a"}))
	assert.Empty(t, removedSubjects([]string{"a"}, []string{"a", "b"}))
}

func TestSameStrings(t *testing.T) {
	assert.True(t, sameStrings([]string{"a", "b"}, []string{"a", "b"}))
	assert.False(t, sameStrings([]string{"a"}, []string{"b"}))
}

func TestSubjectPatternsOverlapVariants(t *testing.T) {
	assert.True(t, subjectPatternsOverlap("a.>", "a.b.c"))
	assert.False(t, subjectPatternsOverlap("a.b", "a.c"))
}

func repositoryConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("../../config/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
