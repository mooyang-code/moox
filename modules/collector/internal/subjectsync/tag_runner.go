package subjectsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/tagattr"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/robfig/cron"
	"trpc.group/trpc-go/trpc-go/log"
)

type TagStore interface {
	ListTags(context.Context) ([]*pb.Tag, error)
	ApplyTagSnapshot(context.Context, string, string, []*pb.TagSnapshotItem) error
	// UpdateSubjectAttributes 合并更新已有标的的属性，值没变的不写。
	UpdateSubjectAttributes(ctx context.Context, spaceID string, items []*pb.SubjectAttributes) (int, int, error)
	// ListTagMembers 读标签成员（含交易状态）；只在快照带交易所原始状态（币安）时用到。
	ListTagMembers(ctx context.Context, spaceID, tagID, status string) ([]*pb.TagMember, error)
}

// RunStore 保存标签的同步运行结果（Collector 自己的库）：调度判断读它，结果写它。
type RunStore interface {
	List(ctx context.Context, spaceID string) ([]domain.TagSyncRun, error)
	Record(ctx context.Context, run domain.TagSyncRun) error
}

type TagRunner struct {
	Store   TagStore
	Runs    RunStore
	Listers Listers
	// IndexListers 用于带 sync.index 的标签：同步指数成分股。
	IndexListers IndexListers
	// Categories 按数据源（sync.source）给出基础币的产品分类，用于带 sync.exclude_categories 的标签。
	Categories CategoryListers
	// HKQuotes 可选按标的 ID 批量拉取港股实时快照（提取第 60 字段每手股数 LotSize 持久化至 Storage 属性）；为空时跳过。
	HKQuotes     func(ctx context.Context, ids []string) (map[string]stockquote.Quote, error)
	FetchTimeout time.Duration
	Now          func() time.Time
	Metrics      *Metrics
	// Attention 上报内置标签的巡检结果（见 tagAttentionItems），为空时不上报；AttentionKind 是上报用的种类。
	Attention     AttentionReporter
	AttentionKind string
	// KeepHaltedMembers 表示交易状态检测在管带交易所原始状态的市场（crypto）：已是成员、临时不可交易（BREAK 等）的交易对留在
	// 标签里交给它标成停牌。关掉时快照只留正常交易的，否则这些成员会留在标签里却没人标成停牌、照常被采集。
	KeepHaltedMembers bool
	// RetryDelays 是快照取数失败或校验不通过时在本次同步内重试前的等待（默认 2 秒、4 秒，共 3 次）；
	// 都失败就保持原成员不变并上报失败，绝不用一份残缺的快照更新成员。
	RetryDelays []time.Duration
	// ActiveSpaces 返回有启用采集任务的空间：定时同步与关注项只处理这些空间的标签（没启动的空间不定时拉外网、不报问题，
	// 启动空间时由 setup start-space 显式同步）。为空时处理全部标签；读失败时本轮也处理全部标签。
	ActiveSpaces func(context.Context) ([]string, error)

	// failures 是各标签连续失败的次数，决定隔多久再试；只在内存里，重启后从头算。
	failuresMu sync.Mutex
	failures   map[string]int

	// knownLot 缓存已确认写入 Storage 的港股每手股数，避免每日同步手数未变时重复改写 lot_size_as_of 递增 subjects_revision。
	lotMu    sync.Mutex
	knownLot map[string]int64
}

// 同步失败后隔多久再试：第一次 10 分钟，之后翻倍，最长 30 分钟；到了 cron 的时间照常运行。
const (
	tagRetryMin = 10 * time.Minute
	tagRetryMax = 30 * time.Minute
)

func (r *TagRunner) retryDelay(key string) time.Duration {
	r.failuresMu.Lock()
	defer r.failuresMu.Unlock()
	delay := tagRetryMin
	for range r.failures[key] - 1 {
		delay = min(delay*2, tagRetryMax)
	}
	return delay
}

// noteResult 记下一次同步的成败。
func (r *TagRunner) noteResult(key string, err error) {
	r.failuresMu.Lock()
	defer r.failuresMu.Unlock()
	if err == nil {
		delete(r.failures, key)
		return
	}
	if r.failures == nil {
		r.failures = make(map[string]int)
	}
	r.failures[key]++
}

