import { beforeEach, describe, expect, it, vi } from "vitest";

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
  buildSignalOverlayCreates,
  ensureSignalOverlayRegistered,
  type KlineSignalMarker
} from "./kline-markers";

const HOUR = 3_600_000;
const BASE = Date.UTC(2026, 8, 2, 0, 0, 0);

const markers: KlineSignalMarker[] = [
  { timestamp: BASE, label: "开多", action: "open_long", position: "below", color: "#ef5350", value: 98 },
  { timestamp: BASE + HOUR, label: "平多", action: "close_long", position: "above", color: "#26a69a", value: 110 },
  { timestamp: BASE + 2 * HOUR, label: "缺价清算", action: "liquidated", position: "above", color: "#f97316", value: 112 }
];

describe("kline-markers Overlay 注册与构造", () => {
  beforeEach(() => {
    klineMocks.registered.clear();
    klineMocks.getSupportedOverlays.mockClear();
    klineMocks.registerOverlay.mockClear();
  });

  it("支持全量、截止时刻与增量区间过滤 Overlay 定义", () => {
    const all = buildSignalOverlayCreates(markers);
    expect(all).toHaveLength(3);
    expect(all[0]).toMatchObject({
      name: KLINE_SIGNAL_OVERLAY_NAME,
      groupId: KLINE_SIGNAL_GROUP_ID,
      lock: true,
      points: [{ timestamp: BASE, value: 98 }]
    });

    const partial = buildSignalOverlayCreates(markers, BASE + HOUR);
    expect(partial).toHaveLength(2);
    expect(partial.map(item => item.points?.[0]?.timestamp)).toEqual([BASE, BASE + HOUR]);

    const incremental = buildSignalOverlayCreates(markers, BASE + 2 * HOUR, BASE + HOUR);
    expect(incremental).toHaveLength(1);
    expect(incremental[0].points?.[0]?.timestamp).toBe(BASE + 2 * HOUR);

    const emptyStep = buildSignalOverlayCreates(markers, BASE + 3 * HOUR, BASE + 2 * HOUR);
    expect(emptyStep).toHaveLength(0);
  });

  it("幂等注册自定义 Overlay、剪裁可视区外坐标并生成上下方向图形与边界夹持", () => {
    ensureSignalOverlayRegistered();
    ensureSignalOverlayRegistered();
    expect(klineMocks.registerOverlay).toHaveBeenCalledTimes(1);

    const tpl = klineMocks.registered.get(KLINE_SIGNAL_OVERLAY_NAME);
    expect(
      tpl.createPointFigures({
        overlay: { extendData: markers[0] },
        coordinates: [{ x: -120, y: 100 }],
        bounding: { width: 600, height: 300 }
      })
    ).toEqual([]);
    expect(
      tpl.createPointFigures({
        overlay: { extendData: markers[0] },
        coordinates: [{ x: 720, y: 100 }],
        bounding: { width: 600, height: 300 }
      })
    ).toEqual([]);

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
      overlay: { extendData: markers[2] },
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
