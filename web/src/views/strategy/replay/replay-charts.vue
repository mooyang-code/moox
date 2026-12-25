<template>
  <div class="chart-wrap">
    <div class="chart-toolbar">
      <div class="chart-tabs" role="tablist" aria-label="回放诊断图表">
        <button
          v-for="tab in tabs"
          :key="tab.key"
          type="button"
          role="tab"
          class="chart-tab"
          :class="{ 'is-active': activeTab === tab.key }"
          :aria-selected="activeTab === tab.key"
          @click="activeTab = tab.key"
        >
          {{ tab.label }}
        </button>
      </div>
      <div v-if="activeTab === 'returns' && bars.length" class="returns-controls">
        <label class="returns-toggle">
          <input v-model="excludeFlat" type="checkbox" />
          排除零收益/空仓期
        </label>
        <span class="returns-stats">
          样本 {{ dist.usedBars }} 期 · 正/负/平 {{ dist.positive }}/{{ dist.negative }}/{{ dist.flat }} · 偏度
          {{ formatMoment(dist.skewness) }} · 超额峰度 {{ formatMoment(dist.excessKurtosis) }}
        </span>
      </div>
    </div>
    <div v-if="hasChartData" ref="chartContainer" class="chart" role="img" :aria-label="chartLabel" />
    <a-empty v-else :description="emptyDescription" />
  </div>
</template>

<script setup lang="ts">
import { marketColors } from "@/utils/market-colors";
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import type VChart from "@visactor/vchart";
import type { ReplayBar } from "@/api/strategy/types";
import { formatInstant, msToWallClock, toInstantMs, zoneSuffix } from "@/utils/time-zone";
import { drawdownSeries, equityExposureSeries, equitySummary, returnDistribution } from "@/views/strategy/replay/model";

export type ReplayChartTab = "equity" | "drawdown" | "returns";

const props = defineProps<{
  replayId: string;
  bars: ReplayBar[];
  usesSwap: boolean;
  zone: string;
  initialEquity?: number;
  bankruptAt?: string;
}>();

const tabs: { key: ReplayChartTab; label: string }[] = [
  { key: "equity", label: "权益与仓位" },
  { key: "drawdown", label: "水下回撤" },
  { key: "returns", label: "收益分布" }
];

const activeTab = ref<ReplayChartTab>("equity");
const excludeFlat = ref(false);
const chartContainer = ref<HTMLElement>();

let chart: VChart | null = null;
let renderedTab: ReplayChartTab | null = null;
let renderedReplayId = "";
let renderedUsesSwap = false;
let renderedZone = "";
let renderSeq = 0;
let unmounted = false;

// 图表库体积很大（约 2MB）：第一次真正要画曲线时才加载，回放列表与创建表单不必等它；加载失败时清空缓存以便重试。
let chartLibrary: Promise<typeof import("@visactor/vchart").default> | null = null;
function loadChartLibrary() {
  if (!chartLibrary) {
    chartLibrary = import("@visactor/vchart")
      .then(mod => mod.default)
      .catch(err => {
        chartLibrary = null;
        throw err;
      });
  }
  return chartLibrary;
}

const dist = computed(() => returnDistribution(props.bars, { excludeFlat: excludeFlat.value, bankruptAt: props.bankruptAt }));
const hasChartData = computed(() => {
  if (!props.bars.length) return false;
  if (activeTab.value === "returns") return dist.value.bins.length > 0;
  return true;
});
const emptyDescription = computed(() => {
  if (!props.bars.length) return "暂无周期记录";
  return "过滤零收益/空仓期后暂无样本";
});
const chartLabel = computed(() => {
  if (activeTab.value === "drawdown") {
    const points = drawdownSeries(props.bars, props.initialEquity);
    const worst = points.reduce((minVal, point) => Math.min(minVal, point.drawdown), 0);
    return `水下回撤曲线：共 ${points.length} 根，最大回撤 ${(Math.abs(worst) * 100).toFixed(2)}%`;
  }
  if (activeTab.value === "returns") {
    return `周期收益分布：共 ${dist.value.usedBars} 个样本，正 ${dist.value.positive} / 负 ${dist.value.negative} / 平 ${dist.value.flat}`;
  }
  return equitySummary(props.bars, props.zone);
});

