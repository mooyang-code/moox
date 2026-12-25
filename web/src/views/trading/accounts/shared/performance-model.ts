import { marketColors } from "@/utils/market-colors";
import type {
  Cashflow,
  GetPortfolioPerformanceRsp,
  PortfolioDrawdownPoint,
  PortfolioNavPoint,
  PortfolioPeriodReturn
} from "@/api/trade/types";
import { cashflowSourceLabels } from "@/api/trade";
import { formatInstant, msToWallClock, zoneSuffix } from "@/utils/time-zone";
import { fmtMoney, fmtPercent, fmtSigned } from "./format";

export type PerfView = "nav" | "return" | "equity" | "drawdown";
export type PerfRange = "7d" | "30d" | "90d" | "all";
export type CompareView = "nav" | "return" | "drawdown";

export const PERF_VIEW_OPTIONS: readonly { key: PerfView; label: string }[] = [
  { key: "nav", label: "单位净值" },
  { key: "return", label: "累计收益率" },
  { key: "equity", label: "绝对权益" },
  { key: "drawdown", label: "水下回撤" }
];

export const PERF_RANGE_OPTIONS: readonly { key: PerfRange; label: string; days: number | null }[] = [
  { key: "7d", label: "7 天", days: 7 },
  { key: "30d", label: "30 天", days: 30 },
  { key: "90d", label: "90 天", days: 90 },
  { key: "all", label: "全部", days: null }
];

export const PERIOD_LABELS: Record<string, string> = {
  "1d": "近 1 天",
  "7d": "近 7 天",
  "30d": "近 30 天",
  "90d": "近 90 天",
  all: "成立以来"
};

const COMPARE_PALETTE = ["#165dff", "#00b42a", "#ff7d00", "#722ed1", "#0fc6c2", "#f53f3f", "#eb2f96", "#3491fa"] as const;

const MINUTE_BUCKET_MS = 60_000;

/** 对比图按勾选顺序给每个对象分配颜色，最多 8 个互不重复。 */
export function comparisonColors(keys: readonly string[]): Map<string, string> {
  return new Map(keys.map((key, idx) => [key, COMPARE_PALETTE[idx % COMPARE_PALETTE.length]]));
}

export function periodLabel(period: string): string {
  return PERIOD_LABELS[period] || period;
}

export function parseOptionalNumber(value: string | number | undefined | null): number | null {
  if (value === undefined || value === null || (typeof value === "string" && value.trim() === "")) return null;
  const n = Number(value);
  return Number.isFinite(n) ? n : null;
}

export function fmtNav(value: string | number | undefined | null, digits = 4): string {
  const n = parseOptionalNumber(value);
  return n === null ? "—" : n.toFixed(digits);
}

export function fmtRatio(value: string | number | undefined | null, digits = 2): string {
  const n = parseOptionalNumber(value);
  return n === null ? "—" : n.toFixed(digits);
}

export function fmtPercentText(value: string | number | undefined | null, digits = 2): string {
  const n = parseOptionalNumber(value);
  return fmtPercent(n, digits);
}

export function fmtUnsignedPercent(value: string | number | undefined | null, digits = 2): string {
  const n = parseOptionalNumber(value);
  if (n === null) return "—";
  return `${(n * 100).toFixed(digits)}%`;
}

/** 水下回撤图里的提示：和坐标轴一样带负号，四舍五入为 0 时不写“-0.00%”。 */
function fmtUnderwater(value: number | undefined): string {
  const text = fmtUnsignedPercent(value);
  return text === "-0.00%" ? "0.00%" : text;
}

/**
 * 格式化回撤指标（后端 metrics.current_drawdown / max_drawdown 为非负比例，如 "0.15" 表示回撤 15%）：
 * 无论入参是正数还是负数，均按展示精度四舍五入后以不带符号的百分比展示（四舍五入为 0 显示 "0.00%"，避免 "-0.00%"）。
 */
