import { nextTick } from "vue";
import { flushPromises, shallowMount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  addTagMembers: vi.fn(),
  upsertSubject: vi.fn(),
  listTags: vi.fn(),
  listTagMembers: vi.fn(),
  upsertTag: vi.fn(),
  listTagSyncStatus: vi.fn(),
  listSubjectListers: vi.fn(),
  reportError: vi.fn(),
  messageSuccess: vi.fn(),
  messageWarning: vi.fn(),
  messageError: vi.fn()
}));

vi.mock("@/api/http", () => ({
  RequestError: class RequestError extends Error {
    response?: Record<string, unknown>;
  },
  reportError: mocks.reportError
}));
vi.mock("@/api/storage/metadata", () => ({
  addTagMembers: mocks.addTagMembers,
  upsertSubject: mocks.upsertSubject,
  listTags: mocks.listTags,
  listTagMembers: mocks.listTagMembers,
  removeTagMembers: vi.fn(),
  setTagMemberStatus: vi.fn(),
  upsertTag: mocks.upsertTag,
  deleteTag: vi.fn()
}));
vi.mock("@/api/collector", () => ({
  listTagSyncStatus: mocks.listTagSyncStatus,
  listSubjectListers: mocks.listSubjectListers
}));
vi.mock("@/store/modules/space", () => ({
  useSpaceStore: () => ({ spaces: [{ space_id: "crypto", timezone: "UTC" }], selectedSpaceId: "crypto" })
}));
vi.mock("@/hooks/useDisplayZone", () => ({
  useDisplayZone: () => ({ value: "UTC" })
}));
vi.mock("@arco-design/web-vue", () => ({
  Message: { success: mocks.messageSuccess, warning: mocks.messageWarning, error: mocks.messageError },
  Modal: { confirm: vi.fn() }
}));

import MembersTab from "./members-tab.vue";
import TagsTab from "./tags-tab.vue";

const modalStub = {
  name: "AModal",
  props: ["visible", "title", "onBeforeOk"],
  template: "<div class='modal-stub'><slot /></div>"
};

describe("标的与标签弹窗 @before-ok 异常返回 false，防止按钮永久 loading", () => {
  beforeEach(() => {
    mocks.addTagMembers.mockReset();
    mocks.upsertSubject.mockReset();
    mocks.listTags.mockReset().mockResolvedValue({
      tags: [{ tag_id: "watch", tag_name: "自选", mode: "manual" }],
      page_result: { total: 1, has_more: false }
    });
    mocks.listTagMembers.mockReset().mockResolvedValue({
      members: [],
      page_result: { total: 0, has_more: false }
    });
    mocks.upsertTag.mockReset();
    mocks.listTagSyncStatus.mockReset().mockResolvedValue([]);
    mocks.listSubjectListers.mockReset().mockResolvedValue([{ source: "binance", market_types: ["spot"] }]);
    mocks.reportError.mockReset();
    mocks.messageSuccess.mockReset();
    mocks.messageWarning.mockReset();
    mocks.messageError.mockReset();
  });

  it("members-tab.vue 三处 @before-ok 在请求失败时捕获异常并返回 false（通过 reportError 单次提示）", async () => {
    const wrapper = shallowMount(MembersTab, {
      props: { spaceId: "crypto", initialTagId: "watch" },
      global: { stubs: { "a-modal": modalStub } }
    });
    await flushPromises();

    const modals = wrapper.findAllComponents(modalStub);
    expect(modals).toHaveLength(3);
    const [batchModal, selectedModal, subjectModal] = modals;

    // 1. 批量加入标签
    const batchErr = new Error("batch failed");
    mocks.addTagMembers.mockRejectedValueOnce(batchErr);
    (wrapper.vm as unknown as { batchVisible: boolean; batchIds: string }).batchVisible = true;
    (wrapper.vm as unknown as { batchIds: string }).batchIds = "BTC-USDT";
    await nextTick();
    await expect((batchModal.props("onBeforeOk") as () => Promise<boolean>)()).resolves.toBe(false);
    expect(mocks.reportError).toHaveBeenCalledTimes(1);
    expect(mocks.reportError).toHaveBeenCalledWith(batchErr);
    expect(mocks.messageError).not.toHaveBeenCalled();

    // 2. 将已选对象加入标签
    const selectedErr = new Error("selected add failed");
    mocks.addTagMembers.mockRejectedValueOnce(selectedErr);
    (wrapper.vm as unknown as { selectedKeys: string[]; selectedAddTagId: string; selectedAddVisible: boolean }).selectedKeys = [
      "ETH-USDT"
    ];
    (wrapper.vm as unknown as { selectedAddTagId: string }).selectedAddTagId = "watch";
    (wrapper.vm as unknown as { selectedAddVisible: boolean }).selectedAddVisible = true;
    await nextTick();
    await expect((selectedModal.props("onBeforeOk") as () => Promise<boolean>)()).resolves.toBe(false);
    expect(mocks.reportError).toHaveBeenCalledTimes(2);
    expect(mocks.reportError).toHaveBeenLastCalledWith(selectedErr);
    expect(mocks.messageError).not.toHaveBeenCalled();

    // 3. 新建/编辑标的与标签
    const subjectErr = new Error("upsert subject failed");
    mocks.upsertSubject.mockRejectedValueOnce(subjectErr);
    const vm = wrapper.vm as unknown as {
      openSubjectCreate(): void;
      subjectForm: { subject_id: string; subject_type: string; name: string };
    };
    vm.openSubjectCreate();
    vm.subjectForm.subject_id = "SOL-USDT";
    vm.subjectForm.subject_type = "crypto_pair";
    vm.subjectForm.name = "SOL/USDT";
    await nextTick();
    await expect((subjectModal.props("onBeforeOk") as () => Promise<boolean>)()).resolves.toBe(false);
    expect(mocks.reportError).toHaveBeenCalledTimes(3);
    expect(mocks.reportError).toHaveBeenLastCalledWith(subjectErr);
    expect(mocks.messageError).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it("tags-tab.vue 的 @before-ok 在非重名错误时不抛出未捕获异常，而是返回 false", async () => {
    const wrapper = shallowMount(TagsTab, {
      props: { spaceId: "crypto" },
      global: { stubs: { "a-modal": modalStub } }
    });
    await flushPromises();

    const saveModal = wrapper.findAllComponents(modalStub)[0];
    const err = new Error("storage unavailable");
    mocks.upsertTag.mockRejectedValueOnce(err);

    const vm = wrapper.vm as unknown as {
      openCreate(): void;
      form: { tag_id: string; tag_name: string; mode: "manual" | "auto"; source: string; market_type: string };
    };
    vm.openCreate();
    vm.form.tag_id = "new_tag";
    vm.form.tag_name = "新标签";
    vm.form.mode = "manual";
    vm.form.source = "binance";
    vm.form.market_type = "spot";
    await nextTick();

    await expect((saveModal.props("onBeforeOk") as () => Promise<boolean>)()).resolves.toBe(false);
    expect(mocks.reportError).toHaveBeenCalledTimes(1);
    expect(mocks.reportError).toHaveBeenCalledWith(err, "标签保存失败");
    expect(mocks.messageError).not.toHaveBeenCalled();
    wrapper.unmount();
  });
});
