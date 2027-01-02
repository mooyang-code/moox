package klinecheck

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"golang.org/x/time/rate"
	"trpc.group/trpc-go/trpc-go/log"
)

// 历史补齐（首次接入时把历史补到保留期与行情源都允许的深度）。
//
// 流程：采集计划的决策表为一个数据集写下第一行时间线（新数据集的“加一份”，或重新登记之后的第一份）→
// 时间线里有这个数据集、却还没有补齐记录 → 建补齐记录（此刻起下游不生效）→ 按标的分批拼缺口、建放行段（最新 ReleaseBars 根）的补采作业 →
// 放行段分块全部结束（失败分块重试一次）→ 记放行时间，下游开始工作 → 过 BackgroundDelay 后拼更早部分的作业 →
// 全部结束（失败分块再重试一次）→ 记 done。深度不超过放行根数时只有一段，补完直接记 done。
// 拼作业连续失败 seedMaxPrepareFailures 次记 failed，同样放行。
// “首次接入”只看补齐记录在不在：时间线只由决策表写，重新登记（Reset）把时间线与补齐记录一起清掉；
// 记录按（空间, 数据集, 频率）唯一，停掉后又加回来的数据集已有记录，不再补。

const (
	// seedDefaultSubjectsPerJob 是一个补齐作业最多放的标的数。
	seedDefaultSubjectsPerJob = 500
	// seedSampleWindow 是估计剩余时间用的采样窗口。
	seedSampleWindow = 10 * time.Minute
	// seedMaxPrepareFailures 是拼作业连续失败多少次后放弃（记 failed、放行下游）；拼作业每分钟重试一次。
	seedMaxPrepareFailures = 5
	// seedLookbackMargin 是补齐深度比行情源回看上限少留的余量：上限按函数执行时刻往回算，补齐要跑一阵子
	// （失败分块还要在全部结束后重试一次），目标起点正好压在上限上，每个标的最早的一块到执行时都已越界。
	seedLookbackMargin = 24 * time.Hour
	// seedWindowMargin 是补齐与自动补采分块执行前按回看上限动态截掉起点时多留的时间：覆盖限速排队、调用与函数内重试。
	seedWindowMargin = 5 * time.Minute
	// autoLookbackMargin 是自动巡检（AutoScan）与恢复追赶（Catchup）在建作业时相对回看上限预留的排队与复查余量（1 小时）：
	// 覆盖 500+ 标的并发排队及 3 分钟缺失复查等待（missingRecheckDelay），避免建作业时临界入窗的分块在排队或复查后越界失败。
	autoLookbackMargin = time.Hour
)

// SeedOptions 是历史补齐的参数与回调。
type SeedOptions struct {
	Enabled bool
	// ReleaseBars 是放行段每个标的的 K 线根数（按数据集自己的频率），不大于 0 表示不分段。
	ReleaseBars int
	// BackgroundDelay 是放行后过多久才拼更早部分的作业：这段时间留给放行段的合成与因子预载。
	BackgroundDelay time.Duration
	// SubjectsPerJob 是一个补齐作业最多放的标的数，不大于 0 用默认值。
	SubjectsPerJob int
	// MergeSessions 让日内分块跨休市区间合并（一个标的连续多个交易日一块），默认关闭由调用方打开：
	// 它要求行情源按“区间 + 根数”一次取回跨交易日的数据。
	MergeSessions bool
	// Depth 返回数据集的补齐深度（保留期、配置上限），不大于 0 表示不补。行情源的回看上限另由 Lookback 给出。
	Depth func(ctx context.Context, spaceID, datasetID, frequency string) (time.Duration, error)
	// Lookback 返回补采来源这个频率最多能往回取多久（按调用时刻算）；bounded 为假表示不限。为空表示不限。
	// 补齐深度不超过它减 seedLookbackMargin；分块执行时早于“此刻 − 回看上限”的部分截掉不补，不算失败。
	Lookback func(market marketfetch.PlanMarket, frequency string) (lookback time.Duration, bounded bool, err error)
	// Regions 返回市场补齐分块可用的云函数地域：必须是函数写入直达存储机的地域（入口主机就是存储机），
	// 经交易机转发的地域（带宽很小，会挤掉实时采集）不能算。为空时用补采函数提供方的全部地域。
	Regions func(spaceID, marketType string) []string
	// PreferredRegion 返回市场补齐优先用的地域（配置的 backfill_region，且在 Regions 之内），没有时返回空串：
	// 补齐先用它，它冷却或名额满了才换到其他地域；为空时各地域按分块号轮流。
	PreferredRegion func(spaceID, marketType string) string
	// Slots 返回空间补齐分块的认领上限（地域数 × SeedFunctionLimit(补采函数的预留并发)）；为空或返回值不大于 0 时用空间的补采并发上限。
	Slots func(ctx context.Context, spaceID string) int
	// RowsPerSecond、LocalRowsPerSecond 是补齐写 Storage 的全局速率上限与本地执行端的速率上限，不大于 0 表示不限。
	RowsPerSecond      float64
	LocalRowsPerSecond float64
}

