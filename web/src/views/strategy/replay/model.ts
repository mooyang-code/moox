import { parseDocument } from "yaml";
import type { Replay, ReplayBar } from "@/api/strategy/types";
import { positionLabel, tasksText } from "@/views/strategy/market-mode";
import { parsePoolSummary, type PoolPeriod } from "@/views/strategy/pool-model";
import { formatInstant, msToWallClock, toInstantMs } from "@/utils/time-zone";

const RETURN_FLAT_EPS = 1e-12;

export interface ReplayPeriodBreakdown {
  period: string;
  start_bar_end: string;
  end_bar_end: string;
  bars: number;
  ok_bars: number;
  total_return: number;
  annualized_return: number | null;
  max_drawdown: number;
  daily_sharpe_ratio: number | null;
  average_turnover: number;
  total_traded: number;
  gross_margin_bps: number | null;
  net_margin_bps: number | null;
}

export interface ReplayLegMetrics {
  price_pnl: number;
  fee: number;
  slippage: number;
  funding: number;
  net_pnl: number;
  average_exposure: number;
}

export interface ReplayLegAttribution {
  long: ReplayLegMetrics;
  short: ReplayLegMetrics;
}

export interface ReplayMetrics {
  bars: number;
  ok_bars: number;
  skipped_bars: number;
  skip_reasons: Record<string, number>;
  initial_equity: number;
  final_equity: number;
  total_return: number;
  /** 区间不足一周或结果溢出时后端省略年化，这里为 null。 */
  annualized_return: number | null;
  max_drawdown: number;
  annualized_volatility: number | null;
  daily_annualized_volatility: number | null;
  sharpe_ratio: number | null;
  daily_sharpe_ratio: number | null;
  sortino_ratio: number | null;
  calmar_ratio: number | null;
  /** 按平均总敞口换算至 BRAIN 等价口径的参考 Fitness（仅作参考，不作硬准入）。 */
  fitness: number | null;
  max_drawdown_peak_at: string;
  max_drawdown_trough_at: string;
  max_drawdown_recovered_at: string;
  max_drawdown_bars: number;
  max_drawdown_recovery_bars: number | null;
  positive_bars: number;
  negative_bars: number;
  flat_bars: number;
  bar_win_rate: number | null;
  bar_payoff_ratio: number | null;
  average_turnover: number;
  average_holdings: number;
  /** 累计总成交额（买卖名义金额绝对值之和）；旧版回放未记录时为 null。 */
  total_traded: number | null;
  total_fee: number;
  /** 累计滑点成本；新版回放未计滑点时为 0，旧版回放未记录时为 null。 */
  total_slippage: number | null;
  /** 资金费净收入（收入为正）；没计资金费时为 0。 */
  total_funding: number;
  /** 单位总成交额的毛盈亏（bps）；零成交时为 null。 */
  gross_margin_bps: number | null;
  /** 单位总成交额的净盈亏（bps）；零成交时为 null。 */
  net_margin_bps: number | null;
  /** 按自然年拆解的稳定性指标表。 */
  yearly: ReplayPeriodBreakdown[];
  /** 按自然季拆解的稳定性指标表。 */
  quarterly: ReplayPeriodBreakdown[];
  /** 累计收益最低的自然年摘要。 */
  worst_year: ReplayPeriodBreakdown | null;
  /** 回放跨度超过 2 年时的近 2 年表现摘要。 */
  recent_two_years: ReplayPeriodBreakdown | null;
  /** 多空分腿盈亏归因与平均敞口。 */
  leg_attribution: ReplayLegAttribution | null;
  /** 事后 Beta（加密对 BTC-USDT，股票对全池复权等权；不足 30 日或爆仓省略）。 */
  ex_post_beta: number | null;
  ex_post_beta_benchmark: string;
  ex_post_beta_samples: number;
  /** 低分位资金容量（p10，按单标的 1% 成交额估算；缺成交额列或无调仓时省略）。 */
  capacity_p10: number | null;
  capacity_samples: number;
  unfilled_bars: number;
  liquidations: number;
  factors: Record<string, string>;
  limitations: string[];
  first_bar_end: string;
  last_bar_end: string;
  /** 权益首次不超过 0（模拟爆仓）的那一期的 bar_end；没有爆仓为空串。此后各期空仓。 */
  bankrupt_at: string;
  /** 执行回放时内嵌交易日历清单的 data_version（加密货币 7×24 日历为空串）。 */
  calendar_version: string;
  /** 执行回放的 strategy 程序版本号。 */
  program_version: string;
}

export interface ReplayEvidenceVersions {
  calendarVersion: string;
  programVersion: string;
}

/** 提取回放指标 JSON 中的日历数据版本与程序版本；即便是提前失败（bars=0）的回放也能读取。 */
export function parseReplayVersions(raw?: string): ReplayEvidenceVersions {
  const value = parseObject(raw);
  return {
    calendarVersion: typeof value.calendar_version === "string" ? value.calendar_version.trim() : "",
    programVersion: typeof value.program_version === "string" ? value.program_version.trim() : ""
  };
}

const CALENDAR_LABELS: Record<string, string> = {
  crypto_24x7: "加密货币 7×24（crypto_24x7）",
  cn_stock: "A 股（cn_stock）",
  hk_stock: "港股（hk_stock）",
  us_stock: "美股（us_stock）"
};

