import type { Replay, ReplayBar, StrategyInstance } from "@/api/strategy/types";
import type { Fill, GetPortfolioPerformanceRsp, LogicalAccount, OperatorAction } from "@/api/trade/types";
import { barSeconds } from "@/utils/frequency";
import { addDays, formatInstant, msToWallClock, toInstantMs, wallClockToMs } from "@/utils/time-zone";
import { parseMetrics, parseReplayVersions, type ReplayMetrics } from "@/views/strategy/replay/model";

/** 与后端 strategy/internal/input.DefaultReplayMaxBars 对齐。 */
export const DEFAULT_REPLAY_MAX_BARS = 20_000;

/** 股票市场按交易日折算日内 bar 数的保守上界（美股 5m 为 78 根/日，1m 为 390 根/日）。 */
const STOCK_TRADING_HOURS_PER_DAY = 6.5;

const CALENDAR_TIMEZONES: Record<string, string> = {
  cn_stock: "Asia/Shanghai",
  hk_stock: "Asia/Shanghai",
  us_stock: "America/New_York"
};

export interface ReviewEligibility {
  eligible: boolean;
  reason: string;
}

/** 只有绑定了组合账户、有当前会话、已确认下单且计算任务完整的实例支持发起实例复核。 */
export function instanceReviewEligibility(instance: StrategyInstance | null | undefined): ReviewEligibility {
  if (!instance) return { eligible: false, reason: "实例尚未加载" };
  if (!instance.logical_account_id) return { eligible: false, reason: "未绑定组合账户，仅交易模式实例支持对比实际净值" };
  if (instance.missing_factor_tasks?.length) return { eligible: false, reason: "引用的计算任务已缺失，无法发起复核回放" };
  if (!instance.session_id) return { eligible: false, reason: "实例当前没有运行会话，无法固化复核窗口" };
  const confirmed = toInstantMs(instance.confirmed_at);
  if (confirmed === null || confirmed <= 0) return { eligible: false, reason: "试运行实例尚未确认下单，确认后再发起复核" };
  return { eligible: true, reason: "" };
}

export interface SessionResolvedMeta {
  calendar: string;
  bar: string;
  pool: boolean;
  tuned: boolean;
  usesSwap: boolean;
}

/** 从实例会话固化的 resolved_json 读取日历、周期、是否策略池、是否动态调参与是否含永续市场。 */
export function parseSessionResolved(resolvedJson?: string): SessionResolvedMeta {
  const empty: SessionResolvedMeta = { calendar: "", bar: "", pool: false, tuned: false, usesSwap: false };
  if (!resolvedJson) return empty;
  try {
    const parsed = JSON.parse(resolvedJson);
    if (!parsed || typeof parsed !== "object") return empty;
    const factorParams = parsed.factor_params;
    const tuned = Boolean(factorParams && typeof factorParams === "object" && Object.keys(factorParams).length > 0);
    const tasks = parsed.tasks && typeof parsed.tasks === "object" ? parsed.tasks : {};
    return {
      calendar: typeof parsed.calendar === "string" ? parsed.calendar.trim() : "",
      bar: typeof parsed.bar === "string" ? parsed.bar.trim() : "",
      pool: Boolean(parsed.pool),
      tuned,
      usesSwap: Boolean((tasks as Record<string, unknown>).swap)
    };
  } catch {
    return empty;
  }
}

/** 返回交易日历对应的市场时区；非交易时段日历或未知日历退回 fallbackZone。 */
export function calendarTimezone(calendar?: string, fallbackZone = "UTC"): string {
  if (calendar && CALENDAR_TIMEZONES[calendar]) return CALENDAR_TIMEZONES[calendar];
  return fallbackZone || "UTC";
}

export interface ReviewWindow {
  startMs: number;
  endMs: number;
  confirmedAtMs: number;
  truncatedByBarCap: boolean;
  truncationNote: string;
}

