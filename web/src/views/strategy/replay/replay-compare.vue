<template>
  <div class="compare">
    <header class="compare-head">
      <strong
        >对比 {{ replays.length }} 个回放<InfoTip
          :text="`每条曲线从各自的回放起点算起。${benchmark ? '持有 BTC 的曲线按区间最长的那个回放画。' : ''}`"
      /></strong>
      <a-button size="small" @click="emit('close')">退出对比</a-button>
    </header>
    <a-alert v-if="error" type="error" :show-icon="false" class="compare-alert">
      曲线读取失败：{{ error }}<template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-spin :loading="loading" class="compare-chart-wrap">
      <div ref="host" class="compare-chart" role="img" aria-label="各回放的累计收益" />
    </a-spin>
    <div class="compare-scroll">
      <table class="compare-table tx-num">
        <thead>
          <tr>
            <th></th>
            <th v-for="(replay, index) in replays" :key="replay.replay_id">
              <span class="swatch" :style="{ background: COLORS[index] }" />{{ labels[index] }}
            </th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in compareRows(replays, zone)" :key="row.label">
            <th>{{ row.label }}</th>
            <td v-for="(value, index) in row.values" :key="index">{{ value }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import type VChart from "@visactor/vchart";
import type { Replay, Strategy } from "@/api/strategy/types";
import InfoTip from "@/components/info-tip/index.vue";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { formatInstant, msToWallClock, zoneSuffix } from "@/utils/time-zone";
import {
  BENCHMARK_LABEL,
  benchmarkPoints,
  compareRows,
  readAllBars,
  returnPoints,
  type ComparePoint
} from "@/views/strategy/replay/compare-model";
import { parseMetrics, replaySourceLabel } from "@/views/strategy/replay/model";

defineOptions({ name: "ReplayCompare" });

/** 几个回放画在一张累计收益图上，指标并排成表。benchmark 为真时叠加持有 BTC 的曲线。 */
const props = defineProps<{ replays: Replay[]; strategies: Strategy[]; zone: string; benchmark: boolean }>();
const emit = defineEmits<{ close: [] }>();

const COLORS = ["#165dff", "#ff7d00", "#722ed1", "#0fc6c2", "#eb2f96"];
const BENCHMARK_COLOR = "#86909c";
// 同一个策略的几次回放名称相同：后面带上编号后四位区分
const labels = computed(() =>
  props.replays.map(item => `${replaySourceLabel(item, props.strategies)} · ${item.replay_id.slice(-4)}`)
);
const host = ref<HTMLElement>();
const loading = ref(false);
const error = ref("");
const requests = createLatestRequestGuard();
let chart: VChart | null = null;

function release() {
  chart?.release();
  chart = null;
}

async function load() {
  const request = requests.begin();
  loading.value = true;
  error.value = "";
  try {
    const [series, base] = await Promise.all([
      Promise.all(
        props.replays.map(async (replay, index) =>
          returnPoints(
            await readAllBars(replay.replay_id),
            parseMetrics(replay.metrics_json)?.initial_equity,
            labels.value[index]
          )
        )
      ),
      // 基准只是参照，读不到就不画
      props.benchmark ? benchmarkPoints(longest(props.replays)).catch(() => []) : []
    ]);
    if (!request.isLatest()) return;
    await render([...series.flat(), ...base], request.isLatest);
  } catch (cause) {
    if (!request.isLatest()) return;
    // 上一次对比的曲线不能留在报错下面
    release();
    error.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

/** 基准按区间最长的那个回放取。 */
function longest(replays: Replay[]): Replay {
  const span = (item: Replay) => Number(item.end_time) - Number(item.start_time);
  return replays.reduce((best, item) => (span(item) > span(best) ? item : best));
}

async function render(points: ComparePoint[], isLatest: () => boolean) {
  release();
  if (!points.length) return;
  // 图表库很大，用到时才加载
  const { default: ChartClass } = await import("@visactor/vchart");
  await nextTick();
  if (!isLatest() || !host.value) return;
  const times = points.map(item => item.time);
  const first = Math.min(...minMax(times));
  const last = Math.max(...minMax(times));
  // 区间长时刻度只写日期：两周以上去掉时分，跨年带上年份
  const long = last - first > 14 * 86_400_000;
  const crossYear = msToWallClock(first, props.zone, "date").slice(0, 4) !== msToWallClock(last, props.zone, "date").slice(0, 4);
  const percent = (value: unknown) => `${(Number(value) * 100).toFixed(2)}%`;
  const tooltip = {
    title: { value: (datum: any) => formatInstant(datum?.time, props.zone) },
    content: [{ key: (datum: any) => datum?.series, value: (datum: any) => percent(datum?.value) }]
  };
  chart = new ChartClass(
    {
      type: "line",
      animation: false,
      data: [{ id: "returns", values: points }],
      xField: "time",
      yField: "value",
      seriesField: "series",
      color: {
        type: "ordinal",
        domain: [...labels.value, BENCHMARK_LABEL],
        range: [...COLORS.slice(0, labels.value.length), BENCHMARK_COLOR]
      },
      line: { style: { lineWidth: 1.8, lineDash: (datum: any) => (datum?.series === BENCHMARK_LABEL ? [4, 3] : [0]) } },
      point: { visible: false },
      legends: { visible: true, orient: "top" },
      axes: [
        {
          orient: "bottom",
          type: "linear",
          zero: false,
          nice: false,
          title: { visible: true, text: `时间（${zoneSuffix(first, props.zone)}）` },
          label: {
            formatMethod: (text: string | string[]) => {
              const value = msToWallClock(Number(text), props.zone, "minute");
              return crossYear && long ? value.slice(0, 10) : long ? value.slice(5, 10) : value.slice(5);
            }
          }
        },
        {
          orient: "left",
          type: "linear",
          zero: false,
          title: { visible: true, text: "累计收益" },
          label: { formatMethod: (text: string | string[]) => percent(text) }
        }
      ],
      tooltip: { mark: tooltip, dimension: tooltip }
    } as never,
    { dom: host.value }
  );
  chart.renderSync();
}

/** 周期可能有几万个，不能展开成函数参数，逐个比。 */
function minMax(values: number[]): [number, number] {
  let low = Infinity;
  let high = -Infinity;
  for (const value of values) {
    if (value < low) low = value;
    if (value > high) high = value;
  }
  return [low, high];
}

// 策略名晚于回放读到时图例跟着换
watch(() => [...props.replays.map(item => item.replay_id), ...labels.value].join(","), load, { immediate: true });
onBeforeUnmount(() => {
  requests.invalidate();
  release();
});
</script>

<style src="../../trading/accounts/shared/accounts.css"></style>
<style scoped>
.compare-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: var(--moox-space-3);
  font-size: 16px;
}

.compare-alert {
  margin-bottom: var(--moox-space-2);
}

.compare-chart-wrap {
  display: block;
}

.compare-chart {
  height: 360px;
}

.compare-scroll {
  overflow-x: auto;
}

.compare-table {
  width: 100%;
  margin-top: var(--moox-space-3);
  border-collapse: collapse;
  font-size: 13px;
}

.compare-table th,
.compare-table td {
  padding: 8px 12px;
  border-bottom: 1px solid var(--color-border-2);
  text-align: right;
  white-space: nowrap;
}

.compare-table th:first-child {
  color: var(--color-text-3);
  font-weight: 400;
  text-align: left;
}

.swatch {
  display: inline-block;
  width: 10px;
  height: 10px;
  margin-right: 6px;
  border-radius: 2px;
}
</style>
