package jetstream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/nats-io/nats.go"
	trpc "trpc.group/trpc-go/trpc-go"
)

// HandlerDecision is the transport outcome selected by a delivery handler.
type HandlerDecision uint8

const (
	ACK HandlerDecision = iota + 1
	RETRY
	TERM
)

// HandlerResult keeps domain processing separate from JetStream actions.
type HandlerResult struct {
	Decision HandlerDecision
	Delay    time.Duration
	Err      error
}

// DeliveryHandler decides what should happen to one delivery. It must not
// call Ack, Nak, InProgress, or Term itself.
type DeliveryHandler interface {
	Handle(context.Context, *Delivery) HandlerResult
}

type DeliveryHandlerFunc func(context.Context, *Delivery) HandlerResult

func (f DeliveryHandlerFunc) Handle(ctx context.Context, delivery *Delivery) HandlerResult {
	return f(ctx, delivery)
}

// ConsumerAPI 是 Runner 所需的最小消费接口。
type ConsumerAPI interface {
	Fetch(context.Context, int) ([]*Delivery, error)
	Close() error
}

// ErrorReporter observes fetch and in-progress transport failures. Handler
// business errors belong to the handler, while delivery actions are observed
// through ActionReporter.
type ErrorReporter interface {
	Report(error)
}

type ErrorReporterFunc func(error)

func (f ErrorReporterFunc) Report(err error) {
	if f != nil && err != nil {
		f(err)
	}
}

// ActionReporter observes the actual ACK/NAK/TERM attempt for a delivery.
// Reporting is best-effort and cannot change transport behavior. Reports may
// be concurrent when RunnerConfig.Concurrent is enabled.
type ActionReporter interface {
	ReportAction(context.Context, *Delivery, HandlerResult, error)
}

type RunnerConfig struct {
	BatchSize          int
	InProgressInterval time.Duration
	ErrorReporter      ErrorReporter
	ActionReporter     ActionReporter
	// Concurrent 让每条投递在独立 goroutine 中处理，最多 BatchSize 条在途；一条完成就立刻腾出名额继续拉取，
	// 不等同批其他投递。只用于彼此独立的投递（顺序由处理器自己保证）。
	Concurrent bool
}

type Runner struct {
	consumer ConsumerAPI
	handler  DeliveryHandler
	cfg      RunnerConfig
}

// ApplyHandlerResult performs the transport action selected by a handler.
// Keeping this separate lets direct callers use the same ACK/NAK/TERM
// contract as Runner without duplicating the action switch.
func ApplyHandlerResult(ctx context.Context, delivery *Delivery, result HandlerResult) error {
	if ctx == nil {
		ctx = trpc.BackgroundContext()
	}
	if delivery == nil {
		return ErrInvalidDelivery
	}
	switch result.Decision {
	case ACK:
		return delivery.Ack(ctx)
	case RETRY:
		return delivery.Nak(ctx, result.Delay)
	case TERM:
		return delivery.Term(ctx)
	default:
		return fmt.Errorf("invalid handler decision %d", result.Decision)
	}
}

func NewRunner(consumer ConsumerAPI, handler DeliveryHandler, cfg RunnerConfig) *Runner {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 1
	}
	return &Runner{consumer: consumer, handler: handler, cfg: cfg}
}

func (r *Runner) Run(ctx context.Context) error {
	if r == nil || r.consumer == nil {
		return ErrInvalidConsumer
	}
	if r.handler == nil {
		return errors.New("jetstream runner handler is nil")
	}
	if ctx == nil {
		ctx = trpc.BackgroundContext()
	}
	if r.cfg.Concurrent {
		return r.runConcurrent(ctx)
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		deliveries, fetchErr := r.consumer.Fetch(ctx, r.cfg.BatchSize)
		if len(deliveries) == 0 {
			if isNormalStop(ctx, fetchErr) {
				return nil
			}
			if isRetryableFetchErr(fetchErr) {
				if waitErr := waitRetryableFetch(ctx, fetchErr); waitErr != nil {
					return nil
				}
				continue
			}
			if fetchErr != nil {
				r.report(fetchErr)
				return fmt.Errorf("fetch deliveries: %w", fetchErr)
			}
			continue
		}

		batchErr := r.handleSequentialBatch(ctx, deliveries)
		if ctx.Err() != nil {
			return nil
		}
		if isNormalStop(ctx, fetchErr) {
			return nil
		}
		if fetchErr != nil && !isRetryableFetchErr(fetchErr) {
			wrappedFetchErr := fmt.Errorf("fetch deliveries: %w", fetchErr)
			r.report(wrappedFetchErr)
			batchErr = errors.Join(batchErr, wrappedFetchErr)
		}
		if batchErr != nil {
			return batchErr
		}
	}
}