// activeTags 只留下有启用采集任务的空间的标签。
func (r *TagRunner) activeTags(ctx context.Context, tags []*pb.Tag) []*pb.Tag {
	if r.ActiveSpaces == nil {
		return tags
	}
	spaces, err := r.ActiveSpaces(ctx)
	if err != nil {
		log.WarnContextf(ctx, "list spaces with enabled tasks: %v", err)
		return tags
	}
	active := make(map[string]bool, len(spaces))
	for _, space := range spaces {
		active[strings.ToLower(space)] = true
	}
	out := make([]*pb.Tag, 0, len(tags))
	for _, tag := range tags {
		if active[strings.ToLower(tag.GetSpaceId())] {
			out = append(out, tag)
		}
	}
	return out
}

var defaultSnapshotRetryDelays = []time.Duration{2 * time.Second, 4 * time.Second}

func probing(tag *pb.Tag) bool {
	if tag == nil {
		return false
	}
	// 只有 auto 标签同步权威成员快照；manual 标签的成员由人维护。
	return strings.EqualFold(tag.GetMode(), "auto") && tagattr.Source(tag) != "" && tagattr.MarketType(tag) != ""
}

// tagDue 判断标签的标的同步是否到期：没有运行记录、标签在上次运行后被改过（含同步配置）、上次失败并且过了 retryDelay，或按 cron 到点了。
// 日频标签失败后不能等到下一次 cron：成员名单会旧一整天，周五失败要等到周一。
func tagDue(tag *pb.Tag, run *domain.TagSyncRun, now time.Time, retryDelay time.Duration) (bool, error) {
	if tag == nil || run == nil || run.LastRunAt.IsZero() {
		return true, nil
	}
	if updated := tag.GetUpdatedAt(); updated > 0 && time.UnixMilli(updated).After(run.LastRunAt) {
		return true, nil
	}
	schedule, err := cron.ParseStandard(tagattr.Cron(tag))
	if err != nil {
		return false, err
	}
	loc, err := time.LoadLocation(tagattr.Timezone(tag))
	if err != nil {
		return false, err
	}
	if run.LastStatus == domain.TagSyncFailed && !now.Before(run.LastRunAt.Add(retryDelay)) {
		return true, nil
	}
	return !schedule.Next(run.LastRunAt.In(loc)).After(now), nil
}

func (r *TagRunner) RunOnce(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tags, err := r.Store.ListTags(ctx)
	if err != nil {
		log.ErrorContextf(ctx, "list tags: %v", err)
		return err
	}
	tags = r.activeTags(ctx, tags)
	now := r.clock()
	runs, err := r.runsByTag(ctx)
	if err != nil {
		log.ErrorContextf(ctx, "list tag sync runs: %v", err)
		return err
	}
	var failures error
	synced := false
	for _, tag := range tags {
		if err := ctx.Err(); err != nil {
			// 本轮没跑完（前面的慢标签把超时用光了）：先按开头读到的状态上报一次，否则已经失败的标签
			// 会一直停在上一轮的结论上不报出来。
			r.reportTagAttention(tags, runs, now)
			return errors.Join(failures, err)
		}
		key := tagKey(tag.GetSpaceId(), tag.GetTagId())
		run := runs[key]
		if r.Metrics != nil {
			r.Metrics.observeTagInventory(tag, run)
		}
		if !probing(tag) {
			continue
		}
		due, err := tagDue(tag, run, now, r.retryDelay(key))
		if err != nil {
			log.ErrorContextf(ctx, "tag %s/%s schedule: %v", tag.GetSpaceId(), tag.GetTagId(), err)
			failures = errors.Join(failures, err)
			continue
		}
		if due {
			synced = true
			_, runErr := r.runTag(ctx, tag, now)
			failures = errors.Join(failures, runErr)
		}
	}
	// 本轮跑过同步：重读一次标签清单与运行记录再上报。开头那份是同步前的状态，直接拿它上报会把刚修好的标签
	// 报成当前故障——全新安装的第一轮尤其明显（8 个种子标签同时没有成员、没有运行记录，而首轮拉完几个外网
	// 快照往往跨过下一分钟的触发点，这条假 critical 能挺过 Monitor 的 60 秒宽限真的推出去，还会让紧随其后的
	// setup verify、doctor 误判）。没到期、没跑同步的常规轮次不会多读这两次。
	if synced && r.Attention != nil && ctx.Err() == nil {
		if freshTags, freshRuns, err := r.tagState(ctx); err != nil {
			log.WarnContextf(ctx, "reread tags for attention: %v", err)
		} else {
			tags, runs = freshTags, freshRuns
		}
	}
	// 读标签或运行记录失败时上面已经返回，保持上一轮的结论，不会因为 Storage 暂时读不到就报一轮正常或异常。
	r.reportTagAttention(tags, runs, r.clock())
	return failures
}

