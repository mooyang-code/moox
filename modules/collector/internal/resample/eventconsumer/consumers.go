// Package eventconsumer 是合成的 JetStream 传输适配层：订阅源周期完成与补采完成事件，解码、确认、重试，
// 领域判断交给 resample 包的触发器。
package eventconsumer

import (
	"context"
	"errors"
	"fmt"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/jetstream"
	nats "github.com/nats-io/nats.go"
	"trpc.group/trpc-go/trpc-go/log"
)

const defaultNakDelay = 10 * time.Second

// 补采完成事件漏掉后没有兜底能补回整段历史：重投间隔拉长、次数放宽，能扛住约 4 小时的存储或元数据故障。
const (
	backfilledNakDelay   = time.Minute
	backfilledMaxDeliver = 240
)

// PeriodTrigger 是源周期完成事件的领域处理（resample.PeriodTrigger）；返回错误表示需要重试。
type PeriodTrigger interface {
	OnPeriod(ctx context.Context, spaceID string, payload *eventpb.DatasetPeriodCompleted) error
}

// BackfillTrigger 是补采完成事件的领域处理（resample.BackfillTrigger）；返回错误表示需要重试。
type BackfillTrigger interface {
	OnBackfilled(ctx context.Context, spaceID, eventID string, payload *eventpb.CollectorKlineBackfilled) error
}

// PeriodHandler 把源周期完成事件交给触发器；解码失败直接终止，处理失败延迟重试。
type PeriodHandler struct {
	Registry *events.Registry
	Trigger  PeriodTrigger
	NakDelay time.Duration
}

// Handle 实现 jetstream.DeliveryHandler。
func (h *PeriodHandler) Handle(ctx context.Context, delivery *jetstream.Delivery) jetstream.HandlerResult {
	if delivery == nil || delivery.DecodeError != nil {
		return jetstream.HandlerResult{Decision: jetstream.TERM, Err: fmt.Errorf("resample period event is undecodable")}
	}
	message, payload, err := events.DecodeDatasetPeriodCompletedWithContentType(h.Registry, delivery.RawData, delivery.Subject, delivery.RawMessageID, delivery.ContentType)
	if err != nil || message == nil || payload == nil {
		return jetstream.HandlerResult{Decision: jetstream.TERM, Err: fmt.Errorf("reject collector period event: %v", err)}
	}
	if err := h.Trigger.OnPeriod(ctx, message.GetSpaceId(), payload); err != nil {
		return jetstream.HandlerResult{Decision: jetstream.RETRY, Delay: nakDelay(h.NakDelay), Err: err}
	}
	return jetstream.HandlerResult{Decision: jetstream.ACK}
}

// BackfilledHandler 把补采完成事件交给触发器。
type BackfilledHandler struct {
	Registry *events.Registry
	Trigger  BackfillTrigger
	NakDelay time.Duration
}

// Handle 实现 jetstream.DeliveryHandler。
func (h *BackfilledHandler) Handle(ctx context.Context, delivery *jetstream.Delivery) jetstream.HandlerResult {
	if delivery == nil || delivery.DecodeError != nil {
		return jetstream.HandlerResult{Decision: jetstream.TERM, Err: fmt.Errorf("backfilled event is undecodable")}
	}
	message, value, err := events.DecodeRaw(h.Registry, delivery.RawData, delivery.Subject, delivery.RawMessageID, delivery.ContentType)
	if err != nil || message == nil {
		return jetstream.HandlerResult{Decision: jetstream.TERM, Err: fmt.Errorf("reject backfilled event: %v", err)}
	}
	payload, ok := value.(*eventpb.CollectorKlineBackfilled)
	if !ok {
		return jetstream.HandlerResult{Decision: jetstream.TERM, Err: fmt.Errorf("unexpected backfilled event payload %T", value)}
	}
	if err := h.Trigger.OnBackfilled(ctx, message.GetSpaceId(), message.GetEventId(), payload); err != nil {
		delay := h.NakDelay
		if delay <= 0 {
			delay = backfilledNakDelay
		}
		return jetstream.HandlerResult{Decision: jetstream.RETRY, Delay: delay, Err: err}
	}
	return jetstream.HandlerResult{Decision: jetstream.ACK}
}

