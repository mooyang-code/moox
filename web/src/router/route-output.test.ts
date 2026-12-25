import { beforeEach, describe, expect, it } from "vitest";
import pinia from "@/store/index";
import { useRoutesConfigStore } from "@/store/modules/route-config";
import { currentlyRoute } from "./route-output";

const store = () => useRoutesConfigStore(pinia);
const names = () => store().tabsList.map((item: { name: string }) => item.name);

beforeEach(() => {
  store().clearTabs();
  store().setCurrentRoute({} as never);
});

describe("标签栏与高亮", () => {
  it("直接打开详情页：标签栏有首页和所属菜单，高亮所属菜单", () => {
    currentlyRoute({ name: "strategy-detail", path: "/strategy/detail/a", params: { instanceId: "a" }, query: {}, meta: {} });
    expect(names()).toEqual(["home", "strategy-tasks"]);
    expect(store().currentRoute.name).toBe("strategy-tasks");
  });

  it("只带组合编号的通用地址不猜环境：标签栏不多出实盘账户", () => {
    currentlyRoute({ name: "strategy-tasks", path: "/strategy/tasks", params: {}, query: {}, meta: {} });
    currentlyRoute({ name: "trading-account-detail", path: "/trading/accounts/a", params: {}, query: {}, meta: {} });
    expect(names()).toEqual(["home", "strategy-tasks"]);
  });

  it("从别的页面点进详情：高亮换到所属菜单，已有标签的筛选条件保留", () => {
    currentlyRoute({ name: "strategy-tasks", path: "/strategy/tasks", params: {}, query: { page: "2" }, meta: {} });
    currentlyRoute({ name: "home", path: "/home", params: {}, query: {}, meta: { affix: true } });
    currentlyRoute({ name: "strategy-detail", path: "/strategy/detail/a", params: { instanceId: "a" }, query: {}, meta: {} });
    expect(store().currentRoute).toMatchObject({ name: "strategy-tasks", query: { page: "2" } });
    expect(names()).toEqual(["home", "strategy-tasks"]);
  });
});
