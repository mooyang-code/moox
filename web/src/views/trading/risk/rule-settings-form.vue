<template>
  <div class="rules" :class="{ 'rules--override': overrideScope }">
    <div class="rule-row rule-head tx-muted">
      <span>规则</span>
      <span v-if="overrideScope" class="own-head"
        >不用默认<InfoTip text="勾上后，这条规则只按本组合的设置执行，不再跟随空间默认；勾上但不开启，表示本组合不用这条规则。"
      /></span>
      <span>开启</span>
      <span>上限 / 阈值</span>
      <span>触发后动作</span>
    </div>
    <template v-for="(draft, index) in drafts" :key="draft.rule">
      <div v-if="showGroups && draft.rule === 'margin_ratio'" class="rule-group tx-muted">
        保证金 · {{ marginNote ? "本组合不适用" : "仅实盘账户" }}
        <InfoTip :text="marginNote || '按账户快照判断，每分钟一次'" />
      </div>
      <div v-if="!(hideMargin && isMarginRule(draft.rule))" class="rule-row">
        <span class="rule-name">{{ riskRuleLabels[draft.rule] }}<InfoTip :text="hints[draft.rule]" /></span>
        <a-checkbox
          v-if="overrideScope"
          :model-value="!draft.follow"
          :disabled="disabled"
          :aria-label="`${riskRuleLabels[draft.rule]}不用默认`"
          @update:model-value="(value: unknown) => setOwn(index, Boolean(value))"
        />
        <span v-if="overrideScope && draft.follow" class="tx-muted follow-text">{{ followText(draft.rule) }}</span>
        <template v-else>
          <a-switch
            size="small"
            :model-value="draft.enabled"
            :disabled="disabled"
            :aria-label="`开启${riskRuleLabels[draft.rule]}`"
            @update:model-value="(value: string | number | boolean) => toggle(index, Boolean(value))"
          />
          <a-input
            :model-value="draft.limit"
            :disabled="disabled"
            :placeholder="placeholderOf(draft.rule)"
            :input-attrs="{ 'aria-label': `${riskRuleLabels[draft.rule]}${isMarginRule(draft.rule) ? '阈值' : '上限'}` }"
            @update:model-value="(value: string) => patch(index, { limit: value })"
          >
            <template v-if="!isMarginRule(draft.rule)" #suffix>{{ isRatioRule(draft.rule) ? "%" : asset || "结算币" }}</template>
          </a-input>
          <div class="rule-action">
            <a-select
              :model-value="draft.action || undefined"
              :style="{ width: '136px' }"
              :disabled="disabled"
              placeholder="选择动作"
              :aria-label="`${riskRuleLabels[draft.rule]}触发后的动作`"
              @update:model-value="(value: unknown) => patch(index, { action: value as RiskAction })"
            >
              <a-option v-for="value in actionsFor(draft.rule)" :key="value" :value="value">{{
                riskActionLabels[value]
              }}</a-option>
            </a-select>
            <a-input
              v-if="draft.action === 'PAUSE_REDUCE'"
              :model-value="draft.reduceRatio"
              class="ratio"
              :disabled="disabled"
              placeholder="10"
              :input-attrs="{ 'aria-label': `${riskRuleLabels[draft.rule]}减仓比例` }"
              @update:model-value="(value: string) => patch(index, { reduceRatio: value })"
            >
              <template #prefix>减仓</template>
              <template #suffix>%</template>
            </a-input>
          </div>
        </template>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { shiftDecimal } from "@/utils/decimal";
import { computed } from "vue";
import type { RiskAction, RiskRule } from "@/api/trade";
import InfoTip from "@/components/info-tip/index.vue";
import {
  actionsFor,
  fmtRiskLimit,
  isMarginRule,
  isRatioRule,
  ownDraft,
  riskActionLabels,
  riskRuleLabels,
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

// 有保证金规则要显示时才给它们加组名
const showGroups = computed(() => !props.hideMargin && props.drafts.some(draft => isMarginRule(draft.rule)));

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
  return isRatioRule(rule) ? "上限" : "金额";
}

function patch(index: number, value: Partial<RuleDraft>) {
  emit(
    "update:drafts",
    props.drafts.map((draft, position) => (position === index ? { ...draft, ...value } : draft))
  );
}

function setOwn(index: number, own: boolean) {
  patch(index, own ? ownDraft(props.drafts[index], props.defaults) : { follow: true });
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
  gap: var(--moox-space-2);
}

/* 每行用同一套列宽，各行才能对齐 */
.rule-row {
  display: grid;
  grid-template-columns: minmax(120px, 168px) 40px minmax(100px, 132px) minmax(0, 1fr);
  column-gap: var(--moox-space-3);
  align-items: center;
  min-height: 32px;
}

.rules--override .rule-row {
  grid-template-columns: minmax(120px, 168px) 72px 40px minmax(100px, 132px) minmax(0, 1fr);
}

.rule-head {
  min-height: auto;
  font-size: 12px;
}

.rule-group {
  display: flex;
  align-items: center;
  gap: 2px;
  padding-top: var(--moox-space-2);
  border-top: 1px solid var(--color-border-1);
  font-size: 12px;
}

.rule-name {
  display: inline-flex;
  align-items: center;
  gap: 2px;
}

.own-head {
  display: inline-flex;
  align-items: center;
  white-space: nowrap;
}

.follow-text {
  grid-column: 3 / -1;
  font-size: 13px;
}

.rule-action {
  display: flex;
  flex-wrap: wrap;
  gap: var(--moox-space-2);
}

.ratio {
  width: 112px;
}
</style>