func tagKey(spaceID, tagID string) string { return spaceID + "/" + tagID }

// clock 返回本次判断用的时刻（测试可用 Now 固定）。
func (r *TagRunner) clock() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// tagState 读一次标签清单与运行记录，供上报关注项用。
func (r *TagRunner) tagState(ctx context.Context) ([]*pb.Tag, map[string]*domain.TagSyncRun, error) {
	tags, err := r.Store.ListTags(ctx)
	if err != nil {
		return nil, nil, err
	}
	tags = r.activeTags(ctx, tags)
	runs, err := r.runsByTag(ctx)
	if err != nil {
		return nil, nil, err
	}
	return tags, runs, nil
}

// reportTagAttention 上报内置标签的巡检结果；没有配置上报器时什么都不做。
func (r *TagRunner) reportTagAttention(tags []*pb.Tag, runs map[string]*domain.TagSyncRun, now time.Time) {
	if r.Attention == nil {
		return
	}
	r.Attention.Set("subject_tags", tagAttentionItems(r.AttentionKind, tags, runs, now))
}

// runsByTag 一次读出所有标签的运行记录，按（空间，标签）索引。
func (r *TagRunner) runsByTag(ctx context.Context) (map[string]*domain.TagSyncRun, error) {
	out := map[string]*domain.TagSyncRun{}
	if r.Runs == nil {
		return out, nil
	}
	runs, err := r.Runs.List(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range runs {
		out[tagKey(runs[i].SpaceID, runs[i].TagID)] = &runs[i]
	}
	return out, nil
}

// record 把一次运行结果写进 Collector 的库；写不进去只记日志，不影响本次同步的结果。
func (r *TagRunner) record(ctx context.Context, tag *pb.Tag, runAt time.Time, runErr error) {
	r.noteResult(tagKey(tag.GetSpaceId(), tag.GetTagId()), runErr)
	if r.Runs == nil {
		return
	}
	run := domain.TagSyncRun{SpaceID: tag.GetSpaceId(), TagID: tag.GetTagId(), LastRunAt: runAt, LastStatus: domain.TagSyncSuccess}
	if runErr != nil {
		run.LastStatus, run.LastError = domain.TagSyncFailed, runErr.Error()
	}
	if err := r.Runs.Record(ctx, run); err != nil {
		log.ErrorContextf(ctx, "record tag %s/%s sync run: %v", tag.GetSpaceId(), tag.GetTagId(), err)
	}
}

func (r *TagRunner) runTag(ctx context.Context, tag *pb.Tag, runAt time.Time) (int, error) {
	boardFilter, err := parseBoardFilter(tag)
	if err != nil {
		log.WarnContextf(ctx, "tag %s/%s run failed: %v", tag.GetSpaceId(), tag.GetTagId(), err)
		if r.Metrics != nil {
			r.Metrics.observeTagFailure(tag)
		}
		r.record(ctx, tag, runAt, err)
		return 0, err
	}
	timeout := r.FetchTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	delays := r.RetryDelays
	if delays == nil {
		delays = defaultSnapshotRetryDelays
	}
	instruments, err := r.fetchSnapshot(fetchCtx, tag)
	for attempt := 0; err != nil && snapshotRetryable(err) && attempt < len(delays) && fetchCtx.Err() == nil; attempt++ {
		log.WarnContextf(ctx, "tag %s/%s snapshot attempt %d failed, retrying: %v", tag.GetSpaceId(), tag.GetTagId(), attempt+1, err)
		select {
		case <-time.After(delays[attempt]):
		case <-fetchCtx.Done():
		}
		instruments, err = r.fetchSnapshot(fetchCtx, tag)
	}
	usedFallback := false
	if err != nil && tagattr.FallbackSource(tag) != "" && tagattr.Index(tag) == "" {
		instruments, err = r.fallbackSnapshot(ctx, tag, timeout, boardFilter, err)
		usedFallback = true
	}
	subjects := 0
	var items []*pb.TagSnapshotItem
	if err == nil && !usedFallback {
		instruments, err = applyBoardFilter(tag, boardFilter, instruments)
	}
	if err == nil {
		instruments, err = applyContractType(tag, instruments)
	}
	if err == nil {
		instruments, err = r.applyExclusions(ctx, tag, instruments, timeout)
	}
	if err == nil {
		instruments, err = r.keepTradable(ctx, tag, instruments)
	}
	if err == nil && strings.EqualFold(tag.GetSpaceId(), "stockhk") && r.HKQuotes != nil && len(instruments) > 0 {
		hkIDs := make([]string, 0, len(instruments))
		for _, inst := range instruments {
			if inst.SubjectID != "" {
				hkIDs = append(hkIDs, inst.SubjectID)
			}
		}
		quoteCtx, qCancel := context.WithTimeout(ctx, timeout)
		quotes, qErr := r.HKQuotes(quoteCtx, hkIDs)
		qCancel()
		if qErr != nil {
			log.WarnContextf(ctx, "tag %s/%s fetch hk lot_size quotes failed (continuing constituent sync): %v", tag.GetSpaceId(), tag.GetTagId(), qErr)
		}
		if len(quotes) > 0 {
			asOf := runAt.UTC().Format("2006-01-02")
			for i := range instruments {
				if q, ok := quotes[instruments[i].SubjectID]; ok && q.LotSize > 0 {
					instruments[i].LotSize = q.LotSize
					instruments[i].LotSizeAsOf = asOf
				}
			}
		}
	}
	if err == nil {
		items, err = snapshotItems(tag, instruments)
	}
	var existingLots map[string]int64
	if err == nil && strings.EqualFold(tag.GetSpaceId(), "stockhk") {
		if existingMembers, lErr := r.Store.ListTagMembers(ctx, tag.GetSpaceId(), tag.GetTagId(), "active"); lErr == nil {
			existingLots = make(map[string]int64, len(existingMembers))
			for _, m := range existingMembers {
				id := m.GetSubject().GetSubjectId()
				if rawLot := strings.TrimSpace(m.GetSubject().GetAttributes()["lot_size"]); rawLot != "" {
					if v, perr := strconv.ParseInt(rawLot, 10, 64); perr == nil && v > 0 {
						existingLots[id] = v
					}
				}
			}
		}
	}
	if err == nil {
		log.InfoContextf(ctx, "tag %s/%s applying snapshot subjects=%d", tag.GetSpaceId(), tag.GetTagId(), len(items))
		err = r.Store.ApplyTagSnapshot(ctx, tag.GetSpaceId(), tag.GetTagId(), items)
		subjects = len(items)
	}
	if err == nil && (tagattr.ContractType(tag) == tagattr.ContractTradFi || strings.EqualFold(tag.GetSpaceId(), "stockhk")) {
		// 快照只给新建标的写初始属性：股票类永续的 pair 与港股已有标的的 lot_size 都需合并更新到既有标的上；
		// 停牌空行无 lot_size 时跳过（不覆盖旧值），手数与库内现值相同时亦跳过（不因日期刷新无谓递增 subjects_revision）。
		isHK := strings.EqualFold(tag.GetSpaceId(), "stockhk")
		attributes := make([]*pb.SubjectAttributes, 0, len(items))
		for _, item := range items {
			attrs := item.GetAttributes()
			if isHK {
				rawLot := strings.TrimSpace(attrs["lot_size"])
				if rawLot == "" {
					continue
				}
				lot, perr := strconv.ParseInt(rawLot, 10, 64)
				if perr != nil || lot <= 0 {
					continue
				}
				cacheKey := tag.GetSpaceId() + "/" + item.GetSubjectId()
				r.lotMu.Lock()
				cached := r.knownLot[cacheKey]
				r.lotMu.Unlock()
				if cached == lot || (existingLots != nil && existingLots[item.GetSubjectId()] == lot) {
					r.lotMu.Lock()
					if r.knownLot == nil {
						r.knownLot = make(map[string]int64)
					}
					r.knownLot[cacheKey] = lot
					r.lotMu.Unlock()
					continue
				}
			}
			attributes = append(attributes, &pb.SubjectAttributes{SubjectId: item.GetSubjectId(), Attributes: attrs})
		}
		if len(attributes) > 0 {
			_, _, err = r.Store.UpdateSubjectAttributes(ctx, tag.GetSpaceId(), attributes)
			if err == nil && isHK {
				r.lotMu.Lock()
				if r.knownLot == nil {
					r.knownLot = make(map[string]int64, len(attributes))
				}
				for _, attrItem := range attributes {
					if lot, perr := strconv.ParseInt(attrItem.GetAttributes()["lot_size"], 10, 64); perr == nil && lot > 0 {
						r.knownLot[tag.GetSpaceId()+"/"+attrItem.GetSubjectId()] = lot
					}
				}
				r.lotMu.Unlock()
			}
		}
	}
	if err != nil {
		log.WarnContextf(ctx, "tag %s/%s run failed: %v", tag.GetSpaceId(), tag.GetTagId(), err)
		if r.Metrics != nil {
			r.Metrics.observeTagFailure(tag)
		}
		r.record(ctx, tag, runAt, err)
		return 0, err
	}
	r.record(ctx, tag, runAt, nil)
	if r.Metrics != nil {
		r.Metrics.observeTagSuccess(tag, runAt)
	}
	return subjects, nil
}

// parseBoardFilter 校验标签的 sync.boards 属性并返回允许的板块集合；未配置时返回 nil。
func parseBoardFilter(tag *pb.Tag) (map[string]bool, error) {
	boards := tagattr.Boards(tag)
	if len(boards) == 0 {
		return nil, nil
	}
	allowed := make(map[string]bool, len(boards))
	for _, board := range boards {
		if !stockquote.ValidAShareBoard(board) {
			return nil, fmt.Errorf("tag %s/%s sync.boards contains unsupported board %q", tag.GetSpaceId(), tag.GetTagId(), board)
		}
		allowed[board] = true
	}
	return allowed, nil
}

// applyBoardFilter 按允许的板块集合筛选 A 股标的；allowed 为空时原样返回。
// 筛选后把非空快照过滤为空时返回错误，避免错误配置清空标签成员。
func applyBoardFilter(tag *pb.Tag, allowed map[string]bool, instruments []marketdata.Instrument) ([]marketdata.Instrument, error) {
	if len(allowed) == 0 {
		return instruments, nil
	}
	kept := make([]marketdata.Instrument, 0, len(instruments))
	for _, item := range instruments {
		board, err := stockquote.AShareBoardOf(item.SubjectID)
		if err != nil {
			continue
		}
		if allowed[board] {
			kept = append(kept, item)
		}
	}
	if len(instruments) > 0 && len(kept) == 0 {
		return nil, fmt.Errorf("tag %s/%s sync.boards %q matched 0 of %d instruments", tag.GetSpaceId(), tag.GetTagId(), tag.GetAttributes()[tagattr.KeySyncBoards], len(instruments))
	}
	return kept, nil
}

// applyContractType 按 sync.contract_type 只留普通永续或只留股票类永续；不写时按普通永续处理。没有股票类合约的来源原样返回。
// 取值不认识、或把非空快照过滤为空时按同步失败处理，成员不变。
func applyContractType(tag *pb.Tag, instruments []marketdata.Instrument) ([]marketdata.Instrument, error) {
	want := tagattr.ContractType(tag)
	if want != tagattr.ContractPerpetual && want != tagattr.ContractTradFi {
		return nil, fmt.Errorf("标签 %s/%s 的 %s=%q 不支持，只能写 %s 或 %s", tag.GetSpaceId(), tag.GetTagId(), tagattr.KeySyncContractType, want, tagattr.ContractPerpetual, tagattr.ContractTradFi)
	}
	kept := make([]marketdata.Instrument, 0, len(instruments))
	for _, item := range instruments {
		if item.TradFi == (want == tagattr.ContractTradFi) {
			kept = append(kept, item)
		}
	}
	if len(instruments) > 0 && len(kept) == 0 {
		return nil, fmt.Errorf("标签 %s/%s 的 %s=%s 在 %d 个标的里一个都没有匹配到", tag.GetSpaceId(), tag.GetTagId(), tagattr.KeySyncContractType, want, len(instruments))
	}
	return kept, nil
}

// applyExclusions 按 sync.exclude_categories（数据源产品分类）与 sync.exclude_bases（基础币）剔除快照里的标的，按基础币匹配。
// 原框架类的加密策略在加载数据时就整行去掉股票代币、稳定币；在标签层剔除后它们不再采集、不进因子截面。
// 取分类失败、某个分类在产品列表里一个基础币都没有、配置有空段、或把非空快照过滤为空时按同步失败处理、成员不变：宁可不同步，也不能让该剔除的标的进来。
func (r *TagRunner) applyExclusions(ctx context.Context, tag *pb.Tag, instruments []marketdata.Instrument, timeout time.Duration) ([]marketdata.Instrument, error) {
	categories, bases := tagattr.ExcludeCategories(tag), tagattr.ExcludeBases(tag)
	if len(categories) == 0 && len(bases) == 0 {
		return instruments, nil
	}
	if slices.Contains(categories, "") || slices.Contains(bases, "") {
		return nil, fmt.Errorf("tag %s/%s %s or %s has an empty item", tag.GetSpaceId(), tag.GetTagId(), tagattr.KeySyncExcludeCategories, tagattr.KeySyncExcludeBases)
	}
	excluded := make(map[string]bool, len(bases))
	for _, base := range bases {
		excluded[base] = true
	}
	if len(categories) > 0 {
		source := tagattr.Source(tag)
		lister := r.Categories[source]
		if lister == nil {
			return nil, fmt.Errorf("tag %s/%s: source %s does not provide product categories for %s", tag.GetSpaceId(), tag.GetTagId(), source, tagattr.KeySyncExcludeCategories)
		}
		// 超时预算单独算：快照可能已经重试或回落用掉了大半。
		categoryCtx, cancel := context.WithTimeout(ctx, timeout)
		byBase, err := lister.BaseCategories(categoryCtx)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("tag %s/%s product categories: %w", tag.GetSpaceId(), tag.GetTagId(), err)
		}
		matched := make(map[string]bool, len(categories))
		for base, tags := range byBase {
			for _, category := range tags {
				if slices.Contains(categories, category) {
					excluded[base] = true
					matched[category] = true
				}
			}
		}
		// 配置的分类在产品列表里一个基础币都没有：多半是数据源改了标签名、或按地区返回了不同列表。按失败处理，
		// 否则该剔除的标的会被悄悄加回来。
		for _, category := range categories {
			if !matched[category] {
				return nil, fmt.Errorf("tag %s/%s: product category %q matched no base asset", tag.GetSpaceId(), tag.GetTagId(), category)
			}
		}
	}
	kept := make([]marketdata.Instrument, 0, len(instruments))
	for _, item := range instruments {
		if !excluded[strings.ToUpper(strings.TrimSpace(item.BaseAsset))] {
			kept = append(kept, item)
		}
	}
	if len(instruments) > 0 && len(kept) == 0 {
		return nil, fmt.Errorf("tag %s/%s exclusions removed all %d instruments", tag.GetSpaceId(), tag.GetTagId(), len(instruments))
	}
	if removed := len(instruments) - len(kept); removed > 0 {
		log.InfoContextf(ctx, "tag %s/%s excluded %d instruments by category or base", tag.GetSpaceId(), tag.GetTagId(), removed)
	}
	return kept, nil
}

