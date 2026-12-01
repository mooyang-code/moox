import { flushPromises, shallowMount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

const ctx = vi.hoisted(() => ({
  route: null as unknown as { path: string; query: Record<string, string> },
  replace: vi.fn()
}));
const api = vi.hoisted(() => ({
  GetTaskList: vi.fn(),
  GetTaskDetail: vi.fn(),
  GetDataTypeConfigs: vi.fn(async () => ({ configs: [] })),
  DeleteTask: vi.fn(),
  DisableTask: vi.fn(),
  UpdateTask: vi.fn()
}));

vi.mock("vue-router", () => ({ useRoute: () => ctx.route, useRouter: () => ({ replace: ctx.replace, push: ctx.replace }) }));
vi.mock("@/api/collector", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/collector")>()),
  GetTaskList: api.GetTaskList,
  GetTaskDetail: api.GetTaskDetail,
  GetDataTypeConfigs: api.GetDataTypeConfigs,
  DeleteTask: api.DeleteTask,
  DisableTask: api.DisableTask,
  UpdateTask: api.UpdateTask
}));
vi.mock("@/api/storage/metadata", () => ({
  getDataset: vi.fn(),
  listTags: vi.fn(async () => ({ tags: [], page_result: {} }))
}));
vi.mock("@/store/modules/space", async () => {
  const { defineStore } = await import("pinia");
  const { ref } = await import("vue");
  return {
    useSpaceStore: defineStore("space-catalog-refresh-test", () => ({
      selectedSpaceId: ref("crypto"),
      selectedSpace: ref({ timezone: "UTC" })
    }))
  };
});
vi.mock("@arco-design/web-vue", () => ({
  Message: { success: vi.fn(), error: vi.fn(), warning: vi.fn() },
  Modal: { confirm: (opts: { onOk?: () => unknown }) => opts.onOk?.() }
}));

import CollectionTasks from "./collection-tasks.vue";

const editorStub = { name: "TaskEditorDrawer", props: ["visible", "request"], emits: ["saved"], template: "<div />" };
const modalStub = { name: "AModal", props: ["visible", "onBeforeOk"], template: "<div />" };

function taskRecord(id: string) {
  return {
    task_id: id,
    task_name: id,
    description: "",
    space_id: "crypto",
    data_type: "kline",
    enabled: true,
    tag_ids: [],
    collect_params: {},
    creator: "admin"
  };
}

describe("采集任务增删改同步刷新 catalog.loadSourceTasks", () => {
  beforeEach(() => {
    ctx.route = reactive({ path: "/collector/tasks", query: {} });
    ctx.replace.mockReset();
    api.GetTaskList.mockReset().mockResolvedValue({ tasks: [taskRecord("t1")], page_result: { total: 1, has_more: false } });
    api.DeleteTask.mockReset().mockResolvedValue({});
    api.DisableTask.mockReset().mockResolvedValue({});
    api.UpdateTask.mockReset().mockResolvedValue({});
  });

  function countCatalogCalls() {
    return api.GetTaskList.mock.calls.filter(call => call[0]?.page?.size === 200).length;
  }

  function countTableCalls() {
    return api.GetTaskList.mock.calls.filter(call => call[0]?.page?.size === 10).length;
  }

  it("保存、删除、启停采集任务后均同步刷新任务列表与源任务目录", async () => {
    const wrapper = shallowMount(CollectionTasks, {
      global: {
        stubs: {
          TaskEditorDrawer: editorStub,
          TaskDetailDrawer: true,
          ResampleJobsDrawer: true,
          ArchiveCoverageText: true,
          "a-modal": modalStub
        }
      }
    });
    await flushPromises();
    expect(countTableCalls()).toBe(1);
    expect(countCatalogCalls()).toBe(1);

    // 1. 新建/修改任务保存成功（TaskEditorDrawer 发出 saved）
    api.GetTaskList.mockClear();
    wrapper.findComponent(editorStub).vm.$emit("saved");
    await flushPromises();
    expect(countTableCalls()).toBe(1);
    expect(countCatalogCalls()).toBe(1);

    // 2. 删除任务成功
    api.GetTaskList.mockClear();
    const vm = wrapper.vm as unknown as {
      openDelete(record: ReturnType<typeof taskRecord>): void;
      confirmEnableChange(record: ReturnType<typeof taskRecord>): void;
    };
    vm.openDelete(taskRecord("t1"));
    const deleteModal = wrapper.findComponent(modalStub);
    await expect((deleteModal.props("onBeforeOk") as () => Promise<boolean>)()).resolves.toBe(true);
    await flushPromises();
    expect(api.DeleteTask).toHaveBeenCalledTimes(1);
    expect(countTableCalls()).toBe(1);
    expect(countCatalogCalls()).toBe(1);

    // 3. 启停任务成功
    api.GetTaskList.mockClear();
    vm.confirmEnableChange(taskRecord("t1"));
    await flushPromises();
    expect(api.DisableTask).toHaveBeenCalledTimes(1);
    expect(countTableCalls()).toBe(1);
    expect(countCatalogCalls()).toBe(1);

    wrapper.unmount();
  });
});
