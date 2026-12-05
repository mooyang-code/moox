import { describe, expect, it } from "vitest";
import type { LogQueryReq, LogQueryRsp, LogRow } from "@/api/logcenter";
import {
  LIVE_LAG_MS,
  aroundWindow,
  appendAfter,
  appendPage,
  barTotal,
  barsPeak,
  blankForm,
  buildFilter,
  defaultForm,
  extendWindow,
  fieldEntries,
  firstLine,
  hitBars,
  levelLabel,
  levelTone,
  liveRange,
  parseFields,
  prependLive,
  rangeWindow,
  searchRequests,
  spanOf,
  streamLabel
} from "./logs-model";

// 接口里的时刻是毫秒数字字符串。
const ms = (text: string) => String(Date.parse(text));
const row = (cursor: string, loggedAt = "1"): LogRow => ({ cursor, logged_at: loggedAt, message: cursor });

describe("日志检索的展示", () => {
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

  it("同一次查询的 Query 与 Hits 用同一份条件和时间范围", () => {
    const { filter } = buildFilter({
      ...defaultForm(),
      components: ["trade"],
      traceId: "9f3c1a7e5b2d4c60",
      fields: "account=a1"
    });
    const window = { startMs: Date.parse("2026-12-04T09:00:00Z"), endMs: Date.parse("2026-12-04T10:00:00Z") };
    const { query, hits } = searchRequests(filter, window, "asc", 100);
    expect(query).toEqual({ ...spanOf(window), filter, limit: 100, order: "asc" });
    expect(query.start_at).toBe(ms("2026-12-04T09:00:00Z"));
    expect(hits).toEqual({ start_at: query.start_at, end_at: query.end_at, filter: query.filter });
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
