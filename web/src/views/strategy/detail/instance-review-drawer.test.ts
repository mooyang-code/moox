import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ref } from "vue";
import type { Replay, StrategyInstance } from "@/api/strategy/types";
import type { LogicalAccount } from "@/api/trade/types";

const mocks = vi.hoisted(() => ({
  routerPush: vi.fn(),
  listReplays: vi.fn(),
  getReplay: vi.fn(),
  startReplay: vi.fn(),
  cancelReplay: vi.fn(),
  readAllBars: vi.fn(),
  getPortfolioPerformance: vi.fn(),
  listFills: vi.fn(),
  listOperatorActions: vi.fn(),
  vchartRenderSync: vi.fn(),
  vchartRelease: vi.fn(),
  pollCallback: null as null | (() => Promise<void>)
}));

vi.mock("vue-router", () => ({ useRouter: () => ({ push: mocks.routerPush }) }));
vi.mock("@/hooks/useDisplayZone", () => ({ useDisplayZone: () => ref("UTC") }));
vi.mock("@/hooks/usePolling", () => ({
  usePolling: (fn: () => Promise<void>) => {
    mocks.pollCallback = fn;
    return { run: fn };
  }
}));
vi.mock("@/api/strategy", () => ({
  listReplays: mocks.listReplays,
  getReplay: mocks.getReplay,
  startReplay: mocks.startReplay,
  cancelReplay: mocks.cancelReplay
}));
vi.mock("@/views/strategy/replay/compare-model", () => ({
  readAllBars: mocks.readAllBars
}));
vi.mock("@/api/trade", () => ({
  getPortfolioPerformance: mocks.getPortfolioPerformance,
  listFills: mocks.listFills,
  listOperatorActions: mocks.listOperatorActions
}));
vi.mock("@visactor/vchart", () => ({
  default: class MockVChart {
    renderSync = mocks.vchartRenderSync;
    release = mocks.vchartRelease;
  }
}));

import InstanceReviewDrawer from "./instance-review-drawer.vue";

const stubs = {
  "a-drawer": {
    props: ["visible", "title"],
    emits: ["cancel"],
    template: '<div v-if="visible" class="drawer-stub"><h3>{{ title }}</h3><slot /></div>'
  },
  "a-alert": { props: ["type"], template: '<div class="alert-stub" :data-type="type"><slot /><slot name="action" /></div>' },
  "a-select": {
    props: ["modelValue", "size", "placeholder"],
    emits: ["update:modelValue", "change"],
    template:
      "<select :value=\"modelValue\" @change=\"$emit('update:modelValue', $event.target.value); $emit('change', $event.target.value)\"><slot /></select>"
  },
  "a-option": { props: ["value"], template: '<option :value="value"><slot /></option>' },
  "a-input-number": {
    props: ["modelValue", "size", "min", "max", "step"],
    emits: ["update:modelValue", "change"],
    template:
      '<input type="number" :value="modelValue" @input="$emit(\'update:modelValue\', Number($event.target.value)); $emit(\'change\', Number($event.target.value))" />'
  },
  "a-input": {
    props: ["modelValue", "size", "placeholder", "allowClear"],
    emits: ["update:modelValue"],
    template: '<input :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />'
  },
  "a-button": {
    props: ["disabled", "loading", "size", "type", "status"],
    emits: ["click"],
    template: '<button :disabled="disabled" @click="$emit(\'click\')"><slot /></button>'
  },
  "a-space": { template: "<div><slot /></div>" },
  "a-spin": { template: "<div><slot /></div>" },
  "a-empty": { props: ["description"], template: '<div class="empty-stub">{{ description }}</div>' }
};

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const T0 = Date.parse("2026-06-01T00:00:00Z");
const DAY = 86_400_000;

function makeInstance(overrides: Partial<StrategyInstance> = {}): StrategyInstance {
  return {
    instance_id: "inst-1",
    strategy_id: "strat-1",
    strategy_name: "动量策略",
    space_id: "crypto",
    factor_tasks: { spot: "task-1" },
    logical_account_id: "la-1",
    enabled: true,
    session_id: "sess-1",
    resolved_json: JSON.stringify({ calendar: "crypto_24x7", bar: "1h", tasks: { spot: { factor_task_id: "task-1" } } }),
    health: "ok",
    created_at: String(T0 - DAY),
    updated_at: String(T0),
    missing_factor_tasks: [],
    confirmed_at: String(T0),
    pending_reason: "",
    bar: "1h",
    last_bar_end_time: "0",
    last_status: "",
    last_skip_reason: "",
    target_bar_end_time: "0",
    target_valid_until: "0",
    target_count: 0,
    ...overrides
  };
}