/** 展示回放所用的交易日历与清单版本。 */
export function replayCalendarLabel(calendar?: string, calendarVersion?: string): string {
  const id = (calendar ?? "").trim();
  const base = CALENDAR_LABELS[id] || id || "未记录";
  const ver = (calendarVersion ?? "").trim();
  return ver ? `${base} · 数据版本 ${ver}` : base;
}

function optionalFiniteNumber(value: unknown): number | null {
  if (value === undefined || value === null || value === "") return null;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function parsePeriodBreakdown(raw: unknown): ReplayPeriodBreakdown | null {
  if (!raw || typeof raw !== "object") return null;
  const v = raw as Record<string, unknown>;
  const period = typeof v.period === "string" ? v.period : "";
  if (!period) return null;
  return {
    period,
    start_bar_end: typeof v.start_bar_end === "string" ? v.start_bar_end : "",
    end_bar_end: typeof v.end_bar_end === "string" ? v.end_bar_end : "",
    bars: Number(v.bars ?? 0),
    ok_bars: Number(v.ok_bars ?? 0),
    total_return: Number(v.total_return ?? 0),
    annualized_return: optionalFiniteNumber(v.annualized_return),
    max_drawdown: Number(v.max_drawdown ?? 0),
    daily_sharpe_ratio: optionalFiniteNumber(v.daily_sharpe_ratio),
    average_turnover: Number(v.average_turnover ?? 0),
    total_traded: Number(v.total_traded ?? 0),
    gross_margin_bps: optionalFiniteNumber(v.gross_margin_bps),
    net_margin_bps: optionalFiniteNumber(v.net_margin_bps)
  };
}

function parsePeriodBreakdownList(raw: unknown): ReplayPeriodBreakdown[] {
  if (!Array.isArray(raw)) return [];
  const out: ReplayPeriodBreakdown[] = [];
  for (const item of raw) {
    const parsed = parsePeriodBreakdown(item);
    if (parsed) out.push(parsed);
  }
  return out;
}

function parseLegMetrics(raw: unknown): ReplayLegMetrics {
  const v = raw && typeof raw === "object" ? (raw as Record<string, unknown>) : {};
  return {
    price_pnl: Number(v.price_pnl ?? 0),
    fee: Number(v.fee ?? 0),
    slippage: Number(v.slippage ?? 0),
    funding: Number(v.funding ?? 0),
    net_pnl: Number(v.net_pnl ?? 0),
    average_exposure: Number(v.average_exposure ?? 0)
  };
}

function parseLegAttribution(raw: unknown): ReplayLegAttribution | null {
  if (!raw || typeof raw !== "object") return null;
  const v = raw as Record<string, unknown>;
  if (!v.long && !v.short) return null;
  return {
    long: parseLegMetrics(v.long),
    short: parseLegMetrics(v.short)
  };
}

/** 按回放日历返回低分位资金容量的计价币单位。 */
export function capacityUnitLabel(calendar?: string): string {
  switch ((calendar ?? "").trim()) {
    case "cn_stock":
      return "元";
    case "hk_stock":
      return "港元";
    case "us_stock":
      return "美元";
    default:
      return "USDT";
  }
}

/** 把落入指定小数位舍入阈值以内的极小浮点值归一为 0，避免出现 -0.00% 或 +0.00%。 */
export function normalizeZero(value: number, digits: number): number {
  return Math.abs(value) < 0.5 * 10 ** -digits ? 0 : value;
}

/** 格式化低分位资金容量（按万/亿缩略展示并附带计价币单位；英文单位与“万/亿”之间保留空格）。 */
export function formatCapacity(value: number | null, calendar?: string): string {
  if (value === null || !Number.isFinite(value)) return "-";
  const unit = capacityUnitLabel(calendar);
  const scaleSep = /^[A-Za-z]/.test(unit) ? " " : "";
  const abs = Math.abs(value);
  if (abs >= 1e8) return `${(value / 1e8).toFixed(2)} 亿${scaleSep}${unit}`;
  if (abs >= 1e4) return `${(value / 1e4).toFixed(2)} 万${scaleSep}${unit}`;
  return `${normalizeZero(value, 2).toFixed(2)} ${unit}`;
}

/** 计算默认的 IS/OOS 切分时刻（按 bar 序列位置取 ratio 处，确保两段至少各有 1 根 K 线）。 */
export function defaultSplitTimeMs(bars: ReplayBar[], ratio = 0.7): number | null {
  if (bars.length < 2) return null;
  const idx = Math.max(0, Math.min(bars.length - 2, Math.floor((bars.length - 1) * ratio)));
  return toInstantMs(bars[idx].bar_end_time);
}

/** 解析回放指标；任务未完成或指标缺失时返回 null。 */
export function parseMetrics(raw?: string): ReplayMetrics | null {
  if (!raw) return null;
  try {
    const value = JSON.parse(raw);
    if (!value || typeof value !== "object" || !Number(value.bars)) return null;
    // 新版后端始终输出 total_traded（无 omitempty），据此区分“新回放滑点为 0 被省略”与“旧版回放未记录”。
    const totalTraded = optionalFiniteNumber(value.total_traded);
    const totalSlippage =
      value.total_slippage !== undefined && value.total_slippage !== null
        ? optionalFiniteNumber(value.total_slippage)
        : totalTraded !== null
          ? 0
          : null;
    return {
      bars: Number(value.bars ?? 0),
      ok_bars: Number(value.ok_bars ?? 0),
      skipped_bars: Number(value.skipped_bars ?? 0),
      skip_reasons: value.skip_reasons ?? {},
      initial_equity: Number(value.initial_equity ?? 1),
      final_equity: Number(value.final_equity ?? 1),
      total_return: Number(value.total_return ?? 0),
      annualized_return: optionalFiniteNumber(value.annualized_return),
      max_drawdown: Number(value.max_drawdown ?? 0),
      annualized_volatility: optionalFiniteNumber(value.annualized_volatility),
      daily_annualized_volatility: optionalFiniteNumber(value.daily_annualized_volatility),
      sharpe_ratio: optionalFiniteNumber(value.sharpe_ratio),
      daily_sharpe_ratio: optionalFiniteNumber(value.daily_sharpe_ratio),
      sortino_ratio: optionalFiniteNumber(value.sortino_ratio),
      calmar_ratio: optionalFiniteNumber(value.calmar_ratio),
      fitness: optionalFiniteNumber(value.fitness),
      max_drawdown_peak_at: typeof value.max_drawdown_peak_at === "string" ? value.max_drawdown_peak_at : "",
      max_drawdown_trough_at: typeof value.max_drawdown_trough_at === "string" ? value.max_drawdown_trough_at : "",
      max_drawdown_recovered_at: typeof value.max_drawdown_recovered_at === "string" ? value.max_drawdown_recovered_at : "",
      max_drawdown_bars: Number(value.max_drawdown_bars ?? 0),
      max_drawdown_recovery_bars: optionalFiniteNumber(value.max_drawdown_recovery_bars),
      positive_bars: Number(value.positive_bars ?? 0),
      negative_bars: Number(value.negative_bars ?? 0),
      flat_bars: Number(value.flat_bars ?? 0),
      bar_win_rate: optionalFiniteNumber(value.bar_win_rate),
      bar_payoff_ratio: optionalFiniteNumber(value.bar_payoff_ratio),
      average_turnover: Number(value.average_turnover ?? 0),
      average_holdings: Number(value.average_holdings ?? 0),
      total_traded: totalTraded,
      total_fee: Number(value.total_fee ?? 0),
      total_slippage: totalSlippage,
      total_funding: Number(value.total_funding ?? 0),
      gross_margin_bps: optionalFiniteNumber(value.gross_margin_bps),
      net_margin_bps: optionalFiniteNumber(value.net_margin_bps),
      yearly: parsePeriodBreakdownList(value.yearly),
      quarterly: parsePeriodBreakdownList(value.quarterly),
      worst_year: parsePeriodBreakdown(value.worst_year),
      recent_two_years: parsePeriodBreakdown(value.recent_two_years),
      leg_attribution: parseLegAttribution(value.leg_attribution),
      ex_post_beta: optionalFiniteNumber(value.ex_post_beta),
      ex_post_beta_benchmark: typeof value.ex_post_beta_benchmark === "string" ? value.ex_post_beta_benchmark : "",
      ex_post_beta_samples: Number(value.ex_post_beta_samples ?? 0),
      capacity_p10: optionalFiniteNumber(value.capacity_p10),
      capacity_samples: Number(value.capacity_samples ?? 0),
      unfilled_bars: Number(value.unfilled_bars ?? 0),
      liquidations: Number(value.liquidations ?? 0),
      factors: value.factors ?? {},
      limitations: Array.isArray(value.limitations) ? value.limitations : [],
      first_bar_end: value.first_bar_end ?? "",
      last_bar_end: value.last_bar_end ?? "",
      bankrupt_at: value.bankrupt_at ?? "",
      calendar_version: typeof value.calendar_version === "string" ? value.calendar_version : "",
      program_version: typeof value.program_version === "string" ? value.program_version : ""
    };
  } catch {
    return null;
  }
}

/** 最大回撤副行文案：展示峰值→谷底与恢复状态。 */
export function drawdownSubtext(
  metrics: Pick<ReplayMetrics, "max_drawdown" | "max_drawdown_bars" | "max_drawdown_recovery_bars">
): string {
  if (metrics.max_drawdown <= 0 || metrics.max_drawdown_bars <= 0) return "";
  if (metrics.max_drawdown_recovery_bars !== null) {
    return `峰值→谷底 ${metrics.max_drawdown_bars} 期，恢复 ${metrics.max_drawdown_recovery_bars} 期`;
  }
  return `峰值→谷底 ${metrics.max_drawdown_bars} 期，尚未恢复`;
}

/** 最大回撤时间区间悬停提示。 */
export function drawdownTooltip(
  metrics: Pick<ReplayMetrics, "max_drawdown_peak_at" | "max_drawdown_trough_at" | "max_drawdown_recovered_at">,
  zone: string
): string {
  const parts: string[] = [];
  if (metrics.max_drawdown_peak_at) parts.push(`峰值 ${formatInstant(metrics.max_drawdown_peak_at, zone)}`);
  else if (metrics.max_drawdown_trough_at) parts.push("峰值 初始权益");
  if (metrics.max_drawdown_trough_at) parts.push(`谷底 ${formatInstant(metrics.max_drawdown_trough_at, zone)}`);
  if (metrics.max_drawdown_recovered_at) parts.push(`恢复 ${formatInstant(metrics.max_drawdown_recovered_at, zone)}`);
  return parts.join(" · ");
}

export function equitySeries(bars: ReplayBar[]): { time: number; value: number }[] {
  return bars
    .map(bar => ({ time: toInstantMs(bar.bar_end_time) ?? NaN, value: bar.equity }))
    .filter(point => Number.isFinite(point.time) && Number.isFinite(point.value));
}

export interface ExposurePoint {
  time: number;
  series: string;
  ratio: number;
}

function finiteOrZero(value: unknown): number {
  const parsed = Number(value ?? 0);
  return Number.isFinite(parsed) ? parsed : 0;
}

/** 构造权益与仓位/敞口率序列：现货/股票输出仓位利用率，含永续输出总敞口率与净敞口率。 */
export function equityExposureSeries(
  bars: ReplayBar[],
  usesSwap: boolean
): { equity: { time: number; value: number }[]; exposure: ExposurePoint[] } {
  const equity: { time: number; value: number }[] = [];
  const exposure: ExposurePoint[] = [];
  for (const bar of bars) {
    const time = toInstantMs(bar.bar_end_time);
    if (time === null || !Number.isFinite(bar.equity)) continue;
    equity.push({ time, value: bar.equity });
    const spot = finiteOrZero(bar.spot_value);
    const swapNet = finiteOrZero(bar.swap_value);
    const swapGross = finiteOrZero(bar.swap_gross_value);
    if (usesSwap) {
      const grossRatio = bar.equity > 0 ? (spot + swapGross) / bar.equity : 0;
      const netRatio = bar.equity > 0 ? (spot + swapNet) / bar.equity : 0;
      exposure.push({ time, series: "总敞口率", ratio: grossRatio });
      exposure.push({ time, series: "净敞口率", ratio: netRatio });
    } else {
      const utilRatio = bar.equity > 0 ? spot / bar.equity : 0;
      exposure.push({ time, series: "仓位利用率", ratio: utilRatio });
    }
  }
  return { equity, exposure };
}

export interface DrawdownPoint {
  time: number;
  /** 水下回撤比例（<= 0，例如 -0.15 表示回撤 15%）。 */
  drawdown: number;
  equity: number;
  peak: number;
}

/** 按期末权益逐期推导水下回撤序列，峰值初始取 initialEquity（缺省取首根权益）。 */
export function drawdownSeries(bars: ReplayBar[], initialEquity?: number): DrawdownPoint[] {
  const points: DrawdownPoint[] = [];
  let runningPeak = typeof initialEquity === "number" && Number.isFinite(initialEquity) && initialEquity > 0 ? initialEquity : 0;
  for (const bar of bars) {
    const time = toInstantMs(bar.bar_end_time);
    if (time === null || !Number.isFinite(bar.equity)) continue;
    if (runningPeak <= 0 && bar.equity > 0) runningPeak = bar.equity;
    if (bar.equity > runningPeak) runningPeak = bar.equity;
    const drawdown = runningPeak > 0 ? Math.min(0, (bar.equity - runningPeak) / runningPeak) : 0;
    points.push({ time, drawdown, equity: bar.equity, peak: runningPeak });
  }
  return points;
}

export interface ReturnBin {
  index: number;
  start: number;
  end: number;
  mid: number;
  count: number;
  positive: boolean;
}

export interface ReturnDistribution {
  totalBars: number;
  usedBars: number;
  positive: number;
  negative: number;
  flat: number;
  mean: number | null;
  stdDev: number | null;
  skewness: number | null;
  excessKurtosis: number | null;
  bins: ReturnBin[];
}

/** 统计单期收益分布（等宽分箱、均值、标准差、偏度与超额峰度），支持过滤零收益/空仓期及按爆仓时刻截断后续空仓零收益期。 */
export function returnDistribution(
  bars: ReplayBar[],
  options: { excludeFlat?: boolean; bankruptAt?: string } = {}
): ReturnDistribution {
  const bankruptMs = options.bankruptAt ? toInstantMs(options.bankruptAt) : null;
  let totalBars = 0;
  let positive = 0;
  let negative = 0;
  let flat = 0;
  const samples: number[] = [];

  let ascending = true;
  let prevMs = Number.NEGATIVE_INFINITY;
  for (const bar of bars) {
    const ms = toInstantMs(bar.bar_end_time) ?? Number.POSITIVE_INFINITY;
    if (ms < prevMs) {
      ascending = false;
      break;
    }
    prevMs = ms;
  }
  const ordered = ascending
    ? bars
    : [...bars].sort((a, b) => {
        const ma = toInstantMs(a.bar_end_time);
        const mb = toInstantMs(b.bar_end_time);
        if (ma === mb) return 0;
        if (ma === null) return 1;
        if (mb === null) return -1;
        return ma - mb;
      });

  let frozen = false;
  for (const bar of ordered) {
    if (frozen) break;
    const barMs = toInstantMs(bar.bar_end_time);
    if (bankruptMs !== null && barMs !== null && barMs > bankruptMs) {
      frozen = true;
      break;
    }
    if (Number.isFinite(bar.bar_return)) {
      totalBars += 1;
      const r = bar.bar_return;
      if (r > RETURN_FLAT_EPS) {
        positive += 1;
        samples.push(r);
      } else if (r < -RETURN_FLAT_EPS) {
        negative += 1;
        samples.push(r);
      } else {
        flat += 1;
        if (!options.excludeFlat) samples.push(r);
      }
    }
    if ((bankruptMs !== null && barMs !== null && barMs >= bankruptMs) || (Number.isFinite(bar.equity) && bar.equity <= 0)) {
      frozen = true;
    }
  }

  const n = samples.length;
  if (n === 0) {
    return {
      totalBars,
      usedBars: 0,
      positive,
      negative,
      flat,
      mean: null,
      stdDev: null,
      skewness: null,
      excessKurtosis: null,
      bins: []
    };
  }

  let sum = 0;
  let minVal = samples[0];
  let maxVal = samples[0];
  for (const r of samples) {
    sum += r;
    if (r < minVal) minVal = r;
    if (r > maxVal) maxVal = r;
  }
  const mean = sum / n;

  let m2 = 0;
  let m3 = 0;
  let m4 = 0;
  for (const r of samples) {
    const d = r - mean;
    const d2 = d * d;
    m2 += d2;
    m3 += d2 * d;
    m4 += d2 * d2;
  }
  const stdDev = n >= 2 ? Math.sqrt(Math.max(0, m2 / (n - 1))) : null;
  const popSigma = Math.sqrt(Math.max(0, m2 / n));
  const skewness = n >= 3 && popSigma > RETURN_FLAT_EPS ? m3 / n / (popSigma * popSigma * popSigma) : null;
  const excessKurtosis = n >= 4 && popSigma > RETURN_FLAT_EPS ? m4 / n / (popSigma * popSigma * popSigma * popSigma) - 3 : null;

  const bins: ReturnBin[] = [];
  if (maxVal - minVal <= RETURN_FLAT_EPS) {
    const half = Math.max(Math.abs(mean) * 0.05, 0.0005);
    bins.push({
      index: 0,
      start: minVal - half,
      end: maxVal + half,
      mid: mean,
      count: n,
      positive: mean >= 0
    });
  } else {
    const binCount = Math.max(12, Math.min(36, Math.round(Math.sqrt(n) * 2)));
    const width = (maxVal - minVal) / binCount;
    const counts = new Array<number>(binCount).fill(0);
    for (const r of samples) {
      const idx = Math.min(binCount - 1, Math.max(0, Math.floor((r - minVal) / width)));
      counts[idx] += 1;
    }
    for (let i = 0; i < binCount; i += 1) {
      const start = minVal + i * width;
      const end = i === binCount - 1 ? maxVal : start + width;
      const mid = (start + end) / 2;
      bins.push({ index: i, start, end, mid, count: counts[i], positive: mid >= 0 });
    }
  }

  return { totalBars, usedBars: n, positive, negative, flat, mean, stdDev, skewness, excessKurtosis, bins };
}

function csvCell(value: unknown, sanitizeFormula = false): string {
  let text = value === undefined || value === null ? "" : String(value);
  if (sanitizeFormula && /^[=+\-@\t\r]/.test(text)) text = `'${text}`;
  if (/[",\r\n]/.test(text)) return `"${text.replace(/"/g, '""')}"`;
  return text;
}

/** 生成 UTF-8 BOM 编码的回放周期摘要 CSV（基于已加载的 brief series）。 */
export function buildReplaySeriesCsv(
  bars: ReplayBar[],
  options: { zone: string; usesSwap: boolean; initialEquity?: number }
): string {
  const headers = options.usesSwap
    ? [
        "K线结束时间",
        "状态",
        "跳过原因",
        "权益",
        "周期收益率(%)",
        "水下回撤(%)",
        "单边换手(%)",
        "手续费",
        "现货市值",
        "永续净名义价值",
        "永续总名义价值",
        "总敞口率(%)",
        "净敞口率(%)",
        "持仓数",
        "冻结数",
        "未达成数",
        "清算数"
      ]
    : [
        "K线结束时间",
        "状态",
        "跳过原因",
        "权益",
        "周期收益率(%)",
        "水下回撤(%)",
        "单边换手(%)",
        "手续费",
        "现货市值",
        "仓位利用率(%)",
        "持仓数",
        "冻结数",
        "未达成数",
        "清算数"
      ];

  let runningPeak =
    typeof options.initialEquity === "number" && Number.isFinite(options.initialEquity) && options.initialEquity > 0
      ? options.initialEquity
      : 0;
  const lines = [headers.map(h => csvCell(h)).join(",")];
  for (const bar of bars) {
    const eq = finiteOrZero(bar.equity);
    if (runningPeak <= 0 && eq > 0) runningPeak = eq;
    if (eq > runningPeak) runningPeak = eq;
    const ddPct = runningPeak > 0 ? Math.min(0, (eq - runningPeak) / runningPeak) * 100 : 0;
    const spot = finiteOrZero(bar.spot_value);
    const swapNet = finiteOrZero(bar.swap_value);
    const swapGross = finiteOrZero(bar.swap_gross_value);
    const timeText = formatInstant(bar.bar_end_time, options.zone);
    const baseLeft = [
      csvCell(timeText),
      csvCell(bar.status, true),
      csvCell(bar.skip_reason, true),
      csvCell(eq.toFixed(8)),
      csvCell((finiteOrZero(bar.bar_return) * 100).toFixed(6)),
      csvCell(ddPct.toFixed(4)),
      csvCell((finiteOrZero(bar.turnover) * 100).toFixed(6)),
      csvCell(finiteOrZero(bar.fee).toFixed(8)),
      csvCell(spot.toFixed(8))
    ];
    const exposureCols = options.usesSwap
      ? [
          csvCell(swapNet.toFixed(8)),
          csvCell(swapGross.toFixed(8)),
          csvCell((eq > 0 ? ((spot + swapGross) / eq) * 100 : 0).toFixed(2)),
          csvCell((eq > 0 ? ((spot + swapNet) / eq) * 100 : 0).toFixed(2))
        ]
      : [csvCell((eq > 0 ? (spot / eq) * 100 : 0).toFixed(2))];
    const baseRight = [csvCell(bar.holdings), csvCell(bar.frozen), csvCell(bar.unfilled), csvCell(bar.liquidated)];
    lines.push([...baseLeft, ...exposureCols, ...baseRight].join(","));
  }
  return `\uFEFF${lines.join("\r\n")}\r\n`;
}

export function replayStatusLabel(status: string): string {
  return (
    ({ queued: "排队中", running: "运行中", succeeded: "已完成", failed: "失败", cancelled: "已取消" } as Record<string, string>)[
      status
    ] ?? status
  );
}

export function replayStatusColor(status: string): string {
  return (
    ({ queued: "gray", running: "arcoblue", succeeded: "green", failed: "red", cancelled: "orange" } as Record<string, string>)[
      status
    ] ?? "gray"
  );
}

/** 最近 days 天的区间（毫秒，终点取当前整点）。 */
export function recentRange(days: number, nowMs = Date.now()): [number, number] {
  const end = Math.floor(nowMs / 3_600_000) * 3_600_000;
  return [end - days * 86_400_000, end];
}

/** 回放对象的说明：定义名称（或 ID），或未保存的 DSL 文本。 */
export function replaySourceLabel(replay: { strategy_id: string }, catalog: { strategy_id: string; name: string }[]): string {
  if (!replay.strategy_id) return "DSL 文本（草稿）";
  const definition = catalog.find(item => item.strategy_id === replay.strategy_id);
  return definition ? `${definition.name}（${replay.strategy_id}）` : replay.strategy_id;
}

/**
 * 回放区间的写法：股票市场（A 股 cn_stock、港股 hk_stock 等，即不是加密货币 24 小时日历）日线的区间两端是空间时区的零点，
 * 按日期写（含起始日、不含结束日）；其余写时刻。回放记录只带日历不带周期，股票日内的区间是真实时刻，不是零点时按时刻写。
 */
export function replayRangeLabel(replay: { calendar?: string; start_time: string; end_time: string }, zone: string): string {
  const start = toInstantMs(replay.start_time);
  const end = toInstantMs(replay.end_time);
  const midnight = (ms: number) => msToWallClock(ms, zone, "clock") === "00:00:00";
  const stockCalendar = Boolean(replay.calendar) && replay.calendar !== "crypto_24x7";
  if (stockCalendar && start !== null && end !== null && midnight(start) && midnight(end)) {
    return `${formatInstant(start, zone, "date")} → ${formatInstant(end, zone, "date")}（不含结束日）`;
  }
  return `${formatInstant(replay.start_time, zone, "minute")} → ${formatInstant(replay.end_time, zone, "minute")}`;
}

/** 把新读到的周期记录合并到已加载的列表：按 bar_end_time 去重并保持升序。 */
export function mergeBars(known: ReplayBar[], incoming: ReplayBar[]): ReplayBar[] {
  if (!incoming.length) return known;
  const seen = new Set(known.map(bar => bar.bar_end_time));
  const merged = [...known];
  for (const bar of incoming) {
    if (seen.has(bar.bar_end_time)) continue;
    seen.add(bar.bar_end_time);
    merged.push(bar);
  }
  return merged.sort((a, b) => (toInstantMs(a.bar_end_time) ?? 0) - (toInstantMs(b.bar_end_time) ?? 0));
}

/** 回放读取的计算任务的展示文本：单任务只写 ID，多任务写成 现货 xxx、永续 yyy。 */
export function replayTasksText(replay: Pick<Replay, "tasks">): string {
  return tasksText(Object.fromEntries(Object.entries(replay.tasks ?? {}).map(([market, task]) => [market, task.factor_task_id])));
}

/** 回放是否读取永续：永续相关的列、费率与“未计资金费与强平”的说明只在这时显示。 */
export function replayUsesSwap(replay: Pick<Replay, "tasks"> | null | undefined): boolean {
  return Boolean(replay?.tasks?.swap);
}

/** 回放计资金费用的列：单策略回放写在回放任务上，策略池回放取池 DSL 的 strategy_pool.fees.funding_column；不计时为空串。 */
export function replayFunding(replay: Pick<Replay, "funding_column" | "dsl_yaml">): string {
  if (replay.funding_column) return replay.funding_column;
  try {
    const value = parseDocument(replay.dsl_yaml ?? "").toJS()?.strategy_pool?.fees?.funding_column;
    return typeof value === "string" ? value : "";
  } catch {
    return "";
  }
}

/** 回放的手续费说明：现货类一个费率，用到永续时再写永续的；有滑点时再写滑点。 */
export function replayFeeText(
  replay: Pick<Replay, "tasks" | "spot_fee_bps" | "swap_fee_bps"> & { slippage_bps?: number }
): string {
  const fee = replayUsesSwap(replay)
    ? `现货 ${replay.spot_fee_bps} bps、永续 ${replay.swap_fee_bps} bps`
    : `${replay.spot_fee_bps} bps`;
  return replay.slippage_bps ? `${fee}，滑点 ${replay.slippage_bps} bps` : fee;
}

/** 一期理论账本里的一个持仓：id 是（标的|市场）键，label 是展示文本，市值对永续是带符号的名义价值，weight 是相对总权益权重。 */
export interface ReplayPosition {
  id: string;
  instrument_id: string;
  market: string;
  label: string;
  quantity: number;
  last_price: number;
  value: number;
  weight: number;
  frozen: boolean;
  missing_bars: number;
}

/** 一期的持仓账本与摘要：现金占期末权益的比例、持仓、成交、未达成与清算的标的、求值说明。 */
export interface ReplayBarDetail {
  cash: number;
  positions: ReplayPosition[];
  /** 当前期持仓占比条的最大参考比例（至少为 1，杠杆仓位时自动放大避免进度条溢框）。 */
  maxWeightScale: number;
  traded: number;
  fee: number;
  /** 本期滑点成本（未计滑点时为 0）。 */
  slippage: number;
  /** 本期账本资金费（支出为正、收入为负，与 ledger.Outcome.Funding 同号）。 */
  funding: number;
  unfilled: string[];
  liquidated: string[];
  /** 现金不足时买入实际执行的比例（0~1）；没有缩减时为 null。 */
  buyScale: number | null;
  notes: string[];
  /** 这一期因子实际生效的逐期提交参数，每个成员的每个参数一条说明；没有时为空列表（成员按自己的参数）。 */
  params: string[];
}

function parseObject(raw?: string): any {
  if (!raw) return {};
  try {
    const value = JSON.parse(raw);
    return value && typeof value === "object" ? value : {};
  } catch {
    return {};
  }
}

function unfilledReasonLabel(reason: string): string {
  return ({ limit_up: "涨停不可买", limit_down: "跌停不可卖" } as Record<string, string>)[reason] ?? reason;
}

/** 解析一期的完整记录（positions_json 与 summary_json）；brief 记录或无法解析时返回空明细。 */
export function parseBarDetail(bar: ReplayBar): ReplayBarDetail {
  const positions = parseObject(bar.positions_json);
  const summary = parseObject(bar.summary_json);
  const ledger = summary.ledger && typeof summary.ledger === "object" ? summary.ledger : {};
  const unfilledReasons: Record<string, string> =
    ledger.unfilled_reasons && typeof ledger.unfilled_reasons === "object" ? ledger.unfilled_reasons : {};
  const equity = bar.equity > 0 ? bar.equity : 0;
  const items: ReplayPosition[] = Object.entries(
    positions.positions && typeof positions.positions === "object" ? positions.positions : {}
  ).map(([id, value]: [string, any]) => {
    const posValue = finiteOrZero(value?.value);
    const sep = id.lastIndexOf("|");
    const instrument_id = sep >= 0 ? id.slice(0, sep) : id;
    const market = sep >= 0 ? id.slice(sep + 1) : "";
    return {
      id,
      instrument_id,
      market,
      label: positionLabel(id),
      quantity: finiteOrZero(value?.quantity),
      last_price: finiteOrZero(value?.last_price),
      value: posValue,
      weight: equity > 0 ? posValue / equity : 0,
      frozen: Boolean(value?.frozen),
      missing_bars: finiteOrZero(value?.missing_bars)
    };
  });
  // 空头的市值为负：按绝对值排序，大的在前。
  items.sort((a, b) => Math.abs(b.value) - Math.abs(a.value) || a.id.localeCompare(b.id));
  const maxWeightScale = items.reduce((scale, item) => Math.max(scale, Math.abs(item.weight)), 1);
  const cashDenom = equity > 0 ? equity : 1;
  const list = (value: unknown) => (Array.isArray(value) ? value.map(String) : []);
  return {
    cash: Number(positions.cash ?? 0) / cashDenom,
    positions: items,
    maxWeightScale,
    traded: Number(ledger.traded ?? 0),
    fee: Number(ledger.fee ?? 0),
    slippage: Number(ledger.slippage ?? 0),
    funding: Number(ledger.funding ?? 0),
    unfilled: list(ledger.unfilled).map(id => {
      const reason = unfilledReasons[id];
      return reason ? `${positionLabel(id)}（${unfilledReasonLabel(reason)}）` : positionLabel(id);
    }),
    liquidated: list(ledger.liquidated).map(positionLabel),
    buyScale: ledger.buy_scale === undefined || ledger.buy_scale === null ? null : Number(ledger.buy_scale),
    notes: list(summary.decision?.notes),
    params: replayBarParams(bar.params_json)
  };
}

/** 回放主帧的因子数据来源说明。 */
export function replayInputLabel(input?: string): string {
  return input === "compute" ? "因子现算" : "结果 View";
}

/** 回放成交价模式说明。 */
export function replayFillModeLabel(fillMode?: string): string {
  return fillMode === "next_open" ? "次根开盘价（Delay 1）" : "当期收盘价";
}

/** 一期生效的逐期提交参数（params_json）：每个成员的每个参数一条“成员 参数 = 值”，有按标的覆盖时注明个数；按成员、参数名排序。 */
export function replayBarParams(raw?: string): string[] {
  const members = parseObject(raw);
  const lines: string[] = [];
  for (const member of Object.keys(members).sort()) {
    const params = members[member] && typeof members[member] === "object" ? members[member] : {};
    for (const name of Object.keys(params).sort()) {
      const value = params[name] ?? {};
      const overrides = value.overrides && typeof value.overrides === "object" ? Object.keys(value.overrides).length : 0;
      lines.push(`${member} ${name} = ${Number(value.default ?? 0)}${overrides ? `（另有 ${overrides} 个标的单独取值）` : ""}`);
    }
  }
  return lines;
}

/**
 * 策略池回放每期的池明细（按时间从旧到新）：回放一期的 summary_json 里，池明细与超限转移在 decision 下（实例结果里在顶层）。
 * 不是策略池回放、或记录是 brief 的期没有池明细，返回空列表。
 */
export function replayPoolPeriods(bars: ReplayBar[], replayId: string): PoolPeriod[] {
  const periods: PoolPeriod[] = [];
  for (const bar of bars) {
    const decision = parseObject(bar.summary_json).decision;
    const period = parsePoolSummary(decision, {
      result_id: bar.bar_end_time,
      session_id: replayId,
      bar_end_time: bar.bar_end_time,
      status: bar.status
    });
    if (period) periods.push(period);
  }
  return periods.sort((a, b) => a.timeMs - b.timeMs);
}

/** 权益曲线的文字摘要，供屏幕阅读器等无法查看图形的场景使用。 */
export function equitySummary(bars: ReplayBar[], zone: string): string {
  const points = equitySeries(bars);
  if (!points.length) return "暂无权益曲线";
  const first = points[0];
  const last = points[points.length - 1];
  let high = first.value;
  let low = first.value;
  for (let i = 1; i < points.length; i += 1) {
    const value = points[i].value;
    if (value > high) high = value;
    if (value < low) low = value;
  }
  const label = (time: number) => formatInstant(time, zone);
  return `权益曲线：共 ${points.length} 根，${label(first.time)} 权益 ${first.value.toFixed(4)}，${label(last.time)} 权益 ${last.value.toFixed(4)}，最高 ${high.toFixed(4)}，最低 ${low.toFixed(4)}`;
}

/** 回放列表里的一行指标：累计收益和最大回撤；还没有指标时为空串。 */
export function replayMetricsLine(raw?: string): string {
  const metrics = parseMetrics(raw);
  if (!metrics) return "";
  return `累计收益 ${(metrics.total_return * 100).toFixed(2)}% · 最大回撤 ${(metrics.max_drawdown * 100).toFixed(2)}%`;
}

/** 调仓阈值的比例换成百分数，去掉浮点尾数。 */
export function thresholdPercent(ratio?: number): number {
  return Number(((ratio ?? 0) * 100).toFixed(4));
}

/** 调仓阈值的展示文本。 */
export function replayThresholdText(ratio?: number): string {
  return ratio ? `${thresholdPercent(ratio)}%` : "每根精确调仓";
}

/** 按某个回放的配置重新发起时的表单值。 */
export function replayFormFromReplay(replay: Replay) {
  const tasks = Object.fromEntries(Object.entries(replay.tasks || {}).map(([market, task]) => [market, task.factor_task_id]));
  const start = toInstantMs(replay.start_time);
  const end = toInstantMs(replay.end_time);
  return {
    source: "dsl" as const,
    strategy_id: replay.strategy_id,
    dsl_yaml: replay.dsl_yaml,
    instance_id: "",
    instance_strategy_id: "",
    tasks,
    range: start !== null && end !== null ? ([start, end] as [number, number]) : null,
    spot_fee_bps: replay.spot_fee_bps,
    swap_fee_bps: replay.swap_fee_bps,
    slippage_bps: replay.slippage_bps ?? 0,
    rebalance_threshold_pct: thresholdPercent(replay.rebalance_threshold),
    funding_column: replay.funding_column ?? "",
    input: replay.input === "compute" ? ("compute" as const) : ("view" as const),
    fill_mode: replay.fill_mode === "next_open" ? ("next_open" as const) : ("close" as const),
    compact_bars: Boolean(replay.compact_bars),
    preserve_compact_bars: true
  };
}
