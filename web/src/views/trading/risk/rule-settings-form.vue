<template>
  <div class="rules">
    <template v-for="(draft, index) in drafts" :key="draft.rule">
      <div v-if="draft.rule === 'margin_ratio' && !hideMargin" class="group-head">
        <strong>保证金率</strong>
        <span class="tx-muted rule-hint">{{ marginNote || "按账户快照判断，只对实盘账户生效" }}</span>
      </div>
      <div v-if="!(hideMargin && isMarginRule(draft.rule))" class="rule">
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
            :placeholder="placeholderOf(draft.rule)"
            :input-attrs="{ 'aria-label': `${riskRuleLabels[draft.rule]}${isMarginRule(draft.rule) ? '阈值' : '上限'}` }"
            @update:model-value="(value: string) => patch(index, { limit: value })"
          >
            <template v-if="!isMarginRule(draft.rule)" #suffix>{{ isRatioRule(draft.rule) ? "%" : asset || "结算币" }}</template>
          </a-input>
          <a-select
            :model-value="draft.action || undefined"
            :style="{ width: '160px' }"
            :disabled="disabled"
            placeholder="触发后的动作"
            :aria-label="`${riskRuleLabels[draft.rule]}触发后的动作`"
            @update:model-value="(value: unknown) => patch(index, { action: value as RiskAction })"
          >
            <a-option v-for="value in actionsFor(draft.rule)" :key="value" :value="value">{{ riskActionLabels[value] }}</a-option>
          </a-select>
          <a-input
            v-if="draft.action === 'PAUSE_REDUCE'"
            :model-value="draft.reduceRatio"
            class="ratio"
            :disabled="disabled"
            placeholder="默认 10"
            :input-attrs="{ 'aria-label': `${riskRuleLabels[draft.rule]}减仓比例` }"
            @update:model-value="(value: string) => patch(index, { reduceRatio: value })"
          >
            <template #prefix>减仓</template>
            <template #suffix>%</template>
          </a-input>
        </template>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import type { RiskAction, RiskRule } from "@/api/trade";
import {
  actionsFor,
  fmtRiskLimit,
  isMarginRule,
  isRatioRule,
  riskActionLabels,
  riskRuleLabels,
  shiftDecimal,
  withSuggestion,
  type RuleDraft
} from "./risk-model";

const props = defineProps<{
  drafts: RuleDraft[];
  /** 组合单独设置：每条规则可选跟随默认 */
  overrideScope?: boolean;
  /** 空间默认的生效设置（含内置默认），跟随默认时显示 */
  defaults?: RiskRule[];
  /** 金额规则的单位：组合结算币 */
  asset?: string;
  disabled?: boolean;
  /** 保证金规则这一组的说明（比如这个组合不在范围内） */
  marginNote?: string;
  /** 股票空间不显示保证金规则；表单里的值保留，保存时原样带上 */
  hideMargin?: boolean;
}>();
const emit = defineEmits<{ "update:drafts": [value: RuleDraft[]] }>();

const hints: Record<string, string> = {
  daily_loss_ratio: "当日起点到现在亏掉的比例",
  daily_loss_amount: "当日起点到现在亏掉的金额",
  drawdown: "从最高净值回落的比例",
  margin_ratio: "币安普通账户：合约钱包权益 ÷ 合约持仓名义，不高于阈值触发",
  unified_mmr: "统一账户的 uniMMR（OKX 为 mgnRatio）低于阈值触发"
};

function placeholderOf(rule: string): string {
  if (rule === "margin_ratio") return "例如 0.5";
  if (rule === "unified_mmr") return "例如 1.5";
  return isRatioRule(rule) ? "上限" : "金额上限";
}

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
  const action = riskActionLabels[found.action || ""] || "";
  const ratio = found.action === "PAUSE_REDUCE" && found.reduce_ratio ? ` ${shiftDecimal(found.reduce_ratio, 2)}%` : "";
  const name = isMarginRule(rule) ? "阈值" : "上限";
  return `默认：${name} ${fmtRiskLimit(rule, found.limit, props.asset || "")} · ${action}${ratio}`;
}
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped>
.rules {
  display: grid;
  gap: var(--moox-space-3);
}

.group-head {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: var(--moox-space-2);
  padding-top: var(--moox-space-2);
  border-top: 1px solid var(--color-border-1);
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

.ratio {
  width: 150px;
}
</style>
