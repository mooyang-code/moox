import { beforeEach, describe, expect, it, vi } from "vitest";
import { ErrorCode } from "@/api/ret-info";
import type { FactorTask } from "@/api/factor/types";
import type { Replay, ReplayBar } from "@/api/strategy/types";

const mocks = vi.hoisted(() => ({
  getFactorTask: vi.fn(),
  queryTimeSeriesRows: vi.fn(),
  listReplayInstrumentEvents: vi.fn(),
  warning: vi.fn(),
  loadingClose: vi.fn(),
  loading: vi.fn(),
  reportError: vi.fn(),
  RequestError: class RequestError extends Error {
    constructor(
      message: string,
      public readonly code: number | string
    ) {
      super(message);
    }
    hasCode(...codes: number[]) {
      return codes.includes(this.code);
    }
  }
}));

vi.mock("@arco-design/web-vue", () => ({
  Message: {
    warning: mocks.warning,
    loading: mocks.loading
  }
}));

vi.mock("@/api/http", () => ({
  RequestError: mocks.RequestError,
  reportError: mocks.reportError
}));

vi.mock("@/api/factor", () => ({
  getFactorTask: mocks.getFactorTask
}));

vi.mock("@/api/storage/view", async () => {
  const { ErrorCode: retErrorCode } = await vi.importActual<typeof import("@/api/ret-info")>("@/api/ret-info");
  return {
    queryTimeSeriesRows: mocks.queryTimeSeriesRows,
    isViewNotFoundError: (err: unknown) => err instanceof mocks.RequestError && err.hasCode(retErrorCode.VIEW_NOT_FOUND),
    isViewColumnNotFoundError: (err: unknown) =>
      err instanceof mocks.RequestError && err.hasCode(retErrorCode.VIEW_COLUMN_NOT_FOUND)
  };
});

vi.mock("@/api/strategy", () => ({
  listReplayInstrumentEvents: mocks.listReplayInstrumentEvents
}));

import {
  buildReplayKlineNotice,
  computeReplayKlineWindow,
  findFocusKlineTimestamp,
  pickReplaySeriesTag,
  resolveReplayMarketTask,
  useReplayKline
} from "./replay-kline";

const HOUR = 3_600_000;
const BASE = Date.UTC(2026, 8, 2, 0, 0, 0);

function makeReplay(patch: Partial<Replay> = {}): Replay {
  return {
    replay_id: "r1",
    strategy_id: "s1",
    dsl_yaml: "",
    dsl_hash: "h",
    calendar: "crypto_24x7",
    space_id: "crypto",
    tasks: {
      spot: { factor_task_id: "ft_spot", dataset_id: "ds_f_spot" },
      swap: { factor_task_id: "ft_swap", dataset_id: "ds_f_swap" }
    },
    input: "view",
    start_time: String(BASE),
    end_time: String(BASE + 10 * HOUR),
    spot_fee_bps: 10,
    swap_fee_bps: 5,
    slippage_bps: 0,
    rebalance_threshold: 0,
    funding_column: "",
    status: "succeeded",
    progress_time: "0",
    metrics_json: "{}",
    error: "",
    created_at: "0",
    updated_at: "0",
    ...patch
  };
}

function makeBar(barEndMs: number): ReplayBar {
  return {
    bar_end_time: String(barEndMs),
    status: "ok",
    targets: [],
    positions_json: "{}",
    summary_json: "{}",
    params_json: "{}",
    bar_return: 0,
    equity: 1,
    turnover: 0,
    fee: 0,
    spot_value: 0,
    swap_value: 0,
    swap_gross_value: 0,
    holdings: 0,
    frozen: 0,
    skip_reason: "",
    unfilled: 0,
    liquidated: 0
  };
}

