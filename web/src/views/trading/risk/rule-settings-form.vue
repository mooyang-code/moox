<template>
  <div class="rules">
    <div v-for="(draft, index) in drafts" :key="draft.rule" class="rule">
      <div class="rule-name">
        <strong>{{ riskRuleLabels[draft.rule] }}</strong>
        <div class="tx-muted rule-hint">{{ hints[draft.rule] }}</div>
      </div>
      <a-radio-group
        v-if="overrideScope"
        :model-value="draft.follow ? 'follow' : 'own'"
        type="button"
        size="small"
        :disabled="disabled"
        @update:model-value="(value: string | number | boolean) => patch(index, { follow: value === 'follow' })"
      >
        <a-radio value="follow">跟随默认</a-radio>
        <a-radio value="own">单独设置</a-radio>
      </a-radio-group>
      <div v-if="overrideScope && draft.follow" class="tx-muted follow-text">{{ followText(draft.rule) }}</div>
      <template v-else>
        <a-switch
          :model-value="draft.enabled"
          :disabled="disabled"
          :aria-label="`开启${riskRuleLabels[draft.rule]}`"
          @update:model-value="(value: string | number | boolean) => toggle(index, Boolean(value))"
        />
        <a-input
          :model-value="draft.limit"
          class="limit"
          :disabled="disabled"
          :placeholder="isRatioRule(draft.rule) ? '上限' : '金额上限'"
          :input-attrs="{ 'aria-label': `${riskRuleLabels[draft.rule]}上限` }"
          @update:model-value="(value: string) => patch(index, { limit: value })"
        >
          <template #suffix>{{ isRatioRule(draft.rule) ? "%" : asset || "结算币" }}</template>
        </a-input>
        <a-select
          :model-value="draft.action || undefined"
          :style="{ width: '160px' }"
          :disabled="disabled"
          placeholder="触发后的动作"
          :aria-label="`${riskRuleLabels[draft.rule]}触发后的动作`"
          @update:model-value="(value: unknown) => patch(index, { action: value as RiskAction })"
        >
          <a-option v-for="(label, value) in riskActionLabels" :key="value" :value="value">{{ label }}</a-option>
        </a-select>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import type { RiskAction, RiskRule } from "@/api/trade";
import { fmtRiskLimit, isRatioRule, riskActionLabels, riskRuleLabels, withSuggestion, type RuleDraft } from "./risk-model";

const props = defineProps<{
  drafts: RuleDraft[];
  /** 组合单独设置：每条规则可选跟随默认 */
  overrideScope?: boolean;
  /** 空间默认的设置，跟随默认时显示 */
  defaults?: RiskRule[];
  /** 金额规则的单位：组合结算币 */
  asset?: string;
  disabled?: boolean;
}>();
const emit = defineEmits<{ "update:drafts": [value: RuleDraft[]] }>();

const hints: Record<string, string> = {
  daily_loss_ratio: "当日起点到现在亏掉的比例",
  daily_loss_amount: "当日起点到现在亏掉的金额",
  drawdown: "从最高净值回落的比例"
};

function patch(index: number, value: Partial<RuleDraft>) {
  emit(
    "update:drafts",
    props.drafts.map((draft, position) => (position === index ? { ...draft, ...value } : draft))
  );
}

function toggle(index: number, enabled: boolean) {
  emit(
    "update:drafts",
    props.drafts.map((draft, position) => (position === index ? withSuggestion({ ...draft, enabled }) : draft))
  );
}

function followText(rule: string): string {
  const found = props.defaults?.find(item => item.rule === rule);
  if (!found?.enabled) return "默认关闭";
  return `默认：上限 ${fmtRiskLimit(rule, found.limit, props.asset || "")} · ${riskActionLabels[found.action || ""] || ""}`;
}
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped>
.rules {
  display: grid;
  gap: var(--moox-space-3);
}

.rule {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-3);
}

.rule-name {
  width: 190px;
}

.rule-hint {
  font-size: 12px;
}

.follow-text {
  font-size: 13px;
}

.limit {
  width: 180px;
}
</style>
