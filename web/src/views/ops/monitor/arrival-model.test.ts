import { describe, expect, it } from "vitest";
import type { ArrivalHistory, HealthOverview } from "@/api/monitor";
import {
  arrivalChains,
  arrivalChartSpec,
  arrivalModel,
  arrivalTaskOptions,
  arrivalWindowAt,
  defaultArrivalAnchor,
  defaultArrivalScale,
  needsTaskChoice,
  shiftArrivalAnchor
} from "./arrival-model";

// Monitor 接口里的时刻是毫秒数字字符串。
const ms = (text: string) => String(Date.parse(text));

const now = Date.parse("2026-10-16T19:00:00Z");

const overview: HealthOverview = {
  pipeline: [
    {
      id: "storage",
      datasets: [
        {
          producer: "storage",
          space_id: "stockcn",
          dataset_id: "dataset_stockcn_1m",
          frequency: "1m",
          timezone: "Asia/Shanghai"
        },
        {
          producer: "storage",
          space_id: "crypto",
          dataset_id: "dataset_spot_1m",
          frequency: "1m",
          timezone: "UTC",
          display_name: "现货分钟K线"
        },
        {
          producer: "storage",
          space_id: "crypto",
          dataset_id: "dataset_swap_1h_15m",
          frequency: "1h@15m",
          timezone: "UTC",
          display_name: "永续偏移小时线"
        },
        { producer: "storage", space_id: "crypto", dataset_id: "", frequency: "1m" }
      ]
    },
    {
      id: "strategy",
      datasets: [
        {
          producer: "strategy",
          space_id: "crypto",
          dataset_id: "strategy_abc",
          frequency: "1m",
          display_name: "动量轮动（26d51f7e）"
        }
      ]
    }
  ]
};

const history: ArrivalHistory = {
  timezone: "UTC",
  day: "2026-10-16",
  start_at: ms("2026-10-16T00:00:00Z"),
  end_at: ms("2026-10-17T00:00:00Z"),
  series: [
    {
      stage: "storage",
      dataset_id: "dataset_spot_1m",
      display_name: "现货分钟K线",
      lateness_limit_seconds: "30",
      points: [
        { close_at: ms("2026-10-16T18:55:00Z"), delay_seconds: "1" },
        { close_at: ms("2026-10-16T18:56:00Z"), delay_seconds: "45" },
        { close_at: ms("2026-10-16T18:59:00Z"), delay_seconds: "3", skipped_bars: 2 }
      ]
    },
    {
      stage: "view",
      dataset_id: "dataset_spot_kline_1m",
      display_name: "现货分钟K线视图",
      lateness_limit_seconds: "30",
      points: [{ close_at: ms("2026-10-16T18:55:00Z"), delay_seconds: "3" }]
    },
    {
      stage: "strategy",
      dataset_id: "strategy_abc",
      display_name: "动量轮动（26d51f7e）",
      lateness_limit_seconds: "60",
      points: [{ close_at: ms("2026-10-16T18:55:00Z"), delay_seconds: "15" }]
    }
  ]
};

describe("arrival chains", () => {
  it("lists ingested datasets with their zone and skips incomplete entries", () => {
    const chains = arrivalChains(overview);
    expect(chains.map(chain => [chain.key, chain.label, chain.freq, chain.timezone])).toEqual([
      ["crypto/dataset_spot_1m/1m", "现货分钟K线 · 1m", "1m", "UTC"],
      ["crypto/dataset_swap_1h_15m/1h@15m", "永续偏移小时线 · 1h（偏移 15 分）", "1h@15m", "UTC"],
      ["stockcn/dataset_stockcn_1m/1m", "dataset_stockcn_1m · 1m", "1m", "Asia/Shanghai"]
    ]);
  });
});