type seedSample struct {
	at   time.Time
	done int
}

// SeedView 是补齐记录加上分块进度，给状态接口与下游用。
type SeedView struct {
	store.HistorySeed
	TotalChunks  int
	DoneChunks   int
	FailedChunks int
	// ReleaseTotalChunks、ReleaseDoneChunks 是放行段的分块数与已完成数。
	ReleaseTotalChunks int
	ReleaseDoneChunks  int
	// ReleasedBars 是已放行、仍在后台补齐时每个标的可用的根数，其余情况为 0。
	ReleasedBars int
	// ETA 按最近 10 分钟的速率估计剩余时间，不能估计时为 0。
	ETA time.Duration
}

func seedKey(spaceID, datasetID, frequency string) string {
	return spaceID + "|" + datasetID + "|" + frequency
}

func (b *Backfiller) seedSubjectsPerJob() int {
	if b.Seed.SubjectsPerJob > 0 {
		return b.Seed.SubjectsPerJob
	}
	return seedDefaultSubjectsPerJob
}

// seedRegions 返回市场补齐分块可用的云函数地域；没有时分块按任务的采集方式选执行端。
func (b *Backfiller) seedRegions(provider FunctionProvider, spaceID, marketType string) []string {
	if b.Seed.Regions != nil {
		return b.Seed.Regions(spaceID, marketType)
	}
	return provider.BackfillRegions(marketType)
}

// seedWindowStart 返回补齐分块此刻还能取到的最早 K 线开始时间（此刻 − 行情源回看上限 + seedWindowMargin，向上对齐）；
// 来源不限或查不到回看能力时 ok 为假。
func (b *Backfiller) seedWindowStart(ctx context.Context, market marketfetch.PlanMarket, frequencyName string) (time.Time, bool) {
	return b.lookbackWindowStart(ctx, market, frequencyName, seedWindowMargin)
}

func (b *Backfiller) lookbackWindowStart(ctx context.Context, market marketfetch.PlanMarket, frequencyName string, margin time.Duration) (time.Time, bool) {
	if b.Seed.Lookback == nil {
		return time.Time{}, false
	}
	frequency, err := marketdata.ParseFrequency(frequencyName)
	if err != nil {
		return time.Time{}, false
	}
	lookback, bounded, err := b.Seed.Lookback(market, frequencyName)
	if err != nil {
		log.WarnContextf(ctx, "collector history seed lookback unavailable market=%s frequency=%s: %v", market.MarketID, frequencyName, err)
		return time.Time{}, false
	}
	if !bounded || lookback <= margin {
		return time.Time{}, false
	}
	return alignUp(market.MarketID, frequency, b.now().Add(-lookback+margin)), true
}

// datasetLookbackStart 返回数据集补采来源按给定余量 margin 算出的最早可取 K 线开始时间；
// 来源支持任意区间、没有对应采集任务或未配置回看能力查询时 ok 为假。
func (b *Backfiller) datasetLookbackStart(ctx context.Context, spaceID, datasetID, frequencyName string, margin time.Duration) (time.Time, bool) {
	if b == nil || b.Seed.Lookback == nil || b.Routes == nil {
		return time.Time{}, false
	}
	plan, found, err := b.Routes.BackfillRoute(ctx, spaceID, datasetID, frequencyName)
	if err != nil {
		log.WarnContextf(ctx, "collector backfill lookback route unavailable space=%s dataset=%s|%s: %v", spaceID, datasetID, frequencyName, err)
		return time.Time{}, false
	}
	if !found {
		return time.Time{}, false
	}
	return b.lookbackWindowStart(ctx, plan.Market, frequencyName, margin)
}

// seedSlots 是补齐分块在空间里的认领上限（调用补采函数前另按函数占名额，见 runChunk）。
func (b *Backfiller) seedSlots(ctx context.Context, spaceID string) int {
	if b.Seed.Slots != nil {
		if n := b.Seed.Slots(ctx, spaceID); n > 0 {
			return n
		}
	}
	return b.maxInFlight(ctx, spaceID)
}

// waitSeedRate 在补齐分块调用执行端前按根数扣令牌：全局上限给实时写入留余量；本地执行端的数据要经交易机，另有更严的上限。
func (b *Backfiller) waitSeedRate(ctx context.Context, local bool, bars int) error {
	b.mu.Lock()
	if b.seedLimiter == nil && b.Seed.RowsPerSecond > 0 {
		b.seedLimiter = rate.NewLimiter(rate.Limit(b.Seed.RowsPerSecond), max(int(b.Seed.RowsPerSecond), MaxChunkBars))
	}
	if b.seedLocalLimiter == nil && b.Seed.LocalRowsPerSecond > 0 {
		b.seedLocalLimiter = rate.NewLimiter(rate.Limit(b.Seed.LocalRowsPerSecond), max(int(b.Seed.LocalRowsPerSecond), MaxChunkBars))
	}
	limiters := []*rate.Limiter{b.seedLimiter}
	if local {
		limiters = append(limiters, b.seedLocalLimiter)
	}
	b.mu.Unlock()
	for _, limiter := range limiters {
		if limiter == nil {
			continue
		}
		if err := limiter.WaitN(ctx, min(max(bars, 1), limiter.Burst())); err != nil {
			return err
		}
	}
	return nil
}

