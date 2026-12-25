package stream

import (
	"context"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	backoffMin = time.Second
	backoffMax = 30 * time.Second
	// defaultRotateLead 是在交易所强制断开之前多久主动轮换。
	defaultRotateLead = 30 * time.Minute
	// rotationConfirm 是轮换时等待新连接收到第一条消息的时间。
	rotationConfirm       = 30 * time.Second
	defaultStreamsPerConn = 1000
	// backoffResetAfter 是连接要稳定多久，重连退避才回到最小值：连上即断时退避继续增长。
	backoffResetAfter = time.Minute
)

// ConnStatus 是一条连接（分片）的状态。
type ConnStatus struct {
	Group       string
	Streams     int
	Subscribed  bool
	Endpoint    string
	LastMessage time.Time
	Reconnects  int64
	Rejected    int
}

// ManagerOptions 调整连接管理的时间参数（测试用小值）。
type ManagerOptions struct {
	Resolve    Resolver
	RotateLead time.Duration
	// RotationWindow 判断此刻是否允许主动轮换：默认避开整点前后，只在分钟第 20～40 秒。
	RotationWindow func(time.Time) bool
	CheckInterval  time.Duration
	OnReconnect    func(group string)
	// MaxConnAge 覆盖来源声明的连接寿命（测试用）。
	MaxConnAge time.Duration
	// RotationConfirm 是轮换时等待新连接收到行情的时间（默认 30 秒，测试用小值）。
	RotationConfirm time.Duration
}

// DefaultRotationWindow 是默认的轮换窗口：非整点前后（:59、:00 之外），分钟第 20～40 秒。
func DefaultRotationWindow(now time.Time) bool {
	now = now.UTC()
	if now.Minute() == 59 || now.Minute() == 0 {
		return false
	}
	return now.Second() >= 20 && now.Second() <= 40
}

// ConnManager 管理一个来源的全部连接：按流数分片、各频率分连接、差量订阅、退避重连与端点轮换、寿命前主动轮换。
type ConnManager struct {
	source  Source
	onEvent func(Event)
	opts    ManagerOptions
	pace    *pacer
	dials   *dialBudget

	mu     sync.Mutex
	slots  []*connSlot
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type connSlot struct {
	group   string
	streams map[string]struct{}
	// wake 通知监管协程有订阅变化。
	wake chan struct{}

	mu         sync.Mutex
	conn       *Conn
	subscribed map[string]struct{}
	rejected   map[string]string
	reconnects int64
	endpoint   int
	retired    bool
}

// NewConnManager 构造连接管理器；onEvent 在连接的读协程里调用，必须很快返回（只投递到 Gate 的消息通道）。
func NewConnManager(source Source, onEvent func(Event), opts ManagerOptions) *ConnManager {
	if opts.RotateLead <= 0 {
		opts.RotateLead = defaultRotateLead
	}
	if opts.RotationWindow == nil {
		opts.RotationWindow = DefaultRotationWindow
	}
	if opts.CheckInterval <= 0 {
		opts.CheckInterval = time.Second
	}
	if opts.RotationConfirm <= 0 {
		opts.RotationConfirm = rotationConfirm
	}
	limits := source.Limits()
	return &ConnManager{source: source, onEvent: onEvent, opts: opts, pace: newPacer(limits.MessagesPerSecond), dials: newDialBudget(limits.ConnectsPerWindow, limits.ConnectWindow)}
}

// Start 启动管理器；Close 停止全部连接。
func (m *ConnManager) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ctx, m.cancel = context.WithCancel(ctx)
}

