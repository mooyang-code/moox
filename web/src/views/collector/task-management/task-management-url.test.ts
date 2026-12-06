import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { reactive } from "vue";
import { describe, expect, it, vi } from "vitest";

const ctx = vi.hoisted(() => ({
  route: null as unknown as { query: Record<string, string> },
  replace: vi.fn()
}));
vi.mock("vue-router", () => ({ useRoute: () => ctx.route, useRouter: () => ({ replace: ctx.replace }) }));
// 页签内容和这里无关，换成空组件
const stub = vi.hoisted(() => (name: string) => ({ default: { name, render: () => name } }));
vi.mock("@/views/collector/collection-tasks/collection-tasks.vue", () => stub("tasks"));
vi.mock("@/views/collector/runtime-status/runtime-status.vue", () => stub("status"));
vi.mock("@/views/collector/backfill-jobs/index.vue", () => stub("backfills"));
vi.mock("@/views/collector/task-results/index.vue", () => stub("results"));
import TaskManagement from "./index.vue";

function setup(query: Record<string, string>) {
  ctx.route = reactive({ query });
  ctx.replace.mockReset().mockImplementation(({ query: next }: { query: Record<string, string> }) => {
    ctx.route.query = next;
    return Promise.resolve();
  });
  return mount(TaskManagement, { global: { plugins: [ArcoVue] } });
}

describe("采集运行的页签容器", () => {
  it("切页签只改 tab（采集任务也写上），别的页签的参数原样保留", async () => {
    const wrapper = setup({ keyword: "btc", page: "2", detail: "t1" });
    (wrapper.vm as unknown as { onTabChange(value: string): void }).onTabChange("results");
    expect(ctx.route.query).toEqual({ keyword: "btc", page: "2", detail: "t1", tab: "results" });
    (wrapper.vm as unknown as { onTabChange(value: string): void }).onTabChange("tasks");
    expect(ctx.route.query).toEqual({ keyword: "btc", page: "2", detail: "t1", tab: "tasks" });
  });

  it("切到采集任务后地址里只剩 tab，切空间（只保留 tab）或刷新后仍停在采集任务", async () => {
    const wrapper = setup({ tab: "results" });
    (wrapper.vm as unknown as { onTabChange(value: string): void }).onTabChange("tasks");
    expect(ctx.route.query).toEqual({ tab: "tasks" });
    wrapper.unmount();
    const reloaded = setup({ tab: "tasks" });
    await flushPromises();
    expect(reloaded.text()).toContain("tasks");
    expect(ctx.route.query).toEqual({ tab: "tasks" });
  });

  it("从菜单进来（地址没有参数）默认看采集结果，首次渲染就不挂载采集任务页签；带参数的链接按 tab 打开", async () => {
    const wrapper = setup({});
    // 地址还没写回时就已经是采集结果
    expect(wrapper.text()).toContain("results");
    expect(wrapper.text()).not.toContain("tasks");
    await flushPromises();
    expect(ctx.route.query).toEqual({ tab: "results" });
    setup({ tab: "tasks" });
    await flushPromises();
    expect(ctx.route.query).toEqual({ tab: "tasks" });
    setup({ tab: "results", resultTask: "r1" });
    await flushPromises();
    expect(ctx.route.query).toEqual({ tab: "results", resultTask: "r1" });
  });

  it("带参数但没写 tab（或 tab 不认识）的链接打开采集任务，并把 tab=tasks 写回地址", async () => {
    const wrapper = setup({ detail: "t1" });
    expect(wrapper.text()).toContain("tasks");
    await flushPromises();
    expect(ctx.route.query).toEqual({ detail: "t1", tab: "tasks" });
    setup({ keyword: "btc", tab: "bogus" });
    await flushPromises();
    expect(ctx.route.query).toEqual({ keyword: "btc", tab: "tasks" });
  });
});
