import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { computed, defineComponent, h, provide, ref } from "vue";
import type { Cashflow, LogicalAccount } from "@/api/trade";

const mocks = vi.hoisted(() => ({
  listCashflows: vi.fn(),
  updateCashflow: vi.fn(),
  createManualCashflow: vi.fn()
}));

vi.mock("@/api/trade", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/trade")>()),
  listCashflows: mocks.listCashflows,
  updateCashflow: mocks.updateCashflow,
  createManualCashflow: mocks.createManualCashflow
}));
vi.mock("@/hooks/useDisplayZone", () => ({ useDisplayZone: () => ref("UTC") }));

import CashflowsTab from "./cashflows-tab.vue";
import { detailContextKey, type DetailContext } from "./context";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

const sampleCashflow: Cashflow = {
  cashflow_id: "cf-1",
  space_id: "crypto",
  logical_account_id: "l-1",
  cashflow_source: "MANUAL",
  asset: "USDT",
  amount: "1000",
  value: "1000",
  valuation_source: "MANUAL_INPUT",
  occurred_at: String(Date.parse("2026-12-01T00:00:00Z")),
  status: "CONFIRMED",
  note: "旧备注"
};

let wrapper: VueWrapper | undefined;

function mountTab(withBump: boolean) {
  const dataVersion = ref(0);
  const bumpDataVersion = withBump
    ? vi.fn(() => {
        dataVersion.value += 1;
      })
    : undefined;
  const logical = ref({
    logical_account_id: "l-1",
    name: "组合一",
    settlement_asset: "USDT",
    members: []
  } as unknown as LogicalAccount);

  wrapper = mount(
    defineComponent({
      setup() {
        provide(detailContextKey, {
          logical: computed(() => logical.value),
          accounts: computed(() => new Map()),
          dataVersion,
          reload: vi.fn(async () => undefined),
          bumpDataVersion
        } as unknown as DetailContext);
        return () => h(CashflowsTab);
      }
    }),
    {
      global: {
        plugins: [ArcoVue],
        stubs: { ZonedDatePicker: { template: "<div />" } }
      },
      attachTo: document.body
    }
  );
  return { wrapper, dataVersion, bumpDataVersion };
}

beforeEach(() => {
  mocks.listCashflows.mockReset().mockResolvedValue({ cashflows: [sampleCashflow] });
  mocks.updateCashflow.mockReset().mockResolvedValue({});
  mocks.createManualCashflow.mockReset().mockResolvedValue({});
});

afterEach(() => {
  wrapper?.unmount();
  wrapper = undefined;
  document.body.innerHTML = "";
});

async function editNoteTo(nextNote: string) {
  const noteBtn = wrapper!.findAll("button").find(btn => btn.text().trim() === "备注");
  expect(noteBtn).toBeDefined();
  await noteBtn!.trigger("click");
  await flushPromises();

  const modals = [...document.querySelectorAll<HTMLElement>(".arco-modal")];
  const modal = modals.find(el => el.textContent?.includes("修改备注"));
  expect(modal).toBeDefined();
  const input = modal!.querySelector("input") as HTMLInputElement;
  input.value = nextNote;
  input.dispatchEvent(new Event("input", { bubbles: true }));
  await flushPromises();

  const okBtn = [...modal!.querySelectorAll<HTMLButtonElement>(".arco-modal-footer button")].find(btn =>
    btn.textContent?.includes("确定")
  );
  expect(okBtn).toBeDefined();
  okBtn!.click();
  await flushPromises();
  await flushPromises();
}

describe("CashflowsTab submitNote", () => {
  it("修改备注成功后调用 bumpDataVersion() 同步刷新列表与净值曲线标记", async () => {
    const { dataVersion, bumpDataVersion } = mountTab(true);
    await flushPromises();
    expect(mocks.listCashflows).toHaveBeenCalledTimes(1);

    await editNoteTo("新备注说明");

    expect(mocks.updateCashflow).toHaveBeenCalledWith({ cashflow_id: "cf-1", note: "新备注说明" });
    expect(bumpDataVersion).toHaveBeenCalledTimes(1);
    expect(dataVersion.value).toBe(1);
    // 由 dataVersion watcher 触发一次列表重拉，不重复请求
    expect(mocks.listCashflows).toHaveBeenCalledTimes(2);
  });

  it("未注入 bumpDataVersion 时回退直接调用 load() 刷新列表", async () => {
    mountTab(false);
    await flushPromises();
    expect(mocks.listCashflows).toHaveBeenCalledTimes(1);

    await editNoteTo("回退刷新");

    expect(mocks.updateCashflow).toHaveBeenCalledWith({ cashflow_id: "cf-1", note: "回退刷新" });
    expect(mocks.listCashflows).toHaveBeenCalledTimes(2);
  });
});