// SeedTick 是历史补齐的一轮推进（每个空间每分钟一次）：为新数据集建补齐，并推进补齐中的记录。
func (b *Backfiller) SeedTick(ctx context.Context, spaceID string) error {
	if !b.Seed.Enabled || b == nil || b.Checker == nil || b.Store == nil {
		return nil
	}
	if b.Paused != nil {
		if paused, err := b.Paused(ctx, spaceID); err != nil || paused {
			return err
		}
	}
	if err := b.startSeeds(ctx, spaceID); err != nil {
		log.WarnContextf(ctx, "collector history seed start failed space=%s: %v", spaceID, err)
	}
	return b.advanceSeeds(ctx, spaceID)
}

// startSeeds 为时间线里还没有补齐记录的数据集建记录并在后台拼作业。
func (b *Backfiller) startSeeds(ctx context.Context, spaceID string) error {
	timeline, err := b.loadTimeline(ctx, spaceID)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(timeline))
	for key := range timeline {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		segments := timeline[key]
		if len(segments) == 0 || !timeline.Active(key) {
			continue
		}
		effective := time.Unix(segments[0].From, 0).UTC()
		datasetID, frequency, _ := strings.Cut(key, "|")
		if _, exists, err := b.Store.HistorySeedOf(ctx, spaceID, datasetID, frequency); err != nil {
			return err
		} else if exists {
			continue
		}
		if err := b.beginSeed(ctx, spaceID, datasetID, frequency, effective, segments[0]); err != nil {
			log.WarnContextf(ctx, "collector history seed begin failed space=%s dataset=%s|%s: %v", spaceID, datasetID, frequency, err)
		}
	}
	return nil
}

// beginSeed 建补齐记录；深度为 0 的直接记 done。作业在后台拼，期间记录是 preparing。
func (b *Backfiller) beginSeed(ctx context.Context, spaceID, datasetID, frequencyName string, effective time.Time, first Segment) error {
	frequency, err := marketdata.ParseFrequency(frequencyName)
	if err != nil {
		return err
	}
	var depth time.Duration
	if b.Seed.Depth != nil {
		if depth, err = b.Seed.Depth(ctx, spaceID, datasetID, frequencyName); err != nil {
			return err
		}
	}
	if b.Seed.Lookback != nil && b.Routes != nil {
		plan, found, err := b.Routes.BackfillRoute(ctx, spaceID, datasetID, frequencyName)
		if err != nil {
			return err
		}
		if found {
			// 查不到回看能力（行情源目录里没有这个来源）时照常补、不按回看限深度：越界的分块会记失败、在状态里看得到，
			// 比补齐记录建不出来、下游直接生效却一根历史都没补要好。
			if lookback, bounded, err := b.Seed.Lookback(plan.Market, frequencyName); err != nil {
				log.WarnContextf(ctx, "collector history seed lookback unavailable space=%s dataset=%s|%s: %v", spaceID, datasetID, frequencyName, err)
			} else if bounded {
				depth = min(depth, lookback-seedLookbackMargin)
			}
		}
	}
	// 新记录（例如重新登记之后）的连续失败次数从零算，不沿用旧记录在本进程里留下的。
	b.clearPrepareFailures(seedKey(spaceID, datasetID, frequencyName))
	now := b.now()
	seed := store.HistorySeed{SpaceID: spaceID, DatasetID: datasetID, Frequency: frequencyName, Status: store.SeedPreparing, EffectiveFrom: effective, StartedAt: now}
	seed.TargetFrom = alignUp(spaceID, frequency, effective.Add(-depth))
	if depth <= 0 || !seed.TargetFrom.Before(effective) {
		seed.Status, seed.Note, seed.TargetFrom = store.SeedDone, "保留期或行情源不允许补更早的历史", effective
		seed.FinishedAt = &now
	}
	seed.ReleaseFrom = seed.TargetFrom
	if seed.Status == store.SeedPreparing && b.Seed.ReleaseBars > 0 {
		if seed.ReleaseFrom, err = b.releaseFrom(spaceID, frequency, frequencyName, seed.TargetFrom, effective); err != nil {
			return err
		}
	}
	created, err := b.Store.CreateHistorySeed(ctx, seed)
	if err != nil || !created || seed.Status == store.SeedDone {
		return err
	}
	// 第一行时间线在 Storage 确认登记时写，生效点还在未来（提前量几分钟）：记录先建好、下游先不生效，
	// 作业等到可以拼的时刻再拼（见 seedReadyAt，没到时由 advanceSeeds 接着做）。
	if !now.Before(seedReadyAt(spaceID, frequency, effective, first)) {
		b.prepareAsync(spaceID, seed, first)
	}
	return nil
}