func (r *Runner) handleSequentialBatch(ctx context.Context, deliveries []*Delivery) error {
	var batchErr error
	for index, delivery := range deliveries {
		if ctx.Err() != nil {
			for _, pending := range deliveries[index:] {
				r.releaseOnStop(deliveryContext(ctx, pending), pending, HandlerResult{})
			}
			return batchErr
		}
		result, inProgressErr, actionErr := r.handle(ctx, delivery)
		if inProgressErr != nil {
			r.report(inProgressErr)
		}
		if actionErr != nil {
			if isRetryableFetchErr(actionErr) {
				r.report(actionErr)
				if waitErr := waitRetryableFetch(ctx, actionErr); waitErr != nil {
					return nil
				}
			} else {
				batchErr = errors.Join(batchErr, actionErr)
			}
		}
		if result.Decision == RETRY {
			// Keep this fetched batch together. A later fetch may still overtake
			// these delayed deliveries, so ordered domains must reject stale work.
			for _, pending := range deliveries[index+1:] {
				pendingResult := HandlerResult{Decision: RETRY, Delay: result.Delay}
				pendingCtx := deliveryContext(ctx, pending)
				pendingActionErr := ApplyHandlerResult(pendingCtx, pending, pendingResult)
				r.reportAction(pendingCtx, pending, pendingResult, pendingActionErr)
				if pendingActionErr != nil {
					batchErr = errors.Join(batchErr, fmt.Errorf("apply pending handler result: %w", pendingActionErr))
				}
			}
			break
		}
	}
	return batchErr
}

// runConcurrent 是 Concurrent 模式的拉取循环：空闲名额数就是本次最多拉取的条数，
// 每条投递独立处理，完成后立刻释放名额，所以慢的投递不会拖住后到的投递。
func (r *Runner) runConcurrent(ctx context.Context) error {
	slots := make(chan struct{}, r.cfg.BatchSize)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var fatal error
	setFatal := func(err error) {
		mu.Lock()
		fatal = errors.Join(fatal, err)
		mu.Unlock()
	}
	failed := func() error {
		mu.Lock()
		defer mu.Unlock()
		return fatal
	}
	loop := func() error {
		for {
			if ctx.Err() != nil {
				return nil
			}
			if err := failed(); err != nil {
				return err
			}
			// 至少等到一个空闲名额，再顺带占满其余空闲名额。
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			free := 1
			for free < cap(slots) {
				select {
				case slots <- struct{}{}:
					free++
					continue
				default:
				}
				break
			}
			deliveries, fetchErr := r.consumer.Fetch(ctx, free)
			for i := len(deliveries); i < free; i++ {
				<-slots
			}
			for _, delivery := range deliveries {
				wg.Add(1)
				go func(delivery *Delivery) {
					defer wg.Done()
					defer func() {
						select {
						case <-slots:
						default:
						}
					}()
					_, inProgressErr, actionErr := r.handle(ctx, delivery)
					if inProgressErr != nil {
						r.report(inProgressErr)
					}
					if actionErr != nil {
						if isRetryableFetchErr(actionErr) {
							r.report(actionErr)
						} else {
							setFatal(actionErr)
						}
					}
				}(delivery)
			}
			if len(deliveries) == 0 {
				if isNormalStop(ctx, fetchErr) {
					return nil
				}
				if isRetryableFetchErr(fetchErr) {
					if waitErr := waitRetryableFetch(ctx, fetchErr); waitErr != nil {
						return nil
					}
					continue
				}
				if fetchErr != nil {
					r.report(fetchErr)
					return fmt.Errorf("fetch deliveries: %w", fetchErr)
				}
				continue
			}
			if fetchErr != nil && !isNormalStop(ctx, fetchErr) && !isRetryableFetchErr(fetchErr) {
				wrapped := fmt.Errorf("fetch deliveries: %w", fetchErr)
				r.report(wrapped)
				return wrapped
			}
		}
	}
	err := loop()
	wg.Wait()
	return errors.Join(err, failed())
}

