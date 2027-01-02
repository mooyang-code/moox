package klinecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/model"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"golang.org/x/time/rate"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	// DefaultMaxInFlight 是每个空间同时执行的补采分块数上限，与补采函数的预留并发一致（SCF 执行端由平台硬性限制）。
	DefaultMaxInFlight = 5
	// LocalMaxInFlight 是全部数据集都用本地执行端（collector-stream）补采的空间的并发上限：不受 SCF 预留并发限制，
	// 只受行情源 REST 限频约束（补采分块很小，权重低）。
	LocalMaxInFlight = 12
	// MaxChunkBars 是一个分块最多拉取的 K 线数。
	MaxChunkBars = 1000
	// MaxChunksPerJob 防止一次作业展开出无法完成的分块数。
	MaxChunksPerJob = 20000
	// autoScanInterval 是自动补采的扫描间隔；autoScanOverlap 是每次扫描向前重叠的时间。
	// 高频小窗口：每次只检查最近几分钟，请求量小、链路占用短，缺口也能很快发现。
	autoScanInterval = 5 * time.Minute
	autoScanOverlap  = 5 * time.Minute
	// autoScanOffset 把扫描错开到每个 5 分钟槽开始后 2 分 30 秒之后，避开整点、整 5 分钟与每分钟开头的采集高峰。
	autoScanOffset = 150 * time.Second
	// autoScanWindow 是一次扫描单个数据集的最大跨度（落后时分多次追赶）：窗口过大（例如 24 小时的 1 分钟线约
	// 70 万行）会在公网链路上持续数分钟占满带宽，拖慢同一时段的策略与事件投递，读超时又使水位无法推进、
	// 下一轮重复同样的大扫描。
	autoScanWindow = time.Hour
	// autoMaxChunks 是一次自动补采作业的分块上限，必须大于最大数据集的标的数：同一根 K 线整体缺失时缺口集中在一个时刻，
	// 对半缩小时间窗口分不开，上限小于标的数会让这个数据集的自动补采永久卡在这一根（全市场 A 股约 5900 只）。
	autoMaxChunks     = MaxChunksPerJob
	maxChunkAttempts  = 5
	chunkInvokeLimit  = 90 * time.Second
	chunkSafetyMargin = 30 * time.Second
	// missingRecheckDelay 是补缺口的分块复查仍缺、退回之后到下一次执行至少隔开的时间：连续两次缺的一样会写进永久的
	// 行情源缺失，两次只隔几秒时分不清来源确实没有还是晚出数、暂时没有（见 claimChunksFromJob）。
	// 取 3 分钟：各市场的行情源在收盘后 0.5～6 秒内给出定稿值，允许迟到是 15～90 秒，自动扫描在槽内 2 分 30 秒扫，
	// 首次补采约在收盘后 3 分钟，再隔 3 分钟复查时距收盘已 6～7 分钟、跨过了一整根 5m，足以区分上游晚出数与来源确实不出这根；
	// 再长（例如 15 分钟）会让作业一直不结束，同一数据集的自动扫描跟着跳过好几个槽，巡检落后超过告警线。
	missingRecheckDelay = 3 * time.Minute
)

// JobRequest 是补采作业的范围。
type JobRequest struct {
	SpaceID   string
	DatasetID string
	SubjectID string
	// Subjects 非空时只补这些标的（资金费更正按根合并多标的作业时使用）；与 SubjectID 同时给出时取交集。
	Subjects []string
	From     time.Time
	To       time.Time
	// IncludeOpenBar 见 Request.IncludeOpenBar：恢复追赶的范围从暂停那一刻开始，要包含当时正在走的那根 K 线。
	IncludeOpenBar bool
	// Force 为 true 时不检查缺口，范围内应有的 K 线全部重拉。
	Force bool
	// Watermark 非空表示这是自动补采作业：作业成功后才把该数据集的扫描水位推进到 To。
	Watermark *WatermarkTarget
	// Avoid 是作业的避让频率（规范写法；空表示豁免），见 store.BackfillJob.Avoid。
	Avoid string
}

// WatermarkTarget 标识自动补采作业成功后要推进水位的数据集与频率。
type WatermarkTarget struct {
	DatasetID string
	Frequency string
}

// BackfillStore 是补采需要的持久化接口，由 *store.BackfillRepository 实现。
type BackfillStore interface {
	CreateJob(context.Context, store.BackfillJob, []store.BackfillChunk) error
	GetJob(context.Context, string) (*store.BackfillJob, []store.BackfillChunk, error)
	ActiveJobs(context.Context, string) ([]store.BackfillJob, error)
	ActiveChunkTargets(context.Context, string, string) ([]store.BackfillChunkTarget, error)
	ListJobs(context.Context, string, store.BackfillJobFilter, int, int) ([]store.BackfillJob, int64, error)
	SetJobStatus(context.Context, string, string, string) error
	CancelJob(context.Context, string) error
	RetryJob(context.Context, string) (int, error)
	ClaimChunks(context.Context, string, int, time.Time, time.Time) ([]store.BackfillChunk, error)
	InFlightChunks(context.Context, string) (int, error)
	FinishChunk(context.Context, int64, int, string, int, string) error
	FinishChunkWithoutNotice(context.Context, int64, int, string, int, string) error
	RequeueChunk(context.Context, int64, int, string, string) error
	RenewChunk(context.Context, int64, int, time.Time) error
	ReleaseChunk(context.Context, int64, int, time.Time) error
	ChunkStatusCounts(context.Context, string) (map[string]int, error)
	ChunkStatusCountsOf(context.Context, []string) (map[string]map[string]int, error)
	Watermark(context.Context, string, string, string) (time.Time, error)
	SetWatermark(context.Context, string, string, string, time.Time) error
	AddAbsences(context.Context, []store.SourceAbsence) error
	AbsencesIn(context.Context, string, string, string, []string, time.Time, time.Time) ([]store.SourceAbsence, error)
	ClearAbsences(context.Context, string, string, string) (int64, error)
	// 历史补齐：记录、按作业集合统计在途分块。
	HistorySeeds(context.Context, string, bool) ([]store.HistorySeed, error)
	HistorySeedOf(context.Context, string, string, string) (store.HistorySeed, bool, error)
	CreateHistorySeed(context.Context, store.HistorySeed) (bool, error)
	UpdateHistorySeed(context.Context, store.HistorySeed, ...string) (bool, error)
	RetryHistorySeed(context.Context, string, string, string, []string, bool) (bool, error)
	MarkHistorySeedReleased(context.Context, string, string, string, time.Time) (bool, error)
	InFlightChunksByJob(context.Context, []string) (map[string]int, error)
}

// RouteSource 由当前的采集任务给出补采数据集（某个频率）用的来源、拉取参数与输出字段，由 *fetchplan.BackfillRoutes 实现。
// 返回的计划只用 Market、Fetch 与 Datasets 里这个数据集的输出字段；没有写这个数据集的任务（已删除）时 found 为假。
type RouteSource interface {
	BackfillRoute(ctx context.Context, spaceID, datasetID, frequency string) (plan *marketfetch.Plan, found bool, err error)
}

// KlineTaskSource 返回空间的 K 线采集任务（用于资金费更正处理按启用状态、采集方式与输出字段筛选任务）。
type KlineTaskSource interface {
	ListKline(ctx context.Context, spaceID, datasetID string) ([]domain.CollectionTask, error)
}

// FunctionProvider 给出补采函数的地域，并保证函数存在、返回函数名。
type FunctionProvider interface {
	// BackfillRegion 是市场平时补采（补缺口、强制重拉）用的地域，市场没有配云函数地域时 ok 为假。
	BackfillRegion(marketType string) (string, bool)
	// BackfillRegions 是市场补采函数可用的全部地域（没有配云函数地域时为空）；EnsureBackfillFunctionIn 保证指定地域的补采函数存在。
	// 历史补齐把分块按地域轮流派发：地域不同出口地址不同，按出口 IP 限频的行情源能分摊开。
	BackfillRegions(marketType string) []string
	EnsureBackfillFunctionIn(ctx context.Context, market marketfetch.PlanMarket, region string) (string, error)
}

// Invoker 同步调用补采执行端（云函数或本地执行端）并等它返回。
type Invoker interface {
	Invoke(ctx context.Context, spaceID, functionName string, event map[string]any) (marketfetch.InvocationResult, error)
}