function makeReplay(overrides: Partial<Replay> = {}): Replay {
  return {
    replay_id: "rep-1",
    strategy_id: "strat-1",
    dsl_yaml: "name: demo\n",
    space_id: "crypto",
    tasks: { spot: { factor_task_id: "task-1", dataset_id: "ds-1" } },
    start_time: String(T0),
    end_time: String(T0 + 2 * DAY),
    spot_fee_bps: 10,
    swap_fee_bps: 0,
    slippage_bps: 0,
    rebalance_threshold: 0.05,
    funding_column: "",
    status: "succeeded",
    progress_time: "0",
    metrics_json: JSON.stringify({
      bars: 2,
      ok_bars: 2,
      skipped_bars: 0,
      initial_equity: 1000,
      final_equity: 1100,
      calendar_version: "2026.1",
      program_version: "v0.9.0",
      limitations: []
    }),
    error: "",
    created_at: String(T0 + 2 * DAY),
    updated_at: String(T0 + 2 * DAY),
    dsl_hash: "sha256:sesshash",
    instance_id: "inst-1",
    session_id: "sess-1",
    calendar: "crypto_24x7",
    input: "view",
    ...overrides
  };
}

describe("InstanceReviewDrawer", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.pollCallback = null;
    mocks.listReplays.mockResolvedValue({ items: [], page: { page: 1, size: 100, total: 0, has_more: false } });
    mocks.readAllBars.mockResolvedValue([
      { bar_end_time: String(T0), equity: 1000, turnover: 0.5 },
      { bar_end_time: String(T0 + DAY), equity: 1100, turnover: 0 }
    ]);
    mocks.getPortfolioPerformance.mockResolvedValue({
      curve: [
        { bucket_time: String(T0), equity: "1000", nav: "1.0" },
        { bucket_time: String(T0 + DAY), equity: "1080", nav: "1.08" }
      ],
      cashflows: [],
      pending_cashflow_count: 0
    });
    mocks.listFills.mockResolvedValue({
      fills: [{ traded_at: String(T0 + 3600_000) }],
      page_result: { page: 1, size: 500, total: 1, has_more: false }
    });
    mocks.listOperatorActions.mockResolvedValue({
      actions: [],
      page_result: { page: 1, size: 100, total: 0, has_more: false }
    });
  });

  it("打开抽屉时自动加载当前会话已有复核回放，渲染对比表、图表、证据栏与已知差别", async () => {
    const replay = makeReplay();
    mocks.listReplays.mockResolvedValueOnce({ items: [replay], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(replay);
    mocks.listOperatorActions.mockResolvedValueOnce({
      actions: [{ action_id: "op-1" }],
      page_result: { page: 1, size: 100, total: 1, has_more: false }
    });

    const wrapper = mount(InstanceReviewDrawer, {
      props: {
        visible: true,
        instance: makeInstance(),
        logicalAccount: null,
        currentStrategyDslHash: "sha256:newhash"
      },
      global: { stubs }
    });
    await flushPromises();

    expect(mocks.getReplay).toHaveBeenCalledWith("rep-1");
    expect(mocks.vchartRenderSync).toHaveBeenCalledTimes(1);
    expect(wrapper.text()).toContain("10.00%");
    expect(wrapper.text()).toContain("8.00%");
    expect(wrapper.text()).toContain("-2.00 个百分点");
    expect(wrapper.text()).toContain("仅作事实展示，不下结论");
    expect(wrapper.text()).toContain("不影响本次对比可比性");
    expect(wrapper.text()).toContain("回放与实时已知差别");
    expect(wrapper.text()).toContain("v0.9.0");

    wrapper.unmount();
    expect(mocks.vchartRelease).toHaveBeenCalled();
  });

  it("使用会话固化 DSL 发起复核回放，并在轮询完成后展示对比，支持跳转完整回放页", async () => {
    const running = makeReplay({ replay_id: "rep-new", status: "running", progress_time: String(T0 + 3600_000) });
    const done = makeReplay({ replay_id: "rep-new", status: "succeeded" });
    mocks.startReplay.mockResolvedValueOnce({ replay: running, bar_count: 24, first_bar_end: "0", last_bar_end: "0" });
    mocks.getReplay.mockResolvedValueOnce(done);

    const account = {
      order_settings: { rebalance_threshold_mode: "TARGET_RATIO", rebalance_threshold_ratio: "0.03" }
    } as unknown as LogicalAccount;

    const wrapper = mount(InstanceReviewDrawer, {
      props: {
        visible: true,
        instance: makeInstance({
          resolved_json: JSON.stringify({
            calendar: "crypto_24x7",
            bar: "1h",
            factor_params: { ma__var: [{ name: "w" }] },
            tasks: { spot: {} }
          })
        }),
        logicalAccount: account
      },
      global: { stubs }
    });
    await flushPromises();

    const startBtn = wrapper.findAll("button").find(b => b.text() === "发起复核回放")!;
    await startBtn.trigger("click");
    await flushPromises();

    expect(mocks.startReplay).toHaveBeenCalledWith(
      expect.objectContaining({
        instance_id: "inst-1",
        rebalance_threshold: 0.03,
        input: "compute"
      })
    );
    expect(wrapper.text()).toContain("运行中");

    await mocks.pollCallback?.();
    await flushPromises();
    expect(wrapper.text()).toContain("复核对比结果");

    const openFullBtn = wrapper.findAll("button").find(b => b.text() === "在回放页查看完整明细")!;
    await openFullBtn.trigger("click");
    expect(mocks.routerPush).toHaveBeenCalledWith({
      name: "strategy-tasks",
      query: { tab: "replay", replay_id: "rep-new" }
    });
    expect(wrapper.emitted("close")).toBeTruthy();
  });

  it("发起新回放时作废晚返回的旧列表与旧对比请求，避免覆盖新回放状态", async () => {
    const slowList = deferred<{ items: Replay[]; page: { page: number; size: number; total: number; has_more: boolean } }>();
    mocks.listReplays.mockReturnValueOnce(slowList.promise);

    const created = makeReplay({ replay_id: "rep-fresh", status: "running" });
    mocks.startReplay.mockResolvedValueOnce({ replay: created, bar_count: 10, first_bar_end: "0", last_bar_end: "0" });

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });

    // 历史列表还在路上时，用户直接点发起新回放
    const startBtn = wrapper.findAll("button").find(b => b.text() === "发起复核回放")!;
    await startBtn.trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("rep-fresh");

    // 此时旧的 listReplays 才晚返回，不能覆盖 sessionReplays 或拉取旧回放
    const staleOld = makeReplay({ replay_id: "rep-stale", status: "succeeded" });
    slowList.resolve({ items: [staleOld], page: { page: 1, size: 100, total: 1, has_more: false } });
    await flushPromises();

    expect(mocks.getReplay).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain("rep-fresh");
    expect(wrapper.text()).not.toContain("rep-stale");
  });

  it("切换已完成的回放前立即清空旧对比表与图表，并跳过确认前旧回放的 Trade 查询", async () => {
    const repA = makeReplay({ replay_id: "rep-a", status: "succeeded" });
    const repPre = makeReplay({
      replay_id: "rep-pre",
      status: "succeeded",
      start_time: String(T0 - 3 * DAY),
      end_time: String(T0 - DAY)
    });
    const slowGetPre = deferred<Replay>();
    mocks.listReplays.mockResolvedValueOnce({
      items: [repA, repPre],
      page: { page: 1, size: 100, total: 2, has_more: false }
    });
    mocks.getReplay.mockResolvedValueOnce(repA).mockReturnValueOnce(slowGetPre.promise);

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();
    expect(wrapper.text()).toContain("10.00%");

    // 切换到 rep-pre：新请求尚未返回前，旧回放结果区与数字应立即隐藏，不闪烁空状态
    const select = wrapper.findAll("select")[0];
    await select.setValue("rep-pre");
    await flushPromises();
    expect(wrapper.text()).not.toContain("10.00%");
    expect(wrapper.text()).not.toContain("复核对比结果");
    expect(wrapper.text()).not.toContain("暂无可叠加绘制的曲线数据");

    // rep-pre 早于确认下单时刻：应跳过 Trade 的绩效/成交/人工操作接口
    mocks.getPortfolioPerformance.mockClear();
    mocks.listFills.mockClear();
    mocks.listOperatorActions.mockClear();
    mocks.readAllBars.mockResolvedValueOnce([{ bar_end_time: String(T0 - 2 * DAY), equity: 1000, turnover: 0 }]);
    slowGetPre.resolve(repPre);
    await flushPromises();

    expect(mocks.getPortfolioPerformance).not.toHaveBeenCalled();
    expect(mocks.listFills).not.toHaveBeenCalled();
    expect(mocks.listOperatorActions).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain("早于确认下单时刻");
  });

  it("发起新回放失败时保留原回放的对比结果与图表，不丢失已有视图", async () => {
    const repA = makeReplay({ replay_id: "rep-a", status: "succeeded" });
    mocks.listReplays.mockResolvedValueOnce({ items: [repA], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(repA);
    mocks.startReplay.mockRejectedValueOnce(new Error("View 保留期不足"));

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();
    expect(wrapper.text()).toContain("10.00%");

    const startBtn = wrapper.findAll("button").find(b => b.text() === "发起复核回放")!;
    await startBtn.trigger("click");
    await flushPromises();

    expect(wrapper.text()).toContain("View 保留期不足");
    expect(wrapper.text()).toContain("10.00%");
    expect(wrapper.text()).toContain("8.00%");
    expect(wrapper.text()).not.toContain("暂无可叠加绘制的曲线数据");
  });

  it("发起期间切换下拉项，新回放成功后作废旧选择并清空旧数字，避免新编号下展示旧数据", async () => {
    const repA = makeReplay({ replay_id: "rep-a", status: "succeeded" });
    const repNew = makeReplay({ replay_id: "rep-new", status: "running" });
    const slowStart = deferred<{ replay: Replay; bar_count: number; first_bar_end: string; last_bar_end: string }>();
    const slowReSelectA = deferred<Replay>();

    mocks.listReplays.mockResolvedValueOnce({ items: [repA], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(repA).mockReturnValueOnce(slowReSelectA.promise);
    mocks.startReplay.mockReturnValueOnce(slowStart.promise);

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();
    expect(wrapper.text()).toContain("10.00%");

    const startBtn = wrapper.findAll("button").find(b => b.text() === "发起复核回放")!;
    await startBtn.trigger("click");

    // 发起未返回时切换下拉项重选 rep-a
    const select = wrapper.findAll("select")[0];
    await select.setValue("rep-a");
    await flushPromises();

    // startReplay 返回后应切到 rep-new，随后晚返回的 rep-a 详情不得把 activeReplay 改回 rep-a
    slowStart.resolve({ replay: repNew, bar_count: 10, first_bar_end: "0", last_bar_end: "0" });
    await flushPromises();
    slowReSelectA.resolve(repA);
    await flushPromises();

    expect(wrapper.text()).toContain("rep-new");
    expect(wrapper.text()).toContain("运行中");
    expect(wrapper.text()).not.toContain("10.00%");
  });

  it("Trade 查询窗口严格对齐 bars 末根 bar_end_time（覆盖 lastBarEnd > replay.end_time 与 < replay.end_time）", async () => {
    // 场景 1：replay.end_time 落在末根中段，末根 bar_end_time 晚于 replay.end_time
    const repOverflow = makeReplay({
      replay_id: "rep-ov",
      start_time: String(T0),
      end_time: String(T0 + DAY + 3600_000)
    });
    const lastBarEnd = T0 + 2 * DAY;
    mocks.listReplays.mockResolvedValueOnce({ items: [repOverflow], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(repOverflow);
    mocks.readAllBars.mockResolvedValueOnce([
      { bar_end_time: String(T0 + DAY), equity: 1000, turnover: 0.2 },
      { bar_end_time: String(lastBarEnd), equity: 1100, turnover: 0 }
    ]);

    mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();

    expect(mocks.getPortfolioPerformance).toHaveBeenCalledWith(
      expect.objectContaining({ start_time: String(T0), end_time: String(lastBarEnd) })
    );
    expect(mocks.listOperatorActions).toHaveBeenCalledWith(
      expect.objectContaining({ start_time: String(T0), end_time: String(lastBarEnd) })
    );

    // 场景 2：replay.end_time 晚于末根 bar_end_time（例如股票日线次日零点），不得把末根之后的时段查进操作记录
    mocks.getPortfolioPerformance.mockClear();
    mocks.listOperatorActions.mockClear();
    const repShort = makeReplay({
      replay_id: "rep-sh",
      start_time: String(T0),
      end_time: String(T0 + 5 * DAY)
    });
    const actualLastBar = T0 + 2 * DAY;
    mocks.listReplays.mockResolvedValueOnce({ items: [repShort], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(repShort);
    mocks.readAllBars.mockResolvedValueOnce([
      { bar_end_time: String(T0 + DAY), equity: 1000, turnover: 0.2 },
      { bar_end_time: String(actualLastBar), equity: 1050, turnover: 0 }
    ]);

    mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();

    expect(mocks.listOperatorActions).toHaveBeenCalledWith(
      expect.objectContaining({ start_time: String(T0), end_time: String(actualLastBar) })
    );
  });

  it("取消运行中回放时作废在途轮询，晚返回的 running 状态不会回弹覆盖已取消", async () => {
    const running = makeReplay({ replay_id: "rep-race", status: "running" });
    const cancelled = makeReplay({ replay_id: "rep-race", status: "cancelled" });
    const slowPoll = deferred<Replay>();

    mocks.listReplays.mockResolvedValueOnce({ items: [running], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(running).mockReturnValueOnce(slowPoll.promise);
    mocks.cancelReplay.mockResolvedValueOnce(cancelled);

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();

    // 轮询在途中时点击取消
    const pollPromise = mocks.pollCallback?.();
    const cancelBtn = wrapper.findAll("button").find(b => b.text() === "取消运行中的回放")!;
    await cancelBtn.trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("复核回放已取消");

    // 晚返回的旧轮询携带 running，不得回弹覆盖
    slowPoll.resolve(running);
    await pollPromise;
    await flushPromises();
    expect(wrapper.text()).toContain("复核回放已取消");
    expect(wrapper.text()).not.toContain("取消运行中的回放");
  });

  it("支持取消运行中的复核回放，发起失败时提供跳转回放页自定义起点", async () => {
    const running = makeReplay({ replay_id: "rep-run", status: "running" });
    const cancelled = makeReplay({ replay_id: "rep-run", status: "cancelled" });
    mocks.listReplays.mockResolvedValueOnce({ items: [running], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockResolvedValueOnce(running);
    mocks.cancelReplay.mockResolvedValueOnce(cancelled);
    mocks.startReplay.mockRejectedValueOnce(new Error("allocation.start 必须等于漂移起点"));

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();

    const cancelBtn = wrapper.findAll("button").find(b => b.text() === "取消运行中的回放")!;
    await cancelBtn.trigger("click");
    await flushPromises();
    expect(mocks.cancelReplay).toHaveBeenCalledWith("rep-run");
    expect(wrapper.text()).toContain("复核回放已取消");

    const startBtn = wrapper.findAll("button").find(b => b.text() === "发起复核回放")!;
    await startBtn.trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("allocation.start 必须等于漂移起点");

    const customBtn = wrapper.findAll("button").find(b => b.text() === "去回放页自定义起点")!;
    await customBtn.trigger("click");
    expect(mocks.routerPush).toHaveBeenCalledWith(
      expect.objectContaining({
        name: "strategy-tasks",
        query: expect.objectContaining({ tab: "replay", instance_id: "inst-1" })
      })
    );
  });

  it("读取回放详情失败时展示独立错误提示与重试按钮", async () => {
    const replay = makeReplay();
    mocks.listReplays.mockResolvedValueOnce({ items: [replay], page: { page: 1, size: 100, total: 1, has_more: false } });
    mocks.getReplay.mockRejectedValueOnce(new Error("网络异常"));

    const wrapper = mount(InstanceReviewDrawer, {
      props: { visible: true, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();

    expect(wrapper.text()).toContain("读取回放详情失败：网络异常");
  });

  it("不可见时安全挂载且不发任何请求", async () => {
    mount(InstanceReviewDrawer, {
      props: { visible: false, instance: makeInstance(), logicalAccount: null },
      global: { stubs }
    });
    await flushPromises();
    expect(mocks.listReplays).not.toHaveBeenCalled();
  });
});
