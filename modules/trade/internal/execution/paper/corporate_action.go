package paper

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-go/log"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/marketcalendar"
)

const (
	// CorporateActionCheckInterval 是模拟盘会话检查 A 股除权除息的间隔。
	CorporateActionCheckInterval = time.Minute
	// corporateActionWindowStart 是每个交易日开始检查除权除息的北京时间（09:15，集合竞价开始），也是快照可采信的最早时间：
	// 腾讯快照切日的过程没有实测过，时间可能先翻到今天、昨收价还没换成除权参考价，此时差值为 0 会被记成当日已检查、漏调且补不回来。
	// 集合竞价开始后的快照一定是当天的；目标 09:30 才放行，从 09:15 起检查不耽误开盘。
	corporateActionWindowStart = 9*time.Hour + 15*time.Minute
	// corporateActionWindowEnd 是每个交易日停止除权除息检查的北京时间（15:00 收盘）。
	corporateActionWindowEnd = 15 * time.Hour
)

var (
	// corporateActionThreshold 是判定发生除权除息的最小价差（严格大于半分钱）。
	corporateActionThreshold = shared.MustDecimal("0.005")
	// shanghaiZone 是北京时间（无夏令时）。
	shanghaiZone = time.FixedZone("CST", 8*3600)
	// corporateActionBellwethers 用于按需探测新浪日线是否已更新至上一交易日（仅当持仓标的全都早于上一交易日时调用）。
	corporateActionBellwethers = []string{"601398.XSHG", "600519.XSHG"}
)

// corporateActionStore 是执行模拟盘除权除息调整要用的事实存储（*store.Store 实现）。
type corporateActionStore interface {
	LatestPaperCorporateActionDates(ctx context.Context, spaceID, tradingAccountID string) (map[string]string, error)
	PaperOpeningEquityHoldings(ctx context.Context, spaceID, tradingAccountID, tradeDate string) (map[string]shared.Decimal, error)
	ApplyPaperCorporateAction(ctx context.Context, req store.PaperCorporateActionApply) (store.PaperCorporateActionRecord, bool, error)
}

// accountLocker 是提供账户级互斥锁的事实存储（*store.Store 实现）。
type accountLocker interface {
	LockTradingAccountContext(ctx context.Context, accountID string) (func(), error)
}

// corporateActionProgress 记录当前上海交易日在内存里的检查进度（重启后从 t_paper_corporate_actions 恢复已调记录）。
type corporateActionProgress struct {
	mu                  sync.Mutex
	date                string
	checked             map[string]struct{}
	pending             map[string]string
	sinaSyncedToPrevDay bool
	closeAlerted        bool
	calAlerted          bool
}

func (p *corporateActionProgress) resetForDate(today string) {
	if p.date == today {
		return
	}
	p.date = today
	p.checked = make(map[string]struct{})
	p.pending = make(map[string]string)
	p.sinaSyncedToPrevDay = false
	p.closeAlerted = false
	p.calAlerted = false
}

