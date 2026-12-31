import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterAll, afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { RequestError } from "@/api/http";
import { ErrorCode } from "@/api/ret-info";
import type { MarginalContribution, Replay, ReplayComparison } from "@/api/strategy/types";

const mocks = vi.hoisted(() => ({
  compareReplays: vi.fn(),
  listReplayBars: vi.fn(),
  getFactorTask: vi.fn(),
  queryTimeSeriesRows: vi.fn(),
  chartSpecs: [] as any[],
  renderError: null as Error | null
}));

vi.mock("@/api/strategy", () => ({
  compareReplays: mocks.compareReplays,
  listReplayBars: mocks.listReplayBars,
  listReplayInstrumentEvents: vi.fn()
}));
vi.mock("@/api/factor", () => ({ getFactorTask: mocks.getFactorTask }));
vi.mock("@/api/storage/view", () => ({
  queryTimeSeriesRows: mocks.queryTimeSeriesRows,
  isViewColumnNotFoundError: () => false,
  isViewNotFoundError: () => false
}));
vi.mock("@visactor/vchart", () => ({
  default: class {
    constructor(spec: any) {
      mocks.chartSpecs.push(spec);
    }
    renderSync = vi.fn(() => {
      if (mocks.renderError) throw mocks.renderError;
    });
    release = vi.fn();
  }
}));

import ReplayCompare from "./replay-compare.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

const T0 = Date.UTC(2026, 0, 1);
const DAY = 86_400_000;

