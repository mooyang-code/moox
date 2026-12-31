<template>
  <section v-if="hasContent" class="diag-card">
    <header class="diag-head">
      <div class="diag-title">
        <strong>多空归因、事后 Beta 与资金容量</strong>
        <span class="diag-sub">按初始权益占比拆解多空两腿盈亏，核验隐性市场敞口与可承载资金量级</span>
      </div>
    </header>
    <div class="diag-metrics">
      <div class="diag-metric">
        <span>事后 Beta</span>
        <strong
          :title="
            metrics.ex_post_beta !== null
              ? `策略日收益对 ${metrics.ex_post_beta_benchmark} 同期日收益的 OLS 回归斜率（有效样本 ${metrics.ex_post_beta_samples} 日）`
              : metrics.bankrupt_at
                ? '回放已触发模拟爆仓，省略事后 Beta'
                : '有效对齐样本不足 30 日或缺少基准标的时省略'
          "
          >{{ metrics.ex_post_beta !== null ? normalizeZero(metrics.ex_post_beta, 4).toFixed(4) : "-" }}</strong
        >
        <small v-if="metrics.ex_post_beta !== null">
          对 {{ metrics.ex_post_beta_benchmark }}（{{ metrics.ex_post_beta_samples }} 日）
        </small>
        <small v-else-if="metrics.bankrupt_at">回放已爆仓，省略事后 Beta</small>
        <small v-else>不足 30 个有效交易日或无基准</small>
      </div>
      <div class="diag-metric">
        <span>低分位资金容量（p10）</span>
        <strong
          :title="
            metrics.capacity_p10 !== null
              ? `每期按参与调仓标的 min(1% × 成交额 / |Δw|) 取 10% 分位（原始值 ${metrics.capacity_p10.toFixed(4)}）`
              : '源 View 缺少成交额（amount / quote_volume）列或无调仓时省略'
          "
          >{{ formatCapacity(metrics.capacity_p10, calendar) }}</strong
        >
        <small v-if="metrics.capacity_p10 !== null">基于 {{ metrics.capacity_samples }} 个调仓期（单标的 1% 成交额限额）</small>
        <small v-else>缺少成交额列或无调仓</small>
      </div>
    </div>
    <a-table v-if="legRows.length" :data="legRows" :pagination="false" size="small" row-key="key" :scroll="{ x: 680 }">
      <template #columns>
        <a-table-column title="方向" data-index="label" :width="90" />
        <a-table-column title="价差盈亏" :width="110">
          <template #cell="{ record }">
            <span :class="record.price_pnl >= 0 ? 'up' : 'down'" :title="rawTitle(record.price_pnl)">{{
              signedPct(record.price_pnl)
            }}</span>
          </template>
        </a-table-column>
        <a-table-column title="手续费" :width="100">
          <template #cell="{ record }">
            <span :title="rawTitle(record.fee)">{{ pct(record.fee) }}</span>
          </template>
        </a-table-column>
        <a-table-column v-if="showSlippage" title="滑点" :width="100">
          <template #cell="{ record }">
            <span :title="rawTitle(record.slippage)">{{ pct(record.slippage) }}</span>
          </template>
        </a-table-column>
        <a-table-column v-if="showFunding" title="资金费净收入" :width="115">
          <template #cell="{ record }">
            <span :class="record.funding >= 0 ? 'up' : 'down'" :title="rawTitle(record.funding)">{{
              signedPct(record.funding)
            }}</span>
          </template>
        </a-table-column>
        <a-table-column title="净盈亏" :width="110">
          <template #cell="{ record }">
            <strong :class="record.net_pnl >= 0 ? 'up' : 'down'" :title="rawTitle(record.net_pnl)">{{
              signedPct(record.net_pnl)
            }}</strong>
          </template>
        </a-table-column>
        <a-table-column title="平均敞口" :width="100">
          <template #cell="{ record }">{{ pct(record.average_exposure, false) }}</template>
        </a-table-column>
      </template>
    </a-table>
  </section>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { formatCapacity, normalizeZero, type ReplayMetrics } from "@/views/strategy/replay/model";

const props = defineProps<{
  metrics: ReplayMetrics;
  calendar?: string;
  hasFunding: boolean;
  hasSlippage: boolean;
}>();

const hasContent = computed(
  () => Boolean(props.metrics.leg_attribution) || props.metrics.ex_post_beta !== null || props.metrics.capacity_p10 !== null
);

const initialEquity = computed(() => (props.metrics.initial_equity > 0 ? props.metrics.initial_equity : 1));

const showSlippage = computed(() => {
  const attr = props.metrics.leg_attribution;
  return props.hasSlippage || Boolean(attr && (attr.long.slippage !== 0 || attr.short.slippage !== 0));
});

const showFunding = computed(() => {
  const attr = props.metrics.leg_attribution;
  return props.hasFunding || Boolean(attr && (attr.long.funding !== 0 || attr.short.funding !== 0));
});

const legRows = computed(() => {
  const attr = props.metrics.leg_attribution;
  if (!attr) return [];
  const total = {
    price_pnl: attr.long.price_pnl + attr.short.price_pnl,
    fee: attr.long.fee + attr.short.fee,
    slippage: attr.long.slippage + attr.short.slippage,
    funding: attr.long.funding + attr.short.funding,
    net_pnl: attr.long.net_pnl + attr.short.net_pnl,
    average_exposure: attr.long.average_exposure + attr.short.average_exposure
  };
  return [
    { key: "long", label: "多头腿", ...attr.long },
    { key: "short", label: "空头腿", ...attr.short },
    { key: "total", label: "合计", ...total }
  ];
});

function pct(value: number, divideInitial = true) {
  const ratio = divideInitial ? value / initialEquity.value : value;
  return Number.isFinite(ratio) ? `${normalizeZero(ratio * 100, 2).toFixed(2)}%` : "-";
}

function signedPct(value: number) {
  const ratio = value / initialEquity.value;
  if (!Number.isFinite(ratio)) return "-";
  const cleaned = normalizeZero(ratio * 100, 2);
  return `${cleaned > 0 ? "+" : ""}${cleaned.toFixed(2)}%`;
}

function rawTitle(value: number) {
  return `原始金额 ${value.toFixed(8)}（初始权益 ${initialEquity.value}）`;
}
</script>

<style scoped>
.diag-card {
  margin-bottom: 14px;
  padding: 12px 14px;
  border: 1px solid var(--color-border-2);
  border-radius: 6px;
  background: var(--color-bg-2);
}
.diag-head {
  margin-bottom: 10px;
}
.diag-title {
  display: flex;
  align-items: baseline;
  gap: 8px;
  flex-wrap: wrap;
}
.diag-sub {
  color: var(--color-text-3);
  font-size: 12px;
}
.diag-metrics {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 10px;
  margin-bottom: 10px;
}
.diag-metric {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 8px 12px;
  border-radius: 6px;
  background: var(--color-fill-1);
  border: 1px solid var(--color-border-1);
}
.diag-metric span {
  font-size: 12px;
  color: var(--color-text-3);
}
.diag-metric strong {
  font-size: 16px;
}
.diag-metric small {
  font-size: 11px;
  color: var(--color-text-3);
}
.up {
  color: rgb(var(--moox-up));
}
.down {
  color: rgb(var(--moox-down));
}
</style>
