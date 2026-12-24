import { applyMarketColors } from "@/utils/market-colors";
import { describe, expect, it } from "vitest";
import type { ReplayInstrumentEvent } from "@/api/strategy/types";
import type { KlineChartRecord } from "@/views/data/view-browse/view-browse-utils";
import { alignReplayEventsToKline, signalActionMeta } from "./replay-markers";

const HOUR = 3_600_000;
const BASE = Date.UTC(2026, 8, 2, 0, 0, 0);

const klines: KlineChartRecord[] = [
  { timestamp: BASE, open: 100, high: 105, low: 98, close: 104, volume: 10 },
  { timestamp: BASE + HOUR, open: 104, high: 110, low: 102, close: 108, volume: 12 },
  { timestamp: BASE + 2 * HOUR, open: 108, high: 112, low: 103, close: 105, volume: 15 }
];

function makeEvent(patch: Partial<ReplayInstrumentEvent>): ReplayInstrumentEvent {
  return {
    bar_end_time: String(BASE + HOUR),
    bar_start_time: String(BASE),
    action: "open_long",
    prev_quantity: 0,
    quantity: 1,
    price: 104,
    value: 104,
    ...patch
  };
}

describe("replay-markers 信号元信息与 K 线对齐", () => {
  it("仅保留 7 种状态变化回放动作的中文标签、上下位置与兜底元信息", () => {
    expect(signalActionMeta("open_long")).toMatchObject({ label: "开多", position: "below" });
    expect(signalActionMeta("close_long")).toMatchObject({ label: "平多", position: "above" });
    expect(signalActionMeta("open_short")).toMatchObject({ label: "开空", position: "above" });
    expect(signalActionMeta("close_short")).toMatchObject({ label: "平空", position: "below" });
    expect(signalActionMeta("reverse_long_to_short")).toMatchObject({ label: "反手空", position: "above" });
    expect(signalActionMeta("reverse_short_to_long")).toMatchObject({ label: "反手多", position: "below" });
    expect(signalActionMeta("liquidated")).toMatchObject({ label: "缺价清算", position: "above" });
    expect(signalActionMeta("custom_signal")).toMatchObject({ label: "custom_signal", position: "above" });
  });

  it("配色跟着市场走：加密绿涨红跌，A 股红涨绿跌，开多与上涨 K 线同色", () => {
    applyMarketColors("crypto");
    expect([signalActionMeta("open_long").color, signalActionMeta("open_short").color]).toEqual(["#00b42a", "#f53f3f"]);
    applyMarketColors("CN");
    expect([signalActionMeta("open_long").color, signalActionMeta("open_short").color]).toEqual(["#f53f3f", "#00b42a"]);
    expect(document.body.classList.contains("moox-red-up")).toBe(true);
    applyMarketColors(undefined);
  });

  it("优先按 bar_start_time 精确对齐 K 线，缺失时按 bar_end_time 回退匹配并统计窗口外事件", () => {
    const events: ReplayInstrumentEvent[] = [
      // 精确命中第 1 根（below -> low=98）
      makeEvent({ bar_start_time: String(BASE), bar_end_time: String(BASE + HOUR), action: "open_long" }),
      // bar_start_time 为 "0" 时按 bar_end_time 回退命中第 2 根（above -> high=110）
      makeEvent({
        bar_start_time: "0",
        bar_end_time: String(BASE + 2 * HOUR),
        action: "close_long",
        prev_quantity: 1,
        quantity: 0
      }),
      // 窗口外事件（早于首根 K 线）
      makeEvent({ bar_start_time: String(BASE - 5 * HOUR), bar_end_time: String(BASE - 4 * HOUR), action: "open_short" }),
      // 缺 bar_start_time 且距离前一根超过 1 根周期的非清算事件不应错配到旧 K 线
      makeEvent({ bar_start_time: "0", bar_end_time: String(BASE + 10 * HOUR), action: "close_long" })
    ];

    const aligned = alignReplayEventsToKline(events, klines);
    expect(aligned.totalEvents).toBe(4);
    expect(aligned.matchedEvents).toBe(2);
    expect(aligned.outOfRangeEvents).toBe(2);
    expect(aligned.markers).toHaveLength(2);
    expect(aligned.markers[0]).toMatchObject({
      timestamp: BASE,
      label: "开多",
      position: "below",
      value: 98
    });
    expect(aligned.markers[1]).toMatchObject({
      timestamp: BASE + HOUR,
      label: "平多",
      position: "above",
      value: 110
    });
  });

  it("缺价清算在停牌/缺 K 线时回退锚定到最后有效 K 线且不覆盖同根另一侧标记，窗口外清算仍计越界", () => {
    // 最后一根有效 K 线是 BASE + 2*HOUR，随后连续 3 根缺失并在 BASE + 5*HOUR 触发 liquidated
    const events: ReplayInstrumentEvent[] = [
      makeEvent({ bar_start_time: String(BASE + 2 * HOUR), bar_end_time: String(BASE + 3 * HOUR), action: "open_long" }),
      makeEvent({
        bar_start_time: String(BASE + 5 * HOUR),
        bar_end_time: String(BASE + 6 * HOUR),
        action: "liquidated",
        prev_quantity: 1,
        quantity: 0
      }),
      // 早于首根 K 线、恰好落在右开窗口上界（窗口外首根）与晚于窗口上界的清算均应记为窗口外
      makeEvent({ bar_start_time: String(BASE - 2 * HOUR), bar_end_time: String(BASE - HOUR), action: "liquidated" }),
      makeEvent({ bar_start_time: String(BASE + 10 * HOUR), bar_end_time: String(BASE + 11 * HOUR), action: "liquidated" }),
      makeEvent({ bar_start_time: String(BASE + 20 * HOUR), bar_end_time: String(BASE + 21 * HOUR), action: "liquidated" })
    ];

    const aligned = alignReplayEventsToKline(events, klines, { windowEndMs: BASE + 10 * HOUR });
    expect(aligned.totalEvents).toBe(5);
    expect(aligned.matchedEvents).toBe(2);
    expect(aligned.outOfRangeEvents).toBe(3);
    expect(aligned.markers).toHaveLength(2);
    expect(aligned.markers[0]).toMatchObject({
      timestamp: BASE + 2 * HOUR,
      label: "开多",
      position: "below",
      value: 103
    });
    expect(aligned.markers[1]).toMatchObject({
      timestamp: BASE + 2 * HOUR,
      label: "缺价清算",
      position: "above",
      value: 112
    });
    expect(aligned.markers[1].detail).toContain("停牌/缺K线");
  });

  it("支持多日周期回退匹配", () => {
    const threeDays = 3 * 24 * HOUR;
    const multiDayKlines: KlineChartRecord[] = [
      { timestamp: BASE, open: 10, high: 12, low: 9, close: 11 },
      { timestamp: BASE + threeDays, open: 11, high: 13, low: 10, close: 12 }
    ];
    const aligned = alignReplayEventsToKline(
      [makeEvent({ bar_start_time: "0", bar_end_time: String(BASE + threeDays), action: "open_long" })],
      multiDayKlines
    );
    expect(aligned.matchedEvents).toBe(1);
    expect(aligned.markers[0].timestamp).toBe(BASE);
  });
});
