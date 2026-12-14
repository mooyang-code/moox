import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { reactive } from "vue";
import { describe, expect, it, vi } from "vitest";

const ctx = vi.hoisted(() => ({
  route: null as unknown as { query: Record<string, string> },
  replace: vi.fn()
}));
const api = vi.hoisted(() => ({
  listKlineBackfills: vi.fn(async () => ({ items: [], page_result: { total: 0 } })),
  getCollectorStatus: vi.fn(async () => ({ datasets: [] }))
}));
vi.mock("vue-router", () => ({ useRoute: () => ctx.route, useRouter: () => ({ replace: ctx.replace }) }));
vi.mock("@/api/collector/runtime-status", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/collector/runtime-status")>()),
  listKlineBackfills: api.listKlineBackfills,
  getCollectorStatus: api.getCollectorStatus
}));
vi.mock("@/store/modules/space", async () => {
  const { defineStore } = await import("pinia");
  const { ref } = await import("vue");
  return {
    useSpaceStore: defineStore("space-test", () => ({ selectedSpaceId: ref("crypto"), selectedSpace: ref({ timezone: "UTC" }) }))
  };
});
import BackfillJobs from "./index.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

// 页签容器不用 keep-alive：切到别的页签就是卸载，切回来是重新挂载。
const mountPage = () => mount(BackfillJobs, { global: { plugins: [ArcoVue], stubs: { KlineRangeDialog: true } } });

describe("补采页的 URL 状态", () => {
  it("URL 带 segment、dataset 时按它筛选，URL 变了跟着变", async () => {
    ctx.route = reactive({ query: { tab: "backfills", segment: "manual", dataset: "ds_1m" } });
    ctx.replace.mockReset();
    const wrapper = mountPage();
    await flushPromises();
    expect(api.listKlineBackfills).toHaveBeenLastCalledWith("crypto", { dataset_id: "ds_1m", source: "manual" }, 1, 20);

    ctx.route.query = { tab: "backfills", segment: "auto" };
    await flushPromises();
    expect(api.listKlineBackfills).toHaveBeenLastCalledWith("crypto", { source: "auto" }, 1, 20);

    // 切走即卸载：切走期间 URL 换了筛选不跟随，切回来重新挂载时按 URL 读
    wrapper.unmount();
    api.listKlineBackfills.mockClear();
    ctx.route.query = { tab: "backfills", segment: "manual" };
    await flushPromises();
    expect(api.listKlineBackfills).not.toHaveBeenCalled();
    const again = mountPage();
    await flushPromises();
    expect(api.listKlineBackfills).toHaveBeenLastCalledWith("crypto", { source: "manual" }, 1, 20);
    again.unmount();
  });
});