// releaseFrom 返回放行段的起点：[起点, effective) 里按交易日历恰好有 ReleaseBars 根；整个补齐范围不足这么多时返回 target。
func (b *Backfiller) releaseFrom(spaceID string, frequency marketdata.Frequency, frequencyName string, target, effective time.Time) (time.Time, error) {
	step := frequency.Duration()
	if step <= 0 {
		step = 31 * 24 * time.Hour
	}
	// 成倍往回扩大窗口直到根数够（交易时段市场有休市，实际跨度比根数×周期长得多）。
	for span := step * time.Duration(b.Seed.ReleaseBars); ; span *= 2 {
		from := effective.Add(-span)
		if from.Before(target) {
			from = target
		}
		var starts []time.Time
		if err := b.Checker.eachTradingBar(spaceID, frequency, frequencyName, from, effective, func(t time.Time) { starts = append(starts, t) }); err != nil {
			return time.Time{}, err
		}
		if len(starts) > b.Seed.ReleaseBars {
			return starts[len(starts)-b.Seed.ReleaseBars], nil
		}
		if from.Equal(target) {
			return target, nil
		}
	}
}

// seedReadyAt 是可以拼补齐作业的时刻：生效点之前最后一根 K 线过了截止时间（收盘 + 计划段的 lateness）。
// 补齐范围是 [目标起点, 生效点)，实时采集从生效点起；早于这个时刻拼，检查按截止时间把最后一根当作还没到期排除，
// 补齐止于它之前，这一根两边都不管、巡检也不看（2026-11-25 港股 lateness 90 秒，06:50 生效、06:50:10 拼作业，06:45 那根全缺）。
func seedReadyAt(spaceID string, frequency marketdata.Frequency, effective time.Time, first Segment) time.Time {
	if closeAt, ok := markets.LastBarCloseBefore(spaceID, frequency, effective); ok {
		return closeAt.Add(time.Duration(first.LatenessS) * time.Second)
	}
	return alignUp(spaceID, frequency, effective).Add(time.Duration(first.LatenessS) * time.Second)
}

// prepareAsync 在后台拼补齐作业（preparing 拼放行段，running 拼更早的后台段）；同一个补齐在本进程里只拼一份。
func (b *Backfiller) prepareAsync(spaceID string, seed store.HistorySeed, first Segment) {
	key := seedKey(spaceID, seed.DatasetID, seed.Frequency)
	b.mu.Lock()
	if b.seedPreparing == nil {
		b.seedPreparing = map[string]bool{}
	}
	if b.seedPreparing[key] {
		b.mu.Unlock()
		return
	}
	b.seedPreparing[key] = true
	b.mu.Unlock()
	b.workers.Add(1)
	go func() {
		defer b.workers.Done()
		defer func() {
			b.mu.Lock()
			delete(b.seedPreparing, key)
			b.mu.Unlock()
		}()
		ctx := b.baseContext()
		prepare := b.prepareSeed
		if seed.Status == store.SeedRunning {
			prepare = b.prepareBackground
		}
		err := prepare(ctx, spaceID, seed, first)
		if err == nil {
			b.clearPrepareFailures(key)
			return
		}
		log.WarnContextf(ctx, "collector history seed prepare failed space=%s dataset=%s|%s: %v", spaceID, seed.DatasetID, seed.Frequency, err)
		b.prepareFailed(ctx, spaceID, seed, err)
	}()
}

// prepareFailed 记下一次拼作业失败。不到 seedMaxPrepareFailures 次时状态不变，下一轮推进时重新来过；
// 连续失败到次数（例如批次总被检查上限拒绝）记 failed、取消已建的作业并放行下游，原因写进说明，不让记录一直挡着下游。
// 说明写在库里最新的记录上（已建作业的 ID 已记在库里，不能用拼作业前的旧副本覆盖它们）。
func (b *Backfiller) prepareFailed(ctx context.Context, spaceID string, seed store.HistorySeed, cause error) {
	key := seedKey(spaceID, seed.DatasetID, seed.Frequency)
	b.mu.Lock()
	if b.seedFailures == nil {
		b.seedFailures = map[string]int{}
	}
	b.seedFailures[key]++
	failures := b.seedFailures[key]
	b.mu.Unlock()
	latest, ok, err := b.Store.HistorySeedOf(ctx, spaceID, seed.DatasetID, seed.Frequency)
	if err != nil || !ok {
		return
	}
	if failures < seedMaxPrepareFailures {
		latest.Note = fmt.Sprintf("拼补采作业失败（连续第 %d 次，到 %d 次放弃）：%v", failures, seedMaxPrepareFailures, cause)
		if _, err := b.Store.UpdateHistorySeed(ctx, latest, seed.Status); err != nil {
			log.WarnContextf(ctx, "collector history seed note write failed: %v", err)
		}
		return
	}
	now := b.now()
	latest.Status, latest.FinishedAt = store.SeedFailed, &now
	latest.Note = fmt.Sprintf("拼补采作业连续 %d 次失败，已放弃并放行下游：%v", failures, cause)
	// 先改状态再取消作业，与手动放行同一顺序：条件写没生效（已被手动放行）时作业已由放行取消。
	updated, err := b.Store.UpdateHistorySeed(ctx, latest, seed.Status)
	if err != nil {
		log.WarnContextf(ctx, "collector history seed failure write failed: %v", err)
		return
	}
	b.clearPrepareFailures(key)
	if !updated {
		return
	}
	if err := b.cancelJobs(ctx, latest.JobIDs); err != nil {
		log.WarnContextf(ctx, "collector history seed jobs cancel failed space=%s dataset=%s|%s: %v", spaceID, seed.DatasetID, seed.Frequency, err)
	}
	b.flushNotices(ctx, "seed:"+seed.DatasetID)
	log.WarnContextf(ctx, "collector history seed gave up space=%s dataset=%s|%s after %d prepare failures: %v", spaceID, seed.DatasetID, seed.Frequency, failures, cause)
}

