import { beforeEach, describe, expect, it, vi } from "vitest";

const { call, RequestError } = vi.hoisted(() => ({
  call: vi.fn(),
  RequestError: class RequestError extends Error {
    constructor(
      message: string,
      public readonly response?: { ret_info?: { code?: number; msg?: string } }
    ) {
      super(message);
    }
    hasCode(...codes: number[]) {
      const code = this.response?.ret_info?.code;
      return code !== undefined && codes.includes(code);
    }
  }
}));
vi.mock("@/api/http", () => ({ call, RequestError }));

import { TotalState } from "@/api/page";
import {
  compareReplays,
  confirmInstance,
  createInstance,
  evaluateReplaySplit,
  getReplay,
  getStrategyDisplaySettings,
  getStrategyResult,
  setStrategyDisplaySettings,
  listInstances,
  listReplays,
  listStrategies,
  listStrategyResults,
  listStrategyTargets,
  listReplayBars,
  listReplayInstrumentEvents,
  startReplay,
  validateStrategy
} from "./index";

describe("strategy API", () => {
  beforeEach(() => call.mockReset());

  it("lists definitions and keeps service errors visible", async () => {
    call.mockResolvedValueOnce({
      strategies: [{ strategy_id: "momentum", name: "动量", dsl_yaml: "name: 动量", dsl_hash: "sha256:abc" }],
      page_result: { page: 1, size: 20, total: 1, has_more: false, total_state: TotalState.EXACT }
    });
    await expect(listStrategies({ page: 1, size: 20 })).resolves.toMatchObject({
      items: [{ strategy_id: "momentum", name: "动量", dsl_hash: "sha256:abc" }],
      page: { page: 1, size: 20, total: 1, has_more: false, total_state: TotalState.EXACT }
    });
    expect(call).toHaveBeenLastCalledWith("strategy", "ListStrategies", { page: { page: 1, size: 20 } });
    call.mockRejectedValueOnce(new RequestError("upstream EOF", { ret_info: { code: 13, msg: "upstream EOF" } }));
    await expect(listStrategies()).rejects.toThrow("upstream EOF");
  });

  it("creates a disabled instance bound to one factor task", async () => {
    call.mockResolvedValueOnce({
      instance: {
        instance_id: "i-1",
        strategy_id: "s-1",
        strategy_name: "动量",
        space_id: "space-1",
        factor_tasks: { swap: "ftask_a" },
        enabled: false
      }
    });
    const instance = await createInstance({ strategy_id: "s-1", factor_tasks: { swap: "ftask_a" }, logical_account_id: "" });
    expect(call).toHaveBeenCalledWith("strategy", "CreateStrategyInstance", {
      instance: { strategy_id: "s-1", factor_tasks: { swap: "ftask_a" }, logical_account_id: "", enabled: false }
    });
    expect(instance).toMatchObject({
      instance_id: "i-1",
      strategy_name: "动量",
      factor_tasks: { swap: "ftask_a" },
      resolved_json: "{}",
      health: "ok"
    });
  });

  it("confirms a trial instance for its session and keeps confirmed_at", async () => {
    call.mockResolvedValueOnce({
      instance: { instance_id: "i-1", enabled: true, logical_account_id: "la-1", confirmed_at: "1794704400000" }
    });
    const instance = await confirmInstance("i-1", "session-1");
    expect(call).toHaveBeenCalledWith("strategy", "ConfirmStrategyInstance", { instance_id: "i-1", session_id: "session-1" });
    expect(instance.confirmed_at).toBe("1794704400000");
    call.mockResolvedValueOnce({
      instances: [{ instance_id: "i-2", enabled: true }],
      page_result: { page: 1, size: 20, total: 1, has_more: false }
    });
    const page = await listInstances();
    expect(page.items[0].confirmed_at).toBe("0");
    expect(page.page).toMatchObject({ page: 1, size: 20, total: 1, has_more: false });
  });

  // WA3：待生效的原因由后端给出，前端不再自己看补齐记录推导。
  it("keeps the pending reason the backend gives for an instance", async () => {
    call.mockResolvedValueOnce({
      instances: [
        { instance_id: "i-1", enabled: true, pending_reason: "history_seeding" },
        { instance_id: "i-2", enabled: true }
      ],
      page_result: { page: 1, size: 20, total: 2, has_more: false }
    });
    const page = await listInstances();
    expect(page.items.map(item => item.pending_reason)).toEqual(["history_seeding", ""]);
  });

  it("reads results with status, skip reason and explanation items", async () => {
    call.mockResolvedValueOnce({
      targets: [],
      session_id: "s1",
      bar_end_time: "1788656400000",
      valid_until: "1788663600000",
      result_id: "r1"
    });
    call.mockResolvedValueOnce({
      results: [
        { result_id: "r1", bar_end_time: "1788656400000", status: "skipped", skip_reason: "factor_missing", targets: [] }
      ],
      page_result: { page: 2, size: 10, total: 1, has_more: false }
    });
    call.mockResolvedValueOnce({
      result: { result_id: "r1", status: "ok" },
      items: [
        { rule_id: "r", instrument_id: "BTC-USDT", stage: "weighted", rank: 1, weight: "0.5", scale: "0.8" },
        { rule_id: "r", instrument_id: "ETH-USDT", stage: "weighted", rank: 2, weight: "0.5" }
      ],
      dsl_yaml: "name: a",
      resolved_json: '{"dataset_id":"d"}'
    });
    await expect(listStrategyTargets("i-1")).resolves.toMatchObject({ session_id: "s1", result_id: "r1" });
    const page = await listStrategyResults("i-1", { session_id: "s1", page: 2, size: 10 });
    expect(page.items[0]).toMatchObject({ status: "skipped", skip_reason: "factor_missing", summary_json: "{}" });
    expect(page.page).toMatchObject({ page: 2, size: 10, total: 1, has_more: false });
    const detail = await getStrategyResult("r1");
    expect(detail.items[0]).toMatchObject({ rule_id: "r", rank: 1, weight: "0.5", scale: "0.8" });
    // 规则没写 scale 时为空串，系数列据此隐藏
    expect(detail.items[1].scale).toBe("");
    expect(detail.dsl_yaml).toBe("name: a");
    expect(call).toHaveBeenNthCalledWith(2, "strategy", "ListStrategyResults", {
      instance_id: "i-1",
      session_id: "s1",
      page: { page: 2, size: 10 }
    });
  });

  it("returns the server's diagnostics when validation is rejected as an invalid parameter", async () => {
    call.mockRejectedValueOnce(
      new RequestError("列 momentum_99 不存在于 View view_a", {
        ret_info: { code: 1, msg: "列 momentum_99 不存在于 View view_a" },
        diagnostics: ["列 momentum_99 不存在于 View view_a", "规则 r2 引用了未知列", ""]
      })
    );
    const result = await validateStrategy("name: x", { spot: "ftask_a" });
    expect(result.diagnostics).toEqual(["列 momentum_99 不存在于 View view_a", "规则 r2 引用了未知列"]);
    expect(result.trial).toBeNull();
    expect(call).toHaveBeenCalledWith("strategy", "ValidateStrategy", {
      dsl_yaml: "name: x",
      factor_tasks: { spot: "ftask_a" }
    });
  });

  it("falls back to the error message when a rejected validation carries no diagnostics", async () => {
    call.mockRejectedValueOnce(new RequestError("YAML 无法解析", { ret_info: { code: 1, msg: "YAML 无法解析" } }));
    await expect(validateStrategy("::")).resolves.toMatchObject({ diagnostics: ["YAML 无法解析"] });
  });

  it("keeps transport, auth and server errors as request errors", async () => {
    const network = new RequestError("Network Error");
    call.mockRejectedValueOnce(network);
    await expect(validateStrategy("name: x")).rejects.toBe(network);
    const internal = new RequestError("内部错误", { ret_info: { code: 4, msg: "内部错误" } });
    call.mockRejectedValueOnce(internal);
    await expect(validateStrategy("name: x")).rejects.toBe(internal);
    const other = new Error("框架错误");
    call.mockRejectedValueOnce(other);
    await expect(validateStrategy("name: x")).rejects.toBe(other);
  });

  it("passes success-path diagnostics (trial notes) through untouched", async () => {
    call.mockResolvedValueOnce({
      diagnostics: ["试算未完成：View 暂无数据"],
      resolved_json: '{"dataset_id":"d"}',
      requirement: {
        pool: true,
        market_declared: true,
        task_keys: ["spot"],
        tuned: false,
        pool_allocation_method: "drift",
        pool_drift_start: "2026-01-01T00:00:00Z"
      }
    });
    await expect(validateStrategy("name: x", { spot: "ftask_a" })).resolves.toMatchObject({
      diagnostics: ["试算未完成：View 暂无数据"],
      resolved_json: '{"dataset_id":"d"}',
      trial: null,
      requirement: {
        pool: true,
        tuned: false,
        poolAllocationMethod: "drift",
        poolDriftStart: "2026-01-01T00:00:00Z"
      }
    });
  });

  it("omits the enabled filter unless it is a boolean", async () => {
    call.mockResolvedValue({ instances: [], page_result: { page: 1, size: 20, total: 0, has_more: false } });
    await listInstances({ enabled: "" as unknown as boolean });
    await listInstances({ enabled: false });
    expect(call.mock.calls[0][2]).toMatchObject({ enabled: undefined, page: { page: 1, size: 20 } });
    expect(call.mock.calls[1][2]).toMatchObject({ enabled: false, page: { page: 1, size: 20 } });
  });

  it("starts a replay with the requested window and fee", async () => {
    call.mockResolvedValueOnce({
      replay: {
        replay_id: "p1",
        status: "queued",
        spot_fee_bps: 10,
        tasks: { spot: { factor_task_id: "ftask_a", dataset_id: "dataset_factor_a" } },
        dsl_hash: "sha256:x"
      },
      bar_count: 30,
      first_bar_end: "1788224400000",
      last_bar_end: "1788328800000"
    });
    await expect(
      startReplay({
        instance_id: "i-1",
        factor_tasks: { spot: "ftask_a" },
        start_time: 1788220800000,
        end_time: 1790726400000,
        spot_fee_bps: 10,
        swap_fee_bps: 0,
        slippage_bps: 0,
        rebalance_threshold: 0
      })
    ).resolves.toMatchObject({
      replay: {
        replay_id: "p1",
        status: "queued",
        spot_fee_bps: 10,
        tasks: { spot: { factor_task_id: "ftask_a" } },
        dsl_hash: "sha256:x"
      },
      bar_count: 30,
      last_bar_end: "1788328800000"
    });
  });

  it("reads replay bars in brief or full pages", async () => {
    call.mockResolvedValueOnce({
      bars: [
        {
          bar_end_time: "t",
          equity: 1.2,
          spot_value: 0.4,
          swap_value: -0.2,
          swap_gross_value: 1.6,
          holdings: 3,
          skip_reason: "no_data"
        }
      ],
      page_result: { page: 2, size: 2000, total: 1, has_more: false }
    });
    const page = await listReplayBars("p1", { page: 2, size: 2000, brief: true });
    expect(call).toHaveBeenLastCalledWith("strategy", "ListReplayBars", {
      replay_id: "p1",
      page: { page: 2, size: 2000 },
      brief: true
    });
    expect(page.items[0]).toMatchObject({
      equity: 1.2,
      spot_value: 0.4,
      swap_value: -0.2,
      swap_gross_value: 1.6,
      holdings: 3,
      skip_reason: "no_data",
      targets: []
    });
    expect(page.page).toMatchObject({ page: 2, size: 2000, total: 1, has_more: false });
  });

  it("reads replay instrument events with market parameter", async () => {
    call.mockResolvedValueOnce({
      events: [
        {
          bar_end_time: "1788310800000",
          bar_start_time: "1788307200000",
          action: "open_long",
          prev_quantity: 0,
          quantity: 1.5,
          price: 100.5,
          value: 150.75
        }
      ]
    });
    const events = await listReplayInstrumentEvents("p1", {
      instrument_id: "BTC-USDT",
      market: "swap"
    });
    expect(call).toHaveBeenLastCalledWith("strategy", "ListReplayInstrumentEvents", {
      replay_id: "p1",
      instrument_id: "BTC-USDT",
      market: "swap"
    });
    expect(events).toEqual([
      {
        bar_end_time: "1788310800000",
        bar_start_time: "1788307200000",
        action: "open_long",
        prev_quantity: 0,
        quantity: 1.5,
        price: 100.5,
        value: 150.75
      }
    ]);
  });

  it("silences the global error toast for background polling requests", async () => {
    call.mockResolvedValueOnce({ replays: [], page_result: { page: 1, size: 20, total: 0, has_more: false } });
    await listReplays({ page: 1, size: 20 });
    expect(call).toHaveBeenLastCalledWith("strategy", "ListReplays", { page: { page: 1, size: 20 } });
    call.mockResolvedValueOnce({ replay: { replay_id: "p1" } });
    await getReplay("p1");
    expect(call).toHaveBeenLastCalledWith("strategy", "GetReplay", { replay_id: "p1" });

    call.mockResolvedValueOnce({
      split_time: "1788310800000",
      in_sample: {
        bars: 12,
        ok_bars: 12,
        first_bar_end: "1788224400000",
        last_bar_end: "1788310800000",
        total_return: 0.12,
        annualized_return: 0.45,
        max_drawdown: 0.03,
        sharpe_ratio: 2.1,
        daily_sharpe_ratio: 1.8,
        average_turnover: 0.15
      },
      out_of_sample: {
        bars: 8,
        ok_bars: 8,
        first_bar_end: "1788397200000",
        last_bar_end: "1788483600000",
        total_return: 0.06,
        max_drawdown: 0.02,
        sharpe_ratio: 1.4,
        average_turnover: 0.12
      },
      sharpe_consistency: 0.6667,
      note: "样本外区间不足一周"
    });
    const split = await evaluateReplaySplit("p1", 1788310800000);
    expect(call).toHaveBeenLastCalledWith("strategy", "EvaluateReplaySplit", {
      replay_id: "p1",
      split_time: 1788310800000
    });
    expect(split.split_time).toBe("1788310800000");
    expect(split.in_sample.bars).toBe(12);
    expect(split.in_sample.daily_sharpe_ratio).toBe(1.8);
    expect(split.out_of_sample.annualized_return).toBeNull();
    expect(split.out_of_sample.daily_sharpe_ratio).toBeNull();
    expect(split.sharpe_consistency).toBe(0.6667);
    expect(split.daily_sharpe_consistency).toBeNull();
    expect(split.note).toBe("样本外区间不足一周");

    call.mockResolvedValueOnce({
      calendar: "crypto_24x7",
      annualization_days: 365,
      overlap_days: 65,
      overlap_start_time: "1788220800000",
      overlap_end_time: "1793836800000",
      curve_times: ["1788220800000", "1788307200000"],
      items: [
        {
          replay_id: "p1",
          total_return: 0.15,
          annualized_return: 0.82,
          annualized_volatility: 0.2,
          daily_sharpe_ratio: 2.1,
          max_drawdown: 0.04,
          calmar_ratio: 20.5,
          excess_total_return: 0.05,
          excess_annualized_return: 0.25,
          tracking_error: 0.1,
          information_ratio: 2.5,
          cumulative_returns: [0, 0.02],
          bankrupt_in_overlap: false
        },
        {
          replay_id: "p2",
          total_return: 0.1,
          max_drawdown: 0.03,
          cumulative_returns: [0, 0.01]
        }
      ],
      full_correlation: {
        samples: 65,
        min_samples: 60,
        insufficient_sample: false,
        rows: [
          { replay_id: "p1", cells: [{ value: 1 }, { value: 0.25 }] },
          { replay_id: "p2", cells: [{ value: 0.25 }, { value: 1 }] }
        ]
      },
      downside_correlation: {
        samples: 18,
        min_samples: 20,
        insufficient_sample: true,
        rows: [
          { replay_id: "p1", cells: [{ value: 1 }, {}] },
          { replay_id: "p2", cells: [{}, { value: 1 }] }
        ]
      },
      benchmark_id: "p2",
      marginal: {
        normalized_base_weights: { p1: 1 },
        candidate_id: "p2",
        candidate_weight: 0.2,
        before: { total_return: 0.15, daily_sharpe_ratio: 2.1, max_drawdown: 0.04 },
        after: { total_return: 0.145, daily_sharpe_ratio: 2.3, max_drawdown: 0.032 },
        delta_total_return: -0.005,
        delta_daily_sharpe_ratio: 0.2,
        delta_max_drawdown: -0.008,
        candidate_base_correlation: 0.25,
        base_downside_samples: 18,
        note: "固定比例近似"
      },
      note: "下跌日不足"
    });
    const cmp = await compareReplays({
      replay_ids: ["p1", "p2"],
      benchmark_id: "p2",
      base_weights: { p1: 1 },
      candidate_id: "p2",
      candidate_weight: 0.2
    });
    expect(call).toHaveBeenLastCalledWith("strategy", "CompareReplays", {
      replay_ids: ["p1", "p2"],
      benchmark_id: "p2",
      base_weights: { p1: 1 },
      candidate_id: "p2",
      candidate_weight: 0.2
    });
    expect(cmp.overlap_days).toBe(65);
    expect(cmp.items[0].information_ratio).toBe(2.5);
    expect(cmp.items[1].information_ratio).toBeNull();
    expect(cmp.full_correlation.rows[0].values).toEqual([1, 0.25]);
    expect(cmp.downside_correlation.insufficient_sample).toBe(true);
    expect(cmp.downside_correlation.rows[0].values).toEqual([1, null]);
    expect(cmp.marginal?.delta_daily_sharpe_ratio).toBe(0.2);
    expect(cmp.marginal?.delta_max_drawdown).toBe(-0.008);
  });
});

describe("strategy factor parameters API", () => {
  beforeEach(() => call.mockReset());

  it("reads and saves the display settings with empty defaults", async () => {
    call.mockResolvedValueOnce({});
    await expect(getStrategyDisplaySettings("i-1")).resolves.toEqual({ categories: [], members: [], columns: [] });
    expect(call).toHaveBeenLastCalledWith("strategy", "GetStrategyDisplaySettings", { instance_id: "i-1" });

    const hidden = { categories: ["volume"], members: [], columns: ["fast_bias"] };
    call.mockResolvedValueOnce({ hidden });
    await expect(setStrategyDisplaySettings("i-1", hidden)).resolves.toEqual(hidden);
    expect(call).toHaveBeenLastCalledWith("strategy", "SetStrategyDisplaySettings", { instance_id: "i-1", hidden });
  });
});
