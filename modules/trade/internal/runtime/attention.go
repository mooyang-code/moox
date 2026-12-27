package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	attentionInterval = 30 * time.Second
	// rejectionWindow 内持续上报被拒绝的目标，保证 Monitor 至少采到三次。
	rejectionWindow = 5 * time.Minute
	notReadyGrace   = 2 * time.Minute
	// expiredStreak 是连续过期且有差额的目标数，1 分钟策略偶尔过期不告警。
	expiredStreak = 3
	// turnoverRatioLimit 是 1 小时目标成交额相对“目标变化所需成交额”的告警倍数；按目标变化比较，和策略周期无关。
	turnoverRatioLimit = 1.5
	// turnoverSlackRatio 是按权益计的余量，吸收取整、价格变动和未收敛完的上一目标带来的差额。
	turnoverSlackRatio = 0.05
	// unknownResultsLimit 是 1 分钟内结果未知下单的告警笔数。
	unknownResultsLimit = 5
	// delistDetectedWindow 内持续上报新发现的下架。
	delistDetectedWindow = 3 * time.Minute
	// delistConsumerGrace 是下架事件消费者从启动或断开起多久仍没在运行才上报。
	delistConsumerGrace = 3 * time.Minute
	// pairGrace 是配对的两条腿没配平持续多久才上报。
	pairGrace = 5 * time.Minute
)

// DelistAttention 推出下架处理的 delist_failed 关注项（*delist.Service 实现）。
type DelistAttention interface {
	Attention(ctx context.Context, now time.Time) ([]string, error)
}

// RiskAttention 推出风控的两类关注项：触发了规则的组合、读不到数据的组合（*risk.Service 实现）。
type RiskAttention interface {
	Attention(ctx context.Context, now time.Time) (breached, unreadable []string, err error)
}

// AttentionWorker 定期扫描需要人看的情况并上报，告警由 Monitor 统一发送。
type AttentionWorker struct {
	Store    *store.Store
	Executor *targetapp.Executor
	Now      func() time.Time
	// Delist 推出清仓失败、迟迟发不出、核对失败的下架记录；为空时不扫。
	Delist DelistAttention
	// Risk 推出风控的关注项；为空时不扫。
	Risk RiskAttention
	// DelistConsumer 返回下架事件消费者是否在运行、从何时起处于这个状态；为空表示没启用 EventBus，不上报。
	DelistConsumer func() (running bool, since time.Time)

	notReadySince map[string]time.Time
	blockedSince  map[string]time.Time
	lastExpired   map[string]string
	expiredCounts map[string]int
	pairSince     map[string]pairNote
}

// pairNote 是配对的一项问题：从何时起，以及上报时的说明。
type pairNote struct {
	since    time.Time
	detail   string
	reported bool
}

