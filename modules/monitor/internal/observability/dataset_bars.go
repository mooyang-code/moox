package observability

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/alerttext"
	"github.com/mooyang-code/moox/modules/monitor/internal/kline"
	"github.com/mooyang-code/moox/modules/monitor/internal/marketclock"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	"github.com/mooyang-code/moox/packages/barclock"
	frequencypkg "github.com/mooyang-code/moox/packages/frequency"
)

// spaceClock 是一个空间的市场时钟；err 非空时说明为什么无法按交易日历判断。
type spaceClock struct {
	clock marketclock.MarketClock
	err   error
}

// spaceClocks 按采集任务清单给每个空间选市场时钟：有交易日历的任务（A 股）优先，其次是全天交易的加密货币。
// 清单不可用或空间里没有采集任务时，这个空间不按交易日历判断（只显示原因，不改变数据集状态）。
func (b Builder) spaceClocks(ctx context.Context, now time.Time) map[string]spaceClock {
	out := make(map[string]spaceClock)
	if b.Inventory == nil {
		return out
	}
	snapshot, _, err := b.Inventory.GetAllowStale(ctx, now)
	if err != nil {
		return out
	}
	chosen := make(map[string]kline.TaskResultInventoryEntry)
	for _, entry := range snapshot.Entries {
		current, ok := chosen[entry.SpaceID]
		if !ok || strings.TrimSpace(current.CalendarID) == "" && strings.TrimSpace(entry.CalendarID) != "" {
			chosen[entry.SpaceID] = entry
		}
	}
	for spaceID, entry := range chosen {
		clock, err := marketclock.MarketClockFor(entry.MarketID, entry.CalendarID, entry.Timezone, entry.Sessions)
		if errors.Is(err, barclock.ErrUnknownMarket) {
			err = fmt.Errorf("%w：%w", unknownMarketError{marketID: entry.MarketID}, err)
		}
		out[spaceID] = spaceClock{clock: clock, err: err}
	}
	return out
}

// inventoryDeclaredLateness 返回采集任务声明的允许迟到（数据源自身的发布延迟，例如 A 股 5m 的 90 秒），
// 按（空间, 数据集, 周期）索引；没有声明的不收。同一个数据集有多个任务时取最大的那个。
// 与 K 线新鲜度检查读的是同一份清单、同一个字段（见 kline 包的 inventoryRule），所以页面上的「允许迟到」
// 与那条检查的判定不会各算一套。
func (b Builder) inventoryDeclaredLateness(ctx context.Context, now time.Time) map[string]time.Duration {
	out := map[string]time.Duration{}
	if b.Inventory == nil {
		return out
	}
	snapshot, _, err := b.Inventory.GetAllowStale(ctx, now)
	if err != nil {
		return out
	}
	for _, entry := range snapshot.Entries {
		if entry.AllowedLatenessSeconds <= 0 {
			continue
		}
		key := datasetScopeKey(entry.SpaceID, entry.DatasetID, strings.ToLower(strings.TrimSpace(entry.Frequency)))
		if declared := time.Duration(entry.AllowedLatenessSeconds) * time.Second; declared > out[key] {
			out[key] = declared
		}
	}
	return out
}

// unknownMarketError 是采集任务声明的市场没有在 barclock 登记时给人看的提示。
type unknownMarketError struct{ marketID string }

func (e unknownMarketError) Error() string {
	return fmt.Sprintf("市场 %s 没有登记，无法判断交易时段", e.marketID)
}

// barFacts 是一个数据集最新一根 K 线的到达情况。
type barFacts struct {
	latestClose time.Time
	// delay 是最新一根的到达时间 − 收线时间，在到达那一刻定值，之后不随当前时间增长。
	delay      time.Duration
	delayKnown bool
	// expected 是预期 K 线：此刻应已收线的最新一根。
	expected marketclock.Bar
	// waiting 是应收却还没到的根数，waitingSince 是其中最早一根的收线时间（应到时间），overdue 是它已晚多久（当前时间 − 应到时间）。
	waiting      int
	waitingSince time.Time
	overdue      time.Duration
	// confirmed 表示生产者在应到时间之后上报过、上报里仍没有这根；confirmedOverdue 是那次上报时它已晚多久。
	confirmed        bool
	confirmedOverdue time.Duration
	// issue 说明无法按交易日历判断的原因。
	issue error
}

