<template>
  <div class="perf-panel">
    <div class="perf-controls">
      <a-radio-group v-model="view" type="button" size="mini" aria-label="曲线视图">
        <a-radio v-for="item in PERF_VIEW_OPTIONS" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
      </a-radio-group>
      <a-radio-group v-model="range" type="button" size="mini" aria-label="时间范围" @change="load">
        <a-radio v-for="item in PERF_RANGE_OPTIONS" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
      </a-radio-group>
      <label v-if="isCrypto" class="btc-toggle">
        <a-switch v-model="btcDenominated" size="small" aria-label="BTC 本位" @change="load" />
        <span>BTC 本位</span>
      </label>
      <span class="spacer" />
      <a-link v-if="pendingCashflows > 0" status="warning" @click="emit('openCashflows')">
        待核对出入金 {{ pendingCashflows }} 笔
      </a-link>
    </div>

    <div v-if="btcDenominated && view === 'equity'" class="perf-hint tx-muted">
      绝对权益始终以结算币（{{ unit || "USDT" }}）展示；单位净值、收益率与回撤指标已按 BTC 本位折算。
    </div>

    <div v-if="markerCount > 0 && view !== 'drawdown'" class="marker-legend tx-muted">
      <span><i class="dot dot--in" />资金流入</span>
      <span><i class="dot dot--out" />资金流出</span>
      <span><i class="dot dot--reset" />口径重置</span>
    </div>

    <!-- 读取中、失败、没有数据三种状态各占图表的位置，不和空白画布叠在一起 -->
    <div v-show="!loading && !error && hasChartData" ref="container" class="chart" />
    <div v-if="loading" class="chart state"><a-spin /></div>
    <div v-else-if="error" class="chart state">
      <span class="tx-muted">绩效数据读取失败：{{ error }}</span>
      <a-button size="mini" @click="load">重试</a-button>
    </div>
    <a-empty v-else-if="!hasChartData" class="chart state" description="这段时间没有净值曲线数据" />

    <template v-if="perf && !loading && !error">
      <!-- 多周期收益对照 -->
      <div v-if="periodRows.length" class="perf-section">
        <div class="perf-section__title">多周期收益</div>
        <div class="period-grid">
          <div v-for="row in periodRows" :key="row.period" class="period-cell">
            <div class="k">{{ periodLabel(row.period) }}</div>
            <div class="v tx-num" :class="pnlClass(row.return_rate)">{{ fmtPercentText(row.return_rate) }}</div>
            <div class="d tx-num">
              <template v-if="perf.btc_denominated">BTC 本位</template>
              <template v-else-if="row.net_pnl !== undefined && row.net_pnl !== ''">
                {{ fmtSigned(row.net_pnl) }} {{ unit }}
              </template>
              <template v-else>—</template>
            </div>
          </div>
        </div>
      </div>

      <!-- 绩效指标区（克制数字区块，按成立以来的日收盘点计算，不随时间范围变化） -->
      <div v-if="metrics" class="perf-section">
        <div class="perf-section__title">
          <span>绩效指标</span>
          <small class="tx-muted">成立以来共 {{ metrics.trading_days ?? 0 }} 个交易日（按日收盘点计算，不随时间范围变化）</small>
        </div>

        <a-alert v-if="metrics.insufficient_sample_reason" type="info" class="sample-alert" :show-icon="false">
          {{ metrics.insufficient_sample_reason }}
        </a-alert>

        <div class="metrics-grid">
          <div class="metric-item">
            <span class="k">当前净值</span>
            <strong class="v tx-num">{{ fmtNav(perf.current_nav) }}</strong>
            <span class="d">{{ perf.btc_denominated ? "BTC 本位" : unit || "结算币口径" }}</span>
          </div>
          <div class="metric-item" :class="{ 'is-warn': perf.drawdown_exceeds_threshold }">
            <span class="k">
              当前回撤
              <span v-if="perf.drawdown_exceeds_threshold" class="warn-tag">超阈值</span>
            </span>
            <strong class="v tx-num" :class="drawdownClass(metrics.current_drawdown)">
              {{ fmtDrawdown(metrics.current_drawdown) }}
            </strong>
            <span class="d">提醒阈值 {{ fmtUnsignedPercent(perf.drawdown_warning_threshold, 1) }}</span>
          </div>
          <div class="metric-item">
            <span class="k">最大回撤</span>
            <strong class="v tx-num" :class="drawdownClass(metrics.max_drawdown)">
              {{ fmtDrawdown(metrics.max_drawdown) }}
            </strong>
            <span class="d">{{ maxDrawdownDetail }}</span>
          </div>
          <div class="metric-item">
            <span class="k">年化收益 / 波动</span>
            <strong class="v tx-num" :class="pnlClass(metrics.annualized_return)">
              {{ fmtPercentText(metrics.annualized_return) }}
            </strong>
            <span class="d">波动 {{ fmtUnsignedPercent(metrics.annualized_volatility) }}</span>
          </div>
          <div class="metric-item">
            <span class="k">夏普 / 索提诺 / 卡玛</span>
            <strong class="v tx-num">
              {{ fmtRatio(metrics.sharpe_ratio) }} / {{ fmtRatio(metrics.sortino_ratio) }} / {{ fmtRatio(metrics.calmar_ratio) }}
            </strong>
            <span class="d">无风险利率按 0 计</span>
          </div>
          <div class="metric-item">
            <span class="k">日胜率 / 盈亏比</span>
            <strong class="v tx-num">
              {{ fmtUnsignedPercent(metrics.daily_win_rate, 1) }} / {{ fmtRatio(metrics.daily_payoff_ratio) }}
            </strong>
            <span class="d">
              盈 {{ metrics.profit_days ?? 0 }} · 亏 {{ metrics.loss_days ?? 0 }} · 平 {{ metrics.flat_days ?? 0 }} 天
            </span>
          </div>
        </div>
      </div>

      <p class="perf-footnote tx-muted">
        口径说明：单位净值按分钟权益桶递推并剔除已确认出入金，窗口净盈亏不含出入金变动；绩效指标、当前回撤与是否超阈值按成立以来的交易日收盘点计算，水下回撤相对历史高点。
        出入金按分钟归桶，同一分钟内的行情变化忽略；补录 7 天以前的出入金时，那段净值是近似值。
      </p>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { default as VChart } from "@visactor/vchart";
