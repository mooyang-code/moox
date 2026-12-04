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
	if !ok || start != history[1].RecordedAt-1 {
		t.Fatalf("跨夜目标的有效期跨进窗口，起点应前移到它之前：start=%d ok=%v", start, ok)
	}
	required, err = requiredTurnover(history, start)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(required-200) > 1e-9 { // 1→3 股 × 100
		t.Fatalf("required = %v, want 200", required)
	}
	// 基准的有效期在窗口开始前已结束（连续交易的市场）：不前移。
	if _, ok := carriedOverStart(history[:1], day1+20*minute); ok {
		t.Fatal("有效期没跨进窗口时不应前移")
	}
}
