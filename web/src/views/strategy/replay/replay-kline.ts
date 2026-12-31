import { ref } from "vue";
import { Message } from "@arco-design/web-vue";
import { getFactorTask } from "@/api/factor";
import type { FactorTask } from "@/api/factor/types";
import { reportError } from "@/api/http";
import { TotalMode } from "@/api/storage/types";
import { isViewColumnNotFoundError, isViewNotFoundError, queryTimeSeriesRows } from "@/api/storage/view";
import { listReplayInstrumentEvents } from "@/api/strategy";
import type { Replay, ReplayBar } from "@/api/strategy/types";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { toInstantMs } from "@/utils/time-zone";
import type { KlineSignalMarker } from "@/views/data/view-browse/kline-markers";
import { alignReplayEventsToKline } from "./replay-markers";
import {
  MAX_KLINE_LIMIT,
  buildKlineChartRecords,
  timeSeriesRowsToTableRows,
  type BrowseTableRow,
  type KlineChartRecord
} from "@/views/data/view-browse/view-browse-utils";
import { MARKET_ORDER, marketLabel } from "@/views/strategy/market-mode";

export interface ResolvedReplayMarketTask {
  market: string;
  factorTaskId: string;
}

export interface ReplayKlineWindow {
  startMs: number;
  endMs: number;
  truncated: boolean;
  totalBars: number;
}

/** 解析点击标的对应的主市场与因子任务 ID：优先精确匹配市场，缺失时在单主市场回放里自动回落。 */
export function resolveReplayMarketTask(
  replay: Pick<Replay, "tasks"> | null | undefined,
  rawMarket?: string
): ResolvedReplayMarketTask | null {
  const tasks = replay?.tasks ?? {};
  const normalized = (rawMarket || "").trim().toLowerCase();
  if (normalized && tasks[normalized]?.factor_task_id) {
    return { market: normalized, factorTaskId: tasks[normalized].factor_task_id };
  }
  const mainMarkets = MARKET_ORDER.filter(key => Boolean(tasks[key]?.factor_task_id));
  if (!normalized && mainMarkets.length === 1) {
    const market = mainMarkets[0];
    return { market, factorTaskId: tasks[market].factor_task_id };
  }
  return null;
}

export function replayMarketLabel(market: string): string {
  return market ? marketLabel(market) : "";
}

/**
 * 计算源 K 线 View 查询窗口 [startMs, endMs)：
 * - 回放总期数不超过上限（默认 5000 根）时，覆盖完整回放区间 [replay.start_time, replay.end_time)；
 * - 超过上限时，以点击周期为中心截取最多 maxBars 根的精确区间（兼容加密与股票日线/日内）。
 */
export function computeReplayKlineWindow(
  replay: Pick<Replay, "start_time" | "end_time">,
  series: ReplayBar[],
  focusBarEndTime?: string,
  maxBars = MAX_KLINE_LIMIT,
  cutoffMs?: number | null
): ReplayKlineWindow | null {
  const replayStart = toInstantMs(replay.start_time);
  const rawReplayEnd = toInstantMs(replay.end_time);
  if (replayStart === null || rawReplayEnd === null) return null;
  const replayEnd =
    cutoffMs !== undefined && cutoffMs !== null && Number.isFinite(cutoffMs) ? Math.min(rawReplayEnd, cutoffMs) : rawReplayEnd;
  if (replayEnd <= replayStart) return null;

  const limit = Math.max(1, Math.floor(maxBars));
  if (series.length <= limit) {
    return { startMs: replayStart, endMs: replayEnd, truncated: false, totalBars: series.length };
  }

  const focusMs = focusBarEndTime ? toInstantMs(focusBarEndTime) : null;
  let focusIndex = series.length - 1;
  if (focusMs !== null) {
    const exact = series.findIndex(bar => toInstantMs(bar.bar_end_time) === focusMs);
    if (exact >= 0) {
      focusIndex = exact;
    } else {
      let bestDist = Number.POSITIVE_INFINITY;
      for (let i = 0; i < series.length; i += 1) {
        const ms = toInstantMs(series[i].bar_end_time);
        if (ms === null) continue;
        const dist = Math.abs(ms - focusMs);
        if (dist < bestDist) {
          bestDist = dist;
          focusIndex = i;
        }
      }
    }
  }

  const half = Math.floor(limit / 2);
  const startIdx = Math.max(0, Math.min(series.length - limit, focusIndex - half));
  const endIdx = Math.min(series.length - 1, startIdx + limit - 1);

  const startMs = startIdx > 0 ? (toInstantMs(series[startIdx - 1].bar_end_time) ?? replayStart) : replayStart;
  const rawEndMs = toInstantMs(series[endIdx].bar_end_time) ?? replayEnd;
  const endMs = Math.min(rawEndMs, replayEnd);
  if (endMs <= startMs) {
    return { startMs: replayStart, endMs: replayEnd, truncated: true, totalBars: series.length };
  }
  return { startMs, endMs, truncated: true, totalBars: series.length };
}