import { getPortfolioPerformance, type GetPortfolioPerformanceRsp } from "@/api/trade";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatInstant } from "@/utils/time-zone";
import { fmtSigned, pnlClass } from "./format";
import {
  PERF_RANGE_OPTIONS,
  PERF_VIEW_OPTIONS,
  buildCurveMarkers,
  buildCurveSeries,
  buildDrawdownSeries,
  buildPerfChartSpec,
  drawdownClass,
  fmtDrawdown,
  fmtNav,
  fmtPercentText,
  fmtRatio,
  fmtUnsignedPercent,
  parseOptionalNumber,
  perfRangeBounds,
  periodLabel,
  type PerfRange,
  type PerfView
} from "./performance-model";

const props = withDefaults(
  defineProps<{
    logicalAccountId?: string;
    isCrypto?: boolean;
    settlementAsset?: string;
    dataVersion?: number;
  }>(),
  { isCrypto: false, settlementAsset: "", dataVersion: 0 }
);

const emit = defineEmits<{ (event: "openCashflows"): void }>();

const displayZone = useDisplayZone();
const container = ref<HTMLElement>();
const view = ref<PerfView>("nav");
const range = ref<PerfRange>("30d");
const btcDenominated = ref(false);
const perf = ref<GetPortfolioPerformanceRsp | null>(null);
const loading = ref(false);
const error = ref("");
let chart: VChart | null = null;
let requestSeq = 0;
let renderSeq = 0;

const unit = computed(() => props.settlementAsset || perf.value?.settlement_asset || "");
const metrics = computed(() => perf.value?.metrics ?? null);
const periodRows = computed(() => perf.value?.period_returns || []);
const pendingCashflows = computed(() => perf.value?.pending_cashflow_count ?? 0);

const hasChartData = computed(() => {
  if (!perf.value) return false;
  if (view.value === "drawdown") return buildDrawdownSeries(perf.value.underwater).length > 0;
  return buildCurveSeries(perf.value.curve, view.value, range.value === "all").length > 0;
});

const markerCount = computed(() => {
  if (!perf.value || view.value === "drawdown") return 0;
  const series = buildCurveSeries(perf.value.curve, view.value, range.value === "all");
  return buildCurveMarkers(series, perf.value.cashflows, unit.value).length;
});

