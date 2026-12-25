import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

const { setInstanceEnabled, confirm } = vi.hoisted(() => ({ setInstanceEnabled: vi.fn(), confirm: vi.fn() }));
vi.mock("@/api/strategy", () => ({ setInstanceEnabled }));
vi.mock("@arco-design/web-vue", () => ({
  Message: { success: vi.fn(), error: vi.fn(), info: vi.fn(), loading: vi.fn(() => ({ close: vi.fn() })) },
  Modal: { confirm }
}));

import StrategyOperationPanel from "./strategy-operation-panel.vue";

const stubs = { "a-button": { template: "<button><slot /></button>" } };

describe("strategy instance controls", () => {
  beforeEach(() => {
    setInstanceEnabled.mockReset().mockResolvedValue({});
    confirm.mockReset();
  });

  it("shows an enable action for a disabled instance", () => {
    const wrapper = mount(StrategyOperationPanel, { props: { instanceId: "i-1", enabled: false }, global: { stubs } });
    expect(wrapper.text()).toContain("启用实例");
    expect(wrapper.text()).toContain("不执行清仓");
  });

  it("opens an explicit confirm dialog and sends nothing until confirmed", async () => {
    const wrapper = mount(StrategyOperationPanel, { props: { instanceId: "i-1", enabled: true }, global: { stubs } });
    await wrapper.find("button").trigger("click");
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(setInstanceEnabled).not.toHaveBeenCalled();
    confirm.mock.calls[0][0].onCancel();
    expect(wrapper.emitted("started")).toBeUndefined();
  });

  it("calls the enable endpoint after confirming and reports the lifecycle", async () => {
    const wrapper = mount(StrategyOperationPanel, { props: { instanceId: "i-1", enabled: false }, global: { stubs } });
    await wrapper.find("button").trigger("click");
    confirm.mock.calls[0][0].onOk();
    await flushPromises();
    expect(setInstanceEnabled).toHaveBeenCalledWith("i-1", true);
    expect(wrapper.emitted("started")).toHaveLength(1);
    expect(wrapper.emitted("changed")).toHaveLength(1);
    expect(wrapper.emitted("failed")).toBeUndefined();
  });

  it("emits failed when the request fails", async () => {
    setInstanceEnabled.mockRejectedValue(new Error("boom"));
    const wrapper = mount(StrategyOperationPanel, { props: { instanceId: "i-1", enabled: true }, global: { stubs } });
    await wrapper.find("button").trigger("click");
    confirm.mock.calls[0][0].onOk();
    await flushPromises();
    expect(wrapper.emitted("failed")).toHaveLength(1);
    expect(wrapper.emitted("changed")).toHaveLength(1);
  });

  it("does not open the dialog while the state is uncertain", async () => {
    const wrapper = mount(StrategyOperationPanel, {
      props: { instanceId: "i-1", enabled: true, uncertain: true },
      global: { stubs }
    });
    await wrapper.find("button").trigger("click");
    expect(confirm).not.toHaveBeenCalled();
  });

  it("绑了组合账户的实例启用时用写明账户和环境的确认框，停用仍走通用确认", async () => {
    const open = vi.fn();
    const withDialog = { ...stubs, InstanceEnableDialog: { template: "<div />", methods: { open } } };
    const props = { instanceId: "i-1", enabled: false, logicalAccountId: "la-1", factorTasks: { crypto: "t1" } };
    const wrapper = mount(StrategyOperationPanel, { props, global: { stubs: withDialog } });
    await wrapper.find("button").trigger("click");
    expect(open).toHaveBeenCalledWith(
      expect.objectContaining({ instance_id: "i-1", logical_account_id: "la-1", factor_tasks: { crypto: "t1" } }),
      expect.any(Object)
    );
    expect(confirm).not.toHaveBeenCalled();
    await wrapper.setProps({ enabled: true });
    await wrapper.find("button").trigger("click");
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("停用的实例另有“再次停用”入口，确认后发停用请求", async () => {
    const wrapper = mount(StrategyOperationPanel, { props: { instanceId: "i-1", enabled: false }, global: { stubs } });
    const buttons = wrapper.findAll("button");
    expect(buttons).toHaveLength(2);
    expect(buttons[1].text()).toContain("再次停用");
    await buttons[1].trigger("click");
    expect(confirm.mock.calls[0][0].title).toContain("再次停用");
    confirm.mock.calls[0][0].onOk();
    await flushPromises();
    expect(setInstanceEnabled).toHaveBeenCalledWith("i-1", false);
    await wrapper.setProps({ enabled: true });
    expect(wrapper.findAll("button")).toHaveLength(1);
  });
});
