package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/pool"
	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/frequency"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/log"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// ViewDataReadyConsumerName 是默认的 durable 消费者名。
var ViewDataReadyConsumerName = events.StrategyViewReadyConsumer.Name()

// ErrInvalidEvent 表示事件本身不可处理（处理器未配置或事件为空），重投无意义。
var ErrInvalidEvent = errors.New("事件不可处理")

const (
	// SkipInfraRetryExhausted 表示读输入的基础设施错误一直没有恢复，这一期放弃。
	SkipInfraRetryExhausted = "infra_retry_exhausted"
	// DefaultAttemptBudget 是同一事件对同一实例至少尝试的次数。
	DefaultAttemptBudget = 5
	// maxReadRetry 是读输入失败后最多重试多久：1h、1d 策略离下一根收盘很远，隔太久才调仓也没有意义。
	maxReadRetry = 30 * time.Minute
	// ValidBars 是结果有效期的 bar 数。
	ValidBars = 2

	maxStaleRereads = 3
	maxCASRetries   = 2
)

// Loader 为实例装配一期输入。
type Loader interface {
	LoadBar(ctx context.Context, spaceID string, resolved input.Resolved, program *dsl.Program, bar input.Bar) (input.Loaded, error)
	// LoadPrices 读取一期里若干（标的|市场）的收盘价，策略池的成员账本估值用；fundingColumn 非空时同时读永续的资金费率。
	LoadPrices(ctx context.Context, spaceID string, resolved input.Resolved, bar input.Bar, keys []string, fundingColumn string) (prices, funding map[string]float64, err error)
}

// Observer 接收每个处理周期的结果，用于指标与 Monitor 上报。
type Observer interface {
	// barStart 是这根 K 线在存储里的 data_time（开盘时间），作为输出水位上报；barEnd 是收线时间。
	ObservePeriod(ctx context.Context, instance store.Instance, bar string, barStart, barEnd time.Time, result, reason string)
}

// Mode 是实例这一期怎么处理（设计 6.1、6.3）。实盘还是影子不在这里决定，看实例的确认列（store.Instance.Trial）。
type Mode int

const (
	// ModeLive 正常求值并发出目标：已确认的实例是正式目标，交给 Trade 执行；试运行的实例目标带影子标记，Trade 只换算并记录，不下单。
	ModeLive Mode = iota
	// ModeOff 没有处于预热或运行（未启动、暂停、故障）：不求值、不发新目标，持仓不动。
	ModeOff
	// ModeCatchup 恢复追赶中：只记录周期（因子指纹、版本），不发目标，但求值并推进规则状态。引用上一周期因子列的策略需要相邻周期的记录，
	// 追赶期间不记的话，放行后第一个周期会因 previous_version_unknown 被跳过。
	ModeCatchup
	// ModeWait 模块自身暂时未就绪（刚启动、出站 EventBus 还在连接）：本期先不处理，事件稍后重投，
	// 就绪后照常求值；不能像 ModeOff 那样确认掉，否则重启窗口里到达的周期会永久丢失。
	ModeWait
)

// ErrModuleNotReady 表示策略模块暂时未就绪，事件需要稍后重投。
var ErrModuleNotReady = errors.New("策略模块尚未就绪，稍后重投")

// Handler 处理 ViewDataReady：遍历绑定该 View 的启用实例，错误汇总，全部终态落库后才 ACK。
type Handler struct {
	Store         *store.Store
	Loader        Loader
	Now           func() time.Time
	AttemptBudget int
	Observer      Observer
	// Logf 写求值日志（生产用 log.InfoContextf）：ctx 是这条消息的处理上下文，日志带链路号与 event_id，结果落库之后的再带 result_id。
	Logf func(ctx context.Context, format string, args ...any)
	// Gate 非空时按实例的生命周期决定本期怎么处理；为空等同于一直 ModeLive。
	Gate func(instanceID string) Mode
	// ReleasedAt 非空时返回实例最近一次放行的时间：BarEnd 不晚于它的周期（放行之前收盘的）只记录、不求值，
	// 无论事件何时到达、重投多少次，都不会为放行之前的周期发目标。为零表示没有放行过。
	ReleasedAt func(instanceID string) time.Time
	// EnsureWarm 非空时，处理器发现策略池实例还没有预热结果、也没人在预热它（例如启用后开始预热的那一步失败了）时调用，
	// 由它在没有预热任务的情况下补启动一次；没有它，事件会被一直重投直到积满消费者的未确认上限。
	EnsureWarm func(instanceID, sessionID string)
	// OnPending 非空时在一条待投递的目标落库后调用，用来唤醒投递循环。
	OnPending func()

	mu       sync.Mutex
	programs map[string]*runtime
	attempts map[string]readAttempts
	// exhausted 记录已决定放弃重试、但 skipped(infra_retry_exhausted) 尚未落库的（事件, 实例）及其概述：
	// 终态写入失败后重投时直接重试这条终态，不再重新读取输入。
	exhausted map[string]string
	// dropped 记录本进程内已丢弃过的（事件, 实例）：同一事件因其他实例需要重投而再次投递时，不重复记日志与计数。
	dropped map[string]struct{}
}

// readAttempts 是一条事件对一个实例读输入失败的次数与第一次失败的时间。
type readAttempts struct {
	count int
	first time.Time
}

