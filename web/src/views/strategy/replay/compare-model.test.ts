import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Replay, ReplayBar } from "@/api/strategy/types";

const api = vi.hoisted(() => ({ getFactorTask: vi.fn(), queryTimeSeriesRows: vi.fn(), listReplayBars: vi.fn() }));
vi.mock("@/api/factor", () => ({ getFactorTask: api.getFactorTask }));
vi.mock("@/api/strategy", () => ({ listReplayBars: api.listReplayBars, listReplayInstrumentEvents: vi.fn() }));
vi.mock("@/api/storage/view", () => ({
  queryTimeSeriesRows: api.queryTimeSeriesRows,
  isViewColumnNotFoundError: () => false,
  isViewNotFoundError: () => false
}));
import { BENCHMARK_LABEL, benchmarkPoints, compareRows, readAllBars, returnPoints } from "./compare-model";

const T0 = Date.parse("2026-11-01T00:00:00Z");
const HOUR = 3_600_000;
const bar = (hours: number, equity: number) => ({ bar_end_time: String(T0 + hours * HOUR), equity }) as ReplayBar;
const replay = (id: string, metrics: object) =>
  ({
    replay_id: id,
    space_id: "crypto",
    start_time: String(T0),
    end_time: String(T0 + 3 * HOUR),
    tasks: { swap: { factor_task_id: "ft" } },
    metrics_json: JSON.stringify(metrics)
  }) as unknown as Replay;

beforeEach(() => Object.values(api).forEach(item => item.mockReset()));

describe("回放对比", () => {
  it("权益换成从起点算起的累计收益，初始资金不同也能放在一张图上", () => {
    expect(returnPoints([bar(1, 110), bar(2, 90)], 100, "a").map(item => item.value)).toEqual([
      expect.closeTo(0.1),
      expect.closeTo(-0.1)
    ]);
    expect(returnPoints([bar(1, 2000), bar(2, 3000)], undefined, "b")[1].value).toBeCloseTo(0.5);
    expect(returnPoints([], undefined, "c")).toEqual([]);
  });

  it("逐页读完全部周期", async () => {
    api.listReplayBars
      .mockResolvedValueOnce({ items: Array.from({ length: 2000 }, (_, i) => bar(i, 1)), page: { total: 2001 } })
      .mockResolvedValueOnce({ items: [bar(2000, 1)], page: { total: 2001 } });
    expect(await readAllBars("r")).toHaveLength(2001);
    expect(api.listReplayBars).toHaveBeenLastCalledWith("r", { page: 2, size: 2000, brief: true });
  });

  it("基准取主帧任务源数据集里的 BTC，按收盘时刻画，起点是第一根的开盘价", async () => {
    api.getFactorTask.mockResolvedValue({ source_dataset_id: "ds", frequency: "1h" });
    const value = (name: string, number: number) => ({ field_id: name, column_name: name, value: { double_value: number } });
    api.queryTimeSeriesRows.mockResolvedValue({
      rows: [
        [0, 100, 110],
        [1, 110, 120]
      ].map(([hour, open, close]) => ({
        key: {
          time_series: {
            subject_id: "BTC-USDT",
            frequency: "1h",
            data_time: new Date(T0 + hour * HOUR).toISOString(),
            series_tag: "default"
          }
        },
        fields: [value("open", open), value("high", close), value("low", open), value("close", close)]
      }))
    });
    const points = await benchmarkPoints(replay("r", { bars: 3 }));
    expect(points.map(item => item.series)).toEqual([BENCHMARK_LABEL, BENCHMARK_LABEL]);
    expect(points.map(item => item.time)).toEqual([T0 + HOUR, T0 + 2 * HOUR]);
    expect(points[1].value).toBeCloseTo(0.2);
  });

  it("指标并排：没有指标的写“—”", () => {
    const rows = compareRows(
      [
        {
          ...replay("a", {
            bars: 10,
            total_return: 0.125,
            max_drawdown: 0.08,
            daily_annualized_volatility: 0.19,
            daily_sharpe_ratio: 1.65,
            gross_margin_bps: 22.5,
            net_margin_bps: -0.001,
            fitness: 1.18
          }),
          fill_mode: "next_open"
        },
        replay("b", {})
      ],
      "UTC"
    );
    expect(rows.find(row => row.label === "成交价模式")?.values).toEqual(["次根开盘价（Delay 1）", "当期收盘价"]);
    expect(rows.find(row => row.label === "累计收益")?.values).toEqual(["12.50%", "—"]);
    expect(rows.find(row => row.label === "最大回撤")?.values).toEqual(["8.00%", "—"]);
    expect(rows.find(row => row.label === "日频波动")?.values).toEqual(["19.00%", "—"]);
    expect(rows.find(row => row.label === "日频夏普")?.values).toEqual(["1.65", "—"]);
    expect(rows.find(row => row.label === "毛 / 净 Margin (bps)")?.values).toEqual(["22.50 / 0.00", "—"]);
    expect(rows.find(row => row.label === "参考 Fitness")?.values).toEqual(["1.18", "—"]);
  });
});