function makeOhlcvRow(tsMs: number, close: number, seriesTag = "venue:binance") {
  return {
    key: {
      space_id: "crypto",
      dataset_id: "ds_kline",
      time_series: {
        subject_id: "BTC-USDT",
        frequency: "1h",
        data_time: new Date(tsMs).toISOString(),
        series_tag: seriesTag
      }
    },
    fields: [
      { field_id: "open", value: { double_value: close - 1 } },
      { field_id: "high", value: { double_value: close + 2 } },
      { field_id: "low", value: { double_value: close - 2 } },
      { field_id: "close", value: { double_value: close } },
      { field_id: "volume", value: { double_value: 100 } }
    ]
  };
}

describe("replay-kline 纯逻辑与联动加载", () => {
  beforeEach(() => {
    mocks.getFactorTask.mockReset();
    mocks.queryTimeSeriesRows.mockReset();
    mocks.listReplayInstrumentEvents.mockReset();
    mocks.warning.mockReset();
    mocks.loadingClose.mockReset();
    mocks.loading.mockReset().mockReturnValue({ close: mocks.loadingClose });
    mocks.reportError.mockReset();
  });

  it("按市场隔离解析因子任务，并在单主市场省略市场时自动回落", () => {
    const dual = makeReplay();
    expect(resolveReplayMarketTask(dual, "swap")).toEqual({ market: "swap", factorTaskId: "ft_swap" });
    expect(resolveReplayMarketTask(dual, "")).toBeNull();

    const single = makeReplay({ tasks: { equity: { factor_task_id: "ft_cn", dataset_id: "ds_f_cn" } } });
    expect(resolveReplayMarketTask(single, "")).toEqual({ market: "equity", factorTaskId: "ft_cn" });
  });

  it("超过展示上限时以点击周期为中心截取精确窗口，并正确计算提示文案", () => {
    const series = Array.from({ length: 10 }, (_, i) => makeBar(BASE + (i + 1) * HOUR));
    const full = computeReplayKlineWindow(makeReplay(), series, String(BASE + 5 * HOUR), 20);
    expect(full).toEqual({ startMs: BASE, endMs: BASE + 10 * HOUR, truncated: false, totalBars: 10 });

    const sliced = computeReplayKlineWindow(makeReplay(), series, String(BASE + 6 * HOUR), 4);
    expect(sliced).toEqual({
      startMs: BASE + 3 * HOUR,
      endMs: BASE + 7 * HOUR,
      truncated: true,
      totalBars: 10
    });

    expect(
      buildReplayKlineNotice({
        truncated: true,
        totalBars: 8000,
        loadedBars: 5000,
        totalEvents: 12,
        matchedEvents: 7,
        outOfRangeEvents: 5
      })
    ).toContain("以所选周期为中心截取展示窗口；当前窗口展示 7/12 处信号");

    expect(
      buildReplayKlineNotice({
        truncated: false,
        totalBars: 500,
        loadedBars: 300,
        totalEvents: 5,
        matchedEvents: 3,
        outOfRangeEvents: 2
      })
    ).toContain("保留范围仅覆盖部分回放区间");

    expect(
      pickReplaySeriesTag([{ seriesTag: "venue:okx" }, { seriesTag: "venue:binance" }, { seriesTag: "venue:binance" }])
    ).toBe("venue:binance");
    expect(pickReplaySeriesTag([{ seriesTag: "venue:okx" }, { seriesTag: "default" }])).toBe("default");
    expect(
      findFocusKlineTimestamp(
        [
          { timestamp: BASE, open: 1, high: 2, low: 1, close: 2 },
          { timestamp: BASE + HOUR, open: 2, high: 3, low: 2, close: 3 }
        ],
        String(BASE + 2 * HOUR)
      )
    ).toBe(BASE + HOUR);
  });

  it("完整串联源数据集取数与信号打点，支持缺 volume 列回退与缓存复用", async () => {
    const task: FactorTask = {
      task_id: "ft_swap",
      space_id: "crypto",
      source_dataset_id: "ds_kline_swap",
      frequency: "1h",
      name: "永续因子",
      result_dataset_id: "ds_f_swap",
      status: "enabled"
    };
    mocks.getFactorTask.mockResolvedValueOnce(task);
    mocks.queryTimeSeriesRows
      .mockRejectedValueOnce(new mocks.RequestError("missing volume", ErrorCode.VIEW_COLUMN_NOT_FOUND))
      .mockResolvedValueOnce({
        rows: [makeOhlcvRow(BASE, 100), makeOhlcvRow(BASE + HOUR, 105)],
        page_result: { has_more: false }
      });
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([
      {
        bar_end_time: String(BASE + HOUR),
        bar_start_time: String(BASE),
        action: "open_short",
        prev_quantity: 0,
        quantity: -2,
        price: 100,
        value: -200
      }
    ]);

    const kline = useReplayKline({
      spaceId: () => "crypto",
      selectedReplay: () => makeReplay(),
      series: () => [makeBar(BASE + HOUR), makeBar(BASE + 2 * HOUR)],
      knownTasks: () => []
    });

    await kline.openInstrumentKline("BTC-USDT", "swap", String(BASE + 2 * HOUR));
    expect(mocks.getFactorTask).toHaveBeenCalledWith("ft_swap");
    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledTimes(2);
    expect(mocks.queryTimeSeriesRows).toHaveBeenNthCalledWith(
      2,
      expect.objectContaining({
        dataset_id: "ds_kline_swap",
        column_names: ["open", "high", "low", "close"],
        limit: 5001,
        total_mode: 1
      })
    );
    expect(mocks.loading).toHaveBeenCalledTimes(1);
    expect(mocks.loadingClose).toHaveBeenCalledTimes(1);
    expect(mocks.listReplayInstrumentEvents).toHaveBeenCalledWith("r1", {
      instrument_id: "BTC-USDT",
      market: "swap"
    });
    expect(kline.visible.value).toBe(true);
    expect(kline.subtitle.value).toBe("永续");
    expect(kline.records.value).toHaveLength(2);
    expect(kline.markers.value).toHaveLength(1);
    expect(kline.markers.value[0]).toMatchObject({ timestamp: BASE, label: "开空", position: "above" });
    expect(kline.focusTimestamp.value).toBe(BASE + HOUR);
    expect(kline.notice.value).toBe("");
  });

  it("View 无数据或 VIEW_NOT_FOUND 时提示超出保留范围且不打开空图", async () => {
    const knownTasks: FactorTask[] = [
      {
        task_id: "ft_spot",
        space_id: "crypto",
        source_dataset_id: "ds_kline_spot",
        frequency: "1h",
        name: "现货因子",
        result_dataset_id: "ds_f_spot",
        status: "enabled"
      }
    ];
    const kline = useReplayKline({
      spaceId: () => "crypto",
      selectedReplay: () => makeReplay(),
      series: () => [makeBar(BASE + HOUR)],
      knownTasks: () => knownTasks
    });

    mocks.queryTimeSeriesRows.mockResolvedValueOnce({ rows: [], page_result: { has_more: false } });
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([]);
    await kline.openInstrumentKline("BTC-USDT", "spot");
    expect(kline.visible.value).toBe(false);
    expect(mocks.warning).toHaveBeenLastCalledWith("回放区间已超出 K 线 View 保留范围");

    mocks.queryTimeSeriesRows.mockRejectedValueOnce(new mocks.RequestError("view not found", ErrorCode.VIEW_NOT_FOUND));
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([]);
    await kline.openInstrumentKline("BTC-USDT", "spot");
    expect(kline.visible.value).toBe(false);
    expect(mocks.warning).toHaveBeenLastCalledWith("回放区间已超出 K 线 View 保留范围");
  });

  it("按 MAX_KLINE_LIMIT+1 精确判断超限（不受 total_mode=NONE 默认 100 行 has_more 误报），并在多序列超限时补查单序列", async () => {
    const knownTasks: FactorTask[] = [
      {
        task_id: "ft_spot",
        space_id: "crypto",
        source_dataset_id: "ds_kline_spot",
        frequency: "1h",
        name: "现货因子",
        result_dataset_id: "ds_f_spot",
        status: "enabled"
      }
    ];
    const kline = useReplayKline({
      spaceId: () => "crypto",
      selectedReplay: () => makeReplay({ end_time: String(BASE + 6000 * HOUR) }),
      series: () => [],
      knownTasks: () => knownTasks
    });

    // 1) 150 根 K 线即使服务端在 total_mode=NONE 下返回 has_more=true，也不应误报“超过 5000 根上限”
    const rows150 = Array.from({ length: 150 }, (_, i) => makeOhlcvRow(BASE + i * HOUR, 100 + i * 0.1));
    mocks.queryTimeSeriesRows.mockResolvedValueOnce({ rows: rows150, page_result: { has_more: true } });
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([]);
    await kline.openInstrumentKline("BTC-USDT", "spot");
    expect(kline.visible.value).toBe(true);
    expect(kline.records.value).toHaveLength(150);
    expect(kline.notice.value).toBe("");

    // 2) 单序列返回 5001 行：截断为 5000 根并提示超出上限，且未拉取尾部的 liquidated 计为越界而非错贴第 5000 根
    const rows5001 = Array.from({ length: 5001 }, (_, i) => makeOhlcvRow(BASE + i * HOUR, 100 + i * 0.01));
    mocks.queryTimeSeriesRows.mockResolvedValueOnce({ rows: rows5001, page_result: { has_more: true } });
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([
      {
        bar_end_time: String(BASE + 5201 * HOUR),
        bar_start_time: String(BASE + 5200 * HOUR),
        action: "liquidated",
        prev_quantity: 1,
        quantity: 0,
        price: 150,
        value: 0
      }
    ]);
    await kline.openInstrumentKline("BTC-USDT", "spot");
    expect(kline.records.value).toHaveLength(5000);
    expect(kline.markers.value).toHaveLength(0);
    expect(kline.notice.value).toContain("超过单次 5000 根展示上限");
    expect(kline.notice.value).toContain("当前窗口展示 0/1 处信号");

    // 3) 多 series_tag 混在一起触及 5001 行：按选定 series_tag 补查单序列，避免多序列瓜分 limit 配额
    const mixedRows = Array.from({ length: 5001 }, (_, i) =>
      makeOhlcvRow(BASE + Math.floor(i / 2) * HOUR, 100, i % 3 === 0 ? "venue:okx" : "venue:binance")
    );
    const singleSeriesRows = Array.from({ length: 300 }, (_, i) => makeOhlcvRow(BASE + i * HOUR, 100, "venue:binance"));
    mocks.queryTimeSeriesRows.mockReset();
    mocks.queryTimeSeriesRows
      .mockResolvedValueOnce({ rows: mixedRows, page_result: { has_more: true } })
      .mockResolvedValueOnce({ rows: singleSeriesRows, page_result: { has_more: true } });
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([]);
    await kline.openInstrumentKline("BTC-USDT", "spot");
    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledTimes(2);
    expect(mocks.queryTimeSeriesRows).toHaveBeenNthCalledWith(
      2,
      expect.objectContaining({
        selectors: [{ subject_id: "BTC-USDT", frequency: "1h", series_tag: "venue:binance" }]
      })
    );
    expect(kline.records.value).toHaveLength(300);
    expect(kline.notice.value).toBe("");
  });

  it("加载在途期间 isLoadingTarget 按市场隔离，reset() 立即关闭加载提示并丢弃迟到响应", async () => {
    let resolveRows!: (value: any) => void;
    const pendingRows = new Promise(resolve => {
      resolveRows = resolve;
    });
    const knownTasks: FactorTask[] = [
      {
        task_id: "ft_spot",
        space_id: "crypto",
        source_dataset_id: "ds_kline_spot",
        frequency: "1h",
        name: "现货因子",
        result_dataset_id: "ds_f_spot",
        status: "enabled"
      }
    ];
    mocks.queryTimeSeriesRows.mockReturnValueOnce(pendingRows);
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([]);

    const kline = useReplayKline({
      spaceId: () => "crypto",
      selectedReplay: () => makeReplay(),
      series: () => [makeBar(BASE + HOUR)],
      knownTasks: () => knownTasks
    });

    const inflight = kline.openInstrumentKline("BTC-USDT", "spot");
    expect(kline.loading.value).toBe(true);
    expect(kline.isLoadingTarget("BTC-USDT", "spot")).toBe(true);
    expect(kline.isLoadingTarget("BTC-USDT", "swap")).toBe(false);
    expect(mocks.loading).toHaveBeenCalledTimes(1);

    // 在途时触发 reset()（切回放/卸载）：立即关闭 toast 并作废在途请求
    kline.reset();
    expect(mocks.loadingClose).toHaveBeenCalledTimes(1);
    expect(kline.loading.value).toBe(false);
    expect(kline.isLoadingTarget("BTC-USDT", "spot")).toBe(false);

    // 迟到的旧响应返回后不得重新打开弹窗或写入数据
    resolveRows({ rows: [makeOhlcvRow(BASE, 100)], page_result: { has_more: false } });
    await inflight;
    expect(kline.visible.value).toBe(false);
    expect(kline.records.value).toHaveLength(0);
  });

  it("提供 cutoffMs（OOS 遮盖）时截断 K 线查询右界并过滤切分点之后的 K 线与买卖信号", async () => {
    const cutoff = BASE + 3 * HOUR; // 仅保留 [BASE, BASE+3h) 内的 3 根 K 线与 bar_end_time <= cutoff 的信号
    const series = Array.from({ length: 10 }, (_, i) => makeBar(BASE + (i + 1) * HOUR));
    const win = computeReplayKlineWindow(makeReplay(), series, String(BASE + 2 * HOUR), 20, cutoff);
    expect(win).toEqual({ startMs: BASE, endMs: cutoff, truncated: false, totalBars: 10 });

    const knownTasks: FactorTask[] = [
      {
        task_id: "ft_swap",
        space_id: "crypto",
        source_dataset_id: "ds_kline_swap",
        frequency: "1h",
        name: "永续因子",
        result_dataset_id: "ds_f_swap",
        status: "enabled"
      }
    ];
    // 即使接口额外返回了切分点之后的 K 线，前端也必须按 timestamp < cutoffMs 兜底过滤
    mocks.queryTimeSeriesRows.mockResolvedValueOnce({
      rows: [
        makeOhlcvRow(BASE, 100),
        makeOhlcvRow(BASE + HOUR, 102),
        makeOhlcvRow(BASE + 2 * HOUR, 104),
        makeOhlcvRow(BASE + 3 * HOUR, 130),
        makeOhlcvRow(BASE + 4 * HOUR, 150)
      ],
      page_result: { has_more: false }
    });
    mocks.listReplayInstrumentEvents.mockResolvedValueOnce([
      {
        bar_end_time: String(BASE + 2 * HOUR),
        bar_start_time: String(BASE + HOUR),
        action: "open_long",
        prev_quantity: 0,
        quantity: 1,
        price: 102,
        value: 102
      },
      {
        bar_end_time: String(BASE + 5 * HOUR),
        bar_start_time: String(BASE + 4 * HOUR),
        action: "close_long",
        prev_quantity: 1,
        quantity: 0,
        price: 150,
        value: 0
      }
    ]);

    const kline = useReplayKline({
      spaceId: () => "crypto",
      selectedReplay: () => makeReplay(),
      series: () => series.slice(0, 3),
      knownTasks: () => knownTasks,
      cutoffMs: () => cutoff
    });
    await kline.openInstrumentKline("BTC-USDT", "swap", String(BASE + 2 * HOUR));

    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledWith(
      expect.objectContaining({
        time_range: {
          start_time: new Date(BASE).toISOString(),
          end_time: new Date(cutoff).toISOString()
        }
      })
    );
    expect(kline.visible.value).toBe(true);
    expect(kline.records.value.map(r => r.timestamp)).toEqual([BASE, BASE + HOUR, BASE + 2 * HOUR]);
    expect(kline.markers.value).toHaveLength(1);
    expect(kline.markers.value[0]).toMatchObject({ timestamp: BASE + HOUR, label: "开多" });
  });
});