/**
 * 计算“确认下单以来”的复核回放区间 [startMs, endMs)：
 * - 实盘在确认下单后遇到的首个收线时刻（即确认时正在走的那一根 K 线）就开始发正式目标，而后端回放仅纳入
 *   bar_start >= start 的 K 线；因此非股票日线的确认起点回退 (stepMs - 1ms)，既覆盖确认时正在走的首根，
 *   又不会多拉入确认时刻之前已收盘的上一根（对比阶段仍按 bar_end >= confirmedAtMs 过滤）；
 * - lookbackDays 给出时只取最近 N 天（始终不早于上述确认起点），便于 View 保留期短于确认时长时缩小区间；
 * - 股票日线按市场当地时区对齐整天（与后端 period.ReplayRange 一致；A 股/港股精确覆盖确认当日，美股日线因后端日期键为 UTC 零点而按纽约零点取整，首日可能存在 1 天偏移，已在已知差别说明）；
 * - 区间估算超过 20,000 根回放上限时，按保守交易日上界截断起点并给出明确说明。
 */
export function computeReviewWindow(
  confirmedAtMs: number,
  nowMs: number,
  bar: string,
  displayZone: string,
  calendar?: string,
  lookbackDays?: number
): ReviewWindow {
  const isStock = Boolean(calendar) && calendar !== "crypto_24x7";
  const marketZone = calendarTimezone(calendar, displayZone);
  const stepSec = barSeconds(bar);
  const stepMs = stepSec > 0 ? stepSec * 1000 : 0;
  const isStockDaily = isStock && stepSec === 86_400;

  let startMs = !isStockDaily && stepMs > 0 ? Math.max(1, confirmedAtMs - stepMs + 1) : confirmedAtMs;
  if (lookbackDays && lookbackDays > 0) {
    const lookbackStart = nowMs - lookbackDays * 86_400_000;
    if (lookbackStart > startMs) startMs = lookbackStart;
  }
  let endMs = Math.max(nowMs, startMs + Math.max(stepMs, 60_000));

  if (isStockDaily) {
    const snappedStart = wallClockToMs(msToWallClock(startMs, marketZone, "date"), marketZone);
    const snappedEnd = wallClockToMs(addDays(msToWallClock(nowMs, marketZone, "date"), 1), marketZone);
    if (snappedStart !== null && snappedEnd !== null && snappedEnd > snappedStart) {
      startMs = snappedStart;
      endMs = snappedEnd;
    }
  }

  let truncatedByBarCap = false;
  let truncationNote = "";
  if (stepMs > 0) {
    if (!isStock) {
      const maxSpanMs = DEFAULT_REPLAY_MAX_BARS * stepMs;
      if (endMs - startMs > maxSpanMs) {
        startMs = endMs - maxSpanMs;
        truncatedByBarCap = true;
        truncationNote = `所选区间超过 ${DEFAULT_REPLAY_MAX_BARS} 根回放上限，已截断为最近 ${DEFAULT_REPLAY_MAX_BARS} 根区间（起点 ${formatInstant(startMs, displayZone, "minute")}）。`;
      }
    } else {
      const barsPerDay = stepSec >= 86_400 ? 1 : Math.ceil((STOCK_TRADING_HOURS_PER_DAY * 3600) / stepSec);
      // 任意两个时间戳之间最多跨越 floor(span/1d)+2 个自然日（两端各占半日），按保守交易日上界避免触碰服务端 20,000 根上限。
      const spannedDays = Math.floor((endMs - startMs) / 86_400_000) + 2;
      const tradingDaysUpper = Math.floor(spannedDays / 7) * 5 + Math.min(5, spannedDays % 7);
      if (tradingDaysUpper * barsPerDay > DEFAULT_REPLAY_MAX_BARS) {
        const maxTradingDays = Math.max(1, Math.floor(DEFAULT_REPLAY_MAX_BARS / barsPerDay));
        const maxCalendarDays = Math.max(1, Math.floor((maxTradingDays / 5) * 7) - 2);
        startMs = endMs - maxCalendarDays * 86_400_000;
        if (isStockDaily) {
          startMs = wallClockToMs(msToWallClock(startMs, marketZone, "date"), marketZone) ?? startMs;
        }
        truncatedByBarCap = true;
        truncationNote = `所选区间预计超过 ${DEFAULT_REPLAY_MAX_BARS} 根回放上限，已按估算截断起点至 ${formatInstant(startMs, displayZone, "date")}；实际范围仍以服务端日历与 View 保留期为准。`;
      }
    }
  }

  return { startMs, endMs, confirmedAtMs, truncatedByBarCap, truncationNote };
}