// Backfiller 管理补采作业：展开分块、通过补采函数执行、复查缺口。
type Backfiller struct {
	// Refill 为 true 时，分块执行完立刻补位认领下一块（生产开启）；为 false 时只在调度节拍上认领。
	Refill bool

	Checker *Checker
	Store   BackfillStore
	// Routes 给出补采用的来源与参数（取当前任务）。
	Routes RouteSource
	// Tasks 给出空间的 K 线采集任务（用于资金费更正处理筛选启用的 stream/local 且选了 funding_rate 的任务；为空时退回按时间线活跃数据集推导）。
	Tasks     KlineTaskSource
	Invoker   Invoker
	Functions func(spaceID string) FunctionProvider
	// Executor 返回数据集的补采执行端（scf 或 local），为空时按 scf；Local 是本地执行端（collector-stream 里的 MarketFetchExecutor）。
	Executor func(ctx context.Context, spaceID, datasetID string) (string, error)
	Local    Invoker
	// FunctionConcurrency 是空间每个补采函数的预留并发（平台对超过它的同步调用直接拒绝），为空或返回值不大于 0 用 DefaultMaxInFlight。
	FunctionConcurrency func(spaceID string) int
	// FlushNotices 在补采作业结束后调用：把分块成功时记下的补写通知封存成 event.collector.kline.backfilled
	// （因子据此立即推进连续水位并补算，合成据此重算）。失败只记日志，通知留在库里，由维护轮（合成开启时还有合成的定时器）再封存。
	FlushNotices func(ctx context.Context) error
	// Paused 报告空间是否处于采集暂停；暂停期间不再认领分块（含补位），已在执行的分块自然结束。为空表示不暂停。
	Paused func(ctx context.Context, spaceID string) (bool, error)
	// Seed 是首次接入历史补齐的参数与回调，Enabled 为假时不补。
	Seed SeedOptions
	// BaseCtx 是异步执行分块的上下文（进程生命周期）。
	BaseCtx     context.Context
	MaxInFlight int
	// MaxInFlightFor 非空时按空间决定并发上限（返回值不大于 0 表示用 MaxInFlight / 默认值）。
	MaxInFlightFor func(ctx context.Context, spaceID string) int
	Now            func() time.Time
	// CloseRefetch 非空时启用收市后整天重取（见 RefetchAfterClose）：空间的重取时刻落在 (after, until] 之内时
	// 返回 due 为真和当天整天的范围 [from, to)（K 线开始时刻）。不需要重取的市场返回 due 为假。
	CloseRefetch func(spaceID string, after, until time.Time) (from, to time.Time, due bool, err error)
	// RefetchFrequency 非空时，收市后整天重取只对它返回真的周期提交（市场的数据源声明支持的周期）。
	RefetchFrequency func(spaceID, frequency string) bool
	// Wake 非空时唤醒补采循环（与推送缺期立即补采同一个唤醒）：自动扫描建出作业后立刻认领它的分块，
	// 不等下一分钟的调度节拍。
	Wake func()

	mu       sync.Mutex
	lastScan map[string]time.Time
	// refetchedDay 是每个空间最近一次已提交收市后整天重取的那天（范围起点），只在内存里，防止同一轮里重复提交。
	refetchedDay map[string]time.Time
	workers      workerGroup
	// seedPreparing 是本进程里正在拼作业的补齐（键为 空间|数据集|频率），seedSamples 是各补齐最近的完成分块数采样，用来估计剩余时间；
	// seedFailures 是各补齐连续拼作业失败的次数（只在内存里，进程重启从零算）。
	seedPreparing map[string]bool
	// functionBusy 是各补采函数（键为 空间|市场|地域）正在跑的分块数，补齐、补缺口、强制重拉的分块共用。
	functionBusy map[string]int
	// functionCooldowns 是各补采函数遇行情源断连后的冷却状态，seedPausedUntil 是因冷却暂停的补齐（键为 空间|数据集|频率）下次再试的时刻（见 function_cooldown.go）。
	functionCooldowns map[string]*functionCooldown
	seedPausedUntil   map[string]time.Time
	seedSamples       map[string][]seedSample
	seedFailures      map[string]int
	// seedLimiter、seedLocalLimiter 是补齐写 Storage 的速率限制（按根数计令牌），首次用到时按 Seed 参数创建。
	seedLimiter      *rate.Limiter
	seedLocalLimiter *rate.Limiter
	// tickMu 串行化认领，避免补位与调度节拍同时超出并发上限；seedRound 在多个补齐数据集在途数相同时轮流打破平局。
	tickMu    sync.Mutex
	seedRound int
	// fundingFixMu 串行化资金费更正建作业与在途分块判重，避免并发上报在同一根 K 线上重复建作业。
	fundingFixMu sync.Mutex
	// timelines 按空间增量缓存只读 Timeline，避免每次分块执行都全表反序列化大 JSON。
	timelines timelineCache
	// runningAvoid 是按当前正在运行的策略算出的避让（avoid=auto 的作业用），由 SetRunningAvoid 每分钟刷新；初始为不避让。
	runningAvoid atomic.Pointer[avoidwindow.Spec]
	// avoidWakeAt 是各空间已安排的“避让窗口结束后再认领一次”的时刻（tickMu 保护），同一空间只挂一个定时器。
	avoidWakeAt map[string]time.Time
}

// SetRunningAvoid 记下按正在运行的策略算出的避让，avoid=auto 的作业（首次接入补历史）从下一次认领起按它避让。
func (b *Backfiller) SetRunningAvoid(spec avoidwindow.Spec) { b.runningAvoid.Store(&spec) }

// jobAvoid 返回作业的避让规则：空表示豁免（巡检补缺口、收市后重取、恢复追赶），auto 取正在运行的策略现算的结果。
func (b *Backfiller) jobAvoid(job store.BackfillJob) avoidwindow.Spec {
	switch job.Avoid {
	case "":
		return avoidwindow.Spec{}
	case avoidwindow.Auto:
		if spec := b.runningAvoid.Load(); spec != nil {
			return *spec
		}
		return avoidwindow.Spec{}
	}
	spec, err := avoidwindow.Parse(job.Avoid)
	if err != nil {
		return avoidwindow.Spec{}
	}
	return spec
}

// scheduleAvoidWake 在避让窗口结束时再跑一次 Tick（调用方持有 tickMu）：调度节拍按整分钟走，可能总落在窗口里。
func (b *Backfiller) scheduleAvoidWake(spaceID string, at, now time.Time) {
	if b.avoidWakeAt == nil {
		b.avoidWakeAt = map[string]time.Time{}
	}
	if existing, ok := b.avoidWakeAt[spaceID]; ok && existing.After(now) && !existing.After(at) {
		return
	}
	b.avoidWakeAt[spaceID] = at
	time.AfterFunc(at.Sub(now)+50*time.Millisecond, func() {
		ctx := b.baseContext()
		if ctx.Err() != nil {
			return
		}
		if err := b.Tick(ctx, spaceID); err != nil {
			log.WarnContextf(ctx, "collector backfill avoid wake tick failed space=%s: %v", spaceID, err)
		}
	})
}

func (b *Backfiller) loadTimeline(ctx context.Context, spaceID string) (Timeline, error) {
	return b.timelines.Load(ctx, b.Checker.Timeline, spaceID)
}

func (b *Backfiller) now() time.Time {
	if b.Now != nil {
		return b.Now().UTC()
	}
	return time.Now().UTC()
}

func (b *Backfiller) maxInFlight(ctx context.Context, spaceID string) int {
	if b.MaxInFlightFor != nil {
		if n := b.MaxInFlightFor(ctx, spaceID); n > 0 {
			return n
		}
	}
	if b.MaxInFlight > 0 {
		return b.MaxInFlight
	}
	return DefaultMaxInFlight
}

// functionKey 是一个补采函数的名额与冷却键（空间，行情市场键，地域）：与补采函数一一对应。
func functionKey(spaceID, marketKey, region string) string {
	return spaceID + "|" + marketKey + "|" + region
}

// functionLimit 是一个补采函数同时能放的分块数：函数的预留并发，没配用 DefaultMaxInFlight。
func (b *Backfiller) functionLimit(spaceID string) int {
	if b.FunctionConcurrency != nil {
		if n := b.FunctionConcurrency(spaceID); n > 0 {
			return n
		}
	}
	return DefaultMaxInFlight
}

// SeedFunctionLimit 是历史补齐的分块在一个补采函数上最多占的并发：预留并发减 1，至少给补缺口、强制重拉留 1 个。
// 预留并发为 1 时也给 1：给 0 的话补齐一块都跑不了、下游一直不生效，这时两类分块轮流占用，补缺口可能要等一块补齐分块跑完。
func SeedFunctionLimit(reserved int) int {
	return max(reserved-1, 1)
}

// acquireFunction 占一个补采函数的并发名额：同一个函数的分块共用一个计数，limit 是这个分块最多能把计数占到多少
// （补齐用 SeedFunctionLimit，其余用预留并发），到了就返回 false；releaseFunction 归还。
func (b *Backfiller) acquireFunction(key string, limit int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.functionBusy == nil {
		b.functionBusy = map[string]int{}
	}
	if b.functionBusy[key] >= limit {
		return false
	}
	b.functionBusy[key]++
	return true
}

func (b *Backfiller) releaseFunction(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.functionBusy[key] > 0 {
		b.functionBusy[key]--
	}
}

// workerGroup 等价于 sync.WaitGroup，但用互斥锁串行化计数增减与等待检查，避免计数器在 0 附近并发 Add(1) 与 Wait() 触发 panic，
// 且等待期间不持锁，允许在途补采协程补位启动新协程（不死锁）。
type workerGroup struct {
	mu    sync.Mutex
	count int
	zero  chan struct{}
}

