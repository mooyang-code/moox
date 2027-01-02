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

function open(settlementAsset = "USDC") {
  return mount(TotalSettingsDialog, {
    props: { visible: true, environment: AccountEnvironment.PAPER, settlementAsset },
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

// 接口整份替换：保存时要带上结算币分桶与全部规则。
describe("全部组合设置", () => {
  it("金额按分桶结算币，加载与保存均携带 settlement_asset", async () => {
    const wrapper = open("USDC");
    await flushPromises();
    expect(mocks.getTotalRiskSettings).toHaveBeenCalledWith(AccountEnvironment.PAPER, "USDC");
    expect(wrapper.text()).toContain("USDC");
    await click(wrapper, "保存");
    expect(mocks.updateTotalRiskSettings).toHaveBeenCalledWith({
      environment: AccountEnvironment.PAPER,
      settlement_asset: "USDC",
      rules: [
        { rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" },
        { rule: "daily_loss_amount", enabled: false }
      ]
    });
    wrapper.unmount();
  });

  it("数值已经达到新上限时先提示，再点一次才保存", async () => {
    mocks.listTotalRiskStatus.mockResolvedValue({
      statuses: [
        {
          environment: AccountEnvironment.PAPER,
          settlement_asset: "CNY",
          rules: [{ setting: { rule: "daily_loss_ratio" }, current: "0.08" }]
        }
      ]
    });
    const wrapper = open("CNY");
    await flushPromises();
    await click(wrapper, "保存");
    expect(mocks.listTotalRiskStatus).toHaveBeenCalledWith({ environment: AccountEnvironment.PAPER, settlement_asset: "CNY" });
    expect(mocks.updateTotalRiskSettings).not.toHaveBeenCalled();
    expect(wrapper.text()).toContain("保存后下一轮检查就会触发");
    await click(wrapper, "仍然保存");
    expect(mocks.updateTotalRiskSettings).toHaveBeenCalledTimes(1);
    wrapper.unmount();
  });
});
