// 规范频率，与 packages/frequency 保持一致：由语法定义，而不是一张枚举。
// 日内周期写成 "<N>m" 或 "<N>h" 且必须能整除一天；"30s"、"1d"、"1w"、"1mo" 是固定写法。
// 同一个周期只有一种规范写法（60m → 1h、1440m → 1d），别名只在输入边界归一。

/** 标准档：下拉候选与快捷项；其他整除一天的周期（如 45m、2h）同样合法。 */
export const STANDARD_FREQUENCIES = ["30s", "1m", "5m", "15m", "30m", "1h", "4h", "1d", "1w", "1mo"] as const;

export type StandardFrequency = (typeof STANDARD_FREQUENCIES)[number];

const MINUTES_PER_DAY = 24 * 60;

// "1M" 是月（交易所惯例），"1m" 是分钟；45M 这类大写 M 不是合法写法。
const FIXED_ALIASES: Record<string, string> = {
  "30S": "30s",
  "1D": "1d",
  "1W": "1w",
  "1M": "1mo",
  "1MO": "1mo",
  "1Mo": "1mo"
};

function fromMinutes(minutes: number): string {
  if (minutes === MINUTES_PER_DAY) return "1d";
  if (minutes % 60 === 0) return `${minutes / 60}h`;
  return `${minutes}m`;
}

/** 解析日内写法 "<N>m" / "<N>h" / "<N>H"，返回规范值；不是整除一天的合法写法时返回 undefined。 */
function parseIntraday(value: string): string | undefined {
  const match = /^([1-9][0-9]{0,4})(m|h|H)$/.exec(value);
  if (!match) return undefined;
  const number = Number(match[1]);
  const minutes = match[2] === "m" ? number : number * 60;
  if (minutes <= 0 || minutes > MINUTES_PER_DAY || MINUTES_PER_DAY % minutes !== 0) return undefined;
  return fromMinutes(minutes);
}

/** 返回 value 的规范频率；不是合法频率时返回 undefined。 */
export function parseFrequency(value: string): string | undefined {
  const trimmed = value.trim();
  if (FIXED_ALIASES[trimmed]) return FIXED_ALIASES[trimmed];
  if (trimmed === "30s" || trimmed === "1d" || trimmed === "1w" || trimmed === "1mo") return trimmed;
  return parseIntraday(trimmed);
}

/** value 已经是合法频率的唯一规范写法。 */
export function isCanonicalFrequency(value: string): boolean {
  return parseFrequency(value) === value;
}

/** 返回 value 的规范频率；不是合法频率时返回去掉空白的原值，交给校验去拒绝。 */
export function normalizeFrequency(value: string): string {
  const trimmed = value.trim();
  return parseFrequency(trimmed) ?? trimmed;
}

/** 规范频率的时长（分钟）；月线、周线、秒级与非法值返回 0。 */
export function frequencyMinutes(value: string): number {
  const canonical = parseFrequency(value);
  if (!canonical || canonical === "30s" || canonical === "1w" || canonical === "1mo") return 0;
  if (canonical === "1d") return MINUTES_PER_DAY;
  const number = Number(canonical.slice(0, -1));
  return canonical.endsWith("h") ? number * 60 : number;
}

/** 解析后的 K 线周期（可选携带日内整分钟起点偏移）。 */
export interface ParsedBar {
  /** 规范基础频率（如 "1h"、"4h"、"1d"、"1w"、"1mo"、"30s"）。 */
  base: string;
  /** 起点偏移分钟数；无偏移时为 0。 */
  offsetMinutes: number;
  /** 唯一规范写法（如 "1h@15m"、"4h@2h"、"1h"）。 */
  canonical: string;
}

function formatOffsetMinutes(minutes: number): string {
  return minutes % 60 === 0 ? `${minutes / 60}h` : `${minutes}m`;
}

/** 解析普通频率或偏移周期（"<周期>@<偏移>"），按规范归一并校验；非法时返回 undefined。 */
export function parseBar(value: string): ParsedBar | undefined {
  const trimmed = value.trim();
  const atIndex = trimmed.indexOf("@");
  if (atIndex === -1) {
    const base = parseFrequency(trimmed);
    if (!base) return undefined;
    return { base, offsetMinutes: 0, canonical: base };
  }
  const baseRaw = trimmed.slice(0, atIndex);
  const offsetRaw = trimmed.slice(atIndex + 1);
  if (!baseRaw || !offsetRaw || baseRaw !== baseRaw.trim() || offsetRaw !== offsetRaw.trim()) {
    return undefined;
  }
  const base = parseFrequency(baseRaw);
  if (!base) return undefined;
  const baseMinutes = frequencyMinutes(base);
  // 仅允许日内整分钟周期（1m～12h）携带偏移；30s / 1d / 1w / 1mo 均不支持。
  if (baseMinutes <= 0 || baseMinutes >= MINUTES_PER_DAY) return undefined;

  const match = /^(0|[1-9][0-9]{0,4})(m|h|H)$/.exec(offsetRaw);
  if (!match) return undefined;
  const number = Number(match[1]);
  const offsetMinutes = match[2] === "m" ? number : number * 60;
  if (offsetMinutes < 0 || offsetMinutes >= baseMinutes) return undefined;

  if (offsetMinutes === 0) {
    return { base, offsetMinutes: 0, canonical: base };
  }
  return {
    base,
    offsetMinutes,
    canonical: `${base}@${formatOffsetMinutes(offsetMinutes)}`
  };
}

/** value 已经是合法频率（或带偏移频率）的唯一规范写法。 */
export function isCanonicalBar(value: string): boolean {
  return parseBar(value)?.canonical === value;
}

/** 控制台展示用频率文案：有偏移显示 "<基础周期>（偏移 <规范偏移>）"（如 "1h（偏移 15m）"、"4h（偏移 2h）"），无偏移返回规范基础频率，非法值原样去空白返回。 */
export function formatBar(value: string): string {
  const parsed = parseBar(value);
  if (!parsed) return value.trim();
  if (parsed.offsetMinutes === 0) return parsed.base;
  return `${parsed.base}（偏移 ${formatOffsetMinutes(parsed.offsetMinutes)}）`;
}

/** 周期（或带偏移周期）的基础周期时长（秒）；月线无固定长度与非法值返回 0。 */
export function barSeconds(value: string): number {
  const parsed = parseBar(value);
  if (!parsed) return 0;
  if (parsed.base === "30s") return 30;
  if (parsed.base === "1w") return 7 * MINUTES_PER_DAY * 60;
  if (parsed.base === "1mo") return 0;
  return frequencyMinutes(parsed.base) * 60;
}
