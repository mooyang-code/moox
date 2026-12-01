import type { CrossAccountExposureItem, LogicalAccount, QueryCrossAccountExposureRsp } from "@/api/trade/types";
import { logicalInEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { fmtMoney, fmtPercent, fmtSigned } from "./shared/format";
import { parseOptionalNumber } from "./shared/performance-model";

export function isCryptoSpace(spaceId: string | undefined): boolean {
  return (spaceId || "").trim().toLowerCase() === "crypto";
}

/** 当前环境下出现过的结算币列表（排序去重），用于环境维度敞口与盈亏贡献榜过滤。 */
export function settlementOptionsForEnv(logicals: readonly LogicalAccount[], env: Environment): string[] {
  const set = new Set<string>();
  for (const item of logicals) {
    if (logicalInEnvironment(item, env) && item.settlement_asset) {
      set.add(item.settlement_asset);
    }
  }
  return Array.from(set).sort();
}

export interface ExposureBarDatum {
  asset: string;
  netNotional: number;
  grossNotional: number;
  longNotional: number;
  shortNotional: number;
  equityRatio: number | null;
  exceedsThreshold: boolean;
  logicalCount: number;
}

const MAX_CHART_ITEMS = 20;

export function toExposureBarData(items: readonly CrossAccountExposureItem[] | undefined): ExposureBarDatum[] {
  if (!items?.length) return [];
  return [...items]
    .map(item => ({
      asset: item.asset,
      netNotional: Number(item.net_notional),
      grossNotional: Number(item.gross_notional),
      longNotional: Number(item.long_notional),
      shortNotional: Number(item.short_notional),
      equityRatio: parseOptionalNumber(item.equity_ratio),
      exceedsThreshold: Boolean(item.exceeds_threshold),
      logicalCount: item.logical_account_count
    }))
    .filter(row => Number.isFinite(row.netNotional))
    .sort((a, b) => Math.abs(b.netNotional) - Math.abs(a.netNotional))
    .slice(0, MAX_CHART_ITEMS);
}

/** 构造跨组合净敞口柱状图（水平条形图，多头绿/空头红，仅在存在对应方向敞口且达阈值一半时绘集中度阈值参考线并开启量程自适应与裁剪）。 */
export function buildExposureBarSpec(rsp: QueryCrossAccountExposureRsp | null): Record<string, unknown> | null {
  if (!rsp) return null;
  const rows = toExposureBarData(rsp.items);
  if (!rows.length) return null;
  const unit = rsp.settlement_asset || "";
  const totalEquity = parseOptionalNumber(rsp.total_equity);
  const threshold = parseOptionalNumber(rsp.concentration_threshold);
  const maxLong = Math.max(0, ...rows.map(item => item.netNotional));
  const maxShort = Math.max(0, ...rows.map(item => -item.netNotional));

  const markLine: Record<string, unknown>[] = [];
  let axisSoftMax: number | undefined;
  let axisSoftMin: number | undefined;
  if (!rsp.total_equity_incomplete && totalEquity && totalEquity > 0 && threshold && threshold > 0) {
    const limit = totalEquity * threshold;
    const pctText = `${(threshold * 100).toFixed(0)}%`;
    if (maxLong >= limit * 0.5) {
      axisSoftMax = limit;
      markLine.push({
        x: limit,
        clip: true,
        line: { style: { stroke: "#ff7d00", lineDash: [4, 3], lineWidth: 1.2 } },
        label: {
          visible: true,
          confine: true,
          text: `+${pctText} 阈值`,
          position: "insideEndTop",
          style: { fill: "#ff7d00", fontSize: 11 }
        }
      });
    }
    if (maxShort >= limit * 0.5) {
      axisSoftMin = -limit;
      markLine.push({
        x: -limit,
        clip: true,
        line: { style: { stroke: "#ff7d00", lineDash: [4, 3], lineWidth: 1.2 } },
        label: {
          visible: true,
          confine: true,
          text: `-${pctText} 阈值`,
          position: "insideEndTop",
          style: { fill: "#ff7d00", fontSize: 11 }
        }
      });
    }
  }

  const title = { value: (datum?: ExposureBarDatum) => datum?.asset || "" };
  const content = [
    {
      key: "净名义敞口",
      value: (datum?: ExposureBarDatum) => `${fmtSigned(datum?.netNotional)}${unit ? ` ${unit}` : ""}`
    },
    {
      key: "总名义敞口",
      value: (datum?: ExposureBarDatum) => `${fmtMoney(datum?.grossNotional)}${unit ? ` ${unit}` : ""}`
    },
    {
      key: "占总权益",
      value: (datum?: ExposureBarDatum) =>
        datum?.equityRatio !== null && datum?.equityRatio !== undefined ? fmtPercent(datum.equityRatio) : "—"
    },
    {
      key: "涉及组合",
      value: (datum?: ExposureBarDatum) => `${datum?.logicalCount ?? 0} 个`
    }
  ];

  return {
    type: "bar",
    animation: false,
    direction: "horizontal",
    data: [{ id: "exposure", values: rows }],
    yField: "asset",
    xField: "netNotional",
    bar: {
      style: {
        fill: (datum: ExposureBarDatum) => (datum.netNotional >= 0 ? "#00b42a" : "#f53f3f"),
        cornerRadius: 2
      }
    },
    markLine: markLine.length ? markLine : undefined,
    axes: [
      { orient: "left", type: "band" },
      {
        orient: "bottom",
        type: "linear",
        ...(axisSoftMin !== undefined ? { softMin: axisSoftMin } : {}),
        ...(axisSoftMax !== undefined ? { softMax: axisSoftMax } : {}),
        title: { visible: true, text: `净名义敞口${unit ? `（${unit}）` : ""}` }
      }
    ],
    tooltip: { mark: { title, content }, dimension: { title, content } }
  };
}