describe("arrival model", () => {
  it("names each stage by the backend display name and summarizes delays, late bars and skipped bars", () => {
    const model = arrivalModel(history);
    expect(model.zone).toBe("UTC");
    expect(model.series.map(series => series.name)).toEqual([
      "入库：现货分钟K线",
      "视图：现货分钟K线视图",
      "策略计算：动量轮动（26d51f7e）"
    ]);
    const storage = model.series[0];
    expect(storage.points.map(point => point.late)).toEqual([false, true, false]);
    expect(storage.lateCount).toBe(1);
    expect(storage.summary).toBe("3 根 · 中位延迟 3 秒 · 最大 45 秒 · 超过允许迟到 1 根 · 补数据跳过 2 根");
    expect(model.notice).toBe("");
  });

  it("explains empty days and days beyond the retention", () => {
    expect(arrivalModel({ ...history, series: [] }).notice).toBe("这一天还没有到达记录");
    expect(arrivalModel({ ...history, retention_truncated: true }).notice).toContain("7 天的保留期");
    expect(arrivalModel({ ...history, truncated: true }).notice).toContain("超过一次查询的上限");
    expect(arrivalModel(undefined).notice).toBe("");
  });

  it("builds a time axis in the market zone with the lateness limits marked", () => {
    const model = arrivalModel({
      ...history,
      timezone: "Asia/Shanghai",
      start_at: ms("2026-10-16T16:00:00Z"),
      end_at: ms("2026-10-17T16:00:00Z")
    });
    const spec = arrivalChartSpec(model, now) as any;
    expect(spec.data[0].values).toHaveLength(5);
    const bottom = spec.axes.find((axis: any) => axis.orient === "bottom");
    expect(bottom.min).toBe(Date.parse("2026-10-16T16:00:00Z"));
    expect(bottom.title.text).toBe("收线时间（UTC+8）");
    expect(bottom.label.formatMethod(Date.parse("2026-10-16T01:31:00Z"))).toBe("09:31");
    expect(spec.markLine.map((line: any) => line.y)).toEqual([30, 60]);
    expect(spec.point.style.size({ late: true, skipped: 0 })).toBe(6);
    // 每条线不超过 48 个点：正常的点也画出来，按所在曲线的颜色。
    expect(spec.point.style.size({ late: false, skipped: 0 })).toBe(4);
    expect(spec.point.style.fill({ late: false, skipped: 0, series: model.series[1].name })).toBe("#16a34a");
    expect(spec.point.style.fill({ late: false, skipped: 2, series: model.series[1].name })).toBe("#ff7d00");
    // 分钟线一天上千个点：只画超时和补数据跳过的点。
    const dense = arrivalModel({
      ...history,
      series: [
        {
          stage: "storage",
          dataset_id: "dataset_spot_1m",
          lateness_limit_seconds: "30",
          points: Array.from({ length: 60 }, (_, i) => ({
            close_at: String(Date.parse("2026-10-16T00:01:00Z") + i * 60_000),
            delay_seconds: "1"
          }))
        }
      ]
    });
    expect((arrivalChartSpec(dense, now) as any).point.style.size({ late: false, skipped: 0 })).toBe(0);
    expect(spec.tooltip.dimension.content[0].value({ delay: 45, skipped: 2 })).toBe("延迟 45 秒（此前补数据跳过 2 根）");
    expect(spec.tooltip.mark.title.value({ x: Date.parse("2026-10-16T01:31:00Z") })).toBe("10-16 09:31:00 UTC+8 收线");
  });
});