export interface ReviewReplayParams {
  spot_fee_bps: number;
  swap_fee_bps: number;
  slippage_bps: number;
  rebalance_threshold_pct: number;
  funding_column: string;
}

/** 从组合账户下单设置推导默认调仓阈值（百分比）；无法推导时退回 5%。 */
export function defaultRebalanceThresholdPct(account: LogicalAccount | null | undefined): number {
  const orderSettings = account?.order_settings;
  if (orderSettings?.rebalance_threshold_mode === "ALWAYS") return 0;
  if (orderSettings?.rebalance_threshold_mode === "TARGET_RATIO") {
    const ratio = Number(orderSettings.rebalance_threshold_ratio);
    if (Number.isFinite(ratio) && ratio >= 0) {
      return Math.min(50, Number((ratio * 100).toFixed(4)));
    }
  }
  return 5;
}

/** 生成复核回放的默认参数：若组合下单设置为按目标比例调仓，自动带出对应调仓阈值。 */
export function defaultReviewParams(account: LogicalAccount | null | undefined, usesSwap: boolean): ReviewReplayParams {
  return {
    spot_fee_bps: 10,
    swap_fee_bps: usesSwap ? 5 : 0,
    slippage_bps: 0,
    rebalance_threshold_pct: defaultRebalanceThresholdPct(account),
    funding_column: ""
  };
}

/** 筛选当前实例且当前会话发起的回放记录（按创建时间从新到旧）。 */
export function filterSessionReplays(replays: Replay[], instanceId: string, sessionId: string): Replay[] {
  return replays
    .filter(item => item.instance_id === instanceId && item.session_id === sessionId)
    .sort((a, b) => (toInstantMs(b.created_at) ?? 0) - (toInstantMs(a.created_at) ?? 0));
}

/** 选出最近一条与“确认下单以来”区间有重叠的会话回放；都不重叠时返回 null。 */
export function pickDefaultSessionReplay(replays: Replay[], confirmedAtMs: number | null): Replay | null {
  if (!replays.length) return null;
  if (confirmedAtMs === null || confirmedAtMs <= 0) return replays[0];
  return replays.find(item => (toInstantMs(item.end_time) ?? 0) > confirmedAtMs) ?? null;
}

/** 提取回放周期中属于确认下单之后（bar_end_time >= confirmedAtMs）的收线时刻边界，供实盘查询窗口与早于确认判定共用。 */
export function comparisonBarWindow(
  bars: ReplayBar[],
  confirmedAtMs: number | null
): { hasConfirmedBars: boolean; firstConfirmedEndMs: number | null; lastConfirmedEndMs: number | null } {
  let first: number | null = null;
  let last: number | null = null;
  for (const bar of bars) {
    const ms = toInstantMs(bar.bar_end_time);
    if (ms === null || !Number.isFinite(Number(bar.equity))) continue;
    if (confirmedAtMs !== null && ms < confirmedAtMs) continue;
    if (first === null || ms < first) first = ms;
    if (last === null || ms > last) last = ms;
  }
  return { hasConfirmedBars: first !== null, firstConfirmedEndMs: first, lastConfirmedEndMs: last };
}

/** 计算实盘数据（绩效、成交、人工操作）的查询起点：始终不早于确认下单时刻（若确认时刻不晚于查询终点）。 */
export function comparisonQueryStartMs(replayStartMs: number, queryEndMs: number, confirmedAtMs: number | null): number {
  if (confirmedAtMs !== null && confirmedAtMs > replayStartMs && confirmedAtMs <= queryEndMs) {
    return confirmedAtMs;
  }
  return replayStartMs;
}

export interface ReviewCurvePoint {
  time: number;
  /** 相对重叠区间基准的累计收益率（0 表示 0%） */
  value: number;
  series: "同窗口回放（理论）" | "组合实际净值";
}

export interface ReviewSummaryMetric {
  label: string;
  replayText: string;
  actualText: string;
  diffText: string;
  note?: string;
}

