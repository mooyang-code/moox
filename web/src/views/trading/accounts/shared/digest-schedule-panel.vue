<template>
  <div>
    <a-alert v-if="digestError" type="warning" class="digest-alert" :show-icon="false">
      日报计划读取失败（{{ digestError }}），为防误覆盖已有计划与脱敏设置，当前禁止保存或删除。
      <template #action>
        <a-button size="mini" @click="loadDigest">重试</a-button>
      </template>
    </a-alert>
    <a-form :model="digestForm" layout="vertical" class="digest-form">
      <a-form-item label="启用计划">
        <a-switch v-model="digestForm.enabled" :disabled="Boolean(digestError) || loadingDigest || digestBusy" />
      </a-form-item>
      <a-form-item label="时区（IANA）" extra="例如 Asia/Shanghai、UTC、America/New_York">
        <a-select
          v-model="digestForm.timezone"
          allow-create
          allow-search
          :disabled="Boolean(digestError) || loadingDigest || digestBusy"
        >
          <a-option v-for="tz in DIGEST_TIMEZONES" :key="tz" :value="tz">{{ tz }}</a-option>
        </a-select>
      </a-form-item>
      <a-form-item label="每日发送时刻（HH:MM）" extra="24 小时制，例如 08:00">
        <a-input
          v-model="digestForm.send_time"
          placeholder="08:00"
          :max-length="5"
          :disabled="Boolean(digestError) || loadingDigest || digestBusy"
        />
      </a-form-item>
      <a-form-item label="金额脱敏" extra="开启后日报只推送收益率与回撤比例，隐藏权益与盈亏金额">
        <a-switch v-model="digestForm.redact_amount" :disabled="Boolean(digestError) || loadingDigest || digestBusy" />
      </a-form-item>
    </a-form>
    <div v-if="digestSchedule && !digestError" class="digest-status tx-muted">
      <span>最近成功日期：{{ digestSchedule.last_sent_date || "尚未发送" }}</span>
      <span v-if="digestSchedule.last_error" class="tx-bad"> · 最近失败：{{ digestSchedule.last_error }}</span>
    </div>
    <a-space wrap class="digest-actions">
      <a-button
        type="primary"
        size="small"
        :loading="savingDigest"
        :disabled="Boolean(digestError) || loadingDigest || digestBusy"
        @click="saveDigest"
      >
        {{ digestSchedule ? "保存计划" : "创建计划" }}
      </a-button>
      <a-tooltip content="计划配置有未保存的修改，请先保存后再试发" :disabled="!digestSchedule || !digestDirty">
        <a-button
          size="small"
          :disabled="Boolean(digestError) || loadingDigest || digestBusy || !digestSchedule || digestDirty"
          :loading="triggeringDigest"
          @click="runDigestNow"
        >
          立即试发
        </a-button>
      </a-tooltip>
      <a-button
        v-if="digestSchedule && !digestError"
        size="small"
        status="danger"
        :disabled="loadingDigest || digestBusy"
        :loading="deletingDigest"
        @click="confirmDeleteDigest"
      >
        删除计划
      </a-button>
    </a-space>
    <a-modal v-model:visible="digestPreviewVisible" title="资产日报试发结果" width="min(680px, 100vw)" :footer="false">
      <div v-if="digestPreview" class="digest-preview">
        <div class="digest-preview__summary">
          投递结果：成功 {{ digestPreview.succeeded ?? 0 }} / {{ digestPreview.attempted ?? 0 }} 个渠道
        </div>
        <ul v-if="digestPreview.results?.length" class="digest-preview__targets">
          <li v-for="item in digestPreview.results" :key="item.target_id">
            <span>{{ digestChannelLabel(item.target_type) }}（{{ item.target_id }}）</span>
            <span :class="item.success ? 'tx-muted' : 'tx-bad'">
              {{ item.success ? "发送成功" : `失败：${item.error_message || "未知错误"}` }}
            </span>
          </li>
        </ul>
        <div class="digest-preview__title">{{ digestPreview.title }}</div>
        <pre class="digest-preview__body">{{ digestPreview.markdown_body }}</pre>
      </div>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
// 资产日报计划的表单：组合详情的设置页签和标签列表共用，按范围（单个组合或单个标签）读写一条计划。
import { computed, onBeforeUnmount, reactive, ref, watch } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import { RequestError } from "@/api/http";
import { createSubmitScope } from "@/utils/submit-scope";
import { deleteDigestSchedule, listDigestSchedules, triggerDigestNow, upsertDigestSchedule } from "@/api/trade";
import type { DigestSchedule, TriggerDigestNowRsp } from "@/api/trade";
import { isValidSendTime } from "../detail/cashflows-model";

