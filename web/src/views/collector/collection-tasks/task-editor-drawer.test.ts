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
  loadSourceTasks: vi.fn(),
  availableDataTypeConfigs: null as unknown as ReturnType<typeof ref<Array<{ data_type: string; type_name: string }>>>,
  tags: null as unknown as ReturnType<typeof ref<Array<{ tag_id: string; tag_name: string; attributes: Record<string, string> }>>>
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
vi.mock("./use-collection-catalog", () => {
  const configs = ref<Array<{ data_type: string; type_name: string }>>([]);
  const tagList = ref<Array<{ tag_id: string; tag_name: string; attributes: Record<string, string> }>>([]);
  mocks.availableDataTypeConfigs = configs;
  mocks.tags = tagList;
  return {
    useCollectionCatalog: () => ({
      selectedSpaceId: ref("crypto"),
      availableDataTypeConfigs: configs,
      tags: tagList,
      loadingTags: ref(false),
      sourceTasks: ref([]),
      loadingSourceTasks: ref(false),
      loadDataTypeDetail: mocks.loadDataTypeDetail,
      loadSourceTasks: mocks.loadSourceTasks,
      dataTypeLabel: (value?: string) => value || "-",
      taskRouteSummary: () => "-"
    })
  };
});

import { formatBar } from "@/utils/frequency";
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

const selectStub = defineComponent({
  name: "ASelect",
  props: ["modelValue", "placeholder", "multiple"],
  emits: ["update:modelValue", "change"],
  setup(props, { emit, slots }) {
    return () =>
      h(
        "select",
        {
          value: Array.isArray(props.modelValue) ? (props.modelValue[0] ?? "") : (props.modelValue ?? ""),
          "data-placeholder": props.placeholder,
          onChange: (e: Event) => {
            const val = (e.target as HTMLSelectElement).value;
            const emitted = props.multiple !== undefined && props.multiple !== false ? (val ? [val] : []) : val;
            emit("update:modelValue", emitted);
            emit("change", emitted);
          }
        },
        slots.default?.()
      );
  }
});

