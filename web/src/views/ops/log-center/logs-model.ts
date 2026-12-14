import type {
  LogCondition,
  LogFacetsReq,
  LogFacetsRsp,
  LogFilter,
  LogHitsReq,
  LogHitsRsp,
  LogLevel,
  LogOrder,
  LogQueryReq,
  LogQueryRsp,
  LogRow
} from "@/api/logcenter";
import { toInstantMs } from "@/utils/time-zone";

// 程序日志页签的纯逻辑：条件拼装、LogsQL 文本处理、字段侧栏、时间窗口、柱状图、翻页与实时追加。
// 页面只管请求和展示，这里的函数都可以单测。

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

/** 列表“消息”一列：正文第一行；没有正文时（如 LogsQL 用 fields 只取了几个字段）列出其余字段。 */
export function rowSummary(row: LogRow): string {
  return (
    firstLine(row.message) ||
    fieldEntries(row)
      .map(([key, value]) => `${key}=${value}`)
      .join(" ")
  );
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

/** “前后日志”看同一条流前后各 1 分钟；按链路号查看前后各 1 小时。 */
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

/**
 * 一次查询同时发出的 Query、Hits 与 Facets：条件和时间范围用同一份，柱状图、字段侧栏和列表对得上
 * （LogsQL 带管道时 Hits 与 Facets 只按过滤部分统计，由服务端处理）。
 */
export function searchRequests(
  condition: LogCondition,
  window: LogWindow,
  order: LogOrder,
  limit: number
): { query: LogQueryReq; hits: LogHitsReq; facets: LogFacetsReq } {
  const span = spanOf(window);
  return {
    query: { ...span, ...condition, limit, order },
    hits: { ...span, ...condition },
    facets: { ...span, ...condition }
  };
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

/** 只看一条流或一个链路号时用的空条件：关掉“只看错误与关键事件”，免得把上下文筛掉。 */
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

// ---------- LogsQL ----------

/** 条件模式用表单，LogsQL 模式直接写 LogsQL。条件模式可以带着等价的文本切到 LogsQL 模式，反过来不行。 */
export type LogMode = "form" | "logsql";

/**
 * 当前模式下发出的条件与翻页方式：条件模式按表单拼结构化条件，LogsQL 模式原样用输入的文本（只去首尾空白），
 * 空文本查全部。两种条件只带一种：两个都给会被拒。
 */
export function searchCondition(
  mode: LogMode,
  form: LogForm,
  text: string
): { condition: LogCondition; paged: boolean; error?: string } {
  if (mode === "logsql") {
    const logsql = text.trim();
    return { condition: logsql ? { logsql } : {}, paged: isPagedLogsQL(logsql) };
  }
  const built = buildFilter(form);
  return built.error ? { condition: {}, paged: true, error: built.error } : { condition: { filter: built.filter }, paged: true };
}

/** 从 start 处的引号起找到与它配对的引号：双引号、单引号里反斜杠转义下一个字符，反引号里不转义。没有配对时到结尾。 */
function closingQuote(text: string, start: number): number {
  const quote = text[start];
  for (let i = start + 1; i < text.length; i++) {
    if (quote !== "`" && text[i] === "\\") {
      i++;
      continue;
    }
    if (text[i] === quote) return i;
  }
  return text.length;
}

/**
 * 扫一遍 LogsQL：pipes 是引号外、括号外的管道符“|”的位置；topOr 表示过滤部分（第一个管道符之前）的最外层有 OR
 * （不分大小写）；comment 表示过滤部分里有注释。注释与服务端词法一致：引号外的 `#` 到行尾（`#` 不是词字符，紧贴词后也算）。
 * 不做完整解析，写错的文本交给服务端报错。
 */
function scanLogsQL(text: string): { pipes: number[]; topOr: boolean; comment: boolean } {
  const pipes: number[] = [];
  let depth = 0;
  let word = "";
  let topOr = false;
  let comment = false;
  const endWord = () => {
    if (depth === 0 && !pipes.length && word.toLowerCase() === "or") topOr = true;
    word = "";
  };
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (ch === "#") {
      endWord();
      if (!pipes.length) comment = true;
      const eol = text.indexOf("\n", i);
      i = eol < 0 ? text.length : eol - 1;
    } else if (ch === '"' || ch === "'" || ch === "`") {
      endWord();
      i = closingQuote(text, i);
    } else if (/\s/.test(ch) || "(){}|".includes(ch)) {
      endWord();
      if (ch === "(" || ch === "{") depth++;
      else if (ch === ")" || ch === "}") depth = Math.max(0, depth - 1);
      else if (ch === "|" && depth === 0) pipes.push(i);
    } else {
      word += ch;
    }
  }
  endWord();
  return { pipes, topOr, comment };
}

/** 拆成过滤部分与各个管道（都去掉首尾空白）。 */
export function splitLogsQL(text: string): { filter: string; pipes: string[] } {
  const { pipes } = scanLogsQL(text);
  const bounds = [...pipes, text.length];
  return {
    filter: text.slice(0, bounds[0]).trim(),
    pipes: pipes.map((at, i) => text.slice(at + 1, bounds[i + 1]).trim())
  };
}

/**
 * 是否按游标翻页：只有纯过滤（可以带 fields 管道，keep 是它的别名）的查询翻页；带其他任何管道都一次返回全部结果，
 * 不能带游标，所以也不能“加载更多”和实时追加（日志中心第二期计划 B.4）。
 */
export function isPagedLogsQL(text: string): boolean {
  return splitLogsQL(text).pipes.every(pipe => /^(fields|keep)(\s|$)/i.test(pipe));
}

/**
 * 去掉结构化条件编译出的 LogsQL 文本开头的时间范围 `_time:[…)`：切到 LogsQL 模式后时间范围仍由上面的选择给出，
 * 留着它会和新选的范围取交集。剩下为空时是 `*`（全部）。
 */
export function stripTimeRange(text: string): string {
  return text.replace(/^\s*_time:\[[^\])]*[\])]\s*/, "").trim() || "*";
}