// AdjustCorporateActions 在 A 股交易日盘前（09:15 起、只采信时间不早于当天 09:15 的快照）检查模拟账户开盘前过夜持仓的除权除息，
// 若盘前未取到快照或前收则在 15:00 收盘前每轮重试；收盘仍未取到时当日告警一次后不再调整。
//
// 两阶段拉取：先批量预取腾讯快照并立即从 2 秒热缓存读出全部候选标的的快照（跳过停牌/退市与尚未切日的标的），
// 再逐只向新浪请求前收盘价 P0，避免串行请求新浪导致快照缓存过期；
// 同时核对 P0 对应的日线交易日不早于该标的最近一次已调交易日，防止停牌间隙或日线接口滞后引发跨日重复调整。
// 写库阶段持有账户锁并在单事务内同步更新 t_paper_corporate_actions、t_paper_asset_balances 与 t_account_instrument_summaries（总成本不动），
// 并把所属组合当前未过期目标里这只标的的目标数量同步乘以 P0/P1（同一组合多个子账户只乘一次，见 store.ApplyPaperCorporateAction）。
func (a *Adapter) AdjustCorporateActions(ctx context.Context) (int, error) {
	if a == nil || a.Account.Exchange != string(exchange.ExchangeAShare) ||
		a.Account.ExecutionMode != string(exchange.ExecutionModePaper) || !a.Account.HasBalanceMarket() {
		return 0, nil
	}
	source := execution.CorporateActionsOf(a.MarketData)
	facts, ok := a.Store.(corporateActionStore)
	if source == nil || !ok {
		return 0, nil
	}
	progress := &a.corporateActions
	progress.mu.Lock()
	defer progress.mu.Unlock()

	nowUTC := a.now().UTC()
	local := nowUTC.In(shanghaiZone)
	today := local.Format("2006-01-02")
	progress.resetForDate(today)

	tradingDay, expectedPrevDay, calErr := cnTradingDayAndPrev(local)
	if calErr != nil {
		if !progress.calAlerted {
			progress.calAlerted = true
			log.WarnContextf(ctx, "模拟盘除权除息跳过：无法判定 A 股交易日历（date=%s account=%s）：%v", today, a.Account.TradingAccountID, calErr)
		}
		return 0, nil
	}
	if !tradingDay {
		return 0, nil
	}

	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, shanghaiZone)
	timeOfDay := local.Sub(dayStart)
	if timeOfDay < corporateActionWindowStart {
		return 0, nil
	}
	if timeOfDay >= corporateActionWindowEnd {
		if len(progress.pending) > 0 && !progress.closeAlerted {
			progress.closeAlerted = true
			log.WarnContextf(ctx, "模拟盘除权除息告警：收盘前仍未能完成以下持仓的除权除息检查，今日不再调整（account=%s trade_date=%s pending=%s）",
				a.Account.TradingAccountID, today, formatPendingReasons(progress.pending))
		}
		return 0, nil
	}

	// 还原开盘前过夜持仓：openingQty = currentTotal - todayBought + todaySold，
	// 既排除当日除权后新买股数，也避免盘中兜底前先卖掉旧仓位导致漏算除权红利。
	openingHoldings, err := facts.PaperOpeningEquityHoldings(ctx, a.Account.SpaceID, a.Account.TradingAccountID, today)
	if err != nil {
		return 0, storageError(err)
	}
	lastDates, err := facts.LatestPaperCorporateActionDates(ctx, a.Account.SpaceID, a.Account.TradingAccountID)
	if err != nil {
		return 0, storageError(err)
	}
	for instrumentID, lastDate := range lastDates {
		if lastDate >= today {
			progress.checked[instrumentID] = struct{}{}
		}
	}

	var candidates []string
	for instrumentID, openingQty := range openingHoldings {
		if openingQty.Cmp(shared.Zero()) <= 0 {
			continue
		}
		if _, done := progress.checked[instrumentID]; done {
			continue
		}
		candidates = append(candidates, instrumentID)
	}
	sort.Strings(candidates)
	if len(candidates) == 0 {
		progress.pending = make(map[string]string)
		return 0, nil
	}

	// 阶段 1：先批量预取快照并立即从 2 秒热缓存全部读完，避免后续串行查新浪期间缓存过期。
	keys := make([]exchange.SymbolKey, 0, len(candidates))
	for _, instrumentID := range candidates {
		keys = append(keys, exchange.NewSymbolKey(exchange.MarketTypeEquity, instrumentID))
	}
	execution.PrefetchQuotes(ctx, a, keys)

	type readyItem struct {
		instrumentID string
		snapshot     execution.CorporateActionSnapshot
	}
	ready := make([]readyItem, 0, len(candidates))
	nextPending := make(map[string]string)
	recordPending := func(instrumentID, reason string, warn bool) {
		nextPending[instrumentID] = reason
		if progress.pending[instrumentID] == reason {
			return
		}
		if warn {
			log.WarnContextf(ctx, "模拟盘除权除息延后重试：account=%s symbol=%s date=%s reason=%s",
				a.Account.TradingAccountID, instrumentID, today, reason)
		} else {
			log.InfoContextf(ctx, "模拟盘除权除息等待就绪：account=%s symbol=%s date=%s reason=%s",
				a.Account.TradingAccountID, instrumentID, today, reason)
		}
	}

	for _, instrumentID := range candidates {
		if err := ctx.Err(); err != nil {
			progress.pending = nextPending
			return 0, err
		}
		key := exchange.NewSymbolKey(exchange.MarketTypeEquity, instrumentID)
		quoteSnap, snapErr := source.GetCorporateActionSnapshot(ctx, key)
		if snapErr != nil {
			recordPending(instrumentID, fmt.Sprintf("取快照失败: %v", snapErr), false)
			continue
		}
		// 停牌/退市股在停牌日腾讯快照时间也会翻到当天但新浪无新日线：跳过本轮，待复牌日再一次性检查调整。
		if quoteSnap.Halted {
			continue
		}
		snapLocal := quoteSnap.QuoteTime.In(shanghaiZone)
		if snapDate := snapLocal.Format("2006-01-02"); snapDate != today {
			recordPending(instrumentID, fmt.Sprintf("快照日期为 %s，尚未切到 %s", snapDate, today), false)
			continue
		}
		// 日期已是今天但早于 09:15 的快照，昨收价可能还没换成除权参考价：与尚未切日一样延后重试，不记已检查。
		if snapLocal.Before(dayStart.Add(corporateActionWindowStart)) {
			recordPending(instrumentID, fmt.Sprintf("快照时间 %s 早于 09:15，昨收价可能尚未换成除权参考价", snapLocal.Format("15:04:05")), false)
			continue
		}
		ready = append(ready, readyItem{instrumentID: instrumentID, snapshot: quoteSnap})
	}

	// 阶段 2：先批量拉取上一交易日不复权收盘价并确认新浪日线是否已更新到上一交易日，再逐只判定与原子调整。
	type prevItem struct {
		instrumentID string
		snapshot     execution.CorporateActionSnapshot
		prevClose    execution.PrevDailyClose
	}
	fetched := make([]prevItem, 0, len(ready))
	for _, item := range ready {
		if err := ctx.Err(); err != nil {
			progress.pending = nextPending
			return 0, err
		}
		prevClose, prevErr := source.GetPrevTradingDayClose(ctx, item.instrumentID, today)
		if prevErr != nil {
			recordPending(item.instrumentID, fmt.Sprintf("取上一交易日收盘价失败: %v", prevErr), false)
			continue
		}
		if expectedPrevDay != "" && prevClose.TradeDate >= expectedPrevDay {
			progress.sinaSyncedToPrevDay = true
		}
		fetched = append(fetched, prevItem{instrumentID: item.instrumentID, snapshot: item.snapshot, prevClose: prevClose})
	}

	adjusted := 0
	bellwetherProbed := false
	for _, item := range fetched {
		if err := ctx.Err(); err != nil {
			progress.pending = nextPending
			return adjusted, err
		}
		instrumentID := item.instrumentID
		quoteSnap := item.snapshot
		prevClose := item.prevClose

		// 防跨日重复调整：若新浪日线滞后，返回的仍是上次除权之前的旧日线，绝不重复按旧前收计算。
		if lastDate := lastDates[instrumentID]; lastDate != "" && prevClose.TradeDate < lastDate {
			recordPending(instrumentID, fmt.Sprintf("前收盘价日期 %s 早于上次已调日期 %s，等待日线更新", prevClose.TradeDate, lastDate), false)
			continue
		}
		// 防新浪日线整体滞后误调从未除权的正常股票：若 P0 早于上一交易日，必须确认基准大盘股已更新到上一交易日，
		// 才能认定为停牌复牌股并放行；否则视为新浪日线滞后，延后重试（同轮内只探测一次基准股）。
		if expectedPrevDay != "" && prevClose.TradeDate < expectedPrevDay {
			if !progress.sinaSyncedToPrevDay && !bellwetherProbed {
				bellwetherProbed = true
				ensureSinaSyncedToPrevDay(ctx, source, progress, today, expectedPrevDay, instrumentID)
			}
			if !progress.sinaSyncedToPrevDay {
				recordPending(instrumentID, fmt.Sprintf("新浪日线尚未更新到上一交易日 %s（返回 %s），等待日线更新", expectedPrevDay, prevClose.TradeDate), false)
				continue
			}
		}
		diff := prevClose.Price.Sub(quoteSnap.PrevClose).Abs()
		if diff.Cmp(corporateActionThreshold) <= 0 {
			progress.checked[instrumentID] = struct{}{}
			continue
		}

		rec, applied, applyErr := a.applyCorporateActionLocked(ctx, facts, store.PaperCorporateActionApply{
			SpaceID:          a.Account.SpaceID,
			TradingAccountID: a.Account.TradingAccountID,
			InstrumentID:     instrumentID,
			TradeDate:        today,
			PrevCloseDate:    prevClose.TradeDate,
			PrevClose:        prevClose.Price,
			ExRefPrice:       quoteSnap.PrevClose,
			AdjustedAt:       a.now().UTC(),
		})
		if applyErr != nil {
			recordPending(instrumentID, fmt.Sprintf("写入除权除息调整失败: %v", applyErr), true)
			continue
		}
		progress.checked[instrumentID] = struct{}{}
		if applied {
			adjusted++
			log.InfoContextf(ctx, "模拟盘除权除息已调整：account=%s symbol=%s date=%s prev_date=%s prev_close=%s ex_ref=%s qty=%s->%s",
				a.Account.TradingAccountID, instrumentID, today, prevClose.TradeDate, rec.PrevClose, rec.ExRefPrice, rec.BeforeQuantity, rec.AfterQuantity)
		}
	}
	progress.pending = nextPending
	return adjusted, nil
}

