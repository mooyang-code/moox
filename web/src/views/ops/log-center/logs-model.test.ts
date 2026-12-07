import { describe, expect, it } from "vitest";
import type { LogQueryReq, LogQueryRsp, LogRow } from "@/api/logcenter";
import {
  LIVE_LAG_MS,
  advanceLiveCursor,
  aroundWindow,
  appendAfter,
  appendClause,
  appendPage,
  applyFacetToForm,
  barTotal,
  barsPeak,
  blankForm,
  buildFilter,
  defaultForm,
  extendWindow,
  facetClause,
  facetGroups,
  fieldEntries,
  firstLine,
  hitBars,
  isPagedLogsQL,
  levelLabel,
  levelTone,
  liveRange,
  parseFields,
  prependLive,
  rangeWindow,
  rowSummary,
  searchCondition,
  searchRequests,
  spanOf,
  splitLogsQL,
  statsTable,
  streamLabel,
  stripTimeRange
} from "./logs-model";

// 接口里的时刻是毫秒数字字符串。
const ms = (text: string) => String(Date.parse(text));
const row = (cursor: string, loggedAt = "1"): LogRow => ({ cursor, logged_at: loggedAt, message: cursor });

describe("程序日志的展示", () => {
  it("级别的中文与文字颜色", () => {
    expect(levelLabel("fatal")).toBe("致命");
    expect(levelLabel("warn")).toBe("警告");
    expect(levelLabel("debug")).toBe("debug");
    expect(levelLabel(undefined)).toBe("--");
    expect(levelTone("fatal")).toBe("error");
    expect(levelTone("error")).toBe("error");
    expect(levelTone("warn")).toBe("warn");
    expect(levelTone("info")).toBe("info");
  });

  it("列表只显示正文第一行；字段按键名排序；流写成组件@主机", () => {
    expect(firstLine("写入失败\n堆栈第一行")).toBe("写入失败");
    expect(firstLine(undefined)).toBe("");
    expect(fieldEntries({ fields: { view: "v1", account: "a1" } })).toEqual([
      ["account", "a1"],
      ["view", "v1"]
    ]);
    expect(streamLabel({ component: "trade", host: "trading" })).toBe("trade@trading");
    expect(streamLabel({})).toBe("--@--");
  });

  it("没有正文的行（LogsQL 只取了几个字段）在消息列列出字段", () => {
    expect(rowSummary({ message: "写入失败\n堆栈" })).toBe("写入失败");
    expect(rowSummary({ fields: { fetch_ms: "812", account: "a1" } })).toBe("account=a1 fetch_ms=812");
    expect(rowSummary({})).toBe("");
  });
});

describe("条件拼装", () => {
  it("默认只看错误与关键事件，其余条件为空", () => {
    expect(buildFilter(defaultForm())).toEqual({ filter: { important: true } });
    expect(buildFilter(blankForm())).toEqual({ filter: {} });
  });

  it("去掉空白与重复，空的条件不带", () => {
    const { filter, error } = buildFilter({
      components: ["trade", " trade ", ""],
      hosts: ["trading"],
      levels: ["error", "warn", "error"],
      important: false,
      keyword: "  下单失败 ",
      caller: "",
      event: " order_rejected",
      traceId: "a1b2c3d4e5f60718",
      fields: " account=a1  view=v=1 "
    });
    expect(error).toBeUndefined();
    expect(filter).toEqual({
      components: ["trade"],
      hosts: ["trading"],
      levels: ["error", "warn"],
      keyword: "下单失败",
      event: "order_rejected",
      trace_id: "a1b2c3d4e5f60718",
      // 值里可以有等号，只按第一个等号切开
      fields: { account: "a1", view: "v=1" }
    });
  });

  it("字段条件写错时报中文错误", () => {
    expect(parseFields("")).toEqual({ fields: {} });
    expect(parseFields("a=1 a=2")).toEqual({ fields: { a: "2" } });
    expect(parseFields("a=")).toEqual({ fields: { a: "" } });
    expect(parseFields("account").error).toBe("字段条件“account”要写成 键=值");
    expect(buildFilter({ ...defaultForm(), fields: "=1" }).error).toBe("字段条件“=1”要写成 键=值");
  });

  it("同一次查询的 Query、Hits 与 Facets 用同一份条件和时间范围", () => {
    const { filter } = buildFilter({
      ...defaultForm(),
      components: ["trade"],
      traceId: "9f3c1a7e5b2d4c60",
      fields: "account=a1"
    });
    const window = { startMs: Date.parse("2026-12-04T09:00:00Z"), endMs: Date.parse("2026-12-04T10:00:00Z") };
    const { query, hits, facets } = searchRequests({ filter }, window, "asc", 100);
    expect(query).toEqual({ ...spanOf(window), filter, limit: 100, order: "asc" });
    expect(query.start_at).toBe(ms("2026-12-04T09:00:00Z"));
    expect(hits).toEqual({ start_at: query.start_at, end_at: query.end_at, filter: query.filter });
    expect(facets).toEqual(hits);
    // LogsQL 模式：三个请求都带同一段文本，不带 filter
    const logsql = "level:error | stats by (component) count()";
    const piped = searchRequests({ logsql }, window, "desc", 100);
    expect(piped.query).toEqual({ ...spanOf(window), logsql, limit: 100, order: "desc" });
    expect(piped.hits).toEqual({ ...spanOf(window), logsql });
    expect(piped.facets).toEqual({ ...spanOf(window), logsql });
  });
});

