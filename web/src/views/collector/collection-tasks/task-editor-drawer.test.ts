import { flushPromises, shallowMount } from "@vue/test-utils";
import { defineComponent, h, ref } from "vue";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { CollectionTaskRecord, TaskEditorRequest } from "./collection-task-params";

const mocks = vi.hoisted(() => ({
  UpdateTask: vi.fn(),
  CreateTask: vi.fn(),
  previewKlineResampleSource: vi.fn(),
  messageError: vi.fn(),
  messageSuccess: vi.fn(),
  messageWarning: vi.fn(),
  loadDataTypeDetail: vi.fn(),
  loadSourceTasks: vi.fn()
}));

vi.mock("@/api/collector", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/collector")>()),
  UpdateTask: mocks.UpdateTask,
  CreateTask: mocks.CreateTask,
  previewKlineResampleSource: mocks.previewKlineResampleSource
}));
vi.mock("@/api/storage/metadata", () => ({
  getDataset: vi.fn()
}));
vi.mock("@/store/modules/user-info", async () => {
  const { defineStore } = await import("pinia");
  return {
    useUserInfoStore: defineStore("user-info-drawer-test", () => ({
      account: ref({ user: { userName: "admin" } })
    }))
  };
});
vi.mock("@arco-design/web-vue", () => ({
  Message: { error: mocks.messageError, success: mocks.messageSuccess, warning: mocks.messageWarning }
}));
vi.mock("./use-collection-catalog", () => ({
  useCollectionCatalog: () => ({
    selectedSpaceId: ref("crypto"),
    availableDataTypeConfigs: ref([]),
    tags: ref([]),
    loadingTags: ref(false),
    sourceTasks: ref([]),
    loadingSourceTasks: ref(false),
    loadDataTypeDetail: mocks.loadDataTypeDetail,
    loadSourceTasks: mocks.loadSourceTasks,
    dataTypeLabel: (value?: string) => value || "-",
    taskRouteSummary: () => "-"
  })
}));

import TaskEditorDrawer from "./task-editor-drawer.vue";

function makeResampleTask(outputFields: string[], targetFrequency = "1h"): CollectionTaskRecord {
  return {
    task_id: "resample_1h",
    task_name: "合约1小时合成",
    description: "",
    space_id: "crypto",
    data_type: "kline_resample",
    ingest: "",
    enabled: true,
    tag_ids: [],
    creator: "admin",
    created_at: "",
    updated_at: "",
    collect_params: {
      source_task_id: "kline_1m",
      source_dataset_id: "ds_1m",
      source_frequency: "1m",
      target_frequency: targetFrequency,
      ...(outputFields.length ? { output_fields: outputFields } : {})
    }
  };
}

const pickerStub = defineComponent({
  name: "OutputFieldPicker",
  props: ["visible", "selected"],
  emits: ["update:selected", "update:visible"],
  setup: () => () => h("div")
});

const inputStub = defineComponent({
  name: "AInput",
  props: ["modelValue", "placeholder"],
  emits: ["update:modelValue"],
  setup(props, { emit }) {
    return () =>
      h("input", {
        value: props.modelValue ?? "",
        placeholder: props.placeholder,
        onInput: (e: Event) => emit("update:modelValue", (e.target as HTMLInputElement).value)
      });
  }
});

const inputNumberStub = defineComponent({
  name: "AInputNumber",
  props: ["modelValue", "placeholder"],
  emits: ["update:modelValue"],
  setup(props, { emit }) {
    return () =>
      h("input", {
        type: "number",
        value: props.modelValue ?? "",
        placeholder: props.placeholder,
        onInput: (e: Event) => {
          const raw = (e.target as HTMLInputElement).value;
          emit("update:modelValue", raw === "" ? undefined : Number(raw));
        }
      });
  }
});