func nakDelay(configured time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	return defaultNakDelay
}

// ConsumersConfig 是事件消费者的参数；连接由 Collector 级的 eventbus.Hub 提供。
type ConsumersConfig struct {
	FetchMaxWait  time.Duration
	AckWait       time.Duration
	MaxAckPending int
}

// Consumers 持有跨空间的源周期完成与补采完成两个持久消费者；JetStream 连接是共享的，由 Collector 级的 Hub 管理，这里不关闭它。
type Consumers struct {
	consumers []*events.Consumer
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// Start 在已有连接上启动跨空间通配的源周期完成与补采完成两个持久消费者。
// 任一消费者创建失败就关掉已建的并返回错误：由 Hub 整体重试，连续失败后上报关注项，不留下缺了一部分消费者的状态。
func Start(ctx context.Context, client *jetstream.Client, cfg ConsumersConfig, registry *events.Registry, period *PeriodHandler, backfilled *BackfilledHandler) (*Consumers, error) {
	if client == nil {
		return nil, errors.New("resample consumers need an EventBus connection")
	}
	runCtx, cancel := context.WithCancel(ctx)
	c := &Consumers{cancel: cancel}
	ackWait, fetchWait, pending := cfg.AckWait, cfg.FetchMaxWait, cfg.MaxAckPending
	if ackWait <= 0 {
		ackWait = 2 * time.Minute
	}
	if fetchWait <= 0 {
		fetchWait = time.Second
	}
	if pending <= 0 {
		pending = 16
	}
	for _, spec := range []struct {
		consumer   events.DurableConsumer
		handler    jetstream.DeliveryHandler
		maxDeliver int
	}{
		{events.CollectorResamplePeriodConsumer, period, 10},
		{events.CollectorResampleBackfilledConsumer, backfilled, backfilledMaxDeliver},
	} {
		consumerName := spec.consumer.Name()
		consumer, err := events.NewConsumer(ctx, client, registry, events.ConsumerConfig{
			Consumer: spec.consumer, AckWait: ackWait, MaxDeliver: spec.maxDeliver, MaxAckPending: pending,
			FetchMaxWait: fetchWait, DeliverPolicy: nats.DeliverNewPolicy, DeliverDecodeErrors: true,
		})
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("start consumer %s: %w", consumerName, err)
		}
		c.consumers = append(c.consumers, consumer)
		runner := jetstream.NewRunner(consumer, spec.handler, jetstream.RunnerConfig{
			BatchSize: pending, InProgressInterval: ackWait / 4,
			ErrorReporter: jetstream.ErrorReporterFunc(func(err error) {
				log.ErrorContextf(runCtx, "[Collector] resample consumer %s error: %v", consumerName, err)
			}),
		})
		c.wg.Add(1)
		go func(name string) {
			defer c.wg.Done()
			for runCtx.Err() == nil {
				if err := runner.Run(runCtx); err != nil && runCtx.Err() == nil {
					log.ErrorContextf(runCtx, "[Collector] resample consumer %s stopped: %v", name, err)
				}
				select {
				case <-runCtx.Done():
				case <-time.After(time.Second):
				}
			}
		}(consumerName)
	}
	return c, nil
}

// Close 停止消费（共享连接由 Hub 关闭）。
func (c *Consumers) Close() error {
	if c == nil {
		return nil
	}
	var err error
	c.closeOnce.Do(func() {
		c.cancel()
		for _, consumer := range c.consumers {
			err = errors.Join(err, consumer.Close())
		}
		c.wg.Wait()
	})
	return err
}