describe("条件与 LogsQL 两种模式", () => {
  it("条件模式发结构化条件，LogsQL 模式原样发文本，两种只带一种", () => {
    const form = { ...defaultForm(), components: ["trade"] };
    expect(searchCondition("form", form, "level:error")).toEqual({
      condition: { filter: { components: ["trade"], important: true } },
      paged: true
    });
    // LogsQL 模式不看表单，文本只去首尾空白，不改写
    const text = '  level:error   -component:="storage-view"  ';
    expect(searchCondition("logsql", form, text)).toEqual({
      condition: { logsql: 'level:error   -component:="storage-view"' },
      paged: true
    });
    // 空文本查全部：既不带 logsql 也不带 filter
    expect(searchCondition("logsql", form, "   ")).toEqual({ condition: {}, paged: true });
    expect(searchCondition("form", { ...form, fields: "bad" }, "").error).toBe("字段条件“bad”要写成 键=值");
  });

  it("切到 LogsQL 模式时去掉条件编译出的时间范围，免得和之后选的范围取交集", () => {
    expect(
      stripTimeRange(
        '_time:[2026-12-04T09:00:00+08:00, 2026-12-04T10:00:00.5+08:00) {component="trade"} (level:in(error, fatal) OR event:*)'
      )
    ).toBe('{component="trade"} (level:in(error, fatal) OR event:*)');
    // 没有别的条件时是全部
    expect(stripTimeRange("_time:[2026-12-04T09:00:00Z, 2026-12-04T10:00:00Z)")).toBe("*");
    expect(stripTimeRange("")).toBe("*");
    // 不在开头的 _time 不动（LogsQL 输入的规范化文本不加时间范围）
    expect(stripTimeRange("level:error _time:5m")).toBe("level:error _time:5m");
  });

  it("按引号外的管道符拆分；只有纯过滤或只带 fields 的查询翻页", () => {
    expect(splitLogsQL('level:error ~"a|b" | stats by (component) count() | sort by (n desc) limit 5')).toEqual({
      filter: 'level:error ~"a|b"',
      pipes: ["stats by (component) count()", "sort by (n desc) limit 5"]
    });
    expect(splitLogsQL('\'x|y\' `p|q` "z\\"|w"')).toEqual({ filter: '\'x|y\' `p|q` "z\\"|w"', pipes: [] });
    expect(isPagedLogsQL('level:error ~"a|b"')).toBe(true);
    expect(isPagedLogsQL("* | fields _time, host, _msg")).toBe(true);
    expect(isPagedLogsQL("* | fields _time | fields _msg")).toBe(true);
    expect(isPagedLogsQL("* | stats count()")).toBe(false);
    expect(isPagedLogsQL("* | fields _msg | limit 10")).toBe(false);
    expect(isPagedLogsQL("* | filter level:error")).toBe(false);
    expect(isPagedLogsQL("* | fieldsx a")).toBe(false);
    // keep 是 fields 的别名，服务端照样翻页
    expect(isPagedLogsQL("* | keep _time, _msg")).toBe(true);
    // 引号外的 # 到行尾是注释（紧贴词后也算）：注释里的引号、管道符都不算
    expect(isPagedLogsQL("level:error # don't\n| stats count()")).toBe(false);
    expect(isPagedLogsQL("level:error # a|b")).toBe(true);
    expect(isPagedLogsQL("level:error#c | stats count()")).toBe(true);
    expect(isPagedLogsQL('caller:"a#b" | stats count()')).toBe(false);
  });

  it("统计结果表的列与行：缺省的值补空，多出的截掉；没有列时不是统计结果", () => {
    expect(
      statsTable({
        columns: ["component", "count(*)"],
        table: [{ values: ["trade", "12"] }, { values: ["storage"] }, {}, { values: ["a", "1", "多"] }]
      })
    ).toEqual({
      columns: ["component", "count(*)"],
      rows: [
        ["trade", "12"],
        ["storage", ""],
        ["", ""],
        ["a", "1"]
      ]
    });
    expect(statsTable({ columns: ["count(*)"] })).toEqual({ columns: ["count(*)"], rows: [] });
    expect(statsTable({ rows: [row("c1")] })).toEqual({ columns: [], rows: [] });
    expect(statsTable(undefined)).toEqual({ columns: [], rows: [] });
  });
});

