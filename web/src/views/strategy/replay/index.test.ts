import { flushPromises, mount } from "@vue/test-utils";
import { registerFixtureDefinitions } from "../../../../tests/strategy-requirement";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { nextTick, reactive } from "vue";

const api = vi.hoisted(() => ({
  getInstance: vi.fn(),
  getReplay: vi.fn(),
  listReplays: vi.fn(),
  listReplayBars: vi.fn(),
  listReplayInstrumentEvents: vi.fn(),
  startReplay: vi.fn(),
  cancelReplay: vi.fn(),
  pinReplay: vi.fn(),
  evaluateReplaySplit: vi.fn(),
  compareReplays: vi.fn(),
  getFactorTask: vi.fn(),
  listFactorTasks: vi.fn(),
  queryTimeSeriesRows: vi.fn(),
  loadAllStrategies: vi.fn(),
  reportError: vi.fn(),
  // serverNow 是请求层按 Date 头换算的服务端时间；null 表示还没有读到。
  serverNow: null as number | null,
  chartSpecs: [] as any[],
  charts: [] as any[],
  space: null as null | { selectedSpaceId: string; selectedSpace?: { timezone: string } }
}));
// 要绑定的任务由后端按 DSL 推出：测试里按 DSL 与登记的定义模拟
vi.mock("@/views/strategy/use-task-requirement", async () => ({
  useTaskRequirement: (await import("../../../../tests/strategy-requirement")).useFixtureTaskRequirement
}));
vi.mock("@/api/strategy", () => ({
  getInstance: api.getInstance,
  getReplay: api.getReplay,
  listReplays: api.listReplays,
  listReplayBars: api.listReplayBars,
  listReplayInstrumentEvents: api.listReplayInstrumentEvents,
  startReplay: api.startReplay,
  cancelReplay: api.cancelReplay,
  pinReplay: api.pinReplay,
  evaluateReplaySplit: api.evaluateReplaySplit,
  compareReplays: api.compareReplays
}));
vi.mock("@/api/factor", async () => {
  const { allFactorTasksFrom } = await import("../../../../tests/factor-task-pages");
  return {
    getFactorTask: api.getFactorTask,
    listFactorTasks: api.listFactorTasks,
    listAllFactorTasks: allFactorTasksFrom(api.listFactorTasks)
  };
});
vi.mock("@/api/storage/view", () => ({
  queryTimeSeriesRows: api.queryTimeSeriesRows,
  isViewNotFoundError: () => false,
  isViewColumnNotFoundError: () => false
}));
vi.mock("@/api/http", () => ({ reportError: api.reportError, serverNow: () => api.serverNow }));
// 确认对话框直接当作点了确认
vi.mock("@arco-design/web-vue", () => ({
  Message: {
    success: vi.fn(),
    error: vi.fn(),
    warning: vi.fn(),
    loading: vi.fn(() => ({ close: vi.fn() }))
  },
  Modal: { confirm: vi.fn((options: { onOk?: () => void }) => options.onOk?.()) }
}));
// 假路由：push/replace 同步更新响应式 query，并记录导航，页面据此读写 URL 状态。
// async 为真时 query 在若干微任务之后才生效，模拟真实路由的异步导航。
const nav = vi.hoisted(() => ({
  route: null as any,
  async: false,
  history: [] as { mode: string; query: Record<string, string> }[]
}));
async function navigate(mode: string, target: any) {
  nav.history.push({ mode, query: target.query });
  if (nav.async) for (let i = 0; i < 3; i += 1) await Promise.resolve();
  nav.route.query = { ...target.query };
}
vi.mock("vue-router", () => ({
  useRoute: () => nav.route,
  useRouter: () => ({
    push: (target: any) => navigate("push", target),
    replace: (target: any) => navigate("replace", target)
  })
}));
vi.mock("@/store/modules/space", () => ({ useSpaceStore: () => api.space }));
vi.mock("@/store/modules/strategy", () => ({
  useStrategyStore: () =>
    reactive({
      strategyCatalog: [
        { strategy_id: "s1", name: "动量" },
        { strategy_id: "s2", name: "混合", dsl_yaml: "name: m\nmarket: {select: both, prefer: spot}\n" }
      ],
      loadAllStrategies: api.loadAllStrategies,
      invalidateStrategyCatalog: vi.fn()
    })
}));
vi.mock("@visactor/vchart", () => ({
  default: class {
    constructor(spec: any) {
      api.chartSpecs.push(spec);
      api.charts.push(this);
    }
    renderSync = vi.fn();
    updateData = vi.fn();
    release = vi.fn();
  }
}));

import { Message } from "@arco-design/web-vue";
import ReplayPage from "./index.vue";

function replay(id: string, status: string, metrics = "{}", extra: Record<string, unknown> = {}) {
  return {
    replay_id: id,
    strategy_id: "s1",
    dsl_yaml: "name: demo",
    space_id: "crypto",
    tasks: { spot: { factor_task_id: "ftask_a", dataset_id: "dataset_factor_a" } },
    start_time: "1788220800000",
    end_time: "1788307200000",
    spot_fee_bps: 10,
    swap_fee_bps: 0,
    status,
    progress_time: "",
    metrics_json: metrics,
    error: "",
    created_at: "",
    updated_at: "",
    dsl_hash: "sha256:abc",
    instance_id: "",
    session_id: "",
    ...extra
  };
}

function bar(summary = "{}") {
  return {
    bar_end_time: "1788224400000",
    status: "ok",
    targets: [],
    positions_json: '{"cash":0.5,"positions":{}}',
    summary_json: summary,
    bar_return: 0,
    equity: 1,
    turnover: 0,
    fee: 0,
    holdings: 0,
    frozen: 0,
    skip_reason: "",
    unfilled: 0,
    liquidated: 0
  };
}

const bars = { items: [bar()], page: { total: 1 } };

/** 刚被取消的回放：updated_at 是当前时间（假时钟）。 */
function justCancelled(id: string, metrics = "{}") {
  return replay(id, "cancelled", metrics, { updated_at: String(Date.now()) });
}
const noBars = { items: [], page: { total: 0 } };

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((ok, fail) => {
    resolve = ok;
    reject = fail;
  });
  return { promise, resolve, reject };
}

const stubs = {
  "a-list": {
    props: ["data"],
    template:
      '<div><div v-for="item in data" :key="item.replay_id" class="replay-item"><slot name="item" :item="item" /></div></div>'
  },
  "a-list-item": { template: '<div class="list-item"><slot /></div>' },
  "a-popconfirm": { emits: ["ok"], template: '<div class="confirm" @click="$emit(\'ok\')"><slot /></div>' },
  "a-button": { emits: ["click"], template: "<button @click=\"$emit('click')\"><slot /></button>" },
  // 表格只渲染展开行，用来检查每期明细；data-loading 反映加载遮罩。
  "a-table": {
    props: ["data", "loading"],
    template:
      '<div class="table" :data-loading="loading ? \'true\' : \'false\'"><div v-for="row in data || []" :key="row.bar_end_time || row.id" class="expanded"><slot name="expand-row" :record="row" /></div></div>'
  },
  "a-spin": { props: ["tip"], template: '<div class="spin">{{ tip }}</div>' },
  "a-alert": { template: '<div class="alert"><slot /><slot name="action" /></div>' },
  "a-switch": {
    props: ["modelValue"],
    emits: ["change"],
    template:
      '<button type="button" role="switch" :aria-checked="String(Boolean(modelValue))" class="switch-stub" @click="$emit(\'change\', !modelValue)" />'
  },
  "a-date-picker": {
    props: ["modelValue", "allowClear"],
    emits: ["update:modelValue"],
    template:
      '<input class="date-picker-stub" :value="modelValue || \'\'" :data-allow-clear="String(allowClear)" @input="$emit(\'update:modelValue\', ($event.target).value)" />'
  },
  // 抽屉内容始终渲染（含页脚），便于直接操作表单；是否打开由 visible 属性体现。
  "a-drawer": {
    props: ["visible"],
    template: '<div class="drawer" :data-visible="visible"><slot /><slot name="footer" /></div>'
  },
  KlineModal: {
    props: ["visible", "subjectId", "subtitle", "freq", "records", "markers", "notice", "focusTimestamp", "hideLimitControls"],
    template:
      '<div class="kline-modal-stub" :data-visible="String(visible)" :data-subject="subjectId" :data-subtitle="subtitle" :data-freq="freq" :data-records="(records || []).length" :data-markers="(markers || []).length" :data-notice="notice || \'\'" />'
  }
};

// 其余 Arco 组件只透传默认插槽，避免未注册组件的警告淹没测试输出。
const passthrough = [
  "a-tag",
  "a-empty",
  "a-collapse",
  "a-collapse-item",
  "a-pagination",
  "a-table-column",
  "a-form",
  "a-form-item",
  "a-select",
  "a-option",
  "a-input",
  "a-input-number",
  "a-radio-group",
  "a-radio",
  "a-space",
  "a-textarea",
  "icon-refresh",
  "icon-plus"
];

function mountPage() {
  const all: Record<string, unknown> = { ...stubs };
  for (const name of passthrough) all[name] = { template: "<div><slot /></div>" };
  return mount(ReplayPage, { global: { stubs: all } });
}

/** 推进一个轮询周期（5 秒）并等待请求完成。 */
async function pollOnce() {
  await vi.advanceTimersByTimeAsync(5000);
  await flushPromises();
}

function listText(wrapper: ReturnType<typeof mountPage>) {
  return wrapper
    .findAll("button.replay-row")
    .map(row => row.text())
    .join("\n");
}