func ensureSinaSyncedToPrevDay(ctx context.Context, source execution.CorporateActionSource, progress *corporateActionProgress, today, expectedPrevDay, skipSymbol string) bool {
	if expectedPrevDay == "" || progress.sinaSyncedToPrevDay {
		return true
	}
	for _, bellwether := range corporateActionBellwethers {
		if bellwether == skipSymbol {
			continue
		}
		probe, err := source.GetPrevTradingDayClose(ctx, bellwether, today)
		if err == nil && probe.TradeDate >= expectedPrevDay {
			progress.sinaSyncedToPrevDay = true
			return true
		}
	}
	return false
}

func (a *Adapter) applyCorporateActionLocked(ctx context.Context, facts corporateActionStore, req store.PaperCorporateActionApply) (store.PaperCorporateActionRecord, bool, error) {
	if locker, ok := a.Store.(accountLocker); ok {
		unlock, err := locker.LockTradingAccountContext(ctx, a.Account.TradingAccountID)
		if err != nil {
			return store.PaperCorporateActionRecord{}, false, err
		}
		defer unlock()
	}
	rec, applied, err := facts.ApplyPaperCorporateAction(ctx, req)
	if err != nil {
		return store.PaperCorporateActionRecord{}, false, storageError(err)
	}
	return rec, applied, nil
}

func cnTradingDayAndPrev(local time.Time) (bool, string, error) {
	cal, err := marketcalendar.Load("cn_stock")
	if err != nil {
		return false, "", err
	}
	civil, err := marketcalendar.NewCivilDate(local.Year(), local.Month(), local.Day())
	if err != nil {
		return false, "", err
	}
	status, err := cal.Status(civil)
	if err != nil {
		return false, "", err
	}
	if status == marketcalendar.OutOfCoverage {
		return false, "", fmt.Errorf("cn_stock 日历未覆盖 %s", local.Format("2006-01-02"))
	}
	if status != marketcalendar.TradingDay {
		return false, "", nil
	}
	prev, prevErr := cal.PrevTradingDay(civil)
	if prevErr != nil {
		return true, "", nil
	}
	return true, prev.String(), nil
}

func formatPendingReasons(pending map[string]string) string {
	keys := make([]string, 0, len(pending))
	for k := range pending {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s(%s)", k, pending[k]))
	}
	return strings.Join(parts, "; ")
}
