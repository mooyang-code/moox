<template>
  <div class="tab-panel">
    <a-tabs :active-key="activeTagKey" type="rounded" size="medium" class="tag-tabs" @change="onTagChange">
      <a-tab-pane :key="ALL_TAG_KEY" title="全部" />
      <a-tab-pane v-for="tag in tags" :key="tag.tag_id" :title="tag.tag_name" />
    </a-tabs>
    <div class="filter-bar">
      <div class="filter-query">
        <a-input v-model="keyword" class="keyword-input" allow-clear placeholder="搜索对象 ID 或名称" @press-enter="onSearch" />
        <a-select v-model="statusFilter" class="status-select" placeholder="状态" @change="onSearch">
          <a-option v-for="item in statusOptions" :key="item.value" :value="item.value">{{ item.label }}</a-option>
        </a-select>
      </div>
      <a-space class="filter-actions">
        <a-button :loading="loading" @click="reload">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
        <a-button v-if="selectedTagId && canEditMembers" @click="openBatchAdd">
          <template #icon><icon-plus /></template>
          批量加入
        </a-button>
        <a-button v-if="selectedTagId && canEditMembers" :disabled="!selectedKeys.length" @click="restoreSelected">
          恢复为有效
        </a-button>
        <a-button v-if="selectedTagId && canEditMembers" status="danger" :disabled="!selectedKeys.length" @click="removeSelected">
          移出标签
        </a-button>
        <a-button v-if="!selectedTagId" type="primary" status="success" @click="openSubjectCreate">
          <template #icon><icon-plus /></template>
          新建对象
        </a-button>
        <a-button v-if="!selectedTagId && selectedKeys.length" :disabled="!manualTags.length" @click="openSelectedAdd">
          加入标签
        </a-button>
      </a-space>
    </div>

    <a-alert v-if="selectedTagId && selectedTag?.mode === 'auto'" type="info" show-icon class="mode-alert">
      成员由数据源自动同步，页面不可直接修改。
    </a-alert>
    <a-alert v-if="selectedTagId && selectedTag?.mode === 'manual' && probeEnabled" type="info" show-icon class="mode-alert">
      手工成员状态会在下一次探测结果中更新。
    </a-alert>

    <a-table
      row-key="row_key"
      v-model:selected-keys="selectedKeys"
      size="small"
      :bordered="{ cell: true }"
      :loading="loading"
      :data="tableRows"
      :pagination="pagination"
      :row-selection="{ type: 'checkbox', showCheckedAll: true }"
      :expandable="{ width: 44 }"
      @page-change="onPageChange"
      @page-size-change="onPageSizeChange"
    >
      <template #expand-row="{ record }">
        <div class="attributes-grid">
          <span v-for="[key, value] in subjectAttributes(record)" :key="key">
            <strong>{{ key }}</strong>
            <span>{{ value }}</span>
          </span>
          <span v-if="!subjectAttributes(record).length" class="muted">暂无公共属性</span>
        </div>
      </template>
      <template #columns>
        <a-table-column title="对象 ID" :width="190">
          <template #cell="{ record }">{{ record.subject?.subject_id || "-" }}</template>
        </a-table-column>
        <a-table-column title="名称" :width="180">
          <template #cell="{ record }">{{ record.subject?.name || "-" }}</template>
        </a-table-column>
        <a-table-column title="类型" :width="130">
          <template #cell="{ record }">{{ subjectType(record.subject) || "-" }}</template>
        </a-table-column>
        <a-table-column title="市场" :width="110">
          <template #cell="{ record }">{{ subjectMarket(record.subject) || "-" }}</template>
        </a-table-column>
        <a-table-column title="所属标签" :width="220">
          <template #cell="{ record }">
            <a-space wrap>
              <a-tag v-for="tagId in memberTagIDs(record)" :key="tagId" size="small">
                {{ tagName(tagId) }}
              </a-tag>
              <span v-if="!memberTagIDs(record).length" class="muted">—</span>
            </a-space>
          </template>
        </a-table-column>
        <a-table-column v-if="selectedTagId" title="当前标签状态" :width="120">
          <template #cell="{ record }">
            <a-tag size="small" :color="record.status === 'active' ? 'green' : 'gray'">
              {{ record.status === "active" ? "有效" : "失效" }}
            </a-tag>
          </template>
        </a-table-column>
        <a-table-column v-if="selectedTagId" title="失效时间" :width="180">
          <template #cell="{ record }">{{ formatInstant(record.inactive_at, displayZone) }}</template>
        </a-table-column>
        <a-table-column v-if="!selectedTagId" title="状态" :width="90">
          <template #cell="{ record }">
            <a-tag size="small" :color="statusColor(record.subject?.status)">{{ statusLabel(record.subject?.status) }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column v-if="!selectedTagId" title="操作" :width="90" align="center" fixed="right">
          <template #cell="{ record }">
            <a-button size="mini" type="text" @click="openSubjectEdit(record.subject)">编辑</a-button>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-modal v-model:visible="batchVisible" width="560px" title="批量加入标签" @before-ok="submitBatchAdd">
      <a-form auto-label-width>
        <a-form-item label="标签">
          <span>{{ selectedTag?.tag_name }}（{{ selectedTag?.tag_id }}）</span>
        </a-form-item>
        <a-form-item label="对象 ID" required>
          <a-textarea v-model="batchIds" :auto-size="{ minRows: 5, maxRows: 10 }" placeholder="每行一个，也支持逗号分隔" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal v-model:visible="selectedAddVisible" width="560px" title="将对象加入标签" @before-ok="submitSelectedAdd">
      <a-form auto-label-width>
        <a-form-item label="标签" required>
          <a-select v-model="selectedAddTagId" placeholder="选择手工标签">
            <a-option v-for="tag in manualTags" :key="tag.tag_id" :value="tag.tag_id">
              {{ tag.tag_name }}（{{ tag.tag_id }}）
            </a-option>
          </a-select>
        </a-form-item>
        <span class="muted">将加入当前页选中的 {{ selectedKeys.length }} 个对象。</span>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="subjectVisible"
      width="640px"
      :title="subjectEditing ? '编辑数据对象' : '新建数据对象'"
      @before-ok="submitSubject"
    >
      <a-form :model="subjectForm" auto-label-width>
        <a-form-item field="subject_id" label="对象 ID" required>
          <a-input v-model="subjectForm.subject_id" :disabled="subjectEditing" placeholder="例如 BTC-USDT 或 600000.XSHG" />
        </a-form-item>
        <a-form-item field="subject_type" label="对象类型" required>
          <a-input v-model="subjectForm.subject_type" placeholder="例如 crypto_pair、stock、index" />
        </a-form-item>
        <a-form-item field="name" label="名称" required><a-input v-model="subjectForm.name" /></a-form-item>
        <a-form-item field="market" label="市场"><a-input v-model="subjectForm.market" /></a-form-item>
        <a-form-item field="currency" label="币种"><a-input v-model="subjectForm.currency" /></a-form-item>
        <a-form-item field="timezone" label="时区"><a-input v-model="subjectForm.timezone" /></a-form-item>
        <a-form-item field="status" label="状态">
          <a-select v-model="subjectForm.status">
            <a-option value="active">启用</a-option>
            <a-option value="disabled">停用</a-option>
          </a-select>
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { createSubmitScope } from "@/utils/submit-scope";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { reportError } from "@/api/http";
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import { confirmRemoveMembers } from "./member-actions";
import { useSpaceStore } from "@/store/modules/space";
import {
  addTagMembers,
  listTagMembers,
  listTags,
  removeTagMembers,
  setTagMemberStatus,
  upsertSubject
} from "@/api/storage/metadata";
import type { Subject, Tag, TagMember } from "@/api/storage/types";
import { mergeAttributes, subjectCurrency, subjectMarket, subjectType, tagSource } from "@/views/data/shared/catalog-attributes";
import { applyPageResult, defaultPagination, statusColor, statusLabel } from "@/views/data/shared/metadata-utils";
import { formatInstant } from "@/utils/time-zone";
import { useDisplayZone } from "@/hooks/useDisplayZone";

// 页面时间按当前空间登记的时区显示
const displayZone = useDisplayZone();
const props = defineProps<{ spaceId: string; initialTagId?: string }>();
// 所选标签写进页面 URL（?tag=），由父页面同步
const emit = defineEmits<{ tagChange: [tagId: string] }>();

const tags = ref<Tag[]>([]);
const rows = ref<TagMember[]>([]);
// a-table 的 row-key 只认记录上的一级属性，不支持 "subject.subject_id" 这样的路径（所有行的 key 都成了 undefined，点一行就全选）。
// 给每行补一个一级的 row_key，选中集合里存的仍是对象 ID。
const tableRows = computed(() => rows.value.map(member => ({ ...member, row_key: member.subject?.subject_id ?? "" })));
const loading = ref(false);
const selectedTagId = ref(props.initialTagId || "");
const statusFilter = ref("");
const keyword = ref("");
const selectedKeys = ref<string[]>([]);
const pagination = reactive(defaultPagination());
const batchVisible = ref(false);
const batchIds = ref("");
const selectedAddVisible = ref(false);
const selectedAddTagId = ref("");
const subjectVisible = ref(false);
const subjectEditing = ref(false);
const subjectForm = reactive<SubjectFormState>(emptySubject());
// 编辑时保留原对象的全部属性（base、quote、exchange 等），只改表单里维护的三项。
let subjectFormBase: Subject | undefined;

const ALL_TAG_KEY = "__all__";
const activeTagKey = computed(() => selectedTagId.value || ALL_TAG_KEY);
const selectedTag = computed(() => tags.value.find(tag => tag.tag_id === selectedTagId.value));
const manualTags = computed(() => tags.value.filter(tag => tag.mode === "manual"));
const canEditMembers = computed(() => selectedTag.value?.mode === "manual");
const probeEnabled = computed(() =>
  Boolean(selectedTag.value && (selectedTag.value.mode === "auto" || tagSource(selectedTag.value)))
);
const statusOptions = computed(() =>
  selectedTagId.value
    ? [
        { value: "", label: "全部" },
        { value: "active", label: "有效" },
        { value: "inactive", label: "失效" }
      ]
    : [
        { value: "", label: "全部" },
        { value: "active", label: "启用" },
        { value: "disabled", label: "停用" }
      ]
);

// 对象类型、市场、币种在 Storage 里是属性，表单里单独列出来编辑。
interface SubjectFormState {
  space_id: string;
  subject_id: string;
  subject_type: string;
  name: string;
  market: string;
  currency: string;
  timezone: string;
  status: string;
}

function emptySubject(): SubjectFormState {
  return {
    space_id: "",
    subject_id: "",
    subject_type: "",
    name: "",
    market: "",
    currency: "",
    // 标的默认用所在空间登记的时区
    timezone: spaceZone(),
    status: "active"
  };
}

/** 当前标签页所属空间登记的时区，没有时用 UTC。 */
function spaceZone(): string {
  return useSpaceStore().spaces.find(item => item.space_id === props.spaceId)?.timezone || "UTC";
}

function toSubjectPayload(spaceId: string): Subject {
  const { subject_type, market, currency, ...rest } = subjectForm;
  return {
    ...rest,
    space_id: spaceId,
    attributes: mergeAttributes(subjectFormBase?.attributes, { subject_type, market, currency })
  };
}

// 空间切换后，旧空间迟到的响应不能覆盖新空间的标签与成员列表；对象表单固定在打开时的空间，提交前再校验。
const tagRequests = createLatestRequestGuard();
const memberRequests = createLatestRequestGuard();
let subjectFormSpaceId = "";

async function loadTags() {
  const request = tagRequests.begin();
  const spaceId = props.spaceId;
  const rsp = await listTags(spaceId);
  if (!request.isLatest() || spaceId !== props.spaceId) return;
  tags.value = rsp.tags || [];
  if (selectedTagId.value && !tags.value.some(tag => tag.tag_id === selectedTagId.value)) selectedTagId.value = "";
}

async function reload() {
  if (!props.spaceId) return;
  const request = memberRequests.begin();
  const spaceId = props.spaceId;
  loading.value = true;
  selectedKeys.value = [];
  try {
    const rsp = await listTagMembers({
      space_id: spaceId,
      tag_id: selectedTagId.value || undefined,
      status: statusFilter.value || undefined,
      keyword: keyword.value.trim() || undefined,
      page: { page: pagination.current, size: pagination.pageSize }
    });
    if (!request.isLatest() || spaceId !== props.spaceId) return;
    rows.value = rsp.members || [];
    applyPageResult(pagination, rsp.page_result);
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

async function load() {
  if (!props.spaceId) return;
  await loadTags();
  await reload();
}

async function onTagChange(key: string | number) {
  const tagId = String(key);
  selectedTagId.value = tagId === ALL_TAG_KEY ? "" : tagId;
  emit("tagChange", selectedTagId.value);
  statusFilter.value = "";
  pagination.current = 1;
  await reload();
}

function onSearch() {
  pagination.current = 1;
  void reload();
}

function tagName(tagId: string) {
  return tags.value.find(tag => tag.tag_id === tagId)?.tag_name || tagId;
}

function memberTagIDs(record: TagMember): string[] {
  return record.tag_ids?.length ? record.tag_ids : record.tag_id ? [record.tag_id] : [];
}

function subjectAttributes(record: TagMember): Array<[string, string]> {
  return Object.entries(record.subject?.attributes || {});
}

function selectedSubjectIds() {
  return selectedKeys.value.filter(Boolean);
}

function openBatchAdd() {
  batchIds.value = "";
  batchVisible.value = true;
}

async function submitBatchAdd(): Promise<boolean> {
  const ids = parseIds(batchIds.value);
  if (!selectedTagId.value || !ids.length) {
    Message.warning("请输入至少一个对象 ID");
    return false;
  }
  const submission = batchScope.begin();
  try {
    await addTagMembers(props.spaceId, selectedTagId.value, ids);
  } catch (error) {
    if (submission.isCurrent()) reportError(error);
    return false;
  }
  Message.success(`已加入 ${ids.length} 个对象`);
  if (!submission.isCurrent()) return false;
  batchVisible.value = false;
  await load().catch(reportError);
  return true;
}

function parseIds(value: string) {
  return [
    ...new Set(
      value
        .split(/[\n,，]+/)
        .map(item => item.trim())
        .filter(Boolean)
    )
  ];
}

function removeSelected() {
  const ids = selectedSubjectIds();
  const tagId = selectedTagId.value;
  const spaceId = props.spaceId;
  if (!tagId || !ids.length) return;
  confirmRemoveMembers(
    ids.length,
    () => removeTagMembers(spaceId, tagId, ids),
    () => void load()
  );
}

async function restoreSelected() {
  const ids = selectedSubjectIds();
  if (!selectedTagId.value || !ids.length) return;
  await setTagMemberStatus(props.spaceId, selectedTagId.value, ids, "active");
  Message.success(probeEnabled.value ? "已恢复为有效，下一次探测结果可能更新状态" : "已恢复为有效");
  await load();
}

function openSelectedAdd() {
  selectedAddTagId.value = manualTags.value[0]?.tag_id || "";
  selectedAddVisible.value = true;
}

async function submitSelectedAdd(): Promise<boolean> {
  const ids = selectedSubjectIds();
  if (!selectedAddTagId.value || !ids.length) {
    Message.warning("请选择标签");
    return false;
  }
  const submission = selectedAddScope.begin();
  try {
    await addTagMembers(props.spaceId, selectedAddTagId.value, ids);
  } catch (error) {
    if (submission.isCurrent()) reportError(error);
    return false;
  }
  Message.success("对象已加入标签");
  if (!submission.isCurrent()) return false;
  selectedAddVisible.value = false;
  await load().catch(reportError);
  return true;
}

function openSubjectCreate() {
  subjectFormSpaceId = props.spaceId;
  subjectEditing.value = false;
  subjectFormBase = undefined;
  Object.assign(subjectForm, emptySubject(), { space_id: props.spaceId });
  subjectVisible.value = true;
}

function openSubjectEdit(subject: Subject) {
  subjectFormSpaceId = props.spaceId;
  subjectEditing.value = true;
  subjectFormBase = subject;
  Object.assign(subjectForm, emptySubject(), {
    space_id: subject.space_id,
    subject_id: subject.subject_id,
    name: subject.name,
    status: subject.status,
    subject_type: subjectType(subject),
    market: subjectMarket(subject),
    currency: subjectCurrency(subject),
    timezone: subject.timezone || spaceZone()
  });
  subjectVisible.value = true;
}

async function submitSubject(): Promise<boolean> {
  if (subjectFormSpaceId && subjectFormSpaceId !== props.spaceId) {
    Message.warning("空间已切换，请重新打开编辑窗口");
    subjectVisible.value = false;
    return false;
  }
  if (!subjectForm.subject_id || !subjectForm.subject_type || !subjectForm.name) {
    Message.warning("请补全对象 ID、对象类型和名称");
    return false;
  }
  const submission = subjectScope.begin();
  try {
    await upsertSubject(toSubjectPayload(props.spaceId));
  } catch (error) {
    if (submission.isCurrent()) reportError(error);
    return false;
  }
  Message.success("数据对象已保存");
  if (!submission.isCurrent()) return false;
  subjectVisible.value = false;
  await reload().catch(reportError);
  return true;
}

function onPageChange(page: number) {
  pagination.current = page;
  void reload();
}

function onPageSizeChange(pageSize: number) {
  pagination.current = 1;
  pagination.pageSize = pageSize;
  void reload();
}

watch(
  () => props.initialTagId,
  value => {
    // 自己切标签时父页面会把同一个值写回来，不再重读一遍
    if (value !== undefined && value !== selectedTagId.value) {
      selectedTagId.value = value;
      statusFilter.value = "";
      pagination.current = 1;
      void reload();
    }
  }
);

onMounted(() => {
  void load();
});

// 提交作用域：弹窗打开/关闭与卸载都会使进行中的保存失效，迟到的响应不能再关闭或清空重新打开的表单
const batchScope = createSubmitScope();
watch(batchVisible, open => {
  if (open) batchScope.invalidate();
});

const subjectScope = createSubmitScope();
watch(subjectVisible, open => {
  if (open) subjectScope.invalidate();
});

const selectedAddScope = createSubmitScope();
watch(selectedAddVisible, open => {
  if (open) selectedAddScope.invalidate();
});

onBeforeUnmount(() => {
  tagRequests.invalidate();
  memberRequests.invalidate();
  batchScope.invalidate();
  subjectScope.invalidate();
  selectedAddScope.invalidate();
});
</script>

<style scoped>
.tab-panel {
  min-width: 0;
}

.filter-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-2);
  margin-bottom: var(--moox-space-3);
}

.filter-query {
  display: flex;
  flex: 0 0 auto;
  align-items: center;
  gap: var(--moox-space-2);
}

.tag-tabs {
  min-width: 0;
  margin-bottom: var(--moox-space-3);
}

.tag-tabs :deep(.arco-tabs-content) {
  display: none;
}

.status-select {
  width: 120px;
  flex: 0 0 120px;
}

.keyword-input {
  width: 280px;
  flex: 0 0 280px;
}

.filter-actions {
  margin-left: auto;
}

.mode-alert {
  margin-bottom: var(--moox-space-3);
}

.attributes-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 8px 24px;
  padding: 4px 36px 8px;
  color: var(--color-text-2);
}

.attributes-grid span {
  display: flex;
  gap: 8px;
}

.attributes-grid strong {
  color: var(--color-text-1);
}

.muted {
  color: var(--color-text-3);
}
</style>