const props = defineProps<{
  scopeType: "LOGICAL_ACCOUNT" | "TAG";
  scopeId: string;
  // 提示文案里对范围的称呼，例如“本组合”“该标签”
  scopeLabel: string;
}>();
const emit = defineEmits<{ dirty: [value: boolean] }>();

// ---- 资产日报计划 ----
const DIGEST_TIMEZONES = ["Asia/Shanghai", "UTC", "Asia/Hong_Kong", "America/New_York", "Asia/Tokyo"] as const;
const DIGEST_CHANNEL_LABELS: Record<string, string> = {
  wecom: "企业微信",
  feishu: "飞书",
  dingtalk: "钉钉",
  webhook: "通用 Webhook"
};
function digestChannelLabel(type: string): string {
  return DIGEST_CHANNEL_LABELS[type] || type;
}

const digestSchedule = ref<DigestSchedule | null>(null);
const loadingDigest = ref(false);
const digestError = ref("");
const savingDigest = ref(false);
const deletingDigest = ref(false);
const triggeringDigest = ref(false);
const digestBusy = computed(() => savingDigest.value || deletingDigest.value || triggeringDigest.value);
const digestPreviewVisible = ref(false);
const digestPreview = ref<TriggerDigestNowRsp | null>(null);
const digestSubmitScope = createSubmitScope();
let digestModalSession = 0;
let activeConfirmModal: { close: () => void } | null = null;
function closeConfirmModal() {
  activeConfirmModal?.close();
  activeConfirmModal = null;
}
const digestForm = reactive({
  enabled: true,
  timezone: "Asia/Shanghai",
  send_time: "08:00",
  redact_amount: false
});
let digestSeq = 0;

const digestDirty = computed(() => {
  if (loadingDigest.value || digestError.value) return false;
  // 还没有计划时和表单的初始值比：填了没创建也算没保存
  const s = digestSchedule.value ?? { enabled: true, timezone: "", send_time: "", redact_amount: false };
  return (
    Boolean(s.enabled) !== digestForm.enabled ||
    (s.timezone || "Asia/Shanghai") !== (digestForm.timezone || "").trim() ||
    (s.send_time || "08:00") !== (digestForm.send_time || "").trim() ||
    Boolean(s.redact_amount) !== digestForm.redact_amount
  );
});

watch(digestDirty, value => emit("dirty", value));

async function loadDigest() {
  const seq = ++digestSeq;
  const scopeType = props.scopeType;
  const scopeId = props.scopeId;
  loadingDigest.value = true;
  digestError.value = "";
  try {
    const rsp = await listDigestSchedules();
    if (seq !== digestSeq) return;
    const matched = (rsp.schedules || []).find(item => item.scope_type === scopeType && item.scope_id === scopeId);
    digestSchedule.value = matched ?? null;
    if (matched) {
      digestForm.enabled = Boolean(matched.enabled);
      digestForm.timezone = matched.timezone || "Asia/Shanghai";
      digestForm.send_time = matched.send_time || "08:00";
      digestForm.redact_amount = Boolean(matched.redact_amount);
    } else {
      digestForm.enabled = true;
      digestForm.timezone = "Asia/Shanghai";
      digestForm.send_time = "08:00";
      digestForm.redact_amount = false;
    }
  } catch (error) {
    if (seq === digestSeq) {
      digestError.value = error instanceof Error ? error.message : "请稍后重试";
    }
  } finally {
    if (seq === digestSeq) loadingDigest.value = false;
  }
}

async function saveDigest() {
  if (digestError.value || loadingDigest.value || digestBusy.value) return;
  const sendTime = (digestForm.send_time || "").trim();
  const timezone = (digestForm.timezone || "").trim();
  if (!timezone) {
    Message.warning("请填写时区");
    return;
  }
  if (!isValidSendTime(sendTime)) {
    Message.warning("发送时刻需为 HH:MM 格式（00:00～23:59）");
    return;
  }
  const submission = digestSubmitScope.begin();
  savingDigest.value = true;
  try {
    const rsp = await upsertDigestSchedule({
      ...(digestSchedule.value?.schedule_id ? { schedule_id: digestSchedule.value.schedule_id } : {}),
      scope_type: props.scopeType,
      scope_id: props.scopeId,
      enabled: digestForm.enabled,
      timezone,
      send_time: sendTime,
      redact_amount: digestForm.redact_amount
    });
    if (!submission.isCurrent()) return;
    digestSchedule.value = rsp.schedule;
    digestForm.enabled = Boolean(rsp.schedule.enabled);
    digestForm.timezone = rsp.schedule.timezone || timezone;
    digestForm.send_time = rsp.schedule.send_time || sendTime;
    digestForm.redact_amount = Boolean(rsp.schedule.redact_amount);
    Message.success("资产日报计划已保存");
  } catch (error) {
    if (submission.isCurrent()) Message.error(error instanceof Error ? error.message : "保存日报计划失败");
  } finally {
    if (submission.isCurrent()) savingDigest.value = false;
  }
}

