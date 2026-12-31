import { getFactorTask } from "@/api/factor";
import { TotalMode } from "@/api/storage/types";
import { queryTimeSeriesRows } from "@/api/storage/view";
import { listReplayBars } from "@/api/strategy";
import type { Replay, ReplayBar, ReplayComparison } from "@/api/strategy/types";
import { barSeconds } from "@/utils/frequency";
import { toInstantMs } from "@/utils/time-zone";
import { buildKlineChartRecords, timeSeriesRowsToTableRows } from "@/views/data/view-browse/view-browse-utils";
import { MARKET_ORDER } from "@/views/strategy/market-mode";
import {
  normalizeZero,
  parseMetrics,
  replayFeeText,
  replayFillModeLabel,
  replayRangeLabel,
  replayThresholdText,
  type ReplayMetrics
} from "./model";
import { pickReplaySeriesTag } from "./replay-kline";

/** 一次最多对比几个回放：Web 侧默认 5 个（服务端 CompareReplays 最多支持 10 个）。 */
export const MAX_COMPARE = 5;

/** 全池等权基准 DSL 模板：适用于股票（不写 market）与加密（由表单指定市场），建议搭配紧凑落盘使用。 */
export const EQUAL_WEIGHT_BENCHMARK_DSL = `name: full_universe_equal_weight
rules:
  - id: equal_weight
    type: rank
    score: "0"
    select:
      top: 10000
    weight:
      total: 1
`;

export interface ComparePoint {
  time: number;
  /** 从起点算起的累计收益率 */
  value: number;
  series: string;
}

const PAGE_SIZE = 2000;

/** 读一个回放的全部周期（只要曲线字段）。 */
export async function readAllBars(replayId: string): Promise<ReplayBar[]> {
  const bars: ReplayBar[] = [];
  for (let page = 1; ; page += 1) {
    const result = await listReplayBars(replayId, { page, size: PAGE_SIZE, brief: true });
    bars.push(...result.items);
    if (result.items.length < PAGE_SIZE || bars.length >= result.page.total) return bars;
  }
}

/** 权益换成累计收益率：不同初始资金、不同区间的回放才能画在一张图上比。 */
export function returnPoints(bars: ReplayBar[], initialEquity: number | undefined, series: string): ComparePoint[] {
  const base = initialEquity || bars[0]?.equity;
  if (!base) return [];
  return bars.flatMap(bar => {
    const time = toInstantMs(bar.bar_end_time);
    return time === null || !Number.isFinite(bar.equity) ? [] : [{ time, value: bar.equity / base - 1, series }];
  });
}

/** 把服务端 CompareReplays 返回的共同区间日频归零曲线转成图表数据点。 */
export function compareSeriesToPoints(comparison: ReplayComparison, labelsById: Record<string, string>): ComparePoint[] {
  const times = comparison.curve_times.map(t => toInstantMs(t));
  const out: ComparePoint[] = [];
  for (const item of comparison.items) {
    const label = labelsById[item.replay_id] || item.replay_id;
    const len = Math.min(times.length, item.cumulative_returns.length);
    for (let i = 0; i < len; i += 1) {
      const ts = times[i];
      const val = item.cumulative_returns[i];
      if (ts !== null && Number.isFinite(val)) {
        out.push({ time: ts, value: val, series: label });
      }
    }
  }
  return out;
}

export const BENCHMARK_LABEL = "BTC（持有不动）";
const BENCHMARK_SUBJECT = "BTC-USDT";
const BENCHMARK_PAGE = 5000;
const BENCHMARK_MAX_PAGES = 20;

/**
 * 加密货币的基准：同一区间持有 BTC 的累计收益，K 线取自回放主帧任务的源数据集。
 * 传入 rangeOverride 时按共同对齐区间 [startMs, endMs] 截取并从起点归零；数据集里没有 BTC 或已超出保留期时返回空。
 */