export function fmtDrawdown(value: string | number | undefined | null, digits = 2): string {
  const n = parseOptionalNumber(value);
  if (n === null) return "—";
  const pct = Number((Math.abs(n) * 100).toFixed(digits));
  if (pct === 0) return `${(0).toFixed(digits)}%`;
  return `${pct.toFixed(digits)}%`;
}

/** 回撤警示样式：按展示精度存在非零回撤时返回 tx-neg，避免极小残差标红为 "-0.00%"。 */
export function drawdownClass(value: string | number | undefined | null, digits = 2): "tx-neg" | "" {
  const n = parseOptionalNumber(value);
  if (n === null) return "";
  return Number((Math.abs(n) * 100).toFixed(digits)) > 0 ? "tx-neg" : "";
}

export function perfRangeBounds(range: PerfRange, nowMs = Date.now()): { start_time?: string; end_time?: string } {
  const item = PERF_RANGE_OPTIONS.find(option => option.key === range);
  if (!item || item.days === null) return {};
  return {
    start_time: String(nowMs - item.days * 86_400_000),
    end_time: String(nowMs)
  };
}

export interface PerfCurveDatum {
  time: number;
  value: number;
  nav: number;
  equity: number;
  basisReset: boolean;
  /** 若该曲线桶恰好锚定了现金流或口径重置事件，挂在此处供 dimension tooltip 精确展示（不向远期点扩散）。 */
  eventLabel?: string;
  eventSummary?: string;
}

export interface PerfMarkerDatum {
  time: number;
  value: number;
  kind: "inflow" | "outflow" | "basis_reset";
  kindLabel: string;
  summary: string;
}

/**
 * 将后端净值点转换为指定曲线视图（单位净值 / 累计收益率 / 绝对权益）的有序序列。
 * fromInception 为真表示曲线从组合成立起（时间范围选“全部”）：累计收益率以净值 1 为基准，终点与“成立以来”一致；
 * 首个有效点是口径重置时没有可信的初始净值，仍以该点为基准。其余范围以窗口内第一个点为基准。
 */
export function buildCurveSeries(
  curve: readonly PortfolioNavPoint[] | undefined,
  view: Exclude<PerfView, "drawdown">,
  fromInception = false
): PerfCurveDatum[] {
  if (!curve?.length) return [];
  const sorted = [...curve]
    .map(point => ({
      time: Number(point.bucket_time),
      nav: Number(point.nav),
      equity: Number(point.equity),
      basisReset: Boolean(point.basis_reset)
    }))
    .filter(item => Number.isFinite(item.time) && Number.isFinite(item.nav) && Number.isFinite(item.equity))
    .sort((a, b) => a.time - b.time);

  if (!sorted.length) return [];
  const first = sorted.find(item => item.nav > 0);
  const baseNav = fromInception && first && !first.basisReset ? 1 : (first?.nav ?? 1);
  return sorted.map(item => ({
    time: item.time,
    nav: item.nav,
    equity: item.equity,
    basisReset: item.basisReset,
    value: view === "nav" ? item.nav : view === "return" ? item.nav / baseNav - 1 : item.equity
  }));
}

export interface DrawdownDatum {
  time: number;
  drawdown: number;
}

export function buildDrawdownSeries(points: readonly PortfolioDrawdownPoint[] | undefined): DrawdownDatum[] {
  if (!points?.length) return [];
  return [...points]
    .map(point => ({ time: Number(point.time), drawdown: Number(point.drawdown) }))
    .filter(item => Number.isFinite(item.time) && Number.isFinite(item.drawdown))
    .sort((a, b) => a.time - b.time);
}

/**
 * 与后端 nav.go（t_i + 60_000 > t_cf）及设计文档 2.3 节严格一致的分钟桶对齐：
 * 找到第一个满足 bucket_time + 60_000 > targetTime 的曲线点（即包含该分钟的桶）；若都早于 targetTime 则落到尾点。
 */
