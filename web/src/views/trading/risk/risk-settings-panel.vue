<template>
  <div class="panel">
    <a-alert v-if="loadError" type="error" :show-icon="false">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-spin :loading="loading" class="panel-body">
      <RuleSettingsForm
        v-model:drafts="drafts"
        :override-scope="Boolean(logicalAccountId)"
        :defaults="defaults"
        :asset="asset"
        :disabled="saving || Boolean(loadError)"
      />
    </a-spin>
    <a-alert v-if="warnTransfer" type="warning" :show-icon="false">{{ transferWarning }}</a-alert>
    <a-alert v-if="hasRestricted" type="info" :show-icon="false">
      {{ logicalAccountId ? "这个组合" : "有组合" }}正在限制开仓：改设置不会解除限制，也不会补做清仓；需要清仓请自行操作。
    </a-alert>
    <div class="panel-actions">
      <a-button type="primary" :loading="saving" :disabled="loading || Boolean(loadError)" @click="save">保存</a-button>
      <span class="tx-muted panel-note">
        {{
          logicalAccountId ? "单独设置按规则整条覆盖空间默认。" : "对本空间所有没单独设置的组合生效（模拟盘、测试网、实盘相同）。"
        }}
        每分钟检查一次，连续两个权益点超过上限才触发，最坏约 3 分钟后动作。
      </span>
    </div>

    <a-modal
      v-model:visible="confirmVisible"
      title="保存后会马上触发"
      ok-text="仍然保存"
      :ok-loading="saving"
      :on-before-ok="confirmSave"
    >
      <p class="dialog-text">下面这些组合当前读数已经达到新上限，保存后下一轮检查就会触发：</p>
      <ul class="trigger-list">
        <li v-for="item in pending.triggers" :key="`${item.name}-${item.rule}`">
          {{ item.name }}：{{ riskRuleLabels[item.rule] }} {{ fmtRiskValue(item.rule, item.current, item.asset) }}（上限
          {{ fmtRiskLimit(item.rule, item.limit, item.asset) }}），{{ riskActionLabels[item.action] || item.action }}
        </li>
      </ul>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import { getRiskSettings, listRiskStatus, updateRiskSettings, type RiskRule, type RiskStatus } from "@/api/trade";
import { createLatestRequestGuard } from "@/utils/latest-request";
import RuleSettingsForm from "./rule-settings-form.vue";
import {
  draftsOf,
  fmtRiskLimit,
  fmtRiskValue,
  immediateTriggers,
  needsTransferWarning,
  riskActionLabels,
  riskRuleLabels,
  rulesOfDrafts,
  transferWarning,
  type ImmediateTrigger,
  type RuleDraft
} from "./risk-model";

const props = defineProps<{
  /** 组合单独设置时给组合编号；空间默认不给 */
  logicalAccountId?: string;
  asset?: string;
}>();
const emit = defineEmits<{ saved: [] }>();

const drafts = ref<RuleDraft[]>(draftsOf([]));
const defaults = ref<RiskRule[]>([]);
const statuses = ref<RiskStatus[]>([]);
const loading = ref(false);
const saving = ref(false);
const loadError = ref("");
const confirmVisible = ref(false);
const pending = ref<{ rules: RiskRule[]; triggers: ImmediateTrigger[] }>({ rules: [], triggers: [] });
const requests = createLatestRequestGuard();

const statusQuery = () => (props.logicalAccountId ? { logical_account_id: props.logicalAccountId } : {});

async function load() {
  const request = requests.begin();
  loading.value = true;
  loadError.value = "";
  try {
    const [settingsRsp, statusRsp] = await Promise.all([getRiskSettings(props.logicalAccountId), listRiskStatus(statusQuery())]);
    if (!request.isLatest()) return;
    const settings = settingsRsp.settings || {};
    defaults.value = settings.defaults || [];
    drafts.value = draftsOf(props.logicalAccountId ? settings.overrides : settings.defaults);
    statuses.value = statusRsp.statuses || [];
  } catch (cause) {
    if (request.isLatest()) loadError.value = cause instanceof Error ? cause.message : "风控设置读取失败";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

watch(
  () => props.logicalAccountId,
  () => {
    confirmVisible.value = false;
    void load();
  },
  { immediate: true }
);

const hasRestricted = computed(() => statuses.value.some(status => status.restricted));

/** 实盘组合选了“暂停并清仓”时的提醒，随表单即时更新。 */
const warnTransfer = computed(() => {
  const { rules, error } = rulesOfDrafts(drafts.value, Boolean(props.logicalAccountId));
  return !error && needsTransferWarning(statuses.value, rules, defaults.value, props.logicalAccountId);
});

async function save() {
  const { rules, error } = rulesOfDrafts(drafts.value, Boolean(props.logicalAccountId));
  if (error) {
    Message.warning(error);
    return;
  }
  saving.value = true;
  try {
    // 按保存前最新的读数判断会不会马上触发
    statuses.value = (await listRiskStatus(statusQuery())).statuses || [];
    const triggers = immediateTriggers(statuses.value, rules, defaults.value, props.logicalAccountId);
    if (triggers.length) {
      pending.value = { rules, triggers };
      confirmVisible.value = true;
      return;
    }
    await submit(rules);
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "保存失败");
  } finally {
    saving.value = false;
  }
}

async function submit(rules: RiskRule[]) {
  await updateRiskSettings({
    ...(props.logicalAccountId ? { logical_account_id: props.logicalAccountId } : {}),
    rules
  });
  Message.success("风控设置已保存");
  emit("saved");
  await load();
}

async function confirmSave() {
  saving.value = true;
  try {
    await submit(pending.value.rules);
    return true;
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "保存失败");
    return false;
  } finally {
    saving.value = false;
  }
}

defineExpose({ reload: load });
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped>
.panel {
  display: grid;
  gap: var(--moox-space-3);
}

.panel-body {
  display: block;
}

.panel-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-3);
}

.panel-note {
  font-size: 12px;
}

.dialog-text {
  margin: 0 0 var(--moox-space-2);
}

.trigger-list {
  margin: 0;
  padding-left: 18px;
}
</style>