describe("arrival window", () => {
  const model = arrivalModel(history);
  const at = (clock: string) => Date.parse(`2026-10-16T${clock}:00Z`);
  const dayEnd = Date.parse("2026-10-17T00:00:00Z");
  const window = (startMs: number, endMs: number) => ({ startMs, endMs });

  it("picks one hour for minute bars (including offset minute bars) and the whole day for hourly and longer", () => {
    expect(["30s", "1m", "5m", "15m@5m", "30m", "30m@15m"].map(defaultArrivalScale)).toEqual([
      "1h",
      "1h",
      "1h",
      "1h",
      "1h",
      "1h"
    ]);
    expect(["1h", "1h@15m", "4h", "4h@2h", "1d", "1w", "1mo"].map(defaultArrivalScale)).toEqual([
      "day",
      "day",
      "day",
      "day",
      "day",
      "day",
      "day"
    ]);
  });

  it("anchors on now today, else on the worst delay of the day or its end", () => {
    expect(defaultArrivalAnchor(model, at("18:56"))).toBe(at("18:56"));
    const later = Date.parse("2026-10-18T10:00:00Z");
    // 当天延迟最大的是 18:56 收线那根（45 秒）。
    expect(defaultArrivalAnchor(model, later)).toBe(at("18:56"));
    expect(defaultArrivalAnchor(arrivalModel({ ...history, series: [] }), later)).toBe(dayEnd);
  });

  it("shows 45 minutes before and 15 after the anchor, clipped to the day", () => {
    expect(arrivalWindowAt(model, at("18:56"), "1h")).toEqual(window(at("18:11"), at("19:11")));
    expect(arrivalWindowAt(model, at("18:56"), "3h")).toEqual(window(at("16:56"), at("19:56")));
    expect(arrivalWindowAt(model, at("18:56"), "day")).toEqual(window(at("00:00"), dayEnd));
    expect(arrivalWindowAt(model, at("00:30"), "1h")).toEqual(window(at("00:00"), at("00:45")));
    expect(arrivalWindowAt(model, at("23:50"), "1h")).toEqual(window(at("23:05"), dayEnd));
  });

  it("moves the anchor a step at a time within the day, so moving back restores the range", () => {
    const start = at("00:30");
    const later = shiftArrivalAnchor(model, start, 1, "1h");
    expect(arrivalWindowAt(model, later, "1h")).toEqual(window(at("00:15"), at("01:15")));
    expect(shiftArrivalAnchor(model, later, -1, "1h")).toBe(start);
    expect(shiftArrivalAnchor(model, start, 1, "3h")).toBe(at("01:30"));
    expect(shiftArrivalAnchor(model, start, -1, "1h")).toBe(at("00:00"));
    expect(shiftArrivalAnchor(model, at("23:50"), 1, "1h")).toBe(dayEnd);
  });

  it("draws only the points inside the window with finer ticks", () => {
    const spec = arrivalChartSpec(model, now, window(at("18:55"), at("18:57"))) as any;
    expect(spec.data[0].values.map((value: any) => value.x)).toEqual([at("18:55"), at("18:56"), at("18:55"), at("18:55")]);
    const bottom = spec.axes.find((axis: any) => axis.orient === "bottom");
    expect([bottom.min, bottom.max]).toEqual([at("18:55"), at("18:57")]);
    expect(bottom.tick.tickStep).toBe(5 * 60 * 1000);
    expect(spec.animation).toBe(false);
    // 纵轴包住允许迟到（策略 60 秒、其余 30 秒）与可见的最大延迟（45 秒），留一点余量：60 × 1.15 取整为 69。
    expect(spec.axes.find((axis: any) => axis.orient === "left").max).toBe(69);
    expect((arrivalChartSpec(model, now) as any).axes.find((axis: any) => axis.orient === "bottom").tick.tickStep).toBe(
      2 * 3_600_000
    );
    // 配色按全部曲线固定：窗口里没有点的曲线也占着自己的颜色。
    expect(spec.color.domain).toEqual(model.series.map(series => series.name));
    // 三小时 15 分钟一格。
    const threeHours = arrivalChartSpec(model, now, window(at("16:56"), at("19:56"))) as any;
    expect(threeHours.axes.find((axis: any) => axis.orient === "bottom").tick.tickStep).toBe(15 * 60 * 1000);
  });

  it("still draws empty axes for a chain without records", () => {
    const empty = arrivalModel({ ...history, series: [] });
    const spec = arrivalChartSpec(empty, now, window(at("18:11"), at("19:11"))) as any;
    expect(spec.data[0].values).toEqual([]);
    expect(spec.axes.find((axis: any) => axis.orient === "left").max).toBe(12);
    expect(spec.axes.find((axis: any) => axis.orient === "bottom").min).toBe(at("18:11"));
  });
});

describe("arrival task choice", () => {
  const history = (tasks: Array<{ task_id: string; name?: string }>) => ({ series: [], tasks }) as never;

  it("lists the tasks of the source dataset as select options", () => {
    expect(arrivalTaskOptions(undefined)).toEqual([]);
    expect(arrivalTaskOptions(history([{ task_id: "ftask_a", name: "现货因子" }, { task_id: "ftask_b" }]))).toEqual([
      { value: "ftask_a", label: "现货因子（ftask_a）" },
      { value: "ftask_b", label: "ftask_b（ftask_b）" }
    ]);
  });

  it("asks for a choice only when there are several tasks and none is selected", () => {
    const several = history([{ task_id: "ftask_a" }, { task_id: "ftask_b" }]);
    expect(needsTaskChoice(several, "")).toBe(true);
    expect(needsTaskChoice(several, "ftask_a")).toBe(false);
    expect(needsTaskChoice(history([{ task_id: "ftask_a" }]), "")).toBe(false);
    expect(needsTaskChoice(history([]), "")).toBe(false);
    expect(needsTaskChoice(undefined, "")).toBe(false);
  });
});
