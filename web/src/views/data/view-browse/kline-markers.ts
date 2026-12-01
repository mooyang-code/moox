import { PolygonType, getSupportedOverlays, registerOverlay, type OverlayCreate } from "klinecharts";

export const KLINE_SIGNAL_OVERLAY_NAME = "mooxReplaySignal";
export const KLINE_SIGNAL_GROUP_ID = "moox_replay_signals";

/** 通用 K 线信号标记（与具体业务来源解耦）。 */
export interface KlineSignalMarker {
  /** 对应 K 线 bar_start 的毫秒时间戳。 */
  timestamp: number;
  /** 展示短标签（如“开多”“平空”“缺价清算”）。 */
  label: string;
  /** 原始动作标识。 */
  action: string;
  /** 标记位于 K 线下方（买/多方向）或上方（卖/空方向）。 */
  position: "above" | "below";
  /** 标签与箭头颜色。 */
  color: string;
  /** 锚定价格（below 取 low，above 取 high）。 */
  value: number;
  /** 可选详情摘要，供图例或调试查看。 */
  detail?: string;
}

/**
 * 按播放进度构造待渲染的 klinecharts Overlay 定义：
 * - 传入 maxTimestamp 时仅保留 timestamp <= maxTimestamp 的信号；
 * - 同时传入 afterTimestamp 时仅保留 (afterTimestamp, maxTimestamp] 区间内的新增信号，用于逐根增量挂载。
 */
export function buildSignalOverlayCreates(
  markers: readonly KlineSignalMarker[],
  maxTimestamp?: number,
  afterTimestamp?: number
): OverlayCreate[] {
  const out: OverlayCreate[] = [];
  for (const marker of markers) {
    if (afterTimestamp !== undefined && marker.timestamp <= afterTimestamp) continue;
    if (maxTimestamp !== undefined && marker.timestamp > maxTimestamp) continue;
    out.push({
      name: KLINE_SIGNAL_OVERLAY_NAME,
      groupId: KLINE_SIGNAL_GROUP_ID,
      lock: true,
      points: [{ timestamp: marker.timestamp, value: marker.value }],
      extendData: marker
    });
  }
  return out;
}

/** 幂等注册 K 线信号自定义 Overlay（箭头三角形 + 圆角标签）。 */
export function ensureSignalOverlayRegistered(): void {
  if (typeof getSupportedOverlays === "function" && getSupportedOverlays().includes(KLINE_SIGNAL_OVERLAY_NAME)) {
    return;
  }
  if (typeof registerOverlay !== "function") return;
  registerOverlay({
    name: KLINE_SIGNAL_OVERLAY_NAME,
    totalStep: 2,
    lock: true,
    needDefaultPointFigure: false,
    needDefaultXAxisFigure: false,
    needDefaultYAxisFigure: false,
    createPointFigures: ({ overlay, coordinates, bounding }) => {
      const point = coordinates[0];
      const marker = overlay.extendData as KlineSignalMarker | undefined;
      if (!point || !marker || !Number.isFinite(point.x) || !Number.isFinite(point.y)) return [];
      if (bounding && bounding.width > 0 && (point.x < -80 || point.x > bounding.width + 80)) return [];

      const below = marker.position === "below";
      const minY = 22;
      const maxY = bounding && bounding.height > 44 ? bounding.height - 22 : point.y + 24;
      const arrowGap = 5;
      const arrowHeight = 6;
      const arrowHalfWidth = 4;
      const textGap = 3;

      if (below) {
        const tipY = Math.min(Math.max(point.y + arrowGap, minY), maxY - arrowHeight - textGap);
        const baseY = tipY + arrowHeight;
        return [
          {
            type: "polygon",
            attrs: {
              coordinates: [
                { x: point.x, y: tipY },
                { x: point.x - arrowHalfWidth, y: baseY },
                { x: point.x + arrowHalfWidth, y: baseY }
              ]
            },
            styles: { style: PolygonType.Fill, color: marker.color },
            ignoreEvent: true
          },
          {
            type: "text",
            attrs: {
              x: point.x,
              y: baseY + textGap,
              text: marker.label,
              align: "center",
              baseline: "top"
            },
            styles: {
              style: PolygonType.Fill,
              color: "#ffffff",
              backgroundColor: marker.color,
              size: 11,
              weight: 600,
              borderRadius: 3,
              paddingLeft: 5,
              paddingRight: 5,
              paddingTop: 2,
              paddingBottom: 2
            },
            ignoreEvent: true
          }
        ];
      }

      const tipY = Math.max(Math.min(point.y - arrowGap, maxY), minY + arrowHeight + textGap);
      const baseY = tipY - arrowHeight;
      return [
        {
          type: "polygon",
          attrs: {
            coordinates: [
              { x: point.x, y: tipY },
              { x: point.x - arrowHalfWidth, y: baseY },
              { x: point.x + arrowHalfWidth, y: baseY }
            ]
          },
          styles: { style: PolygonType.Fill, color: marker.color },
          ignoreEvent: true
        },
        {
          type: "text",
          attrs: {
            x: point.x,
            y: baseY - textGap,
            text: marker.label,
            align: "center",
            baseline: "bottom"
          },
          styles: {
            style: PolygonType.Fill,
            color: "#ffffff",
            backgroundColor: marker.color,
            size: 11,
            weight: 600,
            borderRadius: 3,
            paddingLeft: 5,
            paddingRight: 5,
            paddingTop: 2,
            paddingBottom: 2
          },
          ignoreEvent: true
        }
      ];
    }
  });
}
