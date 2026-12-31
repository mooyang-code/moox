import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterAll, afterEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";
import type { ReplayFormState } from "./replay-form-model";
import ReplayCreateForm from "./replay-create-form.vue";
import { registerFixtureDefinitions } from "../../../../tests/strategy-requirement";

const mounted: VueWrapper[] = [];

// 挂载前把表单的定义列表登记给要求的模拟（页面按定义 ID 向后端读要求）
function mountWithDefinitions(options: { props: { strategies: unknown }; global?: Record<string, unknown> }) {
  registerFixtureDefinitions(options.props.strategies as { strategy_id: string; dsl_yaml?: string }[]);
  const wrapper = mount(ReplayCreateForm, options as never);
  mounted.push(wrapper as VueWrapper);
  return wrapper;
}

// 每个用例结束卸载表单（清掉 Arco 组件里的定时器），文件结束前再等一会儿让剩下的回调跑完：
// 否则 jsdom 环境销毁后定时器还会触发、读 window._location 报未处理的错误，整次测试失败（2026-12-04 CI 机器负载高时出现）。
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
});
afterAll(() => new Promise(resolve => setTimeout(resolve, 100)));

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

describe("回放表单的区间", () => {
  it("选的任务都是日线时，默认的整点区间吸附成整天再提交", async () => {
    const form: ReplayFormState = {
      source: "definition",
      strategy_id: "s1",
      dsl_yaml: "",
      instance_id: "",
      single_market: "spot",
      tasks: { spot: "ftask_d" },
      range: [Date.parse("2026-10-08T10:00:00Z"), Date.parse("2026-11-07T10:00:00Z")],
      spot_fee_bps: 10,
      swap_fee_bps: 10,
      slippage_bps: 0,
      rebalance_threshold_pct: 5,
      funding_column: "",
      input: "view",
      fill_mode: "close",
      compact_bars: false
    };
    const wrapper = mountWithDefinitions({
      props: {
        modelValue: form,
        strategies: [{ strategy_id: "s1", name: "日线", dsl_yaml: "name: a\n" }] as never,
        tasks: [{ task_id: "ftask_d", frequency: "1d" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(form.range).toEqual([Date.parse("2026-10-08T00:00:00Z"), Date.parse("2026-11-08T00:00:00Z")]);
    expect(wrapper.text()).toContain("日线任务按日期回放：起止两天都含在内");
  });
});

describe("回放表单的资金费列", () => {
  const strategies = [
    { strategy_id: "m_swap", name: "成员", dsl_yaml: "name: b\nbar: 1h\nmarket: {select: swap}\n" },
    {
      strategy_id: "p",
      name: "池",
      dsl_yaml:
        "name: p\nbar: 1h\nstrategy_pool:\n  members:\n    - {id: b, strategy: m_swap}\n  allocation: {method: fixed, ratios: {b: 1}}\n  fees: {funding_column: funding_rate}\n"
    }
  ];
  const instanceForm = (strategyId: string): ReplayFormState => ({
    source: "definition",
    strategy_id: "",
    dsl_yaml: "",
    instance_id: "i1",
    instance_strategy_id: strategyId,
    single_market: "",
    tasks: { swap: "ftask_b" },
    range: [Date.parse("2026-10-08T10:00:00Z"), Date.parse("2026-11-07T10:00:00Z")],
    spot_fee_bps: 10,
    swap_fee_bps: 10,
    slippage_bps: 0,
    rebalance_threshold_pct: 5,
    funding_column: "",
    input: "view",
    fill_mode: "close",
    compact_bars: false
  });
  const mountForm = (form: ReplayFormState) =>
    mountWithDefinitions({
      props: {
        modelValue: form,
        strategies: strategies as never,
        tasks: [{ task_id: "ftask_b", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });

  it("从池实例发起时不显示资金费列，说明资金费按池 DSL 结算", async () => {
    const wrapper = mountForm(instanceForm("p"));
    await flushPromises();
    expect(wrapper.text()).not.toContain("资金费列（可选）");
    expect(wrapper.text()).toContain("资金费按池 DSL 的 fees.funding_column 结算");
  });

  it("从普通永续策略的实例发起时照常显示资金费列", async () => {
    const wrapper = mountForm(instanceForm("m_swap"));
    await flushPromises();
    expect(wrapper.text()).toContain("资金费列（可选）");
    expect(wrapper.text()).toContain("资金费要在下面写资金费列才计入");
  });
});

describe("回放表单的因子数据来源", () => {
  const tunedDSL = 'name: t\nfactor_params:\n  ma__var:\n    window: {default: "close"}\nrules: []\n';
  const mountForm = (form: ReplayFormState, dsl: string) =>
    mountWithDefinitions({
      props: {
        modelValue: form,
        strategies: [{ strategy_id: "s1", name: "策略", dsl_yaml: dsl }] as never,
        tasks: [{ task_id: "ftask_a", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
  const base = (): ReplayFormState => ({
    source: "definition",
    strategy_id: "s1",
    dsl_yaml: "",
    instance_id: "",
    single_market: "spot",
    tasks: { spot: "ftask_a" },
    range: [Date.parse("2026-10-08T10:00:00Z"), Date.parse("2026-11-07T10:00:00Z")],
    spot_fee_bps: 10,
    swap_fee_bps: 10,
    slippage_bps: 0,
    rebalance_threshold_pct: 5,
    funding_column: "",
    input: "view",
    fill_mode: "close",
    compact_bars: false
  });

  it("声明了 factor_params 的策略自动切到因子现算，结果 View 不能选", async () => {
    const form = base();
    const wrapper = mountForm(form, tunedDSL);
    await flushPromises();
    expect(form.input).toBe("compute");
    expect(wrapper.text()).toContain("因子数据来源");
    expect(wrapper.text()).toContain("只能用因子现算");
  });

  it("普通策略默认读结果 View，选因子现算时说明它的限制", async () => {
    const form = reactive(base());
    const wrapper = mountForm(form, "name: a\n");
    await flushPromises();
    expect(form.input).toBe("view");
    expect(wrapper.text()).toContain("区间受 View 保留的根数限制");
    form.input = "compute";
    await flushPromises();
    expect(wrapper.text()).toContain("不受 View 保留根数限制");
  });

  it("读取策略要绑定的任务失败时提示读取失败并支持重试，不再误导为请选择计算任务", async () => {
    const { validateReplayForm } = await import("./replay-form-model");
    reqMock.error = "策略服务暂不可用";
    reqMock.reload.mockReset();
    try {
      const form = reactive({ ...base(), single_market: "", tasks: {} });
      const wrapper = mountForm(form, "name: a\n");
      await flushPromises();
      expect(form.requirement_error).toBe("策略服务暂不可用");
      expect(wrapper.text()).toContain("读取策略要绑定的计算任务失败：策略服务暂不可用");
      expect(validateReplayForm(form)).toBe("读取策略要绑定的计算任务失败：策略服务暂不可用");
      const retry = wrapper.findAll(".arco-link").find(link => link.text().includes("重试"));
      expect(retry).toBeDefined();
      await retry!.trigger("click");
      expect(reqMock.reload).toHaveBeenCalledTimes(1);
    } finally {
      reqMock.error = "";
    }
  });

  it("DSL 草稿模式支持一键填入全池等权基准模板并自动开启紧凑落盘；已有自定义草稿时先二次确认", async () => {
    const confirmSpy = vi
      .spyOn(ArcoVue.Modal, "confirm")
      .mockImplementation((config: any) => ({ close: vi.fn(), update: vi.fn(), _config: config }) as never);
    try {
      // 空草稿：直接填入，不弹确认框。
      const form = reactive({ ...base(), source: "dsl" as const, dsl_yaml: "", compact_bars: false });
      const wrapper = mountForm(form, "name: a\n");
      await flushPromises();
      const btn = wrapper.findAll("button").find(b => b.text().includes("填入全池等权基准模板"));
      expect(btn).toBeDefined();
      await btn!.trigger("click");
      expect(confirmSpy).not.toHaveBeenCalled();
      expect(form.dsl_yaml).toContain('score: "0"');
      expect(form.dsl_yaml).toContain("top: 10000");
      expect(form.compact_bars).toBe(true);

      // 已是相同模板时再次点击：也不弹确认框。
      await btn!.trigger("click");
      expect(confirmSpy).not.toHaveBeenCalled();

      // 已有自定义未保存草稿时点击：先弹二次确认，确认前不覆盖；用户确认后才替换并开启紧凑落盘。
      form.dsl_yaml = "name: my_custom_draft\nrules: []\n";
      form.compact_bars = false;
      await btn!.trigger("click");
      expect(confirmSpy).toHaveBeenCalledTimes(1);
      expect(form.dsl_yaml).toBe("name: my_custom_draft\nrules: []\n");
      expect(form.compact_bars).toBe(false);

      const modalCfg = confirmSpy.mock.calls[0][0] as { onOk?: () => void };
      modalCfg.onOk?.();
      expect(form.dsl_yaml).toContain('score: "0"');
      expect(form.compact_bars).toBe(true);
    } finally {
      confirmSpy.mockRestore();
    }
  });

  it("宽截面 method: signal（候选 > 50）默认勾选紧凑落盘，小截面不自动勾选，且允许同一来源下手动关闭", async () => {
    const wideSignalDSL = `name: wide_sig
rules:
  - id: long_r
    score: alpha
    select: { top: 0.5 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 0.5 }
    weight: { total: 0.5, method: signal }
`;
    const narrowSignalDSL = `name: narrow_sig
rules:
  - id: long_r
    score: alpha
    select: { top: 20 }
    weight: { total: 1, method: signal }
`;
    // 1. 已保存定义：宽截面 signal 自动勾选紧凑落盘
    const form = reactive({ ...base(), strategy_id: "wide_1", compact_bars: false });
    const wrapper = mountWithDefinitions({
      props: {
        modelValue: form,
        strategies: [
          { strategy_id: "wide_1", name: "宽截面1", dsl_yaml: wideSignalDSL },
          { strategy_id: "wide_2", name: "宽截面2", dsl_yaml: wideSignalDSL },
          { strategy_id: "narrow_1", name: "窄截面", dsl_yaml: narrowSignalDSL }
        ] as never,
        tasks: [{ task_id: "ftask_a", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(form.compact_bars).toBe(true);
    expect(wrapper.text()).toContain("已开启紧凑落盘以防撑爆数据库");

    // 同一来源下手动关闭紧凑落盘后，修改其他字段不覆盖用户选择，提示切换为建议文案
    form.compact_bars = false;
    form.slippage_bps = 5;
    await flushPromises();
    expect(form.compact_bars).toBe(false);
    expect(wrapper.text()).toContain("当前已关闭");

    // 切换到另一份宽截面 signal 定义时重新默认勾选
    form.strategy_id = "wide_2";
    await flushPromises();
    expect(form.compact_bars).toBe(true);

    // 从宽截面（系统自动勾选）切到窄截面时自动撤回紧凑落盘，避免窄策略无声丢失逐期明细
    form.strategy_id = "narrow_1";
    await flushPromises();
    expect(form.compact_bars).toBe(false);

    // 若用户手动开启紧凑落盘后再切换窄定义，不撤回用户显式选择
    form.compact_bars = true;
    await flushPromises();
    form.strategy_id = "wide_1";
    await flushPromises();
    form.strategy_id = "narrow_1";
    await flushPromises();
    expect(form.compact_bars).toBe(true);

    // 2. 窄截面 signal 定义（top: 20 <= 50）不自动勾选
    const narrowForm = reactive({ ...base(), strategy_id: "narrow_1", compact_bars: false });
    mountWithDefinitions({
      props: {
        modelValue: narrowForm,
        strategies: [{ strategy_id: "narrow_1", name: "窄截面", dsl_yaml: narrowSignalDSL }] as never,
        tasks: [{ task_id: "ftask_a", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(narrowForm.compact_bars).toBe(false);

    // 3. DSL 草稿模式粘贴宽截面 signal 时自动勾选；同草稿手动关闭后经历非法 YAML 中间态并恢复合法时仍保持关闭
    const draftForm = reactive({ ...base(), source: "dsl" as const, dsl_yaml: "", compact_bars: false });
    mountWithDefinitions({
      props: {
        modelValue: draftForm,
        strategies: [] as never,
        tasks: [{ task_id: "ftask_a", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(draftForm.compact_bars).toBe(false);
    draftForm.dsl_yaml = wideSignalDSL;
    await flushPromises();
    expect(draftForm.compact_bars).toBe(true);
    draftForm.compact_bars = false;
    await flushPromises();
    // 编辑中间态出现 YAML 语法错误
    draftForm.dsl_yaml = wideSignalDSL + "portfolio: {";
    await flushPromises();
    expect(draftForm.compact_bars).toBe(false);
    // 补全为合法 YAML 后仍尊重用户手动关闭
    draftForm.dsl_yaml = wideSignalDSL + "portfolio: { leverage: 1 }\n";
    await flushPromises();
    expect(draftForm.compact_bars).toBe(false);

    // 4. “按此配置重新发起”（preserve_compact_bars=true）连续触发均保留原回放 compact_bars=false
    const rerunForm = reactive({
      ...base(),
      source: "dsl" as const,
      dsl_yaml: wideSignalDSL,
      compact_bars: false,
      preserve_compact_bars: true
    });
    mountWithDefinitions({
      props: {
        modelValue: rerunForm,
        strategies: [{ strategy_id: "wide_1", name: "宽截面1", dsl_yaml: wideSignalDSL }] as never,
        tasks: [{ task_id: "ftask_a", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(rerunForm.compact_bars).toBe(false);
    expect(rerunForm.preserve_compact_bars).toBe(false);
    // 第二次重跑同样保留 false
    rerunForm.compact_bars = false;
    rerunForm.preserve_compact_bars = true;
    await flushPromises();
    expect(rerunForm.compact_bars).toBe(false);
    // 用户切换到已保存宽截面定义后，恢复自动勾选
    rerunForm.source = "definition";
    rerunForm.strategy_id = "wide_1";
    await flushPromises();
    expect(rerunForm.compact_bars).toBe(true);

    // 5. 实例回放：策略列表异步到达后按引用定义自动勾选紧凑落盘
    const instForm = reactive({
      ...base(),
      instance_id: "inst_wide",
      instance_strategy_id: "wide_1",
      strategy_id: "",
      compact_bars: false
    });
    const instWrapper = mountWithDefinitions({
      props: {
        modelValue: instForm,
        strategies: [] as never,
        tasks: [{ task_id: "ftask_a", frequency: "1h" }] as never,
        tasksLoading: false
      },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(instForm.compact_bars).toBe(false);
    registerFixtureDefinitions([{ strategy_id: "wide_1", dsl_yaml: wideSignalDSL }]);
    await instWrapper.setProps({
      strategies: [{ strategy_id: "wide_1", name: "宽截面1", dsl_yaml: wideSignalDSL }] as never
    });
    await flushPromises();
    expect(instForm.compact_bars).toBe(true);
  });
});

const reqMock = vi.hoisted(() => ({ error: "", reload: vi.fn() }));
// 要绑定的任务由后端按 DSL 推出：测试里按 DSL 与登记的定义模拟
vi.mock("@/views/strategy/use-task-requirement", async () => {
  const { ref } = await import("vue");
  const { useFixtureTaskRequirement } = await import("../../../../tests/strategy-requirement");
  return {
    useTaskRequirement: (source: Parameters<typeof useFixtureTaskRequirement>[0]) =>
      reqMock.error
        ? { requirement: ref(null), loading: ref(false), error: ref(reqMock.error), reload: reqMock.reload }
        : useFixtureTaskRequirement(source)
  };
});
