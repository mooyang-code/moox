import { beforeEach, describe, expect, it, vi } from "vitest";
import type { ReplayInstrumentEvent } from "@/api/strategy-types";
import type { KlineChartRecord } from "./view-browse-utils";

const klineMocks = vi.hoisted(() => {
  const registered = new Map<string, any>();
  return {
    registered,
    getSupportedOverlays: vi.fn(() => Array.from(registered.keys())),
    registerOverlay: vi.fn((tpl: any) => {
      registered.set(tpl.name, tpl);
    })
  };
});

vi.mock("klinecharts", () => ({
  PolygonType: { Fill: "fill", Stroke: "stroke", StrokeFill: "stroke_fill" },
  getSupportedOverlays: klineMocks.getSupportedOverlays,
  registerOverlay: klineMocks.registerOverlay
}));

import {
  KLINE_SIGNAL_GROUP_ID,
  KLINE_SIGNAL_OVERLAY_NAME,
  SIGNAL_ACTION_META,
  alignReplayEventsToKline,
  buildSignalOverlayCreates,
  ensureSignalOverlayRegistered,
  signalActionMeta
} from "./kline-markers";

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

describe("kline-markers 信号对齐与 Overlay 注册", () => {
  beforeEach(() => {
    klineMocks.registered.clear();
    klineMocks.getSupportedOverlays.mockClear();
    klineMocks.registerOverlay.mockClear();
  });

  it("涵盖全部 11 种回放动作的中文标签、上下位置与兜底元信息", () => {
    expect(Object.keys(SIGNAL_ACTION_META)).toHaveLength(11);
    expect(signalActionMeta("open_long")).toMatchObject({ label: "开多", position: "below" });
    expect(signalActionMeta("close_long")).toMatchObject({ label: "平多", position: "above" });
    expect(signalActionMeta("open_short")).toMatchObject({ label: "开空", position: "above" });
    expect(signalActionMeta("close_short")).toMatchObject({ label: "平空", position: "below" });
    expect(signalActionMeta("liquidated")).toMatchObject({ label: "缺价清算", position: "above" });
    expect(signalActionMeta("custom_signal")).toMatchObject({ label: "custom_signal", position: "above" });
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
      makeEvent({ bar_start_time: "0", bar_end_time: String(BASE + 10 * HOUR), action: "reduce_long" })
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

  it("支持多日周期回退匹配且可视区外坐标直接剪裁不生成图形", () => {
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

    ensureSignalOverlayRegistered();
    const tpl = klineMocks.registered.get(KLINE_SIGNAL_OVERLAY_NAME);
    expect(
      tpl.createPointFigures({
        overlay: { extendData: aligned.markers[0] },
        coordinates: [{ x: -120, y: 100 }],
        bounding: { width: 600, height: 300 }
      })
    ).toEqual([]);
    expect(
      tpl.createPointFigures({
        overlay: { extendData: aligned.markers[0] },
        coordinates: [{ x: 720, y: 100 }],
        bounding: { width: 600, height: 300 }
      })
    ).toEqual([]);
  });

  it("按播放进度过滤 Overlay、幂等注册并生成上下方向的几何图形与边界夹持", () => {
    const { markers } = alignReplayEventsToKline(
      [
        makeEvent({ bar_start_time: String(BASE), action: "open_long" }),
        makeEvent({ bar_start_time: String(BASE + 2 * HOUR), action: "liquidated" })
      ],
      klines
    );

    const all = buildSignalOverlayCreates(markers);
    expect(all).toHaveLength(2);
    expect(all[0]).toMatchObject({
      name: KLINE_SIGNAL_OVERLAY_NAME,
      groupId: KLINE_SIGNAL_GROUP_ID,
      lock: true,
      points: [{ timestamp: BASE, value: 98 }]
    });

    const partial = buildSignalOverlayCreates(markers, BASE + HOUR);
    expect(partial).toHaveLength(1);
    expect(partial[0].points?.[0]?.timestamp).toBe(BASE);

    ensureSignalOverlayRegistered();
    ensureSignalOverlayRegistered();
    expect(klineMocks.registerOverlay).toHaveBeenCalledTimes(1);

    const tpl = klineMocks.registered.get(KLINE_SIGNAL_OVERLAY_NAME);
    const belowFigures = tpl.createPointFigures({
      overlay: { extendData: markers[0] },
      coordinates: [{ x: 100, y: 200 }],
      bounding: { width: 600, height: 300 }
    });
    expect(belowFigures).toHaveLength(2);
    expect(belowFigures[0].type).toBe("polygon");
    expect(belowFigures[1]).toMatchObject({
      type: "text",
      attrs: { x: 100, text: "开多", baseline: "top" },
      styles: { backgroundColor: "#ef5350" }
    });

    // 贴近顶部边界时仍夹持在可视区域内
    const aboveFigures = tpl.createPointFigures({
      overlay: { extendData: markers[1] },
      coordinates: [{ x: 200, y: 4 }],
      bounding: { width: 600, height: 300 }
    });
    expect(aboveFigures).toHaveLength(2);
    expect(aboveFigures[1]).toMatchObject({
      type: "text",
      attrs: { x: 200, text: "缺价清算", baseline: "bottom" }
    });
    expect(aboveFigures[1].attrs.y).toBeGreaterThanOrEqual(22);
  });
});