export interface ReviewComparison {
  overlapStart: number | null;
  overlapEnd: number | null;
  points: ReviewCurvePoint[];
  replayReturn: number | null;
  actualReturn: number | null;
  replayMaxDrawdown: number | null;
  actualMaxDrawdown: number | null;
  replayTradedDays: number;
  actualTradedDays: number;
  fillsTruncated: boolean;
  metrics: ReplayMetrics | null;
  calendarVersion: string;
  programVersion: string;
  rows: ReviewSummaryMetric[];
  /** 区间截断、样本不足、版本提示或模拟爆仓提醒（不影响同会话可比性的中性说明） */
  coverageNotes: string[];
  /** 混杂因素：存在任意一项时明确标示“只展示对比，不下结论” */
  confounders: string[];
}

export const REVIEW_KNOWN_DIFFERENCES: readonly string[] = [
  "成交价与盘口冲击：回放按当期收盘价（加减固定滑点）理想成交；实盘在周期结束后发出目标并分批收敛，受盘口深度、滑点与流动性影响。",
  "截断起点与初始状态：当选择近 7/30/90 天或触发 20,000 根上限截断时，回放从空仓与空规则状态起步，而实盘延续已有持仓与持有期状态。",
  "缺行、停牌与撮合约束：回放按历史 View/本地快照估值与缺价冻结；实盘中停牌、限流、撮合拒单、整手与最小下单额会改变实际成交节奏。",
  "调仓阈值与资金预留：回放仅按单一比例阈值跳过小幅调仓；实盘同时受资金预留、风控上限、多账户拆分与挂单有效期影响。",
  "永续资金费与强平：永续回放未模拟保证金强平，资金费仅在填写资金费列（或策略池 DSL 声明）时近似结算。",
  "美股日线日期口径：美股日线行键为交易日 UTC 零点，后端按纽约日期取整，确认首日区间可能存在 1 个交易日偏移。",
  "数据修正与出入金：实际净值已剔除已确认出入金，但待核对出入金或收市后补采触发的因子重算不会回改当日已发出的实盘信号。"
];

/** 与后端 packages/perfmetrics DrawdownTracker 口径一致：允许权益转负时给出 >100% 的真实回撤。 */
function runningMaxDrawdown(values: number[]): number | null {
  if (!values.length) return null;
  let peak = values[0];
  let maxDd = 0;
  for (const value of values) {
    if (value > peak) peak = value;
    if (peak > 0) {
      const dd = (peak - value) / peak;
      if (dd > maxDd) maxDd = dd;
    }
  }
  return maxDd;
}

function fmtPct(value: number | null): string {
  if (value === null || !Number.isFinite(value)) return "—";
  const pct = value * 100;
  const clean = Math.abs(pct) < 0.005 ? 0 : pct;
  return `${clean.toFixed(2)}%`;
}

function fmtSignedPctDiff(actual: number | null, replay: number | null): string {
  if (actual === null || replay === null || !Number.isFinite(actual) || !Number.isFinite(replay)) return "—";
  const raw = (actual - replay) * 100;
  const diff = Math.abs(raw) < 0.005 ? 0 : raw;
  const sign = diff > 0 ? "+" : "";
  return `${sign}${diff.toFixed(2)} 个百分点`;
}

function fmtSignedDayDiff(actual: number, replay: number, actualTruncated: boolean): string {
  if (actualTruncated) return "成交已截断（仅供参考）";
  const diff = actual - replay;
  const sign = diff > 0 ? "+" : "";
  return `${sign}${diff} 天`;
}

export interface BuildReviewComparisonInput {
  replay: Replay;
  replayBars: ReplayBar[];
  performance: GetPortfolioPerformanceRsp | null;
  fills: Fill[];
  fillsTruncated: boolean;
  operatorActions: OperatorAction[];
  /** 接口分页总条数（大于 operatorActions.length 时用于准确提示） */
  operatorActionTotal?: number;
  confirmedAtMs: number;
  currentStrategyDslHash?: string;
  zone: string;
}

/**
 * 对齐“确认下单以来的同窗口回放”与“组合实际净值”，输出同图收益率点集、核心指标差异与混杂因素提醒。
 * - 两边在每根回放周期收线时刻（bar_end_time）同频采样，消除盘中波动与抽样频率差异及首尾锚点错位；
 * - 若对齐起点就是回放首期，回放采用 metrics.initial_equity 作为扣开仓费前的基准，与实盘开仓前净值口径一致；
 * - 保留权益 <= 0 的模拟爆仓周期，并在 coverageNotes 明确提示；
 * - 刻意不输出任何健康分级或自动结论。
 */
