import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { reactive } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const ctx = vi.hoisted(() => ({
  route: null as unknown as { path: string; query: Record<string, string> },
  replace: vi.fn()
}));
const api = vi.hoisted(() => ({
  GetTaskList: vi.fn(),
  GetTaskDetail: vi.fn(),
  GetDataTypeConfigs: vi.fn(async () => ({ configs: [] }))
}));
vi.mock("vue-router", () => ({ useRoute: () => ctx.route, useRouter: () => ({ replace: ctx.replace, push: ctx.replace }) }));
vi.mock("@/api/collector", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/collector")>()),
  GetTaskList: api.GetTaskList,
  GetTaskDetail: api.GetTaskDetail,
  GetDataTypeConfigs: api.GetDataTypeConfigs
}));
vi.mock("@/api/storage/metadata", () => ({
  getDataset: vi.fn(),
  listTags: vi.fn(async () => ({ tags: [], page_result: {} }))
}));
vi.mock("@/store/modules/space", async () => {
  const { defineStore } = await import("pinia");
  const { ref } = await import("vue");
  return {
    useSpaceStore: defineStore("space-test", () => ({ selectedSpaceId: ref("crypto"), selectedSpace: ref({ timezone: "UTC" }) }))
  };
});
vi.mock("@/store/modules/user-info", async () => {
  const { defineStore } = await import("pinia");
  const { ref } = await import("vue");
  return { useUserInfoStore: defineStore("user-info-test", () => ({ account: ref({ user: { username: "e2e" } }) })) };
});
import CollectionTasks from "./collection-tasks.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

const task = (id: string) => ({ task_id: id, task_name: id, space_id: "crypto", data_type: "kline", enabled: true });

let wrapper: VueWrapper;
beforeEach(() => {
  ctx.route = reactive({ path: "/collector/tasks", query: {} });
  ctx.replace.mockReset().mockImplementation(({ query }: { query: Record<string, string> }) => {
    ctx.route.query = Object.fromEntries(Object.entries(query).filter(([, value]) => value !== undefined)) as Record<
      string,
      string
    >;
  });
  api.GetTaskList.mockReset().mockResolvedValue({ tasks: [task("t1")], page_result: { total: 1 } });
  api.GetTaskDetail.mockReset().mockResolvedValue({ task: task("t9") });
});
afterEach(() => {
  wrapper?.unmount();
  document.body.innerHTML = "";
});

// 页签容器不用 keep-alive：切到别的页签就是卸载，切回来是重新挂载。
async function mountPage() {
  wrapper = mount(CollectionTasks, {
    global: {
      plugins: [ArcoVue],
      stubs: { ResampleJobsDrawer: true, ArchiveCoverageText: true, "icon-plus": true, "icon-search": true, "icon-more": true }
    },
    attachTo: document.body
  });
  await flushPromises();
  return wrapper;
}

describe("采集任务页的 URL 状态", () => {
  it("改 URL 里的筛选和页码，列表条件跟着变（浏览器前进后退）", async () => {
    await mountPage();
    api.GetTaskList.mockClear();
    ctx.route.query = { keyword: "btc", page: "2" };
    await flushPromises();
    expect(api.GetTaskList).toHaveBeenCalledWith(
      expect.objectContaining({ keyword: "btc", page: expect.objectContaining({ page: 2 }) })
    );
  });

  it("URL 带 detail 时打开详情；目标不在当前页时单独取；关掉抽屉后 URL 去掉 detail、写明 tab，别的参数保留", async () => {
    ctx.route.query = { detail: "t9", resultTask: "r1" };
    await mountPage();
    expect(api.GetTaskDetail).toHaveBeenCalledWith({ space_id: "crypto", task_id: "t9" });
    expect(document.querySelector(".arco-drawer")?.textContent).toContain("任务详情");
    // 只读抽屉没有“确定”页脚：只能从右上角关闭，关闭时一定去掉 URL 里的 detail
    expect(document.querySelector(".arco-drawer-footer")).toBeNull();
    (document.querySelector(".arco-drawer-close-btn") as HTMLElement).click();
    await flushPromises();
    // 没写 tab 直接打开的链接：关掉详情后写上 tab=tasks，之后切空间（只保留 tab）也停在采集任务
    expect(ctx.route.query).toEqual({ resultTask: "r1", tab: "tasks" });
  });

  it("清空筛选后地址里只剩 tab=tasks；不在采集任务页签时不写地址", async () => {
    ctx.route.query = { keyword: "btc" };
    await mountPage();
    const vm = wrapper.vm as unknown as { filters: { keyword: string }; search(): void };
    vm.filters.keyword = "";
    vm.search();
    expect(ctx.route.query).toEqual({ tab: "tasks" });

    // 已切到别的页签（迟到的回调）：不把人拉回采集任务
    ctx.replace.mockClear();
    ctx.route.query = { tab: "results" };
    await flushPromises();
    vm.search();
    expect(ctx.replace).not.toHaveBeenCalled();
  });

  it("在当前页的任务直接打开，不再单独取", async () => {
    ctx.route.query = { detail: "t1" };
    await mountPage();
    expect(api.GetTaskDetail).not.toHaveBeenCalled();
    expect(document.querySelector(".arco-drawer")?.textContent).toContain("任务详情");
  });

  it("切走即卸载，不再跟随 URL；切回来重新挂载时按 URL 读回筛选", async () => {
    ctx.route.query = { keyword: "btc" };
    await mountPage();
    wrapper.unmount();

    api.GetTaskList.mockClear();
    ctx.route.query = { keyword: "eth" };
    await flushPromises();
    expect(api.GetTaskList).not.toHaveBeenCalled();

    await mountPage();
    expect(api.GetTaskList).toHaveBeenCalledWith(expect.objectContaining({ keyword: "eth" }));
  });
});