function timeLabel(time: unknown): string {
  const value = typeof time === "number" ? time : Number(time);
  return Number.isFinite(value) ? formatInstant(value, props.zone) : "";
}

function formatPct(value: unknown, digits = 2): string {
  const num = Number(value);
  return Number.isFinite(num) ? `${(num * 100).toFixed(digits)}%` : "-";
}

function formatNum(value: unknown, digits = 4): string {
  const num = Number(value);
  return Number.isFinite(num) ? num.toFixed(digits) : "-";
}

function formatMoment(value: number | null): string {
  return value !== null && Number.isFinite(value) ? value.toFixed(2) : "-";
}

function releaseChart() {
  const current = chart;
  chart = null;
  renderedTab = null;
  if (!current) return;
  try {
    current.release();
  } catch (err) {
    console.error("Failed to release VChart", err);
  }
}

function buildEquitySpec() {
  const { equity, exposure } = equityExposureSeries(props.bars, props.usesSwap);
  if (!equity.length) return null;
  const zoneTitle = `时间（${zoneSuffix(equity[0].time, props.zone)}）`;
  const exposureTitle = props.usesSwap ? "敞口率" : "仓位利用率";
  return {
    type: "common",
    data: [
      { id: "equity", values: equity },
      { id: "exposure", values: exposure }
    ],
    series: [
      {
        id: "equity-series",
        name: "权益",
        type: "line",
        dataId: "equity",
        xField: "time",
        yField: "value",
        line: { style: { lineWidth: 2, stroke: "#165dff" } },
        point: { visible: false }
      },
      {
        id: "exposure-series",
        type: "line",
        dataId: "exposure",
        xField: "time",
        yField: "ratio",
        seriesField: "series",
        line: { style: { lineWidth: 1.5, lineDash: [4, 3] } },
        point: { visible: false }
      }
    ],
    axes: [
      // VChart 的时间轴只认本地和 UTC：横轴用毫秒的线性轴，刻度和提示框按空间时区格式化，时区写在轴标题上。
      // 不固定 min/max：运行中的回放轮询追加数据时横轴跟着延伸。
      {
        orient: "bottom",
        type: "linear",
        zero: false,
        nice: false,
        title: { visible: true, text: zoneTitle },
        label: { formatMethod: (text: string | string[]) => axisTime(Number(text)) }
      },
      { orient: "left", type: "linear", seriesId: ["equity-series"], zero: false, title: { visible: true, text: "权益" } },
      {
        orient: "right",
        type: "linear",
        seriesId: ["exposure-series"],
        zero: true,
        title: { visible: true, text: exposureTitle },
        label: { formatMethod: (text: string | string[]) => formatPct(text, 0) }
      }
    ],
    legends: { visible: true, orient: "top" },
    tooltip: {
      mark: {
        title: { value: (datum: any) => timeLabel(datum?.time) },
        content: [
          {
            key: (datum: any) => (datum?.series ? String(datum.series) : "权益"),
            value: (datum: any) => (datum?.series ? formatPct(datum?.ratio) : formatNum(datum?.value))
          }
        ]
      },
      dimension: {
        title: { value: (datum: any) => timeLabel(datum?.time) },
        content: [
          {
            key: (datum: any) => (datum?.series ? String(datum.series) : "权益"),
            value: (datum: any) => (datum?.series ? formatPct(datum?.ratio) : formatNum(datum?.value))
          }
        ]
      }
    }
  };
}