function deferred<T>() {
  let resolve!: (val: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeReplay(id: string, strategyId: string): Replay {
  return {
    replay_id: id,
    strategy_id: strategyId,
    dsl_yaml: "",
    dsl_hash: "h",
    space_id: "crypto",
    calendar: "crypto_24x7",
    input: "view",
    fill_mode: "close",
    compact_bars: false,
    pinned: false,
    tasks: { spot: { factor_task_id: "ft1", dataset_id: "ds1" } },
    start_time: String(T0),
    end_time: String(T0 + 70 * DAY),
    spot_fee_bps: 10,
    swap_fee_bps: 5,
    slippage_bps: 0,
    rebalance_threshold: 0,
    funding_column: "",
    status: "succeeded",
    progress_time: "0",
    metrics_json: JSON.stringify({ bars: 70, initial_equity: 100, total_return: 0.2, max_drawdown: 0.05 }),
    error: "",
    created_at: "0",
    updated_at: "0",
    instance_id: "",
    session_id: ""
  };
}

function makeMarginal(patch: Partial<MarginalContribution> = {}): MarginalContribution {
  return {
    normalized_base_weights: { r_alpha: 1 },
    candidate_id: "r_beta",
    candidate_weight: 0.2,
    before: {
      total_return: 0.18,
      annualized_return: 0.9,
      annualized_volatility: 0.2,
      daily_sharpe_ratio: 2.3,
      max_drawdown: 0.04
    },
    after: {
      total_return: 0.165,
      annualized_return: 0.84,
      annualized_volatility: 0.17,
      daily_sharpe_ratio: 2.55,
      max_drawdown: 0.032
    },
    delta_total_return: -0.015,
    delta_annualized_return: -0.06,
    delta_annualized_volatility: -0.03,
    delta_daily_sharpe_ratio: 0.25,
    delta_max_drawdown: -0.008,
    candidate_base_correlation: 0.22,
    candidate_base_downside_correlation: 0.88,
    base_downside_samples: 14,
    note: "基于对齐日收益固定比例近似合成，决定入池前请跑完整策略池回放验证",
    ...patch
  };
}

function makeComparison(patch: Partial<ReplayComparison> = {}): ReplayComparison {
  return {
    calendar: "crypto_24x7",
    annualization_days: 365,
    overlap_days: 65,
    overlap_start_time: String(T0),
    overlap_end_time: String(T0 + 65 * DAY),
    curve_times: [String(T0), String(T0 + DAY), String(T0 + 2 * DAY)],
    items: [
      {
        replay_id: "r_alpha",
        total_return: 0.18,
        annualized_return: 0.9,
        annualized_volatility: 0.2,
        daily_sharpe_ratio: 2.3,
        max_drawdown: 0.04,
        calmar_ratio: 22.5,
        excess_total_return: null,
        excess_annualized_return: null,
        tracking_error: null,
        information_ratio: null,
        cumulative_returns: [0, 0.05, 0.18],
        bankrupt_in_overlap: false
      },
      {
        replay_id: "r_beta",
        total_return: 0.09,
        annualized_return: 0.45,
        annualized_volatility: 0.16,
        daily_sharpe_ratio: 1.5,
        max_drawdown: 0.03,
        calmar_ratio: 15,
        excess_total_return: null,
        excess_annualized_return: null,
        tracking_error: null,
        information_ratio: null,
        cumulative_returns: [0, 0.03, 0.09],
        bankrupt_in_overlap: false
      }
    ],
    full_correlation: {
      samples: 65,
      min_samples: 60,
      insufficient_sample: false,
      rows: [
        { replay_id: "r_alpha", values: [1, 0.22] },
        { replay_id: "r_beta", values: [0.22, 1] }
      ]
    },
    downside_correlation: {
      samples: 14,
      min_samples: 20,
      insufficient_sample: true,
      rows: [
        { replay_id: "r_alpha", values: [1, 0.88] },
        { replay_id: "r_beta", values: [0.88, 1] }
      ]
    },
    benchmark_id: "",
    marginal: null,
    note: "",
    ...patch
  };
}

const mounted: Array<{ unmount: () => void }> = [];

beforeEach(() => {
  mocks.compareReplays.mockReset();
  mocks.listReplayBars.mockReset();
  mocks.getFactorTask.mockReset();
  mocks.queryTimeSeriesRows.mockReset();
  mocks.chartSpecs.length = 0;
  mocks.renderError = null;
});

afterEach(() => {
  mounted.splice(0).forEach(w => w.unmount());
});

afterAll(() => new Promise(resolve => setTimeout(resolve, 100)));

describe("ReplayCompare 服务端共同区间对比、相关矩阵与边际贡献", () => {
  it("默认调用服务端 CompareReplays 展示共同区间指标、爆仓标签、双相关矩阵与边际贡献预览（含样本不足门槛与权重回显）", async () => {
    const baseCmp = makeComparison({
      items: [{ ...makeComparison().items[0], bankrupt_in_overlap: true }, makeComparison().items[1]]
    });
    const withMarginalInsufficient = makeComparison({ marginal: makeMarginal({ base_downside_samples: 14 }) });
    const withMarginalSufficient = makeComparison({ marginal: makeMarginal({ base_downside_samples: 25 }) });
    mocks.compareReplays
      .mockResolvedValueOnce(baseCmp)
      .mockResolvedValueOnce(withMarginalInsufficient)
      .mockResolvedValueOnce(withMarginalSufficient);

    const wrapper = mount(ReplayCompare, {
      props: {
        replays: [makeReplay("r_alpha", "s1"), makeReplay("r_beta", "s2")],
        strategies: [
          { strategy_id: "s1", name: "动量" },
          { strategy_id: "s2", name: "反转" }
        ] as never,
        zone: "UTC",
        benchmark: false
      },
      global: { plugins: [ArcoVue] }
    });
    mounted.push(wrapper);
    await flushPromises();

    expect(mocks.compareReplays).toHaveBeenCalledWith({ replay_ids: ["r_alpha", "r_beta"], benchmark_id: undefined });
    expect(wrapper.text()).toContain("共同对齐 65 日");
    expect(wrapper.text()).toContain("18.00%");
    expect(wrapper.text()).toContain("最高两两相关 0.22");
    expect(wrapper.text()).toContain("爆仓");
    expect(wrapper.find(".corr-table").classes()).not.toContain("corr-muted");

    // 切换到下跌日相关矩阵（14 天 < 20 天）：必须置灰提示样本不足，不显示最高两两相关结论标签。
    const downRadio = wrapper.findAll("label").find(el => el.text().includes("组合下跌日"));
    expect(downRadio).toBeDefined();
    await downRadio!.find("input").setValue(true);
    await flushPromises();
    expect(wrapper.text()).toContain("样本不足（当前 14 天 < 20 天门槛）");
    expect(wrapper.text()).not.toContain("最高两两相关");
    expect(wrapper.find(".corr-table").classes()).toContain("corr-muted");

    // 点击“计算边际贡献”：不携带 benchmark_id，展示生效基准权重与样本不足隐藏下跌日相关数值。
    const calcBtn = wrapper.findAll("button").find(b => b.text().trim() === "计算边际贡献")!;
    expect(calcBtn).toBeDefined();
    await calcBtn.trigger("click");
    await flushPromises();

    expect(mocks.compareReplays).toHaveBeenLastCalledWith({
      replay_ids: ["r_alpha", "r_beta"],
      base_weights: { r_alpha: 1 },
      candidate_id: "r_beta",
      candidate_weight: 0.2
    });
    expect(wrapper.text()).toContain("决定入池前请跑完整策略池回放验证");
    expect(wrapper.text()).toContain("生效基准权重：动量（s1） · lpha 100.0%");
    expect(wrapper.text()).toContain("原基准下跌日相关（14 天）： 样本不足（暂不出结论）");
    expect(wrapper.text()).toContain("+0.25");
    expect(wrapper.text()).toContain("-0.80%");

    // 下跌日样本达到门槛（25 >= 20）时正常展示相关系数。
    await calcBtn.trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("原基准下跌日相关（25 天）： 0.88");

    // 修改候选占比或基准权重后立即清空陈旧的边际贡献结果。
    const weightInputs = wrapper.findAllComponents({ name: "InputNumber" });
    expect(weightInputs.length).toBeGreaterThanOrEqual(2);
    weightInputs[0].vm.$emit("update:modelValue", 30);
    await flushPromises();
    expect(wrapper.text()).not.toContain("决定入池前请跑完整策略池回放验证");
  });

  it("竞态保护：边际计算在途时切换基准、加载在途禁用边际按钮、对齐失败回退后旧边际响应不得回写", async () => {
    const initialCmp = makeComparison();
    const withBenchCmp = makeComparison({
      benchmark_id: "r_alpha",
      items: [
        {
          ...makeComparison().items[0],
          excess_total_return: 0,
          excess_annualized_return: 0,
          tracking_error: null,
          information_ratio: null
        },
        {
          ...makeComparison().items[1],
          excess_total_return: -0.09,
          excess_annualized_return: -0.45,
          tracking_error: 0.12,
          information_ratio: -3.75
        }
      ]
    });
    const staleMarginal1 = deferred<ReplayComparison>();
    const loadWithBench = deferred<ReplayComparison>();
    const staleMarginal2 = deferred<ReplayComparison>();
    const failAlign = deferred<ReplayComparison>();

    mocks.compareReplays
      .mockResolvedValueOnce(initialCmp) // 1. 首次对齐
      .mockReturnValueOnce(staleMarginal1.promise) // 2. 边际请求 1（在途）
      .mockReturnValueOnce(loadWithBench.promise) // 3. 切换基准（在途）
      .mockResolvedValueOnce(makeComparison({ marginal: makeMarginal({ base_downside_samples: 25 }) })) // 4. 边际成功
      .mockResolvedValueOnce(withBenchCmp) // 5. 再次切基准（已有 marginalResult 应保留）
      .mockReturnValueOnce(staleMarginal2.promise) // 6. 边际请求 2（在途）
      .mockReturnValueOnce(failAlign.promise); // 7. 切基准触发对齐失败回退

    mocks.listReplayBars.mockResolvedValue({
      items: [
        { bar_end_time: String(T0 + DAY), equity: 100 },
        { bar_end_time: String(T0 + 2 * DAY), equity: 105 }
      ],
      page: { total: 2 }
    });

    const wrapper = mount(ReplayCompare, {
      props: {
        replays: [makeReplay("r_alpha", "s1"), makeReplay("r_beta", "s2")],
        strategies: [
          { strategy_id: "s1", name: "动量" },
          { strategy_id: "s2", name: "反转" }
        ] as never,
        zone: "UTC",
        benchmark: false
      },
      global: { plugins: [ArcoVue] }
    });
    mounted.push(wrapper);
    await flushPromises();

    // 场景 1：点击边际计算（在途），随即切换基准。
    const calcBtn = () => wrapper.findAll("button").find(b => b.text().trim() === "计算边际贡献")!;
    await calcBtn().trigger("click");
    await flushPromises();

    const benchSelect = wrapper.findAllComponents({ name: "Select" })[0];
    benchSelect.vm.$emit("update:modelValue", "r_alpha");
    await flushPromises();

    // 场景 2：load 在途期间，计算边际贡献按钮必须禁用。
    expect(calcBtn().attributes("disabled")).toBeDefined();

    // 切换基准响应先返回：展示超额与 IR。
    loadWithBench.resolve(withBenchCmp);
    await flushPromises();
    expect(wrapper.text()).toContain("相对基准累计超额");
    expect(wrapper.text()).toContain("-3.75");

    // 迟到的旧边际响应返回：不得覆盖基准指标，也不得写入陈旧边际结果。
    staleMarginal1.resolve(makeComparison({ marginal: makeMarginal({ delta_daily_sharpe_ratio: 9.99 }) }));
    await flushPromises();
    expect(wrapper.text()).toContain("相对基准累计超额");
    expect(wrapper.text()).not.toContain("+9.99");

    // 正常算一次边际后，runMarginal 不得覆写带基准的 comparison（超额与 IR 行须保持存在）；再切换基准时 load 返回 marginal: null 不应清掉已算好的边际结果。
    await calcBtn().trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("决定入池前请跑完整策略池回放验证");
    expect(wrapper.text()).toContain("相对基准累计超额");
    expect(wrapper.text()).toContain("-3.75");

    benchSelect.vm.$emit("update:modelValue", "r_beta");
    await flushPromises();
    expect(wrapper.text()).toContain("决定入池前请跑完整策略池回放验证");

    // 场景 3：边际计算在途时切换基准且对齐失败回退，迟到的旧边际响应不得复活相关矩阵或边际区块。
    await calcBtn().trigger("click");
    await flushPromises();
    benchSelect.vm.$emit("update:modelValue", "r_alpha");
    await flushPromises();

    failAlign.reject(
      new RequestError("所选回放之间没有可对齐的共同交易日区间，无法对比", {
        ret_info: { code: ErrorCode.INVALID_PARAM, msg: "所选回放之间没有可对齐的共同交易日区间，无法对比" }
      })
    );
    await flushPromises();

    expect(wrapper.text()).toContain("已回退为各自起点完整曲线对比");
    expect(wrapper.find(".corr-table").exists()).toBe(false);
    // 回退状态下应隐藏基准下拉，并提供“重试对齐”按钮。
    expect(wrapper.findAllComponents({ name: "Select" })).toHaveLength(0);
    expect(wrapper.findAll("button").some(b => b.text().trim() === "重试对齐")).toBe(true);

    staleMarginal2.resolve(makeComparison({ marginal: makeMarginal({ delta_daily_sharpe_ratio: 8.88 }) }));
    await flushPromises();
    expect(wrapper.find(".corr-table").exists()).toBe(false);
    expect(wrapper.text()).not.toContain("+8.88");
  });

  it("共同区间模式叠加 BTC 基准传共同起止区间；切换各自起点模式与对齐模式正常重拉；晚到的策略目录就地重绘不重发 RPC", async () => {
    const cmp = makeComparison();
    mocks.compareReplays.mockResolvedValue(cmp);
    mocks.getFactorTask.mockResolvedValue({ source_dataset_id: "ds", frequency: "1d" });
    const value = (name: string, number: number) => ({ field_id: name, column_name: name, value: { double_value: number } });
    mocks.queryTimeSeriesRows.mockResolvedValue({
      rows: [
        {
          key: {
            time_series: { subject_id: "BTC-USDT", frequency: "1d", data_time: new Date(T0).toISOString(), series_tag: "s" }
          },
          fields: [value("open", 100), value("high", 110), value("low", 95), value("close", 110)]
        }
      ]
    });
    mocks.listReplayBars.mockResolvedValue({
      items: [
        { bar_end_time: String(T0 + DAY), equity: 100 },
        { bar_end_time: String(T0 + 2 * DAY), equity: 108 }
      ],
      page: { total: 2 }
    });

    const wrapper = mount(ReplayCompare, {
      props: {
        replays: [makeReplay("r_alpha", "s1"), makeReplay("r_beta", "s2")],
        strategies: [] as never,
        zone: "UTC",
        benchmark: true
      },
      global: { plugins: [ArcoVue] }
    });
    mounted.push(wrapper);
    await flushPromises();

    // BTC 基准请求应严格使用服务端返回的 overlap_start_time / overlap_end_time。
    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledWith(
      expect.objectContaining({
        time_range: {
          start_time: new Date(T0).toISOString(),
          end_time: new Date(T0 + 65 * DAY).toISOString()
        }
      })
    );
    expect(mocks.compareReplays).toHaveBeenCalledTimes(1);

    // 策略目录异步到达：对齐模式下就地重绘图例，不再重复调 compareReplays。
    await wrapper.setProps({
      strategies: [
        { strategy_id: "s1", name: "新动量" },
        { strategy_id: "s2", name: "新反转" }
      ] as never
    });
    await flushPromises();
    expect(mocks.compareReplays).toHaveBeenCalledTimes(1);
    expect(mocks.chartSpecs.at(-1).color.domain).toContain("新动量（s1） · lpha");

    // 切到“各自起点”模式后清掉相关矩阵并读取各回放逐期曲线；切回“共同区间对齐”重新调用服务端。
    const indivRadio = wrapper.findAll("label").find(el => el.text().includes("各自起点"))!;
    await indivRadio.find("input").setValue(true);
    await flushPromises();
    expect(wrapper.find(".corr-table").exists()).toBe(false);
    expect(mocks.listReplayBars).toHaveBeenCalledTimes(2);

    const alignedRadio = wrapper.findAll("label").find(el => el.text().includes("共同区间对齐"))!;
    await alignedRadio.find("input").setValue(true);
    await flushPromises();
    expect(mocks.compareReplays).toHaveBeenCalledTimes(2);
    expect(wrapper.find(".corr-table").exists()).toBe(true);
  });

  it("图表渲染异常与服务端 5xx 异常不会误回退成“无法对齐”或丢弃已算出的指标与相关矩阵", async () => {
    // 1. CompareReplays 成功但 VChart 渲染失败：保留服务端指标和相关矩阵，展示曲线读取失败，不触发回退提示。
    mocks.compareReplays.mockResolvedValueOnce(makeComparison());
    mocks.renderError = new Error("canvas init failed");

    const wrapper = mount(ReplayCompare, {
      props: {
        replays: [makeReplay("r_a", "s1"), makeReplay("r_b", "s2")],
        strategies: [] as never,
        zone: "UTC",
        benchmark: false
      },
      global: { plugins: [ArcoVue] }
    });
    mounted.push(wrapper);
    await flushPromises();

    expect(wrapper.text()).toContain("曲线读取失败：canvas init failed");
    expect(wrapper.text()).not.toContain("已回退为各自起点");
    expect(wrapper.find(".corr-table").exists()).toBe(true);
    expect(mocks.listReplayBars).not.toHaveBeenCalled();

    // 2. CompareReplays 返回非 INVALID_PARAM 的服务端内部错误：不静默回退成各自起点。
    mocks.renderError = null;
    mocks.compareReplays.mockRejectedValueOnce(
      new RequestError("服务暂时不可用", { ret_info: { code: ErrorCode.INNER_ERR, msg: "服务暂时不可用" } })
    );
    const retryBtn = wrapper.findAll("button").find(b => b.text().trim() === "重试")!;
    await retryBtn.trigger("click");
    await flushPromises();

    expect(wrapper.text()).toContain("曲线读取失败：服务暂时不可用");
    expect(wrapper.text()).not.toContain("已回退为各自起点");
    expect(mocks.listReplayBars).not.toHaveBeenCalled();
  });

  it("服务端返回 INVALID_PARAM（如无重叠区间）时展示提示、回退到各自起点完整曲线并支持重试对齐", async () => {
    mocks.compareReplays
      .mockRejectedValueOnce(
        new RequestError("所选回放之间没有可对齐的共同交易日区间，无法对比", {
          ret_info: { code: ErrorCode.INVALID_PARAM, msg: "所选回放之间没有可对齐的共同交易日区间，无法对比" }
        })
      )
      .mockResolvedValueOnce(makeComparison());
    mocks.listReplayBars.mockResolvedValue({
      items: [
        { bar_end_time: String(T0 + DAY), equity: 100 },
        { bar_end_time: String(T0 + 2 * DAY), equity: 105 }
      ],
      page: { total: 2 }
    });

    const wrapper = mount(ReplayCompare, {
      props: {
        replays: [makeReplay("r_a", "s1"), makeReplay("r_b", "s2")],
        strategies: [] as never,
        zone: "UTC",
        benchmark: false
      },
      global: { plugins: [ArcoVue] }
    });
    mounted.push(wrapper);
    await flushPromises();

    expect(wrapper.text()).toContain("没有可对齐的共同交易日区间");
    expect(wrapper.text()).toContain("已回退为各自起点完整曲线对比");
    expect(mocks.listReplayBars).toHaveBeenCalledTimes(2);
    expect(wrapper.find(".corr-table").exists()).toBe(false);

    const retryAlignBtn = wrapper.findAll("button").find(b => b.text().trim() === "重试对齐")!;
    await retryAlignBtn.trigger("click");
    await flushPromises();
    expect(mocks.compareReplays).toHaveBeenCalledTimes(2);
    expect(wrapper.find(".corr-table").exists()).toBe(true);
  });

  it("回放集合变更时立即清空旧对比结果，且回退加载期间策略目录到达后图例与数据系列名称完全一致", async () => {
    const nextCompare = deferred<ReplayComparison>();
    const bars1 = deferred<{ items: Array<{ bar_end_time: string; equity: number }>; page: { total: number } }>();
    const bars2 = deferred<{ items: Array<{ bar_end_time: string; equity: number }>; page: { total: number } }>();

    mocks.compareReplays.mockResolvedValueOnce(makeComparison()).mockReturnValueOnce(nextCompare.promise);
    mocks.listReplayBars.mockReturnValueOnce(bars1.promise).mockReturnValueOnce(bars2.promise);

    const wrapper = mount(ReplayCompare, {
      props: {
        replays: [makeReplay("r_alpha", "s1"), makeReplay("r_beta", "s2")],
        strategies: [] as never,
        zone: "UTC",
        benchmark: false
      },
      global: { plugins: [ArcoVue] }
    });
    mounted.push(wrapper);
    await flushPromises();
    expect(wrapper.find(".corr-table").exists()).toBe(true);

    // 1. 切换回放集合，在新的 compareReplays 尚未返回前，必须立即清空旧 comparison（不显示错位的旧矩阵）。
    await wrapper.setProps({
      replays: [makeReplay("r_alpha", "s1"), makeReplay("r_gamma", "s3")]
    });
    await flushPromises();
    expect(wrapper.find(".corr-table").exists()).toBe(false);

    // 2. 新集合对齐失败触发各自起点回退；在第一条曲线已返回、第二条仍在途期间策略目录到达。
    nextCompare.reject(
      new RequestError("所选回放之间没有可对齐的共同交易日区间，无法对比", {
        ret_info: { code: ErrorCode.INVALID_PARAM, msg: "所选回放之间没有可对齐的共同交易日区间，无法对比" }
      })
    );
    await flushPromises();

    bars1.resolve({
      items: [
        { bar_end_time: String(T0 + DAY), equity: 100 },
        { bar_end_time: String(T0 + 2 * DAY), equity: 110 }
      ],
      page: { total: 2 }
    });
    await flushPromises();

    // 第二条曲线尚未返回（loading=true）时策略目录到达：不得丢弃更新，也不得造成 series 与 color.domain 错位。
    await wrapper.setProps({
      strategies: [
        { strategy_id: "s1", name: "新动量" },
        { strategy_id: "s3", name: "新趋势" }
      ] as never
    });
    await flushPromises();

    bars2.resolve({
      items: [
        { bar_end_time: String(T0 + DAY), equity: 100 },
        { bar_end_time: String(T0 + 2 * DAY), equity: 105 }
      ],
      page: { total: 2 }
    });
    await flushPromises();

    const lastSpec = mocks.chartSpecs.at(-1);
    const pointSeries = new Set<string>(lastSpec.data[0].values.map((p: { series: string }) => p.series));
    expect(pointSeries).toEqual(new Set(["新动量（s1） · lpha", "新趋势（s3） · amma"]));
    expect(lastSpec.color.domain).toContain("新动量（s1） · lpha");
    expect(lastSpec.color.domain).toContain("新趋势（s3） · amma");
    // 不得触发多余的 listReplayBars 重读。
    expect(mocks.listReplayBars).toHaveBeenCalledTimes(2);
  });
});
