import { flushPromises, mount } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h } from "vue";
import { createMemoryHistory, createRouter } from "vue-router";
import type { FactorDef, FactorUsage } from "@/api/factor/types";

const mocks = vi.hoisted(() => ({
  getFactor: vi.fn(),
  validateFactorSpec: vi.fn(),
  listDatasets: vi.fn(),
  storeTasks: undefined as { value: unknown[] } | undefined
}));

vi.mock("@/api/factor", () => ({
  getFactor: mocks.getFactor,
  createFactor: vi.fn(),
  updateFactor: vi.fn(),
  previewFactor: vi.fn(),
  validateFactorSpec: mocks.validateFactorSpec,
  listFactorCategories: vi.fn().mockResolvedValue([]),
  listFactorFunctions: vi.fn().mockResolvedValue({ functions: [], expr_version: "" })
}));
vi.mock("@/api/storage/metadata", () => ({
  listDatasets: mocks.listDatasets,
  listDatasetColumns: vi.fn().mockResolvedValue({ columns: [], page_result: { has_more: false } })
}));
// 计算任务随空间重载由 useFactorScope 负责，这里直接换 storeTasks 模拟换成新空间的任务
vi.mock("@/views/factor/shared/use-factor-scope", async () => {
  const { ref: vueRef, reactive: vueReactive } = await import("vue");
  mocks.storeTasks = vueRef<unknown[]>([]);
  const store = vueReactive({
    get tasks() {
      return mocks.storeTasks!.value;
    },
    currentTaskId: "",
    reload: vi.fn(),
    taskLabel: (task: { name?: string; frequency?: string; task_id: string }) =>
      task.name ? `${task.name} · ${task.frequency || ""}` : task.task_id
  });
  return { useFactorScope: () => ({ store }) };
});
vi.mock("@/components/code-editor/async", () => ({
  AsyncCodeEditor: defineComponent({
    name: "AsyncCodeEditor",
    props: ["modelValue", "readOnly"],
    emits: ["update:modelValue"],
    setup(props, { emit }) {
      return () =>
        h("textarea", {
          class: "code-editor-stub",
          value: props.modelValue,
          onInput: (e: Event) => emit("update:modelValue", (e.target as HTMLTextAreaElement).value)
        });
    }
  })
}));
vi.mock("@arco-design/web-vue", () => ({ Message: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }));

import { useSpaceStore } from "@/store/modules/space";
import FactorEditor from "./index.vue";

const passthrough = { template: "<div><slot /></div>" };
const stubs = {
  "a-button": {
    props: ["disabled"],
    emits: ["click"],
    template: "<button :disabled='disabled' @click=\"$emit('click')\"><slot /></button>"
  },
  "a-alert": { props: ["type"], template: '<div class="alert" :data-type="type"><slot /></div>' },
  "a-input": {
    props: ["modelValue"],
    emits: ["update:modelValue"],
    template: "<input :value='modelValue' @input=\"$emit('update:modelValue', $event.target.value)\" />"
  },
  "a-tooltip": passthrough,
  "a-space": passthrough,
  "a-spin": passthrough,
  "a-form": passthrough,
  "a-form-item": passthrough,
  "a-select": passthrough,
  "a-option": passthrough,
  "a-descriptions": passthrough,
  "a-descriptions-item": passthrough,
  "a-checkbox": passthrough,
  "a-collapse": passthrough,
  "a-collapse-item": passthrough,
  "a-tag": passthrough,
  "a-input-tag": true,
  "a-input-number": true,
  "a-input-search": true,
  "a-table": true,
  "a-table-column": true,
  "a-modal": true,
  "icon-left": true,
  AddFactorModal: true
};

const task = (taskId: string, spaceId: string, name: string, frequency: string) => ({
  factor_task: { task_id: taskId, space_id: spaceId, name, frequency },
  members: []
});

const definition = (): FactorDef => ({
  factor_id: "Ma",
  name: "均线",
  spec: "outputs:\n  ma: ts_mean(close, 5)\n",
  spec_hash: "",
  factor_type: "timeseries",
  input_columns: ["close"],
  outputs: ["ma"],
  lookback_periods: 5,
  allow_partial_universe: false,
  created_at: "",
  updated_at: ""
});