describe("字段侧栏的点选拼装", () => {
  it("Facets 的结果按侧栏顺序排好，条数换成数字，空值与缺省的字段不出错", () => {
    const groups = facetGroups({
      facets: [
        { field: "level", values: [{ value: "error", hits: "12" }, { value: "info" }] },
        {
          field: "component",
          values: [
            { value: "trade", hits: "30" },
            { value: "", hits: "3" }
          ]
        }
      ]
    });
    expect(groups.map(group => group.label)).toEqual(["组件", "主机", "级别", "调用位置", "事件名"]);
    expect(groups[0].values).toEqual([{ value: "trade", hits: 30 }]);
    expect(groups[1].values).toEqual([]);
    expect(groups[2].values).toEqual([
      { value: "error", hits: 12 },
      { value: "info", hits: 0 }
    ]);
    expect(facetGroups(undefined).every(group => group.values.length === 0)).toBe(true);
  });

  it("条件模式“加为条件”：多选项换成只选这一个（在当前结果里收窄），调用位置、事件名填进输入框", () => {
    const form = { ...defaultForm(), components: ["trade", "strategy"], levels: ["error" as const], caller: "view/" };
    expect(applyFacetToForm(form, "component", "trade").components).toEqual(["trade"]);
    expect(applyFacetToForm(form, "host", "trading").hosts).toEqual(["trading"]);
    expect(applyFacetToForm(form, "level", "warn").levels).toEqual(["warn"]);
    expect(applyFacetToForm(form, "caller", "view/follow_apply.go:88").caller).toBe("view/follow_apply.go:88");
    expect(applyFacetToForm(form, "event", "process_started").event).toBe("process_started");
    // 不认识的级别不改表单；其余表单项不受影响
    expect(applyFacetToForm(form, "level", "debug")).toEqual(form);
    expect(applyFacetToForm(form, "event", "x")).toMatchObject({ components: ["trade", "strategy"], important: true });
    // 拼出的结构化条件与 LogsQL 模式追加 component:="trade" 等价
    expect(buildFilter(applyFacetToForm(defaultForm(), "component", "trade")).filter.components).toEqual(["trade"]);
  });

  it("LogsQL 模式：值一律加引号，“加为条件”追加 字段:=值，“排除”追加 -字段:=值", () => {
    expect(facetClause("component", "storage-view", false)).toBe('component:="storage-view"');
    expect(facetClause("level", "error", true)).toBe('-level:="error"');
    expect(facetClause("caller", 'a "b"\\c', false)).toBe('caller:="a \\"b\\"\\\\c"');
    expect(appendClause("level:error", 'component:="trade"')).toBe('level:error component:="trade"');
    expect(appendClause("  level:error  ", '-host:="storage"')).toBe('level:error -host:="storage"');
  });

  it("追加在过滤部分末尾、第一个管道之前；空条件或 * 直接换掉；最外层有 OR 时先加括号", () => {
    const clause = '-component:="storage-view"';
    expect(appendClause("", clause)).toBe(clause);
    expect(appendClause("*", clause)).toBe(clause);
    expect(appendClause("* | stats by (level) count()", clause)).toBe(`${clause} | stats by (level) count()`);
    expect(appendClause('level:error ~"a|b" | top 10 by (event)', clause)).toBe(
      `level:error ~"a|b" ${clause} | top 10 by (event)`
    );
    // a OR b 后直接接条件会变成 a OR (b 且条件)
    expect(appendClause("level:error or event:*", clause)).toBe(`(level:error or event:*) ${clause}`);
    expect(appendClause("a OR b | limit 5", clause)).toBe(`(a OR b) ${clause} | limit 5`);
    // 过滤部分里有注释时换行再接，新条件和管道都不会落进注释
    expect(appendClause("level:error # note", clause)).toBe(`level:error # note\n${clause}`);
    expect(appendClause("level:error # note\n| stats count()", clause)).toBe(`level:error # note\n${clause} | stats count()`);
    expect(appendClause("level:error#c", clause)).toBe(`level:error#c\n${clause}`);
    expect(appendClause("a OR b # x", clause)).toBe(`(a OR b # x\n)\n${clause}`);
    // 括号里、引号里与管道里的 OR 不算
    expect(appendClause("(level:in(error, fatal) OR event:*) trade", clause)).toBe(
      `(level:in(error, fatal) OR event:*) trade ${clause}`
    );
    expect(appendClause('"a OR b"', clause)).toBe(`"a OR b" ${clause}`);
    expect(appendClause("x | filter a OR b", clause)).toBe(`x ${clause} | filter a OR b`);
    expect(appendClause("{component in (a, b)} order", clause)).toBe(`{component in (a, b)} order ${clause}`);
  });
});

