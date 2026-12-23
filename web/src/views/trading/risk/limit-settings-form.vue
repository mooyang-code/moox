<template>
  <div class="limits">
    <div v-for="field in multipleFields" :key="field.key" class="limit-row">
      <div class="limit-name">
        <strong>{{ field.label }}</strong>
        <div class="tx-muted limit-hint">{{ field.hint }}</div>
      </div>
      <a-input
        :model-value="draft[field.key]"
        class="limit-input"
        :disabled="disabled"
        :placeholder="overrideScope ? '跟随默认' : '不限'"
        :input-attrs="{ 'aria-label': `${field.label}上限` }"
        @update:model-value="(value: string) => patch({ [field.key]: value })"
      >
        <template #suffix>倍</template>
      </a-input>
      <span v-if="overrideScope && !draft[field.key].trim()" class="tx-muted limit-follow">{{
        describeMultiple(defaults, field.key)
      }}</span>
    </div>

    <div v-for="market in capMarkets" :key="market.key" class="cap-block">
      <div class="limit-name">
        <strong>{{ market.title }}</strong>
        <div class="tx-muted limit-hint">每个自然小时累计下单金额，超出部分留到下一个整点</div>
      </div>
      <div class="cap-list">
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
            :disabled="disabled"
            placeholder="金额"
            :input-attrs="{ 'aria-label': `${market.title}的金额` }"
            @update:model-value="(value: string) => patchRow(market.key, index, { value })"
          >
            <template #suffix>{{ asset || "结算币" }}</template>
          </a-input>
          <a-button type="text" status="danger" :disabled="disabled" @click="removeRow(market.key, index)">删除</a-button>
        </div>
        <span v-if="!draft[market.key].length" class="tx-muted limit-follow">{{
          overrideScope ? describeCaps(defaults?.[market.key]) : "不限"
        }}</span>
        <a-button type="text" class="cap-add" :disabled="disabled" @click="addRow(market.key)">增加上限</a-button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { RiskLimits } from "@/api/trade";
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
    ? [{ key: "hourly_cap_spot", title: "单只股票每小时上限", placeholder: "600519.XSHG 或 *" }]
    : [
        { key: "hourly_cap_spot", title: "现货与股票每小时上限", placeholder: "BTC-USDT-SPOT 或 *" },
        { key: "hourly_cap_swap", title: "合约每小时上限", placeholder: "BTC-USDT-SWAP 或 *" }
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
  gap: var(--moox-space-3);
}

.limit-row,
.cap-block {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-3);
}

.cap-block {
  align-items: flex-start;
}

.limit-name {
  width: 190px;
}

.limit-hint {
  font-size: 12px;
}

.limit-input {
  width: 180px;
}

.limit-follow {
  font-size: 13px;
}

.cap-list {
  display: grid;
  gap: 6px;
  justify-items: start;
}

.cap-row {
  display: flex;
  gap: 8px;
}

.cap-add {
  padding: 0;
}
</style>
