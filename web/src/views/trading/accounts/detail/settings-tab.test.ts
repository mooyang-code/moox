import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { computed, defineComponent, h, provide, ref } from "vue";
import type { LogicalAccount } from "@/api/trade";
import type { FundSettings } from "@/api/trade/settings";
import type { Environment } from "@/components/trade-confirm/environment";

const mocks = vi.hoisted(() => ({
  listLogicalAccounts: vi.fn(),
  listPortfolioTags: vi.fn(),
  listDigestSchedules: vi.fn(),
  upsertDigestSchedule: vi.fn(),
  triggerDigestNow: vi.fn(),
  deleteDigestSchedule: vi.fn(),
  setPortfolioTagMembers: vi.fn(),
  updateFund: vi.fn(),
  updateOrder: vi.fn()
}));
vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  listLogicalAccounts: mocks.listLogicalAccounts,
  listPortfolioTags: mocks.listPortfolioTags,
  listDigestSchedules: mocks.listDigestSchedules,
  upsertDigestSchedule: mocks.upsertDigestSchedule,
  triggerDigestNow: mocks.triggerDigestNow,
  deleteDigestSchedule: mocks.deleteDigestSchedule,
  setPortfolioTagMembers: mocks.setPortfolioTagMembers
}));
vi.mock("@/api/trade/settings", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade/settings")>("@/api/trade/settings")),
  updateLogicalAccountFundSettings: mocks.updateFund,
  updateLogicalAccountOrderSettings: mocks.updateOrder
}));
import { detailContextKey, type DetailContext } from "./context";
import ConfirmDialog from "@/components/trade-confirm/confirm-dialog.vue";
import FundSettingsForm from "../../settings/fund-settings-form.vue";
import SettingsTab from "./settings-tab.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

let wrapper: VueWrapper;
const reload = vi.fn(async () => undefined);
const saved: FundSettings = { reserve_ratio: "0", bnb_discount: false, bnb_reserve_amount: "0", dust_convert_enabled: false };

function mountTab(
  env: Environment,
  stored: Partial<FundSettings> = {},
  accountMode?: string,
  opts: { exchange?: string; markets?: string[]; marginMonitorApplicable?: boolean } = {}
) {
  // 带 accountMode 时组合里有一个实盘成员，交易所与市场可按需覆盖
  const members = accountMode ? [{ trading_account_id: "t-1", enabled: true, priority: 1 }] : [];
  const account = {
    trading_account_id: "t-1",
    name: opts.exchange === "okx" ? "OKX 账户" : "币安账户",
    exchange: opts.exchange ?? "binance",
    markets: opts.markets ?? ["spot", "swap"],
    execution_mode: 2,
    status: "ENABLED",
    account_mode: accountMode,
    live: { environment: 2 }
  };
  const logical = ref({
    logical_account_id: "l-1",
    name: "组合",
    control_mode: 2,
    execution_mode: env === "paper" ? 1 : 2,
    settlement_asset: "USDT",
    members,
    fund_settings: { ...saved, ...stored },
    margin_monitor_applicable: opts.marginMonitorApplicable
  } as unknown as LogicalAccount);
  wrapper = mount(
    defineComponent({
      setup() {
        provide(detailContextKey, {
          logical: computed(() => logical.value),
          accounts: computed(() => new Map(accountMode ? [["t-1", account]] : [])),
          allAccounts: ref([]),
          env: computed(() => env),
          strategy: ref(null),
          snapshot: ref({ swapPositions: [], spotHoldings: [] }),
          membersEditable: computed(() => true),
          reload
        } as unknown as DetailContext);
        return () => h(SettingsTab);
      }
    }),
    { global: { plugins: [ArcoVue] } }
  );
}

async function saveFund(settings: Partial<FundSettings>) {
  wrapper.findComponent(FundSettingsForm).vm.$emit("save", { ...saved, ...settings });
  await flushPromises();
}

// 只在弹出的确认框里找，不会误中页面上同名的表单项
const dialogTitle = () =>
  [...document.querySelectorAll(".arco-modal")].some(item => item.textContent?.includes("关闭保证金率监控"));
function dialogButton(text: string) {
  return [...document.querySelectorAll<HTMLButtonElement>(".arco-modal button")].find(item => item.textContent?.trim() === text);
}
const marginDialog = () => wrapper.findAllComponents(ConfirmDialog).find(item => item.props("title") === "关闭保证金率监控");