export function buildReviewComparison(input: BuildReviewComparisonInput): ReviewComparison {
  const metrics = parseMetrics(input.replay.metrics_json);
  const versions = parseReplayVersions(input.replay.metrics_json);
  const coverageNotes: string[] = [];
  const confounders: string[] = [];

  // 保留全部有限权益点（含模拟爆仓后的 <= 0 权益），仅剔除无效时间戳或 NaN。
  const replayPts = input.replayBars
    .map(bar => ({
      time: toInstantMs(bar.bar_end_time) ?? NaN,
      equity: Number(bar.equity),
      turnover: Number(bar.turnover ?? 0)
    }))
    .filter(item => Number.isFinite(item.time) && Number.isFinite(item.equity))
    .sort((a, b) => a.time - b.time)
    .map((item, origIndex) => ({ ...item, origIndex }));

  // 只拿确认下单之后的回放周期与实盘对比，避免误选长历史探索回放时把确认前区间混入对比。
  const confirmedReplayPts = replayPts.filter(item => item.time >= input.confirmedAtMs);

  const actualPts = (input.performance?.curve ?? [])
    .map(point => ({
      time: toInstantMs(point.bucket_time) ?? NaN,
      nav: Number(point.nav),
      basisReset: Boolean(point.basis_reset)
    }))
    .filter(item => Number.isFinite(item.time) && Number.isFinite(item.nav) && item.nav > 0 && item.time >= input.confirmedAtMs)
    .sort((a, b) => a.time - b.time);

  // 检查回放区间本身是否晚于确认下单时刻（例如 20,000 根截断或用户选择了近 7/30/90 天子区间）。
  const replayStartMs = toInstantMs(input.replay.start_time);
  if (replayStartMs !== null && replayStartMs - input.confirmedAtMs > 86_400_000) {
    coverageNotes.push(
      `本次回放起点（${formatInstant(replayStartMs, input.zone, "minute")}）晚于确认下单时刻（${formatInstant(input.confirmedAtMs, input.zone, "minute")}），回放从空仓与空规则状态起步，仅覆盖其后的子区间。`
    );
  }
  // 策略定义修改后当前会话的实盘与复核回放均仍执行旧版本，不影响两者可比性，列作中性版本提示。
  if (input.currentStrategyDslHash && input.replay.dsl_hash && input.currentStrategyDslHash !== input.replay.dsl_hash) {
    coverageNotes.push("策略定义在当前会话启动后已修改；实盘与本次复核均仍按会话固化的旧版本运行（不影响本次对比可比性）。");
  }
  const bankruptAtMs = metrics?.bankrupt_at ? toInstantMs(metrics.bankrupt_at) : null;
  if (bankruptAtMs !== null && bankruptAtMs > 0) {
    coverageNotes.push(
      `回放于 ${formatInstant(bankruptAtMs, input.zone, "minute")} 触发模拟爆仓，后续周期已停止交易并保持空仓。`
    );
  }
  for (const note of metrics?.limitations ?? []) {
    if (note.includes("截短") || note.includes("保留期") || note.includes("上限")) {
      coverageNotes.push(note);
    }
  }

  const initialEquity =
    metrics && Number.isFinite(metrics.initial_equity) && metrics.initial_equity > 0 ? metrics.initial_equity : 0;

  let overlapStart: number | null = null;
  let overlapEnd: number | null = null;
  const points: ReviewCurvePoint[] = [];
  let replayReturn: number | null = null;
  let actualReturn: number | null = null;
  let replayMaxDrawdown: number | null = null;
  let actualMaxDrawdown: number | null = null;

  if (replayPts.length && !confirmedReplayPts.length) {
    coverageNotes.push("所选回放区间早于确认下单时刻，与确认下单后的实盘记录无重叠。");
  } else if (confirmedReplayPts.length && actualPts.length) {
    // 按每根回放周期收线时刻，取不晚于该时刻的最近组合实际净值点同频配对，
    // 消除盘中抽样频率差异与首尾锚点错位；超出实际净值最后时刻的回放周期不参与配对。
    const lastActualTime = actualPts[actualPts.length - 1].time;
    const paired: Array<{ time: number; replayEquity: number; actualNav: number; origIndex: number }> = [];
    let actualIdx = -1;
    for (const bar of confirmedReplayPts) {
      if (bar.time > lastActualTime) break;
      while (actualIdx + 1 < actualPts.length && actualPts[actualIdx + 1].time <= bar.time) {
        actualIdx += 1;
      }
      if (actualIdx >= 0) {
        paired.push({
          time: bar.time,
          replayEquity: bar.equity,
          actualNav: actualPts[actualIdx].nav,
          origIndex: bar.origIndex
        });
      }
    }

    if (paired.length >= 2) {
      overlapStart = paired[0].time;
      overlapEnd = paired[paired.length - 1].time;
      const startsAtReplayInception = paired[0].origIndex === 0 && initialEquity > 0;
      const replayBase = startsAtReplayInception ? initialEquity : paired[0].replayEquity;
      const actualBase = paired[0].actualNav;

      if (replayBase > 0) {
        for (const item of paired) {
          points.push({ time: item.time, value: item.replayEquity / replayBase - 1, series: "同窗口回放（理论）" });
        }
        replayReturn = paired[paired.length - 1].replayEquity / replayBase - 1;
        const replaySeriesForDd = startsAtReplayInception
          ? [replayBase, ...paired.map(item => item.replayEquity)]
          : paired.map(item => item.replayEquity);
        replayMaxDrawdown = runningMaxDrawdown(replaySeriesForDd);
      } else {
        coverageNotes.push("重叠起点回放权益非正，无法归一化计算回放累计收益与最大回撤。");
      }

      for (const item of paired) {
        points.push({ time: item.time, value: item.actualNav / actualBase - 1, series: "组合实际净值" });
      }
      actualReturn = paired[paired.length - 1].actualNav / actualBase - 1;
      actualMaxDrawdown = runningMaxDrawdown(paired.map(item => item.actualNav));
    } else if (paired.length === 1) {
      overlapStart = paired[0].time;
      overlapEnd = paired[0].time;
      coverageNotes.push("重叠区间内对齐的回放周期不足 2 个，暂无法绘制对比曲线与计算区间收益/回撤。");
    } else {
      coverageNotes.push("回放区间与组合实际净值记录没有重叠时间段，暂无法叠加对比。");
    }
  } else if (!actualPts.length && confirmedReplayPts.length) {
    coverageNotes.push("复核区间内组合暂无实际净值记录，只展示回放指标。");
    if (confirmedReplayPts.length >= 2) {
      const startsAtReplayInception = confirmedReplayPts[0].origIndex === 0 && initialEquity > 0;
      const replayBase = startsAtReplayInception ? initialEquity : confirmedReplayPts[0].equity;
      if (replayBase > 0) {
        for (const item of confirmedReplayPts) {
          points.push({ time: item.time, value: item.equity / replayBase - 1, series: "同窗口回放（理论）" });
        }
        replayReturn = confirmedReplayPts[confirmedReplayPts.length - 1].equity / replayBase - 1;
        const replaySeriesForDd = startsAtReplayInception
          ? [replayBase, ...confirmedReplayPts.map(item => item.equity)]
          : confirmedReplayPts.map(item => item.equity);
        replayMaxDrawdown = runningMaxDrawdown(replaySeriesForDd);
      } else {
        coverageNotes.push("复核起点回放权益非正，无法归一化计算回放累计收益与最大回撤。");
      }
    } else {
      coverageNotes.push("确认下单以来回放周期不足 2 个，暂无法绘制曲线与计算区间收益/回撤。");
    }
  }

  // 成交天数：按空间时区的日历日期去重，两边统一限定在对比窗口内。
  const hasConfirmedWindow = confirmedReplayPts.length > 0;
  const dayStart = overlapStart ?? confirmedReplayPts[0]?.time ?? input.confirmedAtMs;
  const dayEnd = overlapEnd ?? confirmedReplayPts[confirmedReplayPts.length - 1]?.time ?? Number.POSITIVE_INFINITY;
  const replayDaySet = new Set<string>();
  for (const bar of confirmedReplayPts) {
    if (bar.time >= dayStart && bar.time <= dayEnd && bar.turnover > 0) {
      replayDaySet.add(msToWallClock(bar.time, input.zone, "date"));
    }
  }
  const actualDaySet = new Set<string>();
  if (hasConfirmedWindow) {
    for (const fill of input.fills) {
      const ms = toInstantMs(fill.traded_at);
      if (ms !== null && ms >= dayStart && ms <= dayEnd) {
        actualDaySet.add(msToWallClock(ms, input.zone, "date"));
      }
    }
  }
  const replayTradedDays = replayDaySet.size;
  const actualTradedDays = actualDaySet.size;

  // 混杂因素检查：仅在存在确认后对比区间时报告人工处置、成员/资金设置变更、口径重置与待核对出入金。
  if (hasConfirmedWindow) {
    const actionCount = Math.max(input.operatorActionTotal ?? 0, input.operatorActions.length);
    if (actionCount > 0) {
      confounders.push(`复核区间内存在 ${actionCount} 条人工操作或风控/下架处置记录（人工下单、撤单、减仓、清仓或下架清仓）。`);
    }
    const resetStart = overlapStart ?? input.confirmedAtMs;
    const resetEnd = overlapEnd ?? dayEnd;
    if (actualPts.some(item => item.time >= resetStart && item.time <= resetEnd && item.basisReset)) {
      confounders.push("复核区间内组合净值发生过口径重置，净值曲线存在断点。");
    }
    const structuralSources = new Set(["MEMBER_JOIN", "MEMBER_LEAVE", "MEMBER_ENABLE", "MEMBER_DISABLE", "SETTINGS_ADJUST"]);
    const structuralChanges = (input.performance?.cashflows ?? []).filter(cf => {
      if (!structuralSources.has(cf.cashflow_source)) return false;
      const at = toInstantMs(cf.occurred_at);
      if (at === null) return false;
      return at >= input.confirmedAtMs && at <= dayEnd;
    });
    if (structuralChanges.length > 0) {
      confounders.push(`复核区间内组合发生过 ${structuralChanges.length} 次执行账户成员变动、启停切换或资金设置变更。`);
    }
    if ((input.performance?.pending_cashflow_count ?? 0) > 0) {
      confounders.push(`组合存在 ${input.performance?.pending_cashflow_count} 条待核对出入金记录，可能影响实际净值。`);
    }
    if (input.fillsTruncated) {
      coverageNotes.push("区间内成交记录超出单次拉取上限，实际成交天数为已拉取页的下界。");
    }
  }

  const rows: ReviewSummaryMetric[] = [
    {
      label: "累计收益（对比区间）",
      replayText: fmtPct(replayReturn),
      actualText: fmtPct(actualReturn),
      diffText: fmtSignedPctDiff(actualReturn, replayReturn),
      note: "实际净值按每根回放收线时刻（取不晚于收线的最近净值点）同频采样；若从回放首期开始，回放以期初权益为基数对齐开仓手续费"
    },
    {
      label: "最大回撤（对比区间）",
      replayText: fmtPct(replayMaxDrawdown),
      actualText: fmtPct(actualMaxDrawdown),
      diffText: fmtSignedPctDiff(actualMaxDrawdown, replayMaxDrawdown),
      note: "按同频收线序列在对比区间内的最高点回落计算（不含盘中瞬间回撤，非成立以来回撤）"
    },
    {
      label: "成交天数",
      replayText: `${replayTradedDays} 天`,
      actualText: input.fillsTruncated ? `${actualTradedDays}+ 天` : `${actualTradedDays} 天`,
      diffText: fmtSignedDayDiff(actualTradedDays, replayTradedDays, input.fillsTruncated),
      note: "回放按有换手的日历天数统计；实盘按成交日期去重，末根收盘后才成交的订单（含股票次日开盘成交）不计入本窗口"
    }
  ];

  return {
    overlapStart,
    overlapEnd,
    points,
    replayReturn,
    actualReturn,
    replayMaxDrawdown,
    actualMaxDrawdown,
    replayTradedDays,
    actualTradedDays,
    fillsTruncated: input.fillsTruncated,
    metrics,
    calendarVersion: versions.calendarVersion,
    programVersion: versions.programVersion,
    rows,
    coverageNotes,
    confounders
  };
}