describe("strategy replay page", () => {
  // 页面按定义 ID 向后端读要绑定的任务：把假目录里的定义登记给模拟
  registerFixtureDefinitions([
    { strategy_id: "s1", dsl_yaml: "name: a\n" },
    { strategy_id: "s2", dsl_yaml: "name: m\nmarket: {select: both, prefer: spot}\n" }
  ]);

  beforeEach(() => {
    vi.useFakeTimers();
    api.chartSpecs.length = 0;
    api.charts.length = 0;
    api.space = reactive({ selectedSpaceId: "crypto" });
    nav.route = reactive({ name: "strategy-tasks", query: { tab: "replay" } });
    nav.async = false;
    nav.history.length = 0;
    for (const fn of [
      api.getInstance,
      api.getReplay,
      api.listReplays,
      api.listReplayBars,
      api.startReplay,
      api.cancelReplay,
      api.pinReplay,
      api.evaluateReplaySplit,
      api.compareReplays,
      api.listFactorTasks,
      api.loadAllStrategies,
      api.reportError
    ])
      fn.mockReset();
    vi.mocked(Message.error).mockClear();
    api.serverNow = null;
    api.loadAllStrategies.mockResolvedValue(undefined);
    api.listFactorTasks.mockResolvedValue({ factor_tasks: [], page_result: { has_more: false } });
    api.listReplayBars.mockResolvedValue(bars);
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("clears the previous replay while a new selection loads", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running"), replay("r2", "succeeded")], page: { total: 2 } });
    let release!: (value: unknown) => void;
    api.getReplay.mockImplementation((id: string) =>
      id === "r1" ? Promise.resolve(replay("r1", "running")) : new Promise(resolve => (release = resolve))
    );
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("取消回放");
    const rows = wrapper.findAll("button.replay-row");
    expect(rows[0].attributes("aria-current")).toBe("true");
    expect(rows[1].attributes("aria-current")).toBeUndefined();
    await rows[1].trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("正在加载回放详情");
    expect(wrapper.text()).not.toContain("取消回放");
    release(replay("r2", "succeeded"));
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在加载回放详情");
    expect(wrapper.findAll("button.replay-row")[1].attributes("aria-current")).toBe("true");
  });

  it("按此配置重新发起：直接用已加载的回放详情填表单、清空旧 instance_strategy_id 并打开发起抽屉", async () => {
    const done = replay("r2", "succeeded", "{}", { dsl_yaml: "name: old_version", spot_fee_bps: 7 });
    api.listReplays.mockResolvedValue({ items: [done], page: { total: 1 } });
    api.getReplay.mockResolvedValue(done);
    const wrapper = mountPage();
    await flushPromises();
    const form = (wrapper.vm as unknown as { form: Record<string, unknown> }).form;
    form.instance_id = "inst-old";
    form.instance_strategy_id = "s_old_pool";
    api.getReplay.mockClear();

    await wrapper
      .findAll("button")
      .find(item => item.text() === "按此配置重新发起")!
      .trigger("click");
    await flushPromises();
    expect(api.getReplay).not.toHaveBeenCalled();
    expect(nav.route.query.create).toBe("1");
    expect(form).toMatchObject({
      source: "dsl",
      dsl_yaml: "name: old_version",
      instance_id: "",
      instance_strategy_id: "",
      single_market: "spot",
      tasks: { spot: "ftask_a" },
      spot_fee_bps: 7
    });
  });

  it("keeps polling the selected running replay across cycles when the list page has none", async () => {
    api.listReplays.mockResolvedValueOnce({ items: [replay("r1", "running")], page: { total: 30 } });
    api.listReplays.mockResolvedValue({ items: [replay("r9", "succeeded")], page: { total: 30 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    mountPage();
    await flushPromises();
    const initial = api.getReplay.mock.calls.length;
    await pollOnce();
    const afterFirst = api.getReplay.mock.calls.length;
    expect(afterFirst).toBeGreaterThan(initial);
    // 第二个周期列表里已经没有运行中的回放，只因所选回放仍在运行而刷新。
    await pollOnce();
    expect(api.getReplay.mock.calls.length).toBeGreaterThan(afterFirst);
  });

  it("waits for partial metrics only on the cancelled replay", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) =>
      Promise.resolve(
        id === "r1" ? replay("r1", "running") : replay("r2", "succeeded", '{"bars":2,"ok_bars":2,"limitations":[]}')
      )
    );
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    api.getReplay.mockImplementation((id: string) =>
      Promise.resolve(id === "r1" ? justCancelled("r1") : replay("r2", "succeeded", '{"bars":2,"ok_bars":2,"limitations":[]}'))
    );
    api.listReplays.mockResolvedValue({ items: [replay("r1", "cancelled"), replay("r2", "succeeded")], page: { total: 2 } });
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("正在等待写入截至取消时的部分指标");
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入截至取消时的部分指标");
    // 回到被取消的回放，指标写入后显示部分指标。
    api.getReplay.mockImplementation((id: string) =>
      Promise.resolve(
        id === "r1"
          ? justCancelled("r1", '{"bars":3,"ok_bars":3,"total_return":0.01,"limitations":[]}')
          : replay("r2", "succeeded")
      )
    );
    await wrapper.findAll("button.replay-row")[0].trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("截至中断时的部分指标（共 3 根）");
  });

  it("does not wait when the cancelled replay has produced no bars", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "queued")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "queued"));
    api.listReplayBars.mockResolvedValue(noBars);
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    api.getReplay.mockResolvedValue(justCancelled("r1"));
    api.listReplays.mockResolvedValue({ items: [justCancelled("r1")], page: { total: 1 } });
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
    const before = api.getReplay.mock.calls.length;
    await pollOnce();
    expect(api.getReplay.mock.calls.length).toBe(before);
  });

  it("stops waiting for partial metrics after the timeout", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    api.getReplay.mockResolvedValue(justCancelled("r1"));
    api.listReplays.mockResolvedValue({ items: [justCancelled("r1")], page: { total: 1 } });
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("正在等待写入");
    await vi.advanceTimersByTimeAsync(125_000);
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
    const before = api.getReplay.mock.calls.length;
    await pollOnce();
    expect(api.getReplay.mock.calls.length).toBe(before);
  });

  it("labels partial metrics of a failed replay", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "failed")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "failed", '{"bars":2,"ok_bars":2,"limitations":[]}', { error: "读取超时" }));
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("回放失败：读取超时");
    expect(wrapper.text()).toContain("回放失败，以下是截至中断时的部分指标（共 2 根）");
  });

  it("ignores a stale list response that returns after a newer page", async () => {
    api.listReplays.mockResolvedValueOnce({ items: [replay("r1", "running")], page: { total: 30 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const slow = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => slow.promise);
    await vi.advanceTimersByTimeAsync(5000);
    api.listReplays.mockResolvedValueOnce({
      items: [
        replay("r21", "succeeded", "{}", { tasks: { spot: { factor_task_id: "ftask_page2", dataset_id: "dataset_factor_a" } } })
      ],
      page: { total: 30 }
    });
    (wrapper.vm as any).changeReplayPage(2);
    await flushPromises();
    expect(listText(wrapper)).toContain("ftask_page2");
    slow.resolve({ items: [replay("r1", "running")], page: { total: 30 } });
    await flushPromises();
    expect(listText(wrapper)).toContain("ftask_page2");
    expect(listText(wrapper)).not.toContain("ftask_a");
  });

  it("clears list, table and polling errors after a later success", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    // 手动刷新失败，之后的轮询成功：列表错误清除。
    api.listReplays.mockRejectedValueOnce(new Error("断网"));
    await wrapper.find('[aria-label="刷新回放"]').trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("回放列表加载失败：断网");
    await pollOnce();
    expect(wrapper.text()).not.toContain("回放列表加载失败");
    // 轮询连续失败 3 次给出提示，手动刷新成功后清除。
    api.listReplays.mockRejectedValue(new Error("断网"));
    await pollOnce();
    await pollOnce();
    await pollOnce();
    expect(wrapper.text()).toContain("后台暂时无法访问");
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    await wrapper.find('[aria-label="刷新回放"]').trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("后台暂时无法访问");
    // 翻页失败后再翻页成功：周期记录的错误清除。
    // 手动失败后会立即静默重试一次，这里让重试也失败，错误才保留在页面上。
    api.listReplayBars.mockRejectedValueOnce(new Error("超时")).mockRejectedValueOnce(new Error("超时"));
    (wrapper.vm as any).changeTablePage(2);
    await flushPromises();
    expect(wrapper.text()).toContain("周期记录加载失败：超时");
    (wrapper.vm as any).changeTablePage(1);
    await flushPromises();
    expect(wrapper.text()).not.toContain("周期记录加载失败");
  });

  it("starts with clean error state when remounted for another space", async () => {
    api.listFactorTasks.mockRejectedValueOnce(new Error("网络错误"));
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    const first = mountPage();
    await flushPromises();
    expect(first.text()).toContain("计算任务列表加载失败：网络错误");
    first.unmount();

    api.space!.selectedSpaceId = "stock";
    const second = mountPage();
    await flushPromises();
    expect(second.text()).not.toContain("计算任务列表加载失败");
    second.unmount();
  });

  it("starts a replay from an unsaved DSL draft", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.startReplay.mockResolvedValue({ replay: replay("r5", "queued"), bar_count: 3, first_bar_end: "", last_bar_end: "" });
    api.getReplay.mockResolvedValue(replay("r5", "queued"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.source = "dsl";
    vm.form.dsl_yaml = "name: draft\n";
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    await nextTick();
    const startButton = wrapper.findAll("button").find(button => button.text() === "开始回放");
    await startButton!.trigger("click");
    await flushPromises();
    const request = api.startReplay.mock.calls[0][0];
    expect(request).toMatchObject({ dsl_yaml: "name: draft\n", factor_tasks: { spot: "ftask_a" } });
    expect(request.strategy_id).toBeUndefined();
    expect(request.instance_id).toBeUndefined();
  });

  it("starts a mixed-market replay with one task per market and both fees", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.startReplay.mockResolvedValue({ replay: replay("r6", "queued"), bar_count: 3, first_bar_end: "", last_bar_end: "" });
    api.getReplay.mockResolvedValue(replay("r6", "queued"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.source = "dsl";
    vm.form.dsl_yaml = "name: mix\nmarket: {select: both, prefer: swap}\n";
    vm.form.tasks = { spot: "ftask_a", swap: "ftask_b", equity: "stale" };
    vm.form.spot_fee_bps = 10;
    vm.form.swap_fee_bps = 5;
    vm.form.slippage_bps = 3;
    await nextTick();
    const startButton = wrapper.findAll("button").find(button => button.text() === "开始回放");
    await startButton!.trigger("click");
    await flushPromises();
    expect(api.startReplay.mock.calls[0][0]).toMatchObject({
      factor_tasks: { spot: "ftask_a", swap: "ftask_b" },
      spot_fee_bps: 10,
      swap_fee_bps: 5,
      slippage_bps: 3,
      rebalance_threshold: 0.05,
      input: "view"
    });
    expect(Object.keys(api.startReplay.mock.calls[0][0].factor_tasks)).toEqual(["spot", "swap"]);
  });

  it("warns when the simulated account went bankrupt", async () => {
    const metrics = '{"bars":3,"ok_bars":3,"limitations":[],"bankrupt_at":"2026-09-01T07:00:00Z"}';
    api.listReplays.mockResolvedValue({ items: [replay("r9", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r9", "succeeded", metrics));
    api.listReplayBars.mockResolvedValue({ items: [bar()], page: { total: 1 } });
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("模拟爆仓：K 线结束于 2026-09-01 07:00:00 UTC");
  });

  it("asks for one task per market when a saved definition uses both markets", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.startReplay.mockResolvedValue({ replay: replay("r8", "queued"), bar_count: 3, first_bar_end: "", last_bar_end: "" });
    api.getReplay.mockResolvedValue(replay("r8", "queued"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.source = "definition";
    vm.form.strategy_id = "s2";
    await nextTick();
    // 策略写了 market：不再让用户选任务所属的市场（该单选只在 DSL 没写 market 时出现）。
    expect(wrapper.text()).not.toContain("股票");
    vm.form.tasks = { spot: "ftask_a", swap: "ftask_b" };
    await nextTick();
    const startButton = wrapper.findAll("button").find(button => button.text() === "开始回放");
    await startButton!.trigger("click");
    await flushPromises();
    expect(api.startReplay.mock.calls[0][0]).toMatchObject({
      strategy_id: "s2",
      factor_tasks: { spot: "ftask_a", swap: "ftask_b" }
    });
  });

  it("rejects a replay that misses the task of a market the strategy uses", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.source = "dsl";
    vm.form.dsl_yaml = "name: mix\nmarket: {select: both, prefer: swap}\n";
    vm.form.tasks = { spot: "ftask_a" };
    await nextTick();
    const startButton = wrapper.findAll("button").find(button => button.text() === "开始回放");
    await startButton!.trigger("click");
    await flushPromises();
    expect(api.startReplay).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain("请为策略用到的每个市场选择计算任务");
  });

  it("shows the per-market values, the tasks, the fees and the no-funding-fee warning for a swap replay", async () => {
    const mixed = replay("r7", "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}', {
      tasks: {
        spot: { factor_task_id: "ftask_a", dataset_id: "dataset_factor_a" },
        swap: { factor_task_id: "ftask_b", dataset_id: "dataset_factor_b" }
      },
      swap_fee_bps: 5
    });
    api.listReplays.mockResolvedValue({ items: [mixed], page: { total: 1 } });
    api.getReplay.mockResolvedValue(mixed);
    api.listReplayBars.mockResolvedValue({
      items: [
        {
          ...bar('{"ledger":{"traded":0.5,"fee":0.001}}'),
          positions_json:
            '{"cash":0.5,"positions":{"A|spot":{"quantity":1,"last_price":10,"value":10},"B|swap":{"quantity":-5,"last_price":20,"value":-100}}}',
          spot_value: 10,
          swap_value: -100
        }
      ],
      page: { total: 1 }
    });
    const wrapper = mountPage();
    await flushPromises();
    const text = wrapper.text();
    expect(text).toContain("现货 ftask_a、永续 ftask_b");
    expect(text).toContain("现货 10 bps、永续 5 bps");
    expect(text).toContain("模拟曲线未计资金费与强平");
    expect(text).toContain("永续净名义价值");
    expect(text).toContain("现货市值 10.0000 · 永续净名义价值 -100.0000");
  });

  it("因子现算的回放写明来源，每期明细显示生效的参数", async () => {
    const computed = replay("r9", "succeeded", '{"bars":2,"ok_bars":2,"limitations":[]}', { input: "compute" });
    api.listReplays.mockResolvedValue({ items: [computed], page: { total: 1 } });
    api.getReplay.mockResolvedValue(computed);
    api.listReplayBars.mockResolvedValue({
      items: [
        { ...bar(), bar_end_time: "1788224400000", params_json: "{}" },
        {
          ...bar(),
          bar_end_time: "1788228000000",
          params_json: '{"f__var":{"window":{"default":30,"overrides":{"A":40,"B":45}}}}'
        }
      ],
      page: { total: 2 }
    });
    const wrapper = mountPage();
    await flushPromises();
    const text = wrapper.text();
    expect(wrapper.find(".detail-facts").text()).toContain("因子数据来源因子现算");
    expect(text).toContain("生效参数：按成员自己的参数");
    expect(text).toContain("生效参数：f__var window = 30（另有 2 个标的单独取值）");
  });

  it("names the funding column instead of the no-funding-fee warning when the replay charges funding", async () => {
    const funded = replay("r8", "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}', {
      tasks: { swap: { factor_task_id: "ftask_b", dataset_id: "dataset_factor_b" } },
      swap_fee_bps: 5,
      funding_column: "funding_rate"
    });
    api.listReplays.mockResolvedValue({ items: [funded], page: { total: 1 } });
    api.getReplay.mockResolvedValue(funded);
    api.listReplayBars.mockResolvedValue({ items: [], page: { total: 0 } });
    const wrapper = mountPage();
    await flushPromises();
    const text = wrapper.text();
    expect(text).toContain("模拟曲线按 funding_rate 列计资金费、未计强平");
    expect(text).not.toContain("模拟曲线未计资金费与强平");
  });

  it("策略池回放显示每期的池明细，资金费说明按池 DSL 的 fees.funding_column", async () => {
    const pooled = replay("r9", "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}', {
      tasks: { swap: { factor_task_id: "ftask_b", dataset_id: "dataset_factor_b" } },
      swap_fee_bps: 5,
      dsl_yaml:
        "name: p\nbar: 1h\nstrategy_pool:\n  members:\n    - {id: a, strategy: s_a}\n  allocation: {method: drift, ratios: {a: 1}}\n  fees: {funding_column: funding_rate}\n"
    });
    api.listReplays.mockResolvedValue({ items: [pooled], page: { total: 1 } });
    api.getReplay.mockResolvedValue(pooled);
    const summary = {
      decision: {
        pool: {
          method: "drift",
          members: [{ id: "a", status: "ok", equity: 1.01, ratio: "1", drifted: "1.02" }],
          drift: { phase: "start" }
        }
      },
      ledger: {}
    };
    api.listReplayBars.mockResolvedValue({
      items: [{ ...bar(JSON.stringify(summary)), spot_value: 0, swap_value: -1 }],
      page: { total: 1 }
    });
    const wrapper = mountPage();
    await flushPromises();
    const section = wrapper.find("section[aria-label='策略池']");
    expect(section.exists()).toBe(true);
    expect(section.text()).toContain("漂移分配");
    expect(section.text()).toContain("只覆盖当前已加载的周期表当前页");
    expect(section.text()).toContain("漂移起点，系数置为起始比例");
    expect(wrapper.text()).toContain("模拟曲线按 funding_rate 列计资金费、未计强平");
  });

  it("从实例发起时读回实例引用的定义，表单据此判断是不是策略池；读不到时按不是池处理", async () => {
    nav.route = reactive({
      name: "strategy-tasks",
      query: { tab: "replay", create: "1", instance_id: "i1", factor_tasks: "swap=ftask_b" }
    });
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.getInstance.mockResolvedValue({ instance_id: "i1", strategy_id: "s2" });
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    expect(api.getInstance).toHaveBeenCalledWith("i1");
    expect(vm.form.instance_id).toBe("i1");
    expect(vm.form.instance_strategy_id).toBe("s2");

    api.getInstance.mockReset();
    api.getInstance.mockRejectedValue(new Error("实例不存在"));
    const failed = mountPage();
    await flushPromises();
    expect((failed.vm as any).form.instance_strategy_id).toBe("");
  });

  it("单策略回放不显示池明细", async () => {
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.find("section[aria-label='策略池']").exists()).toBe(false);
  });

  it("shows the bar detail with the buy scale and describes the curve in text", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}'));
    api.listReplayBars.mockResolvedValue({
      items: [bar('{"ledger":{"traded":0.5,"fee":0.001,"buy_scale":0.5}}')],
      page: { total: 1 }
    });
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("现金不足，买入按目标的 50.00% 成交");
    expect(wrapper.find(".chart").attributes("aria-label")).toContain("权益曲线：共 1 根");
    const spec = api.chartSpecs[api.chartSpecs.length - 1];
    // 横轴按空间时区写刻度，时区写在轴标题上（VChart 的时间轴只认本地和 UTC）
    expect(spec.axes[0]).toMatchObject({ type: "linear", title: { text: "时间（UTC）" } });
    expect(spec.axes[0].label.formatMethod(String(Date.parse("2026-09-01T01:00:00Z")))).toBe("09-01 01:00");
    expect(spec.tooltip.mark.title.value({ time: Date.parse("2026-09-01T01:00:00Z") })).toBe("2026-09-01 01:00:00 UTC");
  });

  it("scopes the waiting hint to the replay being waited on", async () => {
    const stale = replay("r2", "cancelled", "{}", { updated_at: "1767225600000" });
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running"), stale], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(id === "r1" ? replay("r1", "running") : stale));
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    api.getReplay.mockImplementation((id: string) => Promise.resolve(id === "r1" ? justCancelled("r1") : stale));
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("正在等待写入");
    // r2 早就取消、没有指标：r1 还在等待，r2 不应显示等待提示。
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
  });

  it("does not wait when a running replay is cancelled before producing bars", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    api.listReplayBars.mockResolvedValue(noBars);
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    api.getReplay.mockResolvedValue(justCancelled("r1"));
    api.listReplays.mockResolvedValue({ items: [justCancelled("r1")], page: { total: 1 } });
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
  });

  it("starts waiting when a replay is observed cancelled elsewhere", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    // 在别的标签页或 CLI 取消：轮询看到 cancelled、已有周期、还没有指标，开始等待并继续轮询。
    api.getReplay.mockResolvedValue(justCancelled("r1"));
    await pollOnce();
    expect(wrapper.text()).toContain("正在等待写入");
    const before = api.getReplay.mock.calls.length;
    await pollOnce();
    expect(api.getReplay.mock.calls.length).toBeGreaterThan(before);
  });

  it("discards an older list response even for the same page", async () => {
    api.listReplays.mockResolvedValueOnce({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const slow = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => slow.promise);
    const refresh = () => wrapper.find('[aria-label="刷新回放"]');
    await refresh().trigger("click");
    api.listReplays.mockResolvedValueOnce({
      items: [
        replay("r1", "running", "{}", { tasks: { spot: { factor_task_id: "ftask_newer", dataset_id: "dataset_factor_a" } } })
      ],
      page: { total: 1 }
    });
    await refresh().trigger("click");
    await flushPromises();
    expect(listText(wrapper)).toContain("ftask_newer");
    slow.resolve({
      items: [
        replay("r1", "running", "{}", { tasks: { spot: { factor_task_id: "ftask_older", dataset_id: "dataset_factor_a" } } })
      ],
      page: { total: 1 }
    });
    await flushPromises();
    expect(listText(wrapper)).toContain("ftask_newer");
    expect(listText(wrapper)).not.toContain("ftask_older");
  });

  it("手动加载或翻页还没返回时不发轮询：翻页的结果与错误照常显示", async () => {
    api.listReplays.mockResolvedValueOnce({ items: [replay("r1", "running")], page: { total: 60 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    // 翻页失败：这期间的轮询不发（否则它会让翻页作废），页面显示翻页自己的错误
    const failing = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => failing.promise);
    (wrapper.vm as any).changeReplayPage(2);
    const calls = api.listReplays.mock.calls.length;
    await pollOnce();
    expect(api.listReplays.mock.calls.length).toBe(calls);
    failing.reject(new Error("断网"));
    await flushPromises();
    expect(wrapper.text()).toContain("回放列表加载失败：断网");
    // 翻页成功：同样不被轮询取代，显示新页的内容
    const flipping = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => flipping.promise);
    (wrapper.vm as any).changeReplayPage(3);
    await pollOnce();
    expect(api.listReplays.mock.calls.length).toBe(calls + 1);
    flipping.resolve({
      items: [
        replay("r41", "succeeded", "{}", { tasks: { spot: { factor_task_id: "ftask_page3", dataset_id: "dataset_factor_a" } } })
      ],
      page: { total: 60 }
    });
    await flushPromises();
    expect(listText(wrapper)).toContain("ftask_page3");
    expect(wrapper.text()).not.toContain("回放列表加载失败");
  });

  it("keeps the loading state until the latest manual load finishes", async () => {
    api.listReplays.mockResolvedValueOnce({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded"));
    const wrapper = mountPage();
    await flushPromises();
    const first = deferred<unknown>();
    const second = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => first.promise).mockImplementationOnce(() => second.promise);
    const refresh = () => wrapper.find('[aria-label="刷新回放"]');
    await refresh().trigger("click");
    await refresh().trigger("click");
    first.resolve({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    await flushPromises();
    // 较早的一次手动加载结束时，较晚的一次还在进行：加载态保持。
    expect(refresh().attributes("loading")).toBe("true");
    second.resolve({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    await flushPromises();
    expect(refresh().attributes("loading")).not.toBe("true");
  });

  it("ignores errors of superseded list and table requests", async () => {
    api.listReplays.mockResolvedValueOnce({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const slowList = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => slowList.promise);
    await wrapper.find('[aria-label="刷新回放"]').trigger("click");
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    await wrapper.find('[aria-label="刷新回放"]').trigger("click");
    await flushPromises();
    slowList.reject(new Error("旧请求失败"));
    await flushPromises();
    expect(wrapper.text()).not.toContain("回放列表加载失败");
    const slowTable = deferred<unknown>();
    api.listReplayBars.mockImplementationOnce(() => slowTable.promise);
    (wrapper.vm as any).changeTablePage(2);
    api.listReplayBars.mockResolvedValue(bars);
    (wrapper.vm as any).changeTablePage(1);
    await flushPromises();
    slowTable.reject(new Error("旧页失败"));
    await flushPromises();
    expect(wrapper.text()).not.toContain("周期记录加载失败");
  });

  it("clears the polling warning after a successful selection", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    api.listReplays.mockRejectedValue(new Error("断网"));
    await pollOnce();
    await pollOnce();
    await pollOnce();
    expect(wrapper.text()).toContain("后台暂时无法访问");
    api.getReplay.mockResolvedValue(replay("r2", "succeeded"));
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("后台暂时无法访问");
  });

  it("polls both the series and the table and keeps the table steady", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    mountPage();
    await flushPromises();
    api.listReplayBars.mockClear();
    await pollOnce();
    const calls = api.listReplayBars.mock.calls;
    expect(calls.length).toBeGreaterThanOrEqual(2);
    expect(calls.some(call => call[1]?.brief)).toBe(true);
    expect(calls.some(call => !call[1]?.brief)).toBe(true);
  });

  it("drops in-flight poll and cancel requests on unmount and loads fresh state on remount", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    api.cancelReplay.mockReset();
    const first = mountPage();
    await flushPromises();
    const pendingPoll = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => pendingPoll.promise);
    await vi.advanceTimersByTimeAsync(5000);
    const pendingCancel = deferred<unknown>();
    api.cancelReplay.mockImplementationOnce(() => pendingCancel.promise);
    await first.find(".cancel-replay").trigger("click");
    first.unmount();

    // 模拟主视图切空间：先清空旧空间的 URL 参数，再按新空间重建页面。
    nav.route.query = { tab: "replay" };
    const nextList = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => nextList.promise);
    api.space!.selectedSpaceId = "stock";
    const second = mountPage();
    await nextTick();
    // 新空间的列表返回之前不显示旧空间的回放。
    expect(listText(second)).toBe("");
    // 旧实例的轮询失败不计数，取消返回也不再动新实例的状态。
    pendingPoll.reject(new Error("断网"));
    pendingCancel.resolve({});
    await flushPromises();
    expect((second.vm as any).pollFailures).toBe(0);
    expect((second.vm as any).awaitingMetrics).toBeNull();
    nextList.resolve({
      items: [
        replay("s1", "succeeded", "{}", { tasks: { spot: { factor_task_id: "ftask_stock", dataset_id: "dataset_factor_a" } } })
      ],
      page: { total: 1 }
    });
    api.getReplay.mockResolvedValue(
      replay("s1", "succeeded", "{}", { tasks: { spot: { factor_task_id: "ftask_stock", dataset_id: "dataset_factor_a" } } })
    );
    await flushPromises();
    expect(listText(second)).toContain("ftask_stock");
    expect(api.getReplay.mock.calls.at(-1)?.[0]).toBe("s1");
    second.unmount();
  });

  it("waits after its own cancel even when the browser clock is far ahead", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    // 浏览器比服务端快 10 分钟：取消时间在浏览器看来是 10 分钟前，但这是本页刚取消的。
    const cancelledAt = String(Date.now() - 600_000);
    api.getReplay.mockResolvedValue(replay("r1", "cancelled", "{}", { updated_at: cancelledAt }));
    api.listReplays.mockResolvedValue({ items: [replay("r1", "cancelled")], page: { total: 1 } });
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("正在等待写入");
  });

  it("waits when polling observes the transition to cancelled regardless of clocks", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    api.getReplay.mockResolvedValue(replay("r1", "cancelled", "{}", { updated_at: String(Date.now() - 600_000) }));
    await pollOnce();
    expect(wrapper.text()).toContain("正在等待写入");
  });

  it("judges a directly opened cancelled replay by server time", async () => {
    const cancelledAt = Date.now() - 600_000;
    const cancelled = replay("r1", "cancelled", "{}", { updated_at: String(cancelledAt) });
    api.listReplays.mockResolvedValue({ items: [cancelled], page: { total: 1 } });
    api.getReplay.mockResolvedValue(cancelled);
    // 服务端看来 30 秒前刚取消（浏览器时钟快 10 分钟）：等待。
    api.serverNow = cancelledAt + 30_000;
    let wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("正在等待写入");
    wrapper.unmount();
    // 服务端看来 10 分钟前取消：不等待。
    api.serverNow = cancelledAt + 600_000;
    wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
    wrapper.unmount();
    // 读不到服务端时间：不等待。
    api.serverNow = null;
    wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
  });

  it("keeps the user's selection made while a started replay is being listed", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, "succeeded")));
    api.startReplay.mockResolvedValue({ replay: replay("r9", "queued"), bar_count: 3, first_bar_end: "", last_bar_end: "" });
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.strategy_id = "s1";
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    await nextTick();
    const list = deferred<unknown>();
    api.listReplays.mockImplementationOnce(() => list.promise);
    await wrapper
      .findAll("button")
      .find(button => button.text() === "开始回放")!
      .trigger("click");
    await flushPromises();
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    list.resolve({ items: [replay("r9", "queued"), replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 3 } });
    await flushPromises();
    expect(vm.selectedId).toBe("r2");
  });

  it("keeps the table page when reloading after a cancel", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    api.cancelReplay.mockResolvedValue({});
    const wrapper = mountPage();
    await flushPromises();
    (wrapper.vm as any).changeTablePage(3);
    await flushPromises();
    api.getReplay.mockResolvedValue(justCancelled("r1"));
    api.listReplayBars.mockClear();
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    const tableCalls = api.listReplayBars.mock.calls.filter(call => !call[1]?.brief);
    expect(tableCalls.at(-1)?.[1]).toMatchObject({ page: 3 });
    expect((wrapper.vm as any).tablePage).toBe(3);
  });

  it("reports a failed cancel once and not after unmount", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const failure = new Error("网络错误");
    api.cancelReplay.mockRejectedValueOnce(failure);
    await wrapper.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect(api.reportError).toHaveBeenCalledTimes(1);
    expect(api.reportError).toHaveBeenCalledWith(failure);
    expect(Message.error).not.toHaveBeenCalled();
    const pending = deferred<unknown>();
    api.cancelReplay.mockImplementationOnce(() => pending.promise);
    await wrapper.find(".cancel-replay").trigger("click");
    wrapper.unmount();
    pending.reject(new Error("旧空间的取消失败"));
    await flushPromises();
    expect(api.reportError).toHaveBeenCalledTimes(1);
  });

  it("drops in-flight requests after unmount", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    const pending = deferred<unknown>();
    api.getReplay.mockImplementation(() => pending.promise);
    const wrapper = mountPage();
    await flushPromises();
    wrapper.unmount();
    api.listReplayBars.mockClear();
    pending.resolve(replay("r1", "succeeded"));
    await flushPromises();
    expect(api.listReplayBars).not.toHaveBeenCalled();
    expect(api.chartSpecs.length).toBe(0);
  });

  it("clears the detail error when a new selection starts", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockRejectedValueOnce(new Error("读取失败"));
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("回放详情加载失败：读取失败");
    const slow = deferred<unknown>();
    api.getReplay.mockImplementationOnce(() => slow.promise);
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("回放详情加载失败");
    slow.resolve(replay("r2", "succeeded"));
    await flushPromises();
  });

  it("reloads the definition list on remount and clears its previous error", async () => {
    api.loadAllStrategies.mockRejectedValueOnce(new Error("定义服务不可用"));
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    const first = mountPage();
    await flushPromises();
    expect(first.text()).toContain("策略定义加载失败：定义服务不可用");
    const before = api.loadAllStrategies.mock.calls.length;
    first.unmount();

    api.space!.selectedSpaceId = "stock";
    const second = mountPage();
    await flushPromises();
    expect(api.loadAllStrategies.mock.calls.length).toBe(before + 1);
    expect(second.text()).not.toContain("策略定义加载失败");
    second.unmount();
  });

  it("skips space-scoped loads when selectedSpaceId is empty and loads once mounted with a space", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.space!.selectedSpaceId = "";
    const empty = mountPage();
    await flushPromises();
    expect(api.loadAllStrategies).not.toHaveBeenCalled();
    expect(api.listReplays).not.toHaveBeenCalled();
    empty.unmount();

    api.space!.selectedSpaceId = "crypto";
    const ready = mountPage();
    await flushPromises();
    expect(api.loadAllStrategies).toHaveBeenCalledTimes(1);
    expect(api.listReplays).toHaveBeenCalledTimes(1);
    ready.unmount();
  });

  it("does not show the table mask while polling", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.find(".table").attributes("data-loading")).toBe("false");
    const slow = deferred<unknown>();
    api.listReplayBars.mockImplementation((_id: string, params: any) => (params?.brief ? Promise.resolve(bars) : slow.promise));
    await pollOnce();
    expect(api.listReplayBars.mock.calls.some(call => !call[1]?.brief)).toBe(true);
    expect(wrapper.find(".table").attributes("data-loading")).toBe("false");
    slow.resolve(bars);
    await flushPromises();
  });

  it("ends the list loading state before the automatic selection finishes", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    const slow = deferred<unknown>();
    api.getReplay.mockImplementation(() => slow.promise);
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("正在加载回放详情");
    expect(wrapper.find('[aria-label="刷新回放"]').attributes("loading")).not.toBe("true");
    slow.resolve(replay("r1", "succeeded"));
    await flushPromises();
  });

  it("stops waiting for partial metrics when remounted for another space", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    api.cancelReplay.mockResolvedValue({});
    const first = mountPage();
    await flushPromises();
    api.getReplay.mockResolvedValue(justCancelled("r1"));
    await first.find(".cancel-replay").trigger("click");
    await flushPromises();
    expect((first.vm as any).awaitingMetrics).not.toBeNull();
    first.unmount();

    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.space!.selectedSpaceId = "stock";
    const second = mountPage();
    await flushPromises();
    expect((second.vm as any).awaitingMetrics).toBeNull();
    second.unmount();
  });

  it("keeps the table mask until the latest manual table load finishes", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded"));
    const wrapper = mountPage();
    await flushPromises();
    const first = deferred<unknown>();
    const second = deferred<unknown>();
    api.listReplayBars.mockImplementationOnce(() => first.promise).mockImplementationOnce(() => second.promise);
    (wrapper.vm as any).changeTablePage(2);
    (wrapper.vm as any).changeTablePage(3);
    await nextTick();
    first.resolve(bars);
    await flushPromises();
    expect(wrapper.find(".table").attributes("data-loading")).toBe("true");
    second.resolve(bars);
    await flushPromises();
    expect(wrapper.find(".table").attributes("data-loading")).toBe("false");
  });

  it("does not let a background refresh void a manual page load", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    api.listReplayBars.mockImplementation((_id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      return params?.page === 2 ? manual.promise : Promise.resolve(bars);
    });
    (wrapper.vm as any).changeTablePage(2);
    await nextTick();
    api.listReplayBars.mockClear();
    // 轮询看到状态变化，正常会刷新表格；手动翻页还没返回时不做后台刷新。
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}'));
    await pollOnce();
    expect(api.listReplayBars.mock.calls.filter(call => !call[1]?.brief)).toHaveLength(0);
    const page2 = { items: [bar(), { ...bar(), bar_end_time: "1788228000000" }], page: { total: 102 } };
    manual.resolve(page2);
    await flushPromises();
    expect((wrapper.vm as any).tablePage).toBe(2);
    expect((wrapper.vm as any).tableRows).toHaveLength(2);
  });

  it("refreshes the table once a manual page load finishes after the replay ended", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    const stale = { items: Array.from({ length: 10 }, () => bar()), page: { total: 60 } };
    const fresh = { items: Array.from({ length: 20 }, () => bar()), page: { total: 70 } };
    api.listReplayBars.mockImplementation((_id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      return params?.page === 2 ? manual.promise : Promise.resolve(bars);
    });
    (wrapper.vm as any).changeTablePage(2);
    await nextTick();
    // 轮询看到回放结束，但手动翻页还在途：跳过后台刷新；之后回放已是终态，轮询不会再刷新表格。
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":70,"ok_bars":70,"limitations":[]}'));
    await pollOnce();
    api.listReplayBars.mockClear();
    api.listReplayBars.mockImplementation((_id: string, params: any) => Promise.resolve(params?.brief ? bars : fresh));
    manual.resolve(stale);
    await flushPromises();
    const tableCalls = api.listReplayBars.mock.calls.filter(call => !call[1]?.brief);
    expect(tableCalls).toHaveLength(1);
    expect(tableCalls[0][1]).toMatchObject({ page: 2 });
    expect((wrapper.vm as any).tableTotal).toBe(70);
    expect((wrapper.vm as any).tableRows).toHaveLength(20);
    expect(wrapper.find(".table").attributes("data-loading")).toBe("false");
  });

  it("refreshes the table of a selected replay that ended while its first page was loading", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "running")], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, id === "r1" ? "succeeded" : "running")));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    const fresh = { items: Array.from({ length: 35 }, () => bar()), page: { total: 35 } };
    api.listReplayBars.mockImplementation((_id: string, params: any) => (params?.brief ? Promise.resolve(bars) : manual.promise));
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    api.getReplay.mockResolvedValue(replay("r2", "succeeded", '{"bars":35,"ok_bars":35,"limitations":[]}'));
    await pollOnce();
    api.listReplayBars.mockImplementation((_id: string, params: any) => Promise.resolve(params?.brief ? bars : fresh));
    manual.resolve({ items: Array.from({ length: 30 }, () => bar()), page: { total: 30 } });
    await flushPromises();
    expect((wrapper.vm as any).tableTotal).toBe(35);
    expect((wrapper.vm as any).tableRows).toHaveLength(35);
  });

  it("keeps retrying the table refresh when the refresh at the end of a replay fails", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const fresh = { items: Array.from({ length: 20 }, () => bar()), page: { total: 70 } };
    let tableCalls = 0;
    api.listReplayBars.mockImplementation((_id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      tableCalls += 1;
      return tableCalls === 1 ? Promise.reject(new Error("网络中断")) : Promise.resolve(fresh);
    });
    // 轮询看到回放结束，同一轮的表格刷新失败；之后回放是终态、列表里也没有运行中的回放，只靠待刷新继续重试。
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":70,"ok_bars":70,"limitations":[]}'));
    await pollOnce();
    expect(tableCalls).toBe(1);
    expect((wrapper.vm as any).tableRows).toHaveLength(1);
    await pollOnce();
    expect(tableCalls).toBe(2);
    expect((wrapper.vm as any).tableTotal).toBe(70);
    expect((wrapper.vm as any).tableRows).toHaveLength(20);
    // 刷新成功后不再轮询。
    api.getReplay.mockClear();
    await pollOnce();
    expect(api.getReplay).not.toHaveBeenCalled();
    expect(tableCalls).toBe(2);
  });

  it("still refreshes once after a manual page load fails", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    api.listReplayBars.mockImplementation((_id: string, params: any) => (params?.brief ? Promise.resolve(bars) : manual.promise));
    (wrapper.vm as any).changeTablePage(2);
    await nextTick();
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":2,"ok_bars":2,"limitations":[]}'));
    await pollOnce();
    // 手动请求失败后仍补一次静默刷新（回放已结束，轮询不会再刷新表格）；补刷新读到最新数据，错误随之清除。
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      Promise.resolve(params?.brief ? bars : { items: [bar(), bar()], page: { total: 2 } })
    );
    const tableCalls = () => api.listReplayBars.mock.calls.filter(call => !call[1]?.brief).length;
    const before = tableCalls();
    manual.reject(new Error("超时"));
    await flushPromises();
    expect(tableCalls()).toBe(before + 1);
    expect((wrapper.vm as any).tableRows).toHaveLength(2);
    expect((wrapper.vm as any).errors.table).toBe("");
  });

  it("shows the failure of the follow-up refresh and keeps retrying it", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    api.listReplayBars.mockImplementation((_id: string, params: any) => (params?.brief ? Promise.resolve(bars) : manual.promise));
    (wrapper.vm as any).changeTablePage(2);
    await nextTick();
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":2,"ok_bars":2,"limitations":[]}'));
    await pollOnce();
    // 手动请求成功（读到的是旧快照，错误已清除），补刷新失败：表格上提示，并继续待刷新。
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      params?.brief ? Promise.resolve(bars) : Promise.reject(new Error("超时"))
    );
    manual.resolve({ items: [bar()], page: { total: 1 } });
    await flushPromises();
    expect((wrapper.vm as any).errors.table).toContain("周期记录加载失败");
    // 恢复后下一轮轮询把表格补上，错误随之清除。
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      Promise.resolve(params?.brief ? bars : { items: [bar(), bar()], page: { total: 2 } })
    );
    await pollOnce();
    expect((wrapper.vm as any).tableRows).toHaveLength(2);
    expect((wrapper.vm as any).errors.table).toBe("");
  });

  it("retries a failed refresh even while the user is on an earlier page of a long replay", async () => {
    // 曲线有 3 页（120 根），用户停在第 1 页：状态没有变化时本来不刷新表格，但失败的刷新记为待刷新，要继续重试。
    const long = {
      items: Array.from({ length: 120 }, (_, index) => ({
        ...bar(),
        bar_end_time: String(Date.UTC(2026, 8, 1, index))
      })),
      page: { total: 120 }
    };
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "running"));
    let tableCalls = 0;
    const handle = (_id: string, params: any) => {
      if (params?.brief) return Promise.resolve(long);
      tableCalls += 1;
      if (tableCalls === 1) return Promise.resolve({ items: [bar()], page: { total: 120 } });
      return tableCalls === 2
        ? Promise.reject(new Error("网络中断"))
        : Promise.resolve({ items: [bar(), bar()], page: { total: 120 } });
    };
    api.listReplayBars.mockImplementation(handle);
    const wrapper = mountPage();
    await flushPromises();
    expect((wrapper.vm as any).tablePage).toBe(1);
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":120,"ok_bars":120,"limitations":[]}'));
    await pollOnce();
    expect(tableCalls).toBe(2);
    await pollOnce();
    expect(tableCalls).toBe(3);
    expect((wrapper.vm as any).tableRows).toHaveLength(2);
  });

  it("does not refresh a replay that is no longer shown when its manual page load finishes", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, id === "r1" ? "running" : "succeeded")));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    api.listReplayBars.mockImplementation((id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      return id === "r1" && params?.page === 2 ? manual.promise : Promise.resolve(bars);
    });
    (wrapper.vm as any).changeTablePage(2);
    await nextTick();
    api.getReplay.mockImplementation((id: string) =>
      Promise.resolve(replay(id, "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}'))
    );
    await pollOnce();
    // 用户切到另一个回放，它的详情还在加载（还没发出表格请求）时，旧回放的手动请求返回：不再为旧回放补刷新。
    const detail = deferred<unknown>();
    api.getReplay.mockImplementation((id: string) => (id === "r2" ? detail.promise : Promise.resolve(replay(id, "succeeded"))));
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    api.listReplayBars.mockClear();
    manual.resolve({ items: [bar()], page: { total: 60 } });
    await flushPromises();
    expect(api.listReplayBars.mock.calls.filter(call => call[0] === "r1")).toHaveLength(0);
    detail.resolve(replay("r2", "succeeded"));
    await flushPromises();
    expect((wrapper.vm as any).selectedId).toBe("r2");
  });

  it("does not carry a pending refresh over to a later selection of the same replay", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "running"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, id === "r1" ? "running" : "succeeded")));
    const wrapper = mountPage();
    await flushPromises();
    const manual = deferred<unknown>();
    api.listReplayBars.mockImplementation((id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      return id === "r1" && params?.page === 2 ? manual.promise : Promise.resolve(bars);
    });
    (wrapper.vm as any).changeTablePage(2);
    await nextTick();
    api.getReplay.mockImplementation((id: string) =>
      Promise.resolve(replay(id, "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}'))
    );
    await pollOnce();
    // 切走再切回 r1：选择自己的表格加载已经读到最新数据，不再多发一次后台刷新。
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    manual.resolve({ items: [bar()], page: { total: 60 } });
    await flushPromises();
    api.listReplayBars.mockClear();
    await wrapper.findAll("button.replay-row")[0].trigger("click");
    await flushPromises();
    const tableCalls = api.listReplayBars.mock.calls.filter(call => call[0] === "r1" && !call[1]?.brief);
    expect(tableCalls).toHaveLength(1);
  });

  it("returns the page number to the last shown page when a manual page flip fails", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    expect(vm.tablePage).toBe(1);
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      params?.brief ? Promise.resolve(bars) : Promise.reject(new Error("超时"))
    );
    vm.changeTablePage(2);
    await flushPromises();
    // 页码回到仍然显示着数据的第 1 页，分页组件才能再次触发翻页重试。
    expect(vm.tablePage).toBe(1);
    expect(vm.errors.table).toContain("周期记录加载失败");
    expect(vm.tableRows).toHaveLength(1);
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      Promise.resolve(params?.brief ? bars : { items: [bar(), bar()], page: { total: 102 } })
    );
    vm.changeTablePage(2);
    await flushPromises();
    expect(vm.tablePage).toBe(2);
    expect(vm.tableRows).toHaveLength(2);
    expect(vm.errors.table).toBe("");
  });

  it("keeps retrying after a manual page flip fails on a finished replay", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    let failing = true;
    api.listReplayBars.mockImplementation((_id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      return failing ? Promise.reject(new Error("net")) : Promise.resolve({ items: [bar(), bar()], page: { total: 2 } });
    });
    vm.changeTablePage(2);
    await flushPromises();
    failing = false;
    await pollOnce();
    expect(vm.tableRows).toHaveLength(2);
    expect(vm.errors.table).toBe("");
  });

  it("retries a failed first table load of a finished replay and returns to page 1", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, "succeeded")));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      Promise.resolve(params?.brief ? bars : { items: [bar()], page: { total: 150 } })
    );
    vm.changeTablePage(3);
    await flushPromises();
    expect(vm.tablePage).toBe(3);
    let failing = true;
    api.listReplayBars.mockImplementation((_id: string, params: any) => {
      if (params?.brief) return Promise.resolve(bars);
      return failing ? Promise.reject(new Error("net")) : Promise.resolve({ items: [bar(), bar()], page: { total: 2 } });
    });
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(vm.tablePage).toBe(1);
    failing = false;
    await pollOnce();
    expect(vm.tableRows).toHaveLength(2);
    expect(vm.errors.table).toBe("");
  });

  it("returns to page 1 when the table reload after a cancel fails", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      Promise.resolve(params?.brief ? bars : { items: [bar()], page: { total: 150 } })
    );
    vm.changeTablePage(3);
    await flushPromises();
    expect(vm.tablePage).toBe(3);
    api.listReplayBars.mockImplementation((_id: string, params: any) =>
      params?.brief ? Promise.resolve(bars) : Promise.reject(new Error("net"))
    );
    await vm.select("r1", { keepTablePage: true });
    await flushPromises();
    expect(vm.tablePage).toBe(1);
  });

  it("selects a replay started from an empty list only once", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.startReplay.mockResolvedValue({ replay: replay("r9", "queued"), bar_count: 3, first_bar_end: "", last_bar_end: "" });
    api.getReplay.mockResolvedValue(replay("r9", "queued"));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.strategy_id = "s1";
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    await nextTick();
    api.listReplays.mockResolvedValue({ items: [replay("r9", "queued")], page: { total: 1 } });
    await wrapper
      .findAll("button")
      .find(button => button.text() === "开始回放")!
      .trigger("click");
    await flushPromises();
    expect(vm.selectedId).toBe("r9");
    expect(api.getReplay.mock.calls.filter(call => call[0] === "r9")).toHaveLength(1);
  });

  it("counts the wait for a directly opened cancelled replay from the cancel time", async () => {
    const cancelledAt = Date.now() - 100_000;
    const cancelled = replay("r1", "cancelled", "{}", { updated_at: String(cancelledAt) });
    api.listReplays.mockResolvedValue({ items: [cancelled], page: { total: 1 } });
    api.getReplay.mockResolvedValue(cancelled);
    api.serverNow = Date.now();
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("正在等待写入");
    // 取消已过去 100 秒：最多再等 20 秒。
    await vi.advanceTimersByTimeAsync(25_000);
    await flushPromises();
    expect(wrapper.text()).not.toContain("正在等待写入");
  });

  it("shows A-share daily replay ranges as dates in the space zone", async () => {
    api.space = reactive({ selectedSpaceId: "stockcn", selectedSpace: { timezone: "Asia/Shanghai" } });
    const stock = replay("r1", "succeeded", "{}", {
      calendar: "cn_stock",
      start_time: "1788192000000",
      end_time: "1790784000000"
    });
    api.listReplays.mockResolvedValue({ items: [stock], page: { total: 1 } });
    api.getReplay.mockResolvedValue(stock);
    const wrapper = mountPage();
    await flushPromises();
    expect(listText(wrapper)).toContain("2026-09-01 UTC+8 → 2026-10-01 UTC+8（不含结束日）");
    expect(wrapper.find(".detail-facts").text()).toContain("区间2026-09-01 UTC+8 → 2026-10-01 UTC+8（不含结束日）");
  });

  it("releases the chart on unmount", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockResolvedValue(replay("r1", "succeeded", '{"bars":1,"ok_bars":1,"limitations":[]}'));
    const wrapper = mountPage();
    await flushPromises();
    expect(api.charts).toHaveLength(1);
    wrapper.unmount();
    expect(api.charts[0].release).toHaveBeenCalled();
  });
});

