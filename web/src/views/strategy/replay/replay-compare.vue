<template>
  <div class="compare">
    <header class="compare-head">
      <div class="compare-head-left">
        <strong
          >对比 {{ replays.length }} 个回放<InfoTip
            :text="
              effectiveAligned
                ? '共同区间模式由服务端按日频内连接对齐（缺失日不补 0、剔除不完整末日），各曲线均从共同锚点归零重算；其中年化收益为几何复利年化，相对基准累计超额为共同区间累计收益之差，年化超额为日超额均值 × 年化天数（线性年化，与 IR 分子一致）。'
                : `各自起点模式：每条曲线从各自的回放起点算起。${benchmark ? '持有 BTC 的曲线按区间最长的那个回放画。' : ''}`
            "
        /></strong>
        <span v-if="effectiveAligned && comparison" class="compare-meta muted">
          共同对齐 {{ comparison.overlap_days }} 日（{{ formatDate(comparison.overlap_start_time) }} →
          {{ formatDate(comparison.overlap_end_time) }} · 年化 {{ comparison.annualization_days }} 天）
        </span>
      </div>
      <div class="compare-actions">
        <a-radio-group v-model="mode" type="button" size="mini">
          <a-radio value="aligned">共同区间对齐</a-radio>
          <a-radio value="individual">各自起点</a-radio>
        </a-radio-group>
        <a-select
          v-if="mode === 'aligned' && !fallbackNotice"
          v-model="benchmarkId"
          size="mini"
          allow-clear
          placeholder="基准回放（可选）"
          style="width: 190px"
        >
          <a-option v-for="(replay, index) in replays" :key="replay.replay_id" :value="replay.replay_id">{{
            labels[index]
          }}</a-option>
        </a-select>
        <a-button size="small" @click="emit('close')">退出对比</a-button>
      </div>
    </header>

    <a-alert v-if="fallbackNotice" type="warning" show-icon class="compare-alert">
      共同区间对齐暂不可用（{{ fallbackNotice }}），已回退为各自起点完整曲线对比。
      <template #action><a-button size="mini" @click="load">重试对齐</a-button></template>
    </a-alert>
    <a-alert v-if="effectiveAligned && comparison?.note" type="info" show-icon class="compare-alert">
      {{ comparison.note }}
    </a-alert>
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
              <span class="swatch" :style="{ background: COLORS[index % COLORS.length] }" />{{ labels[index]
              }}<a-tag v-if="effectiveAligned && comparison?.benchmark_id === replay.replay_id" size="small" color="arcoblue"
                >基准</a-tag
              ><a-tag v-if="effectiveAligned && isBankruptInOverlap(replay.replay_id)" size="small" color="red">爆仓</a-tag>
            </th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in tableRows" :key="row.label">
            <th>{{ row.label }}</th>
            <td v-for="(value, index) in row.values" :key="index">{{ value }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <section v-if="effectiveAligned && comparison" class="compare-card">
      <header class="card-head">
        <div class="card-title">
          <strong>日收益相关系数矩阵</strong>
          <span class="muted">
            {{
              corrTab === "full"
                ? `全样本对齐 ${comparison.full_correlation.samples} 天（结论门槛 ≥ ${comparison.full_correlation.min_samples} 天）`
                : `等权参考组合下跌日 ${comparison.downside_correlation.samples} 天（结论门槛 ≥ ${comparison.downside_correlation.min_samples} 天）`
            }}
          </span>
        </div>
        <div class="card-controls">
          <a-tag v-if="maxCorr !== null" size="small" :color="maxCorr >= 0.7 ? 'red' : maxCorr <= 0.3 ? 'green' : 'orangered'">
            最高两两相关 {{ maxCorr.toFixed(2) }}
          </a-tag>
          <a-radio-group v-model="corrTab" type="button" size="mini">
            <a-radio value="full">全样本（{{ comparison.full_correlation.samples }} 天）</a-radio>
            <a-radio value="downside">组合下跌日（{{ comparison.downside_correlation.samples }} 天）</a-radio>
          </a-radio-group>
        </div>
      </header>

      <a-alert v-if="activeMatrix.insufficient_sample" type="warning" show-icon class="compare-alert">
        样本不足（当前 {{ activeMatrix.samples }} 天 &lt;
        {{ activeMatrix.min_samples }} 天门槛），相关系数统计噪声大，已置灰展示且不出高/低相关结论。
      </a-alert>

      <div class="compare-scroll">
        <table class="corr-table tx-num" :class="{ 'corr-muted': activeMatrix.insufficient_sample }">
          <thead>
            <tr>
              <th>回放</th>
              <th v-for="row in activeMatrix.rows" :key="row.replay_id">{{ labelById[row.replay_id] || row.replay_id }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(row, i) in activeMatrix.rows" :key="row.replay_id">
              <th>{{ labelById[row.replay_id] || row.replay_id }}</th>
              <td
                v-for="(val, j) in row.values"
                :key="j"
                :class="`corr-${correlationCellTone(val, activeMatrix.insufficient_sample, i === j)}`"
              >
                {{ formatCorr(val) }}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>

    <section v-if="effectiveAligned && comparison" class="compare-card">
      <header class="card-head">
        <div class="card-title">
          <strong>策略池边际贡献预览（Performance Comparison）</strong>
          <span class="muted">评估将一条候选策略按固定比例加入现有基准组合前后的近似收益与风险变化</span>
        </div>
      </header>

      <div class="marginal-form">
        <div class="marginal-field">
          <span class="field-label">候选策略</span>
          <a-select v-model="candidateId" size="small" style="width: 210px">
            <a-option v-for="(replay, index) in replays" :key="replay.replay_id" :value="replay.replay_id">{{
              labels[index]
            }}</a-option>
          </a-select>
        </div>
        <div class="marginal-field">
          <span class="field-label">候选占比（%）</span>
          <a-input-number v-model="candidateWeightPct" size="small" :min="1" :max="99" :step="5" style="width: 110px" />
        </div>
        <div class="marginal-field marginal-weights">
          <span class="field-label">基准组合相对权重（自动归一化）</span>
          <div class="weight-inputs">
            <label v-for="base in baseCandidates" :key="base.replay_id" class="weight-item">
              <span>{{ labelById[base.replay_id] }}</span>
              <a-input-number
                :model-value="baseWeights[base.replay_id] ?? 1"
                size="mini"
                :min="0"
                :max="100"
                :step="0.5"
                style="width: 78px"
                @update:model-value="(val: number | undefined) => setBaseWeight(base.replay_id, val)"
              />
            </label>
          </div>
        </div>
        <a-button type="primary" size="small" :loading="marginalLoading" :disabled="loading" @click="runMarginal"
          >计算边际贡献</a-button
        >
      </div>

      <a-alert v-if="marginalError" type="error" show-icon class="compare-alert">{{ marginalError }}</a-alert>

      <template v-if="marginalResult">
        <a-alert type="info" show-icon class="compare-alert">{{ marginalResult.note }}</a-alert>
        <div class="marginal-corr muted">
          <span>
            生效基准权重：<strong>{{ appliedWeightsText }}</strong>
          </span>
          <span>
            候选与原基准全样本相关：
            <strong>{{
              comparison.full_correlation.insufficient_sample
                ? "样本不足（暂不出结论）"
                : formatCorr(marginalResult.candidate_base_correlation)
            }}</strong>
          </span>
          <span>
            原基准下跌日相关（{{ marginalResult.base_downside_samples }} 天）：
            <strong>{{
              marginalResult.base_downside_samples < downsideMinSamples
                ? "样本不足（暂不出结论）"
                : formatCorr(marginalResult.candidate_base_downside_correlation)
            }}</strong>
          </span>
        </div>
        <div class="compare-scroll">
          <table class="compare-table tx-num">
            <thead>
              <tr>
                <th>指标</th>
                <th>加入前（基准组合）</th>
                <th>加入后（含 {{ candidateWeightLabel }} 候选）</th>
                <th>变化（Delta）</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in marginalRows" :key="row.label">
                <th>{{ row.label }}</th>
                <td>{{ row.before }}</td>
                <td>{{ row.after }}</td>
                <td :class="row.deltaClass">{{ row.delta }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import type VChart from "@visactor/vchart";
import { RequestError } from "@/api/http";
import { ErrorCode } from "@/api/ret-info";
import { compareReplays } from "@/api/strategy";
import type { MarginalContribution, Replay, ReplayBar, ReplayComparison, Strategy } from "@/api/strategy/types";
import InfoTip from "@/components/info-tip/index.vue";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { formatInstant, msToWallClock, toInstantMs, zoneSuffix } from "@/utils/time-zone";
import {
  BENCHMARK_LABEL,
  benchmarkPoints,
  compareAlignedRows,
  compareRows,
  compareSeriesToPoints,
  correlationCellTone,
  maxPairwiseCorrelation,
  readAllBars,
  returnPoints,
  type ComparePoint
} from "@/views/strategy/replay/compare-model";
import { normalizeZero, parseMetrics, replaySourceLabel } from "@/views/strategy/replay/model";

defineOptions({ name: "ReplayCompare" });

/** 多回放对比页：默认调用服务端 CompareReplays 做共同区间日频对齐、双相关矩阵与边际贡献预览；无法对齐时平滑回退至各自起点曲线。 */
const props = defineProps<{ replays: Replay[]; strategies: Strategy[]; zone: string; benchmark: boolean }>();
const emit = defineEmits<{ close: [] }>();

const COLORS = ["#165dff", "#ff7d00", "#722ed1", "#0fc6c2", "#eb2f96"];
const BENCHMARK_COLOR = "#86909c";

const labels = computed(() =>
  props.replays.map(item => `${replaySourceLabel(item, props.strategies)} · ${item.replay_id.slice(-4)}`)
);
const labelById = computed<Record<string, string>>(() =>
  Object.fromEntries(props.replays.map((item, idx) => [item.replay_id, labels.value[idx]]))
);

const mode = ref<"aligned" | "individual">("aligned");
const benchmarkId = ref<string | undefined>(undefined);
const corrTab = ref<"full" | "downside">("full");
const comparison = ref<ReplayComparison | null>(null);
const fallbackNotice = ref("");

const host = ref<HTMLElement>();
const loading = ref(false);
const error = ref("");
const requests = createLatestRequestGuard();
const marginalGuard = createLatestRequestGuard();
let chart: VChart | null = null;
// 保留最近一次已加载的数据（用于策略目录异步就绪时就地重绘图例，不重复发 RPC 或清掉边际贡献）。
let lastAlignedBtcPoints: ComparePoint[] = [];
let lastIndividualData: { barsList: ReplayBar[][]; btcPoints: ComparePoint[] } | null = null;
let pendingLabelRerender = false;

// 边际贡献输入与结果状态
const candidateId = ref("");
const candidateWeightPct = ref(20);
const baseWeights = ref<Record<string, number>>({});
const marginalLoading = ref(false);
const marginalError = ref("");
const marginalResult = ref<MarginalContribution | null>(null);

const effectiveAligned = computed(() => mode.value === "aligned" && !fallbackNotice.value && Boolean(comparison.value));
const baseCandidates = computed(() => props.replays.filter(r => r.replay_id !== candidateId.value));
const activeMatrix = computed(() =>
  corrTab.value === "full"
    ? (comparison.value?.full_correlation ?? { samples: 0, min_samples: 60, insufficient_sample: true, rows: [] })
    : (comparison.value?.downside_correlation ?? { samples: 0, min_samples: 20, insufficient_sample: true, rows: [] })
);
const downsideMinSamples = computed(() => comparison.value?.downside_correlation.min_samples || 20);
const maxCorr = computed(() => maxPairwiseCorrelation(activeMatrix.value));
const tableRows = computed(() =>
  effectiveAligned.value && comparison.value
    ? compareAlignedRows(comparison.value, props.replays)
    : compareRows(props.replays, props.zone)
);

function isBankruptInOverlap(replayId: string): boolean {
  return Boolean(comparison.value?.items.find(item => item.replay_id === replayId)?.bankrupt_in_overlap);
}

function invalidateMarginal(clearResult: boolean) {
  marginalGuard.invalidate();
  marginalLoading.value = false;
  marginalError.value = "";
  if (clearResult) marginalResult.value = null;
}

function resetMarginalInputs() {
  invalidateMarginal(true);
  const ids = props.replays.map(r => r.replay_id);
  if (!ids.includes(candidateId.value)) {
    candidateId.value = ids[ids.length - 1] ?? "";
  }
  const nextWeights: Record<string, number> = {};
  for (const id of ids) {
    if (id !== candidateId.value) {
      nextWeights[id] = baseWeights.value[id] ?? 1;
    }
  }
  baseWeights.value = nextWeights;
}

function setBaseWeight(replayId: string, raw: number | undefined) {
  const num = Number(raw);
  baseWeights.value = { ...baseWeights.value, [replayId]: Number.isFinite(num) && num >= 0 ? num : 0 };
  invalidateMarginal(true);
}

watch(candidateId, () => {
  invalidateMarginal(true);
  const next: Record<string, number> = {};
  for (const item of props.replays) {
    if (item.replay_id !== candidateId.value) {
      next[item.replay_id] = baseWeights.value[item.replay_id] ?? 1;
    }
  }
  baseWeights.value = next;
});

watch(candidateWeightPct, () => {
  invalidateMarginal(true);
});

function formatDate(raw: string): string {
  const ms = toInstantMs(raw);
  return ms === null ? "—" : msToWallClock(ms, props.zone, "date");
}

function formatCorr(val: number | null | undefined): string {
  if (val === null || val === undefined || !Number.isFinite(val)) return "—";
  return normalizeZero(val, 2).toFixed(2);
}

function fmtPct(val: number | null | undefined): string {
  if (val === null || val === undefined || !Number.isFinite(val)) return "—";
  return `${normalizeZero(val * 100, 2).toFixed(2)}%`;
}

function fmtSignedPct(val: number | null | undefined): string {
  if (val === null || val === undefined || !Number.isFinite(val)) return "—";
  const cleaned = normalizeZero(val * 100, 2);
  return `${cleaned > 0 ? "+" : ""}${cleaned.toFixed(2)}%`;
}

function fmtNum(val: number | null | undefined): string {
  if (val === null || val === undefined || !Number.isFinite(val)) return "—";
  return normalizeZero(val, 2).toFixed(2);
}

function fmtSignedNum(val: number | null | undefined): string {
  if (val === null || val === undefined || !Number.isFinite(val)) return "—";
  const cleaned = normalizeZero(val, 2);
  return `${cleaned > 0 ? "+" : ""}${cleaned.toFixed(2)}`;
}

function deltaTone(delta: number | null | undefined, higherIsBetter: boolean): string {
  if (delta === null || delta === undefined || !Number.isFinite(delta)) return "";
  const cleaned = normalizeZero(delta, 4);
  if (cleaned === 0) return "";
  const improved = higherIsBetter ? cleaned > 0 : cleaned < 0;
  return improved ? "up" : "down";
}

const candidateWeightLabel = computed(() => {
  const w = marginalResult.value?.candidate_weight ?? 0;
  return `${normalizeZero(w * 100, 1).toFixed(1)}%`;
});

const appliedWeightsText = computed(() => {
  const m = marginalResult.value;
  if (!m) return "—";
  return Object.entries(m.normalized_base_weights)
    .map(([id, w]) => `${labelById.value[id] || id} ${normalizeZero(w * 100, 1).toFixed(1)}%`)
    .join(" / ");
});

const marginalRows = computed(() => {
  const m = marginalResult.value;
  if (!m) return [];
  return [
    {
      label: "共同区间累计收益",
      before: fmtPct(m.before.total_return),
      after: fmtPct(m.after.total_return),
      delta: fmtSignedPct(m.delta_total_return),
      deltaClass: deltaTone(m.delta_total_return, true)
    },
    {
      label: "年化收益",
      before: fmtPct(m.before.annualized_return),
      after: fmtPct(m.after.annualized_return),
      delta: fmtSignedPct(m.delta_annualized_return),
      deltaClass: deltaTone(m.delta_annualized_return, true)
    },
    {
      label: "年化波动率",
      before: fmtPct(m.before.annualized_volatility),
      after: fmtPct(m.after.annualized_volatility),
      delta: fmtSignedPct(m.delta_annualized_volatility),
      deltaClass: deltaTone(m.delta_annualized_volatility, false)
    },
    {
      label: "日频夏普",
      before: fmtNum(m.before.daily_sharpe_ratio),
      after: fmtNum(m.after.daily_sharpe_ratio),
      delta: fmtSignedNum(m.delta_daily_sharpe_ratio),
      deltaClass: deltaTone(m.delta_daily_sharpe_ratio, true)
    },
    {
      label: "最大回撤",
      before: fmtPct(m.before.max_drawdown),
      after: fmtPct(m.after.max_drawdown),
      delta: fmtSignedPct(m.delta_max_drawdown),
      deltaClass: deltaTone(m.delta_max_drawdown, false)
    }
  ];
});

async function runMarginal() {
  if (loading.value || mode.value !== "aligned" || !comparison.value || !candidateId.value) return;
  const activeWeights: Record<string, number> = {};
  for (const item of baseCandidates.value) {
    const w = Number(baseWeights.value[item.replay_id] ?? 0);
    if (Number.isFinite(w) && w > 0) activeWeights[item.replay_id] = w;
  }
  if (!Object.keys(activeWeights).length) {
    marginalError.value = "请至少为一个基准组合回放填写大于 0 的权重";
    return;
  }
  const candWeight = Number(candidateWeightPct.value) / 100;
  if (!Number.isFinite(candWeight) || candWeight <= 0 || candWeight >= 1) {
    marginalError.value = "候选占比需在 1%～99% 之间";
    return;
  }
  const req = marginalGuard.begin();
  marginalLoading.value = true;
  marginalError.value = "";
  try {
    // 仅请求边际贡献，不携带 benchmark_id 也不覆写由 load() 独占维护的 comparison 状态，彻底消除并发竞态。
    const res = await compareReplays({
      replay_ids: props.replays.map(r => r.replay_id),
      base_weights: activeWeights,
      candidate_id: candidateId.value,
      candidate_weight: candWeight
    });
    if (!req.isLatest() || mode.value !== "aligned" || !comparison.value) return;
    marginalResult.value = res.marginal;
  } catch (cause) {
    if (!req.isLatest() || mode.value !== "aligned") return;
    marginalResult.value = null;
    marginalError.value = cause instanceof Error && cause.message ? cause.message : "计算边际贡献失败";
  } finally {
    if (req.isLatest()) marginalLoading.value = false;
  }
}

function release() {
  chart?.release();
  chart = null;
}

function isAlignmentFallbackError(cause: unknown): boolean {
  if (cause instanceof RequestError) {
    return cause.hasCode(ErrorCode.INVALID_PARAM);
  }
  const msg = cause instanceof Error ? cause.message : "";
  return Boolean(msg) && !/timeout|network|fetch|50\d|unavailable|暂不可用|超时/i.test(msg);
}

function buildIndividualPoints(data: { barsList: ReplayBar[][]; btcPoints: ComparePoint[] }): ComparePoint[] {
  const series = props.replays.map((replay, index) =>
    returnPoints(data.barsList[index] ?? [], parseMetrics(replay.metrics_json)?.initial_equity, labels.value[index])
  );
  return [...series.flat(), ...data.btcPoints];
}

function rerenderCurrentChart() {
  if (effectiveAligned.value && comparison.value) {
    const latest = requests.begin();
    void render([...compareSeriesToPoints(comparison.value, labelById.value), ...lastAlignedBtcPoints], latest.isLatest).catch(
      cause => {
        if (!latest.isLatest()) return;
        release();
        error.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
      }
    );
    return;
  }
  if (!effectiveAligned.value && lastIndividualData) {
    const latest = requests.begin();
    void render(buildIndividualPoints(lastIndividualData), latest.isLatest).catch(cause => {
      if (!latest.isLatest()) return;
      release();
      error.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
    });
  }
}

async function loadIndividualCurves(request: ReturnType<typeof requests.begin>) {
  const [barsList, btcPoints] = await Promise.all([
    Promise.all(props.replays.map(replay => readAllBars(replay.replay_id))),
    props.benchmark ? benchmarkPoints(longest(props.replays)).catch(() => []) : []
  ]);
  if (!request.isLatest()) return;
  lastIndividualData = { barsList, btcPoints };
  // 在全部曲线读取完成后统一读取最新 labels，避免加载期间策略名到达导致数据 series 与 color.domain 不一致。
  await render(buildIndividualPoints(lastIndividualData), request.isLatest);
}

async function load() {
  const request = requests.begin();
  // 每次重拉对比都作废在途边际请求（切回各自起点时同步清掉旧边际结果；仅切换基准时保留已算出的边际贡献）。
  invalidateMarginal(mode.value !== "aligned");
  loading.value = true;
  error.value = "";
  fallbackNotice.value = "";
  lastAlignedBtcPoints = [];
  lastIndividualData = null;
  pendingLabelRerender = false;
  try {
    if (mode.value === "aligned") {
      let res: ReplayComparison | null = null;
      try {
        res = await compareReplays({
          replay_ids: props.replays.map(r => r.replay_id),
          benchmark_id: benchmarkId.value || undefined
        });
      } catch (alignedErr) {
        if (!request.isLatest()) return;
        comparison.value = null;
        invalidateMarginal(true);
        if (isAlignmentFallbackError(alignedErr)) {
          fallbackNotice.value = alignedErr instanceof Error && alignedErr.message ? alignedErr.message : "无法按共同区间对齐";
          await loadIndividualCurves(request);
          return;
        }
        throw alignedErr;
      }
      if (!request.isLatest() || !res) return;
      comparison.value = res;
      const startMs = toInstantMs(res.overlap_start_time);
      const endMs = toInstantMs(res.overlap_end_time);
      const base =
        props.benchmark && startMs !== null && endMs !== null
          ? await benchmarkPoints(longest(props.replays), { startMs, endMs }).catch(() => [])
          : [];
      if (!request.isLatest()) return;
      lastAlignedBtcPoints = base;
      // render() 在独立阶段执行，图表加载失败不会丢弃已返回的指标/矩阵或误报为“无法对齐”。
      await render([...compareSeriesToPoints(res, labelById.value), ...base], request.isLatest);
      return;
    }
    comparison.value = null;
    await loadIndividualCurves(request);
  } catch (cause) {
    if (!request.isLatest()) return;
    release();
    error.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
  } finally {
    if (request.isLatest()) {
      loading.value = false;
      if (pendingLabelRerender) {
        pendingLabelRerender = false;
        if (!error.value) rerenderCurrentChart();
      }
    }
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
  const { default: ChartClass } = await import("@visactor/vchart");
  await nextTick();
  if (!isLatest() || !host.value) return;
  const times = points.map(item => item.time);
  const [first, last] = minMax(times);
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
        range: [...labels.value.map((_, i) => COLORS[i % COLORS.length]), BENCHMARK_COLOR]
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

watch(
  () => props.replays.map(r => r.replay_id).join(","),
  () => {
    // 回放集合变更时立即清掉旧对比结果，避免等待新响应期间出现表头与旧矩阵行列错位。
    comparison.value = null;
    fallbackNotice.value = "";
    if (benchmarkId.value && !props.replays.some(r => r.replay_id === benchmarkId.value)) {
      benchmarkId.value = undefined;
    }
    resetMarginalInputs();
  },
  { immediate: true }
);

watch(() => [mode.value, benchmarkId.value ?? "", ...props.replays.map(item => item.replay_id)].join(","), load, {
  immediate: true
});

// 策略目录晚于回放到达时（含加载期间到达）就地重绘图例，不重复拉取 RPC 或清空边际贡献。
watch(
  () => labels.value.join(","),
  () => {
    if (loading.value) {
      pendingLabelRerender = true;
      return;
    }
    rerenderCurrentChart();
  }
);

onBeforeUnmount(() => {
  requests.invalidate();
  marginalGuard.invalidate();
  release();
});
</script>

<style src="../../trading/accounts/shared/accounts.css"></style>
<style scoped>
.compare-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: var(--moox-space-3);
  font-size: 15px;
}

.compare-head-left {
  display: flex;
  align-items: baseline;
  gap: 10px;
  flex-wrap: wrap;
}

.compare-meta {
  font-size: 12px;
  font-weight: 400;
}

.compare-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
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

.compare-card {
  margin-top: 16px;
  padding: 12px 14px;
  border: 1px solid var(--color-border-2);
  border-radius: 6px;
  background: var(--color-bg-2);
}

.card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  margin-bottom: 10px;
}

.card-title {
  display: flex;
  align-items: baseline;
  gap: 8px;
  flex-wrap: wrap;
}

.card-title .muted {
  font-size: 12px;
}

.card-controls {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.corr-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}

.corr-table th,
.corr-table td {
  padding: 8px 10px;
  border: 1px solid var(--color-border-2);
  text-align: center;
  white-space: nowrap;
}

.corr-table th:first-child {
  text-align: left;
  color: var(--color-text-2);
  font-weight: 500;
}

.corr-muted {
  opacity: 0.65;
}

.corr-diag {
  background: var(--color-fill-2);
  color: var(--color-text-3);
}

.corr-muted td,
.corr-table td.corr-muted {
  color: var(--color-text-3);
  background: var(--color-fill-1);
}

/* 相关矩阵使用固定风险色板，不随 A 股/港股红涨绿跌反转：高相关警示红、低相关分散绿。 */
.corr-high {
  color: rgb(var(--red-6));
  background: rgba(var(--red-6), 0.12);
  font-weight: 600;
}

.corr-medium {
  color: var(--color-text-1);
  background: rgba(var(--orange-6), 0.1);
}

.corr-low {
  color: rgb(var(--green-6));
  background: rgba(var(--green-6), 0.1);
}

.marginal-form {
  display: flex;
  align-items: flex-end;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 10px;
}

.marginal-field {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.field-label {
  font-size: 12px;
  color: var(--color-text-3);
}

.weight-inputs {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}

.weight-item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-2);
}

.marginal-corr {
  display: flex;
  gap: 20px;
  flex-wrap: wrap;
  font-size: 12px;
  margin-bottom: 6px;
}

.up {
  color: rgb(var(--moox-up));
}

.down {
  color: rgb(var(--moox-down));
}
</style>