function findAnchorPoint(series: readonly PerfCurveDatum[], targetTime: number): PerfCurveDatum {
  let low = 0;
  let high = series.length - 1;
  let candidate = series.length - 1;
  while (low <= high) {
    const mid = (low + high) >> 1;
    if (series[mid].time + MINUTE_BUCKET_MS > targetTime) {
      candidate = mid;
      high = mid - 1;
    } else {
      low = mid + 1;
    }
  }
  return series[candidate];
}

/** 生成叠加在绩效曲线上的现金流与口径重置散点。 */
export function buildCurveMarkers(
  series: readonly PerfCurveDatum[],
  cashflows: readonly Cashflow[] | undefined,
  settlementAsset = ""
): PerfMarkerDatum[] {
  if (!series.length) return [];
  const markers: PerfMarkerDatum[] = [];

  for (const point of series) {
    if (point.basisReset) {
      markers.push({
        time: point.time,
        value: point.value,
        kind: "basis_reset",
        kindLabel: "口径重置",
        summary: "份额归零后权益仍为正，净值自该点重新起算"
      });
    }
  }

  const grouped = new Map<number, { anchor: PerfCurveDatum; netValue: number; items: string[] }>();
  for (const cf of cashflows || []) {
    if (cf.status !== "CONFIRMED") continue;
    const occurredAt = Number(cf.occurred_at);
    const val = Number(cf.value);
    if (!Number.isFinite(occurredAt) || !Number.isFinite(val)) continue;
    const anchor = findAnchorPoint(series, occurredAt);
    const src = cashflowSourceLabels[cf.cashflow_source] || cf.cashflow_source;
    const unit = settlementAsset ? ` ${settlementAsset}` : "";
    const notePart = cf.note ? `（${cf.note}）` : "";
    const line = `${src} ${fmtSigned(val)}${unit}${notePart}`;
    const existing = grouped.get(anchor.time);
    if (existing) {
      existing.netValue += val;
      existing.items.push(line);
    } else {
      grouped.set(anchor.time, { anchor, netValue: val, items: [line] });
    }
  }

  for (const entry of grouped.values()) {
    const isInflow = entry.netValue >= 0;
    markers.push({
      time: entry.anchor.time,
      value: entry.anchor.value,
      kind: isInflow ? "inflow" : "outflow",
      kindLabel: isInflow ? "资金流入" : "资金流出",
      summary: entry.items.join("；")
    });
  }

  return markers.sort((a, b) => a.time - b.time);
}

function axisDomain(times: readonly number[]): { min: number; max: number } {
  const first = times[0] ?? Date.now();
  const last = times[times.length - 1] ?? first;
  if (first === last) return { min: first - MINUTE_BUCKET_MS, max: last + MINUTE_BUCKET_MS };
  return { min: first, max: last };
}

function formatAxisNumber(text: string | string[], formatter: (value: number) => string): string {
  const raw = Array.isArray(text) ? text[0] : text;
  const n = Number(raw);
  return Number.isFinite(n) ? formatter(n) : "";
}

function formatAxisTick(msText: string | string[], zone: string, spanMs: number): string {
  return formatAxisNumber(msText, ms =>
    spanMs >= 14 * 86_400_000 ? msToWallClock(ms, zone, "date").slice(5) : msToWallClock(ms, zone, "minute").slice(5)
  );
}

const MARKER_COLORS: Record<PerfMarkerDatum["kind"], string> = {
  inflow: "#00b42a",
  outflow: "#f53f3f",
  basis_reset: "#ff7d00"
};

const MARKER_SHAPES: Record<PerfMarkerDatum["kind"], string> = {
  inflow: "triangle",
  outflow: "triangleDown",
  basis_reset: "diamond"
};