async function mountEditor(usages: FactorUsage[]) {
  mocks.getFactor.mockResolvedValue({ factor: definition(), usages });
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: "/factor/definitions", component: { template: "<div />" } },
      { path: "/factor/definitions/:factorId/edit", component: FactorEditor },
      { path: "/factor/tasks", component: { template: "<div />" } }
    ]
  });
  await router.push("/factor/definitions/Ma/edit");
  const wrapper = mount(FactorEditor, { global: { plugins: [router], stubs } });
  await flushPromises();
  return wrapper;
}

const text = (node: { text(): string }) => node.text().replace(/\s+/g, " ");

describe("factor editor space switch", () => {
  beforeEach(() => {
    setActivePinia(createPinia());
    const spaceStore = useSpaceStore();
    spaceStore.spaces = [
      { space_id: "crypto", name: "加密货币" },
      { space_id: "stockcn", name: "A股" }
    ] as typeof spaceStore.spaces;
    spaceStore.selectedSpaceId = "crypto";
    mocks.storeTasks!.value = [task("ftask_a", "crypto", "合约一分钟", "1m"), task("ftask_c", "crypto", "现货五分钟", "5m")];
    mocks.getFactor.mockReset();
    mocks.validateFactorSpec.mockReset().mockResolvedValue({ valid: true, factor_type: "timeseries" });
    mocks.listDatasets.mockReset().mockResolvedValue({ datasets: [], page_result: { has_more: false } });
  });

  it("切换空间后本空间与其他空间的引用芯片、只读提示跟着刷新，不重读定义", async () => {
    const wrapper = await mountEditor([
      { task_id: "ftask_a", space_id: "crypto", member_key: "ma", status: "enabled" },
      { task_id: "ftask_c", space_id: "crypto", member_key: "ma__5", status: "enabled" },
      { task_id: "ftask_b", space_id: "stockcn", member_key: "ma", status: "enabled" }
    ]);
    const hint = () => text(wrapper.get(".alert[data-type='warning']"));
    const localChips = () => wrapper.findAll("button.usage-chip").map(text);
    const otherChips = () => wrapper.findAll(".usage-chip--other").map(text);
    expect(hint()).toContain("该因子在当前空间有 2 个启用中的成员");
    expect(hint()).toContain("空间「A股」有 1 个启用中的成员在用这个因子");
    expect(localChips()).toEqual(["合约一分钟 · 1m", "现货五分钟 · 5m"]);
    expect(otherChips()).toEqual(["A股 · ftask_b"]);

    mocks.storeTasks!.value = [task("ftask_b", "stockcn", "A股五分钟", "5m")];
    useSpaceStore().setSelectedSpace("stockcn");
    await flushPromises();
    expect(mocks.getFactor).toHaveBeenCalledTimes(1);
    expect(hint()).toContain("该因子在当前空间有 1 个启用中的成员");
    expect(hint()).toContain("空间「加密货币」有 2 个启用中的成员在用这个因子");
    expect(localChips()).toEqual(["A股五分钟 · 5m"]);
    expect(otherChips()).toEqual(["加密货币 · ftask_a", "加密货币 · ftask_c"]);
    wrapper.unmount();
  });

  it("切换空间不重置未保存的表单内容", async () => {
    const wrapper = await mountEditor([{ task_id: "ftask_a", space_id: "crypto", member_key: "ma", status: "disabled" }]);
    expect(wrapper.find(".alert[data-type='warning']").exists()).toBe(false);
    const name = () => wrapper.get("input[placeholder='Bias 偏离']").element as HTMLInputElement;
    const spec = () => wrapper.get("textarea.code-editor-stub").element as HTMLTextAreaElement;
    await wrapper.get("input[placeholder='Bias 偏离']").setValue("均线（改）");
    await wrapper.get("textarea.code-editor-stub").setValue("outputs:\n  ma: ts_mean(close, 10)\n");

    mocks.storeTasks!.value = [task("ftask_b", "stockcn", "A股五分钟", "5m")];
    useSpaceStore().setSelectedSpace("stockcn");
    await flushPromises();
    expect(name().value).toBe("均线（改）");
    expect(spec().value).toBe("outputs:\n  ma: ts_mean(close, 10)\n");
    expect(mocks.getFactor).toHaveBeenCalledTimes(1);
    wrapper.unmount();
  });
});
