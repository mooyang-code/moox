<template>
  <div class="panel">
    <a-alert v-if="loadError" type="error" :show-icon="false">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-spin :loading="loading" class="panel-body">
      <div class="columns">
        <SectionBlock title="触发规则" class="rules-column">
          <template #sub><InfoTip :text="rulesTip" /></template>
          <RuleSettingsForm
            v-model:drafts="drafts"
            :override-scope="Boolean(logicalAccountId)"
            :defaults="defaults"
            :asset="asset"
            :margin-note="marginNote"
            :hide-margin="stockOnly"
            :disabled="saving || Boolean(loadError)"
          />
        </SectionBlock>
        <SectionBlock title="下单前上限" class="limits-column">
          <template #sub><InfoTip :text="limitsTip" /></template>
          <LimitSettingsForm
            v-model:draft="limitDraft"
            :override-scope="Boolean(logicalAccountId)"
            :defaults="defaultLimits"
            :asset="asset"
            :stock-only="stockOnly"
            :disabled="saving || Boolean(loadError)"
          />
        </SectionBlock>
      </div>
    </a-spin>
    <a-alert v-if="warnTransfer" type="warning" :show-icon="false">{{ transferWarning }}</a-alert>
    <a-alert v-if="hasRestricted" type="info" :show-icon="false">
      {{
        logicalAccountId ? "这个组合" : "有组合"
      }}正在限制开仓：改设置不会解除限制，也不会升级已触发记录的动作；需要清仓请手动操作。
    </a-alert>
    <div class="panel-actions">
      <a-button type="primary" :loading="saving" :disabled="loading || Boolean(loadError)" @click="save">保存</a-button>
      <span class="tx-muted panel-note">{{
        logicalAccountId ? "没勾选、留空的项跟随空间默认" : "对本空间使用默认的组合生效（含实盘）"
      }}</span>
    </div>

    <a-modal
      v-model:visible="confirmVisible"
      :title="pending.triggers.length ? '保存后会马上触发' : '关闭保证金保护'"
      ok-text="仍然保存"
      :ok-loading="saving"
      :on-before-ok="confirmSave"
    >
      <template v-if="pending.triggers.length">
        <p class="dialog-text">下面这些组合现在就已经达到新上限，保存后下一轮检查就会触发：</p>
        <ul class="trigger-list">
          <li v-for="item in pending.triggers" :key="`${item.name}-${item.rule}`">
            {{ item.name }}：{{ riskRuleLabels[item.rule] }} {{ fmtRiskValue(item.rule, item.current, item.asset) }}（{{
              isMarginRule(item.rule) ? "阈值" : "上限"
            }}
            {{ fmtRiskLimit(item.rule, item.limit, item.asset) }}），{{ riskActionLabels[item.action] || item.action }}
          </li>
        </ul>
      </template>
      <p v-if="pending.unprotected.length" class="dialog-text">
        下面这些实盘组合保存后不再按保证金率自动限制开仓或减仓，保证金不足时可能爆仓：{{ pending.unprotected.join("、") }}。
      </p>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import {
  getRiskSettings,
  listRiskStatus,
  updateRiskSettings,
  type RiskLimits,
  type RiskRule,
  type RiskStatus
} from "@/api/trade";
import InfoTip from "@/components/info-tip/index.vue";
import { useUnsavedGuard } from "@/hooks/useUnsavedGuard";
import { createLatestRequestGuard } from "@/utils/latest-request";
import SectionBlock from "../accounts/shared/section-block.vue";
import LimitSettingsForm from "./limit-settings-form.vue";
import { limitDraftOf, limitsOfDraft, type LimitDraft } from "./limit-model";
import RuleSettingsForm from "./rule-settings-form.vue";
import {
  draftsOf,
  fmtRiskLimit,
  fmtRiskValue,
  immediateTriggers,
  isMarginRule,
  marginProtectionLoss,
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
  /** 股票组合只有一组每小时上限，不显示保证金规则和账户杠杆 */
  stockOnly?: boolean;
}>();
const emit = defineEmits<{ saved: [] }>();

interface Pending {
  rules: RiskRule[];
  limits: RiskLimits;
  triggers: ImmediateTrigger[];
  unprotected: string[];
}

const drafts = ref<RuleDraft[]>(draftsOf([]));
const limitDraft = ref<LimitDraft>(limitDraftOf());
/** 空间默认的生效规则（含内置默认）与下单前上限，跟随默认时显示 */
const defaults = ref<RiskRule[]>([]);
const defaultLimits = ref<RiskLimits>({});
const statuses = ref<RiskStatus[]>([]);
const loading = ref(false);
const saving = ref(false);
const loadError = ref("");
const confirmVisible = ref(false);
const pending = ref<Pending>({ rules: [], limits: {}, triggers: [], unprotected: [] });
const requests = createLatestRequestGuard();