describe("时间窗口与柱状图", () => {
  const now = Date.parse("2026-12-04T10:20:00Z");

  it("预设范围往前推，前后窗口包含这一刻", () => {
    expect(rangeWindow("15m", now)).toEqual({ startMs: now - 15 * 60_000, endMs: now });
    expect(rangeWindow("7d", now).endMs - rangeWindow("7d", now).startMs).toBe(7 * 86_400_000);
    const at = Date.parse("2026-12-04T09:55:03.494Z");
    expect(aroundWindow(String(at), 1)).toEqual({ startMs: at - 60_000, endMs: at + 60_000 + 1 });
    expect(aroundWindow(String(at), 60)!.startMs).toBe(at - 3_600_000);
    expect(aroundWindow("不是时间", 1)).toBeNull();
    expect(aroundWindow(undefined, 1)).toBeNull();
  });

  it("桶换成柱子：error 含 fatal，首尾裁到窗口内，缺省的计数按 0", () => {
    const window = { startMs: Date.parse("2026-12-04T10:00:30Z"), endMs: Date.parse("2026-12-04T10:02:30Z") };
    const bars = hitBars(
      {
        step: "60000",
        buckets: [
          { start_at: ms("2026-12-04T10:00:00Z"), error: 1, fatal: 2, info: 3 },
          { start_at: ms("2026-12-04T10:01:00Z"), warn: 4 },
          { start_at: ms("2026-12-04T10:02:00Z") },
          { start_at: "坏的", error: 9 }
        ]
      },
      window
    );
    expect(bars).toEqual([
      { startMs: window.startMs, endMs: Date.parse("2026-12-04T10:01:00Z"), error: 3, warn: 0, info: 3 },
      { startMs: Date.parse("2026-12-04T10:01:00Z"), endMs: Date.parse("2026-12-04T10:02:00Z"), error: 0, warn: 4, info: 0 },
      { startMs: Date.parse("2026-12-04T10:02:00Z"), endMs: window.endMs, error: 0, warn: 0, info: 0 }
    ]);
    expect(bars.map(barTotal)).toEqual([6, 4, 0]);
    expect(barsPeak(bars)).toBe(6);
    expect(barsPeak([])).toBe(1);
    expect(hitBars({ buckets: [{ start_at: ms("2026-12-04T10:00:00Z"), error: 1 }] }, window)).toEqual([]);
    expect(hitBars(undefined, window)).toEqual([]);
  });
});

