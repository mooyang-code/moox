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
import {
  BENCHMARK_LABEL,
  EQUAL_WEIGHT_BENCHMARK_DSL,
  benchmarkPoints,
  compareAlignedRows,
  compareRows,
  compareSeriesToPoints,
  correlationCellTone,
  maxPairwiseCorrelation,
  readAllBars,
  returnPoints
} from "./compare-model";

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

  it("共同区间模式（rangeOverride）下 BTC 基准按共同起止归零截断，首价非法或起始缺失超过一周期时返回空", async () => {
    const value = (name: string, number: number) => ({ field_id: name, column_name: name, value: { double_value: number } });
    const makeRows = (items: Array<[number, number, number]>) => ({
      rows: items.map(([hour, open, close]) => ({
        key: {
          time_series: {
            subject_id: "BTC-USDT",
            frequency: "1h",
            data_time: new Date(T0 + hour * HOUR).toISOString(),
            series_tag: "default"
          }
        },
        fields: [
          value("open", open),
          value("high", Math.max(open, close)),
          value("low", Math.min(open, close)),
          value("close", close)
        ]
      }))
    });

    // 1. 正常覆盖共同区间：插入起点 0 锚点并裁掉超过 endMs 的柱子。
    api.getFactorTask.mockResolvedValue({ source_dataset_id: "ds", frequency: "1h" });
    api.queryTimeSeriesRows.mockResolvedValueOnce(
      makeRows([
        [0, 100, 110],
        [1, 110, 120],
        [2, 120, 130] // pointTime = T0 + 3h > endMs = T0 + 2h，应被过滤
      ])
    );
    const aligned = await benchmarkPoints(replay("r", { bars: 3 }), { startMs: T0, endMs: T0 + 2 * HOUR });
    expect(aligned).toEqual([
      { time: T0, value: 0, series: BENCHMARK_LABEL },
      { time: T0 + HOUR, value: expect.closeTo(0.1), series: BENCHMARK_LABEL },
      { time: T0 + 2 * HOUR, value: expect.closeTo(0.2), series: BENCHMARK_LABEL }
    ]);

    // 2. 首根 open <= 0 时返回空，不产生 Infinity/NaN。
    api.queryTimeSeriesRows.mockResolvedValueOnce(
      makeRows([
        [0, 0, 110],
        [1, 110, 120]
      ])
    );
    expect(await benchmarkPoints(replay("r", { bars: 3 }), { startMs: T0, endMs: T0 + 2 * HOUR })).toEqual([]);

    // 3. 首根 K 线晚于共同起点 >= 1 周期（如 View 保留期截断）时返回空，不拉出伪 0 直线。
    api.queryTimeSeriesRows.mockResolvedValueOnce(
      makeRows([
        [1, 100, 110],
        [2, 110, 120]
      ])
    );
    expect(await benchmarkPoints(replay("r", { bars: 3 }), { startMs: T0, endMs: T0 + 3 * HOUR })).toEqual([]);

    // 4. 全部 K 线均超出 endMs 时不返回孤立的单点 0 锚点。
    api.queryTimeSeriesRows.mockResolvedValueOnce(makeRows([[2, 100, 110]]));
    expect(await benchmarkPoints(replay("r", { bars: 3 }), { startMs: T0, endMs: T0 + 2 * HOUR })).toEqual([]);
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

  it("服务端共同区间对齐曲线与指标行（含基准超额与 IR）正确转换，且样本不足时不渲染高/低相关结论", () => {
    const cmp = {
      calendar: "crypto_24x7",
      annualization_days: 365,
      overlap_days: 65,
      overlap_start_time: String(T0),
      overlap_end_time: String(T0 + 2 * HOUR),
      curve_times: [String(T0), String(T0 + HOUR), String(T0 + 2 * HOUR)],
      items: [
        {
          replay_id: "a",
          total_return: 0.12,
          annualized_return: 0.65,
          annualized_volatility: 0.18,
          daily_sharpe_ratio: 2.1,
          max_drawdown: 0.04,
          calmar_ratio: 16.25,
          excess_total_return: 0.05,
          excess_annualized_return: 0.28,
          tracking_error: 0.1,
          information_ratio: 2.8,
          cumulative_returns: [0, 0.05, 0.12],
          bankrupt_in_overlap: false
        },
        {
          replay_id: "b",
          total_return: 0.07,
          annualized_return: 0.35,
          annualized_volatility: 0.15,
          daily_sharpe_ratio: 1.4,
          max_drawdown: 0.03,
          calmar_ratio: 11.67,
          excess_total_return: 0,
          excess_annualized_return: 0,
          tracking_error: null,
          information_ratio: null,
          cumulative_returns: [0, 0.03, 0.07],
          bankrupt_in_overlap: false
        }
      ],
      full_correlation: {
        samples: 65,
        min_samples: 60,
        insufficient_sample: false,
        rows: [
          { replay_id: "a", values: [1, 0.22] },
          { replay_id: "b", values: [0.22, 1] }
        ]
      },
      downside_correlation: {
        samples: 15,
        min_samples: 20,
        insufficient_sample: true,
        rows: [
          { replay_id: "a", values: [1, 0.85] },
          { replay_id: "b", values: [0.85, 1] }
        ]
      },
      benchmark_id: "b",
      marginal: null,
      note: ""
    };

    const pts = compareSeriesToPoints(cmp, { a: "策略A", b: "全池等权" });
    expect(pts).toHaveLength(6);
    expect(pts[0]).toEqual({ time: T0, value: 0, series: "策略A" });
    expect(pts[2]).toEqual({ time: T0 + 2 * HOUR, value: 0.12, series: "策略A" });

    const alignedRows = compareAlignedRows(cmp, [replay("a", {}), replay("b", {})]);
    expect(alignedRows.find(r => r.label === "共同区间累计收益")?.values).toEqual(["12.00%", "7.00%"]);
    expect(alignedRows.find(r => r.label === "相对基准累计超额")?.values).toEqual(["5.00%", "0.00%"]);
    expect(alignedRows.find(r => r.label === "信息比率（IR）")?.values).toEqual(["2.80", "—"]);

    expect(correlationCellTone(0.85, false, false)).toBe("high");
    expect(correlationCellTone(0.5, false, false)).toBe("medium");
    expect(correlationCellTone(0.22, false, false)).toBe("low");
    expect(correlationCellTone(1, false, true)).toBe("diag");
    // 样本不足时一律置灰，不给高/低相关结论
    expect(correlationCellTone(0.85, true, false)).toBe("muted");
    expect(maxPairwiseCorrelation(cmp.full_correlation)).toBeCloseTo(0.22);
    expect(maxPairwiseCorrelation(cmp.downside_correlation)).toBeNull();
    expect(EQUAL_WEIGHT_BENCHMARK_DSL).toContain('score: "0"');
    expect(EQUAL_WEIGHT_BENCHMARK_DSL).toContain("top: 10000");
  });
});