func (g *workerGroup) Add(delta int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	prev := g.count
	g.count += delta
	if g.count < 0 {
		panic("klinecheck: negative workerGroup counter")
	}
	if prev == 0 && g.count > 0 {
		g.zero = make(chan struct{})
	}
	if prev > 0 && g.count == 0 && g.zero != nil {
		close(g.zero)
		g.zero = nil
	}
}

func (g *workerGroup) Done() { g.Add(-1) }

func (g *workerGroup) Wait() {
	g.mu.Lock()
	ch := g.zero
	count := g.count
	g.mu.Unlock()
	if count == 0 || ch == nil {
		return
	}
	<-ch
}

func (g *workerGroup) WaitContext(ctx context.Context) error {
	g.mu.Lock()
	ch := g.zero
	count := g.count
	g.mu.Unlock()
	if count == 0 || ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait 等待所有异步分块结束（进程退出时调用）。
func (b *Backfiller) Wait() { b.workers.Wait() }

// chunkID 是分块的稳定标识。
func chunkID(jobID, datasetID, frequency, subject string, from time.Time) string {
	return fmt.Sprintf("bf|%s|%s|%s|%s|%d", jobID, datasetID, frequency, subject, from.Unix())
}

// Check 检查范围内的缺口。
func (b *Backfiller) Check(ctx context.Context, request Request) (*Result, error) {
	return b.Checker.Check(ctx, request)
}

// Submit 创建补采作业：先找出缺口（Force 时为全部应有 K 线），拆成分块并保存。返回作业 ID 与分块数。
func (b *Backfiller) Submit(ctx context.Context, request JobRequest, source string) (string, int, error) {
	return b.submit(ctx, request, source, MaxChunksPerJob)
}

// periodGapMaxAge 是单期立即补采只处理的期龄：期结束超过这么久的（例如 collector-stream 断连后一次补报的积压）留给自动扫描按水位合并追赶。
const periodGapMaxAge = 10 * time.Minute

// SubmitPeriodGap 为推送采集上报缺失的一期建自动补采作业（只补这个数据集这一期，先查缺口，没有缺口不建）。
// 与自动扫描同一互斥：这个数据集已有未结束的自动作业时不建，持续中断时退化为原来的按水位扫描，不会每期各建一个作业；
// 期结束已超过 periodGapMaxAge 的也不建。
func (b *Backfiller) SubmitPeriodGap(ctx context.Context, spaceID, datasetID, frequencyName string, period time.Time) (string, int, error) {
	frequency, err := marketdata.ParseFrequency(frequencyName)
	if err != nil {
		return "", 0, err
	}
	end := frequency.BarEnd(period)
	if b.now().Sub(end) > periodGapMaxAge {
		return "", 0, nil
	}
	active, err := b.Store.ActiveJobs(ctx, spaceID)
	if err != nil {
		return "", 0, err
	}
	for _, job := range active {
		if job.Source == store.BackfillSourceAuto && (job.DatasetID == "" || (job.DatasetID == datasetID && (job.Frequency == "" || job.Frequency == frequencyName))) {
			return "", 0, nil
		}
	}
	request := JobRequest{SpaceID: spaceID, DatasetID: datasetID, From: period, To: end}
	return b.submit(ctx, request, store.BackfillSourceAuto, autoMaxChunks)
}

// errTooManyChunks 表示范围展开的分块数超过上限，调用方可缩小范围重试。
var errTooManyChunks = fmt.Errorf("the range expands to too many chunks")

func (b *Backfiller) submit(ctx context.Context, request JobRequest, source string, maxChunks int) (string, int, error) {
	if b == nil || b.Checker == nil || b.Store == nil {
		return "", 0, fmt.Errorf("backfiller is not initialized")
	}
	result, err := b.Checker.Check(ctx, Request{SpaceID: request.SpaceID, DatasetID: request.DatasetID, SubjectID: request.SubjectID, Subjects: request.Subjects, From: request.From, To: request.To, AssumeMissing: request.Force, IncludeOpenBar: request.IncludeOpenBar, MaxGapBars: MaxChunkBars})
	if err != nil {
		return "", 0, err
	}
	if result.Truncated {
		return "", 0, fmt.Errorf("%w: more than %d gaps", errTooManyChunks, MaxGaps)
	}
	gaps, err := b.gapsWithTask(ctx, request, result.Gaps)
	if err != nil || len(gaps) == 0 {
		return "", 0, err
	}
	job := store.BackfillJob{SpaceID: request.SpaceID, Source: source, Kind: store.BackfillKindGap, DatasetID: request.DatasetID, SubjectID: request.SubjectID, From: request.From, To: request.To, Avoid: request.Avoid}
	if request.Force {
		job.Kind = store.BackfillKindForce
	}
	if request.Watermark != nil {
		job.DatasetID, job.Frequency, job.AdvanceWatermark = request.Watermark.DatasetID, request.Watermark.Frequency, true
	}
	return b.createJob(ctx, job, gaps, maxChunks)
}

// gapsWithTask 只留下仍有采集任务的数据集的缺口：补采的来源、参数取当前任务，任务删除后不能补采
// （时间线里停止采集的历史段仍在，不过滤的话会把它们列成缺口，建出的分块逐个失败）。
// 指定了数据集而它没有任务时明确拒绝；不指定数据集时跳过这些数据集。
func (b *Backfiller) gapsWithTask(ctx context.Context, request JobRequest, gaps []Gap) ([]Gap, error) {
	if b.Routes == nil {
		return nil, fmt.Errorf("backfill routes are not configured")
	}
	found := map[string]bool{}
	var kept []Gap
	for _, gap := range gaps {
		key := DatasetKey(gap.DatasetID, gap.Frequency)
		ok, seen := found[key]
		if !seen {
			_, exists, err := b.Routes.BackfillRoute(ctx, request.SpaceID, gap.DatasetID, gap.Frequency)
			if err != nil {
				return nil, err
			}
			ok, found[key] = exists, exists
			if !exists && request.DatasetID != "" {
				return nil, fmt.Errorf("数据集 %s（%s）没有对应的采集任务（任务已删除），不能补采", gap.DatasetID, gap.Frequency)
			}
		}
		if ok {
			kept = append(kept, gap)
		}
	}
	return kept, nil
}

// createJob 把缺口保存成作业，一个缺口一个分块，返回作业 ID 与分块数。作业没写频率时，若全部缺口属于同一频率就补上。
// 缺口由检查按 MaxGapBars = MaxChunkBars 截好（每段至多这么多根应有的 K 线），分块起点都是应有的 K 线，
// 不按墙上时间再拆：交易时段市场的日线按墙上天数拆会让分块起点落在周末，补写通知在因子时间轴上找不到格点。
func (b *Backfiller) createJob(ctx context.Context, job store.BackfillJob, gaps []Gap, maxChunks int) (string, int, error) {
	jobID := uuid.NewString()
	job.JobID = jobID
	frequencies := map[string]bool{}
	chunks := make([]store.BackfillChunk, 0, len(gaps))
	for _, gap := range gaps {
		frequencies[gap.Frequency] = true
		chunks = append(chunks, store.BackfillChunk{DatasetID: gap.DatasetID, Frequency: gap.Frequency, SubjectID: gap.SubjectID, From: gap.From, To: gap.To, ChunkID: chunkID(jobID, gap.DatasetID, gap.Frequency, gap.SubjectID, gap.From)})
	}
	if len(chunks) > maxChunks {
		return "", 0, fmt.Errorf("%w: %d chunks (limit %d)", errTooManyChunks, len(chunks), maxChunks)
	}
	if job.Frequency == "" && len(frequencies) == 1 {
		for frequency := range frequencies {
			job.Frequency = frequency
		}
	}
	if err := b.Store.CreateJob(ctx, job, chunks); err != nil {
		return "", 0, err
	}
	return jobID, len(chunks), nil
}

// JobStatus 是作业的进度；Failed 只在查询单个作业时填写，至多 maxFailedChunks 个。
type JobStatus struct {
	Job    store.BackfillJob
	Counts map[string]int
	Failed []store.BackfillChunk
}

const maxFailedChunks = 50

// Status 返回作业进度与失败的分块。
func (b *Backfiller) Status(ctx context.Context, jobID string) (*JobStatus, error) {
	job, chunks, err := b.Store.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, fmt.Errorf("backfill job %s not found", jobID)
	}
	status := &JobStatus{Job: *job, Counts: map[string]int{}}
	for _, chunk := range chunks {
		status.Counts[chunk.Status]++
		if chunk.Status == store.BackfillFailed && len(status.Failed) < maxFailedChunks {
			status.Failed = append(status.Failed, chunk)
		}
	}
	return status, nil
}

// List 分页返回空间符合筛选的补采作业及各状态的分块数。
func (b *Backfiller) List(ctx context.Context, spaceID string, filter store.BackfillJobFilter, page, size int) ([]JobStatus, int64, error) {
	jobs, total, err := b.Store.ListJobs(ctx, spaceID, filter, page, size)
	if err != nil {
		return nil, 0, err
	}
	jobIDs := make([]string, 0, len(jobs))
	for _, job := range jobs {
		jobIDs = append(jobIDs, job.JobID)
	}
	counts, err := b.Store.ChunkStatusCountsOf(ctx, jobIDs)
	if err != nil {
		return nil, 0, err
	}
	items := make([]JobStatus, 0, len(jobs))
	for _, job := range jobs {
		jobCounts := counts[job.JobID]
		if jobCounts == nil {
			jobCounts = map[string]int{}
		}
		items = append(items, JobStatus{Job: job, Counts: jobCounts})
	}
	return items, total, nil
}

