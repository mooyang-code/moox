<template>
  <a-modal
    :visible="visible"
    title="管理标签"
    width="min(920px, 100vw)"
    :footer="false"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <div class="head">
      <p class="tx-muted">把几个组合归成一组，看合计净值，也可以按标签发资产日报。同一标签里的组合要在同一环境、用同一结算币。</p>
      <a-button type="primary" size="small" @click="openCreate">新建标签</a-button>
    </div>
    <a-table :bordered="{ cell: true }" size="small" row-key="tag_id" :data="envTags" :pagination="false" :scroll="{ x: 760 }">
      <template #columns>
        <a-table-column title="标签" :width="170">
          <template #cell="{ record }">
            <strong>{{ record.name }}</strong>
            <div v-if="record.description" class="tx-muted sub">{{ record.description }}</div>
          </template>
        </a-table-column>
        <a-table-column title="成员组合">
          <template #cell="{ record }">
            <span v-if="record.logical_account_ids?.length">{{ memberNamesText(record.logical_account_ids) }}</span>
            <span v-else class="tx-muted">还没有成员</span>
          </template>
        </a-table-column>
        <a-table-column title="合计权益" :width="160" align="right">
          <template #cell="{ record }">
            <span class="tx-num">{{ fmtMoney(tagEquity(record)) }}</span>
            <span v-if="tagEquity(record) !== null && record.settlement_asset" class="tx-muted tx-unit">{{
              record.settlement_asset
            }}</span>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="190">
          <template #cell="{ record }">
            <a-space :size="0">
              <a-button size="mini" type="text" @click="openEdit(record)">编辑</a-button>
              <a-button size="mini" type="text" @click="digestTag = record">日报</a-button>
              <a-button size="mini" type="text" :disabled="!record.logical_account_ids?.length" @click="emit('compare', record)">
                对比
              </a-button>
              <a-button
                size="mini"
                type="text"
                status="danger"
                :loading="deletingTagIds.has(record.tag_id)"
                @click="confirmDelete(record)"
              >
                删除
              </a-button>
            </a-space>
          </template>
        </a-table-column>
      </template>
      <template #empty>当前环境还没有标签，点右上角「新建标签」创建</template>
    </a-table>
    <p class="tx-muted foot">删除标签不影响组合本身，该标签的日报计划会一并删除。</p>
  </a-modal>

  <!-- 新建 / 编辑标签 -->
  <a-modal
    v-model:visible="formVisible"
    unmount-on-close
    :title="editingTag ? '编辑标签' : '新建标签'"
    :ok-loading="saving"
    :ok-button-props="{ disabled: !tagForm.name.trim() || Boolean(duplicateNameWarning) || Boolean(homogeneityWarning) }"
    @before-ok="submit"
  >
    <a-form :model="tagForm" layout="vertical">
      <a-form-item
        label="标签名称"
        required
        :validate-status="duplicateNameWarning ? 'error' : undefined"
        :help="duplicateNameWarning || undefined"
      >
        <a-input v-model="tagForm.name" :max-length="64" placeholder="例如：趋势组、套利组" />
      </a-form-item>
      <a-form-item label="说明">
        <a-input v-model="tagForm.description" :max-length="200" placeholder="选填" />
      </a-form-item>
      <a-form-item label="成员组合" extra="所选组合要在同一环境、用同一结算币">
        <a-select v-model="tagForm.memberIds" multiple allow-clear placeholder="可以先建空标签，之后再加组合">
          <a-option
            v-for="logical in envLogicals"
            :key="logical.logical_account_id"
            :value="logical.logical_account_id"
            :label="`${logical.name}（${logical.settlement_asset}）`"
          />
        </a-select>
      </a-form-item>
      <a-alert v-if="homogeneityWarning" type="error" :show-icon="false">{{ homogeneityWarning }}</a-alert>
    </a-form>
  </a-modal>

  <!-- 标签的资产日报计划 -->
  <a-modal
    :visible="Boolean(digestTag)"
    :title="`标签「${digestTag?.name ?? ''}」的资产日报`"
    width="min(640px, 100vw)"
    :footer="false"
    unmount-on-close
    @cancel="digestTag = null"
  >
    <p class="tx-muted digest-hint">每天按时区推送这个标签里各组合合计的净值、收益率、回撤与集中度摘要</p>
    <DigestSchedulePanel v-if="digestTag" scope-type="TAG" :scope-id="digestTag.tag_id" scope-label="该标签" />
  </a-modal>
</template>

