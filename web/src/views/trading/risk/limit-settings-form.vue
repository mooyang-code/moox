<template>
  <div class="limits">
    <div v-for="field in multipleFields" :key="field.key" class="limit-row">
      <span class="limit-name">{{ field.label }}<InfoTip :text="field.hint" /></span>
      <a-input
        :model-value="draft[field.key]"
        class="limit-input"
        :disabled="disabled"
        :placeholder="overrideScope ? describeMultiple(defaults, field.key) : '不限'"
        :input-attrs="{ 'aria-label': `${field.label}上限` }"
        @update:model-value="(value: string) => patch({ [field.key]: value })"
      >
        <template #suffix>倍</template>
      </a-input>
    </div>

    <div class="cap-title">每小时额度<InfoTip text="每个自然小时累计下单金额，超出部分留到下一个整点" /></div>
    <div v-for="market in capMarkets" :key="market.key" class="cap-block">
      <div class="cap-line">
        <span>{{ market.title }}</span>
        <span v-if="!draft[market.key].length" class="tx-muted cap-empty">{{
          overrideScope ? describeCaps(defaults?.[market.key]) : "不限"
        }}</span>
        <a-button
          type="text"
          size="mini"
          class="cap-add"
          :disabled="disabled"
          :aria-label="`添加${market.title}额度`"
          @click="addRow(market.key)"
          >添加</a-button
        >
      </div>
      <div v-for="(row, index) in draft[market.key]" :key="index" class="cap-row">
        <a-input
          :model-value="row.key"
          :disabled="disabled"
          :placeholder="market.placeholder"
          :input-attrs="{ 'aria-label': `${market.title}的标的` }"
          @update:model-value="(value: string) => patchRow(market.key, index, { key: value })"
        />
        <a-input
          :model-value="row.value"
          class="cap-amount"
          :disabled="disabled"
          placeholder="金额"
          :input-attrs="{ 'aria-label': `${market.title}的金额` }"
          @update:model-value="(value: string) => patchRow(market.key, index, { value })"
        >
          <template #suffix>{{ asset || "结算币" }}</template>
        </a-input>
        <a-button
          type="text"
          size="mini"
          status="danger"
          aria-label="删除"
          :disabled="disabled"
          @click="removeRow(market.key, index)"
        >
          <template #icon><icon-delete /></template>
        </a-button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { RiskLimits } from "@/api/trade";
import InfoTip from "@/components/info-tip/index.vue";
import { describeCaps, describeMultiple, multipleLimitFields, type CapRow, type LimitDraft } from "./limit-model";

const props = defineProps<{
  draft: LimitDraft;
  /** 组合单独设置：留空的字段跟随空间默认 */
  overrideScope?: boolean;
  /** 空间默认的上限，跟随默认时显示 */
  defaults?: RiskLimits;
  asset?: string;
  /** 股票组合只有一组每小时上限，没有账户杠杆 */
  stockOnly?: boolean;
  disabled?: boolean;
}>();
const emit = defineEmits<{ "update:draft": [value: LimitDraft] }>();

type CapKey = "hourly_cap_spot" | "hourly_cap_swap";

// 隐藏的账户杠杆仍留在表单里，保存时原样带上
const multipleFields = computed(() => multipleLimitFields.filter(field => !(props.stockOnly && field.key === "max_leverage")));

const capMarkets = computed<{ key: CapKey; title: string; placeholder: string }[]>(() =>
  props.stockOnly
    ? [{ key: "hourly_cap_spot", title: "单只股票", placeholder: "600519.XSHG 或 *" }]
    : [
        { key: "hourly_cap_spot", title: "现货", placeholder: "BTC-USDT-SPOT 或 *" },
        { key: "hourly_cap_swap", title: "合约", placeholder: "BTC-USDT-SWAP 或 *" }
      ]
);

function patch(value: Partial<LimitDraft>) {
  emit("update:draft", { ...props.draft, ...value });
}

function patchRows(key: CapKey, rows: CapRow[]) {
  patch({ [key]: rows });
}

function patchRow(key: CapKey, index: number, value: Partial<CapRow>) {
  patchRows(
    key,
    props.draft[key].map((row, position) => (position === index ? { ...row, ...value } : row))
  );
}

function removeRow(key: CapKey, index: number) {
  patchRows(
    key,
    props.draft[key].filter((_, position) => position !== index)
  );
}

function addRow(key: CapKey) {
  patchRows(key, [...props.draft[key], { key: "", value: "" }]);
}
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped>
.limits {
  display: grid;
  gap: var(--moox-space-2);
}

.limit-row {
  display: grid;
  grid-template-columns: 100px minmax(0, 200px);
  column-gap: var(--moox-space-3);
  align-items: center;
}

.limit-name,
.cap-title {
  display: inline-flex;
  align-items: center;
  gap: 2px;
}

.cap-title {
  margin-top: var(--moox-space-2);
  padding-top: var(--moox-space-2);
  border-top: 1px solid var(--color-border-1);
}

.cap-block {
  display: grid;
  gap: var(--moox-space-2);
}

.cap-line {
  display: flex;
  align-items: center;
  gap: var(--moox-space-3);
  min-height: 28px;
}

.cap-empty {
  font-size: 13px;
}

.cap-add {
  margin-left: auto;
}

.cap-row {
  display: flex;
  align-items: center;
  gap: var(--moox-space-2);
}

.cap-amount {
  width: 128px;
  flex: none;
}
</style>