// Cancel 取消作业：尚未开始的分块不再执行，运行中的分块等其结束。
func (b *Backfiller) Cancel(ctx context.Context, jobID string) error {
	if err := b.Store.CancelJob(ctx, jobID); err != nil {
		return err
	}
	// 取消前已成功的分块记了补写通知，一并发出。
	b.flushNotices(ctx, jobID)
	return nil
}

// Retry 把已失败作业的失败分块退回待执行，由下一次调度继续执行；返回退回的分块数。
func (b *Backfiller) Retry(ctx context.Context, jobID string) (int, error) {
	return b.Store.RetryJob(ctx, jobID)
}

// ClearAbsences 清掉一个数据集已确认的行情源缺失，之后的检查与补采重新判断这些 K 线；返回清掉的区间数。
func (b *Backfiller) ClearAbsences(ctx context.Context, spaceID, datasetID, frequency string) (int64, error) {
	return b.Store.ClearAbsences(ctx, spaceID, datasetID, frequency)
}

// Tick 推进该空间的补采作业：在名额内认领分块并异步执行，作业全部结束后标记结果。
func (b *Backfiller) Tick(ctx context.Context, spaceID string) error {
	b.tickMu.Lock()
	defer b.tickMu.Unlock()
	if b.Paused != nil {
		paused, err := b.Paused(ctx, spaceID)
		if err != nil {
			return err
		}
		if paused {
			return nil
		}
	}
	jobs, err := b.Store.ActiveJobs(ctx, spaceID)
	if err != nil {
		return err
	}
	now := b.now()
	if at, ok := b.avoidWakeAt[spaceID]; ok && !at.After(now) {
		delete(b.avoidWakeAt, spaceID)
	}
	// wake 是本轮因避让跳过的作业里最早能继续的时刻：到点再跑一次 Tick。已在执行的分块不打断。
	var wake time.Time
	avoiding := func(spec avoidwindow.Spec) bool {
		blocked, until := spec.Blocked(now)
		if blocked && (wake.IsZero() || until.Before(wake)) {
			wake = until
		}
		return blocked
	}
	defer func() {
		if !wake.IsZero() {
			b.scheduleAvoidWake(spaceID, wake, now)
		}
	}()
	// 补缺口（rank 0）与强制重拉（rank 1）排在前面、共用空间补采名额；历史补齐（source == seed）排在最后、
	// 按自己的上限（seedSlots）在各补齐数据集之间按最少在途数均衡分配名额，避免多个数据集同时补齐时先建作业的
	// 数据集长期占满名额、饿死后一个数据集并把它的预计剩余时间拉成几十天。
	var regularJobs, seedJobs []store.BackfillJob
	var seedIDList []string
	for _, job := range jobs {
		if job.Source == store.BackfillSourceSeed {
			seedJobs = append(seedJobs, job)
			seedIDList = append(seedIDList, job.JobID)
		} else {
			regularJobs = append(regularJobs, job)
		}
	}
	// 强制重拉的作业排在补缺口之后：它重写的是已有的行，不急；行情源不可用时它的分块每块都失败、退回重试，
	// 排在前面会每轮占满名额，补缺口的作业只能捡空档（2026-11-23 港股收市后整天重取拖慢了自动补采）。
	sort.SliceStable(regularJobs, func(i, j int) bool {
		return (regularJobs[i].Kind == store.BackfillKindForce) == false && regularJobs[j].Kind == store.BackfillKindForce
	})
	seedInFlightByJob, err := b.Store.InFlightChunksByJob(ctx, seedIDList)
	if err != nil {
		return err
	}
	seedInFlight := 0
	for _, n := range seedInFlightByJob {
		seedInFlight += n
	}
	// 本轮认领的分块等整轮认领、收尾完再统一启动（出错返回时也启动，已认领的分块不能丢）：
	// 边认领边启动的话，执行快的分块会在同一轮里就结束、腾出名额，排在后面的强制重拉作业就能抢到本该先给补缺口的名额。
	var toLaunch []pendingLaunch
	defer func() {
		for _, item := range toLaunch {
			b.launchChunks(spaceID, item.job, item.chunks, false)
		}
	}()
	for _, job := range regularJobs {
		inFlight, err := b.Store.InFlightChunks(ctx, spaceID)
		if err != nil {
			return err
		}
		nonSeedInFlight := max(inFlight-seedInFlight, 0)
		if free := b.maxInFlight(ctx, spaceID) - nonSeedInFlight; free > 0 && !avoiding(b.jobAvoid(job)) {
			claimed, err := b.claimChunksFromJob(ctx, job, free)
			if err != nil {
				return err
			}
			if len(claimed) > 0 {
				toLaunch = append(toLaunch, pendingLaunch{job: job, chunks: claimed})
			}
		}
		if err := b.settleJob(ctx, job); err != nil {
			return err
		}
	}
	if len(seedJobs) > 0 {
		// 补历史的作业都是 avoid=auto，共用正在运行的策略算出的避让：窗口内只收尾、不认领。
		claim := !avoiding(b.jobAvoid(seedJobs[0]))
		tiers, err := b.seedTiers(ctx, spaceID, seedJobs)
		if err != nil {
			return err
		}
		if err := b.tickSeedJobs(ctx, spaceID, tiers, seedInFlightByJob, seedInFlight, claim); err != nil {
			return err
		}
	}
	return nil
}

// claimChunksFromJob 从单个作业认领至多 limit 个分块并将作业置为 running，但不立即启动协程；
// 这样调用方可在完成本轮收尾（settleJob）后再统一启动协程，避免刚启动的协程与同一轮的 SQLite 读/写竞争。
//
// 自动与手工补缺口的作业里复查仍缺、退回的分块，要等最后一次退回过了 missingRecheckDelay 才再认领：
// 上游晚出数、暂时缺的根有时间出来，第二次复查仍一样缺才确认是行情源没有。等待中的分块不挡同一作业的其他分块，
// 但作业要等它结束，期间这个数据集的自动扫描与推送缺期的立即补采都跳过（同一互斥）。
// 另外三种作业不等：
//   - 历史补齐：区间是早已定稿的历史，分块成千上万、冷门标的多有没成交的根，每块都等会把补齐拖长很多，补齐期间下游一直不放行。
//   - 强制重拉：重取的多是收市后已定稿的整段，由用户或收市后整天重取发起，要尽快结束。
//   - 恢复追赶：区间里绝大多数根早已收盘定稿，下游因子、策略在放行之前一直停着，等下去会让放行晚一个复查间隔
//     （长暂停切成多个子窗口时还会逐段叠加）。T0 前最后一两根仍可能赶上上游晚出数，两次检查只隔几秒就可能写成永久缺失，
//     这是为早放行接受的代价。
func (b *Backfiller) claimChunksFromJob(ctx context.Context, job store.BackfillJob, limit int) ([]store.BackfillChunk, error) {
	now := b.now()
	latestEnd := now.Add(chunkInvokeLimit + chunkSafetyMargin)
	waitsRecheck := job.Kind != store.BackfillKindForce &&
		job.Source != store.BackfillSourceSeed && job.Source != store.BackfillSourceCatchup
	var recheckBefore time.Time
	if waitsRecheck {
		recheckBefore = now.Add(-missingRecheckDelay)
	}
	claimed, err := b.Store.ClaimChunks(ctx, job.JobID, limit, latestEnd, recheckBefore)
	if err != nil {
		return nil, err
	}
	if len(claimed) > 0 {
		if err := b.Store.SetJobStatus(ctx, job.JobID, store.BackfillRunning, ""); err != nil {
			return nil, err
		}
	}
	return claimed, nil
}

// launchChunks 为认领到的分块启动异步执行协程。
func (b *Backfiller) launchChunks(spaceID string, job store.BackfillJob, claimed []store.BackfillChunk, isSeed bool) {
	force := job.Kind == store.BackfillKindForce
	clipLookback := isSeed || (!force && (job.Source == store.BackfillSourceAuto || job.Source == store.BackfillSourceCatchup))
	for _, chunk := range claimed {
		b.workers.Add(1)
		go func() {
			defer b.workers.Done()
			// 分块执行完（成功或失败）后立刻补位认领下一块，不等下一次定时调度：
			// 否则吞吐被限制为每次调度一批（每分钟约 5 块），大窗口要排很久。
			// 退回名额、结果不明的分块不触发补位，避免函数未就绪时空转。
			if b.runChunk(b.baseContext(), spaceID, chunk, force, isSeed, clipLookback) && b.Refill {
				if err := b.Tick(b.baseContext(), spaceID); err != nil {
					log.WarnContextf(b.baseContext(), "collector backfill refill failed space=%s: %v", spaceID, err)
				}
			}
		}()
	}
}