func (w *AttentionWorker) Run(ctx context.Context) error {
	ticker := time.NewTicker(attentionInterval)
	defer ticker.Stop()
	for {
		// 每次扫描是一轮，各有一个链路号。
		roundCtx := tracecontext.Start(ctx, "")
		if err := w.Scan(roundCtx); err != nil && ctx.Err() == nil {
			log.ErrorContextf(roundCtx, "交易关注项扫描失败：%v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Scan 扫描一轮。部分失败时也上报已得到的结果，错误留给下一轮。
func (w *AttentionWorker) Scan(ctx context.Context) error {
	now := time.Now().UTC()
	if w.Now != nil {
		now = w.Now().UTC()
	}
	items := map[string][]string{
		telemetry.AttentionTargetRejected: telemetry.Recent(telemetry.AttentionTargetRejected, now, rejectionWindow),
		telemetry.AttentionTargetReversal: telemetry.Recent(telemetry.AttentionTargetReversal, now, rejectionWindow),
		telemetry.AttentionRateLimited:    telemetry.Recent(telemetry.AttentionRateLimited, now, rejectionWindow),
		// 划转额度不足每份目标记一次，保留窗口内持续上报。
		telemetry.AttentionTransferShortfall: telemetry.Recent(telemetry.AttentionTransferShortfall, now, rejectionWindow),
		telemetry.AttentionTransferFailing:   telemetry.Recent(telemetry.AttentionTransferFailing, now, rejectionWindow),
		telemetry.AttentionValuationDegraded: telemetry.Recent(telemetry.AttentionValuationDegraded, now, rejectionWindow),
		// 清仓收尾留下要人工核对的单：每次发生记一条，保留窗口内持续上报。
		telemetry.AttentionFlattenOrdersUnsettled: telemetry.Recent(telemetry.AttentionFlattenOrdersUnsettled, now, rejectionWindow),
		// 过期目标的挂单持续撤不下来：过期路径每次重试失败都刷新时间，撤下来即删掉；重试停了（目标被新会话的目标取代）不再刷新，保留窗口过了就消失。
		telemetry.AttentionReleaseOrdersStuck: telemetry.Recent(telemetry.AttentionReleaseOrdersStuck, now, rejectionWindow),
		// 同步把标的已下架、查不到的订单按过期结束或收掉成交缺口：每笔记一条，保留窗口内持续上报。
		telemetry.AttentionOrdersInstrumentGone: telemetry.Recent(telemetry.AttentionOrdersInstrumentGone, now, rejectionWindow),
		// 成交入账失败：账户每轮同步都卡在同一笔，失败期间每轮刷新时间，修好后窗口过了就消失。
		telemetry.AttentionFillIngestFailed: telemetry.Recent(telemetry.AttentionFillIngestFailed, now, rejectionWindow),
		// 时间戳超窗：每次遇到记一条，保留窗口内持续上报，校时之后不再出现就消失。
		telemetry.AttentionClockSkew: telemetry.Recent(telemetry.AttentionClockSkew, now, rejectionWindow),
		// 逐仓持仓：每次同步发现都刷新，逐仓持仓平掉后窗口过了就消失。
		telemetry.AttentionIsolatedPosition: telemetry.Recent(telemetry.AttentionIsolatedPosition, now, rejectionWindow),
	}
	items[telemetry.AttentionDelistDetected] = telemetry.Recent(telemetry.AttentionDelistDetected, now, delistDetectedWindow)
	var scanErrors []error
	failed, err := w.delistFailed(ctx, now)
	items[telemetry.AttentionDelistFailed] = failed
	if err != nil {
		scanErrors = append(scanErrors, err)
	}
	if w.Risk != nil {
		breached, unreadable, err := w.Risk.Attention(ctx, now)
		items[telemetry.AttentionRiskLimitBreached] = breached
		items[telemetry.AttentionRiskUnreadable] = unreadable
		if err != nil {
			scanErrors = append(scanErrors, err)
		}
	}
	names := make(map[string]string)
	accounts, err := w.Store.ListAllTradingAccounts(ctx)
	if err != nil {
		return err
	}
	spaces := make(map[string]struct{})
	notReady := make(map[string]time.Time, len(accounts))
	for _, account := range accounts {
		spaces[account.SpaceID] = struct{}{}
		names[account.TradingAccountID] = account.Name
		if blocked, failing := InspectionAttention(account); blocked != "" || failing != "" {
			if blocked != "" {
				items[telemetry.AttentionInspectionBlocked] = append(items[telemetry.AttentionInspectionBlocked], blocked)
			}
			if failing != "" {
				items[telemetry.AttentionInspectionFailing] = append(items[telemetry.AttentionInspectionFailing], failing)
			}
		}
		if account.Status != string(exchange.AccountStatusEnabled) || account.Ready {
			continue
		}
		since, seen := w.notReadySince[account.TradingAccountID]
		if !seen {
			since = now
		}
		notReady[account.TradingAccountID] = since
		if now.Sub(since) >= notReadyGrace {
			items[telemetry.AttentionAccountNotReady] = append(items[telemetry.AttentionAccountNotReady],
				account.Name+"："+notReadyReason(account.LastError))
		}
	}
	w.notReadySince = notReady
	blocked := make(map[string]time.Time, len(w.blockedSince))
	pairSince := make(map[string]pairNote, len(w.pairSince))
	// 组合名：调仓失败的记录只有组合 ID（目标工人在收敛现场记的），上报时换成名字，和别的组合关注项一致。
	logicalNames := make(map[string]string)
	for spaceID := range spaces {
		logicals, listErr := w.Store.ListLogicalAccounts(ctx, spaceID)
		if listErr != nil {
			scanErrors = append(scanErrors, listErr)
			continue
		}
		for _, logical := range logicals {
			logicalNames[logical.LogicalAccountID] = logical.Name
			if err := w.scanLogicalAccount(ctx, logical, now, items, blocked, pairSince); err != nil {
				scanErrors = append(scanErrors, fmt.Errorf("组合 %s：%w", logical.LogicalAccountID, err))
			}
		}
	}
	w.blockedSince = blocked
	w.pairSince = pairSince
	for accountID, count := range telemetry.UnknownResultsSince(now.Add(-time.Minute)) {
		if count > unknownResultsLimit {
			name := names[accountID]
			if name == "" {
				name = accountID
			}
			telemetry.Note(telemetry.AttentionUnknownResults, name+"：1 分钟内多笔下单结果未知", now)
		}
	}
	items[telemetry.AttentionUnknownResults] = telemetry.Recent(telemetry.AttentionUnknownResults, now, rejectionWindow)
	// 调仓运行失败：目标工人每次收敛出错记下组合与原因，再次跑完即清掉。
	items[telemetry.AttentionRebalanceFailed] = telemetry.Rebalance.Details(now, logicalNames)
	telemetry.Attention.Set("runtime", items)
	return errors.Join(scanErrors...)
}

func (w *AttentionWorker) scanLogicalAccount(
	ctx context.Context,
	logical store.LogicalAccountRecord,
	now time.Time,
	items map[string][]string,
	blocked map[string]time.Time,
	pairSince map[string]pairNote,
) error {
	if pause := logical.Pause(); pause.Auto() && !w.reportedByRisk(ctx, logical, pause) {
		items[telemetry.AttentionAutoPaused] = append(items[telemetry.AttentionAutoPaused], logical.Name+"："+logical.PauseReason)
	}
	// 保证金率风控暂停的组合在用户确认恢复之前一直上报，按库里的状态推出（不用带时间窗口的记录，窗口过了告警就丢了）；
	// 详情是固定文字，不带比值，不会每次触发产生新的指标序列。
	// 自主下单组合减仓不暂停、也没有恢复：最近一次风控减仓还在跑或结束不到 rejectionWindow 就上报（减仓常常几秒就做完，
	// 留出窗口保证 Monitor 采得到），比值仍低时监控每分钟会再减一次、告警接着报，回到安全线后自己消失。
	if logical.ControlMode == "MANUAL" {
		// 查询出错只记日志，不挡后面的检查。
		last, err := w.Store.LastMarginReduceAction(ctx, logical.SpaceID, logical.LogicalAccountID)
		if err != nil {
			log.WarnContextf(ctx, "交易关注项：组合 %s 风控减仓记录查询失败：%v", logical.LogicalAccountID, err)
		} else if last != nil && (last.Status == "RUNNING" || now.Sub(last.UpdatedAt) <= rejectionWindow) {
			items[telemetry.AttentionMarginRatioLow] = append(items[telemetry.AttentionMarginRatioLow], logical.Name+"：保证金率过低，风控正在或刚刚按比例减仓")
		}
	} else if logical.Pause().Margin() {
		items[telemetry.AttentionMarginRatioLow] = append(items[telemetry.AttentionMarginRatioLow], logical.Name+"："+store.MarginAttentionDetail(logical.MarginReduceState))
	}
	members, err := w.Store.ListLogicalAccountMembers(ctx, logical.SpaceID, logical.LogicalAccountID, false)
	if err != nil {
		return err
	}
	// 没有启用成员的组合（成员全部移出或停用，例如停用的旧组合）不会再下单，留在目标表里的最后一份目标也不会再执行：
	// 换手、阻塞、连续过期都不用看。策略还在给它发目标时换算会失败，由 target_rejected 报出来。
	if len(members) == 0 {
		return nil
	}
	// 换手检查出错只记日志，不能挡住后面的过期、被挡检查。
	if high, err := w.turnoverHigh(ctx, logical, members, now); err != nil {
		log.WarnContextf(ctx, "交易关注项：组合 %s 换手检查失败：%v", logical.LogicalAccountID, err)
	} else if high {
		items[telemetry.AttentionTurnoverHigh] = append(items[telemetry.AttentionTurnoverHigh], logical.Name+"：1 小时目标成交额超过目标变化所需的 1.5 倍")
	}
	target, err := w.Store.GetLogicalAccountTarget(ctx, logical.SpaceID, logical.LogicalAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// 配对检查出错（多半是取不到报价）只记日志，不能挡住后面的过期、被挡检查。
	if err := w.notePairs(ctx, logical, target, now, items, pairSince); err != nil {
		log.WarnContextf(ctx, "交易关注项：组合 %s 配对检查失败：%v", logical.LogicalAccountID, err)
	}
	return w.noteTarget(ctx, logical, target, now, items, blocked)
}

// notePairs 上报配对的两条腿没配平：正在冷却的配对一直报到冷却结束或退出目标；实际名义比例偏离目标、整对平仓后没平掉的持仓，
// 持续 pairGrace 才报。查库出错时沿用上一轮的结论与计时；某一对取不到报价时，已经在报的继续报。
func (w *AttentionWorker) notePairs(
	ctx context.Context,
	logical store.LogicalAccountRecord,
	target store.LogicalAccountTargetRecord,
	now time.Time,
	items map[string][]string,
	pairSince map[string]pairNote,
) error {
	if w.Executor == nil || logical.ControlMode != "STRATEGY" {
		return nil
	}
	report := func(detail string) {
		items[telemetry.AttentionPairUnbalanced] = append(items[telemetry.AttentionPairUnbalanced], logical.Name+" "+detail)
	}
	cooling, err := w.Executor.CoolingPairs(target)
	if err != nil {
		return err
	}
	for _, pairID := range cooling {
		report("配对 " + pairID + "：一条腿下不了单，已把另一条腿退回，24 小时内不加仓")
	}
	prefix := logical.LogicalAccountID + "|"
	keep := func(key string, note pairNote) {
		if now.Sub(note.since) >= pairGrace {
			note.reported = true
			report(note.detail)
		}
		pairSince[key] = note
	}
	findings, err := w.Executor.PairFindings(ctx, target)
	if err != nil {
		for key, note := range w.pairSince {
			if strings.HasPrefix(key, prefix) {
				keep(key, note)
			}
		}
		return err
	}
	for _, finding := range findings {
		key := prefix + finding.Subject
		note, seen := w.pairSince[key]
		switch finding.Kind {
		case targetapp.PairUnknown:
			// 取不到报价：已经在报的继续报，还没报的不能靠这段时间凑满 5 分钟。
			if !note.reported {
				continue
			}
		case targetapp.PairLeftover:
			note.detail = finding.Subject + "：配对的这条腿该平掉却还在，请核对"
		case targetapp.PairLegSuspended:
			note.detail = "配对 " + finding.Subject + "：有一条腿停牌，请核对两条腿的持仓"
		default:
			note.detail = "配对 " + finding.Subject + "：两条腿的持仓比例偏离目标超过 10%"
		}
		if !seen {
			note.since = now
		}
		keep(key, note)
	}
	return nil
}

// reportedByRisk 报告自动暂停是否已经由风控的关注项报过：一件事只发一条告警。记录解除后暂停还在（没有恢复
// 自动执行），仍按自动暂停报。
func (w *AttentionWorker) reportedByRisk(ctx context.Context, logical store.LogicalAccountRecord, pause store.Pause) bool {
	if w.Risk == nil || !store.IsRiskPause(pause) {
		return false
	}
	restricted, err := w.Store.HasRiskRestriction(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		log.WarnContextf(ctx, "交易关注项：组合 %s 风控限制查询失败：%v", logical.LogicalAccountID, err)
		return false
	}
	return restricted
}

// delistFailed 汇总 delist_failed：下架记录推出的几种情况，加上下架事件消费者 3 分钟以上没在运行。
func (w *AttentionWorker) delistFailed(ctx context.Context, now time.Time) ([]string, error) {
	var items []string
	var err error
	if w.Delist != nil {
		items, err = w.Delist.Attention(ctx, now)
	}
	if w.DelistConsumer != nil {
		if running, since := w.DelistConsumer(); !running && now.Sub(since) >= delistConsumerGrace {
			items = append(items, "下架事件消费者没有运行")
		}
	}
	return items, err
}

func notReadyReason(lastError string) string {
	if lastError == "" {
		return "账户未就绪"
	}
	return telemetry.StableReason(lastError)
}

func (w *AttentionWorker) noteTarget(
	ctx context.Context,
	logical store.LogicalAccountRecord,
	target store.LogicalAccountTargetRecord,
	now time.Time,
	items map[string][]string,
	blocked map[string]time.Time,
) error {
	switch target.Status {
	case targetapp.StatusBlocked:
		// 目标有效期是 2 根 K 线。
		bar := time.Duration(target.ValidUntil-target.BarEndTime) * time.Millisecond / 2
		// 策略每根 K 线都发新目标，起始时间要跨目标保留，不能用目标的接收时间。
		since, seen := w.blockedSince[logical.LogicalAccountID]
		if !seen {
			since = now
		}
		blocked[logical.LogicalAccountID] = since
		// 资金缺口是持续状态：目标一直 BLOCKED 且带着资金不足的项就一直上报，不依赖 5 分钟的事件窗口
		// （已阻塞的目标不会被定时重新收敛，策略周期长于窗口时事件早就过期了）。固定文字、不带会变的数字。
		for _, item := range target.BlockedTargets {
			if !item.Deferred && item.IsTransferShortfall() {
				items[telemetry.AttentionTransferShortfall] = append(items[telemetry.AttentionTransferShortfall],
					logical.Name+"：合约钱包可划转的资金不足，现货买入被缩小或挡下")
				break
			}
		}
		if now.Sub(since) > bar {
			// 合约钱包可划转资金不足同时有 transfer_shortfall 在报，这里跳过它，同一个缺口不发两条告警；
			// 只有别的原因的阻塞才算目标持续阻塞。
			for _, blocked := range target.BlockedTargets {
				if blocked.Deferred || blocked.IsTransferShortfall() {
					continue
				}
				items[telemetry.AttentionTargetBlocked] = append(items[telemetry.AttentionTargetBlocked],
					logical.Name+" "+blocked.InstrumentID+"："+blocked.Reason)
				break
			}
		}
	case targetapp.StatusConverged:
		delete(w.expiredCounts, logical.LogicalAccountID)
	case targetapp.StatusExpired:
		if err := w.countExpired(ctx, logical, target); err != nil {
			return err
		}
	}
	if w.expiredCounts[logical.LogicalAccountID] >= expiredStreak {
		items[telemetry.AttentionTargetExpired] = append(items[telemetry.AttentionTargetExpired],
			logical.Name+"：连续多个目标过期且持仓未到位")
	}
	return nil
}

// countExpired 每个过期目标只计一次，没有差额的过期不算。
func (w *AttentionWorker) countExpired(
	ctx context.Context,
	logical store.LogicalAccountRecord,
	target store.LogicalAccountTargetRecord,
) error {
	if w.lastExpired[logical.LogicalAccountID] == target.TargetID {
		return nil
	}
	hasDifference, err := w.Executor.HasDifference(ctx, target)
	if err != nil {
		return err
	}
	if w.lastExpired == nil {
		w.lastExpired = make(map[string]string)
		w.expiredCounts = make(map[string]int)
	}
	w.lastExpired[logical.LogicalAccountID] = target.TargetID
	if hasDifference {
		w.expiredCounts[logical.LogicalAccountID]++
	} else {
		delete(w.expiredCounts, logical.LogicalAccountID)
	}
	return nil
}

// turnoverHigh 判断组合账户 1 小时内目标子单的成交额是否明显超过目标变化所需的成交额，用来发现重复下单。
// 所需成交额 = 相邻两个目标之间每条标的 |新数量 − 旧数量| × 参考价之和；窗口内第一个目标和窗口前最后一个比。
// 没收敛完就过期的目标只会让实际成交额偏小，不会误报。
func (w *AttentionWorker) turnoverHigh(
	ctx context.Context,
	logical store.LogicalAccountRecord,
	members []store.LogicalAccountMemberRecord,
	now time.Time,
) (bool, error) {
	// 1 小时内暂停或恢复过（清仓、人工下单都会暂停）：恢复后执行器会把持仓拉回目标，
	// 这部分成交没有对应的目标变化，这一小时不判断。组合账户只在暂停、恢复、改名、改设置、关闭会话时更新。
	if !logical.UpdatedAt.IsZero() && now.Sub(logical.UpdatedAt) < time.Hour {
		return false, nil
	}
	since := now.Add(-time.Hour).UnixMilli()
	equity, actual := 0.0, 0.0
	for _, member := range members {
		account, err := w.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return false, err
		}
		if value, parseErr := strconv.ParseFloat(account.Snapshot.Equity, 64); parseErr == nil {
			equity += value
		}
		notional, err := w.Store.TargetFillNotionalSince(ctx, logical.SpaceID, member.TradingAccountID, since)
		if err != nil {
			return false, err
		}
		actual += notional
	}
	if actual <= 0 {
		return false, nil
	}

	targets, err := w.Store.ListAcceptedTargetHistorySince(ctx, logical.SpaceID, logical.LogicalAccountID, since)
	if err != nil {
		return false, err
	}
	targetSince := since
	if start, ok := carriedOverStart(targets, since); ok {
		targetSince = start
		if targets, err = w.Store.ListAcceptedTargetHistorySince(ctx, logical.SpaceID, logical.LogicalAccountID, targetSince); err != nil {
			return false, err
		}
	}
	required, err := requiredTurnover(targets, targetSince)
	if err != nil {
		return false, err
	}
	return actual > required*turnoverRatioLimit+equity*turnoverSlackRatio, nil
}

// 跨夜目标：A 股、港股、美股收盘后的目标留到次日开盘才执行，有效期远长于盘中目标。
const (
	// overnightValidity 有效期达到它的目标按跨夜目标处理；午休顺延的目标（约 100 分钟）不算。
	overnightValidity = 12 * time.Hour
	// tradingDayLookback 从跨夜目标（收盘时生成）往前覆盖上一个交易日的全部盘中目标。
	tradingDayLookback = 8 * time.Hour
)

// carriedOverStart 判断窗口前最后一个目标的有效期是否跨进了窗口，跨进时返回前移后的比较起点。
// 开盘时的成交对应的是上一个目标带来的变化，只拿它当基准时所需成交额为 0（2026-12-03、12-04 的 09:31 误报）。
// 跨夜目标还要把上一个交易日的变化都计入：A 股 T+1，当天买入的股票卖不掉，下午换仓没做完的部分留到次日开盘，
// 而收盘时的目标和前一个目标通常相同（2026-12-08 09:31 误报）。代价是开盘后这 1 小时的判断偏宽。
func carriedOverStart(targets []store.TargetHistoryRecord, since int64) (int64, bool) {
	if len(targets) == 0 || targets[0].RecordedAt > since || targets[0].ValidUntil <= since {
		return 0, false
	}
	last := targets[0]
	if last.ValidUntil-last.RecordedAt >= overnightValidity.Milliseconds() {
		return last.RecordedAt - tradingDayLookback.Milliseconds(), true
	}
	return last.RecordedAt - 1, true
}

// requiredTurnover 累加相邻目标之间的数量变化额。保持（Hold）的标的沿用上一个已知数量。
func requiredTurnover(targets []store.TargetHistoryRecord, since int64) (float64, error) {
	previous := map[string]float64{}
	lastPrice := map[string]float64{}
	required := 0.0
	// 窗口前的基准和窗口内第一张相隔超过两个目标有效期（策略停过），持仓不再等于基准，改为从空仓算起。
	// 下一张到达时基准仍有效（跨夜目标）不算停过。
	if len(targets) > 1 && targets[0].RecordedAt <= since && targets[1].RecordedAt > targets[0].ValidUntil {
		interval := targets[1].ValidUntil - targets[1].BarEndTime
		if interval > 0 && targets[1].RecordedAt-targets[0].RecordedAt > 2*interval {
			targets = targets[1:]
		}
	}
	for index, entry := range targets {
		var quantities []store.InstrumentQuantity
		if err := json.Unmarshal([]byte(entry.QuantityTargetsJSON), &quantities); err != nil {
			return 0, err
		}
		// 目标历史的参考价按标的存证据对象（targetapp.ReferencePriceEvidence），这里只取价格。
		var prices map[string]struct {
			Price string `json:"price"`
		}
		if err := json.Unmarshal([]byte(entry.ReferencePricesJSON), &prices); err != nil {
			return 0, err
		}
		current := make(map[string]float64, len(quantities))
		for instrumentID, quantity := range previous {
			current[instrumentID] = quantity
		}
		listed := make(map[string]bool, len(quantities))
		for _, target := range quantities {
			listed[target.InstrumentID] = true
			if target.Hold {
				continue
			}
			quantity, err := strconv.ParseFloat(target.Quantity, 64)
			if err != nil {
				return 0, err
			}
			current[target.InstrumentID] = quantity
		}
		// 全量目标里没列出的标的目标为 0。
		for instrumentID := range current {
			if !listed[instrumentID] {
				current[instrumentID] = 0
			}
		}
		for instrumentID, evidence := range prices {
			if price, err := strconv.ParseFloat(evidence.Price, 64); err == nil && price > 0 {
				lastPrice[instrumentID] = price
			}
		}
		// 窗口前的那条只作基准，不计入。清掉的标的这次没有参考价，沿用最近一次的。
		if !(index == 0 && entry.RecordedAt <= since) {
			for instrumentID, quantity := range current {
				required += math.Abs(quantity-previous[instrumentID]) * lastPrice[instrumentID]
			}
		}
		previous = current
	}
	return required, nil
}