export async function benchmarkPoints(
  replay: Replay,
  rangeOverride?: { startMs: number; endMs: number }
): Promise<ComparePoint[]> {
  const market = MARKET_ORDER.find(key => replay.tasks[key]?.factor_task_id);
  const end = rangeOverride ? rangeOverride.endMs : toInstantMs(replay.end_time);
  let start = rangeOverride ? rangeOverride.startMs : toInstantMs(replay.start_time);
  if (!market || start === null || end === null || end <= start) return [];
  const task = await getFactorTask(replay.tasks[market].factor_task_id);
  const barMs = barSeconds(task.frequency) * 1000;
  if (!task.source_dataset_id || !barMs) return [];
  const points: ComparePoint[] = [];
  let base = 0;
  // 序列标签按第一页定下来，后面各页只读这一个，不在几个交易所之间跳
  let seriesTag: string | undefined;
  for (let page = 0; page < BENCHMARK_MAX_PAGES && start < end; page += 1) {
    const rsp = await queryTimeSeriesRows({
      space_id: replay.space_id,
      dataset_id: task.source_dataset_id,
      selectors: [{ subject_id: BENCHMARK_SUBJECT, frequency: task.frequency, series_tag: seriesTag }],
      time_range: { start_time: new Date(start).toISOString(), end_time: new Date(end).toISOString() },
      sorts: [{ field_name: "data_time", desc: false }],
      column_names: ["open", "high", "low", "close"],
      limit: BENCHMARK_PAGE,
      total_mode: TotalMode.NONE
    });
    const rows = timeSeriesRowsToTableRows(rsp.rows ?? []);
    seriesTag ??= pickReplaySeriesTag(rows);
    const rawRecords = buildKlineChartRecords(rows, BENCHMARK_SUBJECT, seriesTag);
    if (!rawRecords.length) break;
    const records = rangeOverride
      ? rawRecords.filter(item => Number.isFinite(item.close) && item.timestamp + barMs <= rangeOverride.endMs)
      : rawRecords.filter(item => Number.isFinite(item.close));
    if (!base) {
      if (!records.length) {
        if (rows.length < BENCHMARK_PAGE) break;
        start = rawRecords[rawRecords.length - 1].timestamp + barMs;
        continue;
      }
      const firstOpen = records[0].open;
      if (!Number.isFinite(firstOpen) || firstOpen <= 0) return [];
      // 共同区间模式下若首根 BTC K 线晚于共同起点一个周期以上（如 View 保留期截断），不再强行拉出伪归零段。
      if (rangeOverride && records[0].timestamp - rangeOverride.startMs >= barMs) return [];
      base = firstOpen;
      if (rangeOverride) {
        points.push({ time: rangeOverride.startMs, value: 0, series: BENCHMARK_LABEL });
      }
    }
    for (const item of records) {
      const pointTime = item.timestamp + barMs;
      points.push({ time: pointTime, value: item.close / base - 1, series: BENCHMARK_LABEL });
    }
    if (rows.length < BENCHMARK_PAGE) break;
    start = rawRecords[rawRecords.length - 1].timestamp + barMs;
  }
  return points.length >= (rangeOverride ? 2 : 1) ? points : [];
}

export interface CompareRow {
  label: string;
  values: string[];
}

const pct = (value: number | null | undefined) =>
  value === null || value === undefined || !Number.isFinite(value) ? "—" : `${normalizeZero(value * 100, 2).toFixed(2)}%`;
const num = (value: number | null | undefined) =>
  value === null || value === undefined || !Number.isFinite(value) ? "—" : normalizeZero(value, 2).toFixed(2);