const optionStub = defineComponent({
  name: "AOption",
  props: ["value"],
  setup(props, { slots }) {
    return () => h("option", { value: props.value }, slots.default?.());
  }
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
    mocks.availableDataTypeConfigs.value = [];
    mocks.tags.value = [];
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
          "a-select": selectStub,
          "a-option": optionStub,
          "a-descriptions": descriptionsStub,
          "a-descriptions-item": descriptionsItemStub,
          "a-alert": alertStub,
          "a-space": { template: "<div><slot /></div>" },
          "a-tag": {
            emits: ["click"],
            template: "<span @click=\"$emit('click')\"><slot /></span>"
          },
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
    expect(wrapper.text()).toContain("15 分钟（1h（偏移 15m））");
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

  it("点无偏移的推荐周期会把之前填的偏移清零", async () => {
    vi.useFakeTimers();
    try {
      mocks.previewKlineResampleSource.mockResolvedValue({
        source_dataset_id: "ds_15m",
        source_frequency: "15m",
        subject_count: 50,
        market_id: "crypto",
        alignment: "epoch_utc",
        allowed_frequencies: ["30m", "1h", "4h", "1d"],
        allowed_output_fields: [{ field_id: "close", display_name: "收盘价", group: "行情价格" }]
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

      const nameInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("币安现货"));
      const freqInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("45m"));
      const offsetInput = wrapper.find('input[type="number"]');
      await nameInput!.setValue("永续 30m");
      await freqInput!.setValue("4h");
      await offsetInput.setValue("45");
      vi.advanceTimersByTime(350);
      await flushPromises();

      // 先填了 4h + 偏移 45，再点推荐项 30m：偏移必须清零，提交 30m 而不是非法的 30m@45m
      const hint30m = wrapper.findAll(".frequency-hint-tag").find(el => el.text() === formatBar("30m"));
      expect(hint30m).toBeDefined();
      await hint30m!.trigger("click");
      vi.advanceTimersByTime(350);
      await flushPromises();
      wrapper.findComponent(pickerStub).vm.$emit("update:selected", ["close"]);
      await flushPromises();

      await clickSave(wrapper);
      expect(mocks.messageError).not.toHaveBeenCalled();
      expect(mocks.CreateTask).toHaveBeenCalledTimes(1);
      expect(mocks.CreateTask.mock.calls[0][0].task.collect_params.target_frequency).toBe("30m");

      wrapper.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("非法基础周期配合正偏移时不渲染非法的“规范写法”提示，并阻止保存", async () => {
    vi.useFakeTimers();
    try {
      const source5m: CollectionTaskRecord = {
        task_id: "kline_5m",
        task_name: "永续 5m",
        description: "",
        space_id: "crypto",
        data_type: "kline",
        ingest: "stream",
        enabled: true,
        tag_ids: ["swap"],
        creator: "admin",
        created_at: "",
        updated_at: "",
        collect_params: { frequency: "5m" }
      };

      const wrapper = await mountEditor({ mode: "resample", source: source5m });
      vi.advanceTimersByTime(350);
      await flushPromises();

      const nameInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("币安现货"));
      const freqInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("45m"));
      const offsetInput = wrapper.find('input[type="number"]');

      await nameInput!.setValue("非法周期偏移测试");
      await freqInput!.setValue("7m");
      await offsetInput.setValue("15");
      await flushPromises();

      // 不得误渲染非法串 "规范写法：7m@15m"，且明确给出基础周期格式不合法提示
      expect(wrapper.text()).not.toContain("规范写法：7m@15m");
      expect(wrapper.text()).toContain("目标基础周期 7m 格式无效");

      await clickSave(wrapper);
      expect(mocks.CreateTask).not.toHaveBeenCalled();
      expect(mocks.messageError).toHaveBeenCalledWith(expect.stringContaining("目标基础周期 7m 格式无效"));

      // 改为合法基础周期 1h 后才渲染规范写法提示
      await freqInput!.setValue("1h");
      await flushPromises();
      expect(wrapper.text()).toContain("规范写法：1h@15m（1h（偏移 15m））");

      wrapper.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("修改合成目标周期后立即清空旧 resampleError，防抖窗口内直接保存会立即刷新预览而不被旧错误拦截", async () => {
    vi.useFakeTimers();
    try {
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

      mocks.previewKlineResampleSource.mockImplementation(async (_spaceId: string, _taskId: string, target: string) => ({
        source_dataset_id: "ds_15m",
        source_frequency: "15m",
        source_series_tag: "venue:binance",
        subject_count: 50,
        market_id: "crypto",
        alignment: "epoch_utc",
        allowed_frequencies: ["30m", "1h", "4h", "1d"],
        validation_error: target === "2h" ? "后端拒绝 2h 周期" : ""
      }));

      const wrapper = await mountEditor({ mode: "resample", source: source15m });
      vi.advanceTimersByTime(350);
      await flushPromises();

      const nameInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("币安现货"));
      const freqInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("45m"));
      await nameInput!.setValue("防抖立即保存");

      // 先触发一次后端校验失败的预览
      await freqInput!.setValue("2h");
      vi.advanceTimersByTime(350);
      await flushPromises();
      expect(wrapper.text()).toContain("后端拒绝 2h 周期");

      // 改为合法周期 1h：在 300ms 防抖窗口内（不推进定时器），旧错误提示必须立刻清空
      mocks.previewKlineResampleSource.mockClear();
      await freqInput!.setValue("1h");
      await flushPromises();
      expect(wrapper.text()).not.toContain("后端拒绝 2h 周期");
      expect(mocks.previewKlineResampleSource).not.toHaveBeenCalled();

      // 防抖窗口内直接点击保存：取消待执行定时器并立即 await 预览，成功后提交任务
      await clickSave(wrapper);
      expect(mocks.previewKlineResampleSource).toHaveBeenCalledTimes(1);
      expect(mocks.previewKlineResampleSource).toHaveBeenCalledWith("crypto", "kline_15m", "1h");
      expect(mocks.messageError).not.toHaveBeenCalled();
      expect(mocks.CreateTask).toHaveBeenCalledTimes(1);
      expect(mocks.CreateTask.mock.calls[0][0].task.collect_params.target_frequency).toBe("1h");

      // 推进定时器超过 300ms 后不应重复发预览请求
      vi.advanceTimersByTime(350);
      await flushPromises();
      expect(mocks.previewKlineResampleSource).toHaveBeenCalledTimes(1);

      wrapper.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("防抖窗口内直接保存会等待最新预览并拦截新错误，且晚到的旧预览错误不会覆盖新状态", async () => {
    vi.useFakeTimers();
    try {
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

      let resolveStalePreview!: (value: unknown) => void;
      mocks.previewKlineResampleSource.mockImplementation((_spaceId: string, _taskId: string, target: string) => {
        if (target === "2h") {
          return new Promise(resolve => {
            resolveStalePreview = resolve;
          });
        }
        return Promise.resolve({
          source_dataset_id: "ds_15m",
          source_frequency: "15m",
          source_series_tag: "venue:binance",
          subject_count: 50,
          market_id: "crypto",
          alignment: "epoch_utc",
          validation_error: target === "3h" ? "后端拒绝 3h 周期" : ""
        });
      });

      const wrapper = await mountEditor({ mode: "resample", source: source15m });
      vi.advanceTimersByTime(350);
      await flushPromises();

      const nameInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("币安现货"));
      const freqInput = wrapper.findAll("input").find(el => el.attributes("placeholder")?.includes("45m"));
      await nameInput!.setValue("防抖竞态校验");

      // 发起 2h 预览并让请求停留在在途态
      await freqInput!.setValue("2h");
      vi.advanceTimersByTime(350);
      await flushPromises();
      expect(resolveStalePreview).toBeTypeOf("function");

      // 用户在 2h 请求尚未返回时改为 3h（后端会拒绝），防抖窗口内立刻点保存 → 应立刻刷新 3h 预览并拦截
      await freqInput!.setValue("3h");
      await flushPromises();
      await clickSave(wrapper);
      expect(mocks.CreateTask).not.toHaveBeenCalled();
      expect(mocks.messageError).toHaveBeenCalledWith("后端拒绝 3h 周期");

      // 再改为合法周期 1h，在防抖期内让更早的 2h 慢请求晚到返回错误 → 应被序号丢弃，不污染当前错误且可正常保存
      mocks.messageError.mockReset();
      await freqInput!.setValue("1h");
      await flushPromises();
      resolveStalePreview({
        source_dataset_id: "ds_15m",
        source_frequency: "15m",
        source_series_tag: "venue:binance",
        subject_count: 50,
        market_id: "crypto",
        alignment: "epoch_utc",
        validation_error: "迟到的 2h 旧错误"
      });
      await flushPromises();
      expect(wrapper.text()).not.toContain("迟到的 2h 旧错误");

      await clickSave(wrapper);
      expect(mocks.messageError).not.toHaveBeenCalled();
      expect(mocks.CreateTask).toHaveBeenCalledTimes(1);
      expect(mocks.CreateTask.mock.calls[0][0].task.collect_params.target_frequency).toBe("1h");

      wrapper.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("新建 crypto K 线任务勾选 premium_index 或组合资金费字段时提前提示采集方式限制", async () => {
    mocks.availableDataTypeConfigs.value = [{ data_type: "kline", type_name: "K线行情" }];
    mocks.tags.value = [
      {
        tag_id: "binance_swap",
        tag_name: "币安永续",
        attributes: { "sync.source": "binance", market_type: "swap" }
      }
    ];
    mocks.loadDataTypeDetail.mockResolvedValue({
      data_type: "kline",
      type_name: "K线行情",
      frequency_options: [{ value: "1h", label: "1h" }],
      base_output_fields: [
        { field_id: "open", display_name: "开盘价", group: "行情价格", value_type: "double" },
        { field_id: "close", display_name: "收盘价", group: "行情价格", value_type: "double" }
      ],
      extra_fields: [
        {
          field_id: "funding_rate",
          display_name: "资金费率",
          group: "合约指标",
          market_id: "crypto",
          instrument_type: "swap",
          frequencies: ["1h"],
          provider_id: "binance",
          provider_name: "Binance",
          value_type: "double",
          fill: "zero"
        },
        {
          field_id: "premium_index",
          display_name: "永续溢价指数",
          group: "合约指标",
          market_id: "crypto",
          instrument_type: "swap",
          frequencies: ["1h"],
          provider_id: "binance",
          provider_name: "Binance",
          value_type: "double",
          fill: "prev"
        },
        {
          field_id: "open_interest",
          display_name: "持仓量（币）",
          group: "合约指标",
          market_id: "crypto",
          instrument_type: "swap",
          frequencies: ["1h"],
          provider_id: "binance",
          provider_name: "Binance",
          value_type: "double",
          fill: "prev"
        }
      ]
    });
    const wrapper = await mountEditor({ mode: "create" });
    const typeSelect = wrapper.find('select[data-placeholder="请选择执行任务类型"]');
    expect(typeSelect.exists()).toBe(true);
    await typeSelect.setValue("kline");
    await flushPromises();

    const freqSelect = wrapper.find('select[data-placeholder="请选择频率"]');
    expect(freqSelect.exists()).toBe(true);
    await freqSelect.setValue("1h");
    await flushPromises();

    const tagSelect = wrapper.find('select[data-placeholder="请选择一个或多个标签"]');
    expect(tagSelect.exists()).toBe(true);
    await tagSelect.setValue("binance_swap");
    await flushPromises();

    wrapper.findComponent(pickerStub).vm.$emit("update:selected", ["open", "close", "premium_index"]);
    await flushPromises();
    expect(wrapper.text()).toContain("不支持推送（crypto 默认值）");
    expect(wrapper.text()).toContain("本地拉取（local）");
    expect(wrapper.text()).toContain("云函数拉取（scf）");

    wrapper.findComponent(pickerStub).vm.$emit("update:selected", ["open", "close", "funding_rate", "premium_index"]);
    await flushPromises();
    expect(wrapper.text()).toContain("同时选了资金费字段不支持云函数");
    expect(wrapper.text()).toContain("请将采集方式改为「本地拉取（local）」");

    // 切到 local 后警告消失；切到 scf 时提示资金费字段不支持云函数。
    const ingestSelect = wrapper.find('select[data-placeholder="按市场默认"]');
    expect(ingestSelect.exists()).toBe(true);
    await ingestSelect.setValue("local");
    await flushPromises();
    expect(wrapper.text()).not.toContain("不支持推送");
    expect(wrapper.text()).not.toContain("不支持云函数");

    await ingestSelect.setValue("scf");
    await flushPromises();
    expect(wrapper.text()).toContain("所选资金费字段不支持云函数拉取");

    // 勾选 open_interest：无论默认 stream 还是 scf 均提示仅支持 local，切到 local 后警告消失。
    await ingestSelect.setValue("");
    wrapper.findComponent(pickerStub).vm.$emit("update:selected", ["open", "close", "open_interest"]);
    await flushPromises();
    expect(wrapper.text()).toContain("所选持仓量/多空比字段");
    expect(wrapper.text()).toContain("不支持推送与云函数拉取");

    await ingestSelect.setValue("scf");
    await flushPromises();
    expect(wrapper.text()).toContain("所选持仓量/多空比字段");

    await ingestSelect.setValue("local");
    await flushPromises();
    expect(wrapper.text()).not.toContain("所选持仓量/多空比字段");
    wrapper.unmount();
  });
});