<script setup lang="ts">
// 标签管理：新建、编辑成员、日报、删除都在这里；从组合列表的“管理标签”打开。
// 标签不再选颜色：颜色只在对比图里有用，由图自动分配。
import { computed, onBeforeUnmount, reactive, ref, watch } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import {
  createPortfolioTag,
  deletePortfolioTag,
  setPortfolioTagMembers,
  updatePortfolioTag,
  type LogicalAccount,
  type PortfolioTag
} from "@/api/trade";
import { logicalInEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { createSubmitScope } from "@/utils/submit-scope";
import { tagsForEnvironment } from "./account-list";
import { fmtMoney } from "./shared/format";
import { parseOptionalNumber } from "./shared/performance-model";
import DigestSchedulePanel from "./shared/digest-schedule-panel.vue";
import { checkTagMemberHomogeneity } from "./tag-compare-model";

const props = defineProps<{
  visible: boolean;
  env: Environment;
  tags: PortfolioTag[];
  logicals: LogicalAccount[];
}>();

const emit = defineEmits<{
  (event: "update:visible", value: boolean): void;
  (event: "changed"): void;
  (event: "compare", tag: PortfolioTag): void;
}>();

const envLogicals = computed(() => props.logicals.filter(item => logicalInEnvironment(item, props.env)));
const envTags = computed(() => tagsForEnvironment(props.tags, props.env, true));
const logicalById = computed(() => new Map(props.logicals.map(item => [item.logical_account_id, item])));

function memberNamesText(ids: readonly string[]): string {
  return ids.map(id => logicalById.value.get(id)?.name || id).join("、");
}

/** 成员组合的权益合计；任一成员还没同步出权益时为空，不按 0 算。 */
function tagEquity(tag: PortfolioTag): number | null {
  const ids = tag.logical_account_ids || [];
  if (!ids.length) return null;
  let sum = 0;
  for (const id of ids) {
    const value = parseOptionalNumber(logicalById.value.get(id)?.total_equity);
    if (value === null) return null;
    sum += value;
  }
  return sum;
}

// ---- 新建 / 编辑 ----
const formVisible = ref(false);
const editingTag = ref<PortfolioTag | null>(null);
const saving = ref(false);
const submitScope = createSubmitScope();
const tagForm = reactive({ name: "", description: "", memberIds: [] as string[] });
const duplicateNameWarning = computed(() => {
  const trimmed = tagForm.name.trim();
  if (!trimmed) return "";
  const dup = props.tags.find(
    tag => tag.tag_id !== editingTag.value?.tag_id && tag.name.trim().toLowerCase() === trimmed.toLowerCase()
  );
  return dup ? `已经有同名标签「${dup.name}」` : "";
});
const homogeneityWarning = computed(() => checkTagMemberHomogeneity(tagForm.memberIds, props.logicals));

watch(formVisible, value => {
  if (!value) {
    submitScope.invalidate();
    saving.value = false;
  }
});

function openCreate() {
  editingTag.value = null;
  tagForm.name = "";
  tagForm.description = "";
  tagForm.memberIds = [];
  formVisible.value = true;
}

function openEdit(tag: PortfolioTag) {
  editingTag.value = tag;
  tagForm.name = tag.name;
  tagForm.description = tag.description || "";
  tagForm.memberIds = [...(tag.logical_account_ids || [])];
  formVisible.value = true;
}

async function submit(): Promise<boolean> {
  const name = tagForm.name.trim();
  if (!name || duplicateNameWarning.value || homogeneityWarning.value) return false;
  const submission = submitScope.begin();
  saving.value = true;
  let metadataUpdated = false;
  try {
    if (editingTag.value) {
      const tagId = editingTag.value.tag_id;
      await updatePortfolioTag({ tag_id: tagId, name, description: tagForm.description.trim() });
      if (!submission.isCurrent()) return false;
      metadataUpdated = true;
      const prevIds = [...(editingTag.value.logical_account_ids || [])].sort().join(",");
      const nextIds = [...tagForm.memberIds].sort().join(",");
      if (prevIds !== nextIds) {
        await setPortfolioTagMembers({ tag_id: tagId, logical_account_ids: [...tagForm.memberIds] });
        if (!submission.isCurrent()) return false;
      }
      Message.success("标签已保存");
    } else {
      await createPortfolioTag({ name, description: tagForm.description.trim(), logical_account_ids: [...tagForm.memberIds] });
      if (!submission.isCurrent()) return false;
      Message.success("已新建标签");
    }
    emit("changed");
    return true;
  } catch (error) {
    // 名称说明已经存上、成员没存上时也刷新列表，页面和后端保持一致
    if (metadataUpdated) emit("changed");
    if (submission.isCurrent()) Message.error(error instanceof Error ? error.message : "保存标签失败");
    return false;
  } finally {
    if (submission.isCurrent()) saving.value = false;
  }
}

// ---- 删除与日报 ----
const deletingTagIds = ref<Set<string>>(new Set());
const digestTag = ref<PortfolioTag | null>(null);
let session = 0;
let activeConfirm: { close: () => void } | null = null;

function setDeleting(tagId: string, busy: boolean) {
  const next = new Set(deletingTagIds.value);
  if (busy) next.add(tagId);
  else next.delete(tagId);
  deletingTagIds.value = next;
}

function confirmDelete(tag: PortfolioTag) {
  if (deletingTagIds.value.has(tag.tag_id)) return;
  activeConfirm?.close();
  const current = session;
  const handle = Modal.warning({
    title: `删除标签「${tag.name}」`,
    content: "删除标签不影响组合本身和历史数据；这个标签的资产日报计划会一并删除。是否继续？",
    hideCancel: false,
    onClose: () => {
      if (activeConfirm === handle) activeConfirm = null;
    },
    onOk: () => {
      if (current === session) void remove(tag, current);
    }
  });
  activeConfirm = handle;
}

async function remove(tag: PortfolioTag, current: number) {
  setDeleting(tag.tag_id, true);
  try {
    await deletePortfolioTag(tag.tag_id);
    if (current !== session) return;
    Message.success("已删除标签");
    emit("changed");
  } catch (error) {
    if (current === session) Message.error(error instanceof Error ? error.message : "删除标签失败");
  } finally {
    if (current === session) setDeleting(tag.tag_id, false);
  }
}

watch(
  () => props.env,
  () => {
    session += 1;
    digestTag.value = null;
    activeConfirm?.close();
    deletingTagIds.value = new Set();
  }
);

onBeforeUnmount(() => {
  session += 1;
  activeConfirm?.close();
  submitScope.invalidate();
});
</script>

<style scoped>
.head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  margin-bottom: 12px;
}

.head p {
  flex: 1 1 360px;
  margin: 0;
  font-size: 13px;
}

.sub {
  font-size: 12px;
}

.foot {
  margin: 10px 0 0;
  font-size: 12px;
}

.digest-hint {
  margin: 0 0 12px;
  font-size: 12px;
}
</style>
