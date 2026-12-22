import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  getTotalRiskSettings: vi.fn(),
  listTotalRiskStatus: vi.fn(),
  updateTotalRiskSettings: vi.fn()
}));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  getTotalRiskSettings: mocks.getTotalRiskSettings,
  listTotalRiskStatus: mocks.listTotalRiskStatus,
  updateTotalRiskSettings: mocks.updateTotalRiskSettings
}));
import TotalSettingsDialog from "./total-settings-dialog.vue";
import { AccountEnvironment } from "@/api/trade";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

beforeEach(() => {
  mocks.getTotalRiskSettings.mockReset().mockResolvedValue({
    settings: {
      rules: [{ rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" }, { rule: "daily_loss_amount" }]
    }
  });
  mocks.listTotalRiskStatus.mockReset().mockResolvedValue({ statuses: [] });
  mocks.updateTotalRiskSettings.mockReset().mockResolvedValue({});
});

function open() {
  return mount(TotalSettingsDialog, {
    props: { visible: true, environment: AccountEnvironment.PAPER, currency: "CNY" },
    global: { plugins: [ArcoVue], stubs: { teleport: true } },
    attachTo: document.body
  });
}

async function click(wrapper: ReturnType<typeof open>, text: string) {
  await wrapper
    .findAll("button")
    .find(button => button.text() === text)!
    .trigger("click");
  await flushPromises();
}

// 接口整份替换：保存时要带上全部规则。
describe("全部组合设置", () => {
  it("金额按空间计价币，保存时带上两条规则", async () => {
    const wrapper = open();
    await flushPromises();
    expect(wrapper.text()).toContain("CNY");
    await click(wrapper, "保存");
    expect(mocks.updateTotalRiskSettings).toHaveBeenCalledWith({
      environment: AccountEnvironment.PAPER,
      rules: [
        { rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" },
        { rule: "daily_loss_amount", enabled: false }
      ]
    });
    wrapper.unmount();
  });

  it("读数已经达到新上限时先提示，再点一次才保存", async () => {
    mocks.listTotalRiskStatus.mockResolvedValue({
      statuses: [
        {
          environment: AccountEnvironment.PAPER,
          currency: "CNY",
          rules: [{ setting: { rule: "daily_loss_ratio" }, current: "0.08" }]
        }
      ]
    });
    const wrapper = open();
    await flushPromises();
    await click(wrapper, "保存");
    expect(mocks.updateTotalRiskSettings).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain("保存后下一轮检查就会触发");
    await click(wrapper, "仍然保存");
    expect(mocks.updateTotalRiskSettings).toHaveBeenCalledTimes(1);
    wrapper.unmount();
  });
});
