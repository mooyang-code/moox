import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { useRoutesConfigStore } from "@/store/modules/route-config";
import { useSpaceStore } from "@/store/modules/space";

const routerMock = vi.hoisted(() => ({ push: vi.fn() }));
vi.mock("vue-router", () => ({
  useRouter: () => routerMock,
  isNavigationFailure: (result: unknown) => result instanceof Error
}));

import Tabs from "./index.vue";

const stubs = {
  "a-tabs": {
    emits: ["delete", "tab-click"],
    template: '<div class="tabs-stub"><slot /><button class="trigger-delete-home" @click="$emit(\'delete\', \'home\')" /></div>'
  },
  "a-tab-pane": { props: ["title", "closable"], template: '<span class="tab-pane">{{ title }}</span>' },
  "a-space": { template: "<div><slot /></div>" },
  "a-tooltip": { template: "<div><slot /></div>" },
  "a-dropdown": { template: '<div><slot /><div class="menu"><slot name="content" /></div></div>' },
  "a-doption": { template: '<button class="menu-item"><slot /></button>' },
  "icon-refresh": true,
  "icon-apps": true,
  "icon-close": true,
  "icon-left": true,
  "icon-right": true,
  "icon-close-circle": true,
  "icon-folder-delete": true
};

const homeTab = { path: "/home", name: "home", meta: { title: "首页", affix: true }, query: {}, params: {} };
const tasksTab = {
  path: "/strategy/tasks",
  name: "strategy-tasks",
  meta: { title: "策略运行", affix: false },
  query: {},
  params: {}
};
const blockedTab = {
  path: "/trading/blocked",
  name: "trading-blocked",
  meta: { title: "下架名单", affix: false },
  query: {},
  params: {}
};

const clickMenu = async (wrapper: ReturnType<typeof mount>, text: string) => {
  const target = wrapper.findAll(".menu-item").find(item => item.text().trim() === text);
  if (!target) throw new Error(`未找到菜单项: ${text}`);
  await target.trigger("click");
  await flushPromises();
};

describe("标签栏 Tabs", () => {
  beforeEach(() => {
    setActivePinia(createPinia());
    routerMock.push.mockReset();
  });

  it("在隐藏路由（currentRoute 为空对象且无 meta）上点“关闭全部”不抛空指针，有剩余标签页时跳转最后一个", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [homeTab, tasksTab];
    store.currentRoute = {};

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭全部");

    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home"]);
    expect(routerMock.push).toHaveBeenCalledWith({ path: "/home", query: {} });
    wrapper.unmount();
  });

  it("直接进入隐藏路由且标签栏为空时点“关闭全部”和“关闭当前”均安全无报错", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [];
    store.currentRoute = {};

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭全部");
    await clickMenu(wrapper, "关闭当前");
    await clickMenu(wrapper, "关闭左侧");
    await clickMenu(wrapper, "关闭右侧");

    expect(store.tabsList).toEqual([]);
    expect(routerMock.push).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it("当前处于隐藏路由但标签栏已有其它页时，“关闭当前”与“关闭右侧”不误关或误跳", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [homeTab, tasksTab, blockedTab];
    store.currentRoute = {};

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭当前");
    await clickMenu(wrapper, "关闭右侧");
    await clickMenu(wrapper, "关闭左侧");

    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home", "strategy-tasks", "trading-blocked"]);
    expect(routerMock.push).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it("在固定页（首页）上点“关闭全部”时清除可关闭标签页且不重复跳转", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [homeTab, tasksTab, blockedTab];
    store.currentRoute = homeTab;

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭全部");

    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home"]);
    expect(routerMock.push).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it("在固定页（首页）上点“关闭当前”或触发删除首页时，不移除首页也不误跳转到其它标签页", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [homeTab, tasksTab, blockedTab];
    store.currentRoute = homeTab;

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭当前");
    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home", "strategy-tasks", "trading-blocked"]);
    expect(routerMock.push).not.toHaveBeenCalled();

    // 即使通过标签页 @delete 事件直接删固定页也不移除、不跳转
    await wrapper.find(".trigger-delete-home").trigger("click");
    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home", "strategy-tasks", "trading-blocked"]);
    expect(routerMock.push).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it("在非固定页上点“关闭当前”会移除当前标签并跳转到剩余最后一个标签", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [homeTab, tasksTab, blockedTab];
    store.currentRoute = blockedTab;

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭当前");

    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home", "strategy-tasks"]);
    expect(routerMock.push).toHaveBeenCalledWith({ path: "/strategy/tasks", query: {} });
    wrapper.unmount();
  });

  it("页面有没保存的改动、用户选择留下时，标签保留", async () => {
    const store = useRoutesConfigStore();
    store.tabsList = [homeTab, tasksTab, blockedTab];
    store.currentRoute = blockedTab;
    routerMock.push.mockResolvedValue(new Error("取消离开"));

    const wrapper = mount(Tabs, { global: { stubs } });
    await clickMenu(wrapper, "关闭当前");
    await clickMenu(wrapper, "关闭全部");

    expect(store.tabsList.map((item: { name: string }) => item.name)).toEqual(["home", "strategy-tasks", "trading-blocked"]);
    wrapper.unmount();
  });

  it("切空间时清理 tabsList 中所有 scope === 'space' 标签页的非 tab 查询参数，保留全局页参数与首次初始化参数", async () => {
    const store = useRoutesConfigStore();
    const spaceStore = useSpaceStore();
    spaceStore.spaces = [
      { space_id: "crypto", name: "Crypto", status: "active" },
      { space_id: "stockcn", name: "A股", status: "active" }
    ];
    const collectorTab = {
      path: "/collector/tasks",
      name: "collector-tasks",
      meta: { title: "采集运行", affix: false, scope: "space" },
      query: { tab: "results", resultTask: "task_crypto_1", detail: "task_crypto_1" },
      params: {}
    };
    const subjectsTab = {
      path: "/data/subjects",
      name: "data-subjects",
      meta: { title: "标的与标签", affix: false, scope: "space" },
      query: { tag: "binance_spot" },
      params: {}
    };
    const hostTab = {
      path: "/ops/hosts",
      name: "ops-hosts",
      meta: { title: "主机工作台", affix: false, scope: "global" },
      query: { tab: "monitor", host_id: "host-1" },
      params: {}
    };
    store.tabsList = [homeTab, collectorTab, subjectsTab, hostTab];
    store.currentRoute = homeTab;

    const wrapper = mount(Tabs, { global: { stubs } });

    // 首次初始化空间（"" → "crypto"）保留深链接参数
    spaceStore.setSelectedSpace("crypto");
    expect(store.tabsList[1].query).toEqual({ tab: "results", resultTask: "task_crypto_1", detail: "task_crypto_1" });
    expect(store.tabsList[2].query).toEqual({ tag: "binance_spot" });
    expect(store.tabsList[3].query).toEqual({ tab: "monitor", host_id: "host-1" });

    // 真正切换空间（"crypto" → "stockcn"）：仅清理 scope === "space" 标签页的非 tab 参数
    spaceStore.setSelectedSpace("stockcn");
    expect(store.tabsList[1].query).toEqual({ tab: "results" });
    expect(store.tabsList[2].query).toEqual({});
    expect(store.tabsList[3].query).toEqual({ tab: "monitor", host_id: "host-1" });
    wrapper.unmount();
  });
});
