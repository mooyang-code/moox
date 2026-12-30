import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h, reactive } from "vue";

const ctx = vi.hoisted(() => ({ store: null as any }));
vi.mock("vue-router", () => ({
  useRoute: () => ({ params: { instanceId: "i1" }, query: {} }),
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() })
}));
vi.mock("@/store/modules/space", () => ({ useSpaceStore: () => ({ selectedSpaceId: "crypto" }) }));
vi.mock("@/store/modules/strategy", () => ({ useStrategyStore: () => ctx.store }));
// 实例详情与定义目录在测试里共用同一个假对象
vi.mock("@/views/strategy/use-instance-detail", () => ({ useInstanceDetail: () => ctx.store }));
vi.mock("@/views/strategy/use-now-clock", () => ({ useNowClock: () => ({ value: Date.now() }) }));
// 子组件换成只暴露分页属性与事件的替身：这里只验证详情页对结果翻页失败的处理。
vi.mock("@/views/strategy/components/strategy-result-table.vue", () => ({
  default: defineComponent({
    props: ["page", "scope", "loading", "error"],
    emits: ["page", "retry"],
    setup(props, { emit }) {
      return () =>
        h("div", { class: "results" }, [
          h("span", { class: "state" }, `page=${props.page};scope=${props.scope};error=${props.error}`),
          h("button", { class: "next", onClick: () => emit("page", 2, "all") }),
          h("button", { class: "retry", onClick: () => emit("retry") })
        ]);
    }
  })
}));
import DetailPage from "./index.vue";
import { PENDING_SEED_LABEL } from "@/views/strategy/running/running-model";

const stubs = {
  "a-button": { props: ["disabled"], template: '<button :disabled="disabled"><slot /></button>' },
  "a-switch": true,
  "a-space": { template: "<div><slot /></div>" },
  "a-alert": { template: '<div class="alert"><slot /></div>' },
  "a-descriptions": { template: "<div><slot /></div>" },
  "a-descriptions-item": { template: "<div><slot /></div>" },
  "a-link": true,
  "a-tag": true,
  "a-popconfirm": true,
  "a-table": true,
  "a-table-column": true,
  "a-tooltip": { template: "<span><slot /></span>" },
  "a-empty": true,
  "icon-left": true,
  "icon-refresh": true,
  InstanceReviewDrawer: {
    props: ["visible"],
    template: '<div class="review-drawer-stub" :data-visible="String(visible)" />'
  }
};

describe("strategy detail page result paging", () => {
  beforeEach(() => {
    ctx.store = reactive({
      instance: {
        instance_id: "i1",
        space_id: "crypto",
        enabled: false,
        session_id: "s1",
        strategy_id: "s",
        logical_account_id: "",
        health: "ok",
        resolved_json: "{}"
      },
      strategy: null,
      strategyStatus: "loaded",
      targetSnapshot: null,
      results: [],
      totalResults: 0,
      detailLoading: false,
      detailError: "",
      resultsLoading: false,
      resultsError: "",
      loadedResultPage: 1,
      loadedResultAllHistory: false,
      loadInstanceDetail: vi.fn().mockResolvedValue(true),
      loadResultPage: vi.fn().mockResolvedValue(undefined),
      startPolling: vi.fn(),
      stopPolling: vi.fn(),
      clearDetail: vi.fn()
    });
  });

  it("moves to the requested page and scope when the read succeeds", async () => {
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    await wrapper.find(".next").trigger("click");
    await flushPromises();
    expect(ctx.store.loadResultPage).toHaveBeenCalledWith(2, 20, true);
    expect(wrapper.find(".state").text()).toBe("page=2;scope=all;error=");
  });

  it("returns the pager to the last loaded page and scope when the read fails", async () => {
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    ctx.store.loadResultPage.mockImplementationOnce(async () => {
      ctx.store.resultsError = "翻页失败";
      throw new Error("翻页失败");
    });
    await wrapper.find(".next").trigger("click");
    await flushPromises();
    expect(wrapper.find(".state").text()).toBe("page=1;scope=session;error=翻页失败");
  });

  it("retries the current page and scope", async () => {
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    await wrapper.find(".retry").trigger("click");
    await flushPromises();
    expect(ctx.store.loadResultPage).toHaveBeenLastCalledWith(1, 20, false);
  });

  it("策略池实例也可以回放（研究回放支持策略池）", async () => {
    ctx.store.strategy = { strategy_id: "s", name: "池", dsl_yaml: "strategy_pool:\n  members: []\n" };
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    const replay = wrapper.findAll("button").find(item => item.text() === "回放")!;
    expect(replay.attributes("disabled")).toBeUndefined();
    expect(wrapper.text()).not.toContain("暂不支持回放");
  });

  it("普通策略可以回放", async () => {
    ctx.store.strategy = { strategy_id: "s", name: "动量", dsl_yaml: "name: demo\n" };
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    const replay = wrapper.findAll("button").find(item => item.text() === "回放")!;
    expect(replay.attributes("disabled")).toBeUndefined();
  });

  it("WA3：后端给出待生效原因时，状态徽标显示“待生效”（前端不再自己推导）", async () => {
    ctx.store.instance.enabled = true;
    ctx.store.instance.pending_reason = "history_seeding";
    // a-tag 换成渲染插槽的替身，才能看到徽标文字。
    const wrapper = mount(DetailPage, { global: { stubs: { ...stubs, "a-tag": { template: "<span><slot /></span>" } } } });
    await flushPromises();
    expect(wrapper.text()).toContain(PENDING_SEED_LABEL);
  });

  it("does not treat a result read error as an instance detail failure", async () => {
    ctx.store.resultsError = "结果失败";
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    expect(wrapper.text()).not.toContain("详情加载失败");
  });

  it("仅计算或未确认下单的实例禁用「实例复核」按钮，已确认交易实例点击后打开复核抽屉", async () => {
    const wrapper = mount(DetailPage, { global: { stubs } });
    await flushPromises();
    const disabledBtn = wrapper.findAll("button").find(item => item.text() === "实例复核")!;
    expect(disabledBtn.attributes("disabled")).toBeDefined();

    ctx.store.instance.logical_account_id = "la-1";
    ctx.store.instance.confirmed_at = "1760000000000";
    ctx.store.instance.enabled = true;
    await flushPromises();

    const enabledBtn = wrapper.findAll("button").find(item => item.text() === "实例复核")!;
    expect(enabledBtn.attributes("disabled")).toBeUndefined();
    expect(wrapper.find(".review-drawer-stub").attributes("data-visible")).toBe("false");

    await enabledBtn.trigger("click");
    expect(wrapper.find(".review-drawer-stub").attributes("data-visible")).toBe("true");
  });
});
