package runtime

import (
	"math"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

func TestRequiredTurnoverSumsTargetChanges(t *testing.T) {
	since := int64(1_000)
	receipts := []store.TargetHistoryRecord{
		// 窗口前的基准：BTC 1、ETH 10。
		{RecordedAt: 900, QuantityTargetsJSON: `[{"instrument_id":"BTC","quantity":"1"},{"instrument_id":"ETH","quantity":"10"}]`,
			ReferencePricesJSON: `{"BTC":{"instrument_id":"BTC","price":"100"},"ETH":{"instrument_id":"ETH","price":"10"}}`},
		// BTC 加到 3（变化 2×100），ETH 保持。
		{RecordedAt: 1_100, QuantityTargetsJSON: `[{"instrument_id":"BTC","quantity":"3"},{"instrument_id":"ETH","hold":true}]`,
			ReferencePricesJSON: `{"BTC":{"instrument_id":"BTC","price":"100"}}`},
		// ETH 不再列出即目标为 0（变化 10×10，沿用上次参考价），BTC 不变。
		{RecordedAt: 1_200, QuantityTargetsJSON: `[{"instrument_id":"BTC","quantity":"3"}]`,
			ReferencePricesJSON: `{"BTC":{"instrument_id":"BTC","price":"100"}}`},
	}
	required, err := requiredTurnover(receipts, since)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(required-300) > 1e-9 {
		t.Fatalf("required = %v, want 300", required)
	}
	// 没有窗口前基准时，第一个目标与空仓比较。
	required, err = requiredTurnover(receipts[1:], since)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(required-300) > 1e-9 { // BTC 0→3 计 300，ETH 保持没有已知数量计 0
		t.Fatalf("required without baseline = %v, want 300", required)
	}
}

func TestRequiredTurnoverDropsStaleBaseline(t *testing.T) {
	// 基准和窗口内第一张隔了很久（策略停过），从空仓算起：BTC 0→3 计 300。
	receipts := []store.TargetHistoryRecord{
		{RecordedAt: 100, QuantityTargetsJSON: `[{"instrument_id":"BTC","quantity":"3"}]`,
			ReferencePricesJSON: `{"BTC":{"price":"100"}}`},
		{RecordedAt: 10_000, BarEndTime: 10_000, ValidUntil: 10_060,
			QuantityTargetsJSON: `[{"instrument_id":"BTC","quantity":"3"}]`, ReferencePricesJSON: `{"BTC":{"price":"100"}}`},
	}
	required, err := requiredTurnover(receipts, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(required-300) > 1e-9 {
		t.Fatalf("required = %v, want 300", required)
	}
}

func TestCarriedOverTargetChangeCountsAtTheOpen(t *testing.T) {
	// A 股：前一天 14:55 的目标 1 股，15:00 加到 3 股、有效到次日 09:40；次日 09:31 看最近 1 小时，开盘成交对应的是 15:00 那次变化。
	const minute = int64(60_000)
	day1 := int64(1_000_000_000)
	day2Open := day1 + 18*60*minute
	history := []store.TargetHistoryRecord{
		{RecordedAt: day1, BarEndTime: day1, ValidUntil: day1 + 10*minute,
			QuantityTargetsJSON: `[{"instrument_id":"A","quantity":"1"}]`, ReferencePricesJSON: `{"A":{"price":"100"}}`},
		{RecordedAt: day1 + 5*minute, BarEndTime: day1 + 5*minute, ValidUntil: day2Open + 10*minute,
			QuantityTargetsJSON: `[{"instrument_id":"A","quantity":"3"}]`, ReferencePricesJSON: `{"A":{"price":"100"}}`},
	}
	since := day2Open + minute - 60*minute
	window := history[1:] // 窗口查询只带回窗口前最近的一条作基准
	required, err := requiredTurnover(window, since)
	if err != nil {
		t.Fatal(err)
	}
	if required != 0 {
		t.Fatalf("只拿跨夜目标当基准时所需成交额应为 0（误报的原因），得到 %v", required)
	}
	start, ok := carriedOverStart(window, since)
	if !ok || start != history[1].RecordedAt-8*60*minute {
		t.Fatalf("跨夜目标的有效期跨进窗口，起点应前移到上一个交易日开盘之前：start=%d ok=%v", start, ok)
	}
	required, err = requiredTurnover(history, start)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(required-300) > 1e-9 { // 当天两次变化：0→1、1→3 股 × 100
		t.Fatalf("required = %v, want 300", required)
	}
	// 基准的有效期在窗口开始前已结束（连续交易的市场）：不前移。
	if _, ok := carriedOverStart(history[:1], day1+20*minute); ok {
		t.Fatal("有效期没跨进窗口时不应前移")
	}
	// 午休顺延的目标（有效约 100 分钟）跨进窗口：只前移到它之前。
	noon := []store.TargetHistoryRecord{{RecordedAt: day1, ValidUntil: day1 + 100*minute}}
	if start, ok := carriedOverStart(noon, day1+36*minute); !ok || start != day1-1 {
		t.Fatalf("午休顺延目标：start=%d ok=%v", start, ok)
	}
}

func TestCarriedOverCountsPreviousTradingDayChanges(t *testing.T) {
	// A 股 T+1：前一天 13:05 换仓（A→B），之后目标不变；当天卖不掉的部分在次日 09:30 执行。
	const minute = int64(60_000)
	const hour = 60 * minute
	day1 := int64(1_000_000_000) // 前一天 09:35
	closeAt := day1 + 5*hour + 25*minute
	nextValid := day1 + 24*hour + 5*minute // 次日 09:40
	record := func(at, validUntil int64, instrument string) store.TargetHistoryRecord {
		return store.TargetHistoryRecord{RecordedAt: at, BarEndTime: at, ValidUntil: validUntil,
			QuantityTargetsJSON: `[{"instrument_id":"` + instrument + `","quantity":"1"}]`,
			ReferencePricesJSON: `{"` + instrument + `":{"price":"100"}}`}
	}
	history := []store.TargetHistoryRecord{
		// 再前一天的跨夜目标，作查询基准；它在当天第一个目标到达时仍有效。
		record(day1-18*hour-35*minute, day1+5*minute, "A"),
		record(day1, day1+10*minute, "A"),
		record(day1+3*hour+30*minute, day1+3*hour+40*minute, "B"),
		record(closeAt, nextValid, "B"),
	}
	since := nextValid - 9*minute - hour // 次日 09:31 往前 1 小时
	start, ok := carriedOverStart(history[3:], since)
	if !ok || start != closeAt-8*hour {
		t.Fatalf("跨夜目标应前移到上一个交易日开盘之前：start=%d ok=%v", start, ok)
	}
	required, err := requiredTurnover(history, start)
	if err != nil {
		t.Fatal(err)
	}
	// 只计 13:05 的换仓：卖 A 100 + 买 B 100；跨夜基准不能当成“策略停过”而从空仓重算。
	if math.Abs(required-200) > 1e-9 {
		t.Fatalf("required = %v, want 200", required)
	}
}