// WaitIdle 等正在处理的事件（Handle 持锁期间）结束；没有在处理的事件时立即返回。
// 暂停生效（Gate 返回 ModeOff）之后用它确认不会再有新的目标落库：之后到达的事件不再求值。
func (h *Handler) WaitIdle(ctx context.Context) error {
	idle := make(chan struct{})
	go func() {
		h.mu.Lock()
		h.mu.Unlock() //nolint:staticcheck // 只是等锁：持锁的 Handle 结束就说明空闲
		close(idle)
	}()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Handle 处理一条事件。返回 nil 表示所有绑定实例的本期终态都已落库，可以 ACK；
// 返回错误表示至少一个实例需要重投；ErrInvalidEvent 表示事件本身不可处理。
func (h *Handler) Handle(ctx context.Context, message *eventpb.EventMessage, payload *eventpb.ViewDataReady) error {
	if h == nil || h.Store == nil || h.Loader == nil || message == nil || payload == nil {
		return fmt.Errorf("%w：处理器未配置或事件为空", ErrInvalidEvent)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.programs == nil {
		h.programs = make(map[string]*runtime)
	}
	if h.attempts == nil {
		h.attempts = make(map[string]readAttempts)
	}
	if h.exhausted == nil {
		h.exhausted = make(map[string]string)
	}
	instances, err := h.Store.EnabledInstancesByDataset(ctx, message.GetSpaceId(), payload.GetDatasetId())
	if err != nil {
		return fmt.Errorf("读取 View %s 的启用实例：%w", payload.GetDatasetId(), err)
	}
	// 同一事件内多个实例绑定同一 View：元数据（View、标的绑定、标签成员）只读一次。
	loader := h.Loader
	if scoped, ok := loader.(interface{ ForEvent() input.Loader }); ok {
		loader = scoped.ForEvent()
	}
	var retry []error
	for _, instance := range instances {
		if err := h.process(ctx, loader, instance, message, payload); err != nil {
			retry = append(retry, fmt.Errorf("实例 %s：%w", instance.InstanceID, err))
		}
	}
	if len(retry) > 0 {
		return errors.Join(retry...)
	}
	h.forget(message.GetEventId())
	return nil
}

// forget 清掉一条事件在所有实例上的尝试计数、已耗尽记录与丢弃标记（调用方持有 h.mu）：事件处理成功后不再需要。
func (h *Handler) forget(eventID string) {
	prefix := eventID + "\x00"
	for key := range h.attempts {
		if strings.HasPrefix(key, prefix) {
			delete(h.attempts, key)
		}
	}
	for key := range h.exhausted {
		if strings.HasPrefix(key, prefix) {
			delete(h.exhausted, key)
		}
	}
	for key := range h.dropped {
		if strings.HasPrefix(key, prefix) {
			delete(h.dropped, key)
		}
	}
}

// forgetInstance 清掉一条事件在一个实例上的尝试计数与已耗尽记录：同一事件在别的实例上可能还在重试，不能一起清。
func (h *Handler) forgetInstance(eventID, instanceID string) {
	key := eventID + "\x00" + instanceID
	delete(h.attempts, key)
	delete(h.exhausted, key)
	delete(h.dropped, key)
}

// firstDrop 报告这条事件对这个实例的丢弃是否第一次发生（调用方持有 h.mu）。丢弃不落记录，没有别的依据去重：
// 同一事件因其他实例需要重投而再次投递时，不能把这个实例重复计入周期计数与实例的失败。边界：记录在 Handle 返回
// nil 时清理，ACK 本身失败而重投时会再计一次；事件在确认前被流的保留策略清掉时条目留在内存里（只积累在重试中的事件
// 上，量很小），进程重启后清零。
func (h *Handler) firstDrop(eventID, instanceID string) bool {
	if h.dropped == nil {
		h.dropped = make(map[string]struct{})
	}
	key := eventID + "\x00" + instanceID
	if _, seen := h.dropped[key]; seen {
		return false
	}
	h.dropped[key] = struct{}{}
	return true
}

// period 是一个实例处理一期时的上下文。
type periodContext struct {
	loader   Loader
	instance store.Instance
	runtime  *runtime
	eventID  string
	// after 是处理本期时实例已处理到的那一期（零值表示没有）：补记与补处理只看它之后的期。
	after time.Time
	// events 是本期各市场 View 的就绪事件（市场 → 事件），取自到达记录（同一 View 同一期保留最先到达的一条）：只绑一个任务的实例
	// 是一条，绑定两个任务的实例是汇合后的两条。
	events     map[string]*eventpb.ViewDataReady
	boundary   period.PeriodBoundaries
	validUntil time.Time
	input      store.InputRecord
	timing     periodTiming
	// shadow 为真表示实例在试运行（挂了账户、还没确认实盘）：目标事件带影子标记。取自本次事件读到的实例行，确认后的下一期就是正式目标。
	shadow bool
	// clearState 为真表示实例的规则状态无法解析：随本期的 skipped 记录同事务清掉。
	clearState bool
	// memberResults 是策略池所有成员在就绪判断阶段都没通过时各成员的原因：skipped 记录的摘要据此写成员状态。
	memberResults []pool.MemberResult
}

// periodTiming 是一期处理的分段耗时，成功提交时写入一行日志，用来定位“数据就绪到结果落库”的时间花在哪。
type periodTiming struct {
	start time.Time
	load  time.Duration // 读取输入（View 元数据与行数据）
	eval  time.Duration // 读取上期状态并求值
	// 求值的三段：读实例的规则状态（SQLite）、解析规则状态（JSON）、引擎求值。
	evalLatest, evalDecode, evalRun time.Duration
	commit                          time.Duration // 结果提交
}

func (h *Handler) mode(instanceID string) Mode {
	if h.Gate == nil {
		return ModeLive
	}
	return h.Gate(instanceID)
}

func (h *Handler) process(ctx context.Context, loader Loader, instance store.Instance, message *eventpb.EventMessage, payload *eventpb.ViewDataReady) error {
	// 没有处于预热或运行的实例不求值、不发新目标（持仓不动）；这一期不留记录，恢复后从下一期继续。
	mode := h.mode(instance.InstanceID)
	if mode == ModeOff {
		return nil
	}
	periodTime := time.Unix(payload.GetPeriodTime(), 0).UTC()
	rt, rtErr := h.runtimeFor(ctx, instance)
	if mode == ModeWait {
		// ModeWait：事件返回重投，不确认；仍把这条事件幂等记下。回到 ModeLive 后不论哪一期先重投，记下的期都按 bar 顺序补处理，
		// 也不会出现“最后一个到达的事件在等待中被确认掉，这一期再也不求值”。
		h.recordArrival(ctx, instance, rt, message, payload, periodTime)
		return ErrModuleNotReady
	}
	var skip *upstream.SkipError
	if rtErr != nil && !errors.As(rtErr, &skip) {
		return rtErr
	}
	// 会话的绑定快照无法解析：不知道日历与周期，写不出正确的跳过记录，只记日志与计数。
	if rt == nil || rt.resolved.Bar == "" {
		if h.firstDrop(message.GetEventId(), instance.InstanceID) {
			h.logf(ctx, "实例 %s 的绑定快照无法解析，本期丢弃：%v", instance.InstanceID, rtErr)
			freqLabel := strings.TrimSpace(payload.GetFrequency())
			if parsed, err := frequency.ParseBar(freqLabel); err == nil {
				freqLabel = parsed.String()
			}
			h.observe(ctx, instance, freqLabel, time.Time{}, time.Time{}, store.StatusSkipped, upstream.SkipConfigError)
		}
		return nil
	}
	if rt.pool != nil {
		if err := h.refreshWarm(ctx, rt); err != nil {
			return err
		}
		if rt.pool.warmedThrough.IsZero() {
			// 策略池预热还没完成：事件稍后重投（正常 Gate 已返回 ModeWait，这里是兜底），到达记录照写：预热完成后按 bar 顺序补处理，
			// 不会因为重投退避的先后变成乱序。
			h.recordArrival(ctx, instance, rt, message, payload, time.Unix(payload.GetPeriodTime(), 0).UTC())
			if h.EnsureWarm != nil {
				h.EnsureWarm(instance.InstanceID, rt.sessionID)
			}
			return ErrModuleNotReady
		}
	}
	calendar, bar := rt.resolved.Calendar, rt.resolved.Bar
	_, sourceName, bound := rt.resolved.RoleOfDataset(payload.GetDatasetId())
	if bound && sourceName != "" {
		return h.sourceArrival(ctx, loader, instance, rt, message, payload, sourceName, periodTime)
	}
	if !bound {
		if h.firstDrop(message.GetEventId(), instance.InstanceID) {
			h.logf(ctx, "实例 %s 的绑定里没有 View %s，本期丢弃", instance.InstanceID, payload.GetDatasetId())
			h.observe(ctx, instance, bar, time.Time{}, time.Time{}, store.StatusSkipped, upstream.SkipConfigError)
		}
		return nil
	}
	// 日历换算失败（例如 A 股内嵌日历已过期、周期不在交易日上）无法确定周期与有效期，只能 ACK：
	// 记日志并把这一期记成实例的失败，不能悄悄丢掉。
	boundary, err := period.FromStorageStart(calendar, bar, periodTime)
	if err != nil {
		if h.firstDrop(message.GetEventId(), instance.InstanceID) {
			h.logf(ctx, "实例 %s 无法确定周期边界（%s/%s），本期丢弃：%v", instance.InstanceID, calendar, bar, err)
			h.observe(ctx, instance, bar, time.Time{}, time.Time{}, store.StatusSkipped, upstream.SkipConfigError)
		}
		return nil
	}
	validUntil, err := advance(calendar, bar, boundary.BarEnd, ValidBars)
	if err != nil {
		if h.firstDrop(message.GetEventId(), instance.InstanceID) {
			h.logf(ctx, "实例 %s 周期 %s 无法推算有效期（%s/%s），本期丢弃：%v", instance.InstanceID, period.BarEndLabel(calendar, bar, boundary.BarEnd), calendar, bar, err)
			h.observe(ctx, instance, bar, boundary.StorageStart, boundary.BarEnd, store.StatusSkipped, upstream.SkipConfigError)
		}
		return nil
	}
	if rt.pool != nil && !boundary.BarEnd.After(rt.pool.warmedThrough) {
		// 不晚于预热终点的周期已经在预热里推进过：事件直接去重。等待期间排队的事件大多落在预热终点以内，不会因为重投的先后变成乱序跳过。
		return nil
	}
	p := &periodContext{timing: periodTiming{start: h.now()}, shadow: instance.Trial(), loader: loader, instance: instance, runtime: rt, eventID: message.GetEventId(), boundary: boundary, validUntil: validUntil}
	p.input = store.InputRecord{Bar: bar, Calendar: calendar, BarStart: boundary.StorageStart, Views: map[string]store.ViewInput{payload.GetDatasetId(): {EventID: message.GetEventId()}}}
	if skip != nil {
		return h.commitSkipped(ctx, p, skip.Reason, skip.Detail)
	}
	// 放行之前收盘的周期只记录、不求值：系统恢复时延迟到达的历史事件、重投，都不会越过放行边界发出目标。
	if mode != ModeCatchup && h.ReleasedAt != nil {
		if released := h.ReleasedAt(instance.InstanceID); !released.IsZero() && !boundary.BarEnd.After(released) {
			mode = ModeCatchup
		}
	}
	latest, hasLatest, err := h.Store.LatestProcessed(ctx, instance.InstanceID, rt.sessionID)
	if err != nil {
		return err
	}
	if hasLatest && !boundary.BarEnd.After(latest.BarEndTime) {
		if boundary.BarEnd.Equal(latest.BarEndTime) {
			return nil
		}
		return h.commitSkipped(ctx, p, store.SkipOutOfOrder, fmt.Sprintf("已处理到 %s", period.BarEndLabel(calendar, bar, latest.BarEndTime)))
	}
	// 更早的期要等的 View 都已记下、只是还没求值（例如 ModeWait 期间都被记下，回到 ModeLive 后先重投了较晚的一期；策略池预热期间
	// 到达的事件）：按 bar 顺序先把它们求值，再处理当期。
	if err := h.processPending(ctx, loader, instance, rt, processedThrough(rt, latest, hasLatest), boundary.BarEnd); err != nil {
		// 更早的期还没处理成：先把当期记下再返回重投，否则更晚的一期先处理完之后，当期会被当成乱序跳过。
		h.recordArrival(ctx, instance, rt, message, payload, periodTime)
		return err
	}
	// 补记与补处理只看已处理到的那一期（策略池再加上预热终点）之后的期（补处理完的期已有结果，不会再被查到）。
	p.after = processedThrough(rt, latest, hasLatest)
	// 汇合：先记下这条事件，本期要等的 View 都到齐再求值（见 gather）。
	events, complete, err := h.gather(ctx, p, payload)
	if err != nil {
		return err
	}
	if !complete {
		return nil
	}
	p.events = events
	// 汇合之后再取上一条结果：补处理更早的期、补记 market_missing 都发生在这之前，当期提交的比较交换要对着它们之后的状态，
	// 否则会冲突并把当期多求值一次（例如“第 1 期齐、第 2 期缺、第 3 期齐”应只装配 2 次）。
	if latest, hasLatest, err = h.Store.LatestProcessed(ctx, instance.InstanceID, rt.sessionID); err != nil {
		return err
	}
	expired := mode != ModeCatchup && !validUntil.After(h.now())
	var ready mergedReadiness
	if rt.pool != nil {
		if ready, err = h.checkPoolReady(ctx, p); err != nil {
			return err
		}
	} else {
		var adjacent *store.InputRecord
		if len(rt.resolved.PreviousFactors) > 0 {
			previousEnd, err := advance(calendar, bar, boundary.BarEnd, -1)
			if err != nil {
				return h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
			}
			_, record, found, err := h.Store.AdjacentRecord(ctx, instance.InstanceID, rt.resolved.DatasetIDs(), bar, calendar, previousEnd, rt.resolved.PreviousFactors, rt.sessionID)
			if err != nil {
				return err
			}
			if found {
				adjacent = &record
			}
		}
		ready = h.checkReady(p, adjacent)
	}
	if expired {
		// 迟到周期（有效期已过）不发目标，但仍求值并只推进规则状态：状态是逐期累积的（holding 的批次、hold 的入场序号与冷却、持仓集合），跳过会让后续周期的状态缺口。
		detail := fmt.Sprintf("有效期 %s 已过", period.BarEndLabel(calendar, bar, validUntil))
		if ready.Reason != "" {
			lateReason, lateDetail := lateSkipReason(store.SkipExpired, detail, ready.Reason, ready.Detail)
			return h.commitSkipped(ctx, p, lateReason, lateDetail)
		}
		return h.advanceState(ctx, p, ready, store.SkipExpired, detail)
	}
	if mode == ModeCatchup {
		// 追赶中的周期统一记为 catchup（附上 readiness 的结论供排查）：它们的作用是留下因子指纹，让放行后的第一个周期有相邻记录；
		// 追赶期的周期也求值、推进规则状态（不发目标），不然放行后的持仓状态就缺了追赶期里的变化；
		// 需要人工处理的原因（如 factor_changed、config_error）按 lateSkipReason 保留自己的原因码。
		if ready.Reason == "" {
			return h.advanceState(ctx, p, ready, store.SkipCatchup, "恢复追赶：不发目标，只推进规则状态")
		}
		lateReason, lateDetail := lateSkipReason(store.SkipCatchup, "恢复追赶：只记录周期，不求值、不发目标", ready.Reason, ready.Detail)
		return h.commitSkipped(ctx, p, lateReason, lateDetail)
	}
	if ready.Reason != "" {
		return h.commitSkipped(ctx, p, ready.Reason, ready.Detail)
	}
	expected := ""
	if hasLatest {
		expected = latest.ResultID
	}
	for attempt := 0; ; attempt++ {
		decision, loaded, skip, err := h.evaluate(ctx, p, ready)
		if err != nil {
			return err
		}
		if skip != nil {
			return h.commitSkipped(ctx, p, skip.Reason, skip.Detail)
		}
		if decision == nil {
			return nil
		}
		// 求值后先查一次有效期，过期就省掉组装目标与读参数；以提交事务里的那次检查为准。
		if !validUntil.After(h.now()) {
			return h.commitStateOnly(ctx, p, *decision, loaded, store.SkipExpired, "求值完成时有效期已过")
		}
		result, items, state, err := h.buildResult(ctx, p, *decision, loaded)
		if err != nil {
			return h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
		}
		commitStart := h.now()
		next, paramsErr := h.nextParams(ctx, p, *decision, loaded)
		if paramsErr != nil {
			return h.commitSkipped(ctx, p, upstream.SkipConfigError, paramsErr.Error())
		}
		result.NextParamsJSON = next
		_, created, err := h.Store.CommitResult(ctx, store.CommitRequest{Result: result, Items: items, State: state, ExpectedLatestResultID: &expected, Now: h.now()})
		p.timing.commit = h.now().Sub(commitStart)
		switch {
		case err == nil:
			if created {
				if result.PublishStatus == store.PublishPending && h.OnPending != nil {
					h.OnPending()
				}
				h.logTiming(withResultID(ctx, result.ResultID), p, payload, decision.Status, loaded.Steps)
				h.observe(ctx, instance, bar, boundary.StorageStart, boundary.BarEnd, decision.Status, decision.SkipReason)
				h.updateHealth(ctx, instance.InstanceID, rt.sessionID, decision.Status, decision.SkipReason, degradedMembers(*decision))
			}
			return nil
		case errors.Is(err, store.ErrResultCASConflict):
			latest, hasLatest, readErr := h.Store.LatestProcessed(ctx, instance.InstanceID, rt.sessionID)
			if readErr != nil {
				return readErr
			}
			if hasLatest && latest.BarEndTime.Equal(boundary.BarEnd) {
				return nil
			}
			if hasLatest && latest.BarEndTime.After(boundary.BarEnd) {
				return h.commitSkipped(ctx, p, store.SkipOutOfOrder, fmt.Sprintf("已处理到 %s", period.BarEndLabel(calendar, bar, latest.BarEndTime)))
			}
			expected = ""
			if hasLatest {
				expected = latest.ResultID
			}
			if attempt+1 >= maxCASRetries {
				return fmt.Errorf("结果提交连续冲突：%w", err)
			}
		case errors.Is(err, store.ErrResultExpired):
			return h.commitStateOnly(ctx, p, *decision, loaded, store.SkipExpired, "提交时有效期已过")
		case errors.Is(err, store.ErrResultOlder):
			return h.commitSkipped(ctx, p, store.SkipOutOfOrder, "提交时已有更新的周期")
		case errors.Is(err, store.ErrResultInstanceNotActive):
			h.logf(ctx, "实例 %s 在求值期间被停用，周期 %s 不再记录", instance.InstanceID, boundary.BarEnd.Format(time.RFC3339))
			return nil
		default:
			if store.IsPermanentWriteError(err) {
				// 结果本身无法写入（校验失败或违反表约束），重投也不会成功：记一条不带明细的 skipped(config_error) 后 ACK，
				// 不能让这条消息无限重投并压住同一消费者上的其他事件。
				h.logf(ctx, "实例 %s 周期 %s 的结果无法写入：%v", instance.InstanceID, boundary.BarEnd.Format(time.RFC3339), err)
				return h.commitSkipped(ctx, p, upstream.SkipConfigError, "结果无法写入存储（确定性错误，详见策略模块日志）")
			}
			return fmt.Errorf("写入结果：%w", err)
		}
	}
}

// evaluate 读取输入并求值。返回非空 skip 表示本期没有可用输入、还没落库，由调用方决定记成哪个原因码
// （正常周期按输入层给出的原因，迟到/追赶周期统一记 expired/catchup）；decision 与 skip 都为 nil 表示本期已作为 skipped 落库。
func (h *Handler) evaluate(ctx context.Context, p *periodContext, ready mergedReadiness) (*engine.Decision, input.Loaded, *upstream.SkipError, error) {
	rt := p.runtime
	key := p.eventID + "\x00" + p.instance.InstanceID
	if detail, done := h.exhausted[key]; done {
		// 已决定放弃：持续重试终态落库，成功之前不再读取输入。
		err := h.commitSkipped(ctx, p, SkipInfraRetryExhausted, detail)
		if err == nil {
			delete(h.exhausted, key)
		}
		return nil, input.Loaded{}, nil, err
	}
	if rt.pool != nil {
		return h.evaluatePool(ctx, p, key, ready)
	}
	// 上期状态先于输入装配读取：装配要知道各市场的持仓（判断因子失败比例时持仓豁免年龄剔除）。
	stateStart := h.now()
	previous, ok, err := h.previousState(ctx, p)
	stateTook := h.now().Sub(stateStart)
	if err != nil || !ok {
		p.timing.eval = stateTook
		return nil, input.Loaded{}, nil, err
	}
	loaded, skip, terminal, err := h.loadInput(ctx, p, key, rt.resolved, rt.program, ready, previous)
	if terminal || err != nil {
		return nil, input.Loaded{}, nil, err
	}
	if skip != nil {
		return nil, input.Loaded{}, skip, nil
	}
	// “求值”耗时从装配输入之后算起，再加上读上期状态的时间（不与“读取”重叠）。
	evalStart := h.now().Add(-stateTook)
	defer func() { p.timing.eval = h.now().Sub(evalStart) }()
	runStart := h.now()
	decision, err := engine.Evaluate(rt.program, loaded.Frame, previous)
	p.timing.evalRun = h.now().Sub(runStart)
	if err != nil {
		return nil, input.Loaded{}, nil, h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
	}
	return &decision, loaded, nil, nil
}

// previousState 读取实例的规则状态（每个实例一行，见 store.State）作为本期求值的起点；还没有状态时从零开始。
// 返回 ok 为 false 表示本期已作为 skipped 落库：
//   - 状态已经推进到本期或更晚（重新启用后沿用了上一个会话的状态，而这一期在上一个会话里求值过）：记 out_of_order，不重复推进；
//   - 状态无法解析：普通策略清掉状态、本期记 config_error，下一期从头开始；策略池的状态要靠预热重建，只记 config_error；
//   - 策略池没有状态（预热的结果与状态同事务写入，正常不会出现）：记 config_error。
func (h *Handler) previousState(ctx context.Context, p *periodContext) (engine.State, bool, error) {
	rt := p.runtime
	previous := engine.State{}
	start := h.now()
	row, found, err := h.Store.GetState(ctx, p.instance.InstanceID)
	p.timing.evalLatest = h.now().Sub(start)
	if err != nil {
		return previous, false, err
	}
	if !found || row.SessionID != rt.sessionID {
		if rt.pool != nil {
			return previous, false, h.commitSkipped(ctx, p, upstream.SkipConfigError, "策略池没有可用的规则状态，请停用后重新启用实例（会重新预热）")
		}
		return previous, true, nil
	}
	if !p.boundary.BarEnd.After(row.BarEndTime) {
		return previous, false, h.commitSkipped(ctx, p, store.SkipOutOfOrder, fmt.Sprintf("规则状态已推进到 %s，这一期不再求值", period.BarEndLabel(rt.resolved.Calendar, rt.resolved.Bar, row.BarEndTime)))
	}
	decodeStart := h.now()
	err = json.Unmarshal(row.StateJSON, &previous)
	p.timing.evalDecode = h.now().Sub(decodeStart)
	if err == nil {
		return previous, true, nil
	}
	h.logf(ctx, "实例 %s 的规则状态（推进到 %s）无法解析：%v", p.instance.InstanceID, row.BarEndTime.Format(time.RFC3339), err)
	if rt.pool != nil {
		return engine.State{}, false, h.commitSkipped(ctx, p, upstream.SkipConfigError, "策略池的规则状态无法解析（记录已损坏），请停用后重新启用实例（会重新预热）")
	}
	// 清状态与这条 config_error 记录在同一个事务里：不会出现状态清了而记录没写。
	p.clearState = true
	return engine.State{}, false, h.commitSkipped(ctx, p, upstream.SkipConfigError, "规则状态无法解析（记录已损坏），已清空，下一期从头开始")
}

// withReads 执行一组读取：活动索引换了就丢弃事件内缓存的元数据后整体重读；配置类问题返回 skip；基础设施错误返回错误让事件重投，
// 该放弃时（见 giveUpReading）把 skipped(infra_retry_exhausted) 落库（terminal 为真，err 是落库结果）。
func (h *Handler) withReads(ctx context.Context, p *periodContext, key string, read func() error) (skip *upstream.SkipError, terminal bool, err error) {
	for reread := 0; ; reread++ {
		loadStart := h.now()
		err := read()
		p.timing.load += h.now().Sub(loadStart)
		if err == nil {
			return nil, false, nil
		}
		if errors.Is(err, upstream.ErrStale) && reread < maxStaleRereads {
			// 索引已切换：丢弃事件内缓存的 View 元数据后整体重读。
			if cache, ok := p.loader.(interface{ Invalidate() }); ok {
				cache.Invalidate()
			}
			continue
		}
		var skipErr *upstream.SkipError
		if errors.As(err, &skipErr) {
			return skipErr, false, nil
		}
		tried := h.attempts[key]
		if tried.count == 0 {
			tried.first = h.now()
		}
		tried.count++
		h.attempts[key] = tried
		// 记录里只保存不含服务地址的概述，原始错误写日志。
		h.logf(ctx, "实例 %s 周期 %s 读取输入失败（第 %d 次）：%v；原始错误：%v", p.instance.InstanceID, p.boundary.BarEnd.Format(time.RFC3339), tried.count, err, upstream.RawCause(err))
		if h.giveUpReading(p, tried) {
			delete(h.attempts, key)
			h.exhausted[key] = err.Error()
			commitErr := h.commitSkipped(ctx, p, SkipInfraRetryExhausted, err.Error())
			if commitErr == nil {
				delete(h.exhausted, key)
			}
			return nil, true, commitErr
		}
		return nil, false, fmt.Errorf("读取输入（第 %d 次）：%w", tried.count, err)
	}
}

// giveUpReading 报告这一期是否不再重试读输入：至少试够 AttemptBudget 次，并且下一根 K 线已经收盘，或离第一次失败满 maxReadRetry。
// 等到下一根收盘为止，是因为这一期没处理完会挡住下一期。
func (h *Handler) giveUpReading(p *periodContext, tried readAttempts) bool {
	if tried.count < h.budget() {
		return false
	}
	now := h.now()
	if now.Sub(tried.first) >= maxReadRetry {
		return true
	}
	next, err := advance(p.runtime.resolved.Calendar, p.runtime.resolved.Bar, p.boundary.BarEnd, 1)
	return err != nil || !now.Before(next)
}

// loadInput 装配一个绑定（普通策略的绑定，或策略池一个成员的绑定）的一期输入，读取规则见 withReads。
func (h *Handler) loadInput(ctx context.Context, p *periodContext, key string, resolved input.Resolved, program *dsl.Program, ready mergedReadiness, previous engine.State) (loaded input.Loaded, skip *upstream.SkipError, terminal bool, err error) {
	skip, terminal, err = h.withReads(ctx, p, key, func() error {
		var readErr error
		loaded, readErr = p.loader.LoadBar(ctx, p.instance.SpaceID, resolved, program, input.Bar{BarStart: p.boundary.StorageStart, EventUniverse: p.eventUniverses(), Readiness: ready.Results, Unavailable: ready.Unavailable, Held: previous.HeldMarkets(), SourceDown: ready.SourceDown})
		return readErr
	})
	// 附加来源读到的修订号写进本期的输入记录（只有写了来源的实例才有）。
	for datasetID, revision := range loaded.SourceRevisions {
		view := p.input.Views[datasetID]
		view.Revision = revision
		p.input.Views[datasetID] = view
	}
	return loaded, skip, terminal, err
}

// advanceState 对不发目标的迟到周期（追赶、有效期已过）求值并只记录推进后的规则状态，记为 skipped(reason)。
// 求值没有给出 ok 决策时只记 skipped：原因码按 lateSkipReason 定（数据类原因统一记 expired/catchup，
// 普通策略与策略池一个口径）。
func (h *Handler) advanceState(ctx context.Context, p *periodContext, ready mergedReadiness, reason, detail string) error {
	decision, loaded, skip, err := h.evaluate(ctx, p, ready)
	if err != nil {
		return err
	}
	if skip != nil {
		lateReason, lateDetail := lateSkipReason(reason, detail, skip.Reason, skip.Detail)
		return h.commitSkipped(ctx, p, lateReason, lateDetail)
	}
	if decision == nil {
		return nil
	}
	return h.commitStateOnly(ctx, p, *decision, loaded, reason, detail)
}

// lateSkipReason 决定迟到周期（有效期已过 expired、恢复追赶 catchup）落库的原因码与说明：
//   - 需要人工处理的原因（配置错误、历史不足、同一标的多个序列、因子定义已变）保留自己的原因码，
//     记成 catchup/expired 会让实例的 degraded 看不见；
//   - 其余数据类原因（本期没有可用的市场、守门跳过等本来就会自动恢复的）统一记 expired/catchup，
//     本来的原因写进说明。普通策略与策略池同一个口径，不会一边记 market_failed、一边记 catchup。
func lateSkipReason(late, lateDetail, actual, actualDetail string) (string, string) {
	if degradingReasons[actual] {
		if actualDetail != "" {
			return actual, actualDetail
		}
		return actual, lateDetail
	}
	if actual == "" {
		return late, lateDetail
	}
	note := actual
	if actualDetail != "" {
		note += "：" + actualDetail
	}
	return late, lateDetail + "（" + note + "）"
}

// commitStateOnly 把一次求值只当作状态推进写成 skipped(reason)：不带目标、不投递，推进后的规则状态与这条记录同事务写进实例的状态行。
// 决策不是 ok（守门跳过、策略池全员没通过）时不写状态行，只记 skipped，原因码按 lateSkipReason 定。
func (h *Handler) commitStateOnly(ctx context.Context, p *periodContext, decision engine.Decision, loaded input.Loaded, reason, detail string) error {
	if decision.Status != engine.StatusOK {
		// 求值出的跳过：原因与摘要里的说明都带上（要人工处理的原因保留自己的原因码，详见 lateSkipReason）。
		if decision.Summary.Pool != nil && len(p.memberResults) == 0 {
			p.memberResults = make([]pool.MemberResult, 0, len(decision.Summary.Pool.Members))
			for _, member := range decision.Summary.Pool.Members {
				p.memberResults = append(p.memberResults, pool.MemberResult{ID: member.ID, Reason: member.Reason, Detail: member.Detail})
			}
		}
		lateReason, lateDetail := lateSkipReason(reason, detail, decision.SkipReason, strings.Join(decision.Summary.Notes, "；"))
		return h.commitSkipped(ctx, p, lateReason, lateDetail)
	}
	// 这一期确实求值出了新状态，要随记录写进状态行：先序列化，再把决策转成 skipped（buildResult 对 skipped 的决策不写状态行）。
	state, err := json.Marshal(decision.State)
	if err != nil {
		return h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
	}
	degraded := degradedMembers(decision)
	decision.Status, decision.SkipReason, decision.Targets = engine.StatusSkipped, reason, nil
	result, _, _, err := h.buildResult(ctx, p, decision, loaded)
	if err != nil {
		return h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
	}
	record := p.input
	record.Detail = detail
	if result.InputJSON, err = json.Marshal(record); err != nil {
		return err
	}
	return h.commitSkippedResult(ctx, p, result, state, reason, detail, degraded)
}

// buildResult 把决策转成存储行与求值之后的规则状态（随结果同事务写进实例的状态行）；ok 且绑定账户的结果携带目标事件。
// 跳过的决策不返回状态（状态与状态行所在的期都不动）。
func (h *Handler) buildResult(ctx context.Context, p *periodContext, decision engine.Decision, loaded input.Loaded) (store.Result, []store.ResultItem, json.RawMessage, error) {
	resultID, err := store.NewID()
	if err != nil {
		return store.Result{}, nil, nil, err
	}
	targets, targetsJSON, err := EncodeTargets(decision.Targets)
	if err != nil {
		return store.Result{}, nil, nil, err
	}
	// 跳过的期不写状态行：这类决策的状态是原样沿用的上期状态（规则状态里的入场序号、池的成员账本与 last_bar_index 都还停在更早那一期），
	// 把状态行的期推进到本期会让停用后重开的续预热从这一期之后起算，漏掉中间那些 View 里已经补齐的真实周期。
	// 只有把原本 ok 的迟到/追赶结果转成 skipped 的 commitStateOnly 才写状态行，它自己序列化推进后的状态。
	var states json.RawMessage
	if decision.Status != engine.StatusSkipped {
		if states, err = json.Marshal(decision.State); err != nil {
			return store.Result{}, nil, nil, err
		}
	}
	summary, err := EncodeSummary(decision.Summary, loaded.Sets.Notes)
	if err != nil {
		return store.Result{}, nil, nil, err
	}
	record := p.input
	record.Detail = ""
	inputJSON, err := json.Marshal(record)
	if err != nil {
		return store.Result{}, nil, nil, err
	}
	now := h.now()
	result := store.Result{
		ResultID: resultID, InstanceID: p.instance.InstanceID, SessionID: p.runtime.sessionID,
		BarEndTime: p.boundary.BarEnd, ValidUntil: p.validUntil, Status: decision.Status, SkipReason: decision.SkipReason,
		InputJSON: inputJSON, TargetsJSON: targetsJSON, SummaryJSON: summary, PublishStatus: store.PublishNone, CreatedAt: now,
	}
	if decision.Status == engine.StatusOK && p.instance.LogicalAccountID != nil {
		event, err := MarshalTargetEvent(ctx, p.instance, result, p.runtime.sessionStartedAt, targets, p.shadow)
		if err != nil {
			return store.Result{}, nil, nil, err
		}
		result.EventData = event
		result.PublishStatus = store.PublishPending
	}
	if decision.Status == engine.StatusSkipped {
		result.TargetsJSON = json.RawMessage(`[]`)
	}
	return result, ResultItems(decision.Items), states, nil
}

// commitSkipped 写入一条没有求值的 skipped 记录，规则状态不动；实例已停用时视为无事可做。
func (h *Handler) commitSkipped(ctx context.Context, p *periodContext, reason, detail string) error {
	if p.runtime == nil || p.runtime.sessionID == "" {
		return nil
	}
	resultID, err := store.NewID()
	if err != nil {
		return err
	}
	record := p.input
	record.Detail = detail
	inputJSON, err := json.Marshal(record)
	if err != nil {
		return err
	}
	summary, degraded, err := h.carriedSummary(ctx, p, reason, detail)
	if err != nil {
		return err
	}
	result := store.Result{
		ResultID: resultID, InstanceID: p.instance.InstanceID, SessionID: p.runtime.sessionID,
		BarEndTime: p.boundary.BarEnd, ValidUntil: p.validUntil, Status: store.StatusSkipped, SkipReason: reason,
		InputJSON: inputJSON, TargetsJSON: json.RawMessage(`[]`), SummaryJSON: summary,
		PublishStatus: store.PublishNone, CreatedAt: h.now(),
	}
	return h.commitSkippedResult(ctx, p, result, nil, reason, detail, degraded)
}

// commitSkippedResult 写入已构造好的 skipped 记录；state 非空时是求值推进后的规则状态，同事务写入。实例已停用时视为无事可做。
func (h *Handler) commitSkippedResult(ctx context.Context, p *periodContext, result store.Result, state json.RawMessage, reason, detail string, degraded []string) error {
	_, created, err := h.Store.CommitResult(ctx, store.CommitRequest{Result: result, State: state, ClearState: p.clearState && len(state) == 0, Now: h.now()})
	if err != nil {
		if errors.Is(err, store.ErrResultInstanceNotActive) {
			return nil
		}
		if store.IsPermanentWriteError(err) {
			// 连兜底的 skipped 也写不进去：重投不会成功，记错误日志并把这一期记成实例的失败后确认，不能无限重投。
			if h.firstDrop(p.eventID, p.instance.InstanceID) {
				h.logf(ctx, "实例 %s 周期 %s 的 skipped(%s) 记录无法写入，放弃本期：%v", p.instance.InstanceID, p.boundary.BarEnd.Format(time.RFC3339), reason, err)
				h.observe(ctx, p.instance, p.input.Bar, p.boundary.StorageStart, p.boundary.BarEnd, store.StatusSkipped, upstream.SkipConfigError)
			}
			return nil
		}
		return fmt.Errorf("写入 skipped(%s) 记录：%w", reason, err)
	}
	if created {
		h.observe(ctx, p.instance, p.input.Bar, p.boundary.StorageStart, p.boundary.BarEnd, store.StatusSkipped, reason)
		h.updateHealth(ctx, p.instance.InstanceID, p.runtime.sessionID, store.StatusSkipped, reason, degraded)
		h.logf(withResultID(ctx, result.ResultID), "实例 %s 周期 %s 跳过（%s）：%s", p.instance.InstanceID, p.boundary.BarEnd.Format(time.RFC3339), reason, detail)
	}
	return nil
}

// degradingReasons 是需要人工处理的跳过原因（重新启用、修复 View 或补数据）：实例标记 degraded，下一个 ok 周期恢复。
// factor_changed 表示绑定的因子定义已变，只有重新启用才能恢复。
var degradingReasons = map[string]bool{
	upstream.SkipConfigError:         true,
	upstream.SkipHistoryInsufficient: true,
	upstream.SkipAmbiguousSeries:     true,
	readiness.ReasonFactorChanged:    true,
}

// updateHealth 按本期结果更新实例健康：ok 恢复 degraded，需要人工处理的跳过原因标记 degraded。
// 策略池里只要有成员带这类原因（degraded 不为空），不论池本期是否出 ok 都标记 degraded、也不执行 ok 周期的健康恢复，
// 否则池照常出 ok 又会把实例恢复成正常，成员的故障就看不见了，实例状态还会在两者之间来回跳。只作用于仍以该会话启用的实例。
func (h *Handler) updateHealth(ctx context.Context, instanceID, sessionID, status, reason string, degraded []string) {
	switch {
	case len(degraded) > 0:
		_ = h.Store.MarkInstanceDegraded(ctx, instanceID, sessionID, h.now())
	case status == engine.StatusOK:
		_ = h.Store.RecoverInstanceHealth(ctx, instanceID, sessionID, h.now())
	case degradingReasons[reason]:
		_ = h.Store.MarkInstanceDegraded(ctx, instanceID, sessionID, h.now())
	}
}

func (h *Handler) observe(ctx context.Context, instance store.Instance, bar string, barStart, barEnd time.Time, result, reason string) {
	if h.Observer != nil {
		h.Observer.ObservePeriod(ctx, instance, bar, barStart, barEnd, result, reason)
	}
}

// logTiming 记录一期的分段耗时。“就绪等待”是 View 数据就绪到本实例开始处理（含排队与事件投递），
// “K 线至就绪”是 K 线结束到 View 数据就绪（上游因子计算、写入与 View 刷新）。
func (h *Handler) logTiming(ctx context.Context, p *periodContext, payload *eventpb.ViewDataReady, status string, steps []input.Step) {
	var wait, upstream time.Duration
	if ready := payload.GetReadyAt(); ready > 0 {
		readyAt := time.UnixMilli(ready)
		wait = p.timing.start.Sub(readyAt)
		upstream = readyAt.Sub(p.boundary.BarEnd)
	}
	var detail []string
	for _, step := range steps {
		detail = append(detail, fmt.Sprintf("%s %s", step.Name, step.Took.Round(time.Millisecond)))
	}
	h.logf(ctx, "实例 %s 周期 %s %s 耗时：K线至就绪=%s 就绪等待=%s 读取=%s（%s） 求值=%s（上期结果 %s，状态解析 %s，规则 %s） 提交=%s 本期处理=%s 总计=%s",
		p.instance.InstanceID, p.boundary.BarEnd.Format(time.RFC3339), status,
		upstream.Round(time.Millisecond), wait.Round(time.Millisecond), p.timing.load.Round(time.Millisecond), strings.Join(detail, "，"),
		p.timing.eval.Round(time.Millisecond), p.timing.evalLatest.Round(time.Millisecond), p.timing.evalDecode.Round(time.Millisecond),
		p.timing.evalRun.Round(time.Millisecond), p.timing.commit.Round(time.Millisecond),
		h.now().Sub(p.timing.start).Round(time.Millisecond), h.now().Sub(p.boundary.BarEnd).Round(time.Millisecond))
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *Handler) budget() int {
	if h.AttemptBudget > 0 {
		return h.AttemptBudget
	}
	return DefaultAttemptBudget
}

func (h *Handler) logf(ctx context.Context, format string, args ...any) {
	if h.Logf != nil {
		h.Logf(ctx, format, args...)
	}
}

// withResultID 给结果落库之后的日志加上 result_id 字段：克隆这条消息、换上加了字段的 logger，不改原来那条消息的 logger。
func withResultID(ctx context.Context, resultID string) context.Context {
	ctx, msg := codec.WithCloneMessage(ctx)
	logger, ok := msg.Logger().(log.Logger)
	if !ok || logger == nil {
		logger = log.GetDefaultLogger()
	}
	msg.WithLogger(logger.With(log.Field{Key: "result_id", Value: resultID}))
	return ctx
}

// eventUniverse 返回事件的标的名单。ViewDataReady 总是携带名单，protobuf 解码会把空列表变成 nil，
// 这里改回空列表：空名单表示本期没有任何标的，按 no_data 跳过，而不是退化为数据集的全部标的。
func eventUniverse(payload *eventpb.ViewDataReady) []string {
	if universe := payload.GetUniverseSubjectIds(); universe != nil {
		return universe
	}
	return []string{}
}

func advance(calendar, bar string, at time.Time, n int) (time.Time, error) {
	return period.AdvanceBarEnd(calendar, bar, at, n)
}

// CatchupProgress 是实例的恢复追赶进度：已处理（含追赶期间只记录的周期）到哪一根，最新已收盘的是哪一根。
type CatchupProgress struct {
	// Latest 是实例已处理到的最后一根（BarEnd），没有记录为零；Expected 是 now 之前最近一根已收盘的 bar。
	Latest, Expected time.Time
	// SessionStart 是实例当前会话的开始时刻。
	SessionStart time.Time
}

// CaughtUp 报告实例已处理到最新已收盘的 bar（含追赶期间只记录的周期）。
// 最新已收盘的 bar 在会话开始之前收盘时（比如收盘后才启用，下一期要等下个交易日），实例还没有任何应处理的期，也算追平。
func (p CatchupProgress) CaughtUp() bool {
	if p.Expected.IsZero() {
		return false
	}
	return p.Expected.Before(p.SessionStart) || !p.Latest.Before(p.Expected)
}

// CatchupProgress 读取实例的追赶进度。追赶期间到达的因子完成事件都会作为 skipped(catchup) 记录下来，
// 所以「已处理到最新已收盘的 bar」同时说明：输入因子已追平、策略自己的消费也没有积压，相邻周期的版本记录已补齐。
// grace 是采集与因子计算的宽限：最新一根刚收盘时因子结果还在路上，不把它算进追赶目标。
func (h *Handler) CatchupProgress(ctx context.Context, instanceID string, now time.Time, grace time.Duration) (CatchupProgress, error) {
	instance, err := h.Store.GetInstance(ctx, instanceID)
	if err != nil {
		return CatchupProgress{}, err
	}
	h.mu.Lock()
	if h.programs == nil {
		h.programs = make(map[string]*runtime)
	}
	rt, rtErr := h.runtimeFor(ctx, instance)
	var warmErr error
	if rtErr == nil {
		warmErr = h.refreshWarm(ctx, rt)
	}
	h.mu.Unlock()
	if warmErr != nil {
		return CatchupProgress{}, warmErr
	}
	var skip *upstream.SkipError
	if rtErr != nil && !errors.As(rtErr, &skip) {
		return CatchupProgress{}, rtErr
	}
	if rt == nil || rt.resolved.Bar == "" || rt.sessionID == "" {
		return CatchupProgress{}, errors.New("实例的绑定快照无法解析")
	}
	closed, err := period.ClosedPeriod(rt.resolved.Calendar, rt.resolved.Bar, now.Add(-grace))
	if err != nil {
		return CatchupProgress{}, err
	}
	out := CatchupProgress{Expected: closed.BarEnd, SessionStart: time.UnixMilli(rt.sessionStartedAt).UTC()}
	latest, has, err := h.Store.LatestProcessed(ctx, instanceID, rt.sessionID)
	if err != nil {
		return CatchupProgress{}, err
	}
	// 策略池预热推进过的期也算已处理（预热终点之前的事件被去重，不会再有记录）。
	out.Latest = processedThrough(rt, latest, has)
	return out, nil
}