const formItemStub = defineComponent({
  name: "AFormItem",
  props: ["label", "help", "validateStatus"],
  setup(props, { slots }) {
    return () =>
      h("div", { class: "form-item-stub", "data-label": props.label, "data-status": props.validateStatus || "" }, [
        slots.default?.(),
        props.help ? h("div", { class: "form-item-help" }, props.help) : null
      ]);
  }
});

const descriptionsStub = defineComponent({
  name: "ADescriptions",
  setup(_, { slots }) {
    return () => h("div", { class: "descriptions-stub" }, slots.default?.());
  }
});

const descriptionsItemStub = defineComponent({
  name: "ADescriptionsItem",
  props: ["label"],
  setup(props, { slots }) {
    return () => h("div", { class: "descriptions-item-stub" }, [`${props.label}:`, slots.default?.()]);
  }
});

const alertStub = defineComponent({
  name: "AAlert",
  props: ["type"],
  setup(props, { slots }) {
    return () => h("div", { class: `alert-stub alert-${props.type || "info"}` }, slots.default?.());
  }
});

const drawerStub = defineComponent({
  name: "ADrawer",
  props: ["visible"],
  emits: ["update:visible"],
  setup(_, { slots }) {
    return () => h("div", [slots.default?.(), slots.footer?.()]);
  }
});