/** 最近一次读到（或保存后重读）的设置，用来判断有没有改动没保存。 */
const saved = ref("");
useUnsavedGuard(() => Boolean(saved.value) && saved.value !== JSON.stringify([drafts.value, limitDraft.value]), {
  leave: "风控设置有改动没保存，确认离开？"
});

const statusQuery = () => (props.logicalAccountId ? { logical_account_id: props.logicalAccountId } : {});

async function load() {
  const request = requests.begin();
  loading.value = true;
  loadError.value = "";
  try {
    const scopeId = props.logicalAccountId;
    const [settingsRsp, spaceRsp, statusRsp] = await Promise.all([
      getRiskSettings(scopeId),
      scopeId ? getRiskSettings() : undefined,
      listRiskStatus(statusQuery())
    ]);
    if (!request.isLatest()) return;
    const settings = settingsRsp.settings || {};
    const space = (spaceRsp ?? settingsRsp).settings || {};
    defaults.value = space.effective || [];
    defaultLimits.value = space.default_limits || {};
    // 空间默认按生效值填（含内置默认开启的保证金规则），组合单独设置只填组合写了的
    drafts.value = draftsOf(scopeId ? settings.overrides : settings.effective);
    limitDraft.value = limitDraftOf(scopeId ? settings.override_limits : settings.default_limits);
    statuses.value = statusRsp.statuses || [];
    saved.value = JSON.stringify([drafts.value, limitDraft.value]);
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

const rulesTip = computed(
  () => "亏损规则连续两个权益点超过上限才触发，最坏约 3 分钟后动作。" + (props.stockOnly ? "" : "保证金率每分钟判断一次。")
);
const limitsTip = computed(
  () =>
    "超过权重上限时整份策略目标被拒绝（只减仓的目标照常执行）。不设置时只按硬上限拦异常数据：单标的 10 倍、" +
    (props.stockOnly ? "总敞口" : "总敞口和杠杆") +
    " 20 倍。" +
    (props.logicalAccountId ? "组合自己填的上限按项覆盖空间默认。" : "")
);

const marginNote = computed(() => {
  if (!props.logicalAccountId) return "";
  const status = statuses.value[0];
  return status && !status.margin_applicable
    ? "这个组合不在保证金率风控范围内（只判断生产环境实盘的永续账户），设置暂不起作用"
    : "";
});

/** 实盘组合的亏损规则选了“暂停并清仓”时的提醒，随表单即时更新。 */
const warnTransfer = computed(() => {
  const { rules, error } = rulesOfDrafts(drafts.value, Boolean(props.logicalAccountId));
  return !error && needsTransferWarning(statuses.value, rules, defaults.value, props.logicalAccountId);
});

async function save() {
  const { rules, error } = rulesOfDrafts(drafts.value, Boolean(props.logicalAccountId));
  const { limits, error: limitError } = limitsOfDraft(limitDraft.value, props.stockOnly);
  if (error || limitError) {
    Message.warning(error || limitError || "");
    return;
  }
  saving.value = true;
  try {
    // 按保存前最新的值判断会不会马上触发
    statuses.value = (await listRiskStatus(statusQuery())).statuses || [];
    const triggers = immediateTriggers(statuses.value, rules, defaults.value, props.logicalAccountId);
    const unprotected = marginProtectionLoss(statuses.value, rules, defaults.value, props.logicalAccountId);
    if (triggers.length || unprotected.length) {
      pending.value = { rules, limits, triggers, unprotected };
      confirmVisible.value = true;
      return;
    }
    await submit(rules, limits);
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "保存失败");
  } finally {
    saving.value = false;
  }
}

async function submit(rules: RiskRule[], limits: RiskLimits) {
  await updateRiskSettings({
    ...(props.logicalAccountId ? { logical_account_id: props.logicalAccountId } : {}),
    rules,
    limits
  });
  Message.success("风控设置已保存");
  emit("saved");
  await load();
}

async function confirmSave() {
  saving.value = true;
  try {
    await submit(pending.value.rules, pending.value.limits);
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

.columns {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  gap: var(--moox-space-3);
}

.rules-column {
  flex: 3 1 660px;
  min-width: 0;
}

.limits-column {
  flex: 1 1 320px;
  min-width: 0;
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
  margin: 0 0 var(--moox-space-3);
  padding-left: 18px;
}
</style>
