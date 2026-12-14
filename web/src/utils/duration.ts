/** 时长的展示与解析：全站唯一的一份时长写法。 */

const MINUTE = 60;
const HOUR = 3600;
const DAY = 86400;

/** int64 秒数在 ProtoJSON 里是字符串：统一转成非负整数秒，缺省或无效时为 null。 */
export function toSeconds(raw?: number | string | null): number | null {
  if (raw === undefined || raw === null || (typeof raw === "string" && raw.trim() === "")) return null;
  const value = Number(raw);
  return Number.isFinite(value) ? Math.max(0, Math.floor(value)) : null;
}

/**
 * 时长的中文写法，最多两级单位：45 秒、2 分钟、2 分 13 秒、1 小时 16 分、2 天 3 小时。
 * 接受数字或数字字符串（ProtoJSON 的 int64）；缺省或无效时写 “—”。
 */
export function durationText(raw?: number | string | null): string {
  if (raw === undefined || raw === null || (typeof raw === "string" && raw.trim() === "")) return "—";
  const value = Number(raw);
  if (!Number.isFinite(value)) return "—";
  const s = Math.max(0, Math.round(value));
  if (s < MINUTE) return `${s} 秒`;
  if (s < HOUR) {
    const seconds = s % MINUTE;
    return seconds ? `${Math.floor(s / MINUTE)} 分 ${seconds} 秒` : `${Math.floor(s / MINUTE)} 分钟`;
  }
  if (s < DAY) {
    const minutes = Math.floor((s % HOUR) / MINUTE);
    return `${Math.floor(s / HOUR)} 小时${minutes ? ` ${minutes} 分` : ""}`;
  }
  const hours = Math.floor((s % DAY) / HOUR);
  return `${Math.floor(s / DAY)} 天${hours ? ` ${hours} 小时` : ""}`;
}