// keepTradable 处理带交易所原始交易状态的快照（币安）。交易所长期保留已下架的交易对（现货 3751 个里正常交易的只有 1376 个），
// 整份应用会把它们加进标签、并重新激活早被移出的成员，所以只保留：正常交易的，加上（开着 KeepHaltedMembers 时）已是 active
// 成员、而且没被标成退市的非交易交易对。没有原始状态的来源（股票）不适用，原样返回。一个正常交易的都没有时按失败处理、成员不变
// （交易所整体维护或接口异常），读成员失败同样按失败处理，不能退回“只留正常交易的”把停牌成员移出。
func (r *TagRunner) keepTradable(ctx context.Context, tag *pb.Tag, instruments []marketdata.Instrument) ([]marketdata.Instrument, error) {
	raw, trading := false, 0
	for _, item := range instruments {
		if item.TradingStatus != "" {
			raw = true
		}
		if item.TradingStatus == marketdata.InstrumentTrading {
			trading++
		}
	}
	if !raw {
		return instruments, nil
	}
	if trading == 0 {
		return nil, fmt.Errorf("%w: tag %s/%s snapshot has no instrument in TRADING", marketdata.ErrProtocol, tag.GetSpaceId(), tag.GetTagId())
	}
	keep := map[string]bool{}
	if r.KeepHaltedMembers && trading < len(instruments) {
		members, err := r.Store.ListTagMembers(ctx, tag.GetSpaceId(), tag.GetTagId(), "active")
		if err != nil {
			return nil, fmt.Errorf("list members of %s/%s: %w", tag.GetSpaceId(), tag.GetTagId(), err)
		}
		for _, member := range members {
			if member.GetTradingStatus() != "delisted" {
				keep[member.GetSubject().GetSubjectId()] = true
			}
		}
	}
	kept := make([]marketdata.Instrument, 0, len(instruments))
	for _, item := range instruments {
		if item.TradingStatus == marketdata.InstrumentTrading || keep[item.SubjectID] {
			kept = append(kept, item)
		}
	}
	return kept, nil
}

