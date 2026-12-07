import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ref } from "vue";
import { AccountEnvironment, type GetPortfolioPerformanceRsp, type LogicalAccount, type PortfolioTag } from "@/api/trade/types";

const mocks = vi.hoisted(() => ({
  getPortfolioPerformance: vi.fn()
}));

vi.mock("@visactor/vchart", () => ({
  default: class FakeVChart {
    renderSync = vi.fn();
    release = vi.fn();
  }
}));
vi.mock("@/api/trade", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/trade")>()),
  getPortfolioPerformance: mocks.getPortfolioPerformance
}));
vi.mock("@/hooks/useDisplayZone", () => ({ useDisplayZone: () => ref("UTC") }));
vi.mock("@/store/modules/space", () => ({ useSpaceStore: () => ({ selectedSpaceId: "crypto" }) }));

import TagCompareTab from "./tag-compare-tab.vue";

const stubs = {
  "a-link": { template: "<a><slot /></a>" },
  "a-checkbox": { props: ["modelValue", "disabled"], template: '<input type="checkbox" :checked="modelValue" />' },
  "a-radio-group": { props: ["modelValue"], template: "<div><slot /></div>" },
  "a-radio": { props: ["value"], template: "<span><slot /></span>" },
  "a-switch": { props: ["modelValue"], template: '<input type="checkbox" />' },
  "a-alert": { template: "<div class='alert'><slot /></div>" },
  "a-spin": { template: "<div class='spin' />" },
  "a-empty": { props: ["description"], template: "<div class='empty'>{{ description }}</div>" },
  "a-tooltip": { template: "<span><slot /></span>" }
};

function perf(currentNav: string | undefined): GetPortfolioPerformanceRsp {
  return {
    ret_info: { code: 0, msg: "ok" },
    settlement_asset: "USDT",
    current_nav: currentNav
  };
}

describe("TagCompareTab", () => {
  beforeEach(() => {
    mocks.getPortfolioPerformance.mockReset();
  });

  it("protojson 返回空串 current_nav 时，左侧标签净值显示 — 且不套负盈亏样式；有效净值正常按盈亏着色", async () => {
    const tags: PortfolioTag[] = [
      {
        tag_id: "t_empty_nav",
        space_id: "crypto",
        name: "尚无净值标签",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l1"]
      },
      {
        tag_id: "t_up",
        space_id: "crypto",
        name: "盈利标签",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l1"]
      },
      {
        tag_id: "t_down",
        space_id: "crypto",
        name: "回撤标签",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l1"]
      }
    ];
    const logicals = [
      {
        logical_account_id: "l1",
        name: "组合一",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        current_nav: ""
      } as LogicalAccount
    ];

    mocks.getPortfolioPerformance.mockImplementation(async (req: { tag_id?: string }) => {
      if (req.tag_id === "t_empty_nav") return perf("");
      if (req.tag_id === "t_up") return perf("1.1234");
      if (req.tag_id === "t_down") return perf("0.9500");
      return perf("");
    });

    const wrapper = mount(TagCompareTab, {
      props: { env: "paper", tags, logicals },
      global: { stubs }
    });
    await flushPromises();

    const items = wrapper.findAll(".picker-item");
    expect(items).toHaveLength(4);

    // 默认选中前 3 个（三个标签）：尚无净值标签 current_nav === "" 应显示 — 且无 tx-neg / tx-pos
    const emptyNavCell = items[0].find(".tx-num");
    expect(emptyNavCell.text()).toBe("—");
    expect(emptyNavCell.classes()).not.toContain("tx-neg");
    expect(emptyNavCell.classes()).not.toContain("tx-pos");

    const upNavCell = items[1].find(".tx-num");
    expect(upNavCell.text()).toBe("1.123");
    expect(upNavCell.classes()).toContain("tx-pos");

    const downNavCell = items[2].find(".tx-num");
    expect(downNavCell.text()).toBe("0.950");
    expect(downNavCell.classes()).toContain("tx-neg");

    // 组合列表里 current_nav 为空串时同样显示 — 且无负盈亏样式
    const logicalNavCell = items[3].find(".tx-num");
    expect(logicalNavCell.text()).toBe("—");
    expect(logicalNavCell.classes()).not.toContain("tx-neg");

    wrapper.unmount();
  });
});