/** 选出单标的查询结果中应绘制的序列标签：优先 default，其次行数最多的标签，避免混入多个交易所序列。 */
export function pickReplaySeriesTag(rows: Array<Pick<BrowseTableRow, "seriesTag">>): string {
  const counts = new Map<string, number>();
  for (const row of rows) {
    const tag = row.seriesTag ?? "";
    counts.set(tag, (counts.get(tag) ?? 0) + 1);
  }
  if (counts.size === 0) return "";
  if (counts.has("default")) return "default";
  let bestTag = "";
  let bestCount = -1;
  for (const [tag, count] of counts.entries()) {
    if (count > bestCount) {
      bestCount = count;
      bestTag = tag;
    }
  }
  return bestTag;
}

/** 定位点击周期对应的 K 线 bar_start 时间戳，用于弹窗打开时滚动居中到点击位置。 */
export function findFocusKlineTimestamp(records: KlineChartRecord[], focusBarEndTime?: string): number | undefined {
  if (!records.length || !focusBarEndTime) return undefined;
  const focusEndMs = toInstantMs(focusBarEndTime);
  if (focusEndMs === null) return undefined;
  let candidate: number | undefined;
  for (const record of records) {
    if (record.timestamp < focusEndMs) candidate = record.timestamp;
    else break;
  }
  return candidate;
}

/** 根据窗口截断与信号命中情况组装顶部提示条文本；无截断且全部信号在窗口内时返回空串。 */
export function buildReplayKlineNotice(params: {
  truncated: boolean;
  hitLimit?: boolean;
  totalBars: number;
  loadedBars: number;
  totalEvents: number;
  matchedEvents: number;
  outOfRangeEvents: number;
}): string {
  const parts: string[] = [];
  if (params.truncated) {
    parts.push(`回放共 ${params.totalBars} 期（超过单次 ${MAX_KLINE_LIMIT} 根上限），已以所选周期为中心截取展示窗口`);
  } else if (params.hitLimit) {
    parts.push(`回放区间超过单次 ${MAX_KLINE_LIMIT} 根展示上限，当前展示前 ${params.loadedBars} 根 K 线`);
  }
  if (params.outOfRangeEvents > 0) {
    parts.push(
      params.truncated || params.hitLimit
        ? `当前窗口展示 ${params.matchedEvents}/${params.totalEvents} 处信号`
        : `K 线 View 保留范围仅覆盖部分回放区间，当前展示 ${params.loadedBars} 根 K 线与 ${params.matchedEvents}/${params.totalEvents} 处信号`
    );
  }
  return parts.join("；");
}

export interface UseReplayKlineOptions {
  spaceId: () => string;
  selectedReplay: () => Replay | null;
  series: () => ReplayBar[];
  knownTasks: () => FactorTask[];
  /** 可选右边界截断时间戳（如 OOS 遮盖开启时的切分点）：限制 K 线查询区间并过滤切分点之后的买卖/清算信号。 */
  cutoffMs?: () => number | null;
}