/** 侧栏点选拼出的条件：`字段:="值"`，排除时前面加 `-`。值一律加引号，免得撞上保留字或带特殊字符。 */
export function facetClause(field: string, value: string, exclude: boolean): string {
  return `${exclude ? "-" : ""}${field}:=${JSON.stringify(value)}`;
}

/**
 * 把一个条件追加到 LogsQL 过滤部分的末尾（第一个管道之前），与原条件是 AND：
 * 原过滤部分为空或是 `*` 时直接换成这个条件；最外层有 OR 时先整体加括号，免得新条件只和最后一项连在一起。
 * 过滤部分里有注释（`#` 到行尾）时换行再接，免得新条件和后面的管道落进注释里。
 */
export function appendClause(text: string, clause: string): string {
  const { pipes, topOr, comment } = scanLogsQL(text);
  const cut = pipes[0] ?? text.length;
  const filter = text.slice(0, cut).trim();
  const rest = text.slice(cut).trim();
  const sep = comment ? "\n" : " ";
  const merged = !filter || filter === "*" ? clause : `${topOr ? `(${filter}${comment ? "\n" : ""})` : filter}${sep}${clause}`;
  return rest ? `${merged} ${rest}` : merged;
}

// ---------- 字段侧栏 ----------

/** 侧栏里的字段，顺序同 Facets 的返回。 */
export const FACET_FIELDS = [
  { field: "component", label: "组件" },
  { field: "host", label: "主机" },
  { field: "level", label: "级别" },
  { field: "caller", label: "调用位置" },
  { field: "event", label: "事件名" }
] as const;

export type FacetField = (typeof FACET_FIELDS)[number]["field"];

export interface FacetGroup {
  field: FacetField;
  label: string;
  values: Array<{ value: string; hits: number }>;
}

/** Facets 的结果按侧栏的字段顺序排好，条数换成数字；没有返回的字段是空列表。 */
export function facetGroups(rsp: LogFacetsRsp | undefined): FacetGroup[] {
  return FACET_FIELDS.map(({ field, label }) => {
    const facet = rsp?.facets?.find(item => item.field === field);
    const values = (facet?.values ?? [])
      .filter(item => item.value)
      .map(item => ({ value: item.value as string, hits: count(item.hits) }));
    return { field, label, values };
  });
}

/**
 * 条件模式下“加为条件”：填进对应的表单项。侧栏的取值都在当前条件之内，所以多选项（组件、主机、级别）换成只选这一个，
 * 才是在当前结果里收窄；调用位置、事件名直接填进输入框（调用位置按子串匹配，填完整值也对）。
 */
export function applyFacetToForm(form: LogForm, field: FacetField, value: string): LogForm {
  switch (field) {
    case "component":
      return { ...form, components: [value] };
    case "host":
      return { ...form, hosts: [value] };
    case "level":
      return LEVEL_OPTIONS.some(item => item.value === value) ? { ...form, levels: [value as LogLevel] } : form;
    case "caller":
      return { ...form, caller: value };
    case "event":
      return { ...form, event: value };
  }
}

// ---------- 统计结果 ----------

/** 统计结果表：列名与各行的值，每行补齐或截到列数。没有列时不是统计结果。 */
export function statsTable(rsp: LogQueryRsp | undefined): { columns: string[]; rows: string[][] } {
  const columns = rsp?.columns ?? [];
  if (!columns.length) return { columns: [], rows: [] };
  return { columns, rows: (rsp?.table ?? []).map(row => columns.map((_, i) => row.values?.[i] ?? "")) };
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

/** 实时模式下的扫描水位：下次从 [fromMs, nowMs - LIVE_LAG_MS) 中 cursor 之后按时间正序取。 */
export interface LiveCursor {
  fromMs: number;
  cursor?: string;
}

/**
 * 实时模式下一次请求的范围：从上次推进到的扫描起点起，到现在减去等待时间为止；范围为空时不请求。
 */
export function liveRange(fromMs: number, nowMs: number): LogWindow | null {
  const endMs = nowMs - LIVE_LAG_MS;
  return endMs > fromMs ? { startMs: fromMs, endMs } : null;
}

/**
 * 实时请求返回一页后推进扫描水位（对齐 CLI logs tail）：
 * - !page.has_more 时 [span.startMs, span.endMs) 已全部取完（即使返回 0 行），将起点推到 span.endMs 并清空旧游标，
 *   避免无新匹配行时反复重扫历史区间；
 * - page.has_more === true 时还有未取完的日志，绝不推进到 span.endMs 跳过未取完的日志，改按本页最后一行（正序最新）续扫。
 */
export function advanceLiveCursor(
  current: LiveCursor,
  span: LogWindow,
  page: Pick<LogQueryRsp, "rows" | "has_more" | "next_cursor">
): { cursor: LiveCursor; windowEndMs: number } {
  if (!page.has_more) {
    return { cursor: { fromMs: span.endMs }, windowEndMs: span.endMs };
  }
  const rows = page.rows ?? [];
  const last = rows[rows.length - 1];
  if (!last) {
    return { cursor: current, windowEndMs: current.fromMs };
  }
  const lastMs = toInstantMs(last.logged_at);
  return {
    cursor: {
      fromMs: lastMs ?? current.fromMs,
      cursor: last.cursor || page.next_cursor || current.cursor
    },
    windowEndMs: lastMs !== null ? lastMs + 1 : span.endMs
  };
}
