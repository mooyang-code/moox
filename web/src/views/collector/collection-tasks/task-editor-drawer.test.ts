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

function makeResampleTask(outputFields: string[]): CollectionTaskRecord {
  return {
    task_id: "resample_1h",
    task_name: "合约1小时合成",
    description: "",
    space_id: "crypto",
    data_type: "kline_resample",
    enabled: true,
    tag_ids: [],
    creator: "admin",
    collect_params: {
      source_task_id: "kline_1m",
      source_dataset_id: "ds_1m",
      source_frequency: "1m",
      target_frequency: "1h",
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
});
