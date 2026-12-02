<template>
  <div class="perf-panel">
    <div class="perf-controls">
      <a-radio-group v-model="view" type="button" size="mini" aria-label="曲线视图">
        <a-radio v-for="item in CURVE_VIEW_OPTIONS" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
      </a-radio-group>
      <a-radio-group v-model="range" type="button" size="mini" aria-label="时间范围" @change="load">
        <a-radio v-for="item in PERF_RANGE_OPTIONS" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
      </a-radio-group>
      <label v-if="isCrypto" class="btc-toggle">
        <a-switch v-model="btcDenominated" size="small" aria-label="BTC 本位" @change="load" />
        <span>BTC 本位</span>
      </label>
    </div>

    <div v-if="btcDenominated && view === 'equity'" class="perf-hint tx-muted">
      绝对权益始终以结算币（{{ unit || "USDT" }}）展示；单位净值、收益率与回撤已按 BTC 本位折算。
    </div>

    <!-- 读取中、失败、没有数据三种状态各占图表的位置，不和空白画布叠在一起 -->
    <template v-if="!loading && !error && hasChartData">
      <div ref="container" class="chart" />
      <div ref="ddContainer" class="chart chart--dd" />
      <div class="marker-legend tx-muted">
        <span v-if="markerCount > 0"><i class="dot dot--in" />资金流入</span>
        <span v-if="markerCount > 0"><i class="dot dot--out" />资金流出</span>
        <span v-if="markerCount > 0"><i class="dot dot--reset" />口径重置</span>
        <span>下方红色区域是距历史高点的回撤，时间范围与上图一致</span>
      </div>
    </template>
    <div v-else-if="loading" class="chart state"><a-spin /></div>
    <div v-else-if="error" class="chart state">
      <span class="tx-muted">净值曲线读取失败：{{ error }}</span>
      <a-button size="mini" @click="load">重试</a-button>
    </div>
    <a-empty v-else class="chart state" description="这段时间没有净值曲线数据" />
  </div>
</template>

<script setup lang="ts">
// 净值曲线与水下回撤上下同屏：上图是单位净值、累计收益率或绝对权益，下图是同一时间范围内距历史高点的回撤。
// 多周期收益与绩效指标按成立以来计算，由详情页头和概览右栏展示，这里只画图。
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { default as VChart } from "@visactor/vchart";
import { getPortfolioPerformance, type GetPortfolioPerformanceRsp } from "@/api/trade";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import {
  PERF_RANGE_OPTIONS,
  PERF_VIEW_OPTIONS,
  buildCurveMarkers,
  buildCurveSeries,
  buildPerfChartSpec,
  perfRangeBounds,
  type PerfRange,
  type PerfView
} from "./performance-model";

type CurveView = Exclude<PerfView, "drawdown">;
const CURVE_VIEW_OPTIONS = PERF_VIEW_OPTIONS.filter((item): item is { key: CurveView; label: string } => item.key !== "drawdown");

const props = withDefaults(
  defineProps<{
    logicalAccountId?: string;
    isCrypto?: boolean;
    settlementAsset?: string;
    dataVersion?: number;
  }>(),
  { isCrypto: false, settlementAsset: "", dataVersion: 0 }
);

const displayZone = useDisplayZone();
const container = ref<HTMLElement>();
const ddContainer = ref<HTMLElement>();
const view = ref<CurveView>("nav");
const range = ref<PerfRange>("90d");
const btcDenominated = ref(false);
const perf = ref<GetPortfolioPerformanceRsp | null>(null);
const loading = ref(false);
const error = ref("");
let charts: VChart[] = [];
let requestSeq = 0;
let renderSeq = 0;

const unit = computed(() => props.settlementAsset || perf.value?.settlement_asset || "");
const fromInception = computed(() => range.value === "all");
const hasChartData = computed(() =>
  perf.value ? buildCurveSeries(perf.value.curve, view.value, fromInception.value).length > 0 : false
);
const markerCount = computed(() => {
  if (!perf.value) return 0;
  const series = buildCurveSeries(perf.value.curve, view.value, fromInception.value);
  return buildCurveMarkers(series, perf.value.cashflows, unit.value).length;
});

function disposeCharts() {
  renderSeq += 1;
  charts.forEach(chart => chart.release());
  charts = [];
}

async function renderCharts() {
  disposeCharts();
  if (loading.value || error.value || !perf.value) return;
  const main = buildPerfChartSpec(perf.value, view.value, displayZone.value, unit.value, fromInception.value);
  const drawdown = buildPerfChartSpec(perf.value, "drawdown", displayZone.value, unit.value, fromInception.value);
  if (!main) return;
  // 两张图共用时间轴，时间轴标题只在下面的回撤图上写一次
  for (const axis of (main.axes as { orient?: string; title?: { visible?: boolean } }[] | undefined) ?? []) {
    if (axis.orient === "bottom") axis.title = { ...axis.title, visible: false };
  }
  const seq = renderSeq;
  await nextTick();
  if (seq !== renderSeq || !container.value) return;
  const mainChart = new VChart(main as never, { dom: container.value });
  mainChart.renderSync();
  charts.push(mainChart);
  if (drawdown && ddContainer.value) {
    const ddChart = new VChart(drawdown as never, { dom: ddContainer.value });
    ddChart.renderSync();
    charts.push(ddChart);
  }
}

async function load() {
  const seq = ++requestSeq;
  if (!props.logicalAccountId) {
    loading.value = false;
    perf.value = null;
    error.value = "";
    disposeCharts();
    return;
  }
  loading.value = true;
  error.value = "";
  disposeCharts();
  try {
    const response = await getPortfolioPerformance({
      logical_account_id: props.logicalAccountId,
      ...perfRangeBounds(range.value, Date.now()),
      btc_denominated: props.isCrypto ? btcDenominated.value : false
    });
    if (seq !== requestSeq) return;
    perf.value = response;
    loading.value = false;
    await renderCharts();
  } catch (reason) {
    if (seq === requestSeq) {
      perf.value = null;
      error.value = reason instanceof Error ? reason.message : "请稍后重试";
    }
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

watch(
  () => props.isCrypto,
  isCrypto => {
    if (!isCrypto && btcDenominated.value) {
      btcDenominated.value = false;
      void load();
    }
  }
);

watch([() => props.logicalAccountId, () => props.dataVersion], () => void load(), { immediate: true });
watch([view, displayZone], () => void renderCharts());

onBeforeUnmount(() => {
  requestSeq += 1;
  disposeCharts();
});
</script>

<style src="./accounts.css"></style>
<style scoped>
.perf-panel {
  display: grid;
  gap: 10px;
}

.perf-controls {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
}

.btc-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-2);
  cursor: pointer;
}

.perf-hint {
  font-size: 12px;
}

.marker-legend {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
  font-size: 12px;
}

.marker-legend span {
  display: inline-flex;
  align-items: center;
  gap: 5px;
}

.dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
}

.dot--in {
  background: #00b42a;
}

.dot--out {
  background: #f53f3f;
}

.dot--reset {
  background: #ff7d00;
}

.chart {
  min-height: 280px;
  width: 100%;
}

.chart--dd {
  min-height: 140px;
  height: 140px;
}

.state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
}
</style>