// Close 关闭全部连接并等待监管协程退出。
func (m *ConnManager) Close() {
	m.mu.Lock()
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// market 是日志里的行情市场键（如 okx-swap）：同品种的币安、OKX 连接靠它区分。
func (m *ConnManager) market() string {
	return marketfetch.MarketKey(m.source.Key().ProviderID, m.source.MarketType())
}

func (m *ConnManager) streamsPerConn() int {
	if limit := m.source.Limits().StreamsPerConn; limit > 0 {
		return min(limit, defaultStreamsPerConn)
	}
	return defaultStreamsPerConn
}

// Apply 设置期望订阅：分组（频率）→ 流。已在某个分片里的流留在原分片，新增的流填入有空位的分片，没有空位就新开分片；
// 不再需要的流退订，空的分片关闭。
func (m *ConnManager) Apply(desired map[string][]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil {
		return
	}
	capacity := m.streamsPerConn()
	want := map[string]map[string]struct{}{}
	for group, streams := range desired {
		set := map[string]struct{}{}
		for _, stream := range streams {
			set[stream] = struct{}{}
		}
		if len(set) > 0 {
			want[group] = set
		}
	}
	var kept []*connSlot
	for _, slot := range m.slots {
		set := want[slot.group]
		slot.mu.Lock()
		next := map[string]struct{}{}
		for stream := range slot.streams {
			if _, ok := set[stream]; ok {
				next[stream] = struct{}{}
				delete(set, stream)
			}
		}
		slot.streams = next
		empty := len(next) == 0
		if empty {
			slot.retired = true
		}
		slot.mu.Unlock()
		notify(slot.wake)
		if !empty {
			kept = append(kept, slot)
		}
	}
	m.slots = kept
	groups := make([]string, 0, len(want))
	for group := range want {
		groups = append(groups, group)
	}
	sort.Strings(groups)
	for _, group := range groups {
		rest := make([]string, 0, len(want[group]))
		for stream := range want[group] {
			rest = append(rest, stream)
		}
		sort.Strings(rest)
		for _, slot := range m.slots {
			if slot.group != group || len(rest) == 0 {
				continue
			}
			slot.mu.Lock()
			for len(rest) > 0 && len(slot.streams) < capacity {
				slot.streams[rest[0]] = struct{}{}
				rest = rest[1:]
			}
			slot.mu.Unlock()
			notify(slot.wake)
		}
		for len(rest) > 0 {
			slot := &connSlot{group: group, streams: map[string]struct{}{}, wake: make(chan struct{}, 1), subscribed: map[string]struct{}{}, rejected: map[string]string{}}
			for len(rest) > 0 && len(slot.streams) < capacity {
				slot.streams[rest[0]] = struct{}{}
				rest = rest[1:]
			}
			m.slots = append(m.slots, slot)
			m.wg.Add(1)
			go m.supervise(slot)
		}
	}
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Ready 判断全部分片都已连上并订阅完成。
func (m *ConnManager) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, slot := range m.slots {
		slot.mu.Lock()
		ready := slot.conn != nil && len(slot.subscribed)+len(slot.rejected) >= len(slot.streams)
		slot.mu.Unlock()
		if !ready {
			return false
		}
	}
	return true
}

// Status 返回各分片的状态。
func (m *ConnManager) Status() []ConnStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]ConnStatus, 0, len(m.slots))
	for _, slot := range m.slots {
		slot.mu.Lock()
		status := ConnStatus{Group: slot.group, Streams: len(slot.streams), Reconnects: slot.reconnects, Rejected: len(slot.rejected)}
		if slot.conn != nil {
			status.Endpoint = slot.conn.endpoint
			status.LastMessage = slot.conn.LastMessage()
			status.Subscribed = len(slot.subscribed)+len(slot.rejected) >= len(slot.streams)
		}
		slot.mu.Unlock()
		result = append(result, status)
	}
	return result
}

func (m *ConnManager) dial(ctx context.Context, slot *connSlot) (*Conn, error) {
	endpoints := m.source.Endpoints()
	slot.mu.Lock()
	index := slot.endpoint % max(len(endpoints), 1)
	slot.mu.Unlock()
	// 首次连接、重连与主动轮换共用来源的建连限额（各分片共享）。
	if err := m.dials.wait(ctx); err != nil {
		return nil, err
	}
	conn, err := dialConn(ctx, m.source, endpoints[index], m.opts.Resolve, m.pace, m.onEvent)
	if err != nil {
		slot.mu.Lock()
		slot.endpoint++
		slot.mu.Unlock()
	}
	return conn, err
}