// fallbackSnapshot 在主来源重试后仍失败时改用 sync.fallback_source 取一次全部标的，超时预算与主来源分开。结果只加不减：
// 备用来源的全部标的，加上当前全部 active 成员（备用来源须与主来源同一口径，例如东方财富全部 A 股与新浪 hs_a）。备用来源少的标的（东方财富独有的退市旧代码、
// 新浪还没收录的新股）不会因此移出，等主来源恢复再按它的完整快照增减。备用来源也失败、或读成员失败时返回两边的错误，成员不变。
func (r *TagRunner) fallbackSnapshot(ctx context.Context, tag *pb.Tag, timeout time.Duration, boardFilter map[string]bool, primaryErr error) ([]marketdata.Instrument, error) {
	source := tagattr.FallbackSource(tag)
	log.WarnContextf(ctx, "tag %s/%s primary source %s failed, falling back to %s: %v", tag.GetSpaceId(), tag.GetTagId(), tagattr.Source(tag), source, primaryErr)
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	items, err := FetchSnapshot(fetchCtx, r.Listers, tag.GetSpaceId(), []string{source}, tagattr.MarketType(tag))
	if err != nil {
		return nil, fmt.Errorf("%w; fallback %s: %v", primaryErr, source, err)
	}
	if len(boardFilter) > 0 {
		items, err = applyBoardFilter(tag, boardFilter, items)
		if err != nil {
			return nil, fmt.Errorf("%w; fallback %s: %v", primaryErr, source, err)
		}
	}
	members, err := r.Store.ListTagMembers(ctx, tag.GetSpaceId(), tag.GetTagId(), "active")
	if err != nil {
		return nil, fmt.Errorf("%w; fallback %s: list members: %v", primaryErr, source, err)
	}
	seen := make(map[string]bool, len(members))
	out := make([]marketdata.Instrument, 0, len(members))
	for _, member := range members {
		id := member.GetSubject().GetSubjectId()
		if id == "" || seen[id] {
			continue
		}
		if len(boardFilter) > 0 {
			board, boardErr := stockquote.AShareBoardOf(id)
			if boardErr != nil || !boardFilter[board] {
				continue
			}
		}
		seen[id] = true
		// 已有标的的名称与属性 Storage 不会改，这里只需要代码。
		out = append(out, marketdata.Instrument{SubjectID: id, Name: member.GetSubject().GetName()})
	}
	added := 0
	for _, item := range items {
		if seen[item.SubjectID] {
			continue
		}
		seen[item.SubjectID] = true
		out = append(out, item)
		added++
	}
	log.WarnContextf(ctx, "tag %s/%s used fallback %s: kept %d members, added %d new", tag.GetSpaceId(), tag.GetTagId(), source, len(out)-added, added)
	return out, nil
}

