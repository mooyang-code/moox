import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { describe, expect, it, vi } from "vitest";
import FundSettingsForm from "./fund-settings-form.vue";
import OrderSettingsForm from "./order-settings-form.vue";
import type { FundSettings, OrderSettings } from "@/api/trade/settings";

// Trade 返回的有效设置（已补齐默认值）
const servedOrder = (): OrderSettings => ({
  rebalance_threshold_mode: "TARGET_RATIO",
  rebalance_threshold_ratio: "0.05",
  min_notional_spot: "10",
  min_notional_swap: "5",
  max_child_notional: "100000",
  randomize_split: false,
  batch_interval_seconds: 0,
  order_mode: "PSEUDO_MARKET",
  slippage_step: "0.015",
  slippage_max: "0.06",
  max_attempts: 4,
  resting_ratio: "0",
  resting_ttl_seconds: 0
});

const servedFund = (): FundSettings => ({
  reserve_ratio: "0",
  bnb_discount: false,
  bnb_reserve_amount: "0",
  dust_convert_enabled: false,
  dust_convert_interval_days: 15,
  margin_ratio_threshold: "0.5",
  unified_mmr_threshold: "1.5",
  margin_reduce_ratio: "0.1",
  margin_monitor_disabled: false
});

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

function inputOf(wrapper: ReturnType<typeof mount>, label: string): HTMLInputElement {
  const item = wrapper.findAll(".arco-form-item").find(node => node.find(".arco-form-item-label").text() === label);
  expect(item, label).toBeTruthy();
  return item!.find("input").element as HTMLInputElement;
}

// 详情页每 5 秒整体换一次组合对象：内容没变的新对象不能把正在改的输入还原；内容真的变了（保存后重读）才重置。
describe("设置表单被轮询刷新时", () => {
  it("下单设置：内容相同的新对象不冲掉未保存的修改，内容变了才重置", async () => {
    const wrapper = mount(OrderSettingsForm, { props: { settings: servedOrder() }, global: { plugins: [ArcoVue] } });
    const input = inputOf(wrapper, "现货最小下单额");
    const original = input.value;
    await wrapper
      .findAll(".arco-form-item")
      .find(node => node.text().includes("现货最小下单额"))!
      .find("input")
      .setValue("20");
    expect(input.value).toBe("20");

    await wrapper.setProps({ settings: { ...servedOrder() } });
    expect(input.value, "内容相同的新对象").toBe("20");

    await wrapper.setProps({ settings: { ...servedOrder(), min_notional_spot: "33" } });
    expect(input.value, "已保存的内容变了").toBe("33");
    expect(original).not.toBe("33");
  });

  it("资金设置：同样不冲掉未保存的修改", async () => {
    const wrapper = mount(FundSettingsForm, { props: { settings: servedFund() }, global: { plugins: [ArcoVue] } });
    const input = inputOf(wrapper, "资金预留比例");
    await wrapper
      .findAll(".arco-form-item")
      .find(node => node.text().includes("资金预留比例"))!
      .find("input")
      .setValue("0.25");
    await wrapper.setProps({ settings: { ...servedFund() } });
    expect(input.value).toBe("0.25");
    await wrapper.setProps({ settings: { ...servedFund(), reserve_ratio: "0.4" } });
    expect(input.value).toBe("0.4");
  });
});

// 嵌在设置页里由统一保存条提交：已保存的设置读不出来时表单里是默认值，不能拿它覆盖原设置
describe("设置读不出来时统一保存条不能提交", () => {
  it("下单设置：带 error 时不算有改动，submit 不发出 save", async () => {
    const wrapper = mount(OrderSettingsForm, {
      props: { settings: undefined, error: "解析失败", embedded: true },
      global: { plugins: [ArcoVue] }
    });
    const vm = wrapper.vm as unknown as { submit(): boolean };
    await wrapper.find("input").setValue("0.2");
    expect(vm.submit()).toBe(false);
    expect(wrapper.emitted("save")).toBeUndefined();
    expect(wrapper.emitted("dirty")?.at(-1)).toEqual([false]);
  });

  it("资金设置：带 error 时 submit 不发出 save；没有 error 时正常提交", async () => {
    const broken = mount(FundSettingsForm, {
      props: { settings: undefined, error: "解析失败", embedded: true, paper: true },
      global: { plugins: [ArcoVue] }
    });
    expect((broken.vm as unknown as { submit(): boolean }).submit()).toBe(false);
    expect(broken.emitted("save")).toBeUndefined();

    const ok = mount(FundSettingsForm, {
      props: { settings: servedFund(), embedded: true, paper: true },
      global: { plugins: [ArcoVue] }
    });
    expect((ok.vm as unknown as { submit(): boolean }).submit()).toBe(true);
    expect(ok.emitted("save")).toHaveLength(1);
  });
});

// 设置读不出来时唯一的出路：确认后提交空设置，由 Trade 补默认值
describe("设置读不出来时按默认值重置", () => {
  async function confirmReset(wrapper: ReturnType<typeof mount>) {
    const button = wrapper.findAll("button").find(node => node.text() === "按默认值重置");
    expect(button).toBeTruthy();
    await button!.trigger("click");
    await flushPromises();
    const ok = Array.from(document.body.querySelectorAll<HTMLButtonElement>(".arco-popconfirm .arco-btn-primary")).at(-1);
    expect(ok).toBeTruthy();
    ok!.click();
    await flushPromises();
  }

  it("下单设置：确认后发出空设置", async () => {
    const wrapper = mount(OrderSettingsForm, {
      props: { settings: undefined, error: "解析失败" },
      global: { plugins: [ArcoVue] },
      attachTo: document.body
    });
    await confirmReset(wrapper);
    expect(wrapper.emitted("save")).toEqual([[{}]]);
    wrapper.unmount();
  });

  it("资金设置：确认后发出空设置", async () => {
    const wrapper = mount(FundSettingsForm, {
      props: { settings: undefined, error: "解析失败" },
      global: { plugins: [ArcoVue] },
      attachTo: document.body
    });
    await confirmReset(wrapper);
    expect(wrapper.emitted("save")).toEqual([[{}]]);
    wrapper.unmount();
  });
});
