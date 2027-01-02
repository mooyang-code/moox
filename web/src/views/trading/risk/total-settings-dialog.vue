<template>
  <a-modal
    :visible="visible"
    :title="`全部组合设置（${label} · ${settlementAsset}）`"
    :width="760"
    :ok-text="triggers.length ? '仍然保存' : '保存'"
    :ok-loading="saving"
    :ok-button-props="{ disabled: loading || Boolean(loadError) }"
    :on-before-ok="save"
    @cancel="close"
  >
    <a-alert v-if="loadError" type="error" :show-icon="false" class="block">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-spin :loading="loading" class="body">
      <RuleSettingsForm v-model:drafts="drafts" :asset="settlementAsset" :disabled="saving || Boolean(loadError)" />
    </a-spin>
    <a-alert v-if="warnTransfer" type="warning" :show-icon="false" class="block">{{ transferWarning }}</a-alert>
    <a-alert v-if="restricted" type="info" :show-icon="false" class="block">
      这个分桶（{{ label }} ·
      {{ settlementAsset }}）正在限制开仓：改设置不会解除限制，也不会升级已触发记录的动作；需要清仓请手动操作。
    </a-alert>
    <a-alert v-if="triggers.length" type="warning" :show-icon="false" class="block">
      现在就已经达到新上限，保存后下一轮检查就会触发：
      <div v-for="item in triggers" :key="item.rule">
        {{ riskRuleLabels[item.rule] }} {{ fmtRiskValue(item.rule, item.current, item.asset) }}（上限
        {{ fmtRiskLimit(item.rule, item.limit, item.asset) }}），{{ riskActionLabels[item.action] || item.action }}
      </div>
    </a-alert>
  </a-modal>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import {
  AccountEnvironment,
  getTotalRiskSettings,
  listTotalRiskStatus,
  updateTotalRiskSettings,
  type RiskRule
} from "@/api/trade";
import { environmentLabel, logicalEnvironment } from "@/components/trade-confirm/environment";
import { createLatestRequestGuard } from "@/utils/latest-request";
import RuleSettingsForm from "./rule-settings-form.vue";
import {
  fmtRiskLimit,
  fmtRiskValue,
  riskActionLabels,
  riskRuleLabels,
  rulesOfDrafts,
  totalDraftsOf,
  totalImmediateTriggers,
  transferWarning,
  type ImmediateTrigger,
  type RuleDraft
} from "./risk-model";

const props = defineProps<{ visible: boolean; environment: AccountEnvironment; settlementAsset: string; restricted?: boolean }>();
const emit = defineEmits<{ "update:visible": [value: boolean]; saved: [] }>();

const label = computed(() => environmentLabel(logicalEnvironment({ environment: props.environment })));
const drafts = ref<RuleDraft[]>(totalDraftsOf([]));
const triggers = ref<ImmediateTrigger[]>([]);
const loading = ref(false);
const saving = ref(false);
const loadError = ref("");
const requests = createLatestRequestGuard();

async function load() {
  if (!props.settlementAsset) return;
  const request = requests.begin();
  loading.value = true;
  loadError.value = "";
  try {
    const rsp = await getTotalRiskSettings(props.environment, props.settlementAsset);
    if (!request.isLatest()) return;
    drafts.value = totalDraftsOf(rsp.settings?.rules);
  } catch (cause) {
    if (request.isLatest()) loadError.value = cause instanceof Error ? cause.message : "风控设置读取失败";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

watch(
  () => [props.visible, props.environment, props.settlementAsset] as const,
  ([visible]) => {
    resetConfirm();
    if (visible) void load();
    else requests.invalidate();
  },
  { immediate: true }
);

function resetConfirm() {
  triggers.value = [];
}

// 改过表单就按新内容重新确认。
watch(drafts, resetConfirm, { deep: true });

/** 实盘亏损规则选了“暂停并清仓”时的提醒。 */
const warnTransfer = computed(
  () =>
    props.environment === AccountEnvironment.PRODUCTION &&
    drafts.value.some(draft => draft.enabled && draft.action === "PAUSE_FLATTEN")
);

async function save(): Promise<boolean> {
  const { rules, error } = rulesOfDrafts(drafts.value, false);
  if (error) {
    Message.warning(error);
    return false;
  }
  saving.value = true;
  try {
    if (!triggers.value.length && (await needsConfirm(rules))) return false;
    await updateTotalRiskSettings({
      environment: props.environment,
      settlement_asset: props.settlementAsset,
      rules
    });
    Message.success("全部组合风控设置已保存");
    emit("saved");
    close();
    return true;
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "保存失败");
    return false;
  } finally {
    saving.value = false;
  }
}

/** 按保存前最新的值判断会不会马上触发；会时先提示，再点一次保存。 */
async function needsConfirm(rules: RiskRule[]): Promise<boolean> {
  const rsp = await listTotalRiskStatus({ environment: props.environment, settlement_asset: props.settlementAsset });
  const status = (rsp.statuses || []).find(
    item => item.environment === props.environment && item.settlement_asset === props.settlementAsset
  );
  triggers.value = totalImmediateTriggers(status, rules);
  return triggers.value.length > 0;
}

function close() {
  emit("update:visible", false);
}
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped>
.body {
  display: block;
}

.block {
  margin-top: var(--moox-space-3);
}
</style>
