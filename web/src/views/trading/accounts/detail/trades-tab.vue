<template>
  <div class="trades">
    <a-radio-group
      :model-value="kind"
      type="button"
      size="small"
      aria-label="记录类型"
      class="kind-switch"
      @change="(value: string | number | boolean) => setKind(String(value))"
    >
      <a-radio v-for="item in tradeKinds" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
    </a-radio-group>
    <OrdersTab v-if="kind === 'orders'" />
    <FillsTab v-else-if="kind === 'fills'" />
    <LedgerTab v-else />
  </div>
</template>

<script setup lang="ts">
// 交易记录：订单、成交、资金流水三种记录放在一个页签里切换。
// 订单和成交共用时间范围、执行账户、市场、标的筛选（地址里 t 开头），切换时保留；资金流水是即时查交易所，有自己的时间范围限制。
import { computed } from "vue";
import { useRoute, useRouter } from "vue-router";
import FillsTab from "./fills-tab.vue";
import LedgerTab from "./ledger-tab.vue";
import OrdersTab from "./orders-tab.vue";
import { tradeKindFromQuery, tradeKinds } from "./detail-model";

const route = useRoute();
const router = useRouter();
const kind = computed(() => tradeKindFromQuery(route.query.kind));

function setKind(value: string) {
  const next = tradeKindFromQuery(value);
  if (next === kind.value) return;
  void router.replace({ query: { ...route.query, kind: next === "orders" ? undefined : next } });
}
</script>

<style scoped>
.trades {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--moox-space-3);
}

.kind-switch {
  justify-self: start;
}
</style>
