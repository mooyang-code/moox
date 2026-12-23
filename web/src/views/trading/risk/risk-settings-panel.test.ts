import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  getRiskSettings: vi.fn(),
  listRiskStatus: vi.fn(),
  updateRiskSettings: vi.fn()
}));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  getRiskSettings: mocks.getRiskSettings,
  listRiskStatus: mocks.listRiskStatus,
  updateRiskSettings: mocks.updateRiskSettings
}));
import RiskSettingsPanel from "./risk-settings-panel.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

const margin = { enabled: true, action: "PAUSE_REDUCE", reduce_ratio: "0.1" };
const effective = [
  { rule: "daily_loss_ratio" },
  { rule: "daily_loss_amount" },
  { rule: "drawdown" },
  { rule: "margin_ratio", limit: "0.5", ...margin },
  { rule: "unified_mmr", limit: "1.5", ...margin }
];

beforeEach(() => {
  mocks.getRiskSettings.mockReset().mockResolvedValue({
    settings: {
      effective,
      default_limits: { max_gross_weight: "3", hourly_cap_spot: { "*": "100" } },
      override_limits: { max_leverage: "2" },
      overrides: [{ rule: "drawdown", enabled: true, limit: "0.2", action: "PAUSE" }]
    }
  });
  mocks.listRiskStatus.mockReset().mockResolvedValue({ statuses: [] });
  mocks.updateRiskSettings.mockReset().mockResolvedValue({});
});

async function save(props: Record<string, unknown> = {}) {
  const wrapper = mount(RiskSettingsPanel, { props, global: { plugins: [ArcoVue] } });
  await flushPromises();
  await wrapper
    .findAll("button")
    .find(button => button.text() === "保存")!
    .trigger("click");
  await flushPromises();
  return wrapper;
}

// 接口对规则和下单前上限都是整份替换：保存时漏带上限会把命令行里设过的上限清掉。
describe("风控设置面板保存", () => {
  it("空间默认：按生效值写回全部保证金规则，并带上原有的下单前上限", async () => {
    await save();
    expect(mocks.updateRiskSettings).toHaveBeenCalledWith({
      rules: [
        { rule: "daily_loss_ratio", enabled: false },
        { rule: "daily_loss_amount", enabled: false },
        { rule: "drawdown", enabled: false },
        { rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" },
        { rule: "unified_mmr", enabled: true, limit: "1.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" }
      ],
      limits: { max_gross_weight: "3", hourly_cap_spot: { "*": "100" } }
    });
  });

  it("股票空间：不显示保证金规则和账户杠杆，保存时原样带上", async () => {
    mocks.getRiskSettings.mockResolvedValue({ settings: { effective, default_limits: { max_leverage: "2" } } });
    const wrapper = await save({ stockOnly: true });
    expect(wrapper.text()).not.toContain("保证金");
    expect(wrapper.text()).not.toContain("账户杠杆");
    expect(mocks.updateRiskSettings).toHaveBeenCalledWith({
      rules: expect.arrayContaining([
        { rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" },
        { rule: "unified_mmr", enabled: true, limit: "1.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" }
      ]),
      limits: { max_leverage: "2" }
    });
  });

  it("组合单独设置：勾选“不用默认”的规则写进组合，关闭状态表示对这个组合关掉", async () => {
    const wrapper = mount(RiskSettingsPanel, { props: { logicalAccountId: "la1" }, global: { plugins: [ArcoVue] } });
    await flushPromises();
    await wrapper.find('[aria-label="当日亏损比例不用默认"] input').setValue(true);
    await wrapper
      .findAll("button")
      .find(button => button.text() === "保存")!
      .trigger("click");
    await flushPromises();
    expect(mocks.updateRiskSettings).toHaveBeenCalledWith(
      expect.objectContaining({
        rules: [
          { rule: "daily_loss_ratio", enabled: false },
          { rule: "drawdown", enabled: true, limit: "0.2", action: "PAUSE" }
        ]
      })
    );
  });

  it("组合单独设置：勾选时带出空间默认的值，直接保存不会关掉保证金保护", async () => {
    const wrapper = mount(RiskSettingsPanel, { props: { logicalAccountId: "la1" }, global: { plugins: [ArcoVue] } });
    await flushPromises();
    await wrapper.find('[aria-label="保证金率不用默认"] input').setValue(true);
    await wrapper
      .findAll("button")
      .find(button => button.text() === "保存")!
      .trigger("click");
    await flushPromises();
    expect(mocks.updateRiskSettings).toHaveBeenCalledWith(
      expect.objectContaining({
        rules: [
          { rule: "drawdown", enabled: true, limit: "0.2", action: "PAUSE" },
          { rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" }
        ]
      })
    );
  });

  it("组合单独设置：只带组合写了的规则和上限", async () => {
    await save({ logicalAccountId: "la1" });
    expect(mocks.getRiskSettings).toHaveBeenCalledWith("la1");
    expect(mocks.updateRiskSettings).toHaveBeenCalledWith({
      logical_account_id: "la1",
      rules: [{ rule: "drawdown", enabled: true, limit: "0.2", action: "PAUSE" }],
      limits: { max_leverage: "2" }
    });
  });
});