/** 横轴刻度：回放跨年时写年份、不写时分（只有几天的除外，否则刻度都是同一天），否则写月-日 时:分。 */
function axisTime(ms: number): string {
  const text = msToWallClock(ms, props.zone, "minute");
  // 运行中的回放会追加数据，区间按当前全部周期取
  const first = toInstantMs(props.bars[0]?.bar_end_time) ?? ms;
  const last = toInstantMs(props.bars.at(-1)?.bar_end_time) ?? ms;
  const long = last - first > 14 * 86_400_000;
  const crossYear =
    long && msToWallClock(first, props.zone, "date").slice(0, 4) !== msToWallClock(last, props.zone, "date").slice(0, 4);
  return crossYear ? text.slice(0, 10) : text.slice(5);
}

function buildDrawdownSpec() {
  const points = drawdownSeries(props.bars, props.initialEquity);
  if (!points.length) return null;
  return {
    type: "area",
    data: [{ id: "drawdown", values: points }],
    xField: "time",
    yField: "drawdown",
    area: { style: { fill: marketColors().down, fillOpacity: 0.24 } },
    line: { style: { lineWidth: 1.5, stroke: marketColors().down } },
    point: { visible: false },
    axes: [
      {
        orient: "bottom",
        type: "linear",
        zero: false,
        nice: false,
        title: { visible: true, text: `时间（${zoneSuffix(points[0].time, props.zone)}）` },
        label: { formatMethod: (text: string | string[]) => axisTime(Number(text)) }
      },
      {
        orient: "left",
        type: "linear",
        max: 0,
        title: { visible: true, text: "水下回撤" },
        label: { formatMethod: (text: string | string[]) => formatPct(text, 1) }
      }
    ],
    tooltip: {
      mark: {
        title: { value: (datum: any) => timeLabel(datum?.time) },
        content: [
          { key: "当前回撤", value: (datum: any) => formatPct(datum?.drawdown) },
          { key: "当前权益", value: (datum: any) => formatNum(datum?.equity) },
          { key: "历史峰值", value: (datum: any) => formatNum(datum?.peak) }
        ]
      },
      dimension: {
        title: { value: (datum: any) => timeLabel(datum?.time) },
        content: [
          { key: "当前回撤", value: (datum: any) => formatPct(datum?.drawdown) },
          { key: "当前权益", value: (datum: any) => formatNum(datum?.equity) },
          { key: "历史峰值", value: (datum: any) => formatNum(datum?.peak) }
        ]
      }
    }
  };
}

function buildReturnsSpec() {
  const result = dist.value;
  if (!result.bins.length) return null;
  const minBound = result.bins[0].start;
  const maxBound = result.bins[result.bins.length - 1].end;
  const markLines: any[] = [];
  if (result.mean !== null) {
    markLines.push({
      x: result.mean,
      clip: true,
      line: { style: { stroke: "#165dff", lineDash: [4, 3], lineWidth: 1.5 } },
      label: { visible: true, text: `均值 ${formatPct(result.mean)}`, position: "insideEndTop", confine: true }
    });
    if (result.stdDev !== null && result.stdDev > 0) {
      const minusSigma = result.mean - result.stdDev;
      const plusSigma = result.mean + result.stdDev;
      if (minusSigma >= minBound && minusSigma <= maxBound) {
        markLines.push({
          x: minusSigma,
          clip: true,
          line: { style: { stroke: "#ff7d00", lineDash: [3, 3], lineWidth: 1 } },
          label: { visible: true, text: "-1σ", position: "insideEndTop", confine: true }
        });
      }
      if (plusSigma >= minBound && plusSigma <= maxBound) {
        markLines.push({
          x: plusSigma,
          clip: true,
          line: { style: { stroke: "#ff7d00", lineDash: [3, 3], lineWidth: 1 } },
          label: { visible: true, text: "+1σ", position: "insideEndTop", confine: true }
        });
      }
    }
  }
  const returnTooltip = {
    title: { value: (datum: any) => `${formatPct(datum?.start)} ~ ${formatPct(datum?.end)}` },
    content: [{ key: "周期数", value: (datum: any) => String(datum?.count ?? 0) }]
  };
  return {
    type: "histogram",
    data: [{ id: "returns", values: result.bins }],
    xField: "start",
    x2Field: "end",
    yField: "count",
    bar: {
      style: {
        fill: (datum: any) => (datum?.positive ? marketColors().up : marketColors().down),
        fillOpacity: 0.78
      }
    },
    markLine: markLines,
    axes: [
      {
        orient: "bottom",
        type: "linear",
        zero: false,
        title: { visible: true, text: "单期收益率" },
        label: { formatMethod: (text: string | string[]) => formatPct(text, 2) }
      },
      { orient: "left", type: "linear", zero: true, title: { visible: true, text: "周期数" } }
    ],
    tooltip: {
      mark: returnTooltip,
      dimension: returnTooltip
    }
  };
}

