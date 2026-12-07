import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, inject, provide, ref, toRef, type Ref } from "vue";
import { describe, expect, it, vi } from "vitest";
import { AccountEnvironment, type LogicalAccount, type PortfolioTag } from "@/api/trade/types";

vi.mock("@arco-design/web-vue", () => ({
  Message: { success: vi.fn(), error: vi.fn(), warning: vi.fn() },
  Modal: { warning: vi.fn(() => ({ close: vi.fn() })) }
}));

import TagManageDialog from "./tag-manage-dialog.vue";

const RowProvider = defineComponent({
  props: { record: { type: Object, required: true } },
  setup(props, { slots }) {
    provide("record", toRef(props, "record"));
    return () => slots.default?.();
  }
});

const TableStub = defineComponent({
  props: { data: { type: Array, default: () => [] } },
  setup(props, { slots }) {
    return () =>
      h(
        "div",
        { class: "table" },
        (props.data as PortfolioTag[]).map(record =>
          h("div", { class: "tag-row", "data-tag-id": record.tag_id }, [h(RowProvider, { record }, () => slots.columns?.())])
        )
      );
  }
});

const ColumnStub = defineComponent({
  props: { title: { type: String, default: "" } },
  setup(props, { slots }) {
    const record = inject<Ref<unknown>>("record", ref());
    return () => h("div", { class: "col", "data-col": props.title }, slots.cell?.({ record: record.value }));
  }
});

const stubs = {
  "a-modal": { props: ["visible"], template: '<div v-if="visible"><slot /></div>' },
  "a-table": TableStub,
  "a-table-column": ColumnStub,
  "a-button": { template: "<button><slot /></button>" },
  "a-space": { template: "<div><slot /></div>" },
  "a-form": { template: "<form><slot /></form>" },
  "a-form-item": { template: "<div><slot /></div>" },
  "a-input": { template: "<input />" },
  "a-select": { template: "<select />" },
  "a-option": { template: "<option />" },
  "a-alert": { template: "<div><slot /></div>" },
  DigestSchedulePanel: { template: "<div />" }
};

function logical(id: string, totalEquity: string | undefined): LogicalAccount {
  return {
    logical_account_id: id,
    name: `组合-${id}`,
    environment: AccountEnvironment.PAPER,
    settlement_asset: "USDT",
    total_equity: totalEquity
  } as LogicalAccount;
}

describe("TagManageDialog", () => {
  it("含未同步权益（空串）成员的标签不按 0 累加，显示 — 且不附带单位；有效零权益与全部已同步成员正常合计", async () => {
    const logicals = [logical("l_ok1", "1000"), logical("l_ok2", "500.5"), logical("l_unsynced", ""), logical("l_zero", "0")];
    const tags: PortfolioTag[] = [
      {
        tag_id: "t_all_ok",
        space_id: "crypto",
        name: "全部已同步",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l_ok1", "l_ok2"]
      },
      {
        tag_id: "t_partial_empty",
        space_id: "crypto",
        name: "部分未同步",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l_ok1", "l_unsynced"]
      },
      {
        tag_id: "t_all_empty",
        space_id: "crypto",
        name: "全部未同步",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l_unsynced"]
      },
      {
        tag_id: "t_zero",
        space_id: "crypto",
        name: "真实零权益",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l_zero"]
      },
      {
        tag_id: "t_no_members",
        space_id: "crypto",
        name: "空标签",
        environment: AccountEnvironment.UNSPECIFIED,
        logical_account_ids: []
      }
    ];

    const wrapper = mount(TagManageDialog, {
      props: { visible: true, env: "paper", tags, logicals },
      global: { stubs }
    });
    await flushPromises();

    const equityCell = (tagId: string) => wrapper.get(`[data-tag-id="${tagId}"] [data-col="合计权益"]`);

    expect(equityCell("t_all_ok").find(".tx-num").text()).toBe("1,500.50");
    expect(equityCell("t_all_ok").find(".tx-unit").text()).toBe("USDT");

    // 任一成员 total_equity === "" 时为空，不把 "" 按 0 累加出 1,000.00，也不显示孤立单位
    expect(equityCell("t_partial_empty").find(".tx-num").text()).toBe("—");
    expect(equityCell("t_partial_empty").find(".tx-unit").exists()).toBe(false);

    expect(equityCell("t_all_empty").find(".tx-num").text()).toBe("—");
    expect(equityCell("t_all_empty").find(".tx-unit").exists()).toBe(false);

    // 真实的 "0" 权益应正常展示 0.00 USDT
    expect(equityCell("t_zero").find(".tx-num").text()).toBe("0.00");
    expect(equityCell("t_zero").find(".tx-unit").text()).toBe("USDT");

    expect(equityCell("t_no_members").find(".tx-num").text()).toBe("—");
    expect(equityCell("t_no_members").find(".tx-unit").exists()).toBe(false);

    wrapper.unmount();
  });
});
