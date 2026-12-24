import { marketColors } from "@/utils/market-colors";
import { LineType, PolygonType, getSupportedOverlays, registerOverlay, type KLineData, type OverlayCreate } from "klinecharts";
import { OrderSide, type AssetFillMarker, type AssetLogicalHolding, type PublicKline } from "@/api/trade/types";
import { fmtPrice, fmtQtyShort } from "./format";
import { marketLabel } from "./markets";

export const ASSET_FILL_OVERLAY_NAME = "mooxAssetFillMarker";
export const ASSET_COST_OVERLAY_NAME = "mooxAssetCostLine";
export const ASSET_RETENTION_OVERLAY_NAME = "mooxAssetRetentionBoundary";
export const ASSET_REVIEW_GROUP_ID = "moox_asset_review_overlays";

export interface AlignedFillMarker {
  timestamp: number;
  side: "buy" | "sell";
  label: string;
  color: string;
  value: number;
  count: number;
  detail: string;
}

export interface CostLineSpec {
  id: string;
  price: number;
  label: string;
  color: string;
}

export interface RetentionBoundarySpec {
  showLine: boolean;
  allBeforeBoundary: boolean;
  timestamp?: number;
  label: string;
}

/** 将后端 PublicKline 列表转为升序 klinecharts KLineData。 */
export function toKlineBars(klines: readonly PublicKline[] | undefined): KLineData[] {
  if (!klines?.length) return [];
  return [...klines]
    .map(item => ({
      timestamp: Number(item.open_time),
      open: Number(item.open),
      high: Number(item.high),
      low: Number(item.low),
      close: Number(item.close),
      volume: Number(item.volume)
    }))
    .filter(
      bar =>
        Number.isFinite(bar.timestamp) &&
        Number.isFinite(bar.open) &&
        Number.isFinite(bar.high) &&
        Number.isFinite(bar.low) &&
        Number.isFinite(bar.close) &&
        bar.high > 0 &&
        bar.low > 0
    )
    .sort((a, b) => a.timestamp - b.timestamp);
}

function inferBarSpanMs(bars: readonly KLineData[]): number {
  let minGap = Number.POSITIVE_INFINITY;
  for (let i = 1; i < bars.length; i += 1) {
    const gap = bars[i].timestamp - bars[i - 1].timestamp;
    if (gap > 0 && gap < minGap) minGap = gap;
  }
  return Number.isFinite(minGap) ? minGap : 3_600_000;
}

/** 将窗口内成交点对齐到所属 1 小时 K 线；同根 K 线同方向多笔成交合并为一个清晰标签。 */
export function alignFillsToBars(fills: readonly AssetFillMarker[] | undefined, bars: readonly KLineData[]): AlignedFillMarker[] {
  if (!fills?.length || !bars.length) return [];
  const barSpanMs = inferBarSpanMs(bars);
  const firstTs = bars[0].timestamp;
  const lastEndTs = bars[bars.length - 1].timestamp + barSpanMs;
  const slots = new Map<string, AlignedFillMarker>();

  for (const fill of fills) {
    const tradedAt = Number(fill.traded_at);
    if (!Number.isFinite(tradedAt) || tradedAt < firstTs || tradedAt > lastEndTs) continue;
    // 二分找最后一根 open_time <= tradedAt 的 K 线
    let low = 0;
    let high = bars.length - 1;
    let idx = 0;
    while (low <= high) {
      const mid = (low + high) >> 1;
      if (bars[mid].timestamp <= tradedAt) {
        idx = mid;
        low = mid + 1;
      } else {
        high = mid - 1;
      }
    }
    const bar = bars[idx];
    const isBuy = fill.side === OrderSide.BUY;
    const side: "buy" | "sell" = isBuy ? "buy" : "sell";
    const slotKey = `${bar.timestamp}|${side}`;
    const line = `${isBuy ? "买入" : "卖出"} ${fmtQtyShort(fill.quantity)} @ ${fmtPrice(fill.price)}`;
    const existing = slots.get(slotKey);
    if (existing) {
      const nextCount = existing.count + 1;
      slots.set(slotKey, {
        ...existing,
        count: nextCount,
        label: `${isBuy ? "买" : "卖"}×${nextCount}`,
        detail: `${existing.detail}；${line}`
      });
    } else {
      slots.set(slotKey, {
        timestamp: bar.timestamp,
        side,
        label: isBuy ? "买" : "卖",
        color: isBuy ? marketColors().up : marketColors().down,
        value: isBuy ? bar.low : bar.high,
        count: 1,
        detail: line
      });
    }
  }

  return Array.from(slots.values()).sort(
    (a, b) => a.timestamp - b.timestamp || (a.side === b.side ? 0 : a.side === "buy" ? -1 : 1)
  );
}

