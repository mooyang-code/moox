package events

import (
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"google.golang.org/protobuf/proto"
)

type EventMessage = eventpb.EventMessage

type PublishOptions struct {
	EventID    string
	OccurredAt time.Time
	SpaceID    string
	SubjectID  string
	// TraceID 写进信封的 trace_id，不合格的号直接丢掉（不报错）。Publish 在它为空时取 tracecontext.FromContext(ctx)；
	// 先存后发的 outbox 用 MarshalMessage，由调用方填这次请求、这一轮的号。
	TraceID string
}

type EncodedEvent struct {
	Message *eventpb.EventMessage
	Subject string
	Payload []byte
}

// MarshalMessage 生成 outbox 保存的确定性 EventMessage 字节。
// Relay 必须直接发布这些字节，不能根据 topic 字符串或 JSON payload 重建事件。
func (r *Registry) MarshalMessage(event Event, payload proto.Message, opts PublishOptions) ([]byte, error) {
	encoded, err := r.Encode(event, payload, opts)
	if err != nil {
		return nil, err
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(encoded.Message)
}

func (r *Registry) UnmarshalMessage(raw []byte) (*eventpb.EventMessage, error) {
	message := new(eventpb.EventMessage)
	if err := proto.Unmarshal(raw, message); err != nil {
		return nil, fmt.Errorf("decode event message: %w", err)
	}
	if _, err := r.ValidateMessage(message); err != nil {
		return nil, err
	}
	return message, nil
}

// ValidateMessage 不依赖 NATS 传输元数据，校验完整业务信封及其强类型 payload。
func (r *Registry) ValidateMessage(message *eventpb.EventMessage) (Event, error) {
	if r == nil {
		return Event{}, fmt.Errorf("event registry is nil")
	}
	if message == nil {
		return Event{}, fmt.Errorf("event message is nil")
	}
	if strings.TrimSpace(message.GetEventId()) == "" {
		return Event{}, fmt.Errorf("event_id is required")
	}
	if strings.TrimSpace(message.GetEventName()) == "" || message.GetEventVersion() == 0 {
		return Event{}, fmt.Errorf("event name and positive version are required")
	}
	if strings.TrimSpace(message.GetSpaceId()) == "" {
		return Event{}, fmt.Errorf("space_id is required")
	}
	if strings.TrimSpace(message.GetSubjectId()) == "" {
		return Event{}, fmt.Errorf("subject_id is required")
	}
	if message.GetOccurredAt() <= 0 {
		return Event{}, fmt.Errorf("事件信封的 occurred_at 必须是正的 Unix 毫秒")
	}
	if len(message.GetPayload()) == 0 {
		return Event{}, fmt.Errorf("payload is required")
	}
	event, ok := r.Lookup(message.GetEventName(), message.GetEventVersion())
	if !ok {
		return Event{}, fmt.Errorf("event %s is not registered", eventKeyParts(message.GetEventName(), message.GetEventVersion()))
	}
	payload := event.NewPayload()
	if err := proto.Unmarshal(message.GetPayload(), payload); err != nil {
		return Event{}, fmt.Errorf("decode %s payload: %w", event.Name(), err)
	}
	if err := event.Validate(message, payload); err != nil {
		return Event{}, fmt.Errorf("validate %s payload: %w", event.Name(), err)
	}
	return event, nil
}

// SubjectForMessage 只根据受治理的业务信封生成 NATS subject。
func (r *Registry) SubjectForMessage(message *eventpb.EventMessage) (string, error) {
	event, err := r.ValidateMessage(message)
	if err != nil {
		return "", err
	}
	return r.RenderSubject(event, message.GetSpaceId(), message.GetSubjectId())
}

func (r *Registry) Encode(event Event, payload proto.Message, opts PublishOptions) (EncodedEvent, error) {
	registered, ok := r.Lookup(event.Name(), event.Version())
	if !ok {
		return EncodedEvent{}, fmt.Errorf("event %s is not registered", eventKey(event))
	}
	if payload == nil || payload.ProtoReflect().Descriptor().FullName() != registered.PayloadFullName() {
		return EncodedEvent{}, fmt.Errorf("event %s payload type = %T, want %s", eventKey(event), payload, registered.PayloadFullName())
	}
	if strings.TrimSpace(opts.EventID) == "" {
		return EncodedEvent{}, fmt.Errorf("event_id is required")
	}
	if opts.OccurredAt.IsZero() || opts.OccurredAt.UnixMilli() <= 0 {
		return EncodedEvent{}, fmt.Errorf("事件的 occurred_at 必须晚于 Unix 纪元")
	}
	if strings.TrimSpace(opts.SpaceID) == "" {
		return EncodedEvent{}, fmt.Errorf("space_id is required")
	}
	if strings.TrimSpace(opts.SubjectID) == "" {
		return EncodedEvent{}, fmt.Errorf("subject_id is required")
	}
	natsSubject, err := r.RenderSubject(event, opts.SpaceID, opts.SubjectID)
	if err != nil {
		return EncodedEvent{}, err
	}
	message := &eventpb.EventMessage{
		EventId:      opts.EventID,
		EventName:    registered.Name(),
		EventVersion: registered.Version(),
		SpaceId:      opts.SpaceID,
		SubjectId:    opts.SubjectID,
		OccurredAt:   opts.OccurredAt.UnixMilli(),
	}
	if tracecontext.Valid(opts.TraceID) {
		message.TraceId = opts.TraceID
	}
	if err := registered.Validate(message, payload); err != nil {
		return EncodedEvent{}, fmt.Errorf("validate %s payload: %w", eventKey(event), err)
	}
	rawPayload, err := (proto.MarshalOptions{Deterministic: true}).Marshal(payload)
	if err != nil {
		return EncodedEvent{}, fmt.Errorf("marshal %s payload: %w", eventKey(event), err)
	}
	message.Payload = rawPayload
	return EncodedEvent{Message: message, Subject: natsSubject, Payload: rawPayload}, nil
}