async function renderOrUpdate() {
  const seq = ++renderSeq;
  await nextTick();
  if (unmounted || seq !== renderSeq) return;
  if (!hasChartData.value || !chartContainer.value) {
    releaseChart();
    return;
  }

  const canIncremental =
    Boolean(chart) &&
    renderedTab === activeTab.value &&
    renderedReplayId === props.replayId &&
    renderedUsesSwap === props.usesSwap &&
    renderedZone === props.zone;

  if (canIncremental && chart && (activeTab.value === "equity" || activeTab.value === "drawdown")) {
    const target = chart;
    try {
      if (activeTab.value === "equity") {
        const { equity, exposure } = equityExposureSeries(props.bars, props.usesSwap);
        await target.updateData("equity", equity);
        if (unmounted || seq !== renderSeq || chart !== target) return;
        await target.updateData("exposure", exposure);
      } else {
        await target.updateData("drawdown", drawdownSeries(props.bars, props.initialEquity));
      }
      return;
    } catch (err) {
      console.error("Failed to update VChart", err);
      if (unmounted || seq !== renderSeq || chart !== target) return;
      // 增量更新异常时释放脏实例并回落走完整重建恢复。
      releaseChart();
    }
  }

  releaseChart();
  let ChartClass: typeof import("@visactor/vchart").default;
  try {
    ChartClass = await loadChartLibrary();
  } catch (err) {
    console.error("Failed to load VChart", err);
    return;
  }
  if (unmounted || seq !== renderSeq || !chartContainer.value || !hasChartData.value) return;

  const spec =
    activeTab.value === "equity" ? buildEquitySpec() : activeTab.value === "drawdown" ? buildDrawdownSpec() : buildReturnsSpec();
  if (!spec) return;

  try {
    chart = new ChartClass(spec as never, { dom: chartContainer.value });
    chart.renderSync();
    renderedTab = activeTab.value;
    renderedReplayId = props.replayId;
    renderedUsesSwap = props.usesSwap;
    renderedZone = props.zone;
  } catch (err) {
    console.error("Failed to render VChart", err);
    releaseChart();
  }
}

watch(
  () =>
    [
      props.replayId,
      props.bars,
      props.bars.length,
      props.usesSwap,
      props.zone,
      props.initialEquity,
      props.bankruptAt,
      activeTab.value,
      excludeFlat.value
    ] as const,
  () => {
    void renderOrUpdate();
  },
  { immediate: true, flush: "post" }
);

onBeforeUnmount(() => {
  unmounted = true;
  renderSeq += 1;
  releaseChart();
});
</script>

<style scoped lang="scss">
.chart-wrap {
  margin-bottom: 12px;
}
.chart-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px 12px;
  margin-bottom: 8px;
}
.chart-tabs {
  display: inline-flex;
  gap: 4px;
  padding: 2px;
  border-radius: 4px;
  background: var(--color-fill-2);
}
.chart-tab {
  padding: 4px 12px;
  border: 0;
  border-radius: 3px;
  color: var(--color-text-2);
  font-size: 12px;
  background: transparent;
  cursor: pointer;
}
.chart-tab.is-active {
  color: rgb(var(--primary-6));
  font-weight: 600;
  background: var(--color-bg-2);
}
.returns-controls {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 12px;
  font-size: 12px;
  color: var(--color-text-2);
}
.returns-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  cursor: pointer;
}
.returns-stats {
  color: var(--color-text-3);
}
.chart {
  min-height: 280px;
  width: 100%;
}
</style>