// clearPrepareFailures 清掉补齐连续拼作业失败的次数。
func (b *Backfiller) clearPrepareFailures(key string) {
	b.mu.Lock()
	delete(b.seedFailures, key)
	b.mu.Unlock()
}

// seedBatchSize 估计一次检查放多少个标的：检查的（标的 × K 线）总数、返回的缺口数都有上限。
// bars 是每个标的应有的 K 线数（按交易日历，见 tradingBars）；gaps 是每个标的预计的缺口数：
// 合并时约 K 线数 ÷ MaxChunkBars，不合并时每个交易时段一段。
func seedBatchSize(perJob, bars, gaps int) int {
	batch := min(perJob, max(MaxCheckPoints/max(bars, 1), 1))
	return min(batch, max(MaxGaps*3/4/max(gaps, 1), 1))
}

// prepareSeed 拼放行段（只有一段时就是全部）的补采作业，拼完记 running。
func (b *Backfiller) prepareSeed(ctx context.Context, spaceID string, seed store.HistorySeed, first Segment) error {
	// 先把上一次没拼完留下的作业取消（拼作业的进程退出后重新来过）。
	if err := b.cancelJobs(ctx, seed.JobIDs); err != nil {
		return err
	}
	seed.JobIDs, seed.ReleaseJobIDs, seed.Note = nil, nil, ""
	from := seed.TargetFrom
	if seed.Staged() {
		from = seed.ReleaseFrom
	}
	// 补到生效点为止（含生效点前最后一根）：只在 seedReadyAt 之后拼，这一根已过截止时间，检查不会把它排除。
	aborted, err := b.buildSeedJobs(ctx, spaceID, &seed, first, from, seed.EffectiveFrom, true)
	if err != nil || aborted {
		return err
	}
	seed.BackgroundReady = !seed.Staged()
	if !seed.Staged() && len(seed.JobIDs) == 0 {
		now := b.now()
		seed.Status, seed.Note, seed.FinishedAt = store.SeedDone, "没有缺口需要补", &now
	} else {
		// 分两段而放行段没有缺口时，下一轮推进直接放行。
		seed.Status = store.SeedRunning
	}
	updated, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedPreparing)
	if err != nil {
		return err
	}
	if !updated {
		return b.cancelJobs(ctx, seed.JobIDs)
	}
	return nil
}

// prepareBackground 拼放行段之前更早部分的补采作业，拼完记 BackgroundReady。
func (b *Backfiller) prepareBackground(ctx context.Context, spaceID string, seed store.HistorySeed, first Segment) error {
	release := map[string]bool{}
	for _, id := range seed.ReleaseJobIDs {
		release[id] = true
	}
	var stale []string
	for _, id := range seed.JobIDs {
		if !release[id] {
			stale = append(stale, id)
		}
	}
	if err := b.cancelJobs(ctx, stale); err != nil {
		return err
	}
	seed.JobIDs, seed.Note = append([]string(nil), seed.ReleaseJobIDs...), ""
	aborted, err := b.buildSeedJobs(ctx, spaceID, &seed, first, seed.TargetFrom, seed.ReleaseFrom, false)
	if err != nil || aborted {
		return err
	}
	seed.BackgroundReady = true
	updated, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedRunning)
	if err != nil {
		return err
	}
	if !updated {
		return b.cancelJobs(ctx, seed.JobIDs)
	}
	return nil
}

