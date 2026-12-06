package events

import (
	"context"
	"fmt"

	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"google.golang.org/protobuf/proto"
)

const ContentType = "application/vnd.moox.event+protobuf"

// RawPublisher 是事件发布用的传输层：PublishRaw(ctx, subject, messageID, traceID, payload, contentType)，
// traceID 是信封里的链路号，写进消息头 X-Trace-Id。
type RawPublisher interface {
	PublishRaw(ctx context.Context, subject, messageID, traceID string, payload []byte, contentType string) (*jetstream.PublishAck, error)
}

type Publisher struct {
	client   RawPublisher
	registry *Registry
}

// Close releases the underlying transport when it owns a closeable client.
// Publishers backed by test or embedded transports that do not expose Close
// remain valid no-ops.
func (p *Publisher) Close() error {
	if p == nil || p.client == nil {
		return nil
	}
	closer, ok := p.client.(interface{ Close() error })
	if !ok {
		return nil
	}
	return closer.Close()
}

func NewPublisher(client RawPublisher, registry *Registry) (*Publisher, error) {
	if client == nil {
		return nil, fmt.Errorf("event publisher client is nil")
	}
	if err := registry.Validate(); err != nil {
		return nil, err
	}
	return &Publisher{client: client, registry: registry}, nil
}

func (p *Publisher) Publish(ctx context.Context, event Event, payload proto.Message, opts PublishOptions) (*jetstream.PublishAck, error) {
	if p == nil || p.client == nil || p.registry == nil {
		return nil, fmt.Errorf("event publisher is not initialized")
	}
	if opts.TraceID == "" {
		opts.TraceID = tracecontext.FromContext(ctx)
	}
	encoded, err := p.registry.Encode(event, payload, opts)
	if err != nil {
		return nil, err
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(encoded.Message)
	if err != nil {
		return nil, fmt.Errorf("marshal event message: %w", err)
	}
	body, contentType := p.pack(body)
	return p.client.PublishRaw(ctx, encoded.Subject, opts.EventID, encoded.Message.GetTraceId(), body, contentType)
}

// PublishMessage publishes an already encoded EventMessage. Outbox relays use
// this path so the exact bytes committed with local state are sent to NATS.
// 消息头 X-Trace-Id 取信封里的 trace_id（存进 outbox 时那次请求的号），不用 relay 这一轮的号。
func (p *Publisher) PublishMessage(ctx context.Context, message *eventpb.EventMessage) (*jetstream.PublishAck, error) {
	if p == nil || p.client == nil || p.registry == nil {
		return nil, fmt.Errorf("event publisher is not initialized")
	}
	subject, err := p.registry.SubjectForMessage(message)
	if err != nil {
		return nil, err
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("marshal event message: %w", err)
	}
	body, contentType := p.pack(body)
	return p.client.PublishRaw(ctx, subject, message.GetEventId(), message.GetTraceId(), body, contentType)
}
