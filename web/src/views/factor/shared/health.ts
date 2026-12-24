import { formatBarKey } from "@/utils/bar-time";
import type { FactorTask, TaskRunSummary } from "@/api/factor/types";
import { taskStatusTag } from "./status";
import { durationText } from "@/utils/duration";
import { barSeconds } from "@/utils/frequency";
import { hasInt64 } from "@/utils/int64";

export type TaskHealthKey = "pending" | "deleting" | "disabled" | "idle" | "failed" | "degraded" | "lagging" | "ok";

export interface TaskHealth {
  key: TaskHealthKey;
  label: string;
  color: string;
}

/** 频率或带偏移频率（如 1m、4h、1h@15m、1d）的基础周期秒数；月线或无法解析返回 0。 */
export function freqSeconds(freq: string) {
  return barSeconds(freq);
}

/** 落后几根已收盘 K 线及时的结果才判定为滞后：落后 1 根属于“刚收盘、正在计算”，不算问题。 */
const LAG_TOLERANCE_BARS = 2;

export interface BarLag {
  /** 落后的已收盘 K 线根数；0 表示已追平。 */
  bars: number;
  /** 落后的秒数（根数 × 周期）。 */
  seconds: number;
}

/**
 * 引擎汇总里的落后量。lag_seconds 由引擎按市场时钟算好：落后的已收盘 K 线根数 × 周期（收盘后的计算宽限、
 * A 股的午休、隔夜与周末都已扣除），这里只换算成根数，不依赖浏览器时钟，也不按 7×24 小时推算。
 */
export function runBarLag(freq: string, lastRun?: Pick<TaskRunSummary, "last_period_time" | "lag_seconds">): BarLag {
  const period = freqSeconds(freq);
  const lag = Number(lastRun?.lag_seconds);
  if (period <= 0 || !hasInt64(lastRun?.last_period_time) || !Number.isFinite(lag)) return { bars: 0, seconds: 0 };
  const bars = Math.max(0, Math.round(lag / period));
  return { bars, seconds: bars * period };
}

/** 展示用文案：已追平，或“落后 N 根（X 分钟）”；还没有周期时为空。 */
export function barLagText(freq: string, lastRun?: Pick<TaskRunSummary, "last_period_time" | "lag_seconds">): string {
  if (!hasInt64(lastRun?.last_period_time)) return "";
  const { bars, seconds } = runBarLag(freq, lastRun);
  return bars === 0 ? "已追平" : `落后 ${bars} 根（${durationText(seconds)}）`;
}

export function taskHealth(set: Pick<FactorTask, "status" | "frequency">, lastRun?: TaskRunSummary): TaskHealth {
  if (set.status === "pending" || set.status === "disabled") {
    const tag = taskStatusTag(set.status);
    return { key: set.status, ...tag };
  }
  if (!lastRun || !hasInt64(lastRun.last_period_time)) return { key: "idle", label: "暂无周期", color: "gray" };
  if (lastRun.last_status === "failed") return { key: "failed", label: "失败", color: "red" };
  if (lastRun.last_status === "degraded") return { key: "degraded", label: "降级", color: "orange" };
  if (runBarLag(set.frequency, lastRun).bars >= LAG_TOLERANCE_BARS) return { key: "lagging", label: "滞后", color: "red" };
  return { key: "ok", label: "正常", color: "green" };
}

/** 因子周期（K 线行键，Unix 秒）：日线及以上只写交易日期，其余按空间时区带后缀显示。 */
export function formatPeriod(raw: number | string | undefined, freq: string, zone: string) {
  const unixSeconds = Number(raw);
  return unixSeconds ? formatBarKey(unixSeconds * 1000, freq, zone) : "-";
}
