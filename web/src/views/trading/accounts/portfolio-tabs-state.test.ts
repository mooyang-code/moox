import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { LogicalAccount, PortfolioTag } from "@/api/trade";
import { AccountEnvironment } from "@/api/trade";
import { useSpaceStore } from "@/store/modules/space";

const mocks = vi.hoisted(() => ({
  getPortfolioPerformance: vi.fn(),
  queryCrossAccountExposure: vi.fn(),
  queryPositionPnlLeaders: vi.fn()
}));

vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  getPortfolioPerformance: mocks.getPortfolioPerformance,
  queryCrossAccountExposure: mocks.queryCrossAccountExposure,
  queryPositionPnlLeaders: mocks.queryPositionPnlLeaders
}));

vi.mock("@visactor/vchart", () => ({
  default: class FakeVChart {
    renderSync = vi.fn();
    release = vi.fn();
  }
}));

import ExposureTab from "./exposure-tab.vue";
import TagCompareTab from "./tag-compare-tab.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

const paperLogical: LogicalAccount = {
  logical_account_id: "la-1",
  space_id: "crypto",
  name: "组合一",
  environment: AccountEnvironment.PAPER,
  execution_mode: 1,
  control_mode: 1,
  markets: ["swap"],
  settlement_asset: "USDT",
  ready: true
};

const sampleTag: PortfolioTag = {
  tag_id: "tag-1",
  space_id: "crypto",
  name: "趋势组",
  color: "#165dff",
  logical_account_ids: ["la-1"],
  environment: AccountEnvironment.PAPER,
  settlement_asset: "USDT"
};

describe("标签对比与净敞口页签并发状态机", () => {
  beforeEach(() => {
    setActivePinia(createPinia());
    const spaceStore = useSpaceStore();
    spaceStore.selectedSpaceId = "crypto";
    mocks.getPortfolioPerformance.mockReset();
    mocks.queryCrossAccountExposure.mockReset();
    mocks.queryPositionPnlLeaders.mockReset();
  });

  it("标签对比在请求飞行途中清空对比对象后，立即复位 loading 而不永久卡死", async () => {
    let resolveInFlight!: (val: unknown) => void;
    mocks.getPortfolioPerformance.mockImplementationOnce(
      () =>
        new Promise(resolve => {
          resolveInFlight = resolve;
        })
    );

    const wrapper = mount(TagCompareTab, {
      props: { env: "paper", logicals: [paperLogical], tags: [sampleTag], loading: false },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    expect(mocks.getPortfolioPerformance).toHaveBeenCalled();

    // 模拟在请求尚未返回时清空对比多选框
    const vm = wrapper.vm as unknown as {
      selectedKeys: string[];
      comparing: boolean;
      loadComparison: () => Promise<void>;
    };
    expect(vm.comparing).toBe(true);
    vm.selectedKeys = [];
    await vm.loadComparison();
    expect(vm.comparing).toBe(false);

    // 迟到的旧响应返回后仍不得卡死或覆盖结果
    resolveInFlight({ ret_info: { code: 0, msg: "ok" }, curve: [] });
    await flushPromises();
    expect(vm.comparing).toBe(false);
    wrapper.unmount();
  });

  it("净敞口页签在请求飞行途中切到空标签范围时，立即复位敞口与盈亏榜 loading", async () => {
    let resolveExp!: (val: unknown) => void;
    let resolveLeaders!: (val: unknown) => void;
    mocks.queryCrossAccountExposure.mockImplementationOnce(
      () =>
        new Promise(resolve => {
          resolveExp = resolve;
        })
    );
    mocks.queryPositionPnlLeaders.mockImplementationOnce(
      () =>
        new Promise(resolve => {
          resolveLeaders = resolve;
        })
    );

    const wrapper = mount(ExposureTab, {
      props: { env: "paper", logicals: [paperLogical], tags: [], initialized: true },
      global: { plugins: [ArcoVue] }
    });
    await flushPromises();
    const vm = wrapper.vm as unknown as {
      scopeMode: "env" | "tag";
      loadingExposure: boolean;
      loadingLeaders: boolean;
      loadAll: () => void;
    };
    expect(vm.loadingExposure).toBe(true);
    expect(vm.loadingLeaders).toBe(true);

    // 当前环境无标签，切到按标签查看会进入空 scope 早返回分支
    vm.scopeMode = "tag";
    vm.loadAll();
    await flushPromises();
    expect(vm.loadingExposure).toBe(false);
    expect(vm.loadingLeaders).toBe(false);

    resolveExp({ ret_info: { code: 0, msg: "ok" }, items: [] });
    resolveLeaders({ ret_info: { code: 0, msg: "ok" }, gainers: [], losers: [] });
    await flushPromises();
    expect(vm.loadingExposure).toBe(false);
    expect(vm.loadingLeaders).toBe(false);
    wrapper.unmount();
  });
});