const maxDrawdownDetail = computed(() => {
  const m = metrics.value;
  if (!m) return "—";
  const maxDD = parseOptionalNumber(m.max_drawdown);
  if (maxDD === null || maxDD === 0) return "暂无回撤";
  const parts: string[] = [];
  if (m.max_drawdown_days !== undefined && m.max_drawdown_days >= 0) parts.push(`下跌 ${m.max_drawdown_days} 天`);
  if (m.max_drawdown_recovery_days !== undefined && m.max_drawdown_recovery_days !== null) {
    parts.push(`恢复 ${m.max_drawdown_recovery_days} 天`);
  } else if (Number(m.max_drawdown_trough_at) > 0) {
    parts.push("尚未恢复");
  }
  if (Number(m.max_drawdown_trough_at) > 0) {
    parts.push(`谷底 ${formatInstant(m.max_drawdown_trough_at, displayZone.value).slice(0, 10)}`);
  }
  return parts.join(" · ") || "—";
});

function disposeChart() {
  renderSeq += 1;
  chart?.release();
  chart = null;
}

async function renderChart() {
  disposeChart();
  if (loading.value || error.value || !perf.value) return;
  const spec = buildPerfChartSpec(perf.value, view.value, displayZone.value, unit.value, range.value === "all");
  if (!spec) return;
  const seq = renderSeq;
  await nextTick();
  if (seq !== renderSeq || !container.value) return;
  chart = new VChart(spec as never, { dom: container.value });
  chart.renderSync();
}

async function load() {
  const seq = ++requestSeq;
  if (!props.logicalAccountId) {
    loading.value = false;
    perf.value = null;
    error.value = "";
    disposeChart();
    return;
  }
  loading.value = true;
  error.value = "";
  disposeChart();
  try {
    const response = await getPortfolioPerformance({
      logical_account_id: props.logicalAccountId,
      ...perfRangeBounds(range.value, Date.now()),
      btc_denominated: props.isCrypto ? btcDenominated.value : false
    });
    if (seq !== requestSeq) return;
    perf.value = response;
    loading.value = false;
    await renderChart();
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
watch([view, displayZone], () => void renderChart());

onBeforeUnmount(() => {
  requestSeq += 1;
  disposeChart();
});
</script>

<style src="./accounts.css"></style>
<style scoped>
.perf-panel {
  display: grid;
  gap: 12px;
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

.spacer {
  flex: 1;
}

.perf-hint {
  font-size: 12px;
}

.marker-legend {
  display: flex;
  flex-wrap: wrap;
  gap: 14px;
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

.state {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
}

.perf-section {
  display: grid;
  gap: 8px;
  padding-top: 8px;
  border-top: 1px solid var(--color-border-2);
}

.perf-section__title {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text-1);
}

.perf-section__title small {
  font-size: 12px;
  font-weight: 400;
}

.period-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(112px, 1fr));
  gap: 8px;
}

.period-cell {
  padding: 8px 10px;
  border: 1px solid var(--color-border-2);
  border-radius: 4px;
  background: var(--color-fill-1);
}

.period-cell .k {
  font-size: 12px;
  color: var(--color-text-3);
}

.period-cell .v {
  margin-top: 2px;
  font-size: 15px;
  font-weight: 600;
}

.period-cell .d {
  margin-top: 2px;
  font-size: 12px;
  color: var(--color-text-3);
}

.sample-alert {
  font-size: 12px;
}

.metrics-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(185px, 1fr));
  gap: 8px;
}

.metric-item {
  display: grid;
  gap: 2px;
  padding: 8px 10px;
  border: 1px solid var(--color-border-2);
  border-radius: 4px;
}

.metric-item.is-warn {
  border-color: rgb(var(--orange-5));
  background: rgb(var(--orange-1));
}

.metric-item .k {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-3);
}

.metric-item .v {
  font-size: 15px;
  font-weight: 600;
}

.metric-item .d {
  font-size: 12px;
  color: var(--color-text-3);
}

.warn-tag {
  padding: 0 5px;
  border-radius: 3px;
  background: rgb(var(--orange-6));
  color: #ffffff;
  font-size: 11px;
  font-weight: 500;
}

.perf-footnote {
  margin: 0;
  font-size: 12px;
  line-height: 1.5;
}
</style>