// buildSeedJobs 按标的分批检查 [from, to) 的缺口、建补采作业，每建一个作业就记进补齐记录。
// 记录的状态变了（手动放行）时取消已建的作业并返回 aborted。
func (b *Backfiller) buildSeedJobs(ctx context.Context, spaceID string, seed *store.HistorySeed, first Segment, from, to time.Time, release bool) (aborted bool, err error) {
	frequency, err := marketdata.ParseFrequency(seed.Frequency)
	if err != nil {
		return false, err
	}
	subjects := uniqueSorted(first.Subjects)
	// 根数按交易日历数，与检查的预检同一套数法（tradingBars），批次才过得了预检。
	bars, sessions, err := b.Checker.tradingBars(spaceID, frequency, seed.Frequency, from, to)
	if err != nil {
		return false, err
	}
	merge := b.Seed.MergeSessions
	gapsPerSubject := bars/MaxChunkBars + 2
	if !merge {
		gapsPerSubject += sessions
	}
	batchSize := seedBatchSize(b.seedSubjectsPerJob(), bars, gapsPerSubject)
	for start := 0; start < len(subjects); start += batchSize {
		batch := subjects[start:min(start+batchSize, len(subjects))]
		id, err := b.submitSeedBatch(ctx, spaceID, *seed, batch, from, to, merge)
		if err != nil {
			return false, err
		}
		if id == "" {
			continue
		}
		seed.JobIDs = append(seed.JobIDs, id)
		if release {
			seed.ReleaseJobIDs = append(seed.ReleaseJobIDs, id)
		}
		// 条件写：记录已被手动放行就不再往里加，并取消已建的作业（含刚建的这个）。
		updated, err := b.Store.UpdateHistorySeed(ctx, *seed, seed.Status)
		if err != nil {
			return false, err
		}
		if !updated {
			return true, b.cancelJobs(ctx, seed.JobIDs)
		}
	}
	return false, nil
}