// evaluateBars 用市场时钟识别输出水位对应的那一根（水位是 K 线在存储里的 data_time，即开盘时间），
// 算出它的收线时间与到达延迟，并和此刻应已收线的最新一根（预期 K 线）比较，数出还在等待的根数。
// 不使用“当前时间 − 最新 K 线时间”：休市、午休、节假日不会被当作落后。
//
// confirmedAt 是生产者最近一次上报快照的时刻（Monitor 只能看到这一刻的输出水位）。生产者每 30 秒上报一次，
// 一根准时写完的 K 线最长要等 30 秒才出现在 Monitor 里：overdue 按当前时间算，用于展示；判过期看 confirmedOverdue——
// 上报那一刻它已晚超过允许迟到仍没有，才算确认迟到，不会把还没来得及上报的准时 K 线判成过期。
// confirmedAt 为零、晚于 now（时钟偏差）或超过 monmetrics.ReportSnapshotGrace 没有新上报时按 now 处理。
func evaluateBars(sc spaceClock, freqRaw string, output, arrival, confirmedAt, now time.Time) barFacts {
	facts := barFacts{}
	if sc.err != nil {
		facts.issue = sc.err
		return facts
	}
	freq, err := frequencypkg.Parse(freqRaw)
	if err != nil {
		facts.issue = fmt.Errorf("周期 %q 无效", freqRaw)
		return facts
	}
	expected, err := sc.clock.LatestClosed(now, freq)
	if err != nil {
		facts.issue = err
		return facts
	}
	facts.expected = expected
	if output.IsZero() {
		return facts
	}
	latest, err := sc.clock.BarAt(output, freq)
	if err != nil {
		facts.issue = err
		return facts
	}
	facts.latestClose = latest.Close
	if !arrival.IsZero() {
		facts.delay = max(arrival.Sub(latest.Close), 0)
		facts.delayKnown = true
	}
	if latest.Close.Before(expected.Close) {
		count, first, err := sc.clock.ClosedBarsAfter(latest, expected.Close, freq)
		if err != nil {
			facts.issue = err
			return facts
		}
		facts.waiting, facts.waitingSince = count, first.Close
		facts.overdue = max(now.Sub(first.Close), 0)
		confirmedAt = monmetrics.SnapshotTime(confirmedAt, now)
		if !confirmedAt.Before(first.Close) {
			facts.confirmed, facts.confirmedOverdue = true, confirmedAt.Sub(first.Close)
		}
	}
	return facts
}

// waitingSinceRun 用于交易所市场里还没写入过任何一根的数据集（例如收盘后才启用、生产者登记时记了一次空运行）：
// 最近一次运行之后已收线的根都算等待中。否则没有输出水位就永远没有等待中的 K 线，休市豁免会把开盘后一直没写入的故障放过。
func waitingSinceRun(sc spaceClock, freqRaw string, output, lastRun time.Time, facts barFacts) barFacts {
	if !output.IsZero() || lastRun.IsZero() || facts.issue != nil || facts.waiting > 0 || facts.expected.Close.IsZero() {
		return facts
	}
	freq, err := frequencypkg.Parse(freqRaw)
	if err != nil {
		return facts
	}
	before, err := sc.clock.LatestClosed(lastRun, freq)
	if err != nil || !before.Close.Before(facts.expected.Close) {
		return facts
	}
	count, first, err := sc.clock.ClosedBarsAfter(before, facts.expected.Close, freq)
	if err != nil || count == 0 {
		return facts
	}
	facts.waiting, facts.waitingSince = count, first.Close
	return facts
}

// clockIssueText 是无法按交易日历判断时给人看的原因。没有交易日历的空间（没有采集任务声明市场）不是行情 K 线，
// 本来就不判断到达延迟，不给提示。
func clockIssueText(err error) string {
	switch {
	case err == nil, errors.Is(err, marketclock.ErrNoTradingCalendar):
		return ""
	case errors.Is(err, marketclock.ErrCalendarNotCovered):
		return "日历未覆盖：" + strings.TrimPrefix(err.Error(), marketclock.ErrCalendarNotCovered.Error()+"：")
	case errors.Is(err, marketclock.ErrAlignmentUnconfirmed):
		return "周期对齐未确认，暂不判断"
	default:
		var unknown unknownMarketError
		if errors.As(err, &unknown) {
			return unknown.Error()
		}
		return err.Error()
	}
}

// waitingReason 说明还没到的那根：哪一根、已晚多久、缺几根、允许迟到多久。
func waitingReason(item DatasetFrequencyStatus) string {
	return fmt.Sprintf("等待中：%s 收线的那根已晚 %s 仍未到（缺 %d 根，允许迟到 %s）",
		alerttext.Time(item.WaitingSince), alerttext.Duration(time.Duration(item.OverdueSeconds)*time.Second),
		item.WaitingBars, alerttext.Duration(time.Duration(item.LatenessLimitSeconds)*time.Second))
}