beforeEach(() => {
  mocks.listLogicalAccounts.mockReset().mockResolvedValue({ logical_accounts: [] });
  mocks.listPortfolioTags.mockReset().mockResolvedValue({ tags: [] });
  mocks.listDigestSchedules.mockReset().mockResolvedValue({ schedules: [] });
  mocks.upsertDigestSchedule.mockReset().mockResolvedValue({ schedule: { schedule_id: "sch-1" } });
  mocks.triggerDigestNow.mockReset().mockResolvedValue({ ret_info: { code: 0, msg: "ok" }, attempted: 1, succeeded: 1 });
  mocks.deleteDigestSchedule.mockReset().mockResolvedValue({});
  mocks.setPortfolioTagMembers.mockReset().mockResolvedValue({});
  mocks.updateFund.mockReset().mockResolvedValue({});
  mocks.updateOrder.mockReset().mockResolvedValue({});
  reload.mockClear();
});
afterEach(() => {
  wrapper?.unmount();
  document.body.innerHTML = "";
});

describe("设置页保存资金设置", () => {
  it("把保证金率监控从开着改成关闭：先弹确认，取消不保存", async () => {
    mountTab("testnet", { margin_monitor_disabled: false });
    await saveFund({ margin_monitor_disabled: true });
    expect(dialogTitle()).toBe(true);
    expect(mocks.updateFund).not.toHaveBeenCalled();
    const cancel = dialogButton("取消");
    expect(cancel).toBeTruthy();
    cancel?.click();
    await flushPromises();
    expect(marginDialog()?.props("visible")).toBe(false);
    expect(mocks.updateFund).not.toHaveBeenCalled();
  });

  it("确认后只保存一次，带上整份设置", async () => {
    mountTab("testnet", { margin_monitor_disabled: false });
    await saveFund({ margin_monitor_disabled: true, reserve_ratio: "0.1" });
    dialogButton("关闭并保存")?.click();
    await flushPromises();
    expect(mocks.updateFund).toHaveBeenCalledTimes(1);
    expect(mocks.updateFund).toHaveBeenCalledWith(
      "l-1",
      expect.objectContaining({ margin_monitor_disabled: true, reserve_ratio: "0.1" })
    );
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("生产环境要先输入组合名称才能确认，输入后保存一次", async () => {
    mountTab("prod", { margin_monitor_disabled: false });
    await saveFund({ margin_monitor_disabled: true });
    expect(dialogTitle()).toBe(true);
    const ok = dialogButton("关闭并保存");
    expect(ok?.disabled).toBe(true);
    ok?.click();
    await flushPromises();
    expect(mocks.updateFund).not.toHaveBeenCalled();
    const input = document.querySelector<HTMLInputElement>(".arco-modal input");
    expect(input).toBeTruthy();
    input!.value = "组合";
    input!.dispatchEvent(new Event("input"));
    await flushPromises();
    expect(dialogButton("关闭并保存")?.disabled).toBe(false);
    dialogButton("关闭并保存")?.click();
    await flushPromises();
    expect(mocks.updateFund).toHaveBeenCalledTimes(1);
    expect(marginDialog()?.props("visible")).toBe(false);
  });

  it("不涉及关闭监控（保持开着、本来就是关的）时直接保存，不弹确认", async () => {
    mountTab("testnet", { margin_monitor_disabled: false });
    await saveFund({ margin_monitor_disabled: false, reserve_ratio: "0.2" });
    expect(dialogTitle()).toBe(false);
    expect(mocks.updateFund).toHaveBeenCalledTimes(1);
    wrapper.unmount();
    document.body.innerHTML = "";
    mocks.updateFund.mockClear();
    mountTab("testnet", { margin_monitor_disabled: true });
    await saveFund({ margin_monitor_disabled: true });
    expect(dialogTitle()).toBe(false);
    expect(mocks.updateFund).toHaveBeenCalledTimes(1);
  });

  it("模拟盘不监控保证金率，不弹确认", async () => {
    mountTab("paper", { margin_monitor_disabled: false });
    await saveFund({ margin_monitor_disabled: true });
    expect(dialogTitle()).toBe(false);
    expect(mocks.updateFund).toHaveBeenCalledTimes(1);
  });
});

describe("设置页的 BNB 补买说明", () => {
  it("普通账户组合按账户类型区分：统一账户减 10，普通账户只补现货钱包", async () => {
    mountTab("prod", {}, "BINANCE_STANDARD");
    await flushPromises();
    expect(wrapper.text()).toContain("统一账户：BNB 市值低于这个金额减 10");
    expect(wrapper.text()).toContain("普通账户：只补现货钱包，现货钱包 BNB 市值低于这个金额的一半减 5");
  });

  it("统一账户组合只显示统一账户的规则", async () => {
    mountTab("prod", {}, "BINANCE_PORTFOLIO_MARGIN");
    await flushPromises();
    expect(wrapper.text()).toContain("BNB 保留金额");
    expect(wrapper.text()).toContain("BNB 市值低于这个金额减 10");
    expect(wrapper.text()).not.toContain("普通账户：只补现货钱包");
  });
});

describe("设置页资产日报读取失败与并发互斥防护", () => {
  it("日报计划读取失败时展示错误提示并禁用保存，避免覆盖已有脱敏设置", async () => {
    mocks.listDigestSchedules.mockRejectedValueOnce(new Error("服务暂不可用"));
    mountTab("paper");
    await flushPromises();
    const digestSection = wrapper.find("#settings-digest");
    expect(digestSection.text()).toContain("日报计划读取失败");
    const createBtn = digestSection
      .findAll("button")
      .find(btn => btn.text().includes("创建计划") || btn.text().includes("保存计划"));
    expect(createBtn?.attributes("disabled")).toBeDefined();
  });

  it("立即试发执行期间，保存计划与删除计划按钮同时禁用防并发卡死", async () => {
    mocks.listDigestSchedules.mockResolvedValue({
      schedules: [
        {
          schedule_id: "sch-1",
          space_id: "crypto",
          scope_type: "LOGICAL_ACCOUNT",
          scope_id: "l-1",
          enabled: true,
          timezone: "Asia/Shanghai",
          send_time: "08:00",
          redact_amount: false
        }
      ]
    });
    let resolveTrigger!: (val: unknown) => void;
    mocks.triggerDigestNow.mockImplementationOnce(
      () =>
        new Promise(resolve => {
          resolveTrigger = resolve;
        })
    );
    mountTab("paper");
    await flushPromises();
    const digestSection = wrapper.find("#settings-digest");
    const findBtn = (label: string) => digestSection.findAll("button").find(btn => btn.text().includes(label));

    await findBtn("立即试发")!.trigger("click");
    await flushPromises();
    expect(mocks.triggerDigestNow).toHaveBeenCalledWith("sch-1");
    expect(findBtn("保存计划")?.attributes("disabled")).toBeDefined();
    expect(findBtn("删除计划")?.attributes("disabled")).toBeDefined();

    resolveTrigger({ ret_info: { code: 0, msg: "ok" }, title: "日报", markdown_body: "ok", attempted: 1, succeeded: 1 });
    await flushPromises();
    expect(findBtn("保存计划")?.attributes("disabled")).toBeUndefined();
    expect(findBtn("删除计划")?.attributes("disabled")).toBeUndefined();
  });
});

describe("设置页的保证金率监控按 Trade 给出的适用范围显示", () => {
  it("纯 OKX 组合在范围内时显示保证金率监控设置，同时隐藏仅币安生效的 BNB 与稳定币区块", async () => {
    mountTab("prod", {}, "OKX_UNIFIED", { exchange: "okx", markets: ["spot", "swap"], marginMonitorApplicable: true });
    await flushPromises();
    expect(wrapper.text()).toContain("保证金率监控");
    expect(wrapper.text()).toContain("统一账户触发阈值（uniMMR）");
    expect(wrapper.text()).toContain("OKX 账户的维持保证金率（mgnRatio）");
    expect(wrapper.text()).not.toContain("BNB 保留金额");
    expect(wrapper.text()).not.toContain("稳定币保证金（币安统一账户）");
  });

  it("不在范围内（或 Trade 没给出）时不显示保证金率监控表单，前端不再按成员自己推算", async () => {
    // 成员看起来满足条件（生产实盘、开通永续），但以 Trade 的结论为准
    mountTab("prod", {}, "OKX_UNIFIED", { exchange: "okx", markets: ["spot", "swap"], marginMonitorApplicable: false });
    await flushPromises();
    expect(wrapper.text()).not.toContain("统一账户触发阈值（uniMMR）");
    expect(wrapper.text()).toContain("这个组合不在保证金率监控的范围内");
  });
});
