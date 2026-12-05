import type { LogFilter, LogHitsReq, LogHitsRsp, LogLevel, LogOrder, LogQueryReq, LogRow } from "@/api/logcenter";
import { toInstantMs } from "@/utils/time-zone";

// 程序日志页签的纯逻辑：条件拼装、时间窗口、柱状图、翻页与实时追加。页面只管请求和展示，这里的函数都可以单测。

// ---------- 级别与展示 ----------

export const LEVEL_OPTIONS: { value: LogLevel; label: string }[] = [
  { value: "fatal", label: "致命" },
  { value: "error", label: "错误" },
  { value: "warn", label: "警告" },
  { value: "info", label: "信息" }
];

/** 级别的中文；不认识的原样显示。 */
export function levelLabel(level?: string): string {
  return LEVEL_OPTIONS.find(item => item.value === level)?.label ?? (level || "--");
}

/** 级别的文字颜色：错误和致命标红，警告标橙，其余不强调。 */
export function levelTone(level?: string): "error" | "warn" | "info" {
  if (level === "error" || level === "fatal") return "error";
  return level === "warn" ? "warn" : "info";
}

/** 正文的第一行（列表里只显示一行，完整内容在详情里）。 */
export function firstLine(message?: string): string {
  return (message ?? "").split("\n", 1)[0];
}

/** 字段按键名排序，便于对比两条日志。 */
export function fieldEntries(row: LogRow): Array<[string, string]> {
  return Object.entries(row.fields ?? {}).sort(([a], [b]) => a.localeCompare(b));
}

/** 流：组件@主机。 */
export function streamLabel(row: LogRow): string {
  return `${row.component || "--"}@${row.host || "--"}`;
}

// ---------- 时间范围 ----------

export type LogRange = "15m" | "1h" | "6h" | "1d" | "7d";

const MINUTE_MS = 60_000;
const RANGE_MS: Record<LogRange, number> = {
  "15m": 15 * MINUTE_MS,
  "1h": 60 * MINUTE_MS,
  "6h": 6 * 60 * MINUTE_MS,
  "1d": 24 * 60 * MINUTE_MS,
  "7d": 7 * 24 * 60 * MINUTE_MS
};

export const RANGE_OPTIONS: { value: LogRange; label: string }[] = [
  { value: "15m", label: "最近 15 分钟" },
  { value: "1h", label: "最近 1 小时" },
  { value: "6h", label: "最近 6 小时" },
  { value: "1d", label: "最近 1 天" },
  { value: "7d", label: "最近 7 天" }
];

/** 一段时间窗口（毫秒，含起点、不含终点）。 */
export interface LogWindow {
  startMs: number;
  endMs: number;
}

/** 预设范围对应的窗口：到 endMs（不含）为止往前推这么长。 */
export function rangeWindow(range: LogRange, endMs: number): LogWindow {
  return { startMs: endMs - RANGE_MS[range], endMs };
}

/** “前后日志”看同一条流前后各 1 分钟；按追踪号查看前后各 1 小时。 */
export const CONTEXT_MINUTES = 1;
export const TRACE_MINUTES = 60;

/** 某个时刻前后各 minutes 分钟的窗口，这一刻本身在窗口内；时间无效时为 null。 */
export function aroundWindow(at: string | number | undefined, minutes: number): LogWindow | null {
  const ms = toInstantMs(at);
  if (ms === null) return null;
  return { startMs: ms - minutes * MINUTE_MS, endMs: ms + minutes * MINUTE_MS + 1 };
}

/** 窗口换成接口的时间范围（毫秒数字字符串）。 */
export function spanOf(window: LogWindow): { start_at: string; end_at: string } {
  return { start_at: String(window.startMs), end_at: String(window.endMs) };
}

/** 一次查询同时发出的 Query 与 Hits：条件和时间范围用同一份，柱状图和列表对得上。 */
export function searchRequests(
  filter: LogFilter,
  window: LogWindow,
  order: LogOrder,
  limit: number
): { query: LogQueryReq; hits: LogHitsReq } {
  return { query: { ...spanOf(window), filter, limit, order }, hits: { ...spanOf(window), filter } };
}

// ---------- 条件 ----------

/** 条件表单。字段等于写成空白分隔的“键=值”，值里不能有空白。 */
export interface LogForm {
  components: string[];
  hosts: string[];
  levels: LogLevel[];
  important: boolean;
  keyword: string;
  caller: string;
  event: string;
  traceId: string;
  fields: string;
}

/** 打开页面时的条件：默认只看错误与关键事件。 */
export function defaultForm(): LogForm {
  return { components: [], hosts: [], levels: [], important: true, keyword: "", caller: "", event: "", traceId: "", fields: "" };
}

/** 只看一条流或一个追踪号时用的空条件：关掉“只看错误与关键事件”，免得把上下文筛掉。 */
export function blankForm(): LogForm {
  return { ...defaultForm(), important: false };
}

/** 解析“键=值 键=值”。键不能为空；同一个键写两次以后一次为准。 */
export function parseFields(text: string): { fields: Record<string, string>; error?: string } {
  const fields: Record<string, string> = {};
  for (const item of text.split(/\s+/).filter(Boolean)) {
    const at = item.indexOf("=");
    if (at <= 0) return { fields: {}, error: `字段条件“${item}”要写成 键=值` };
    fields[item.slice(0, at)] = item.slice(at + 1);
  }
  return { fields };
}