/** 构造单组合/单标签 4 视图绩效曲线 VChart 配置。 */
export function buildPerfChartSpec(
  perf: GetPortfolioPerformanceRsp,
  view: PerfView,
  zone: string,
  settlementAsset = "",
  fromInception = false
): Record<string, unknown> | null {
  const unit = settlementAsset || perf.settlement_asset || "";
  if (view === "drawdown") {
    const dd = buildDrawdownSeries(perf.underwater);
    if (!dd.length) return null;
    const { min, max } = axisDomain(dd.map(item => item.time));
    const span = max - min;
    const threshold = parseOptionalNumber(perf.drawdown_warning_threshold);
    const minDD = Math.min(...dd.map(item => item.drawdown));
    const showThresholdLine = Boolean(threshold && threshold > 0 && Math.abs(minDD) >= threshold * 0.5);
    const markLine = showThresholdLine
      ? [
          {
            y: -threshold!,
            clip: true,
            line: { style: { stroke: "#ff7d00", lineDash: [4, 3], lineWidth: 1.5 } },
            label: {
              visible: true,
              confine: true,
              text: `提醒阈值 -${(threshold! * 100).toFixed(1)}%`,
              position: "insideEndTop",
              style: { fill: "#ff7d00", fontSize: 11 }
            }
          }
        ]
      : undefined;

    const title = { value: (datum?: { time?: number }) => formatInstant(datum?.time, zone) };
    const content = [{ key: "水下回撤", value: (datum?: { drawdown?: number }) => fmtUnderwater(datum?.drawdown) }];
    return {
      type: "area",
      animation: false,
      data: [{ id: "drawdown", values: dd }],
      xField: "time",
      yField: "drawdown",
      area: { style: { fill: marketColors().down, fillOpacity: 0.2 } },
      line: { style: { lineWidth: 1.8, stroke: marketColors().down } },
      point: { visible: dd.length === 1 },
      markLine,
      axes: [
        {
          orient: "bottom",
          type: "linear",
          zero: false,
          nice: false,
          min,
          max,
          title: { visible: true, text: `时间（${zoneSuffix(min, zone)}）` },
          label: { formatMethod: (text: string | string[]) => formatAxisTick(text, zone, span) }
        },
        {
          orient: "left",
          type: "linear",
          max: 0,
          ...(showThresholdLine ? { softMin: -threshold! } : {}),
          label: { formatMethod: (text: string | string[]) => formatAxisNumber(text, n => `${(n * 100).toFixed(1)}%`) }
        }
      ],
      tooltip: { mark: { title, content }, dimension: { title, content } }
    };
  }

  const rawSeries = buildCurveSeries(perf.curve, view, fromInception);
  if (!rawSeries.length) return null;
  const markers = buildCurveMarkers(rawSeries, perf.cashflows, unit);

  // 将同桶锚定的事件摘要附到对应曲线点，避免散点系列参与 dimension tooltip 最近邻搜索导致远期现金流串扰。
  const eventsByTime = new Map<number, PerfMarkerDatum[]>();
  for (const m of markers) {
    const list = eventsByTime.get(m.time);
    if (list) list.push(m);
    else eventsByTime.set(m.time, [m]);
  }
  const series = rawSeries.map(point => {
    const list = eventsByTime.get(point.time);
    if (!list?.length) return point;
    return {
      ...point,
      eventLabel: list.map(item => item.kindLabel).join(" / "),
      eventSummary: list.map(item => item.summary).join("；")
    };
  });

  const { min, max } = axisDomain(series.map(item => item.time));
  const span = max - min;

  const valueLabel =
    view === "nav"
      ? perf.btc_denominated
        ? "BTC 本位净值"
        : "单位净值"
      : view === "return"
        ? perf.btc_denominated
          ? "BTC 本位累计收益"
          : "累计收益率"
        : `绝对权益${unit ? `（${unit}）` : ""}`;

  const formatYValue = (v?: number) => {
    if (v === undefined || !Number.isFinite(v)) return "—";
    if (view === "nav") return v.toFixed(4);
    if (view === "return") return fmtPercent(v);
    return `${fmtMoney(v)}${unit ? ` ${unit}` : ""}`;
  };

  const yAxisLabel =
    view === "return"
      ? { formatMethod: (text: string | string[]) => formatAxisNumber(text, n => `${(n * 100).toFixed(1)}%`) }
      : view === "nav"
        ? { formatMethod: (text: string | string[]) => formatAxisNumber(text, n => n.toFixed(3)) }
        : undefined;

  const title = { value: (datum?: { time?: number }) => formatInstant(datum?.time, zone) };
  const lineTooltipContent = [
    { key: valueLabel, value: (datum?: PerfCurveDatum) => formatYValue(datum?.value) },
    {
      visible: (datum?: PerfCurveDatum) => Boolean(datum?.eventSummary),
      key: (datum?: PerfCurveDatum) => datum?.eventLabel || "现金流",
      value: (datum?: PerfCurveDatum) => datum?.eventSummary || ""
    }
  ];
  const markerTooltipContent = [
    { key: (datum?: PerfMarkerDatum) => datum?.kindLabel || "事件", value: (datum?: PerfMarkerDatum) => datum?.summary || "" },
    { key: valueLabel, value: (datum?: PerfMarkerDatum) => formatYValue(datum?.value) }
  ];

  const chartSeries: Record<string, unknown>[] = [
    {
      id: "perf-line",
      type: "line",
      dataId: "curve",
      xField: "time",
      yField: "value",
      line: { style: { lineWidth: 2, stroke: "#165dff" } },
      point: { visible: series.length === 1, style: { fill: "#165dff", size: 6 } },
      tooltip: {
        mark: { title, content: lineTooltipContent },
        dimension: { title, content: lineTooltipContent }
      }
    }
  ];

  const data: Record<string, unknown>[] = [{ id: "curve", values: series }];
  if (markers.length > 0) {
    data.push({ id: "markers", values: markers });
    chartSeries.push({
      id: "perf-markers",
      type: "scatter",
      dataId: "markers",
      xField: "time",
      yField: "value",
      point: {
        style: {
          size: 9,
          fill: (datum: PerfMarkerDatum) => MARKER_COLORS[datum.kind] || "#165dff",
          symbolType: (datum: PerfMarkerDatum) => MARKER_SHAPES[datum.kind] || "circle",
          stroke: "#ffffff",
          lineWidth: 1.5
        }
      },
      // 禁止稀疏散点参与连续 X 轴的 dimension 最近邻抓取，避免悬停在任意位置都误报远期现金流。
      tooltip: {
        dimension: { visible: false },
        mark: { title, content: markerTooltipContent }
      }
    });
  }

  return {
    type: "common",
    animation: false,
    data,
    series: chartSeries,
    axes: [
      {
        orient: "bottom",
        type: "linear",
        zero: false,
        nice: false,
        min,
        max,
        title: { visible: true, text: `时间（${zoneSuffix(min, zone)}）` },
        label: { formatMethod: (text: string | string[]) => formatAxisTick(text, zone, span) }
      },
      {
        orient: "left",
        type: "linear",
        zero: false,
        label: yAxisLabel
      }
    ],
    tooltip: {
      mark: { title },
      dimension: { title }
    }
  };
}

