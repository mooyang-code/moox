package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/eventbus/internal/broker"
	"github.com/mooyang-code/moox/modules/eventbus/internal/config"
	"github.com/mooyang-code/moox/modules/eventbus/internal/registry"
	eventbuspb "github.com/mooyang-code/moox/modules/eventbus/proto/eventbusgen"
	commonpb "github.com/mooyang-code/moox/packages/commonpb"
	"github.com/nats-io/nats.go"
	"trpc.group/trpc-go/trpc-go/client"
	"trpc.group/trpc-go/trpc-go/server"
	"trpc.group/trpc-go/trpc-go/transport"
)

func TestReadOnlyManagementPaginationAndStableOrdering(t *testing.T) {
	c := rpcTestConfig(t)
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
	reg, err := registry.New(js, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	svc := New(js, c, Options{Ready: func() bool { return true }, Connections: b.Connections})
	list, err := svc.ListEvents(ctx, &eventbuspb.ListEventsReq{Page: &commonpb.Page{Page: 1, Size: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if list.RetInfo.GetCode() != commonpb.ErrorCode_SUCCESS || len(list.Events) != 2 || !list.PageResult.GetHasMore() {
		t.Fatalf("unexpected list response: %#v", list)
	}
	if list.Events[0].GetSubjectPattern() >= list.Events[1].GetSubjectPattern() {
		t.Fatalf("events not sorted: %q, %q", list.Events[0].GetSubjectPattern(), list.Events[1].GetSubjectPattern())
	}
	for _, event := range list.GetEvents() {
		if event.GetOwner() == "" {
			t.Fatalf("event %q is missing owner", event.GetEventName())
		}
	}
	streams, err := svc.ListStreams(ctx, &eventbuspb.ListStreamsReq{})
	if err != nil || len(streams.Streams) != len(c.Streams) {
		t.Fatalf("streams response: %v %#v", err, streams)
	}
	if _, err := svc.GetConsumer(ctx, &eventbuspb.GetConsumerReq{Stream: "MOOX_STORAGE", Name: "missing"}); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.GetConsumer(ctx, &eventbuspb.GetConsumerReq{Stream: "MOOX_STORAGE", Name: "missing"})
	if got.RetInfo.GetCode() != commonpb.ErrorCode_NOT_FOUND {
		t.Fatalf("missing consumer code: %#v", got.RetInfo)
	}
}

func TestGetOverviewAndListConsumers(t *testing.T) {
	c := rpcTestConfig(t)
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
	reg, err := registry.New(js, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	svc := nativeManagement(t, New(js, c, Options{Ready: func() bool { return true }, Connections: b.Connections}))
	overview, err := svc.GetOverview(ctx, &eventbuspb.GetOverviewReq{})
	if err != nil || overview.RetInfo.GetCode() != commonpb.ErrorCode_SUCCESS || overview.Overview.GetStreams() == 0 {
		t.Fatalf("overview=%#v err=%v", overview, err)
	}
	consumers, err := svc.ListConsumers(ctx, &eventbuspb.ListConsumersReq{})
	if err != nil || consumers.RetInfo.GetCode() != commonpb.ErrorCode_SUCCESS {
		t.Fatalf("consumers=%#v err=%v", consumers, err)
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

func rpcTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("../../config/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func nativeManagement(t *testing.T, service *Service) eventbuspb.EventBusMgrClientProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc := server.New(server.WithListener(listener), server.WithAddress(listener.Addr().String()), server.WithNetwork("tcp"), server.WithProtocol("trpc"), server.WithTransport(transport.NewServerTransport()))
	eventbuspb.RegisterEventBusMgrService(svc, service)
	done := make(chan error, 1)
	go func() { done <- svc.Serve() }()
	t.Cleanup(func() {
		_ = svc.Close(nil)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("EventBus native listener did not stop")
		}
	})
	return eventbuspb.NewEventBusMgrClientProxy(client.WithTarget("ip://"+listener.Addr().String()), client.WithProtocol("trpc"), client.WithNetwork("tcp"), client.WithTimeout(3*time.Second), client.WithTransport(transport.NewClientTransport()), client.WithDisableConnectionPool())
}

func TestSanitizePreservesSlashAndRedactsSecrets(t *testing.T) {
	if got := sanitize(errors.New("stream/consumer not found")); got != "stream/consumer not found" {
		t.Fatalf("sanitize erased slash error: %q", got)
	}
	// 普通含 "not found" 文案的错误不能被误判为 NOT_FOUND，仅 nats.ErrStreamNotFound / ErrConsumerNotFound 映射为 NOT_FOUND。
	ret := retErr(errors.New("stream/consumer not found"))
	if ret.GetCode() != commonpb.ErrorCode_INNER_ERR || ret.GetMsg() != "stream/consumer not found" {
		t.Fatalf("retErr(plain string) = %+v, want INNER_ERR", ret)
	}
	for _, err := range []error{
		nats.ErrStreamNotFound,
		fmt.Errorf("stream %q: %w", "MOOX_STORAGE", nats.ErrStreamNotFound),
		nats.ErrConsumerNotFound,
		fmt.Errorf("consumer %q: %w", "c1", nats.ErrConsumerNotFound),
	} {
		if got := retErr(err); got.GetCode() != commonpb.ErrorCode_NOT_FOUND {
			t.Fatalf("retErr(%v) = %+v, want NOT_FOUND", err, got)
		}
	}
	for _, err := range []error{nats.ErrTimeout, context.DeadlineExceeded, errors.New("required field failed")} {
		if got := retErr(err); got.GetCode() != commonpb.ErrorCode_INNER_ERR {
			t.Fatalf("retErr(%v) = %+v, want INNER_ERR", err, got)
		}
	}
	for _, sensitive := range []string{
		"bad password for broker",
		"secret token invalid",
		"credential file unreadable",
		"store_dir permission denied",
	} {
		if got := sanitize(errors.New(sensitive)); got != "eventbus operation failed" {
			t.Fatalf("sanitize(%q) = %q, want redacted", sensitive, got)
		}
	}
}

type stubStateSource struct {
	streamErr   error
	consumerErr error
}

func (s stubStateSource) StreamInfo(string, ...nats.JSOpt) (*nats.StreamInfo, error) {
	return nil, s.streamErr
}

func (s stubStateSource) Consumers(string, ...nats.JSOpt) <-chan *nats.ConsumerInfo {
	ch := make(chan *nats.ConsumerInfo)
	close(ch)
	return ch
}

func (s stubStateSource) ConsumersInfo(string, ...nats.JSOpt) <-chan *nats.ConsumerInfo {
	ch := make(chan *nats.ConsumerInfo)
	close(ch)
	return ch
}

func (s stubStateSource) ConsumerInfo(string, string, ...nats.JSOpt) (*nats.ConsumerInfo, error) {
	return nil, s.consumerErr
}

func TestRPCErrorMappingAndValidationRemoval(t *testing.T) {
	// 删除 eventbusgen/validation.go 后，GetConsumerReq 不再实现 Validate() error，由处理函数返回结构化 RetInfo。
	var req any = &eventbuspb.GetConsumerReq{}
	if _, ok := req.(interface{ Validate() error }); ok {
		t.Fatal("GetConsumerReq should not implement Validate() error")
	}

	cfg := rpcTestConfig(t)
	ctx := context.Background()

	svcTimeout := New(stubStateSource{streamErr: nats.ErrTimeout, consumerErr: nats.ErrTimeout}, cfg, Options{Ready: func() bool { return true }})
	if rsp, err := svcTimeout.ListConsumers(ctx, &eventbuspb.ListConsumersReq{Stream: "MOOX_STORAGE"}); err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("ListConsumers timeout = %+v, err=%v; want INNER_ERR", rsp.GetRetInfo(), err)
	}
	if rsp, err := svcTimeout.GetConsumer(ctx, &eventbuspb.GetConsumerReq{Stream: "MOOX_STORAGE", Name: "c1"}); err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("GetConsumer timeout = %+v, err=%v; want INNER_ERR", rsp.GetRetInfo(), err)
	}
	if rsp, err := svcTimeout.ListStreams(ctx, &eventbuspb.ListStreamsReq{}); err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("ListStreams timeout = %+v, err=%v; want INNER_ERR", rsp.GetRetInfo(), err)
	}
	if rsp, err := svcTimeout.GetConsumer(ctx, &eventbuspb.GetConsumerReq{}); err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INVALID_PARAM {
		t.Fatalf("GetConsumer missing args = %+v, err=%v; want INVALID_PARAM", rsp.GetRetInfo(), err)
	}

	svcNotFound := New(stubStateSource{streamErr: nats.ErrStreamNotFound, consumerErr: nats.ErrConsumerNotFound}, cfg, Options{Ready: func() bool { return true }})
	if rsp, err := svcNotFound.ListConsumers(ctx, &eventbuspb.ListConsumersReq{Stream: "MISSING"}); err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_NOT_FOUND {
		t.Fatalf("ListConsumers not found = %+v, err=%v; want NOT_FOUND", rsp.GetRetInfo(), err)
	}
	if rsp, err := svcNotFound.GetConsumer(ctx, &eventbuspb.GetConsumerReq{Stream: "MOOX_STORAGE", Name: "missing"}); err != nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_NOT_FOUND {
		t.Fatalf("GetConsumer not found = %+v, err=%v; want NOT_FOUND", rsp.GetRetInfo(), err)
	}
}
