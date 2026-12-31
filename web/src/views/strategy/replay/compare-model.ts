import { getFactorTask } from "@/api/factor";
import { TotalMode } from "@/api/storage/types";
import { queryTimeSeriesRows } from "@/api/storage/view";
import { listReplayBars } from "@/api/strategy";
import type { Replay, ReplayBar } from "@/api/strategy/types";
import { barSeconds } from "@/utils/frequency";
import { toInstantMs } from "@/utils/time-zone";
import { buildKlineChartRecords, timeSeriesRowsToTableRows } from "@/views/data/view-browse/view-browse-utils";
import { MARKET_ORDER } from "@/views/strategy/market-mode";
import {
  parseMetrics,
  replayFeeText,
  replayFillModeLabel,
  replayRangeLabel,
  replayThresholdText,
  type ReplayMetrics
} from "./model";
import { pickReplaySeriesTag } from "./replay-kline";

/** 一次最多对比几个回放：再多曲线就分不清了。 */
export const MAX_COMPARE = 5;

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

export const BENCHMARK_LABEL = "BTC（持有不动）";
const BENCHMARK_SUBJECT = "BTC-USDT";
const BENCHMARK_PAGE = 5000;
const BENCHMARK_MAX_PAGES = 20;

/**
 * 加密货币的基准：同一区间持有 BTC 的累计收益，K 线取自回放主帧任务的源数据集。
 * 数据集里没有 BTC 或已超出保留期时返回空，页面不画这条线。股票没有采集指数，不画基准。
 */
export async function benchmarkPoints(replay: Replay): Promise<ComparePoint[]> {
  const market = MARKET_ORDER.find(key => replay.tasks[key]?.factor_task_id);
  const end = toInstantMs(replay.end_time);
  let start = toInstantMs(replay.start_time);
  if (!market || start === null || end === null) return [];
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
    const records = buildKlineChartRecords(rows, BENCHMARK_SUBJECT, seriesTag);
    if (!records.length) break;
    base ||= records[0].open;
    for (const item of records)
      points.push({ time: item.timestamp + barMs, value: item.close / base - 1, series: BENCHMARK_LABEL });
    if (rows.length < BENCHMARK_PAGE) break;
    start = records[records.length - 1].timestamp + barMs;
  }
  return points;
}

export interface CompareRow {
  label: string;
  values: string[];
}

const normalizeZero = (value: number, digits: number) => (Math.abs(value) < 0.5 * 10 ** -digits ? 0 : value);

const pct = (value: number | null | undefined) =>
  value === null || value === undefined || !Number.isFinite(value) ? "—" : `${normalizeZero(value * 100, 2).toFixed(2)}%`;
const num = (value: number | null | undefined) =>
  value === null || value === undefined || !Number.isFinite(value) ? "—" : normalizeZero(value, 2).toFixed(2);

/** 指标并排：每行一个指标，每列一个回放；还没有指标的写“—”。 */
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