async function runDigestNow() {
  const scheduleId = digestSchedule.value?.schedule_id;
  if (!scheduleId || digestDirty.value || digestError.value || loadingDigest.value || digestBusy.value) return;
  const submission = digestSubmitScope.begin();
  triggeringDigest.value = true;
  try {
    const rsp = await triggerDigestNow(scheduleId);
    if (!submission.isCurrent()) return;
    digestPreview.value = rsp;
    digestPreviewVisible.value = true;
    await loadDigest();
  } catch (error) {
    if (!submission.isCurrent()) return;
    Message.error(error instanceof Error ? error.message : "试发资产日报失败");
    // 推送失败或无渠道时，后端响应体仍带有渲染好的正文与逐渠道失败原因，弹出预览方便排查。
    if (error instanceof RequestError && error.response) {
      const partial = error.response as Partial<TriggerDigestNowRsp>;
      if (partial.markdown_body || partial.results?.length) {
        digestPreview.value = {
          ret_info: partial.ret_info || { code: 1, msg: error.message },
          title: partial.title,
          markdown_body: partial.markdown_body,
          attempted: partial.attempted ?? 0,
          succeeded: partial.succeeded ?? 0,
          results: partial.results || []
        };
        digestPreviewVisible.value = true;
      }
    }
    await loadDigest();
  } finally {
    if (submission.isCurrent()) triggeringDigest.value = false;
  }
}

function confirmDeleteDigest() {
  const scheduleId = digestSchedule.value?.schedule_id;
  if (!scheduleId || digestError.value || loadingDigest.value || digestBusy.value) return;
  closeConfirmModal();
  const session = digestModalSession;
  let handle: { close: () => void } | null = null;
  handle = Modal.warning({
    title: "删除资产日报计划",
    content: `删除后不再定时发送${props.scopeLabel}的资产日报。是否继续？`,
    hideCancel: false,
    onClose: () => {
      if (activeConfirmModal === handle) activeConfirmModal = null;
    },
    onOk: () => {
      if (session !== digestModalSession) return;
      void handleDeleteDigest(scheduleId);
    }
  });
  activeConfirmModal = handle;
}

async function handleDeleteDigest(scheduleId: string) {
  if (digestBusy.value) return;
  const submission = digestSubmitScope.begin();
  deletingDigest.value = true;
  try {
    await deleteDigestSchedule(scheduleId);
    if (!submission.isCurrent()) return;
    Message.success("已删除资产日报计划");
    await loadDigest();
  } catch (error) {
    if (submission.isCurrent()) Message.error(error instanceof Error ? error.message : "删除日报计划失败");
  } finally {
    if (submission.isCurrent()) deletingDigest.value = false;
  }
}

watch(
  () => [props.scopeType, props.scopeId],
  () => {
    digestModalSession += 1;
    closeConfirmModal();
    digestSubmitScope.invalidate();
    savingDigest.value = false;
    deletingDigest.value = false;
    triggeringDigest.value = false;
    digestSchedule.value = null;
    digestPreviewVisible.value = false;
    digestPreview.value = null;
    void loadDigest();
  },
  { immediate: true }
);

onBeforeUnmount(() => {
  digestSeq += 1;
  digestModalSession += 1;
  closeConfirmModal();
  digestSubmitScope.invalidate();
});
</script>

<style scoped>
.digest-alert {
  margin-bottom: 10px;
}

.digest-form {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  column-gap: var(--moox-space-5);
}

.digest-status {
  margin-bottom: 10px;
  font-size: 12px;
}

.digest-actions {
  margin-top: 4px;
}

.digest-preview {
  display: grid;
  gap: 10px;
  font-size: 13px;
}

.digest-preview__summary {
  font-weight: 600;
}

.digest-preview__targets {
  margin: 0;
  padding-left: 18px;
}

.digest-preview__targets li {
  display: flex;
  justify-content: space-between;
  gap: 12px;
}

.digest-preview__title {
  font-weight: 600;
}

.digest-preview__body {
  margin: 0;
  padding: 10px 12px;
  border-radius: 4px;
  background: var(--color-fill-1);
  font-size: 12px;
  white-space: pre-wrap;
  word-break: break-word;
}
</style>