/**
 * 提取应绘制的成本线：严格遵守设计文档 5.2 节规定，仅当后端标记 show_cost_line=true（永续合约或模拟盘）
 * 且成本价为正时才返回；实盘现货永远不画成本线。
 */
export function extractCostLines(holdings: readonly AssetLogicalHolding[] | undefined): CostLineSpec[] {
  if (!holdings?.length) return [];
  const palette = ["#165dff", "#722ed1", "#0fc6c2", "#eb2f96", "#fa8c16"];
  const lines: CostLineSpec[] = [];
  for (const holding of holdings) {
    if (!holding.show_cost_line) continue;
    const price = Number(holding.entry_price);
    if (!Number.isFinite(price) || price <= 0) continue;
    const scope = holding.logical_account_name || holding.logical_account_id;
    const market = marketLabel(holding.market_type);
    const label = `成本 ${fmtPrice(price)}（${scope}·${market}）`;
    lines.push({
      id: `${holding.logical_account_id}:${holding.trading_account_id}:${holding.market_type}`,
      price,
      label,
      color: palette[lines.length % palette.length]
    });
  }
  return lines;
}

/** 计算模拟盘成交明细保留边界在 K 线图上的标注形态。 */
export function buildRetentionBoundary(
  boundaryAt: string | number | undefined,
  bars: readonly KLineData[]
): RetentionBoundarySpec {
  const ts = Number(boundaryAt);
  if (!Number.isFinite(ts) || ts <= 0 || !bars.length) {
    return { showLine: false, allBeforeBoundary: false, label: "" };
  }
  const firstTs = bars[0].timestamp;
  const lastTs = bars[bars.length - 1].timestamp;
  if (ts <= firstTs) {
    return { showLine: false, allBeforeBoundary: false, label: "" };
  }
  if (ts > lastTs) {
    return { showLine: false, allBeforeBoundary: true, label: "当前窗口均早于成交明细保留边界（无成交明细）" };
  }
  // 对齐到不早于边界的首根 K 线
  const targetBar = bars.find(bar => bar.timestamp >= ts) ?? bars[bars.length - 1];
  return {
    showLine: true,
    allBeforeBoundary: false,
    timestamp: targetBar.timestamp,
    label: "← 无成交明细"
  };
}

/** 构造所有复盘叠加层定义（买卖点、成本线、成交保留边界）。 */
export function buildReviewOverlays(
  bars: readonly KLineData[],
  markers: readonly AlignedFillMarker[],
  costLines: readonly CostLineSpec[],
  retention: RetentionBoundarySpec
): OverlayCreate[] {
  const overlays: OverlayCreate[] = [];
  if (!bars.length) return overlays;

  if (retention.showLine && retention.timestamp !== undefined) {
    overlays.push({
      name: ASSET_RETENTION_OVERLAY_NAME,
      groupId: ASSET_REVIEW_GROUP_ID,
      lock: true,
      points: [{ timestamp: retention.timestamp, value: bars[0].close }],
      extendData: retention
    });
  }

  for (const cost of costLines) {
    overlays.push({
      name: ASSET_COST_OVERLAY_NAME,
      groupId: ASSET_REVIEW_GROUP_ID,
      lock: true,
      points: [{ timestamp: bars[bars.length - 1].timestamp, value: cost.price }],
      extendData: cost
    });
  }

  for (const marker of markers) {
    overlays.push({
      name: ASSET_FILL_OVERLAY_NAME,
      groupId: ASSET_REVIEW_GROUP_ID,
      lock: true,
      points: [{ timestamp: marker.timestamp, value: marker.value }],
      extendData: marker
    });
  }

  return overlays;
}