describe("strategy replay page URL state and create drawer", () => {
  const started = (id: string) => ({ replay: replay(id, "queued"), bar_count: 3, first_bar_end: "", last_bar_end: "" });
  const click = async (wrapper: ReturnType<typeof mountPage>, text: string) => {
    await wrapper
      .findAll("button")
      .find(button => button.text() === text)!
      .trigger("click");
    await flushPromises();
  };

  beforeEach(() => {
    vi.useFakeTimers();
    api.chartSpecs.length = 0;
    api.charts.length = 0;
    api.space = reactive({ selectedSpaceId: "crypto" });
    nav.route = reactive({ name: "strategy-tasks", query: { tab: "replay" } });
    nav.async = false;
    nav.history.length = 0;
    for (const fn of [
      api.getInstance,
      api.getReplay,
      api.listReplays,
      api.listReplayBars,
      api.startReplay,
      api.cancelReplay,
      api.pinReplay,
      api.evaluateReplaySplit,
      api.compareReplays,
      api.listFactorTasks,
      api.loadAllStrategies
    ])
      fn.mockReset();
    api.serverNow = null;
    api.loadAllStrategies.mockResolvedValue(undefined);
    api.listFactorTasks.mockResolvedValue({ factor_tasks: [], page_result: { has_more: false } });
    api.listReplayBars.mockResolvedValue(bars);
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded")], page: { total: 1 } });
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, "succeeded")));
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("opens an explicit replay_id even when it is not on the list page, with its bar page", async () => {
    nav.route.query = { tab: "replay", replay_id: "r9", bar_page: "2" };
    mountPage();
    await flushPromises();
    expect(api.getReplay.mock.calls.map(call => call[0])).toEqual(["r9"]);
    const fullPages = api.listReplayBars.mock.calls.filter(call => !call[1].brief).map(call => call[1].page);
    expect(fullPages).toEqual([2]);
  });

  it("does not fall back to the first record when the explicit replay cannot be read", async () => {
    nav.route.query = { tab: "replay", replay_id: "r9" };
    api.getReplay.mockRejectedValue(new Error("找不到回放"));
    const wrapper = mountPage();
    await flushPromises();
    expect(api.getReplay.mock.calls.map(call => call[0])).toEqual(["r9"]);
    expect(wrapper.text()).toContain("回放详情加载失败：找不到回放");
    api.getReplay.mockImplementation((id: string) => Promise.resolve(replay(id, "succeeded")));
    await click(wrapper, "重试");
    expect(api.getReplay.mock.calls.at(-1)?.[0]).toBe("r9");
    expect(wrapper.text()).not.toContain("回放详情加载失败");
  });

  it("writes the auto selection with replace and a user pick with push", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    const wrapper = mountPage();
    await flushPromises();
    expect(nav.history[0]).toEqual({ mode: "replace", query: { tab: "replay", replay_id: "r1" } });
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(nav.history.filter(item => item.mode === "push")).toEqual([
      { mode: "push", query: { tab: "replay", replay_id: "r2" } }
    ]);
    expect(nav.route.query).toEqual({ tab: "replay", replay_id: "r2" });
  });

  it("follows back/forward navigation to another replay", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    const wrapper = mountPage();
    await flushPromises();
    nav.route.query = { tab: "replay", replay_id: "r2" };
    await flushPromises();
    expect(wrapper.findAll("button.replay-row")[1].attributes("aria-current")).toBe("true");
  });

  it("prefills a definition and clears the prefill from the URL when the drawer closes", async () => {
    nav.route.query = { tab: "replay", create: "1", strategy_id: "s1" };
    const wrapper = mountPage();
    await flushPromises();
    expect((wrapper.vm as any).form.strategy_id).toBe("s1");
    await click(wrapper, "关闭");
    expect(nav.route.query.create).toBeUndefined();
    expect(nav.route.query.strategy_id).toBeUndefined();
    expect(wrapper.find(".drawer").attributes("data-visible")).toBe("false");
  });

  it("opens the create drawer with a push entry", async () => {
    const wrapper = mountPage();
    await flushPromises();
    nav.history.length = 0;
    await click(wrapper, "发起回放");
    expect(nav.history).toEqual([{ mode: "push", query: { tab: "replay", create: "1", replay_id: "r1" } }]);
  });

  it("keeps the draft while the drawer is closed and reopened", async () => {
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    vm.form.spot_fee_bps = 25;
    await click(wrapper, "发起回放");
    await click(wrapper, "关闭");
    await click(wrapper, "发起回放");
    expect(vm.form.tasks.spot).toBe("ftask_a");
    expect(vm.form.spot_fee_bps).toBe(25);
  });

  it("rejects an end time that is not after the start without calling the API", async () => {
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    vm.form.strategy_id = "s1";
    vm.form.range = [Date.parse("2026-09-02T00:00:00Z"), Date.parse("2026-09-01T00:00:00Z")];
    // 等表单按定义读回要绑定的任务
    await flushPromises();
    await click(wrapper, "开始回放");
    expect(api.startReplay).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain("结束时间必须晚于开始时间");
  });

  it("closes the drawer and points the URL at the new replay after a successful start", async () => {
    api.listReplays.mockResolvedValue({ items: [], page: { total: 0 } });
    api.startReplay.mockResolvedValue(started("r5"));
    api.getReplay.mockResolvedValue(replay("r5", "queued"));
    nav.route.query = { tab: "replay", create: "1" };
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    vm.form.strategy_id = "s1";
    // 区间是毫秒时刻（选择器按空间时区换算），提交时写成不带毫秒的 UTC RFC3339
    vm.form.range = [Date.parse("2026-09-01T01:30:00Z"), Date.parse("2026-09-01T07:00:00Z")];
    await flushPromises();
    await click(wrapper, "开始回放");
    expect(api.startReplay).toHaveBeenCalledTimes(1);
    expect(api.startReplay.mock.calls[0][0]).toMatchObject({
      start_time: Date.parse("2026-09-01T01:30:00Z"),
      end_time: Date.parse("2026-09-01T07:00:00Z")
    });
    expect(nav.route.query).toEqual({ tab: "replay", replay_id: "r5" });
    expect(wrapper.find(".drawer").attributes("data-visible")).toBe("false");
  });

  it("restores a deep link once mounted with a selected space", async () => {
    api.space.selectedSpaceId = "";
    nav.route.query = { tab: "replay", replay_id: "r9", page: "2" };
    const empty = mountPage();
    await flushPromises();
    expect(api.getReplay).not.toHaveBeenCalled();
    empty.unmount();

    api.space.selectedSpaceId = "crypto";
    const ready = mountPage();
    await flushPromises();
    expect(api.getReplay.mock.calls.map(call => call[0])).toEqual(["r9"]);
    expect(nav.route.query).toMatchObject({ replay_id: "r9", page: "2" });
    ready.unmount();
  });

  it("shows list errors beside the list with a retry", async () => {
    api.listReplays.mockRejectedValueOnce(new Error("列表失败")).mockResolvedValue({ items: [], page: { total: 0 } });
    const wrapper = mountPage();
    await flushPromises();
    expect(wrapper.text()).toContain("回放列表加载失败：列表失败");
    await click(wrapper, "重试");
    expect(wrapper.text()).not.toContain("回放列表加载失败");
  });

  it("keeps the push entry when another write races it (async router)", async () => {
    nav.async = true;
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 40 } });
    const wrapper = mountPage();
    await flushPromises();
    nav.history.length = 0;
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    // push 还没生效时又翻页：后一次不能把 push 变成 replace。
    wrapper.findComponent({ name: "ReplayRecordList" }).vm.$emit("pageChange", 2);
    await flushPromises();
    expect(nav.history.map(item => item.mode)).not.toContain("replace");
  });

  it("follows the default selection when the URL drops replay_id", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    const wrapper = mountPage();
    await flushPromises();
    await wrapper.findAll("button.replay-row")[1].trigger("click");
    await flushPromises();
    expect(wrapper.findAll("button.replay-row")[1].attributes("aria-current")).toBe("true");
    nav.route.query = { tab: "replay" };
    await flushPromises();
    expect(wrapper.findAll("button.replay-row")[0].attributes("aria-current")).toBe("true");
    expect(nav.route.query).toEqual({ tab: "replay", replay_id: "r1" });
  });

  it("does not steal the selection after an external navigation during a start", async () => {
    api.listReplays.mockResolvedValue({ items: [replay("r1", "succeeded"), replay("r2", "succeeded")], page: { total: 2 } });
    let finish!: (value: unknown) => void;
    api.startReplay.mockReturnValue(new Promise(resolve => (finish = resolve)));
    const wrapper = mountPage();
    await flushPromises();
    const vm = wrapper.vm as any;
    vm.form.single_market = "spot";
    vm.form.tasks = { spot: "ftask_a" };
    vm.form.strategy_id = "s1";
    await click(wrapper, "开始回放");
    nav.route.query = { tab: "replay", replay_id: "r2" };
    await flushPromises();
    api.getReplay.mockClear();
    api.listReplays.mockResolvedValue({ items: [replay("r5", "queued"), replay("r1", "succeeded")], page: { total: 2 } });
    finish(started("r5"));
    await flushPromises();
    expect(api.getReplay.mock.calls.map(call => call[0])).not.toContain("r5");
    expect(nav.route.query.replay_id).toBe("r2");
  });

  it("renders 15 performance cards, swap_gross_value, weight bar, and exports UTF-8 BOM CSV", async () => {
    const richMetrics = JSON.stringify({
      bars: 10,
      ok_bars: 9,
      skipped_bars: 1,
      initial_equity: 1,
      final_equity: 1.25,
      total_return: 0.25,
      annualized_return: 1.1,
      max_drawdown: 0.08,
      annualized_volatility: 0.22,
      daily_annualized_volatility: 0.19,
      sharpe_ratio: 1.95,
      daily_sharpe_ratio: 1.82,
      sortino_ratio: 2.6,
      calmar_ratio: 13.75,
      fitness: 1.48,
      max_drawdown_peak_at: "2026-09-01T01:00:00Z",
      max_drawdown_trough_at: "2026-09-01T03:00:00Z",
      max_drawdown_recovered_at: "2026-09-01T06:00:00Z",
      max_drawdown_bars: 2,
      max_drawdown_recovery_bars: 3,
      positive_bars: 6,
      negative_bars: 3,
      flat_bars: 1,
      bar_win_rate: 0.6667,
      bar_payoff_ratio: 1.45,
      average_turnover: 0.1,
      average_holdings: 2,
      total_traded: 15.5,
      total_fee: 0.002,
      gross_margin_bps: 24.5,
      net_margin_bps: 16.2,
      unfilled_bars: 0,
      liquidations: 0,
      limitations: []
    });
    const swapReplay = replay("r_swap", "succeeded", richMetrics, {
      tasks: { swap: { factor_task_id: "ft_swap", dataset_id: "ds_swap" } }
    });
    api.listReplays.mockResolvedValue({ items: [swapReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(swapReplay);
    api.listReplayBars.mockResolvedValue({
      items: [
        {
          ...bar("{}"),
          equity: 100,
          spot_value: 0,
          swap_value: 0,
          swap_gross_value: 200,
          positions_json:
            '{"cash":100,"positions":{"BTC|swap":{"quantity":1,"last_price":100,"value":100},"ETH|swap":{"quantity":-2,"last_price":50,"value":-100}}}'
        }
      ],
      page: { total: 1 }
    });

    const createObjectURL = vi.fn(() => "blob:mock-csv");
    const revokeObjectURL = vi.fn();
    vi.stubGlobal("URL", { createObjectURL, revokeObjectURL });
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => undefined);

    try {
      const wrapper = mountPage();
      await flushPromises();

      expect(wrapper.findAll(".metric")).toHaveLength(15);
      expect(wrapper.text()).toContain("1.95");
      expect(wrapper.text()).toContain("1.82");
      expect(wrapper.text()).toContain("1.48");
      expect(wrapper.text()).toContain("24.50 / 16.20");
      expect(wrapper.text()).toContain("总成交 15.50 倍初始权益");
      expect(wrapper.text()).toContain("2.60");
      expect(wrapper.text()).toContain("峰值→谷底 2 期，恢复 3 期");
      expect(wrapper.text()).toContain("永续总名义价值 200.0000");

      const exportBtn = wrapper.findAll("button").find(b => b.text() === "导出周期 CSV")!;
      await exportBtn.trigger("click");
      expect(createObjectURL).toHaveBeenCalledTimes(1);
      expect(clickSpy).toHaveBeenCalledTimes(1);
      expect(revokeObjectURL).not.toHaveBeenCalled();
      vi.advanceTimersByTime(60_000);
      expect(revokeObjectURL).toHaveBeenCalledWith("blob:mock-csv");
      wrapper.unmount();
    } finally {
      clickSpy.mockRestore();
      vi.unstubAllGlobals();
    }
  });

  it("旧版含滑点回放缺少 total_traded/total_slippage 时显示“-”而非 0.00%，并提示旧版本未计算", async () => {
    const legacyMetrics = JSON.stringify({
      bars: 10,
      ok_bars: 10,
      skipped_bars: 0,
      initial_equity: 1,
      final_equity: 1.05,
      total_return: 0.05,
      max_drawdown: 0.02,
      average_turnover: 0.1,
      average_holdings: 1,
      total_fee: 0.001,
      unfilled_bars: 0,
      liquidations: 0,
      limitations: []
    });
    const legacyReplay = replay("r_legacy_slip", "succeeded", legacyMetrics, { slippage_bps: 2 });
    api.listReplays.mockResolvedValue({ items: [legacyReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(legacyReplay);
    api.listReplayBars.mockResolvedValue({ items: [bar("{}")], page: { total: 1 } });

    const wrapper = mountPage();
    await flushPromises();

    const cards = wrapper.findAll(".metric");
    const slipCard = cards.find(card => card.find("span").text() === "总滑点");
    expect(slipCard).toBeDefined();
    expect(slipCard!.find("strong").text()).toBe("-");
    expect(slipCard!.find("strong").attributes("title")).toBe("旧版回放未记录累计滑点");
    expect(slipCard!.text()).not.toContain("0.00%");

    const dailySharpeCard = cards.find(card => card.find("span").text() === "日频夏普");
    expect(dailySharpeCard!.find("strong").text()).toBe("-");
    expect(dailySharpeCard!.find("strong").attributes("title")).toBe("旧版本回放未计算");
    wrapper.unmount();
  });

  it("新版微额成交与零/负 Margin 正确渲染倍率与正负值，不抹零", async () => {
    const microMetrics = JSON.stringify({
      bars: 10,
      ok_bars: 10,
      skipped_bars: 0,
      initial_equity: 100,
      final_equity: 99.99,
      total_return: -0.0001,
      max_drawdown: 0.0001,
      average_turnover: 0.00001,
      average_holdings: 1,
      total_traded: 0.005, // 占初始权益 0.00005 (< 0.0001)
      total_fee: 0.00001,
      total_slippage: 0.00001,
      gross_margin_bps: 0,
      net_margin_bps: -4.25,
      fitness: -0.35,
      unfilled_bars: 0,
      liquidations: 0,
      limitations: []
    });
    const microReplay = replay("r_micro", "succeeded", microMetrics, { slippage_bps: 2 });
    api.listReplays.mockResolvedValue({ items: [microReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(microReplay);
    api.listReplayBars.mockResolvedValue({ items: [bar("{}")], page: { total: 1 } });

    const wrapper = mountPage();
    await flushPromises();

    expect(wrapper.text()).toContain("0.00 / -4.25");
    expect(wrapper.text()).toContain("-0.35");
    expect(wrapper.text()).toContain("总成交 <0.0001 倍初始权益");
    wrapper.unmount();
  });

  it("点击持仓与目标标的可加载源 K 线并叠加单标的信号打点", async () => {
    const startMs = Date.UTC(2026, 8, 2, 0, 0, 0);
    const barEndMs = startMs + 3_600_000;
    const dualReplay = replay("r_kline", "succeeded", "{}", {
      start_time: String(startMs),
      end_time: String(startMs + 2 * 3_600_000),
      tasks: {
        spot: { factor_task_id: "ft_spot", dataset_id: "ds_f_spot" },
        swap: { factor_task_id: "ft_swap", dataset_id: "ds_f_swap" }
      }
    });
    api.listReplays.mockResolvedValue({ items: [dualReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(dualReplay);
    api.listReplayBars.mockResolvedValue({
      items: [
        {
          ...bar("{}"),
          bar_end_time: String(barEndMs),
          spot_value: 100,
          swap_value: 0,
          swap_gross_value: 0,
          targets: [{ instrument_id: "ETH-USDT", target_weight: "-0.5", market: "swap" }],
          positions_json: '{"cash":100,"positions":{"BTC-USDT|spot":{"quantity":1,"last_price":100,"value":100}}}'
        }
      ],
      page: { total: 1 }
    });
    api.getFactorTask.mockImplementation(async (taskId: string) => ({
      task_id: taskId,
      space_id: "crypto",
      source_dataset_id: taskId === "ft_swap" ? "ds_kline_swap" : "ds_kline_spot",
      frequency: "1h",
      name: taskId,
      result_dataset_id: "ds_res",
      status: "enabled"
    }));
    api.queryTimeSeriesRows.mockImplementation(async (req: any) => ({
      rows: [
        {
          key: {
            space_id: "crypto",
            dataset_id: req.dataset_id,
            time_series: {
              subject_id: req.selectors[0].subject_id,
              frequency: "1h",
              data_time: new Date(startMs).toISOString(),
              series_tag: "venue:binance"
            }
          },
          fields: [
            { field_id: "open", value: { double_value: 99 } },
            { field_id: "high", value: { double_value: 105 } },
            { field_id: "low", value: { double_value: 98 } },
            { field_id: "close", value: { double_value: 100 } },
            { field_id: "volume", value: { double_value: 50 } }
          ]
        }
      ],
      page_result: { has_more: false }
    }));
    api.listReplayInstrumentEvents.mockResolvedValue([
      {
        bar_end_time: String(barEndMs),
        bar_start_time: String(startMs),
        action: "open_long",
        prev_quantity: 0,
        quantity: 1,
        price: 100,
        value: 100
      }
    ]);

    // 提供能渲染 #cell 插槽的 a-table / a-table-column stub，覆盖主表目标列与展开行持仓列两个点击入口
    const { defineComponent, h, provide, inject } = await import("vue");
    const RowsKey = Symbol("rows");
    const cellTable = defineComponent({
      props: ["data"],
      setup(props, { slots }) {
        provide(RowsKey, () => props.data || []);
        return () =>
          h("div", { class: "table" }, [
            slots.columns?.(),
            ...(props.data || []).map((row: any) => h("div", { class: "expanded" }, slots["expand-row"]?.({ record: row })))
          ]);
      }
    });
    const cellColumn = defineComponent({
      props: ["title"],
      setup(_props, { slots }) {
        const getRows = inject<() => any[]>(RowsKey, () => []);
        return () =>
          h(
            "div",
            getRows().map(row => slots.cell?.({ record: row }))
          );
      }
    });

    const all: Record<string, unknown> = { ...stubs, "a-table": cellTable, "a-table-column": cellColumn };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    // 1) 点击展开行持仓 BTC-USDT（现货），并核对多市场主表目标列明确带市场标识
    const links = wrapper.findAll("button.instrument-link");
    const btcLink = links.find(b => b.text().includes("BTC-USDT"))!;
    const ethLink = links.find(b => b.text().includes("ETH-USDT"))!;
    expect(btcLink).toBeDefined();
    expect(ethLink).toBeDefined();
    expect(ethLink.text()).toContain("ETH-USDT（永续）");

    await btcLink.trigger("click");
    await flushPromises();
    expect(api.listReplayInstrumentEvents).toHaveBeenLastCalledWith("r_kline", {
      instrument_id: "BTC-USDT",
      market: "spot"
    });
    expect(wrapper.find(".kline-modal-stub").attributes("data-visible")).toBe("true");
    expect(wrapper.find(".kline-modal-stub").attributes("data-subject")).toBe("BTC-USDT");
    expect(wrapper.find(".kline-modal-stub").attributes("data-subtitle")).toBe("现货");
    expect(wrapper.find(".kline-modal-stub").attributes("data-markers")).toBe("1");

    // 2) 点击主表目标 ETH-USDT（永续）
    await ethLink.trigger("click");
    await flushPromises();
    expect(api.listReplayInstrumentEvents).toHaveBeenLastCalledWith("r_kline", {
      instrument_id: "ETH-USDT",
      market: "swap"
    });
    expect(wrapper.find(".kline-modal-stub").attributes("data-subject")).toBe("ETH-USDT");
    expect(wrapper.find(".kline-modal-stub").attributes("data-subtitle")).toBe("永续");

    wrapper.unmount();
  });

  it("在回放证据与局限性区域集中展示日历版本、程序版本、因子指纹与运行覆盖", async () => {
    const evReplay = replay(
      "r_ev",
      "succeeded",
      JSON.stringify({
        bars: 12,
        ok_bars: 10,
        skipped_bars: 2,
        skip_reasons: { missing: 2 },
        initial_equity: 1,
        final_equity: 1.05,
        total_return: 0.05,
        max_drawdown: 0.01,
        average_turnover: 0.1,
        average_holdings: 2,
        total_fee: 0.001,
        unfilled_bars: 1,
        liquidations: 0,
        calendar_version: "2026-11-07",
        program_version: "v0.9.1",
        factors: { ma: "sha256:abcdef1234567890" },
        limitations: ["研究回放：按当期 close 成交"]
      }),
      {
        calendar: "cn_stock",
        dsl_hash: "sha256:1234567890abcdef"
      }
    );
    api.listReplays.mockResolvedValue({ items: [evReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(evReplay);
    api.listReplayBars.mockResolvedValue(bars);

    const all: Record<string, unknown> = { ...stubs };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    const evidenceText = wrapper.find(".evidence-grid").text();
    expect(evidenceText).toContain("A 股（cn_stock） · 数据版本 2026-11-07");
    expect(evidenceText).toContain("v0.9.1");
    expect(evidenceText).toContain("共 12 期（正常 10 / 跳过 2，未达成 1 / 清算 0）");
    expect(wrapper.text()).toContain("因子定义指纹：ma abcdef123456…；");
    expect(wrapper.text()).toContain("研究回放：按当期 close 成交");

    wrapper.unmount();
  });

  it("支持固定/取消固定基准回放，并正确展示 next_open 与紧凑落盘提示", async () => {
    const compactReplay = replay(
      "r_pin",
      "succeeded",
      JSON.stringify({
        bars: 3,
        ok_bars: 3,
        skipped_bars: 0,
        initial_equity: 1,
        final_equity: 1.05,
        total_return: 0.05,
        max_drawdown: 0,
        average_turnover: 0.1,
        average_holdings: 2,
        total_traded: 0.6,
        total_fee: 0.001,
        unfilled_bars: 0,
        liquidations: 0,
        limitations: ["紧凑落盘模式：逐期明细不保存目标权重与持仓快照"]
      }),
      { fill_mode: "next_open", compact_bars: true, pinned: false }
    );
    const pinnedReplay = { ...compactReplay, pinned: true };
    api.listReplays.mockResolvedValue({ items: [compactReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(compactReplay);
    api.listReplayBars.mockResolvedValue({
      items: [
        {
          bar_end_time: "1788224400000",
          status: "ok",
          targets: [],
          positions_json: "{}",
          summary_json: JSON.stringify({ ledger: { traded: 0.2, fee: 0.0002 } }),
          params_json: "{}",
          bar_return: 0.01,
          equity: 1.01,
          turnover: 0.1,
          fee: 0.0002,
          spot_value: 1.01,
          swap_value: 0,
          swap_gross_value: 0,
          holdings: 2,
          frozen: 0,
          skip_reason: "",
          unfilled: 0,
          liquidated: 0
        }
      ],
      page: { total: 1 }
    });
    api.pinReplay.mockResolvedValueOnce(pinnedReplay);

    const all: Record<string, unknown> = { ...stubs };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    expect(wrapper.text()).toContain("次根开盘价（Delay 1）");
    expect(wrapper.text()).toContain("紧凑落盘（未保存逐期目标与持仓快照）");

    const pinBtn = wrapper.findAll("button").find(btn => btn.text().trim() === "固定基准")!;
    expect(pinBtn).toBeDefined();
    await pinBtn.trigger("click");
    await flushPromises();

    expect(api.pinReplay).toHaveBeenCalledWith("r_pin", true);
    expect(wrapper.text()).toContain("已固定基准");
    expect(wrapper.text()).toContain("取消固定");

    wrapper.unmount();
  });

  it("next_open 永续回放切换全部成交价文案，并明确提示信号与执行错期", async () => {
    const swapNextOpen = replay(
      "r_swap_next",
      "succeeded",
      JSON.stringify({
        bars: 3,
        ok_bars: 3,
        skipped_bars: 0,
        initial_equity: 1,
        final_equity: 1.03,
        total_return: 0.03,
        max_drawdown: 0,
        average_turnover: 0.1,
        average_holdings: 1,
        total_traded: 0.4,
        total_fee: 0.0005,
        unfilled_bars: 0,
        liquidations: 0,
        limitations: ["研究回放（Delay 1）：按次根开盘价（next_open）成交"]
      }),
      {
        tasks: { swap: { factor_task_id: "ftask_swap", dataset_id: "dataset_factor_swap" } },
        fill_mode: "next_open",
        compact_bars: false,
        pinned: false
      }
    );
    api.listReplays.mockResolvedValue({ items: [swapNextOpen], page: { total: 1 } });
    api.getReplay.mockResolvedValue(swapNextOpen);
    api.listReplayBars.mockResolvedValue({
      items: [
        {
          bar_end_time: "1788224400000",
          status: "ok",
          targets: [{ instrument_id: "BTC-USDT", target_weight: "1", market: "swap", hold: false }],
          positions_json: JSON.stringify({ cash: 1, positions: {} }),
          summary_json: JSON.stringify({ ledger: { traded: 0, fee: 0 } }),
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
        }
      ],
      page: { total: 1 }
    });

    const { defineComponent, h } = await import("vue");
    const colTitleTable = defineComponent({
      props: { data: { type: Array, default: () => [] } },
      setup(props, { slots }) {
        return () => h("div", [slots.columns?.(), ...(props.data as any[]).map(row => slots["expand-row"]?.({ record: row }))]);
      }
    });
    const colTitleColumn = defineComponent({
      props: { title: { type: String, default: "" } },
      setup(props) {
        return () => h("span", { class: "col-title" }, props.title);
      }
    });
    const all: Record<string, unknown> = { ...stubs, "a-table": colTitleTable, "a-table-column": colTitleColumn };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    const text = wrapper.text();
    expect(text).toContain("成交按次根开盘价");
    expect(text).not.toContain("成交按收盘价");
    expect(text).toContain("本期信号（次根开盘执行）");
    expect(text).toContain("本期成交、持仓、换手与未达成对应上一期信号");

    wrapper.unmount();
  });

  it("展示分年/分季稳定性、多空归因与 Beta/容量，并支持空间时区 IS/OOS 切分、全链路 OOS 遮盖与切回放重置", async () => {
    const richReplay = replay(
      "r_pr1a",
      "succeeded",
      JSON.stringify({
        bars: 6,
        ok_bars: 6,
        skipped_bars: 2,
        skip_reasons: { missing: 2 },
        initial_equity: 100,
        final_equity: 120,
        total_return: 0.2,
        max_drawdown: 0.05,
        daily_sharpe_ratio: 1.8,
        average_turnover: 0.1,
        average_holdings: 2,
        total_traded: 200,
        total_fee: 0.2,
        bankrupt_at: String(Date.UTC(2026, 0, 7)), // 位于 OOS 区间，遮盖 OOS 时不得泄漏
        yearly: [
          { period: "2024", bars: 3, ok_bars: 3, total_return: -0.05, max_drawdown: 0.05, daily_sharpe_ratio: -0.4 },
          { period: "2025", bars: 3, ok_bars: 3, total_return: 0.26315789, max_drawdown: 0.02, daily_sharpe_ratio: 2.1 }
        ],
        quarterly: [{ period: "2024-Q4", bars: 3, ok_bars: 3, total_return: -0.05, max_drawdown: 0.05 }],
        worst_year: { period: "2024", bars: 3, ok_bars: 3, total_return: -0.05, max_drawdown: 0.05, daily_sharpe_ratio: -0.4 },
        recent_two_years: {
          period: "2024-06-01~2026-06-01",
          bars: 6,
          ok_bars: 6,
          total_return: 0.2,
          max_drawdown: 0.05,
          daily_sharpe_ratio: 0.5
        },
        leg_attribution: {
          long: { price_pnl: 15, fee: 0.1, slippage: 0, funding: 0, net_pnl: 14.9, average_exposure: 0.6 },
          short: { price_pnl: 5.2, fee: 0.1, slippage: 0, funding: 0, net_pnl: 5.1, average_exposure: 0.4 }
        },
        ex_post_beta: 0.15,
        ex_post_beta_benchmark: "BTC-USDT",
        ex_post_beta_samples: 60,
        capacity_p10: 500000,
        capacity_samples: 40,
        limitations: [
          "多空归因与事后 Beta 口径说明（静态假设）",
          "权益在 2026-01-07 这一期不为正（模拟爆仓），此后各期空仓：目标不再成交，权益保持不变",
          "期末权益不为正，不给出年化收益",
          "排队期间 View 重建了索引，回放区间的终点按新索引截短：区间内最后一根 K 线结束于 2026-01-07",
          "回放过程中 View 重建了 1 次索引，每次都按新索引复查了剩余区间后继续"
        ]
      }),
      { tasks: { swap: { factor_task_id: "ftask_swap", dataset_id: "dataset_factor_swap" } } }
    );
    const otherReplay = replay("r_other", "succeeded", JSON.stringify({ bars: 2, ok_bars: 2, total_return: 0.01 }));
    const sampleBars = Array.from({ length: 6 }, (_, idx) => ({
      bar_end_time: String(Date.UTC(2026, 0, idx + 2)),
      status: "ok",
      targets: [],
      positions_json: "{}",
      summary_json: "{}",
      params_json: "{}",
      bar_return: 0.03,
      equity: 100 + idx * 4,
      turnover: 0.1,
      fee: 0.02,
      spot_value: 0,
      swap_value: 20,
      swap_gross_value: 100,
      holdings: 2,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    }));
    api.listReplays.mockResolvedValue({ items: [richReplay, otherReplay], page: { total: 2 } });
    api.getReplay.mockImplementation(async (id: string) => (id === "r_other" ? otherReplay : richReplay));
    api.listReplayBars.mockResolvedValue({ items: sampleBars, page: { total: sampleBars.length } });
    api.evaluateReplaySplit.mockResolvedValue({
      split_time: String(Date.UTC(2026, 0, 5)),
      in_sample: {
        bars: 4,
        ok_bars: 4,
        first_bar_end: String(Date.UTC(2026, 0, 2)),
        last_bar_end: String(Date.UTC(2026, 0, 5)),
        total_return: 0.12,
        annualized_return: 0.6,
        max_drawdown: 0.02,
        sharpe_ratio: 2.0,
        daily_sharpe_ratio: 1.9,
        average_turnover: 0.1
      },
      out_of_sample: {
        bars: 2,
        ok_bars: 2,
        first_bar_end: String(Date.UTC(2026, 0, 6)),
        last_bar_end: String(Date.UTC(2026, 0, 7)),
        total_return: 0.0714,
        annualized_return: null,
        max_drawdown: 0.01,
        sharpe_ratio: 1.4,
        daily_sharpe_ratio: 1.3,
        average_turnover: 0.1
      },
      sharpe_consistency: 0.7,
      daily_sharpe_consistency: 0.6842,
      note: "样本内区间不足一周，省略年化与夏普；样本外发生爆仓，省略样本外年化与夏普"
    });

    // 显式设定空间时区为 America/New_York（与 UTC 和东八区均不同），验证 ZonedDatePicker 按空间时区换算。
    api.space!.selectedSpace = { timezone: "America/New_York" };
    const all: Record<string, unknown> = { ...stubs };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    const text = wrapper.text();
    expect(text).toContain("分年 / 分季稳定性");
    expect(text).toContain("最差自然年");
    expect(text).toContain("衰减提醒");
    expect(text).toContain("多空归因、事后 Beta 与资金容量");
    expect(text).toContain("0.1500");
    expect(text).toContain("BTC-USDT（60 日）");
    expect(text).toContain("50.00 万 USDT");
    expect(text).toContain("IS / OOS 样本内外切分");
    expect(text).toContain("模拟爆仓");
    expect(text).toContain("期末权益不为正，不给出年化收益");
    expect(text).toContain("回放区间的终点按新索引截短");
    expect(text).toContain("回放过程中 View 重建了 1 次索引");
    expect(text).toContain("跳过原因：");
    expect(wrapper.find(".replay-side").text()).toContain("累计收益 20.00% · 最大回撤 5.00%");

    // 点击 70 / 30 预设触发切分接口。
    const presetBtn = wrapper.findAll("button").find(btn => btn.text().trim() === "70 / 30")!;
    expect(presetBtn).toBeDefined();
    await presetBtn.trigger("click");
    await flushPromises();

    expect(api.evaluateReplaySplit).toHaveBeenCalledWith("r_pr1a", Date.UTC(2026, 0, 5));
    expect(wrapper.text()).toContain("0.70");
    expect(wrapper.text()).toContain("样本外发生爆仓");

    // 真实点击“遮盖 OOS”开关：隐藏全样本汇总卡片、左侧列表全样本行、稳定性卡片、归因卡片、OOS 爆仓告警/局限说明、跳过计数与 OOS note，截断图表与周期表。
    const maskSwitch = wrapper.find("button.switch-stub");
    expect(maskSwitch.exists()).toBe(true);
    await maskSwitch.trigger("click");
    await nextTick();

    const maskedText = wrapper.text();
    expect(maskedText).toContain("OOS 遮盖中（研究自律模式）");
    expect(maskedText).not.toContain("分年 / 分季稳定性");
    expect(maskedText).not.toContain("多空归因、事后 Beta 与资金容量");
    expect(maskedText).not.toContain("模拟爆仓");
    expect(maskedText).not.toContain("期末权益不为正");
    expect(maskedText).not.toContain("回放区间的终点按新索引截短");
    expect(maskedText).not.toContain("回放过程中 View 重建了 1 次索引");
    expect(maskedText).not.toContain("跳过原因：");
    expect(maskedText).not.toContain("样本外发生爆仓");
    expect(maskedText).toContain("多空归因与事后 Beta 口径说明（静态假设）");
    expect(maskedText).toContain("样本内区间不足一周");
    expect(wrapper.find(".replay-side").text()).toContain("已遮盖 OOS");
    expect(wrapper.find(".replay-side").text()).not.toContain("累计收益 20.00%");
    expect(wrapper.find(".metrics").exists()).toBe(false);
    expect((wrapper.vm as any).chartBars).toHaveLength(4);
    expect((wrapper.vm as any).visibleTableRows).toHaveLength(4);

    // ZonedDatePicker 禁止清空：发出空字符串不会把 splitTimeMs 清成 null 或解除遮盖。
    const picker = wrapper.find("input.date-picker-stub");
    expect(picker.attributes("data-allow-clear")).toBe("false");
    await picker.setValue("");
    await nextTick();
    expect((wrapper.vm as any).splitTimeMs).toBe(Date.UTC(2026, 0, 5));
    expect(wrapper.text()).toContain("OOS 遮盖中（研究自律模式）");

    // 在 America/New_York 时区输入 2026-01-03 19:00（= 2026-01-04 00:00 UTC）：
    // 1. 精确换算为 UTC 毫秒（不随浏览器本地时区漂移）；
    // 2. 立即作废旧的切分结果（不再展示基于旧切分点的过期 IS 列）。
    await picker.setValue("2026-01-03 19:00");
    await nextTick();
    expect((wrapper.vm as any).splitTimeMs).toBe(Date.UTC(2026, 0, 4, 0, 0));
    expect((wrapper.vm as any).chartBars).toHaveLength(3);
    expect(wrapper.text()).toContain("点击“重算切分”或上方比例按钮计算样本内外对比");
    expect(wrapper.text()).not.toContain("样本内区间不足一周");

    // 切换到另一条回放时，自动重置 OOS 遮盖与切分点。
    await (wrapper.vm as any).pick("r_other");
    await flushPromises();
    expect((wrapper.vm as any).oosMasked).toBe(false);

    wrapper.unmount();
  });

  it("运行中回放曲线随轮询增长时自动刷新默认 70% 切分点并作废过期切分结果", async () => {
    const runningReplay = replay("r_grow", "running", "{}");
    const makeBars = (n: number) =>
      Array.from({ length: n }, (_, idx) => ({
        bar_end_time: String(Date.UTC(2026, 0, idx + 2)),
        status: "ok",
        targets: [],
        positions_json: "{}",
        summary_json: "{}",
        params_json: "{}",
        bar_return: 0.01,
        equity: 1 + idx * 0.01,
        turnover: 0.1,
        fee: 0,
        spot_value: 1,
        swap_value: 0,
        swap_gross_value: 0,
        holdings: 1,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      }));
    api.listReplays.mockResolvedValue({ items: [runningReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(runningReplay);
    api.listReplayBars.mockResolvedValue({ items: makeBars(4), page: { total: 4 } });

    const all: Record<string, unknown> = { ...stubs };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    // 初始 4 根时默认 70% 切在 idx = floor(3 * 0.7) = 2（2026-01-04）。
    expect((wrapper.vm as any).splitTimeMs).toBe(Date.UTC(2026, 0, 4));

    // 模拟轮询追加到 10 根：尚未手动选过时自动前推到 idx = floor(9 * 0.7) = 6（2026-01-08）。
    (wrapper.vm as any).series = makeBars(10);
    await nextTick();
    expect((wrapper.vm as any).splitTimeMs).toBe(Date.UTC(2026, 0, 8));

    wrapper.unmount();
  });

  it("连续切换切分比例预设不被自身 watcher 作废，在途改日期时丢弃迟到的过期切分响应", async () => {
    const sampleBars = Array.from({ length: 10 }, (_, idx) => ({
      bar_end_time: String(Date.UTC(2026, 0, idx + 2)),
      status: "ok",
      targets: [],
      positions_json: "{}",
      summary_json: "{}",
      params_json: "{}",
      bar_return: 0.01,
      equity: 1 + idx * 0.01,
      turnover: 0.1,
      fee: 0,
      spot_value: 1,
      swap_value: 0,
      swap_gross_value: 0,
      holdings: 1,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    }));
    const r = replay("r_race", "succeeded", JSON.stringify({ bars: 10, ok_bars: 10, total_return: 0.1 }));
    api.listReplays.mockResolvedValue({ items: [r], page: { total: 1 } });
    api.getReplay.mockResolvedValue(r);
    api.listReplayBars.mockResolvedValue({ items: sampleBars, page: { total: 10 } });

    const deferred = () => {
      let resolve!: (val: any) => void;
      const promise = new Promise<any>(res => {
        resolve = res;
      });
      return { promise, resolve };
    };
    const makeEval = (splitMs: number, consistency: number, isReturn: number) => ({
      split_time: String(splitMs),
      in_sample: {
        bars: 5,
        ok_bars: 5,
        first_bar_end: String(Date.UTC(2026, 0, 2)),
        last_bar_end: String(splitMs),
        total_return: isReturn,
        annualized_return: null,
        max_drawdown: 0.01,
        sharpe_ratio: 1.5,
        daily_sharpe_ratio: 1.4,
        average_turnover: 0.1
      },
      out_of_sample: {
        bars: 5,
        ok_bars: 5,
        first_bar_end: String(splitMs + 86_400_000),
        last_bar_end: String(Date.UTC(2026, 0, 11)),
        total_return: 0.04,
        annualized_return: null,
        max_drawdown: 0.01,
        sharpe_ratio: 1.0,
        daily_sharpe_ratio: 1.0,
        average_turnover: 0.1
      },
      sharpe_consistency: consistency,
      daily_sharpe_consistency: consistency,
      note: ""
    });

    const d70 = deferred();
    const d50 = deferred();
    const d80 = deferred();
    api.evaluateReplaySplit.mockReturnValueOnce(d70.promise).mockReturnValueOnce(d50.promise).mockReturnValueOnce(d80.promise);

    api.space!.selectedSpace = { timezone: "UTC" };
    const all: Record<string, unknown> = { ...stubs };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    // 1) 点 70 / 30 并等待返回
    await wrapper
      .findAll("button")
      .find(b => b.text().trim() === "70 / 30")!
      .trigger("click");
    d70.resolve(makeEval(Date.UTC(2026, 0, 8), 0.71, 0.07));
    await flushPromises();
    expect(wrapper.text()).toContain("0.71");

    // 2) 已有结果后紧接着点 50 / 50（延迟返回）：watcher 不得自杀作废本次请求
    await wrapper
      .findAll("button")
      .find(b => b.text().trim() === "50 / 50")!
      .trigger("click");
    await nextTick();
    d50.resolve(makeEval(Date.UTC(2026, 0, 6), 0.55, 0.05));
    await flushPromises();
    expect(api.evaluateReplaySplit).toHaveBeenCalledTimes(2);
    expect(wrapper.text()).toContain("0.55");
    expect(wrapper.text()).not.toContain("0.71");

    // 3) 点 80 / 20 处于在途态（此时 evaluation 为空），在响应前通过日期选择器改切分点：迟到响应必须被丢弃
    await wrapper
      .findAll("button")
      .find(b => b.text().trim() === "80 / 20")!
      .trigger("click");
    await nextTick();
    const picker = wrapper.find("input.date-picker-stub");
    await picker.setValue("2026-01-04 00:00");
    await nextTick();
    d80.resolve(makeEval(Date.UTC(2026, 0, 9), 0.88, 0.08));
    await flushPromises();
    expect((wrapper.vm as any).splitTimeMs).toBe(Date.UTC(2026, 0, 4));
    expect(wrapper.text()).not.toContain("0.88");
    expect(wrapper.text()).toContain("点击“重算切分”或上方比例按钮计算样本内外对比");

    wrapper.unmount();
  });

  it("手动切分点在卡片重建后不回退 70%，且 OOS 遮盖期间前移切分点自动回夹周期表页码", async () => {
    const sampleBars = Array.from({ length: 200 }, (_, idx) => ({
      bar_end_time: String(Date.UTC(2026, 0, 1) + (idx + 1) * 3_600_000),
      status: "ok",
      targets: [],
      positions_json: "{}",
      summary_json: "{}",
      params_json: "{}",
      bar_return: 0.001,
      equity: 1 + idx * 0.001,
      turnover: 0.1,
      fee: 0,
      spot_value: 1,
      swap_value: 0,
      swap_gross_value: 0,
      holdings: 1,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    }));
    const r = replay("r_keep", "succeeded", JSON.stringify({ bars: 200, ok_bars: 200, total_return: 0.2 }));
    const r2 = replay("r_cmp", "succeeded", JSON.stringify({ bars: 200, ok_bars: 200, total_return: 0.1 }));
    api.listReplays.mockResolvedValue({ items: [r, r2], page: { total: 2 } });
    api.getReplay.mockResolvedValue(r);
    api.listReplayBars.mockImplementation(async (_id: string, query?: { page?: number; size?: number }) => {
      const size = query?.size ?? 50;
      const num = query?.page ?? 1;
      const start = (num - 1) * size;
      return { items: sampleBars.slice(start, start + size), page: { total: sampleBars.length } };
    });
    api.evaluateReplaySplit.mockResolvedValue({
      split_time: String(Date.UTC(2026, 0, 1) + 160 * 3_600_000),
      in_sample: {
        bars: 160,
        ok_bars: 160,
        first_bar_end: sampleBars[0].bar_end_time,
        last_bar_end: sampleBars[159].bar_end_time,
        total_return: 0.15,
        annualized_return: null,
        max_drawdown: 0.01,
        sharpe_ratio: 1.2,
        daily_sharpe_ratio: 1.1,
        average_turnover: 0.1
      },
      out_of_sample: {
        bars: 40,
        ok_bars: 40,
        first_bar_end: sampleBars[160].bar_end_time,
        last_bar_end: sampleBars[199].bar_end_time,
        total_return: 0.04,
        annualized_return: null,
        max_drawdown: 0.01,
        sharpe_ratio: 1.0,
        daily_sharpe_ratio: 1.0,
        average_turnover: 0.1
      },
      sharpe_consistency: 0.83,
      daily_sharpe_consistency: 0.9,
      note: ""
    });

    const all: Record<string, unknown> = { ...stubs };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    // 选择 80 / 20（idx = floor(199 * 0.8) = 159 -> 160 根）并开启 OOS 遮盖
    await wrapper
      .findAll("button")
      .find(b => b.text().trim() === "80 / 20")!
      .trigger("click");
    await flushPromises();
    const split80 = Number(sampleBars[159].bar_end_time);
    expect((wrapper.vm as any).splitTimeMs).toBe(split80);

    await wrapper.find("button.switch-stub").trigger("click");
    await nextTick();
    expect((wrapper.vm as any).chartBars).toHaveLength(160);

    // 场景 A：打开对比再关闭（ReplaySplitCard 卸载并重建），手动 80/20 切分点与遮盖范围必须保持不变
    (wrapper.vm as any).compareList = [r, r2];
    (wrapper.vm as any).compareVisible = true;
    await nextTick();
    (wrapper.vm as any).compareVisible = false;
    await nextTick();
    expect((wrapper.vm as any).splitTimeMs).toBe(split80);
    expect((wrapper.vm as any).chartBars).toHaveLength(160);

    // 场景 B：再次点击左侧当前已选中的同一回放（触发 detailLoading 卸载并重建卡片），手动切分点不得回退 70%
    const activeRow = wrapper.find("button.replay-row[aria-current='true']");
    expect(activeRow.exists()).toBe(true);
    await activeRow.trigger("click");
    await flushPromises();
    expect((wrapper.vm as any).splitTimeMs).toBe(split80);
    expect((wrapper.vm as any).chartBars).toHaveLength(160);

    // 场景 C0：遮盖中停在第 3 页时重读同一回放（retryDetail 走 keepTablePage 且短暂清空 series），页码必须保持第 3 页不掉回第 1 页
    await (wrapper.vm as any).changeTablePage(3);
    await flushPromises();
    expect((wrapper.vm as any).tablePage).toBe(3);
    await (wrapper.vm as any).retryDetail();
    await flushPromises();
    expect((wrapper.vm as any).tablePage).toBe(3);

    // 场景 C：遮盖保持开启状态下翻到第 4 页，再前移切分点到 50 / 50（100 根 = 2 页），页码必须自动回夹到第 2 页而非空表
    await (wrapper.vm as any).changeTablePage(4);
    await flushPromises();
    expect((wrapper.vm as any).tablePage).toBe(4);
    await wrapper
      .findAll("button")
      .find(b => b.text().trim() === "50 / 50")!
      .trigger("click");
    await flushPromises();
    expect((wrapper.vm as any).chartBars).toHaveLength(100);
    expect((wrapper.vm as any).tablePage).toBe(2);
    expect((wrapper.vm as any).visibleTableRows).toHaveLength(50);

    wrapper.unmount();
  });

  it("OOS 遮盖与标的 K 线弹窗及已取消部分指标联动：在途请求开遮盖作废、遮盖下透传 cutoffMs、后移不误关而前移重置", async () => {
    const startMs = Date.UTC(2026, 8, 1, 0, 0, 0);
    const hour = 3_600_000;
    const cancelledReplay = replay("r_kline_mask", "cancelled", JSON.stringify({ bars: 10, ok_bars: 10, total_return: 0.12 }), {
      start_time: String(startMs),
      end_time: String(startMs + 10 * hour),
      tasks: { spot: { factor_task_id: "ft_spot", dataset_id: "ds_f_spot" } }
    });
    const sampleBars = Array.from({ length: 10 }, (_, idx) => ({
      bar_end_time: String(startMs + (idx + 1) * hour),
      status: "ok",
      targets: [{ instrument_id: "BTC-USDT", target_weight: "1", market: "spot", hold: false }],
      positions_json: JSON.stringify({ cash: 0, positions: {} }),
      summary_json: "{}",
      params_json: "{}",
      bar_return: 0.01,
      equity: 1 + idx * 0.01,
      turnover: 0.1,
      fee: 0,
      spot_value: 1,
      swap_value: 0,
      swap_gross_value: 0,
      holdings: 1,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    }));
    const makeOhlcv = (count: number) =>
      Array.from({ length: count }, (_, idx) => ({
        key: {
          space_id: "crypto",
          dataset_id: "ds_kline_spot",
          time_series: {
            subject_id: "BTC-USDT",
            frequency: "1h",
            data_time: new Date(startMs + idx * hour).toISOString(),
            series_tag: "venue:binance"
          }
        },
        fields: [
          { field_id: "open", value: { double_value: 100 } },
          { field_id: "high", value: { double_value: 102 } },
          { field_id: "low", value: { double_value: 99 } },
          { field_id: "close", value: { double_value: 101 } },
          { field_id: "volume", value: { double_value: 10 } }
        ]
      }));

    api.listReplays.mockResolvedValue({ items: [cancelledReplay], page: { total: 1 } });
    api.getReplay.mockResolvedValue(cancelledReplay);
    api.listReplayBars.mockResolvedValue({ items: sampleBars, page: { total: 10 } });
    api.getFactorTask.mockResolvedValue({
      task_id: "ft_spot",
      space_id: "crypto",
      source_dataset_id: "ds_kline_spot",
      frequency: "1h",
      name: "ft_spot",
      result_dataset_id: "ds_f_spot",
      status: "enabled"
    });
    api.listReplayInstrumentEvents.mockResolvedValue([]);

    let resolveInflight!: (val: any) => void;
    const inflightPromise = new Promise<any>(res => {
      resolveInflight = res;
    });
    api.queryTimeSeriesRows.mockReset();
    api.queryTimeSeriesRows
      .mockReturnValueOnce(inflightPromise)
      .mockResolvedValueOnce({ rows: makeOhlcv(7), page_result: { has_more: false } });

    const { defineComponent, h, provide, inject } = await import("vue");
    const RowsKey = Symbol("rows_mask");
    const cellTable = defineComponent({
      props: ["data"],
      setup(props, { slots }) {
        provide(RowsKey, () => props.data || []);
        return () => h("div", { class: "table" }, [slots.columns?.()]);
      }
    });
    const cellColumn = defineComponent({
      props: ["title"],
      setup(_props, { slots }) {
        const getRows = inject<() => any[]>(RowsKey, () => []);
        return () =>
          h(
            "div",
            getRows().map(row => slots.cell?.({ record: row }))
          );
      }
    });
    const all: Record<string, unknown> = { ...stubs, "a-table": cellTable, "a-table-column": cellColumn };
    for (const name of passthrough) if (!(name in all)) all[name] = { template: "<div><slot /></div>" };
    const wrapper = mount(ReplayPage, { global: { stubs: all } });
    await flushPromises();

    // 未遮盖时：已取消回放展示部分指标总根数提示
    expect(wrapper.text()).toContain("以下是截至中断时的部分指标（共 10 根）");

    // 1) 未遮盖时点击标的，K 线请求仍在途期间开启 OOS 遮盖：在途请求必须立即作废，响应到达后不得弹出全样本 K 线
    const btcLink = wrapper.findAll("button.instrument-link")[0];
    expect(btcLink).toBeDefined();
    await btcLink.trigger("click");
    await nextTick();
    await wrapper.find("button.switch-stub").trigger("click");
    await nextTick();
    resolveInflight({ rows: makeOhlcv(10), page_result: { has_more: false } });
    await flushPromises();
    expect(wrapper.find(".kline-modal-stub").attributes("data-visible")).toBe("false");
    // 开启遮盖后隐藏已取消回放的全样本总根数提示
    expect(wrapper.text()).not.toContain("以下是截至中断时的部分指标");

    // 2) 遮盖中再次点击样本内标的：页面层必须把 splitTimeMs（默认 70% -> idx=6 -> startMs+7h）透传为 cutoffMs
    const maskedSplit = startMs + 7 * hour;
    expect((wrapper.vm as any).splitTimeMs).toBe(maskedSplit);
    const maskedLink = wrapper.findAll("button.instrument-link")[0];
    await maskedLink.trigger("click");
    await flushPromises();
    expect(api.queryTimeSeriesRows).toHaveBeenLastCalledWith(
      expect.objectContaining({
        time_range: {
          start_time: new Date(startMs).toISOString(),
          end_time: new Date(maskedSplit).toISOString()
        }
      })
    );
    expect(wrapper.find(".kline-modal-stub").attributes("data-visible")).toBe("true");

    // 3) 切分点后移（不放大泄露，如运行中轮询推进默认 70%）不误关弹窗；切分点前移立即重置关闭弹窗
    (wrapper.vm as any).splitTimeMs = startMs + 8 * hour;
    await nextTick();
    expect(wrapper.find(".kline-modal-stub").attributes("data-visible")).toBe("true");

    (wrapper.vm as any).splitTimeMs = startMs + 5 * hour;
    await nextTick();
    expect(wrapper.find(".kline-modal-stub").attributes("data-visible")).toBe("false");

    wrapper.unmount();
  });
});