/** 各自起点完整区间的指标并排表：每行一个指标，每列一个回放；还没有指标的写“—”。 */
export function compareRows(replays: Replay[], zone: string): CompareRow[] {
  const metrics = replays.map(item => parseMetrics(item.metrics_json));
  const row = (label: string, read: (item: ReplayMetrics) => string): CompareRow => ({
    label,
    values: metrics.map(item => (item ? read(item) : "—"))
  });
  return [
    { label: "区间", values: replays.map(item => replayRangeLabel(item, zone).replace(/ \d{2}:\d{2}(:\d{2})?( UTC\S*)?/g, "")) },
    { label: "成交价模式", values: replays.map(item => replayFillModeLabel(item.fill_mode)) },
    { label: "手续费", values: replays.map(item => replayFeeText(item)) },
    { label: "调仓阈值", values: replays.map(item => replayThresholdText(item.rebalance_threshold)) },
    row("累计收益", item => pct(item.total_return)),
    row("年化收益", item => pct(item.annualized_return)),
    row("最大回撤", item => pct(item.max_drawdown)),
    row("年化波动", item => pct(item.annualized_volatility)),
    row("日频波动", item => pct(item.daily_annualized_volatility)),
    row("夏普", item => num(item.sharpe_ratio)),
    row("日频夏普", item => num(item.daily_sharpe_ratio)),
    row("毛 / 净 Margin (bps)", item =>
      item.gross_margin_bps !== null || item.net_margin_bps !== null
        ? `${num(item.gross_margin_bps)} / ${num(item.net_margin_bps)}`
        : "—"
    ),
    row("参考 Fitness", item => num(item.fitness)),
    row("卡玛", item => num(item.calmar_ratio)),
    row("胜率", item => pct(item.bar_win_rate)),
    row("平均换手", item => pct(item.average_turnover)),
    row("周期数", item => String(item.bars))
  ];
}

/** 共同对齐区间的服务端重算指标并排表：与 replay_ids 顺序一致；指定基准时额外展示超额收益、跟踪误差与信息比率（IR）。 */
export function compareAlignedRows(comparison: ReplayComparison, replays: Replay[]): CompareRow[] {
  const byId = new Map(comparison.items.map(item => [item.replay_id, item]));
  const ordered = replays.map(r => byId.get(r.replay_id) ?? null);
  const rows: CompareRow[] = [
    { label: "成交价模式", values: replays.map(item => replayFillModeLabel(item.fill_mode)) },
    { label: "手续费", values: replays.map(item => replayFeeText(item)) },
    { label: "调仓阈值", values: replays.map(item => replayThresholdText(item.rebalance_threshold)) },
    { label: "共同区间累计收益", values: ordered.map(item => pct(item?.total_return)) },
    { label: "共同区间年化收益", values: ordered.map(item => pct(item?.annualized_return)) },
    { label: "共同区间最大回撤", values: ordered.map(item => pct(item?.max_drawdown)) },
    { label: "共同区间日频波动", values: ordered.map(item => pct(item?.annualized_volatility)) },
    { label: "共同区间日频夏普", values: ordered.map(item => num(item?.daily_sharpe_ratio)) },
    { label: "共同区间卡玛", values: ordered.map(item => num(item?.calmar_ratio)) }
  ];
  if (comparison.benchmark_id) {
    rows.push(
      { label: "相对基准累计超额", values: ordered.map(item => pct(item?.excess_total_return)) },
      { label: "相对基准年化超额", values: ordered.map(item => pct(item?.excess_annualized_return)) },
      { label: "年化跟踪误差", values: ordered.map(item => pct(item?.tracking_error)) },
      { label: "信息比率（IR）", values: ordered.map(item => num(item?.information_ratio)) }
    );
  }
  return rows;
}

export type CorrelationTone = "diag" | "muted" | "high" | "medium" | "low";

/** 相关矩阵单元格着色语义：样本不足时统一置灰（不渲染高/低相关结论）；样本充足时按阈值分级。 */
export function correlationCellTone(value: number | null, insufficient: boolean, isDiag: boolean): CorrelationTone {
  if (insufficient || value === null || !Number.isFinite(value)) return "muted";
  if (isDiag) return "diag";
  if (value >= 0.7) return "high";
  if (value <= 0.3) return "low";
  return "medium";
}

/** 找出非对角线元素中的最大两两相关系数（样本不足时返回 null，避免误导结论）。 */
export function maxPairwiseCorrelation(matrix: ReplayComparison["full_correlation"] | null | undefined): number | null {
  if (!matrix || matrix.insufficient_sample) return null;
  let maxVal: number | null = null;
  for (let i = 0; i < matrix.rows.length; i += 1) {
    const vals = matrix.rows[i].values;
    for (let j = i + 1; j < vals.length; j += 1) {
      const v = vals[j];
      if (v !== null && Number.isFinite(v) && (maxVal === null || v > maxVal)) {
        maxVal = v;
      }
    }
  }
  return maxVal;
}