/** 幂等注册 K 线复盘自定义 Overlay（买卖点、成本水平线、成交明细保留边界线）。 */
export function ensureAssetReviewOverlaysRegistered(): void {
  if (typeof registerOverlay !== "function") return;
  const supported = typeof getSupportedOverlays === "function" ? getSupportedOverlays() : [];

  if (!supported.includes(ASSET_FILL_OVERLAY_NAME)) {
    registerOverlay({
      name: ASSET_FILL_OVERLAY_NAME,
      totalStep: 2,
      lock: true,
      needDefaultPointFigure: false,
      needDefaultXAxisFigure: false,
      needDefaultYAxisFigure: false,
      createPointFigures: ({ overlay, coordinates, bounding }) => {
        const point = coordinates[0];
        const marker = overlay.extendData as AlignedFillMarker | undefined;
        if (!point || !marker || !Number.isFinite(point.x) || !Number.isFinite(point.y)) return [];
        if (bounding && bounding.width > 0 && (point.x < -80 || point.x > bounding.width + 80)) return [];

        const below = marker.side === "buy";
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
              attrs: { x: point.x, y: baseY + textGap, text: marker.label, align: "center", baseline: "top" },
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
            attrs: { x: point.x, y: baseY - textGap, text: marker.label, align: "center", baseline: "bottom" },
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

  if (!supported.includes(ASSET_COST_OVERLAY_NAME)) {
    registerOverlay({
      name: ASSET_COST_OVERLAY_NAME,
      totalStep: 2,
      lock: true,
      needDefaultPointFigure: false,
      needDefaultXAxisFigure: false,
      needDefaultYAxisFigure: false,
      createPointFigures: ({ overlay, coordinates, bounding }) => {
        const point = coordinates[0];
        const cost = overlay.extendData as CostLineSpec | undefined;
        if (!point || !cost || !bounding || !Number.isFinite(point.y)) return [];
        if (point.y < 0 || point.y > bounding.height) return [];
        return [
          {
            type: "line",
            attrs: {
              coordinates: [
                { x: 0, y: point.y },
                { x: bounding.width, y: point.y }
              ]
            },
            styles: {
              style: LineType.Dashed,
              color: cost.color,
              size: 1.5,
              dashedValue: [5, 4]
            },
            ignoreEvent: true
          },
          {
            type: "text",
            attrs: {
              x: Math.max(8, bounding.width - 8),
              y: Math.max(14, point.y - 4),
              text: cost.label,
              align: "right",
              baseline: "bottom"
            },
            styles: {
              style: PolygonType.Fill,
              color: "#ffffff",
              backgroundColor: cost.color,
              size: 11,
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

  if (!supported.includes(ASSET_RETENTION_OVERLAY_NAME)) {
    registerOverlay({
      name: ASSET_RETENTION_OVERLAY_NAME,
      totalStep: 2,
      lock: true,
      needDefaultPointFigure: false,
      needDefaultXAxisFigure: false,
      needDefaultYAxisFigure: false,
      createPointFigures: ({ overlay, coordinates, bounding }) => {
        const point = coordinates[0];
        const retention = overlay.extendData as RetentionBoundarySpec | undefined;
        if (!point || !retention || !bounding || !Number.isFinite(point.x)) return [];
        // 边界已滑到左视口之外：当前可视 K 线都在保留期内，无需遮罩。
        if (point.x <= 0) return [];
        // 用户向左拖拽查看早于保留边界的历史区间：整块视口都处于无成交明细区间，全宽铺淡橙遮罩并置顶提示。
        if (point.x >= bounding.width) {
          return [
            {
              type: "rect",
              attrs: { x: 0, y: 0, width: bounding.width, height: bounding.height },
              styles: { style: PolygonType.Fill, color: "rgba(255, 125, 0, 0.06)" },
              ignoreEvent: true
            },
            {
              type: "text",
              attrs: {
                x: 10,
                y: 12,
                text: "当前可视区间早于成交明细保留边界（无成交明细）",
                align: "left",
                baseline: "top"
              },
              styles: {
                style: PolygonType.Fill,
                color: "#ffffff",
                backgroundColor: "#ff7d00",
                size: 11,
                weight: 600,
                borderRadius: 3,
                paddingLeft: 6,
                paddingRight: 6,
                paddingTop: 2,
                paddingBottom: 2
              },
              ignoreEvent: true
            }
          ];
        }
        // 边界靠近左侧边缘时把标签翻到边界线右侧，避免左对齐文字裁切出画布。
        const flipRight = point.x < 110;
        return [
          {
            type: "rect",
            attrs: { x: 0, y: 0, width: point.x, height: bounding.height },
            styles: { style: PolygonType.Fill, color: "rgba(255, 125, 0, 0.06)" },
            ignoreEvent: true
          },
          {
            type: "line",
            attrs: {
              coordinates: [
                { x: point.x, y: 0 },
                { x: point.x, y: bounding.height }
              ]
            },
            styles: {
              style: LineType.Dashed,
              color: "#ff7d00",
              size: 1.5,
              dashedValue: [4, 4]
            },
            ignoreEvent: true
          },
          {
            type: "text",
            attrs: {
              x: flipRight ? point.x + 6 : point.x - 6,
              y: 12,
              text: retention.label,
              align: flipRight ? "left" : "right",
              baseline: "top"
            },
            styles: {
              style: PolygonType.Fill,
              color: "#ffffff",
              backgroundColor: "#ff7d00",
              size: 11,
              weight: 600,
              borderRadius: 3,
              paddingLeft: 6,
              paddingRight: 6,
              paddingTop: 2,
              paddingBottom: 2
            },
            ignoreEvent: true
          }
        ];
      }
    });
  }
}