func (b *Backfiller) cancelJobs(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if err := b.Store.CancelJob(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// submitSeedBatch 检查一批标的的缺口并建一个补采作业；没有缺口返回空作业 ID。
// 检查结果被截断（缺口数超过 MaxGaps）时直接返回错误，不拆批重来：advanceSeeds 每分钟重拼同一批、再次截断，
// 连续 seedMaxPrepareFailures 次后记 failed 放行（见 prepareFailed）。批大小按全新数据集的缺口数估计（seedBatchSize），
// 只有补齐区间里已有零碎数据、缺口数远超估计时才会截断（已知差别，见采集.md 第 3b 节）。
func (b *Backfiller) submitSeedBatch(ctx context.Context, spaceID string, seed store.HistorySeed, batch []string, from, to time.Time, merge bool) (string, error) {
	request := Request{SpaceID: spaceID, DatasetID: seed.DatasetID, Subjects: batch, From: from, To: to, FullHistory: true, MergeSessions: merge, MaxGapBars: MaxChunkBars}
	result, err := b.Checker.Check(ctx, request)
	if err != nil {
		return "", err
	}
	if result.Truncated {
		if len(batch) < 2 {
			return "", fmt.Errorf("标的 %s 的缺口数超过 %d", batch[0], MaxGaps)
		}
		return "", fmt.Errorf("一批 %d 个标的的缺口数超过 %d，调小 history_seed.subjects_per_job", len(batch), MaxGaps)
	}
	var gaps []Gap
	for _, gap := range result.Gaps {
		if gap.Frequency == seed.Frequency {
			gaps = append(gaps, gap)
		}
	}
	if len(gaps) == 0 {
		return "", nil
	}
	// 补历史按正在运行的策略现算避让（Tick 时读 RunningAvoid）：系统初始化时还没有策略在跑，全速补齐。
	job := store.BackfillJob{SpaceID: spaceID, Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap, DatasetID: seed.DatasetID, Frequency: seed.Frequency, From: from, To: to, Avoid: avoidwindow.Auto}
	id, _, err := b.createJob(ctx, job, gaps, MaxChunksPerJob)
	return id, err
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

// advanceSeeds 推进补齐中的记录：放行段结束即放行，过了延后时间拼后台段；全部结束后有失败分块先重试一次，之后记 done。
func (b *Backfiller) advanceSeeds(ctx context.Context, spaceID string) error {
	seeds, err := b.Store.HistorySeeds(ctx, spaceID, true)
	if err != nil {
		return err
	}
	now := b.now()
	for _, seed := range seeds {
		key := seedKey(spaceID, seed.DatasetID, seed.Frequency)
		switch seed.Status {
		case store.SeedPreparing:
			// 本进程没有在拼它（进程重启过，或到了可以拼的时刻）：重新拼。
			b.mu.Lock()
			busy := b.seedPreparing[key]
			b.mu.Unlock()
			if busy {
				continue
			}
			first, ok, err := b.firstSegment(ctx, spaceID, seed)
			if err != nil {
				return err
			}
			if !ok {
				// 时间线里已经没有这个数据集（生效点之前又停止了采集）：没有可补的标的，记 done 放行，不让记录一直挡着下游。
				if err := b.cancelJobs(ctx, seed.JobIDs); err != nil {
					return err
				}
				seed.Status, seed.FinishedAt, seed.Note = store.SeedDone, &now, "生效前已停止采集，不补"
				if _, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedPreparing); err != nil {
					return err
				}
				continue
			}
			frequency, err := marketdata.ParseFrequency(seed.Frequency)
			if err != nil {
				return err
			}
			if !now.Before(seedReadyAt(spaceID, frequency, seed.EffectiveFrom, first)) {
				b.prepareAsync(spaceID, seed, first)
			}
		case store.SeedRunning:
			counts, err := b.Store.ChunkStatusCountsOf(ctx, seed.JobIDs)
			if err != nil {
				return err
			}
			total := sumCounts(counts)
			b.recordSample(key, now, total[store.BackfillSucceeded])
			if seed.Staged() && seed.ReleasedAt == nil {
				if err := b.advanceRelease(ctx, seed, counts); err != nil {
					return err
				}
				continue
			}
			if seed.Staged() && !seed.BackgroundReady {
				if err := b.startBackground(ctx, seed); err != nil {
					return err
				}
				continue
			}
			if total[store.BackfillQueued] > 0 || total[store.BackfillRunning] > 0 {
				continue
			}
			if total[store.BackfillFailed] > 0 && !seed.Retried {
				if err := b.retryFailedSeedJobs(ctx, seed, counts, false); err != nil {
					return err
				}
				continue
			}
			// 先封存本次补齐的补写通知再记结束时间：合成侧按“确认时间不晚于结束时间”忽略这些事件，改由全量作业处理。
			b.flushNotices(ctx, "seed:"+seed.DatasetID)
			finished := b.now()
			seed.Status, seed.FinishedAt = store.SeedDone, &finished
			if failed := total[store.BackfillFailed]; failed > 0 {
				seed.Note = fmt.Sprintf("%d 个分块失败（已重试），用 collector kline check 查缺口再手动补采", failed)
			}
			if _, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedRunning); err != nil {
				return err
			}
			b.dropSamples(key)
			log.InfoContextf(ctx, "collector history seed finished space=%s dataset=%s|%s failed=%d", spaceID, seed.DatasetID, seed.Frequency, total[store.BackfillFailed])
		}
	}
	return nil
}

// advanceRelease 推进放行段：分块全部结束后有失败的先重试一次，之后不论结果都放行。
func (b *Backfiller) advanceRelease(ctx context.Context, seed store.HistorySeed, counts map[string]map[string]int) error {
	release := make(map[string]map[string]int, len(seed.ReleaseJobIDs))
	for _, id := range seed.ReleaseJobIDs {
		release[id] = counts[id]
	}
	total := sumCounts(release)
	if total[store.BackfillQueued] > 0 || total[store.BackfillRunning] > 0 {
		return nil
	}
	if total[store.BackfillFailed] > 0 && !seed.ReleaseRetried {
		return b.retryFailedSeedJobs(ctx, seed, release, true)
	}
	released, err := b.Store.MarkHistorySeedReleased(ctx, seed.SpaceID, seed.DatasetID, seed.Frequency, b.now())
	if err != nil || !released {
		return err
	}
	b.dropSamples(seedKey(seed.SpaceID, seed.DatasetID, seed.Frequency))
	b.flushNotices(ctx, "seed:"+seed.DatasetID)
	log.InfoContextf(ctx, "collector history seed released space=%s dataset=%s|%s failed=%d", seed.SpaceID, seed.DatasetID, seed.Frequency, total[store.BackfillFailed])
	return nil
}

// retryFailedSeedJobs 把有失败分块的作业整批重试一次。单事务原子校验并重试：只要任一失败作业尚未被 Tick 改完状态，
// 整个事务回滚不改动任何作业，等下一轮再一起重试，消除多作业部分重试竞态。
func (b *Backfiller) retryFailedSeedJobs(ctx context.Context, seed store.HistorySeed, counts map[string]map[string]int, beforeRelease bool) error {
	var failedJobIDs []string
	for id, perJob := range counts {
		if perJob[store.BackfillFailed] > 0 {
			failedJobIDs = append(failedJobIDs, id)
		}
	}
	sort.Strings(failedJobIDs)
	_, err := b.Store.RetryHistorySeed(ctx, seed.SpaceID, seed.DatasetID, seed.Frequency, failedJobIDs, beforeRelease)
	if errors.Is(err, store.ErrJobNotRetryable) {
		return nil
	}
	return err
}

// startBackground 在放行过了 BackgroundDelay 之后拼后台段；数据集已停止采集时直接记 done。
func (b *Backfiller) startBackground(ctx context.Context, seed store.HistorySeed) error {
	now := b.now()
	if now.Before(seed.ReleasedAt.Add(b.Seed.BackgroundDelay)) {
		return nil
	}
	key := seedKey(seed.SpaceID, seed.DatasetID, seed.Frequency)
	b.mu.Lock()
	busy := b.seedPreparing[key]
	b.mu.Unlock()
	if busy {
		return nil
	}
	first, ok, err := b.firstSegment(ctx, seed.SpaceID, seed)
	if err != nil {
		return err
	}
	if !ok {
		seed.Status, seed.FinishedAt, seed.Note = store.SeedDone, &now, "已停止采集，更早的历史不补"
		_, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedRunning)
		return err
	}
	b.prepareAsync(seed.SpaceID, seed, first)
	return nil
}

func (b *Backfiller) firstSegment(ctx context.Context, spaceID string, seed store.HistorySeed) (Segment, bool, error) {
	timeline, err := b.loadTimeline(ctx, spaceID)
	if err != nil {
		return Segment{}, false, err
	}
	segments := timeline[DatasetKey(seed.DatasetID, seed.Frequency)]
	if len(segments) == 0 {
		return Segment{}, false, nil
	}
	return segments[0], true, nil
}

