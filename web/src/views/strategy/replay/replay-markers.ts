import { marketColors } from "@/utils/market-colors";
import type { ReplayInstrumentAction, ReplayInstrumentEvent } from "@/api/strategy/types";
import { toInstantMs } from "@/utils/time-zone";
import type { KlineSignalMarker } from "@/views/data/view-browse/kline-markers";
import type { KlineChartRecord } from "@/views/data/view-browse/view-browse-utils";

export interface SignalActionMeta {
  label: string;
  position: "above" | "below";
  color: string;
}

/**
 * 策略回放单标的仓位变化动作的中文标签、相对 K 线的位置与配色：买入方向（开多、平空）用涨的颜色画在下方，
 * 卖出方向（平多、开空）用跌的颜色画在上方，与 K 线和表格同一套颜色。
 */
const SIGNAL_ACTIONS: Record<ReplayInstrumentAction, { label: string; side: "up" | "down"; color?: string }> = {
  open_long: { label: "开多", side: "up" },
  close_long: { label: "平多", side: "down" },
  open_short: { label: "开空", side: "down" },
  close_short: { label: "平空", side: "up" },
  reverse_long_to_short: { label: "反手空", side: "down", color: "#a855f7" },
  reverse_short_to_long: { label: "反手多", side: "up", color: "#a855f7" },
  liquidated: { label: "缺价清算", side: "down", color: "#f97316" }
};

export function signalActionMeta(action: string): SignalActionMeta {
  const meta = (SIGNAL_ACTIONS as Record<string, (typeof SIGNAL_ACTIONS)[ReplayInstrumentAction]>)[action];
  if (!meta) return { label: action || "信号", position: "above", color: "#60a5fa" };
  return {
    label: meta.label,
    position: meta.side === "up" ? "below" : "above",
    color: meta.color ?? marketColors()[meta.side]
  };
}

export interface AlignedReplaySignals {
  markers: KlineSignalMarker[];
  totalEvents: number;
  matchedEvents: number;
  outOfRangeEvents: number;
}

function inferMaxBarSpanMs(records: KlineChartRecord[]): number {
  const dayMs = 24 * 60 * 60 * 1000;
  let minGap = Number.POSITIVE_INFINITY;
  for (let i = 1; i < records.length; i += 1) {
    const gap = records[i].timestamp - records[i - 1].timestamp;
    if (gap > 0 && gap < minGap) minGap = gap;
  }
  return Number.isFinite(minGap) ? minGap : dayMs;
}

function findLatestBarBefore(records: KlineChartRecord[], boundMs: number): KlineChartRecord | undefined {
  let low = 0;
  let high = records.length - 1;
  let candidate = -1;
  while (low <= high) {
    const mid = (low + high) >> 1;
    if (records[mid].timestamp < boundMs) {
      candidate = mid;
      low = mid + 1;
    } else {
      high = mid - 1;
    }
  }
  return candidate >= 0 ? records[candidate] : undefined;
}

function findFallbackBar(records: KlineChartRecord[], barEndMs: number, maxSpanMs: number): KlineChartRecord | undefined {
  const bar = findLatestBarBefore(records, barEndMs);
  if (!bar) return undefined;
  return barEndMs - bar.timestamp <= maxSpanMs ? bar : undefined;
}

export interface AlignReplaySignalsOptions {
  /** 右开查询窗口 [startMs, windowEndMs) 的上界（毫秒），用于限制缺价清算事件回退锚定，避免把窗口外首根或未拉取尾部的清算错贴到窗口末根。 */
  windowEndMs?: number;
}

/**
 * 将回放单标的事件精确对齐到 K 线记录：
 * - 优先使用服务端按日历换算的 bar_start_time 精确命中；
 * - 缺省 bar_start_time 时按 bar_end_time 匹配紧邻前一根有效 K 线；
 * - 缺价清算（liquidated）因当期停牌/下架通常没有 K 线，未精确命中且处于已加载窗口内时，回退锚定到清算前最后一根有效 K 线（与持仓簿按最后价清算口径一致）；
 * - 同根 K 线上下两侧（above / below）互不覆盖。
 */
export function alignReplayEventsToKline(
  events: ReplayInstrumentEvent[],
  records: KlineChartRecord[],
  options: AlignReplaySignalsOptions = {}
): AlignedReplaySignals {
  if (!events.length || !records.length) {
    return { markers: [], totalEvents: events.length, matchedEvents: 0, outOfRangeEvents: events.length };
  }
  const byTimestamp = new Map<number, KlineChartRecord>();
  for (const bar of records) {
    byTimestamp.set(bar.timestamp, bar);
  }
  const firstRecordTs = records[0].timestamp;
  const maxSpanMs = inferMaxBarSpanMs(records);
  const bySlot = new Map<string, KlineSignalMarker>();
  let matchedEvents = 0;
  let outOfRangeEvents = 0;

  for (const event of events) {
    const startMs = toInstantMs(event.bar_start_time);
    const endMs = toInstantMs(event.bar_end_time);
    let bar: KlineChartRecord | undefined;
    let anchoredFallback = false;

    if (startMs !== null) {
      bar = byTimestamp.get(startMs);
    } else if (endMs !== null) {
      bar = findFallbackBar(records, endMs, maxSpanMs);
    }

    if (!bar && event.action === "liquidated") {
      const anchorBoundMs = startMs ?? endMs;
      const withinWindowEnd =
        options.windowEndMs === undefined ||
        (startMs !== null ? startMs < options.windowEndMs : endMs !== null && endMs <= options.windowEndMs);
      if (anchorBoundMs !== null && anchorBoundMs > firstRecordTs && withinWindowEnd) {
        bar = findLatestBarBefore(records, anchorBoundMs);
        anchoredFallback = Boolean(bar);
      }
    }

    if (!bar) {
      outOfRangeEvents += 1;
      continue;
    }
    matchedEvents += 1;
    const meta = signalActionMeta(event.action);
    const value = meta.position === "below" ? bar.low : bar.high;
    const detail = anchoredFallback
      ? `${meta.label}（停牌/缺K线，按最后有效K线锚定，${event.prev_quantity} → ${event.quantity}）`
      : `${meta.label} (${event.prev_quantity} → ${event.quantity})`;
    const slotKey = `${bar.timestamp}|${meta.position}`;
    const existing = bySlot.get(slotKey);
    if (existing) {
      bySlot.set(slotKey, {
        ...existing,
        label: existing.label.includes(meta.label) ? existing.label : `${existing.label}/${meta.label}`,
        detail: [existing.detail, detail].filter(Boolean).join("；")
      });
    } else {
      bySlot.set(slotKey, {
        timestamp: bar.timestamp,
        label: meta.label,
        action: event.action,
        position: meta.position,
        color: meta.color,
        value,
        detail
      });
    }
  }

  const markers = Array.from(bySlot.values()).sort(
    (a, b) => a.timestamp - b.timestamp || (a.position === b.position ? 0 : a.position === "below" ? -1 : 1)
  );
  return { markers, totalEvents: events.length, matchedEvents, outOfRangeEvents };
}