// settleJob 在作业全部分块结束时更新作业状态、推进水位并封存补写通知。
func (b *Backfiller) settleJob(ctx context.Context, job store.BackfillJob) error {
	counts, err := b.Store.ChunkStatusCounts(ctx, job.JobID)
	if err != nil {
		return err
	}
	if counts[store.BackfillQueued] == 0 && counts[store.BackfillRunning] == 0 {
		status, message := store.BackfillSucceeded, ""
		if counts[store.BackfillFailed] > 0 {
			status, message = store.BackfillFailed, fmt.Sprintf("%d chunks failed", counts[store.BackfillFailed])
		}
		if err := b.Store.SetJobStatus(ctx, job.JobID, status, message); err != nil {
			return err
		}
		if status == store.BackfillSucceeded {
			b.advanceWatermark(ctx, job)
		}
		// 失败的作业里已成功的分块也记了补写通知，一并发出。
		b.flushNotices(ctx, job.JobID)
	}
	return nil
}

type seedDatasetGroup struct {
	key        string
	jobs       []store.BackfillJob
	inFlight   int
	nextJobIdx int
}

// seedTiers 把补齐作业分成两层：放行段（下游在等）和后台段。
func (b *Backfiller) seedTiers(ctx context.Context, spaceID string, seedJobs []store.BackfillJob) ([][]store.BackfillJob, error) {
	seeds, err := b.Store.HistorySeeds(ctx, spaceID, true)
	if err != nil {
		return nil, err
	}
	release := map[string]bool{}
	for _, seed := range seeds {
		for _, id := range seed.ReleaseJobIDs {
			release[id] = true
		}
	}
	tiers := make([][]store.BackfillJob, 2)
	for _, job := range seedJobs {
		tier := 1
		if release[job.JobID] {
			tier = 0
		}
		tiers[tier] = append(tiers[tier], job)
	}
	return tiers, nil
}

type pendingLaunch struct {
	job    store.BackfillJob
	chunks []store.BackfillChunk
}

// tickSeedJobs 分配补齐名额：前一层认领完才轮到后一层；层内始终把空闲名额分给当前在途分块最少、仍有待执行分块的数据集，
// 并发补齐同一空间的多个数据集（例如币安现货 1m 与合约 1m）时不会互相饿死。
func (b *Backfiller) tickSeedJobs(ctx context.Context, spaceID string, tiers [][]store.BackfillJob, inFlightByJob map[string]int, seedInFlight int, claim bool) error {
	var toLaunch []pendingLaunch
	launch := func() {
		for _, item := range toLaunch {
			b.launchChunks(spaceID, item.job, item.chunks, true)
		}
	}
	free := b.seedSlots(ctx, spaceID) - seedInFlight
	if claim {
		for _, tier := range tiers {
			var err error
			free, err = b.claimSeedTier(ctx, tier, inFlightByJob, free, &toLaunch)
			if err != nil {
				launch()
				return err
			}
		}
	}
	var settleErr error
	for _, tier := range tiers {
		for _, job := range tier {
			if err := b.settleJob(ctx, job); err != nil && settleErr == nil {
				settleErr = err
			}
		}
	}
	launch()
	return settleErr
}

// claimSeedTier 在一层里按数据集均衡认领至多 free 个分块，返回剩下的名额。
func (b *Backfiller) claimSeedTier(ctx context.Context, seedJobs []store.BackfillJob, inFlightByJob map[string]int, free int, toLaunch *[]pendingLaunch) (int, error) {
	if free <= 0 || len(seedJobs) == 0 {
		return free, nil
	}
	byKey := make(map[string]*seedDatasetGroup)
	groups := make([]*seedDatasetGroup, 0, len(seedJobs))
	for _, job := range seedJobs {
		key := DatasetKey(job.DatasetID, job.Frequency)
		group := byKey[key]
		if group == nil {
			group = &seedDatasetGroup{key: key}
			byKey[key] = group
			groups = append(groups, group)
		}
		group.jobs = append(group.jobs, job)
		group.inFlight += inFlightByJob[job.JobID]
	}
	for free > 0 {
		quotas := make([]int, len(groups))
		assigned := 0
		for free > 0 {
			picked := -1
			for step := range len(groups) {
				idx := (b.seedRound + step) % len(groups)
				group := groups[idx]
				if group.nextJobIdx >= len(group.jobs) {
					continue
				}
				if picked < 0 || group.inFlight < groups[picked].inFlight {
					picked = idx
				}
			}
			if picked < 0 {
				break
			}
			quotas[picked]++
			groups[picked].inFlight++
			b.seedRound = (picked + 1) % len(groups)
			free--
			assigned++
		}
		if assigned == 0 {
			break
		}
		for i, quota := range quotas {
			if quota == 0 {
				continue
			}
			group := groups[i]
			need := quota
			for need > 0 && group.nextJobIdx < len(group.jobs) {
				job := group.jobs[group.nextJobIdx]
				claimed, err := b.claimChunksFromJob(ctx, job, need)
				if err != nil {
					return free, err
				}
				if len(claimed) > 0 {
					*toLaunch = append(*toLaunch, pendingLaunch{job: job, chunks: claimed})
				}
				need -= len(claimed)
				if need > 0 {
					group.nextJobIdx++
				}
			}
			if need > 0 {
				// 该数据集当前已无待认领分块，把未用掉的名额退回给其他还有余量的数据集。
				group.inFlight -= need
				free += need
			}
		}
	}
	return free, nil
}

func (b *Backfiller) baseContext() context.Context {
	if b.BaseCtx != nil {
		return b.BaseCtx
	}
	return context.Background()
}

// chunkPlan 返回分块用的计划：来源、拉取参数、输出字段取当前任务（Routes）。
func (b *Backfiller) chunkPlan(ctx context.Context, spaceID string, chunk store.BackfillChunk) (*marketfetch.Plan, error) {
	if b.Routes == nil {
		return nil, fmt.Errorf("backfill routes are not configured")
	}
	plan, found, err := b.Routes.BackfillRoute(ctx, spaceID, chunk.DatasetID, chunk.Frequency)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("数据集 %s（%s）没有对应的采集任务（任务已删除），不能补采", chunk.DatasetID, chunk.Frequency)
	}
	return plan, nil
}

// chunkRequest 构造补采分块的调用请求：一个标的、一段连续时间，只写行，不涉及周期。force 是强制重拉作业的分块：
// 只用开高低收完整的来源（见 marketfetch.Request.CompleteOnly）。
func chunkRequest(spaceID, functionName string, plan *marketfetch.Plan, chunk store.BackfillChunk, force bool, bars int) (marketfetch.Request, error) {
	if bars < 1 || bars > MaxChunkBars {
		return marketfetch.Request{}, fmt.Errorf("chunk spans %d bars", bars)
	}
	var outputFields string
	var noticeGroups [][]string
	for _, dataset := range plan.Datasets {
		if marketfetch.PlanDatasetKeyOf(dataset) != DatasetKey(chunk.DatasetID, chunk.Frequency) {
			continue
		}
		if len(dataset.OutputFields) > 0 {
			raw, _ := json.Marshal(dataset.OutputFields)
			outputFields = string(raw)
		}
		if len(dataset.NoticeGroups) > 0 {
			noticeGroups = domain.CloneNoticeGroups(dataset.NoticeGroups)
		}
	}
	instanceID := "backfill|" + chunk.Frequency + "|" + chunk.SubjectID
	// 补采与实时采集同一套来源分配：按路由分配的市场由路由定源，单一来源固定标签来源。
	provider, sourceID := plan.Market.RequestSource()
	limits := plan.Fetch.Limits()
	if provider == "" && limits != nil {
		// 按路由装配的市场在补采时沿用数据源配置文件的 request_timeout（例如美股 CNBC 补齐一块需 15 秒），
		// 不用实时计划里的短超时覆盖它。
		limits.RequestTimeoutMS = 0
	}
	item := domain.CollectionItem{
		InstanceID: instanceID, SubjectID: chunk.SubjectID,
		StartTime: chunk.From.UTC().Format(time.RFC3339), EndTime: chunk.To.UTC().Format(time.RFC3339), BarLimit: bars,
		Provider: provider, SourceID: sourceID, MarketID: plan.Market.MarketID, InstrumentType: plan.Market.InstrumentType,
		MarketType: plan.Market.MarketType, DataType: "kline", DatasetID: chunk.DatasetID, Frequency: chunk.Frequency,
		NoticeGroups: domain.CloneNoticeGroups(noticeGroups),
	}
	target := domain.WriteTarget{
		ID: chunk.DatasetID + "|" + chunk.Frequency + "|" + chunk.SubjectID, SpaceID: spaceID, InstanceID: instanceID, TaskID: chunk.DatasetID,
		DatasetID: chunk.DatasetID, OutputFields: outputFields, NoticeGroups: domain.CloneNoticeGroups(noticeGroups), Frequency: chunk.Frequency,
	}
	return marketfetch.Request{
		BatchID: chunk.ChunkID, BatchKind: domain.BatchKindBackfill, SpaceID: spaceID, MarketID: plan.Market.MarketID, InstrumentType: plan.Market.InstrumentType,
		DatasetID: chunk.DatasetID, Frequency: chunk.Frequency, Provider: provider, SourceID: sourceID, MarketType: plan.Market.MarketType,
		FunctionName: functionName, RequestID: chunk.ChunkID, Concurrency: 1, FetchLimits: limits,
		Items: []domain.CollectionItem{item}, Targets: []domain.WriteTarget{target}, CompleteOnly: force,
	}, nil
}