/** 表单换成接口的结构化条件：去掉首尾空白，空的条件不带。 */
export function buildFilter(form: LogForm): { filter: LogFilter; error?: string } {
  const parsed = parseFields(form.fields);
  if (parsed.error) return { filter: {}, error: parsed.error };
  const filter: LogFilter = {};
  const list = (values: string[]) => [...new Set(values.map(value => value.trim()).filter(Boolean))];
  const components = list(form.components);
  const hosts = list(form.hosts);
  if (components.length) filter.components = components;
  if (hosts.length) filter.hosts = hosts;
  if (form.levels.length) filter.levels = [...new Set(form.levels)];
  if (form.important) filter.important = true;
  const text: Array<[keyof LogFilter, string]> = [
    ["keyword", form.keyword],
    ["caller", form.caller],
    ["event", form.event],
    ["trace_id", form.traceId]
  ];
  for (const [key, value] of text) if (value.trim()) (filter as Record<string, unknown>)[key] = value.trim();
  if (Object.keys(parsed.fields).length) filter.fields = parsed.fields;
  return { filter };
}

// ---------- 柱状图 ----------

/** 一根柱子：error 含 fatal。 */
export interface LogBar extends LogWindow {
  error: number;
  warn: number;
  info: number;
}

/** 把 Hits 的桶换成柱子，首尾两根裁到窗口内：点柱子时查的就是柱子统计的那一段。 */
export function hitBars(rsp: LogHitsRsp | undefined, window: LogWindow): LogBar[] {
  const step = Number(rsp?.step ?? 0);
  if (!(step > 0)) return [];
  const bars: LogBar[] = [];
  for (const bucket of rsp?.buckets ?? []) {
    const at = toInstantMs(bucket.start_at);
    if (at === null) continue;
    const startMs = Math.max(at, window.startMs);
    const endMs = Math.min(at + step, window.endMs);
    if (startMs >= endMs) continue;
    bars.push({
      startMs,
      endMs,
      error: count(bucket.error) + count(bucket.fatal),
      warn: count(bucket.warn),
      info: count(bucket.info)
    });
  }
  return bars;
}

function count(value: number | string | undefined): number {
  const n = Number(value ?? 0);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

export function barTotal(bar: LogBar): number {
  return bar.error + bar.warn + bar.info;
}

/** 柱子里最大的条数（至少为 1，免得除以 0）。 */
export function barsPeak(bars: LogBar[]): number {
  return Math.max(1, ...bars.map(barTotal));
}

// ---------- 翻页与实时 ----------

/** 列表最多保留的行数：实时模式一直往顶部追加，超出时从底部丢掉最旧的。 */
export const MAX_ROWS = 2000;

/** 实时模式只取这么久以前的日志：各组件攒批最长 2 秒、日志中心每秒落盘，给晚到的留出时间，免得游标越过它们。 */
export const LIVE_LAG_MS = 5_000;

/** 列表底部接上下一页，按游标去重。 */
export function appendPage(rows: LogRow[], page: LogRow[] | undefined): LogRow[] {
  const seen = new Set(rows.map(row => row.cursor));
  return [...rows, ...(page ?? []).filter(row => !seen.has(row.cursor))];
}

/**
 * “加载更多”返回的一页接到列表底部。requestedAfter 是发请求时最后一行的游标：返回前底部变过（实时模式丢了底部的行）时
 * 返回 null，这一页作废，因为它接在已经丢掉的那一行之后，接上去中间会少一段；再点一次按新的底部取。
 */
export function appendAfter(rows: LogRow[], requestedAfter: string, page: LogRow[] | undefined): LogRow[] | null {
  if (rows[rows.length - 1]?.cursor !== requestedAfter) return null;
  return appendPage(rows, page);
}

/**
 * 实时模式取到的行（按时间正序）倒过来插到顶部，按游标去重；超过 max 时丢掉底部最旧的，trimmed 表示丢过。
 */
export function prependLive(
  rows: LogRow[],
  incoming: LogRow[] | undefined,
  max = MAX_ROWS
): { rows: LogRow[]; trimmed: boolean } {
  const seen = new Set(rows.map(row => row.cursor));
  const fresh: LogRow[] = [];
  for (const row of incoming ?? []) {
    if (seen.has(row.cursor)) continue;
    seen.add(row.cursor);
    fresh.push(row);
  }
  const merged = [...fresh.reverse(), ...rows];
  return merged.length > max ? { rows: merged.slice(0, max), trimmed: true } : { rows: merged, trimmed: false };
}

/**
 * 实时请求成功后把列表的窗口终点推到这次请求的终点。列表里的行因此都落在窗口内：丢过底部的行之后，
 * “加载更早”从底部接着倒序取时，服务端不会把范围截在打开实时那一刻的旧终点上，跳过旧终点到底部之间的行。
 */
export function extendWindow(window: LogWindow, endMs: number): LogWindow {
  return endMs > window.endMs ? { startMs: window.startMs, endMs } : window;
}

/**
 * 实时模式下一次请求的范围：从列表最新一行（它的游标之后）或窗口起点开始，到 nowMs − LIVE_LAG_MS 为止；
 * 范围为空（最新一行比这还新）时返回 null，这一轮不请求。
 */
export function liveRange(newest: LogRow | undefined, windowStartMs: number, nowMs: number): LogWindow | null {
  const startMs = toInstantMs(newest?.logged_at) ?? windowStartMs;
  const endMs = nowMs - LIVE_LAG_MS;
  return endMs > startMs ? { startMs, endMs } : null;
}
