<template>
  <section v-if="metrics.yearly.length || metrics.quarterly.length" class="diag-card">
    <header class="diag-head">
      <div class="diag-title">
        <strong>分年 / 分季稳定性</strong>
        <span class="diag-sub">按自然年与自然季拆解，各段收益连乘与整段一致</span>
      </div>
      <div class="diag-tabs" role="group" aria-label="稳定性周期切换">
        <button
          type="button"
          class="diag-tab"
          :class="{ 'is-active': activeGranularity === 'yearly' }"
          :aria-pressed="activeGranularity === 'yearly'"
          @click="activeGranularity = 'yearly'"
        >
          分年（{{ metrics.yearly.length }}）
        </button>
        <button
          type="button"
          class="diag-tab"
          :class="{ 'is-active': activeGranularity === 'quarterly' }"
          :aria-pressed="activeGranularity === 'quarterly'"
          @click="activeGranularity = 'quarterly'"
        >
          分季（{{ metrics.quarterly.length }}）
        </button>
      </div>
    </header>
    <div v-if="showSummaryBadges" class="diag-badges">
      <div v-if="metrics.yearly.length >= 2 && metrics.worst_year" class="diag-badge">
        <span>最差自然年</span>
        <strong :class="metrics.worst_year.total_return >= 0 ? 'up' : 'down'">
          {{ metrics.worst_year.period }} · {{ pct(metrics.worst_year.total_return) }}
        </strong>
        <small>
          日频夏普 {{ ratio(metrics.worst_year.daily_sharpe_ratio) }} · 回撤 {{ pct(metrics.worst_year.max_drawdown) }}
        </small>
      </div>
      <div v-if="metrics.recent_two_years" class="diag-badge">
        <span>
          近 2 年摘要（{{ metrics.recent_two_years.period }}）
          <a-tag v-if="alphaDecayWarn" size="small" color="orange">衰减提醒</a-tag>
        </span>
        <strong :class="metrics.recent_two_years.total_return >= 0 ? 'up' : 'down'">
          {{ pct(metrics.recent_two_years.total_return) }}
        </strong>
        <small>
          年化 {{ pct(metrics.recent_two_years.annualized_return) }} · 日频夏普
          {{ ratio(metrics.recent_two_years.daily_sharpe_ratio) }} · 回撤 {{ pct(metrics.recent_two_years.max_drawdown) }}
        </small>
      </div>
    </div>
    <a-table :data="rows" :pagination="false" size="small" row-key="period" :scroll="{ x: 760 }">
      <template #columns>
        <a-table-column title="周期" data-index="period" :width="110">
          <template #cell="{ record }">
            <span class="mono">{{ record.period }}</span>
            <a-tag
              v-if="activeGranularity === 'yearly' && metrics.yearly.length >= 2 && metrics.worst_year?.period === record.period"
              size="small"
              color="red"
              class="worst-tag"
              >最差</a-tag
            >
          </template>
        </a-table-column>
        <a-table-column title="期数（正常/总）" :width="120">
          <template #cell="{ record }">{{ record.ok_bars }} / {{ record.bars }}</template>
        </a-table-column>
        <a-table-column title="累计收益" :width="100">
          <template #cell="{ record }">
            <span :class="record.total_return >= 0 ? 'up' : 'down'">{{ pct(record.total_return) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="年化收益" :width="100">
          <template #cell="{ record }">{{ pct(record.annualized_return) }}</template>
        </a-table-column>
        <a-table-column title="最大回撤" :width="100">
          <template #cell="{ record }">
            <span class="down">{{ pct(record.max_drawdown) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="日频夏普" :width="95">
          <template #cell="{ record }">{{ ratio(record.daily_sharpe_ratio) }}</template>
        </a-table-column>
        <a-table-column title="平均单边换手" :width="110">
          <template #cell="{ record }">{{ pct(record.average_turnover) }}</template>
        </a-table-column>
        <a-table-column title="毛 / 净 Margin (bps)" :width="150">
          <template #cell="{ record }">{{ bps(record.gross_margin_bps) }} / {{ bps(record.net_margin_bps) }}</template>
        </a-table-column>
      </template>
    </a-table>
  </section>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { normalizeZero, type ReplayMetrics } from "@/views/strategy/replay/model";

const props = defineProps<{
  metrics: ReplayMetrics;
}>();

const activeGranularity = ref<"yearly" | "quarterly">("yearly");

const rows = computed(() => (activeGranularity.value === "yearly" ? props.metrics.yearly : props.metrics.quarterly));
const showSummaryBadges = computed(
  () => (props.metrics.yearly.length >= 2 && Boolean(props.metrics.worst_year)) || Boolean(props.metrics.recent_two_years)
);
const alphaDecayWarn = computed(() => {
  const full = props.metrics.daily_sharpe_ratio;
  const recent = props.metrics.recent_two_years?.daily_sharpe_ratio ?? null;
  if (full === null || recent === null || full <= 0) return false;
  return recent < full * 0.5;
});

function pct(value: number | null) {
  return value === null || !Number.isFinite(value) ? "-" : `${normalizeZero(value * 100, 2).toFixed(2)}%`;
}
function ratio(value: number | null) {
  return value === null || !Number.isFinite(value) ? "-" : normalizeZero(value, 2).toFixed(2);
}
function bps(value: number | null) {
  return value === null || !Number.isFinite(value) ? "-" : normalizeZero(value, 2).toFixed(2);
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
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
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
.diag-tabs {
  display: inline-flex;
  gap: 4px;
  padding: 2px;
  border-radius: 4px;
  background: var(--color-fill-2);
}
.diag-tab {
  border: 0;
  background: transparent;
  color: var(--color-text-2);
  font-size: 12px;
  padding: 4px 10px;
  border-radius: 3px;
  cursor: pointer;
}
.diag-tab.is-active {
  background: var(--color-bg-2);
  color: var(--color-text-1);
  font-weight: 600;
}
.diag-badges {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
  margin-bottom: 10px;
}
.diag-badge {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 8px 12px;
  border-radius: 6px;
  background: var(--color-fill-1);
  border: 1px solid var(--color-border-1);
}
.diag-badge span {
  font-size: 12px;
  color: var(--color-text-3);
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.diag-badge strong {
  font-size: 15px;
}
.diag-badge small {
  font-size: 11px;
  color: var(--color-text-3);
}
.worst-tag {
  margin-left: 6px;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.up {
  color: rgb(var(--moox-up));
}
.down {
  color: rgb(var(--moox-down));
}
</style>