// supervise 维持一个分片的连接：断线退避重连（按端点轮换），订阅随期望变化做差量，寿命将到时在窗口内主动轮换。
func (m *ConnManager) supervise(slot *connSlot) {
	defer m.wg.Done()
	ctx := m.ctx
	backoff := backoffMin
	for {
		slot.mu.Lock()
		retired := slot.retired
		slot.mu.Unlock()
		if retired || ctx.Err() != nil {
			m.detach(slot)
			return
		}
		conn, err := m.dial(ctx, slot)
		if err != nil {
			log.Warnf("stream %s/%s dial failed: %v", m.market(), slot.group, err)
			if !sleepCtx(ctx, jitter(backoff)) {
				return
			}
			backoff = min(backoff*2, backoffMax)
			continue
		}
		slot.mu.Lock()
		slot.conn, slot.subscribed, slot.rejected = conn, map[string]struct{}{}, map[string]string{}
		slot.mu.Unlock()
		if err := m.sync(ctx, slot, conn); err != nil {
			log.Warnf("stream %s/%s subscribe failed: %v", m.market(), slot.group, err)
			conn.Close()
			// 连上了但订阅被拒同样要减速：建连额度由全部分片共用，一个分片一直被拒会把额度用光，其他分片断线后也连不上。
			backoff = min(backoff*2, backoffMax)
		} else {
			served := time.Now()
			m.serve(ctx, slot, conn)
			if time.Since(served) >= backoffResetAfter {
				backoff = backoffMin
			} else {
				backoff = min(backoff*2, backoffMax)
			}
		}
		slot.mu.Lock()
		if slot.conn == conn {
			slot.conn = nil
		}
		retired = slot.retired
		if !retired && ctx.Err() == nil {
			slot.reconnects++
		}
		slot.mu.Unlock()
		if !retired && ctx.Err() == nil && m.opts.OnReconnect != nil {
			m.opts.OnReconnect(slot.group)
		}
		if retired || ctx.Err() != nil {
			continue
		}
		if !sleepCtx(ctx, jitter(backoff)) {
			return
		}
	}
}

func (m *ConnManager) detach(slot *connSlot) {
	slot.mu.Lock()
	conn := slot.conn
	slot.conn = nil
	slot.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
}

// serve 在连接存活期间处理订阅变化与主动轮换；返回时连接已关闭或被替换。
func (m *ConnManager) serve(ctx context.Context, slot *connSlot, conn *Conn) {
	ticker := time.NewTicker(m.opts.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			conn.Close()
			return
		case <-conn.Done():
			return
		case <-slot.wake:
			slot.mu.Lock()
			retired := slot.retired
			slot.mu.Unlock()
			if retired {
				conn.Close()
				return
			}
			if err := m.sync(ctx, slot, conn); err != nil {
				log.Warnf("stream %s/%s resubscribe failed: %v", m.market(), slot.group, err)
				conn.Close()
				return
			}
		case <-ticker.C:
			maxAge := m.source.Limits().MaxConnAge
			if m.opts.MaxConnAge > 0 {
				maxAge = m.opts.MaxConnAge
			}
			now := time.Now()
			if maxAge > 0 && conn.Age(now) >= maxAge-m.opts.RotateLead && m.opts.RotationWindow(now) {
				if next := m.rotate(ctx, slot); next != nil {
					conn.Close()
					conn = next
				}
			}
		}
	}
}

// rotate 新建一条连接、订阅同一组流、收到消息后再替换旧连接；轮换期间两条连接的事件都交给 Gate，由 Gate 去重。
// 新连接上新被拒的流（期间下架等）照常记成被拒、不中止轮换：它在旧连接上也收不到数据，而交易所不一定到寿命就断开
// 旧连接（OKX 就不断），中止了会在轮换窗口里反复新建连接重订。
func (m *ConnManager) rotate(ctx context.Context, slot *connSlot) *Conn {
	next, err := m.dial(ctx, slot)
	if err != nil {
		log.Warnf("stream %s/%s rotation dial failed: %v", m.market(), slot.group, err)
		return nil
	}
	streams := slot.snapshot()
	rejected, err := next.Subscribe(ctx, streams)
	if err != nil {
		next.Close()
		return nil
	}
	// 订阅回执不算：要收到行情事件才确认新连接可用。
	deadline := time.Now().Add(m.opts.RotationConfirm)
	for next.DataMessages() == 0 && time.Now().Before(deadline) {
		if !sleepCtx(ctx, 50*time.Millisecond) {
			next.Close()
			return nil
		}
	}
	if next.DataMessages() == 0 {
		log.Warnf("stream %s/%s rotation aborted: no market data on the new connection", m.market(), slot.group)
		next.Close()
		return nil
	}
	slot.mu.Lock()
	newlyRejected := 0
	for stream := range rejected {
		if _, before := slot.rejected[stream]; !before {
			newlyRejected++
		}
	}
	slot.conn = next
	slot.subscribed = map[string]struct{}{}
	for _, stream := range streams {
		if _, bad := rejected[stream]; !bad {
			slot.subscribed[stream] = struct{}{}
		}
	}
	slot.rejected = rejected
	slot.mu.Unlock()
	if newlyRejected > 0 {
		log.Warnf("stream %s/%s rejected streams=%d on the rotated connection", m.market(), slot.group, newlyRejected)
	}
	log.Infof("stream %s/%s rotated connection streams=%d", m.market(), slot.group, len(streams))
	return next
}