describe("游标翻页与实时追加", () => {
  it("下一页接在底部，按游标去重", () => {
    const rows = [row("c3"), row("c2")];
    expect(appendPage(rows, [row("c2"), row("c1")]).map(item => item.cursor)).toEqual(["c3", "c2", "c1"]);
    expect(appendPage(rows, undefined)).toEqual(rows);
  });

  it("实时取到的正序行倒过来插到顶部，重复的不再加", () => {
    const rows = [row("c2"), row("c1")];
    const first = prependLive(rows, [row("c2"), row("c3"), row("c4"), row("c4")]);
    expect(first.rows.map(item => item.cursor)).toEqual(["c4", "c3", "c2", "c1"]);
    expect(first.trimmed).toBe(false);
    // 同一批再来一次（例如请求重叠）不会重复
    const again = prependLive(first.rows, [row("c3"), row("c4")]);
    expect(again.rows.map(item => item.cursor)).toEqual(["c4", "c3", "c2", "c1"]);
    expect(prependLive(rows, undefined).rows).toEqual(rows);
  });

  it("超过上限时从底部丢掉最旧的", () => {
    const result = prependLive([row("c2"), row("c1")], [row("c3"), row("c4")], 3);
    expect(result.rows.map(item => item.cursor)).toEqual(["c4", "c3", "c2"]);
    expect(result.trimmed).toBe(true);
  });

  /**
   * 按日志中心的游标规则取一页的替身：范围 [start_at, end_at) 内、游标之后（倒序是更早、正序是更晚）的行。
   * 每个时刻一行，游标写成 c<时刻>。
   */
  function fakeQuery(times: number[], req: LogQueryReq): LogQueryRsp {
    const asc = req.order === "asc";
    const after = req.cursor ? Number(req.cursor.slice(1)) : undefined;
    const hit = times
      .filter(t => t >= Number(req.start_at) && t < Number(req.end_at))
      .filter(t => after === undefined || (asc ? t > after : t < after))
      .sort((a, b) => (asc ? a - b : b - a));
    const limit = req.limit ?? 100;
    return { rows: hit.slice(0, limit).map(t => row(`c${t}`, String(t))), has_more: hit.length > limit };
  }
  const cursors = (rows: LogRow[]) => rows.map(item => item.cursor);
  const descending = (from: number, to: number) => Array.from({ length: from - to + 1 }, (_, i) => `c${from - i}`);

  /** 一直点“加载更早”直到没有更多，每次接在当时的底部之后。 */
  function loadAll(times: number[], rows: LogRow[], window: { startMs: number; endMs: number }): LogRow[] {
    for (let more = true; more; ) {
      const last = rows[rows.length - 1].cursor!;
      const page = fakeQuery(times, { ...spanOf(window), order: "desc", limit: 5, cursor: last });
      rows = appendAfter(rows, last, page.rows)!;
      more = page.has_more === true;
    }
    return rows;
  }

  it("实时丢过底部的行之后，“加载更早”从底部接着取，前后不漏", () => {
    const times = Array.from({ length: 200 }, (_, t) => t);
    // 打开实时时查的第一页：窗口 [0, 100)，新的在前
    let window = { startMs: 0, endMs: 100 };
    const first = fakeQuery(times, { ...spanOf(window), order: "desc", limit: 5 });
    let rows = first.rows!;
    expect(cursors(rows)).toEqual(descending(99, 95));
    // 实时取到 100～149，列表上限 10 行，底部丢到只剩 149～140
    const span = liveRange(window.endMs, 150 + LIVE_LAG_MS)!;
    expect(span).toEqual({ startMs: 100, endMs: 150 });
    const live = fakeQuery(times, { ...spanOf(span), order: "asc", limit: 1000 });
    const merged = prependLive(rows, live.rows, 10);
    expect(merged.trimmed).toBe(true);
    rows = merged.rows;
    expect(cursors(rows)).toEqual(descending(149, 140));
    // 窗口终点不推的话，倒序接着取会被截在 100 之前，100～139 再也取不回来
    expect(cursors(fakeQuery(times, { ...spanOf(window), order: "desc", limit: 5, cursor: "c140" }).rows!)[0]).toBe("c99");
    window = extendWindow(window, span.endMs);
    expect(window).toEqual({ startMs: 0, endMs: 150 });
    expect(cursors(loadAll(times, rows, window))).toEqual(descending(149, 0));
  });

  it("“加载更早”等结果时实时又丢了底部的行：这一页作废，按新的底部再取不漏", () => {
    const times = Array.from({ length: 200 }, (_, t) => t);
    const window = { startMs: 0, endMs: 160 };
    let rows = fakeQuery(times, { ...spanOf(window), order: "desc", limit: 10, cursor: "c150" }).rows!;
    expect(cursors(rows)).toEqual(descending(149, 140));
    // 发出“加载更早”，返回之前实时插入两行、底部丢掉 c141、c140
    const requestedAfter = rows[rows.length - 1].cursor!;
    const page = fakeQuery(times, { ...spanOf(window), order: "desc", limit: 5, cursor: requestedAfter });
    rows = prependLive(rows, [row("c150", "150"), row("c151", "151")], 10).rows;
    expect(appendAfter(rows, requestedAfter, page.rows)).toBeNull();
    expect(cursors(loadAll(times, rows, window))).toEqual(descending(151, 0));
    // 底部没变时就是普通的接下一页
    expect(cursors(appendAfter([row("c3"), row("c2")], "c2", [row("c1")])!)).toEqual(["c3", "c2", "c1"]);
  });

  it("窗口终点只往后推，不往回缩", () => {
    expect(extendWindow({ startMs: 0, endMs: 100 }, 150)).toEqual({ startMs: 0, endMs: 150 });
    expect(extendWindow({ startMs: 0, endMs: 100 }, 90)).toEqual({ startMs: 0, endMs: 100 });
  });

  it("实时请求从上次推进到的水位起，到现在减去等待时间为止；范围为空时不请求", () => {
    const now = 1_000_000;
    expect(liveRange(990_000, now)).toEqual({ startMs: 990_000, endMs: now - LIVE_LAG_MS });
    // 水位已追上或超过“现在减等待时间”时不发请求
    expect(liveRange(now - LIVE_LAG_MS, now)).toBeNull();
    expect(liveRange(now - 1000, now)).toBeNull();
  });

  it("实时水位推进：!has_more 时推进到 span.endMs 并清空旧游标（含 0 行），has_more 为真时不跳过未取完日志", () => {
    // 无新匹配行且 !has_more：起点推到 span.endMs，旧游标清空，下一轮不再重扫历史区间
    expect(
      advanceLiveCursor({ fromMs: 100, cursor: "c99" }, { startMs: 100, endMs: 200 }, { rows: [], has_more: false })
    ).toEqual({
      cursor: { fromMs: 200 },
      windowEndMs: 200
    });
    // 有新行且 !has_more（包括 protojson 省略 has_more）：同样推到 span.endMs 并清空旧游标
    expect(advanceLiveCursor({ fromMs: 200 }, { startMs: 200, endMs: 300 }, { rows: [row("c210", "210")] })).toEqual({
      cursor: { fromMs: 300 },
      windowEndMs: 300
    });
    // has_more 为真：绝不推到 span.endMs，按本页最后一行时间与游标续扫
    expect(
      advanceLiveCursor(
        { fromMs: 300 },
        { startMs: 300, endMs: 500 },
        { rows: [row("c310", "310"), row("c350", "350")], has_more: true }
      )
    ).toEqual({
      cursor: { fromMs: 350, cursor: "c350" },
      windowEndMs: 351
    });
    // 异常空页但 has_more 为真：保持原水位不变，不跳过也不丢游标
    expect(
      advanceLiveCursor({ fromMs: 350, cursor: "c350" }, { startMs: 350, endMs: 500 }, { rows: [], has_more: true })
    ).toEqual({
      cursor: { fromMs: 350, cursor: "c350" },
      windowEndMs: 350
    });
  });

  it("实时多轮轮询（空窗 + 跨多页突发 + 同毫秒多行）：不重扫历史、不漏行也不重复", () => {
    // 构造带同毫秒多行的日志序列：游标按 (time, seq) 严格递增
    const all: Array<{ at: number; seq: number; row: LogRow }> = [];
    let seq = 0;
    const add = (at: number) => {
      seq += 1;
      const cursor = `${String(at).padStart(6, "0")}_${String(seq).padStart(4, "0")}`;
      all.push({ at, seq, row: row(cursor, String(at)) });
    };
    // 突发：t=210 有 4 行，t=211 有 3 行
    for (let i = 0; i < 4; i++) add(210);
    for (let i = 0; i < 3; i++) add(211);
    add(260);

    const queryBurst = (req: LogQueryReq): LogQueryRsp => {
      const hit = all
        .filter(item => item.at >= Number(req.start_at) && item.at < Number(req.end_at))
        .filter(item => !req.cursor || item.row.cursor! > req.cursor);
      const limit = req.limit ?? 3;
      return { rows: hit.slice(0, limit).map(item => item.row), has_more: hit.length > limit };
    };

    // 首屏 [0, 100) 无匹配行 -> 水位直接停在 100
    let live = { fromMs: 100 } as { fromMs: number; cursor?: string };
    let rows: LogRow[] = [];
    const scanned: Array<{ start: number; end: number; cursor?: string }> = [];

    const poll = (nowMs: number) => {
      const span = liveRange(live.fromMs, nowMs)!;
      scanned.push({ start: span.startMs, end: span.endMs, cursor: live.cursor });
      const page = queryBurst({ ...spanOf(span), order: "asc", limit: 3, cursor: live.cursor });
      rows = prependLive(rows, page.rows).rows;
      live = advanceLiveCursor(live, span, page).cursor;
    };

    // 第 1 轮：无新行 -> 水位推进到 150
    poll(150 + LIVE_LAG_MS);
    expect(live).toEqual({ fromMs: 150 });
    // 第 2 轮：无新行 -> 只扫 [150, 200)，水位推进到 200
    poll(200 + LIVE_LAG_MS);
    expect(live).toEqual({ fromMs: 200 });
    // 第 3 轮：突发 7 行，limit=3 -> 取走 t=210 前 3 行，has_more=true，停在 t=210 第 3 行游标
    poll(250 + LIVE_LAG_MS);
    expect(live).toEqual({ fromMs: 210, cursor: all[2].row.cursor });
    // 第 4 轮：从 t=210 第 3 行游标续扫 -> 取走 t=210 第 4 行与 t=211 前 2 行，仍有剩余
    poll(252 + LIVE_LAG_MS);
    expect(live).toEqual({ fromMs: 211, cursor: all[5].row.cursor });
    // 第 5 轮：取完 t=211 最后 1 行，has_more=false -> 水位推到 254 并清空旧游标
    poll(254 + LIVE_LAG_MS);
    expect(live).toEqual({ fromMs: 254 });
    // 第 6 轮：新到达 t=260 -> 从 254 无游标取到 t=260，水位推到 300
    poll(300 + LIVE_LAG_MS);
    expect(live).toEqual({ fromMs: 300 });

    expect(scanned).toEqual([
      { start: 100, end: 150, cursor: undefined },
      { start: 150, end: 200, cursor: undefined },
      { start: 200, end: 250, cursor: undefined },
      { start: 210, end: 252, cursor: all[2].row.cursor },
      { start: 211, end: 254, cursor: all[5].row.cursor },
      { start: 254, end: 300, cursor: undefined }
    ]);
    // 8 行全部按倒序呈现，无重复无遗漏
    expect(cursors(rows)).toEqual([...all].reverse().map(item => item.row.cursor));
  });
});
