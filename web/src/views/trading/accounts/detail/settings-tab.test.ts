import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { computed, defineComponent, h, provide, ref } from "vue";
import type { LogicalAccount } from "@/api/trade";
import type { FundSettings } from "@/api/trade/settings";
import type { Environment } from "@/components/trade-confirm/environment";

const mocks = vi.hoisted(() => ({
  listAllLogicalAccounts: vi.fn(),
  listPortfolioTags: vi.fn(),
  listDigestSchedules: vi.fn(),
  upsertDigestSchedule: vi.fn(),
  triggerDigestNow: vi.fn(),
  deleteDigestSchedule: vi.fn(),
  setPortfolioTagMembers: vi.fn(),
  updateFund: vi.fn(),
  updateOrder: vi.fn()
}));
vi.mock("vue-router", () => ({
  useRouter: () => ({ push: vi.fn() }),
  onBeforeRouteLeave: vi.fn(),
  onBeforeRouteUpdate: vi.fn()
}));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  listAllLogicalAccounts: mocks.listAllLogicalAccounts,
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
  opts: { exchange?: string; markets?: string[] } = {}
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
    fund_settings: { ...saved, ...stored }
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

beforeEach(() => {
  mocks.listAllLogicalAccounts.mockReset().mockResolvedValue([]);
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
  it("直接保存并重读组合", async () => {
    mountTab("testnet");
    await saveFund({ reserve_ratio: "0.2" });
    expect(mocks.updateFund).toHaveBeenCalledTimes(1);
    expect(mocks.updateFund).toHaveBeenCalledWith("l-1", expect.objectContaining({ reserve_ratio: "0.2" }));
    expect(reload).toHaveBeenCalledTimes(1);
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

describe("设置页按交易所显示资金设置", () => {
  it("纯 OKX 组合不显示仅币安生效的 BNB 与稳定币区块", async () => {
    mountTab("prod", {}, "OKX_UNIFIED", { exchange: "okx", markets: ["spot", "swap"] });
    await flushPromises();
    expect(wrapper.text()).toContain("资金预留比例");
    expect(wrapper.text()).not.toContain("BNB 保留金额");
    expect(wrapper.text()).not.toContain("稳定币保证金（币安统一账户）");
  });
});
