import { describe, expect, it } from "vitest";
import type { LogQueryReq, LogQueryRsp, LogRow } from "@/api/logcenter";
import {
  LIVE_LAG_MS,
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
    expect(streamLabel({ component: "trade", host: "overseas" })).toBe("trade@overseas");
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
      hosts: ["overseas"],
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
      hosts: ["overseas"],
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
    expect(applyFacetToForm(form, "host", "overseas").hosts).toEqual(["overseas"]);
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
    const span = liveRange(rows[0], window.startMs, 150 + LIVE_LAG_MS)!;
    expect(span).toEqual({ startMs: 99, endMs: 150 });
    const live = fakeQuery(times, { ...spanOf(span), order: "asc", limit: 1000, cursor: rows[0].cursor });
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

  it("实时请求从最新一行起，到现在减去等待时间为止；范围为空时不请求", () => {
    const now = 1_000_000;
    expect(liveRange(row("c9", "990000"), 900_000, now)).toEqual({ startMs: 990_000, endMs: now - LIVE_LAG_MS });
    // 列表为空时从窗口起点开始
    expect(liveRange(undefined, 900_000, now)).toEqual({ startMs: 900_000, endMs: now - LIVE_LAG_MS });
    // 最新一行比“现在减等待时间”还新
    expect(liveRange(row("c9", String(now - 1000)), 900_000, now)).toBeNull();
  });
});