// runChunk 调用补采函数执行一个分块，随后复查该块的缺口。force 表示分块属于强制重拉作业，seed 表示分块属于历史补齐作业：
// 这两种分块在函数报失败时退回重试（见下文），而不是直接记失败；补齐分块还按地域轮流派发、按根数限速，在补采函数上少占一个并发。
// clipLookback 为真时（seed / auto / catchup），执行前按实时回看窗口动态裁剪已滑出有界回看范围的头部。
// 每一块用块 ID 作链路号：这里的日志与对补采函数的调用都带它，函数那边也用块 ID（请求的 request_id），一块在两边的日志按一个号查。
func (b *Backfiller) runChunk(ctx context.Context, spaceID string, chunk store.BackfillChunk, force, seed, clipLookback bool) (finished bool) {
	ctx = tracecontext.Start(ctx, chunk.ChunkID)
	fail := func(err error) {
		finished = true
		log.WarnContextf(ctx, "collector backfill chunk failed space=%s chunk=%s: %v", spaceID, chunk.ChunkID, err)
		if finishErr := b.Store.FinishChunk(ctx, chunk.ID, chunk.Attempts, store.BackfillFailed, 0, err.Error()); finishErr != nil {
			log.WarnContextf(ctx, "collector backfill chunk state write failed chunk=%s: %v", chunk.ChunkID, finishErr)
		}
	}
	// requeueOrGiveUp 把分块退回待执行等下一次认领；这已经是最后一次尝试时直接记失败：退回的话要再等一个复查间隔
	// 才被认领，而下一次认领一进来就按超限记失败，白拖一轮。
	requeueOrGiveUp := func(missing, note string) {
		if chunk.Attempts >= maxChunkAttempts {
			fail(errors.New(giveUpReason(chunk.Attempts, note)))
			return
		}
		if err := b.Store.RequeueChunk(ctx, chunk.ID, chunk.Attempts, missing, note); err != nil {
			log.WarnContextf(ctx, "collector backfill chunk requeue failed chunk=%s: %v", chunk.ChunkID, err)
		}
	}
	if chunk.Attempts > maxChunkAttempts {
		// 只有一种情况会到这里：正在执行的分块名额过期（进程退出、函数超时没回执），
		// 被重新认领时次数加到了第 6 次。
		fail(errors.New(giveUpReason(chunk.Attempts-1, chunk.LastError)))
		return
	}
	plan, err := b.chunkPlan(ctx, spaceID, chunk)
	if err != nil {
		fail(err)
		return
	}
	// 有界回看源的自动收敛分块（首次补历史 seed、自动巡检 auto、恢复追赶 catchup）：行情源的回看上限按实际执行时刻往回算，
	// 早于“此刻 − 回看上限 + seedWindowMargin”的部分在排队或复查等待期间滑出回看窗口后已取不到，动态截掉不补；
	// 整块都早于它时按成功结束、不调用执行端，不算失败，避免因 ErrHistoryOutOfRange 阻塞水位或追赶放行。
	// 不记行情源缺失：来源本来有这些数据，只是回看够不着了，记了以后手动补采也会把它们扣掉。
	if clipLookback {
		if start, ok := b.seedWindowStart(ctx, plan.Market, chunk.Frequency); ok && chunk.From.Before(start) {
			if !start.Before(chunk.To) {
				note := fmt.Sprintf("早于行情源回看范围（%s 之前），不补", start.Format(time.RFC3339))
				// 整块早于回看上限未执行写入，只更新分块状态，不写 backfill_notices 避免误触发下游重算。
				if err := b.Store.FinishChunkWithoutNotice(ctx, chunk.ID, chunk.Attempts, store.BackfillSucceeded, 0, note); err != nil {
					log.WarnContextf(ctx, "collector backfill chunk state write failed chunk=%s: %v", chunk.ChunkID, err)
				}
				return true
			}
			chunk.From = start
		}
	}
	release := func(reason error) {
		// 执行端暂时不可用（补采函数还在创建或升级、本地执行端离线）：不算执行失败，分块退回待认领并退回这次尝试。
		log.WarnContextf(ctx, "collector backfill executor is not ready space=%s chunk=%s: %v", spaceID, chunk.ChunkID, reason)
		if releaseErr := b.Store.ReleaseChunk(ctx, chunk.ID, chunk.Attempts, chunk.UpdatedAt); releaseErr != nil {
			log.WarnContextf(ctx, "collector backfill chunk release failed chunk=%s: %v", chunk.ChunkID, releaseErr)
		}
	}
	pinLocal := planHasSCFUnsupportedExtraField(plan, chunk.DatasetID, chunk.Frequency)
	executor := marketfetch.PlanExecutorSCF
	if pinLocal {
		// 选了云函数不支持的附加字段（资金费、持仓量与多空比）的补采与首次补历史固定走本地执行端：
		// 进程内共享单一限速器与退避，避免多 SCF 实例并发打满交易所 IP 配额。
		executor = marketfetch.PlanExecutorLocal
	} else if b.Executor != nil {
		if executor, err = b.Executor(ctx, spaceID, chunk.DatasetID); err != nil {
			release(err)
			return
		}
	}
	// 历史补齐的分块：选了强 IP 限频附加字段时已固定走本地执行端，不得切到 SCF；
	// 其余数据集在市场配了云函数地域时按地域轮流走补采函数（与任务的采集方式无关），没有再按任务的采集方式。
	// 轮流从 chunk.ID 取模的那个地域起：某个地域的函数建不出来（配额、命名空间满）时换下一个，不让这部分分块无限退回。
	var seedRegions []string
	if seed && !pinLocal {
		if provider := b.Functions(spaceID); provider != nil {
			if regions := b.seedRegions(provider, spaceID, plan.Market.MarketType); len(regions) > 0 {
				executor = marketfetch.PlanExecutorSCF
				start := int(chunk.ID % int64(len(regions)))
				seedRegions = append(append([]string(nil), regions[start:]...), regions[:start]...)
				seedRegions = preferRegion(seedRegions, b.seedPreferredRegion(spaceID, plan.Market.MarketType))
			}
		}
	}
	invoker := b.Invoker
	var functionName string
	// cooldownKey 是这一块用的补采函数（本地执行端为空），补齐、强制重拉按结果更新它的冷却状态。
	var cooldownKey string
	noteOutcome := func(disconnected bool) {
		if cooldownKey == "" || !(force || seed) {
			return
		}
		b.noteFunctionOutcome(ctx, cooldownKey, disconnected)
		if !disconnected && seed {
			b.notePausedSeed(seedKey(spaceID, chunk.DatasetID, chunk.Frequency), time.Time{})
		}
	}
	switch executor {
	case marketfetch.PlanExecutorLocal:
		if b.Local == nil {
			fail(fmt.Errorf("no local executor is configured for space %s", spaceID))
			return
		}
		invoker, functionName = b.Local, "local-"+strings.ToLower(spaceID)
	default:
		provider := b.Functions(spaceID)
		if provider == nil {
			fail(fmt.Errorf("no backfill function provider for space %s", spaceID))
			return
		}
		// 平台对超过函数预留并发的同步调用直接拒绝（concurrency exceeded reserved quota），不排队：同一个补采函数上的分块
		// （补齐、补缺口、强制重拉）共用一个进程内计数，补齐最多占到预留并发 − 1，给实时缺口的补采留名额（2026-11-25 美股补齐
		// 占满南京补采函数的 5 个并发，补缺口的分块全部被拒）。补齐按分块号轮流的起点依次找没满、建得出来的地域，
		// 补缺口只用市场的补采地域；强制重拉先用它，它冷却或名额满时依次换到市场的其他地域（与补齐同一组）：
		// 行情源可能只拒某个地域的出口（2026-12-04 东方财富连续断开南京补采函数，港股收市后整天重取两天一块没跑成）。
		// 都满了或都建不出来就退回，下一轮再来。
		regions := seedRegions
		if len(regions) == 0 {
			region, ok := provider.BackfillRegion(plan.Market.MarketType)
			if !ok {
				release(fmt.Errorf("no SCF region is configured for market %s", plan.Market.MarketType))
				return
			}
			regions = []string{region}
			if force {
				for _, other := range b.seedRegions(provider, spaceID, plan.Market.MarketType) {
					if other != region {
						regions = append(regions, other)
					}
				}
			}
		}
		limit := b.functionLimit(spaceID)
		if seed {
			limit = SeedFunctionLimit(limit)
		}
		var picked string
		var ensureErr error
		// 补齐、强制重拉的分块受补采函数冷却约束（见 function_cooldown.go）；所有地域都因冷却拿不到名额时记下最早的到期时刻。
		guarded := seed || force
		var coolingUntil time.Time
		cooledOut := 0
		for _, region := range regions {
			key := functionKey(spaceID, plan.Market.Key(), region)
			regionLimit := limit
			if guarded {
				var cooling bool
				var until time.Time
				if regionLimit, cooling, until = b.functionGate(key, limit); cooling && regionLimit == 0 {
					cooledOut++
					if coolingUntil.IsZero() || until.Before(coolingUntil) {
						coolingUntil = until
					}
				}
			}
			if !b.acquireFunction(key, regionLimit) {
				continue
			}
			if functionName, ensureErr = provider.EnsureBackfillFunctionIn(ctx, plan.Market, region); ensureErr == nil {
				picked = key
				break
			}
			b.releaseFunction(key)
		}
		if picked == "" {
			if ensureErr == nil && cooledOut == len(regions) {
				// 可选的地域全部在冷却：退回，不耗尝试次数、不触发补位；每分钟一轮，记 INFO 不刷 WARN。
				if seed {
					b.notePausedSeed(seedKey(spaceID, chunk.DatasetID, chunk.Frequency), coolingUntil)
				}
				log.InfoContextf(ctx, "collector backfill function is cooling down space=%s chunk=%s: 补采函数冷却中，%s 再试", spaceID, chunk.ChunkID, coolingUntil.Format(time.RFC3339))
				if releaseErr := b.Store.ReleaseChunk(ctx, chunk.ID, chunk.Attempts, chunk.UpdatedAt); releaseErr != nil {
					log.WarnContextf(ctx, "collector backfill chunk release failed chunk=%s: %v", chunk.ChunkID, releaseErr)
				}
				return
			}
			if ensureErr == nil {
				ensureErr = errors.New("补采函数的并发名额已占满")
			}
			release(ensureErr)
			return
		}
		defer b.releaseFunction(picked)
		cooldownKey = picked
	}
	chunkBars := b.chunkBars(spaceID, chunk)
	if seed {
		// 补齐写 Storage 的速度有全局上限（给实时写入留余量）；本地执行端经交易机，另有更严的上限。
		if err := b.waitSeedRate(ctx, executor == marketfetch.PlanExecutorLocal, chunkBars); err != nil {
			release(err)
			return
		}
	}
	request, err := chunkRequest(spaceID, functionName, plan, chunk, force, chunkBars)
	if err != nil {
		fail(err)
		return
	}
	event, err := marketfetch.MarketFetchEvent(request)
	if err != nil {
		fail(err)
		return
	}
	event["source"] = model.EventSourceCollectorBackfill
	// 名额有效期从实际调用时起算：认领之后等待函数就绪的时间不能吃掉执行预算。
	if err := b.Store.RenewChunk(ctx, chunk.ID, chunk.Attempts, b.now().Add(chunkInvokeLimit+chunkSafetyMargin)); err != nil {
		log.WarnContextf(ctx, "collector backfill chunk is no longer owned space=%s chunk=%s: %v", spaceID, chunk.ChunkID, err)
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, chunkInvokeLimit)
	result, err := invoker.Invoke(callCtx, spaceID, functionName, event)
	cancel()
	if err != nil {
		// 同步调用超时或断连时结果不明：不标记失败，名额保留到最迟结束时间后，由重新认领再执行。
		log.WarnContextf(ctx, "collector backfill invoke outcome unknown space=%s chunk=%s: %v", spaceID, chunk.ChunkID, err)
		return
	}
	if success, _ := result.Result["success"].(bool); !success && !sourceReportedEmpty(result) {
		// 函数只因“行情源没有已收盘 K 线”失败时不算执行失败，继续走下面的复查与缺失判定。
		failure := fmt.Errorf("function reported failure: code=%d message=%q result=%v", result.Code, result.Message, result.Result)
		// 补缺口的分块失败一次就记失败：缺口还在，下一轮自动检查会重新发现、重新补采。
		if !force && !seed {
			fail(failure)
			return
		}
		// 强制重拉的行已经在库里、补齐的区间早于巡检起点，失败后都没有缺口可让自动补采重新发现：退回待执行，由后面的认领重试，
		// 尝试次数照常累计，超过 maxChunkAttempts 后下一次认领时记失败（补齐另有全部结束后的一轮整体重试）。
		// 行情源偶发断连、超时时靠这里补回（2026-11-29 港股补齐时东方财富对南京补采函数时好时坏，59 块各只试一次就失败，
		// 手工重试一次补回 21 块）。强制重拉不触发补位（返回 false），重试等到同一空间别的分块执行完、或下一轮对账（每分钟一次）
		// 才被认领；补齐要触发补位：行情源一直不可用时全部分块都在失败，只靠每分钟的对账认领会让补齐拖上几天、下游一直不放行，
		// 补位后很快试满次数记失败（调用次数最多是分块数的 5 倍，仍受补齐限速约束）。
		if disconnected, known := resultDisconnected(result); known {
			noteOutcome(disconnected)
		}
		log.WarnContextf(ctx, "collector backfill chunk failed and is requeued space=%s chunk=%s attempt=%d: %v", spaceID, chunk.ChunkID, chunk.Attempts, failure)
		requeueOrGiveUp(chunk.Missing, failure.Error())
		return seed
	}
	// 函数成功执行（含行情源确认没有已收盘 K 线）：行情源是通的。
	noteOutcome(false)
	// 复查与检查同一口径：早于时间线起点的分块同样读回确认。
	// 补齐分块与拼作业同一口径（FullHistory）：分块并发执行、先后不定，更早的分块还没写入时，
	// 按“每个标的从自己的第一根起算”会把一块什么都没写的分块整段裁掉、当成成功，留下空洞。
	check, err := b.Checker.Check(ctx, Request{SpaceID: spaceID, DatasetID: chunk.DatasetID, SubjectID: chunk.SubjectID, From: chunk.From, To: chunk.To, FullHistory: seed})
	if err != nil {
		fail(fmt.Errorf("verify chunk: %w", err))
		return
	}
	finished = true
	note := ""
	rows := chunkBars - check.Absent
	if check.Missing > 0 {
		missing := missingKey(check.Gaps)
		if missing != chunk.Missing {
			// 函数已成功执行，但复查仍缺：可能是行情源没有，也可能是上游晚出数、暂时缺失。记下这次缺的 K 线退回重跑
			// （自动与手工补缺口的分块隔 missingRecheckDelay 以上才重跑，见 claimChunksFromJob），
			// 连续两次缺的完全一样才认定是行情源没有（单根分块也一样：缺失记录是永久的，只有港美股收市后整天重取会补回）；
			// 试满次数仍不一致时直接记失败。
			note = fmt.Sprintf("%d bars are still missing after the backfill", check.Missing)
			requeueOrGiveUp(missing, note)
			return finished
		}
		// 连续两次缺的一样：这些 K 线是行情源本身没有的（没有成交的分钟、停牌等）。
		// 写进已确认缺失，检查与补采以后都扣除它们；分块按成功结束，缺口数写进说明。
		if err := b.Store.AddAbsences(ctx, absencesOf(spaceID, check.Gaps)); err != nil {
			fail(fmt.Errorf("record source absences: %w", err))
			return
		}
		rows -= check.Missing
		note = fmt.Sprintf("%d bars are absent at the source", check.Missing)
		log.InfoContextf(ctx, "collector backfill chunk finished with source gaps space=%s chunk=%s missing=%d", spaceID, chunk.ChunkID, check.Missing)
	}
	if err := b.Store.FinishChunk(ctx, chunk.ID, chunk.Attempts, store.BackfillSucceeded, max(rows, 0), note); err != nil {
		log.WarnContextf(ctx, "collector backfill chunk state write failed chunk=%s: %v", chunk.ChunkID, err)
	}
	return finished
}