describe("TaskEditorDrawer 重采样输出字段校验", () => {
  beforeEach(() => {
    mocks.UpdateTask.mockReset().mockResolvedValue({});
    mocks.CreateTask.mockReset().mockResolvedValue({});
    mocks.previewKlineResampleSource.mockReset().mockResolvedValue({
      source_dataset_id: "ds_1m",
      source_frequency: "1m",
      source_series_tag: "",
      subject_count: 10,
      market_id: "binance",
      alignment: "utc"
    });
    mocks.loadDataTypeDetail.mockReset().mockResolvedValue({
      data_type: "kline_resample",
      type_name: "K线合成",
      frequency_options: [],
      base_output_fields: [
        { field_id: "open", name: "开盘价" },
        { field_id: "close", name: "收盘价" }
      ],
      extra_fields: []
    });
    mocks.loadSourceTasks.mockReset().mockResolvedValue(undefined);
    mocks.messageError.mockReset();
    mocks.messageSuccess.mockReset();
    mocks.messageWarning.mockReset();
  });

  async function mountEditor(request: TaskEditorRequest) {
    const wrapper = shallowMount(TaskEditorDrawer, {
      props: { visible: true, request },
      global: {
        stubs: {
          "a-drawer": drawerStub,
          "a-form": { template: "<form><slot /></form>" },
          "a-form-item": formItemStub,
          "a-row": { template: "<div><slot /></div>" },
          "a-col": { template: "<div><slot /></div>" },
          "a-input": inputStub,
          "a-input-number": inputNumberStub,
          "a-descriptions": descriptionsStub,
          "a-descriptions-item": descriptionsItemStub,
          "a-alert": alertStub,
          "a-space": { template: "<div><slot /></div>" },
          "a-button": {
            emits: ["click"],
            template: "<button @click=\"$emit('click')\"><slot /></button>"
          },
          OutputFieldPicker: pickerStub
        }
      }
    });
    await flushPromises();
    return wrapper;
  }

  async function clickSave(wrapper: ReturnType<typeof shallowMount>) {
    const saveBtn = wrapper.findAll("button").find(btn => btn.text().includes("保存任务"));
    expect(saveBtn).toBeDefined();
    await saveBtn!.trigger("click");
    await flushPromises();
  }

  it("编辑重采样任务时把已有非空输出字段全部清空会被表单校验拦截并给中文提示", async () => {
    const wrapper = await mountEditor({ mode: "edit", record: makeResampleTask(["open", "close"]) });

    wrapper.findComponent(pickerStub).vm.$emit("update:selected", []);
    await flushPromises();
    await clickSave(wrapper);

    expect(mocks.UpdateTask).not.toHaveBeenCalled();
    expect(mocks.messageError).toHaveBeenCalledWith("已有输出字段不能全部清空，请至少保留一个输出字段");
    wrapper.unmount();
  });

  it("编辑重采样任务时缩减（但保留至少一个）输出字段可以正常提交", async () => {
    const wrapper = await mountEditor({ mode: "edit", record: makeResampleTask(["open", "close"]) });

    wrapper.findComponent(pickerStub).vm.$emit("update:selected", ["close"]);
    await flushPromises();
    await clickSave(wrapper);

    expect(mocks.messageError).not.toHaveBeenCalled();
    expect(mocks.UpdateTask).toHaveBeenCalledTimes(1);
    expect(mocks.UpdateTask.mock.calls[0][0].task.collect_params.output_fields).toEqual(["close"]);
    wrapper.unmount();
  });

  it("原任务未设置输出字段时，保持为空仍可正常保存", async () => {
    const wrapper = await mountEditor({ mode: "edit", record: makeResampleTask([]) });

    await clickSave(wrapper);

    expect(mocks.messageError).not.toHaveBeenCalled();
    expect(mocks.UpdateTask).toHaveBeenCalledTimes(1);
    wrapper.unmount();
  });

  it("编辑普通 K 线任务时会原样保留 notice_groups，不被表单整体替换清空", async () => {
    const klineTask = {
      ...makeResampleTask(["close"]),
      data_type: "kline",
      tag_ids: ["cn_a_sh_sz"],
      collect_params: {
        frequency: "1d",
        output_fields: ["close"],
        notice_groups: [["处罚", "立案"], ["回购"]]
      }
    };
    const wrapper = await mountEditor({ mode: "edit", record: klineTask });

    await clickSave(wrapper);

    expect(mocks.messageError).not.toHaveBeenCalled();
    expect(mocks.UpdateTask).toHaveBeenCalledTimes(1);
    expect(mocks.UpdateTask.mock.calls[0][0].task.collect_params.notice_groups).toEqual([["处罚", "立案"], ["回购"]]);
    wrapper.unmount();
  });

  it("编辑带偏移且勾选了 funding_rate 的合成任务：在预览返回前不清掉 funding_rate，并正确回显基础频率与偏移", async () => {
    let resolvePreview!: (value: unknown) => void;
    mocks.previewKlineResampleSource.mockReturnValue(
      new Promise(resolve => {
        resolvePreview = resolve;
      })
    );
    // 即使 GetDataTypeConfigs 的基础字段列表尚未包含 funding_rate 且早于预览返回，也不能清掉已选的 funding_rate。
    mocks.loadDataTypeDetail.mockResolvedValue({
      data_type: "kline_resample",
      type_name: "K线合成",
      frequency_options: [],
      base_output_fields: [
        { field_id: "open", display_name: "开盘价", group: "行情价格" },
        { field_id: "close", display_name: "收盘价", group: "行情价格" }
      ],
      extra_fields: []
    });

    const wrapper = await mountEditor({
      mode: "edit",
      record: makeResampleTask(["open", "close", "funding_rate"], "1h@15m")
    });

    // 回显基础频率 1h 与偏移 15 分钟
    expect(wrapper.text()).toContain("1h");
    expect(wrapper.text()).toContain("15 分钟（1h（偏移 15 分））");
    // 预览尚未返回，OutputFieldPicker 里的 selected 仍保留 funding_rate
    expect(wrapper.findComponent(pickerStub).props("selected")).toEqual(["open", "close", "funding_rate"]);

    // 预览返回前直接保存：提交仍保留 funding_rate
    await clickSave(wrapper);
    expect(mocks.messageError).not.toHaveBeenCalled();
    expect(mocks.UpdateTask).toHaveBeenCalledTimes(1);
    expect(mocks.UpdateTask.mock.calls[0][0].task.collect_params.output_fields).toEqual(["open", "close", "funding_rate"]);

    // 预览返回后（源包含 funding_rate），funding_rate 依然保留
    resolvePreview({
      source_dataset_id: "ds_15m",
      source_frequency: "15m",
      source_series_tag: "venue:binance",
      subject_count: 20,
      market_id: "crypto",
      alignment: "epoch_utc",
      bars_per_day: 24,
      allowed_output_fields: [
        { field_id: "open", display_name: "开盘价", group: "行情价格" },
        { field_id: "close", display_name: "收盘价", group: "行情价格" },
        { field_id: "funding_rate", display_name: "资金费率", group: "衍生品" }
      ]
    });
    await flushPromises();
    expect(wrapper.findComponent(pickerStub).props("selected")).toEqual(["open", "close", "funding_rate"]);
    wrapper.unmount();
  });

  it("新建偏移合成任务：预览展示每天根数与最早可合成时间，提交拼成规范写法，非法偏移即时拦截", async () => {
    vi.useFakeTimers();
    try {
      const earliestMs = String(Date.parse("2026-08-30T00:15:00Z"));
      mocks.previewKlineResampleSource.mockResolvedValue({
        source_dataset_id: "ds_15m",
        source_frequency: "15m",
        source_series_tag: "venue:binance",
        subject_count: 50,
        market_id: "crypto",
        alignment: "epoch_utc",
        allowed_frequencies: ["30m", "1h", "4h", "1d"],
        allowed_output_fields: [
          { field_id: "open", display_name: "开盘价", group: "行情价格" },
          { field_id: "close", display_name: "收盘价", group: "行情价格" },
          { field_id: "funding_rate", display_name: "资金费率", group: "衍生品" }
        ],
        bars_per_day: 24,
        earliest_resample_at: earliestMs
      });

      const source15m: CollectionTaskRecord = {
        task_id: "kline_15m",
        task_name: "永续 15m",
        description: "",
        space_id: "crypto",
        data_type: "kline",
        ingest: "stream",
        enabled: true,
        tag_ids: ["swap"],
        creator: "admin",
        created_at: "",
        updated_at: "",
        collect_params: { frequency: "15m" }
      };

      const wrapper = await mountEditor({ mode: "resample", source: source15m });
      vi.advanceTimersByTime(350);
      await flushPromises();

      // 预览显示每天根数与最早可合成时间提示
      expect(wrapper.text()).toContain("24 根/天");
      expect(wrapper.text()).toContain("目标最早只能合成到 2026-08-30 00:15 UTC");

      const nameInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("币安现货"));
      const freqInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("45m"));
      const offsetInput = wrapper.find('input[type="number"]');
      expect(nameInput).toBeDefined();
      expect(freqInput).toBeDefined();
      expect(offsetInput.exists()).toBe(true);

      await nameInput!.setValue("永续小时偏移");
      await freqInput!.setValue("1h");
      // 先填不合法的偏移 60（不小于 1h）→ 即时提示且拦截提交
      await offsetInput.setValue("60");
      await flushPromises();
      expect(wrapper.text()).toContain("偏移 60 分必须小于目标周期 1h");
      await clickSave(wrapper);
      expect(mocks.CreateTask).not.toHaveBeenCalled();
      expect(mocks.messageError).toHaveBeenCalledWith(expect.stringContaining("必须小于目标周期 1h"));

      // 改成合法偏移 15 并勾选 funding_rate → 提交 target_frequency 为 1h@15m
      mocks.messageError.mockReset();
      await offsetInput.setValue("15");
      vi.advanceTimersByTime(350);
      await flushPromises();
      wrapper.findComponent(pickerStub).vm.$emit("update:selected", ["open", "close", "funding_rate"]);
      await flushPromises();

      await clickSave(wrapper);
      expect(mocks.messageError).not.toHaveBeenCalled();
      expect(mocks.CreateTask).toHaveBeenCalledTimes(1);
      expect(mocks.CreateTask.mock.calls[0][0].task.collect_params).toEqual({
        source_task_id: "kline_15m",
        target_frequency: "1h@15m",
        output_fields: ["open", "close", "funding_rate"]
      });

      wrapper.unmount();
    } finally {
      vi.useRealTimers();
    }
  });
});