// snapshotRetryable 判断取快照失败后本次同步内是否值得再试：东方财富主机冷却中（主动停手）时请求根本没有发出去，
// 立即重试只会得到同样的错误，也违背冷却的本意，所以不重试，等下一轮调度。
func snapshotRetryable(err error) bool { return !errors.Is(err, stockquote.ErrCoolingDown) }

// fetchSnapshot 取标签的成员快照：配置了 sync.index 时取该指数的成分股（来源是 sync.index_source，不写时等于
// sync.source），否则取 sync.source 的全部标的。
func (r *TagRunner) fetchSnapshot(ctx context.Context, tag *pb.Tag) ([]marketdata.Instrument, error) {
	if index := tagattr.Index(tag); index != "" {
		return FetchIndexSnapshot(ctx, r.IndexListers, tag.GetSpaceId(), tagattr.IndexSource(tag), index)
	}
	return FetchSnapshot(ctx, r.Listers, tag.GetSpaceId(), []string{tagattr.Source(tag)}, tagattr.MarketType(tag))
}

// SyncTags synchronizes the matching auto tags right now, whether or not they
// are due. An empty filter field matches everything. Every selected tag gets a
// result, so a caller can tell a failed tag from one that was not selected.
func (r *TagRunner) SyncTags(ctx context.Context, filter Filter) ([]TagResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tags, err := r.Store.ListTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tags: %w", err)
	}
	runAt := r.clock()
	var results []TagResult
	for _, tag := range tags {
		if !filter.matchTag(tag) {
			continue
		}
		result := TagResult{SpaceID: tag.GetSpaceId(), TagID: tag.GetTagId()}
		switch {
		case !probing(tag):
			result.Status, result.Message = StatusSkipped, "not an auto tag with a source and market type"
		case ctx.Err() != nil:
			result.Status, result.Message = StatusFailed, ctx.Err().Error()
		default:
			subjects, runErr := r.runTag(ctx, tag, runAt)
			if runErr != nil {
				result.Status, result.Message = StatusFailed, runErr.Error()
			} else {
				result.Status, result.Subjects = StatusSuccess, subjects
			}
		}
		results = append(results, result)
	}
	// 手动同步（moox-cli、管理台）之后也刷新一次关注项：同步修好的标签不用等下一轮定时同步才消除。
	if r.Attention != nil && ctx.Err() == nil {
		if tags, runs, err := r.tagState(ctx); err != nil {
			log.WarnContextf(ctx, "reread tags for attention: %v", err)
		} else {
			r.reportTagAttention(tags, runs, r.clock())
		}
	}
	return results, nil
}

// snapshotItems 把标的快照换成标签成员：属性由市场的标的规则给出，时区取市场登记的时区。
func snapshotItems(tag *pb.Tag, instruments []marketdata.Instrument) ([]*pb.TagSnapshotItem, error) {
	rules, err := markets.RulesFor(tag.GetSpaceId())
	if err != nil {
		return nil, err
	}
	location, err := markets.Location(tag.GetSpaceId())
	if err != nil {
		return nil, err
	}
	items := make([]*pb.TagSnapshotItem, 0, len(instruments))
	for _, item := range instruments {
		items = append(items, &pb.TagSnapshotItem{SubjectId: item.SubjectID, Name: item.Name, Attributes: rules.SubjectAttributes(item), Timezone: location.String()})
	}
	return items, nil
}