func (r *Runner) handle(ctx context.Context, delivery *Delivery) (HandlerResult, error, error) {
	ctx = deliveryContext(ctx, delivery)
	stopHeartbeat := make(chan struct{})
	heartbeatErrs := make(chan error, 1)
	var heartbeatWG sync.WaitGroup
	if r.cfg.InProgressInterval > 0 && delivery != nil {
		heartbeatWG.Add(1)
		go r.heartbeat(ctx, delivery, stopHeartbeat, heartbeatErrs, &heartbeatWG)
	}
	result := r.handler.Handle(ctx, delivery)
	close(stopHeartbeat)
	heartbeatWG.Wait()

	var inProgressErr error
	for {
		select {
		case err := <-heartbeatErrs:
			inProgressErr = errors.Join(inProgressErr, err)
		default:
			goto heartbeatDone
		}
	}

heartbeatDone:
	if ctx.Err() != nil {
		r.releaseOnStop(ctx, delivery, result)
		return result, inProgressErr, nil
	}
	if delivery == nil {
		err := ErrInvalidDelivery
		r.reportAction(ctx, delivery, result, err)
		return result, inProgressErr, err
	}
	actionErr := ApplyHandlerResult(ctx, delivery, result)
	r.reportAction(ctx, delivery, result, actionErr)
	if actionErr != nil {
		actionErr = fmt.Errorf("apply handler result: %w", actionErr)
	}
	return result, inProgressErr, actionErr
}

// deliveryContext 给一条消息的处理建上下文（tracecontext.Start）：追踪号用消息头里的号，没有或不合格就生成，
// 日志另带 event_id（消息 ID 就是事件 ID）。处理函数、确认动作与 ActionReporter 用的是同一个上下文，日志里是同一个号。
func deliveryContext(ctx context.Context, delivery *Delivery) context.Context {
	if delivery == nil {
		return tracecontext.Start(ctx, "")
	}
	return tracecontext.Start(ctx, delivery.TraceID, "event_id", delivery.RawMessageID)
}

// releaseOnStop settles a delivery the stopping runner did not finish: it is
// returned to the stream at once rather than left to wait out AckWait before
// another process may take it. A decision the handler did reach (ACK or TERM)
// is still applied. The action uses a context detached from the stopping one.
func (r *Runner) releaseOnStop(ctx context.Context, delivery *Delivery, result HandlerResult) {
	if delivery == nil {
		return
	}
	if result.Decision != ACK && result.Decision != TERM {
		result = HandlerResult{Decision: RETRY, Err: result.Err}
	}
	stopCtx := context.WithoutCancel(ctx)
	err := ApplyHandlerResult(stopCtx, delivery, result)
	r.reportAction(stopCtx, delivery, result, err)
	if err != nil {
		r.report(fmt.Errorf("release delivery on stop: %w", err))
	}
}

func (r *Runner) heartbeat(ctx context.Context, delivery *Delivery, stop <-chan struct{}, errs chan<- error, wg *sync.WaitGroup) {
	defer wg.Done()
	ticker := time.NewTicker(r.cfg.InProgressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := delivery.InProgress(ctx); err != nil && ctx.Err() == nil {
				select {
				case errs <- fmt.Errorf("in-progress delivery: %w", err):
				default:
				}
			}
		}
	}
}

func (r *Runner) report(err error) {
	if r.cfg.ErrorReporter != nil && err != nil {
		r.cfg.ErrorReporter.Report(err)
	}
}

func (r *Runner) reportAction(
	ctx context.Context,
	delivery *Delivery,
	result HandlerResult,
	err error,
) {
	if r.cfg.ActionReporter != nil {
		func() {
			defer func() {
				// The transport action has already happened; an observer cannot
				// be allowed to change delivery control flow.
				_ = recover()
			}()
			r.cfg.ActionReporter.ReportAction(ctx, delivery, result, err)
		}()
	}
}

func isNormalStop(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrClosed)
}

func isRetryableFetchErr(err error) bool {
	return errors.Is(err, nats.ErrTimeout) || errors.Is(err, nats.ErrFetchDisconnected) || errors.Is(err, nats.ErrReconnectBufExceeded) || isDecodeOnly(err)
}

func waitRetryableFetch(ctx context.Context, err error) error {
	if !errors.Is(err, nats.ErrReconnectBufExceeded) {
		return nil
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isDecodeOnly(err error) bool {
	if err == nil || !errors.Is(err, ErrDecode) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if !isDecodeOnly(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return isDecodeOnly(wrapped.Unwrap())
	}
	return true
}