// giveUpReason 是分块试满次数后记失败的说明：attempts 是已经执行过的次数，note 是最后一次的原因。
func giveUpReason(attempts int, note string) string {
	reason := fmt.Sprintf("gave up after %d attempts", attempts)
	if note != "" {
		reason += ": " + note
	}
	return reason
}

// sourceReportedEmpty 判断函数的失败是否仅因行情源返回了空结果（没有已收盘的 K 线）。
func sourceReportedEmpty(result marketfetch.InvocationResult) bool {
	items := resultItems(result)
	for _, item := range items {
		if item.ErrorType != string(marketdata.ErrorKindNoClosedBar) {
			return false
		}
	}
	return len(items) != 0
}

// missingKey 把复查仍缺的 K 线规范化成区间串，用于比较两次执行缺的是否相同。
func missingKey(gaps []Gap) string {
	parts := make([]string, 0, len(gaps))
	for _, gap := range gaps {
		parts = append(parts, fmt.Sprintf("%d-%d", gap.From.Unix(), gap.To.Unix()))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func absencesOf(spaceID string, gaps []Gap) []store.SourceAbsence {
	out := make([]store.SourceAbsence, 0, len(gaps))
	for _, gap := range gaps {
		out = append(out, store.SourceAbsence{SpaceID: spaceID, DatasetID: gap.DatasetID, Frequency: gap.Frequency, SubjectID: gap.SubjectID, From: gap.From, To: gap.To, Bars: gap.Missing})
	}
	return out
}

// chunkBars 是分块内应有的 K 线根数，与检查的 tradingBars 同一套数法：日内分块可能跨休市区间（历史补齐把连续多个交易日合成一块），
// 按市场日历数交易时段内的根数；日线分块里夹着周末与节假日，按交易日数。都不能按墙上时间算。
// 没有日历、周线与月线或日历出错时按墙上时间。
func (b *Backfiller) chunkBars(spaceID string, chunk store.BackfillChunk) int {
	frequency, err := marketdata.ParseFrequency(chunk.Frequency)
	if err != nil {
		return 0
	}
	wall := barCount(frequency, chunk.From, chunk.To)
	if frequency.Duration() <= 0 || frequency.Duration() > 24*time.Hour {
		return wall
	}
	if clock, ok, err := markets.SessionIntradayClock(spaceID, frequency); err == nil && ok {
		candidates, err := markets.SessionIntradayBars(clock, chunk.From, chunk.To)
		if err != nil {
			return wall
		}
		if b.Checker == nil || b.Checker.Calendar == nil {
			return len(candidates)
		}
		count := 0
		for _, t := range candidates {
			trading, err := b.Checker.Calendar(spaceID, chunk.Frequency, t)
			if err != nil {
				return wall
			}
			if trading {
				count++
			}
		}
		return count
	}
	if b.Checker == nil || b.Checker.Calendar == nil {
		return wall
	}
	count := 0
	for t := alignUp(spaceID, frequency, chunk.From); t.Before(chunk.To); t = frequency.BarEnd(t) {
		trading, err := b.Checker.Calendar(spaceID, chunk.Frequency, t)
		if err != nil {
			return wall
		}
		if trading {
			count++
		}
	}
	return count
}

// flushNotices 在作业结束后把补写通知封存成事件。
func (b *Backfiller) flushNotices(ctx context.Context, jobID string) {
	if b.FlushNotices == nil {
		return
	}
	if err := b.FlushNotices(ctx); err != nil {
		log.WarnContextf(ctx, "collector backfill notice flush failed job=%s: %v", jobID, err)
	}
}

// advanceWatermark 自动补采作业全部成功后才推进扫描水位；失败的作业不推进，下次扫描会重新覆盖同一窗口。
func (b *Backfiller) advanceWatermark(ctx context.Context, job store.BackfillJob) {
	if !job.AdvanceWatermark || job.DatasetID == "" || job.Frequency == "" {
		return
	}
	if err := b.Store.SetWatermark(ctx, job.SpaceID, job.DatasetID, job.Frequency, job.To); err != nil {
		log.WarnContextf(ctx, "collector auto backfill watermark update failed job=%s: %v", job.JobID, err)
	}
}

// scanLateness 是自动扫描终点扣掉的允许迟到：取与 [from, 现在) 相交的各计划段里最大的那个。检查按每根 K 线所在段
// 自己的允许迟到跳过还没到期的根，改小过允许迟到时，只按最后一段扣会让窗口里含着旧段还没到期、没被检查的根。
func scanLateness(segments []Segment, from time.Time) time.Duration {
	lateness := 0
	for _, segment := range segments {
		if segment.To == 0 || segment.To > from.Unix() {
			lateness = max(lateness, segment.LatenessS)
		}
	}
	return time.Duration(lateness) * time.Second
}

// AutoScan 每 autoScanInterval 一次：从扫描水位（向前重叠 autoScanOverlap）起，检查已过截止时间的周期，发现缺口就建立自动补采作业。
// 每次每个数据集最多扫描 autoScanWindow、展开不超过 autoMaxChunks 个分块；Collector 停机恢复后从水位追赶。
func (b *Backfiller) AutoScan(ctx context.Context, spaceID string) error {
	b.mu.Lock()
	if b.lastScan == nil {
		b.lastScan = map[string]time.Time{}
	}
	// 每个 autoScanInterval 槽只扫一次，且只在槽内偏移 autoScanOffset 之后：lastScan 记录已扫的槽起点。
	now := b.now()
	started := now.Truncate(autoScanInterval)
	if now.Sub(started) < autoScanOffset || b.lastScan[spaceID].Equal(started) {
		b.mu.Unlock()
		return nil
	}
	b.lastScan[spaceID] = started
	b.mu.Unlock()
	// 扫描被超时或取消打断时不占用整个扫描槽：下一轮对账就重试。
	defer func() {
		if ctx.Err() != nil {
			b.mu.Lock()
			if b.lastScan[spaceID].Equal(started) {
				delete(b.lastScan, spaceID)
			}
			b.mu.Unlock()
		}
	}()
	active, err := b.Store.ActiveJobs(ctx, spaceID)
	if err != nil {
		return err
	}
	// 按 (dataset_id, frequency) 粒度互斥：单个数据集的自动补采作业未结束时，只跳过该数据集，不阻塞同空间其他数据集的自动扫描。
	busyAuto := make(map[string]bool)
	for _, job := range active {
		if job.Source != store.BackfillSourceAuto {
			continue
		}
		if job.DatasetID == "" {
			return nil // 整空间范围的自动作业尚未结束，不叠加
		}
		busyAuto[DatasetKey(job.DatasetID, job.Frequency)] = true
	}
	timeline, err := b.loadTimeline(ctx, spaceID)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(timeline))
	for key := range timeline {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	now = b.now()
	for _, key := range keys {
		datasetID, frequencyName, _ := strings.Cut(key, "|")
		if busyAuto[key] || busyAuto[DatasetKey(datasetID, "")] {
			continue
		}
		segments := timeline[key]
		if !timeline.Active(key) {
			continue
		}
		frequency, err := marketdata.ParseFrequency(frequencyName)
		if err != nil {
			continue
		}
		watermark, err := b.Store.Watermark(ctx, spaceID, datasetID, frequencyName)
		if err != nil {
			return err
		}
		from := time.Unix(segments[0].From, 0).UTC()
		if !watermark.IsZero() {
			from = watermark.Add(-autoScanOverlap)
		}
		// 有界回看数据源（如单机新浪美股 5m 的 16 天回看上限）：停机或落后超过回看上限时，早于此刻可取窗口的历史已不可达，
		// 自动巡检起点收敛至预留排队与复查余量（autoLookbackMargin）后的可取窗口起点并记 WARN 日志，避免反复生成必败的越界补采作业导致水位死循环停滞。
		if earliest, bounded := b.datasetLookbackStart(ctx, spaceID, datasetID, frequencyName, autoLookbackMargin); bounded && from.Before(earliest) {
			log.WarnContextf(ctx, "collector auto backfill clamped beyond lookback space=%s dataset=%s skipped_from=%s clamped_to=%s",
				spaceID, key, from.UTC().Format(time.RFC3339), earliest.UTC().Format(time.RFC3339))
			from = earliest
		}
		// 扫到“现在 - 允许迟到”向下对齐（不含）：窗口里的根都已收盘并过了允许迟到，检查不会因还没到期而跳过其中任何一根，
		// “窗口内没有缺口就推进水位”不会越过没检查的根。实时采集失败的根在收盘加允许迟到之后的下一轮扫描就会被发现。
		to := alignDown(spaceID, frequency, now.Add(-scanLateness(segments, from)))
		if from.Before(to.Add(-autoScanWindow - autoScanOverlap)) {
			// 追赶：每次只向前推进一个窗口。判断时扣掉向前重叠的部分，否则 1h 等低频数据集每到新的整点都会被误判为落后，
			// 先扫到“整点 - 重叠”、下一轮再补到整点。
			to = from.Add(autoScanWindow)
		}
		if !from.Before(to) {
			continue
		}
		// 窗口展开的分块太多时对半缩小再试；缩到 10 分钟仍太多就跳过本轮，等下一轮。
		windowTo := to
		var jobID string
		var chunks int
		var submitErr error
		for {
			request := JobRequest{SpaceID: spaceID, DatasetID: datasetID, From: from, To: windowTo, Watermark: &WatermarkTarget{DatasetID: datasetID, Frequency: frequencyName}}
			jobID, chunks, submitErr = b.submit(ctx, request, store.BackfillSourceAuto, autoMaxChunks)
			if submitErr == nil || !errors.Is(submitErr, errTooManyChunks) || windowTo.Sub(from) <= 10*time.Minute {
				break
			}
			windowTo = alignDown(spaceID, frequency, from.Add(windowTo.Sub(from)/2))
			if !windowTo.After(from) {
				break
			}
		}
		if submitErr != nil {
			log.WarnContextf(ctx, "collector auto backfill scan failed space=%s dataset=%s: %v", spaceID, key, submitErr)
			continue
		}
		if jobID == "" {
			// 窗口内没有缺口：直接推进水位。
			if err := b.Store.SetWatermark(ctx, spaceID, datasetID, frequencyName, windowTo); err != nil {
				return err
			}
			continue
		}
		log.InfoContextf(ctx, "collector auto backfill job created space=%s dataset=%s job=%s chunks=%d", spaceID, key, jobID, chunks)
		// 扫描跑在自己的协程里、可能持续几分钟：建出作业就唤醒补采循环去认领，不等下一分钟的调度节拍。
		if b.Wake != nil {
			b.Wake()
		}
	}
	return nil
}