export interface ComparisonSeriesInput {
  id: string;
  label: string;
  color?: string;
  perf: GetPortfolioPerformanceRsp;
}

interface CompareRowDatum {
  time: number;
  value: number;
  seriesId: string;
  seriesLabel: string;
  single: boolean;
}

/** 构造多标签/多组合对比曲线的 VChart 配置（按唯一 ID 分组、保留标签配色、单点系列显示点标记）。 */
export function buildComparisonChartSpec(
  items: readonly ComparisonSeriesInput[],
  view: CompareView,
  zone: string,
  fromInception = false
): Record<string, unknown> | null {
  const rows: CompareRowDatum[] = [];
  const domainIds: string[] = [];
  const rangeColors: string[] = [];
  const labelById = new Map<string, string>();
  // 标签自选的颜色可能彼此相同，也可能和组合按序号取的色板色相同：已被占用时顺延取色板里下一个没用过的。
  const usedColors = new Set<string>();
  const pickColor = (preferred: string | undefined, idx: number): string => {
    const wanted = (preferred || COMPARE_PALETTE[idx % COMPARE_PALETTE.length]).toLowerCase();
    if (!usedColors.has(wanted)) {
      usedColors.add(wanted);
      return wanted;
    }
    const free = COMPARE_PALETTE.find(color => !usedColors.has(color));
    const picked = free ?? wanted;
    usedColors.add(picked);
    return picked;
  };

  items.forEach((item, idx) => {
    const points =
      view === "drawdown"
        ? buildDrawdownSeries(item.perf.underwater).map(p => ({ time: p.time, value: p.drawdown }))
        : buildCurveSeries(item.perf.curve, view, fromInception).map(p => ({ time: p.time, value: p.value }));
    if (!points.length) return;
    domainIds.push(item.id);
    rangeColors.push(pickColor(item.color, idx));
    labelById.set(item.id, item.label);
    const single = points.length === 1;
    for (const point of points) {
      rows.push({
        time: point.time,
        value: point.value,
        seriesId: item.id,
        seriesLabel: item.label,
        single
      });
    }
  });

  if (!rows.length) return null;
  rows.sort((a, b) => a.time - b.time);
  const { min, max } = axisDomain(rows.map(item => item.time));
  const span = max - min;

  const formatValue = (v?: number) => {
    if (v === undefined || !Number.isFinite(v)) return "—";
    if (view === "nav") return v.toFixed(4);
    if (view === "drawdown") return fmtUnderwater(v);
    return fmtPercent(v);
  };

  const title = { value: (datum?: { time?: number }) => formatInstant(datum?.time, zone) };
  const content = [
    {
      key: (datum?: CompareRowDatum) => datum?.seriesLabel || (datum?.seriesId ? labelById.get(datum.seriesId) : "") || "净值",
      value: (datum?: CompareRowDatum) => formatValue(datum?.value)
    }
  ];

  const hasSingleSeries = rows.some(row => row.single);

  return {
    type: "line",
    animation: false,
    data: [{ id: "comparison", values: rows }],
    xField: "time",
    yField: "value",
    seriesField: "seriesId",
    color: {
      type: "ordinal",
      domain: domainIds,
      range: rangeColors
    },
    line: { style: { lineWidth: 2 } },
    point: hasSingleSeries
      ? {
          visible: true,
          style: {
            visible: (datum: CompareRowDatum) => datum.single,
            size: 6
          }
        }
      : { visible: false },
    legends: {
      visible: true,
      orient: "top",
      item: {
        label: {
          formatMethod: (id: string) => labelById.get(id) || id
        }
      }
    },
    axes: [
      {
        orient: "bottom",
        type: "linear",
        zero: false,
        nice: false,
        min,
        max,
        title: { visible: true, text: `时间（${zoneSuffix(min, zone)}）` },
        label: { formatMethod: (text: string | string[]) => formatAxisTick(text, zone, span) }
      },
      {
        orient: "left",
        type: "linear",
        zero: false,
        ...(view === "drawdown" ? { max: 0 } : {}),
        label:
          view === "nav"
            ? { formatMethod: (text: string | string[]) => formatAxisNumber(text, n => n.toFixed(3)) }
            : { formatMethod: (text: string | string[]) => formatAxisNumber(text, n => `${(n * 100).toFixed(1)}%`) }
      }
    ],
    tooltip: { mark: { title, content }, dimension: { title, content } }
  };
}

/** 从多周期收益列表中提取某个周期的收益率，用于对比表快速取数。 */
export function periodReturnOf(
  list: readonly PortfolioPeriodReturn[] | undefined,
  period: string
): PortfolioPeriodReturn | undefined {
  return (list || []).find(item => item.period === period);
}
