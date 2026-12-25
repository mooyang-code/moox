import { parseBar } from "@/utils/frequency";
import { formatInstant, marketTime, msToWallClock, toInstantMs } from "@/utils/time-zone";

/** 周期是一天及以上（1d、1w、1mo）。 */
export function isDailyBar(freq: string | undefined): boolean {
  return ["1d", "1w", "1mo"].includes(parseBar(freq || "")?.base ?? "");
}

/** K 线行键的显示时区：一天及以上的行键是交易日期的 UTC 零点，只表示日期，不能换算成当地时间。 */
export function barKeyZone(freq: string | undefined, zone: string): string {
  return isDailyBar(freq) ? "UTC" : zone;
}

/** K 线行键（data_time）的文字：一天及以上只写日期，其余按 zone 写时间。 */
export function formatBarKey(
  value: string | number | null | undefined,
  freq: string | undefined,
  zone: string,
  precision?: "minute"
): string {
  const ms = toInstantMs(value);
  if (ms === null) return "—";
  return isDailyBar(freq) ? msToWallClock(ms, "UTC", "date") : formatInstant(ms, zone, precision);
}

/** 同 formatBarKey 的短写法：一天及以上写月-日，其余当天只写时分。 */
export function shortBarKey(
  value: string | number | null | undefined,
  freq: string | undefined,
  zone: string | undefined,
  nowMs: number
) {
  const ms = toInstantMs(value);
  if (ms === null) return "—";
  return isDailyBar(freq) ? msToWallClock(ms, "UTC", "date").slice(5) : marketTime(ms, zone, nowMs);
}
