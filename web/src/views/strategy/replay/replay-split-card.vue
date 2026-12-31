<template>
  <section v-if="bars.length >= 2" class="diag-card">
    <header class="diag-head">
      <div class="diag-title">
        <strong>IS / OOS 样本内外切分</strong>
        <span class="diag-sub">按空间时区切分点即时重算两段绩效（非硬锁死，遮盖开关用于研究自律）</span>
      </div>
      <label class="mask-switch">
        <a-switch :model-value="masked" size="small" @change="val => emit('update:masked', Boolean(val))" />
        <span>遮盖 OOS</span>
      </label>
    </header>
    <div class="split-controls">
      <a-space wrap size="small">
        <a-button size="mini" @click="applyRatio(0.5)">50 / 50</a-button>
        <a-button size="mini" @click="applyRatio(0.7)">70 / 30</a-button>
        <a-button size="mini" @click="applyRatio(0.8)">80 / 20</a-button>
        <ZonedDatePicker
          :model-value="splitTimeMs"
          :zone="zone"
          :allow-clear="false"
          size="small"
          placeholder="选择切分时刻"
          style="width: 240px"
          @update:model-value="onPickerChange"
        />
        <a-button type="primary" size="small" :loading="loading" :disabled="splitTimeMs === null" @click="runSplit"
          >重算切分</a-button
        >
      </a-space>
    </div>
    <a-alert v-if="error" type="error" show-icon class="split-alert">{{ error }}</a-alert>
    <template v-if="evaluation">
      <div class="split-consistency">
        <span>
          切分点：<strong>{{ formatInstant(evaluation.split_time, zone) }}</strong>
        </span>
        <span>
          逐期夏普一致性（OOS / IS）：
          <strong v-if="!masked">{{ ratio(evaluation.sharpe_consistency) }}</strong>
          <span v-else class="muted">已遮盖</span>
        </span>
        <span>
          日频夏普一致性（OOS / IS）：
          <strong v-if="!masked">{{ ratio(evaluation.daily_sharpe_consistency) }}</strong>
          <span v-else class="muted">已遮盖</span>
        </span>
      </div>
      <a-table :data="comparisonRows" :pagination="false" size="small" row-key="metric" :scroll="{ x: 520 }">
        <template #columns>
          <a-table-column title="指标" data-index="metric" :width="150" />
          <a-table-column title="样本内（IS）" data-index="inSample" />
          <a-table-column title="样本外（OOS）">
            <template #cell="{ record }">
              <span v-if="!masked">{{ record.outOfSample }}</span>
              <span v-else class="muted">已遮盖（展开 OOS 后可见）</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <div v-if="visibleNote" class="split-note muted">{{ visibleNote }}</div>
    </template>
    <div v-else-if="splitTimeMs !== null && !loading && !error" class="split-note muted">
      当前切分点：{{ formatInstant(splitTimeMs, zone) }}，点击“重算切分”或上方比例按钮计算样本内外对比。
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { evaluateReplaySplit } from "@/api/strategy";
import type { ReplayBar, ReplaySplitEvaluation } from "@/api/strategy/types";
import ZonedDatePicker from "@/components/zoned-date-picker/zoned-date-picker.vue";
import { formatInstant } from "@/utils/time-zone";
import { defaultSplitTimeMs, normalizeZero } from "@/views/strategy/replay/model";

const props = defineProps<{
  replayId: string;
  bars: ReplayBar[];
  zone: string;
  masked: boolean;
  splitTimeMs: number | null;
  manualSplit?: boolean;
}>();

const emit = defineEmits<{
  (e: "update:masked", value: boolean): void;
  (e: "update:splitTimeMs", value: number | null): void;
  (e: "update:manualSplit", value: boolean): void;
}>();

const loading = ref(false);
const error = ref("");
const evaluation = ref<ReplaySplitEvaluation | null>(null);
let reqSeq = 0;
// 记录当前在途或已展示结果对应的切分时刻：仅当 splitTimeMs 偏离该时刻时作废旧请求/旧结果，避免预设按钮自杀或过期响应覆写。
let requestedMs: number | null = null;

onBeforeUnmount(() => {
  reqSeq += 1;
  requestedMs = null;
});

function invalidateEvaluation() {
  reqSeq += 1;
  requestedMs = null;
  evaluation.value = null;
  error.value = "";
  loading.value = false;
}

watch(
  () => props.replayId,
  () => {
    invalidateEvaluation();
  }
);