/** 策略回放单标的 K 线信号打点联动状态管理：取源数据集 OHLCV（仅查 View）并叠加全区间买卖/清算信号。 */
export function useReplayKline(options: UseReplayKlineOptions) {
  const visible = ref(false);
  const loading = ref(false);
  const loadingKey = ref("");
  const subjectId = ref("");
  const subtitle = ref("");
  const freq = ref("");
  const records = ref<KlineChartRecord[]>([]);
  const markers = ref<KlineSignalMarker[]>([]);
  const notice = ref("");
  const focusTimestamp = ref<number | undefined>(undefined);

  const guard = createLatestRequestGuard();
  const taskCache = new Map<string, FactorTask>();
  let loadingToast: { close?: () => void } | null = null;

  function closeLoadingToast() {
    loadingToast?.close?.();
    loadingToast = null;
  }

  function reset() {
    guard.invalidate();
    closeLoadingToast();
    visible.value = false;
    loading.value = false;
    loadingKey.value = "";
    subjectId.value = "";
    subtitle.value = "";
    freq.value = "";
    records.value = [];
    markers.value = [];
    notice.value = "";
    focusTimestamp.value = undefined;
  }

  async function resolveFactorTask(spaceId: string, factorTaskId: string): Promise<FactorTask> {
    const cacheKey = `${spaceId}:${factorTaskId}`;
    const cached = taskCache.get(cacheKey);
    if (cached) return cached;
    const known = options.knownTasks().find(item => item.task_id === factorTaskId && item.source_dataset_id && item.frequency);
    if (known) {
      taskCache.set(cacheKey, known);
      return known;
    }
    const fetched = await getFactorTask(factorTaskId);
    taskCache.set(cacheKey, fetched);
    return fetched;
  }

  async function fetchSourceOhlcv(params: {
    spaceId: string;
    sourceDatasetId: string;
    instrumentId: string;
    frequency: string;
    seriesTag?: string;
    startMs: number;
    endMs: number;
  }) {
    const selector =
      params.seriesTag !== undefined
        ? { subject_id: params.instrumentId, frequency: params.frequency, series_tag: params.seriesTag }
        : { subject_id: params.instrumentId, frequency: params.frequency };
    // 多取 1 行（MAX_KLINE_LIMIT + 1）精确判断是否超出单次上限，避免 total_mode 为 NONE 下未传 page 时 page_result.has_more 按默认 100 行误判。
    const baseReq = {
      space_id: params.spaceId,
      dataset_id: params.sourceDatasetId,
      selectors: [selector],
      time_range: {
        start_time: new Date(params.startMs).toISOString(),
        end_time: new Date(params.endMs).toISOString()
      },
      sorts: [{ field_name: "data_time", desc: false }],
      limit: MAX_KLINE_LIMIT + 1,
      total_mode: TotalMode.NONE
    };
    try {
      return await queryTimeSeriesRows({ ...baseReq, column_names: ["open", "high", "low", "close", "volume"] });
    } catch (error) {
      // 某些源数据集可能没有 volume 列，退回只查 OHLC
      if (isViewColumnNotFoundError(error)) {
        return await queryTimeSeriesRows({ ...baseReq, column_names: ["open", "high", "low", "close"] });
      }
      throw error;
    }
  }

  async function openInstrumentKline(instrumentId: string, rawMarket?: string, focusBarEndTime?: string) {
    const replay = options.selectedReplay();
    const id = instrumentId.trim();
    if (!replay || !id) return;

    const resolvedTask = resolveReplayMarketTask(replay, rawMarket);
    if (!resolvedTask) {
      Message.warning("未找到该标的所属市场的因子任务，无法查看 K 线");
      return;
    }

    const rawCutoff = options.cutoffMs?.() ?? null;
    const cutoffMs = rawCutoff !== null && Number.isFinite(rawCutoff) ? rawCutoff : null;
    const window = computeReplayKlineWindow(replay, options.series(), focusBarEndTime, MAX_KLINE_LIMIT, cutoffMs);
    if (!window) {
      Message.warning("回放时间区间无效，无法查看 K 线");
      return;
    }

    const spaceId = replay.space_id || options.spaceId();
    const req = guard.begin();
    closeLoadingToast();
    loading.value = true;
    loadingKey.value = `${id}|${resolvedTask.market}`;
    if (typeof Message.loading === "function") {
      loadingToast = Message.loading({ content: `正在加载 ${id} K 线与信号…`, duration: 0 });
    }
    try {
      const task = await resolveFactorTask(spaceId, resolvedTask.factorTaskId);
      if (!req.isLatest()) return;
      if (!task.source_dataset_id || !task.frequency) {
        Message.warning("关联因子任务缺少源数据集或周期配置，无法查看 K 线");
        return;
      }

      const [initialViewRsp, events] = await Promise.all([
        fetchSourceOhlcv({
          spaceId,
          sourceDatasetId: task.source_dataset_id,
          instrumentId: id,
          frequency: task.frequency,
          startMs: window.startMs,
          endMs: window.endMs
        }),
        listReplayInstrumentEvents(replay.replay_id, {
          instrument_id: id,
          market: resolvedTask.market
        })
      ]);
      if (!req.isLatest()) return;

      let rawRows = initialViewRsp.rows ?? [];
      if (rawRows.length === 0) {
        Message.warning("回放区间已超出 K 线 View 保留范围");
        return;
      }

      let tableRows = timeSeriesRowsToTableRows(rawRows);
      const seriesTag = pickReplaySeriesTag(tableRows);
      const distinctTags = new Set(tableRows.map(row => row.seriesTag ?? ""));
      // 多序列源数据集触及单次行数上限时，按选定 series_tag 补查一次单序列完整窗口，避免不同序列瓜分 limit 配额。
      if (rawRows.length > MAX_KLINE_LIMIT && distinctTags.size > 1) {
        const singleSeriesRsp = await fetchSourceOhlcv({
          spaceId,
          sourceDatasetId: task.source_dataset_id,
          instrumentId: id,
          frequency: task.frequency,
          seriesTag,
          startMs: window.startMs,
          endMs: window.endMs
        });
        if (!req.isLatest()) return;
        rawRows = singleSeriesRsp.rows ?? [];
        if (rawRows.length === 0) {
          Message.warning("回放区间已超出 K 线 View 保留范围");
          return;
        }
        tableRows = timeSeriesRowsToTableRows(rawRows);
      }

      const hitLimit = rawRows.length > MAX_KLINE_LIMIT;
      const boundedTableRows = hitLimit ? tableRows.slice(0, MAX_KLINE_LIMIT) : tableRows;
      const rawKlineRecords = buildKlineChartRecords(boundedTableRows, id, seriesTag);
      const klineRecords = cutoffMs !== null ? rawKlineRecords.filter(r => r.timestamp < cutoffMs) : rawKlineRecords;
      if (klineRecords.length === 0) {
        Message.warning("源数据集缺少 open/high/low/close 字段，无法生成 K 线图");
        return;
      }

      const visibleEvents =
        cutoffMs !== null
          ? events.filter(ev => {
              const ms = toInstantMs(ev.bar_end_time);
              return ms !== null && ms <= cutoffMs;
            })
          : events;

      // 触及单次 5000 根行数上限时按已拉取末根时间戳收紧右边界，避免把未拉取尾部的清算事件误锚定到第 5000 根 K 线。
      let effectiveWindowEndMs = hitLimit ? klineRecords[klineRecords.length - 1].timestamp : window.endMs;
      if (cutoffMs !== null) {
        effectiveWindowEndMs = Math.min(effectiveWindowEndMs, cutoffMs);
      }
      const aligned = alignReplayEventsToKline(visibleEvents, klineRecords, { windowEndMs: effectiveWindowEndMs });
      subjectId.value = id;
      subtitle.value = replayMarketLabel(resolvedTask.market);
      freq.value = task.frequency;
      records.value = klineRecords;
      markers.value = aligned.markers;
      notice.value = buildReplayKlineNotice({
        truncated: window.truncated,
        hitLimit: !window.truncated && hitLimit,
        totalBars: window.totalBars,
        loadedBars: klineRecords.length,
        totalEvents: aligned.totalEvents,
        matchedEvents: aligned.matchedEvents,
        outOfRangeEvents: aligned.outOfRangeEvents
      });
      focusTimestamp.value = findFocusKlineTimestamp(klineRecords, focusBarEndTime);
      visible.value = true;
    } catch (error) {
      if (!req.isLatest()) return;
      if (isViewNotFoundError(error)) {
        Message.warning("回放区间已超出 K 线 View 保留范围");
        return;
      }
      reportError(error, "加载标的 K 线失败");
    } finally {
      if (req.isLatest()) {
        closeLoadingToast();
        loading.value = false;
        loadingKey.value = "";
      }
    }
  }

  function isLoadingTarget(instrumentId: string, rawMarket?: string): boolean {
    if (!loading.value || !loadingKey.value) return false;
    const resolved = resolveReplayMarketTask(options.selectedReplay(), rawMarket);
    return Boolean(resolved && loadingKey.value === `${instrumentId.trim()}|${resolved.market}`);
  }

  return {
    visible,
    loading,
    loadingKey,
    isLoadingTarget,
    subjectId,
    subtitle,
    freq,
    records,
    markers,
    notice,
    focusTimestamp,
    openInstrumentKline,
    reset
  };
}