func sumCounts(counts map[string]map[string]int) map[string]int {
	total := map[string]int{}
	for _, perJob := range counts {
		for status, n := range perJob {
			total[status] += n
		}
	}
	return total
}

func (b *Backfiller) recordSample(key string, at time.Time, done int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.seedSamples == nil {
		b.seedSamples = map[string][]seedSample{}
	}
	samples := append(b.seedSamples[key], seedSample{at: at, done: done})
	for len(samples) > 1 && at.Sub(samples[0].at) > seedSampleWindow {
		samples = samples[1:]
	}
	b.seedSamples[key] = samples
}

func (b *Backfiller) dropSamples(key string) {
	b.mu.Lock()
	delete(b.seedSamples, key)
	b.mu.Unlock()
}

// SeedRecords 返回全部补齐记录（含已结束的，不统计分块）。
func (b *Backfiller) SeedRecords(ctx context.Context, spaceID string) ([]store.HistorySeed, error) {
	return b.Store.HistorySeeds(ctx, spaceID, false)
}

// SeedViews 返回补齐记录与分块进度（补齐中的排前）；onlyActive 只返回补齐中的。spaceID 为空返回全部空间。
func (b *Backfiller) SeedViews(ctx context.Context, spaceID string, onlyActive bool) ([]SeedView, error) {
	seeds, err := b.Store.HistorySeeds(ctx, spaceID, onlyActive)
	if err != nil {
		return nil, err
	}
	views := make([]SeedView, 0, len(seeds))
	for _, seed := range seeds {
		view := SeedView{HistorySeed: seed}
		if seed.Released() {
			view.ReleasedBars = b.Seed.ReleaseBars
		}
		if len(seed.JobIDs) > 0 {
			counts, err := b.Store.ChunkStatusCountsOf(ctx, seed.JobIDs)
			if err != nil {
				return nil, err
			}
			total := sumCounts(counts)
			view.DoneChunks, view.FailedChunks = total[store.BackfillSucceeded], total[store.BackfillFailed]
			for _, n := range total {
				view.TotalChunks += n
			}
			releaseRemaining := 0
			for _, id := range seed.ReleaseJobIDs {
				for status, n := range counts[id] {
					view.ReleaseTotalChunks += n
					switch status {
					case store.BackfillSucceeded:
						view.ReleaseDoneChunks += n
					case store.BackfillQueued, store.BackfillRunning:
						releaseRemaining += n
					}
				}
			}
			if seed.Status == store.SeedRunning {
				key := seedKey(seed.SpaceID, seed.DatasetID, seed.Frequency)
				remaining := view.TotalChunks - view.DoneChunks - view.FailedChunks
				// 放行前下游只等放行段。
				if seed.Staged() && seed.ReleasedAt == nil {
					remaining = releaseRemaining
				}
				view.ETA = b.seedETA(key, remaining)
				if note := b.seedPausedNote(key); note != "" {
					view.Note = note
				}
			}
		}
		views = append(views, view)
	}
	return views, nil
}

// seedETA 按采样窗口里的完成速率估计剩余时间；样本不足或没有进展时返回 0。
func (b *Backfiller) seedETA(key string, remaining int) time.Duration {
	b.mu.Lock()
	samples := b.seedSamples[key]
	b.mu.Unlock()
	if remaining <= 0 || len(samples) < 2 {
		return 0
	}
	first, last := samples[0], samples[len(samples)-1]
	elapsed, done := last.at.Sub(first.at), last.done-first.done
	if elapsed <= 0 || done <= 0 {
		return 0
	}
	return time.Duration(float64(remaining) / (float64(done) / elapsed.Seconds()) * float64(time.Second))
}

// SkipSeeds 手动放行：取消补齐中的作业、记 skipped，已经补进去的数据保留。datasetID 为空表示空间内全部补齐中的数据集，返回放行的个数。
func (b *Backfiller) SkipSeeds(ctx context.Context, spaceID, datasetID string) (int, error) {
	seeds, err := b.Store.HistorySeeds(ctx, spaceID, true)
	if err != nil {
		return 0, err
	}
	skipped := 0
	now := b.now()
	for _, seed := range seeds {
		if datasetID != "" && seed.DatasetID != datasetID {
			continue
		}
		seed.Status, seed.FinishedAt, seed.Note = store.SeedSkipped, &now, "用户手动放行"
		// 先改状态再取消作业：拼作业的协程每建一个作业前都会看状态，看到不是 preparing 就停下并取消它已建的作业。
		if _, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedPreparing, store.SeedRunning); err != nil {
			return skipped, err
		}
		if err := b.cancelJobs(ctx, seed.JobIDs); err != nil {
			return skipped, err
		}
		b.dropSamples(seedKey(spaceID, seed.DatasetID, seed.Frequency))
		skipped++
	}
	if skipped > 0 {
		b.flushNotices(ctx, "seed-skip")
	}
	return skipped, nil
}
