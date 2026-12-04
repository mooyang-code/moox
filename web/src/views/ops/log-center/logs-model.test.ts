import { describe, expect, it } from "vitest";
import type { LogRow } from "@/api/logcenter";
import {
  LIVE_LAG_MS,
  aroundWindow,
  appendPage,
  barTotal,
  barsPeak,
  blankForm,
  buildFilter,
  defaultForm,
  fieldEntries,
  firstLine,
  hitBars,
  levelLabel,
  levelTone,
  liveRange,
  parseFields,
  prependLive,
  rangeWindow,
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

  it("实时请求从最新一行起，到现在减去等待时间为止；范围为空时不请求", () => {
    const now = 1_000_000;
    expect(liveRange(row("c9", "990000"), 900_000, now)).toEqual({ startMs: 990_000, endMs: now - LIVE_LAG_MS });
    // 列表为空时从窗口起点开始
    expect(liveRange(undefined, 900_000, now)).toEqual({ startMs: 900_000, endMs: now - LIVE_LAG_MS });
    // 最新一行比“现在减等待时间”还新
    expect(liveRange(row("c9", String(now - 1000)), 900_000, now)).toBeNull();
  });
});