watch(
  () => props.bars.length,
  (len, prevLen) => {
    if (prevLen !== undefined && len !== prevLen) {
      // 曲线随轮询增长后，旧切分结果已过期，作废旧结果；用户尚未手动选择时同步更新默认 70% 切分点。
      invalidateEvaluation();
    }
    if (len >= 2 && (!props.manualSplit || props.splitTimeMs === null)) {
      const def = defaultSplitTimeMs(props.bars, 0.7);
      if (def !== null && def !== props.splitTimeMs) emit("update:splitTimeMs", def);
    }
  },
  { immediate: true }
);

watch(
  () => props.splitTimeMs,
  nextMs => {
    if (requestedMs !== null && nextMs !== requestedMs) {
      invalidateEvaluation();
    }
  }
);

function applyRatio(ratioVal: number) {
  const ts = defaultSplitTimeMs(props.bars, ratioVal);
  if (ts !== null) {
    emit("update:manualSplit", true);
    emit("update:splitTimeMs", ts);
    void runSplitAt(ts);
  }
}

function onPickerChange(value: number | null) {
  if (value === null || !Number.isFinite(value) || value <= 0) {
    // 禁止清空切分点以防静默解除 OOS 遮盖：忽略空值。
    return;
  }
  emit("update:manualSplit", true);
  emit("update:splitTimeMs", value);
}

function runSplit() {
  if (props.splitTimeMs !== null) void runSplitAt(props.splitTimeMs);
}

async function runSplitAt(splitMs: number) {
  if (!props.replayId || !Number.isFinite(splitMs) || splitMs <= 0) return;
  const seq = ++reqSeq;
  requestedMs = splitMs;
  evaluation.value = null;
  loading.value = true;
  error.value = "";
  try {
    const res = await evaluateReplaySplit(props.replayId, splitMs);
    if (seq !== reqSeq) return;
    evaluation.value = res;
  } catch (err) {
    if (seq !== reqSeq) return;
    requestedMs = null;
    evaluation.value = null;
    error.value = `切分样本内外失败：${err instanceof Error ? err.message : "未知错误"}`;
  } finally {
    if (seq === reqSeq) loading.value = false;
  }
}

const visibleNote = computed(() => {
  const raw = evaluation.value?.note ?? "";
  if (!raw) return "";
  if (!props.masked) return raw;
  // 遮盖 OOS 时过滤涉及样本外或一致性比值的提示，防止“样本外发生爆仓”等词句泄漏样本外信息。
  return raw
    .split("；")
    .filter(part => part && !part.includes("样本外") && !part.includes("一致性"))
    .join("；");
});

function pct(value: number | null) {
  return value === null || !Number.isFinite(value) ? "-" : `${normalizeZero(value * 100, 2).toFixed(2)}%`;
}

function ratio(value: number | null) {
  return value === null || !Number.isFinite(value) ? "-" : normalizeZero(value, 2).toFixed(2);
}

const comparisonRows = computed(() => {
  const ev = evaluation.value;
  if (!ev) return [];
  const is = ev.in_sample;
  const oos = ev.out_of_sample;
  return [
    { metric: "期数（正常 / 总）", inSample: `${is.ok_bars} / ${is.bars}`, outOfSample: `${oos.ok_bars} / ${oos.bars}` },
    {
      metric: "区间",
      inSample: `${formatInstant(is.first_bar_end, props.zone)} → ${formatInstant(is.last_bar_end, props.zone)}`,
      outOfSample: `${formatInstant(oos.first_bar_end, props.zone)} → ${formatInstant(oos.last_bar_end, props.zone)}`
    },
    { metric: "累计收益", inSample: pct(is.total_return), outOfSample: pct(oos.total_return) },
    { metric: "年化收益", inSample: pct(is.annualized_return), outOfSample: pct(oos.annualized_return) },
    { metric: "最大回撤", inSample: pct(is.max_drawdown), outOfSample: pct(oos.max_drawdown) },
    { metric: "逐期夏普", inSample: ratio(is.sharpe_ratio), outOfSample: ratio(oos.sharpe_ratio) },
    { metric: "日频夏普", inSample: ratio(is.daily_sharpe_ratio), outOfSample: ratio(oos.daily_sharpe_ratio) },
    { metric: "平均单边换手", inSample: pct(is.average_turnover), outOfSample: pct(oos.average_turnover) }
  ];
});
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
.mask-switch {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-2);
  cursor: pointer;
}
.split-controls {
  margin-bottom: 10px;
}
.split-alert {
  margin-bottom: 10px;
}
.split-consistency {
  display: flex;
  flex-wrap: wrap;
  gap: 16px;
  margin-bottom: 10px;
  font-size: 13px;
}
.split-note {
  margin-top: 8px;
  font-size: 12px;
}
.muted {
  color: var(--color-text-3);
}
</style>