func (s *connSlot) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	streams := make([]string, 0, len(s.streams))
	for stream := range s.streams {
		streams = append(streams, stream)
	}
	sort.Strings(streams)
	return streams
}

// sync 让连接上的订阅与分片的期望一致：退订多余的、订阅缺的。被交易所拒绝的流不在这里重订（每次唤醒都重订会耗光
// 交易所按连接计的订阅额度），只在重连（清空被拒记录）与主动轮换时重试；已不在分片期望里的被拒记录一并删掉，
// 这样移出再加回的流会重新订阅。
func (m *ConnManager) sync(ctx context.Context, slot *connSlot, conn *Conn) error {
	slot.mu.Lock()
	var add, remove []string
	for stream := range slot.rejected {
		if _, ok := slot.streams[stream]; !ok {
			delete(slot.rejected, stream)
		}
	}
	for stream := range slot.streams {
		_, subscribed := slot.subscribed[stream]
		_, rejected := slot.rejected[stream]
		if !subscribed && !rejected {
			add = append(add, stream)
		}
	}
	for stream := range slot.subscribed {
		if _, ok := slot.streams[stream]; !ok {
			remove = append(remove, stream)
		}
	}
	slot.mu.Unlock()
	sort.Strings(add)
	sort.Strings(remove)
	if len(remove) > 0 {
		if err := conn.Unsubscribe(ctx, remove); err != nil {
			return err
		}
		slot.mu.Lock()
		for _, stream := range remove {
			delete(slot.subscribed, stream)
		}
		slot.mu.Unlock()
	}
	if len(add) == 0 {
		return nil
	}
	rejected, err := conn.Subscribe(ctx, add)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	for _, stream := range add {
		if reason, bad := rejected[stream]; bad {
			slot.rejected[stream] = reason
			continue
		}
		if err == nil {
			slot.subscribed[stream] = struct{}{}
			delete(slot.rejected, stream)
		}
	}
	if len(rejected) > 0 {
		log.Warnf("stream %s/%s rejected streams=%d", m.market(), slot.group, len(rejected))
	}
	return err
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

// dialBudget 是来源的建连限额：每 window 最多 limit 次建连（滑动窗口），超出时等到最早一次滑出窗口。
type dialBudget struct {
	limit  int
	window time.Duration
	mu     sync.Mutex
	recent []time.Time
	now    func() time.Time
}

func newDialBudget(limit int, window time.Duration) *dialBudget {
	return &dialBudget{limit: limit, window: window, now: time.Now}
}

func (b *dialBudget) wait(ctx context.Context) error {
	if b == nil || b.limit <= 0 || b.window <= 0 {
		return nil
	}
	for {
		b.mu.Lock()
		now := b.now()
		kept := b.recent[:0]
		for _, at := range b.recent {
			if now.Sub(at) < b.window {
				kept = append(kept, at)
			}
		}
		b.recent = kept
		if len(b.recent) < b.limit {
			b.recent = append(b.recent, now)
			b.mu.Unlock()
			return nil
		}
		wait := b.window - now.Sub(b.recent[0])
		b.mu.Unlock()
		log.Warnf("stream dial budget exhausted (%d per %s), waiting %s", b.limit, b.window, wait.Truncate(time.Millisecond))
		if !sleepCtx(ctx, wait) {
			return ctx.Err()
		}
	}
}
