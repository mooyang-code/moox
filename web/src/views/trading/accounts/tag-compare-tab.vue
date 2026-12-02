<template>
  <div class="compare">
    <p class="tab-desc tx-muted">
      把几个组合或标签放在同一张图上，比较谁赚得多、谁回撤大。标签是把几个组合归成一组，看它们合计的净值。
    </p>
    <div class="layout">
      <SectionBlock title="对比对象" flush>
        <template #sub>最多 {{ MAX_TARGETS }} 个</template>
        <template #extra><a-link @click="emit('manageTags')">管理标签</a-link></template>
        <div class="picker">
          <template v-for="group in pickerGroups" :key="group.title">
            <div v-if="group.items.length" class="picker-group">{{ group.title }}</div>
            <label
              v-for="option in group.items"
              :key="option.key"
              class="picker-item"
              :class="{ disabled: !selectedKeys.includes(option.key) && selectedKeys.length >= MAX_TARGETS }"
            >
              <a-checkbox
                :model-value="selectedKeys.includes(option.key)"
                :disabled="!selectedKeys.includes(option.key) && selectedKeys.length >= MAX_TARGETS"
                @change="(checked: boolean | (string | number | boolean)[]) => toggle(option.key, Boolean(checked))"
              />
              <span class="picker-name">
                <i class="dot" :style="{ background: colorOf(option.key) || 'transparent' }" />
                {{ option.label }}
                <span class="tx-muted picker-sub">{{ option.sub }}</span>
              </span>
              <span class="tx-num" :class="pnlClass(navOf(option) === null ? null : navOf(option)! - 1)">{{
                fmtNav(navOf(option), 3)
              }}</span>
            </label>
          </template>
          <p v-if="!compareOptions.length" class="tx-muted empty">当前环境还没有组合。</p>
          <p v-else-if="!pickerGroups[0].items.length" class="tx-muted empty">
            还没有标签。<a-link @click="emit('manageTags')">新建一个</a-link>，把几个组合归成一组看合计净值。
          </p>
        </div>
      </SectionBlock>

      <SectionBlock :title="chartTitle">
        <template #sub>{{ chartSub }}</template>
        <div class="toolbar">
          <a-radio-group v-model="view" type="button" size="small" aria-label="对比视图">
            <a-radio value="return">累计收益率</a-radio>
            <a-radio value="nav">单位净值</a-radio>
            <a-radio value="drawdown">水下回撤</a-radio>
          </a-radio-group>
          <a-radio-group v-model="range" type="button" size="small" aria-label="时间范围" @change="loadComparison">
            <a-radio v-for="item in PERF_RANGE_OPTIONS" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
          </a-radio-group>
          <label v-if="isCrypto" class="btc-toggle">
            <a-switch v-model="btcDenominated" size="small" aria-label="BTC 本位" @change="loadComparison" />
            <span>BTC 本位</span>
          </label>
        </div>

        <a-alert v-if="compareError" type="warning" class="alert" :show-icon="false">{{ compareError }}</a-alert>

        <div v-show="!comparing && hasChartData" ref="chartContainer" class="chart" />
        <div v-if="comparing" class="chart state"><a-spin /></div>
        <a-empty v-else-if="!selectedKeys.length" class="chart state" description="在左侧勾选要对比的标签或组合" />
        <a-empty v-else-if="!hasChartData" class="chart state" description="所选对象在这段时间没有净值数据" />

        <div v-if="metricRows.length" class="tables">
          <table class="cmp tx-num">
            <thead>
              <tr>
                <th>收益</th>
                <th class="r">近 1 天</th>
                <th class="r">近 7 天</th>
                <th class="r">近 30 天</th>
                <th class="r">成立以来</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in metricRows" :key="row.key">
                <td><i class="dot" :style="{ background: colorOf(row.key) }" />{{ row.label }}</td>
                <td class="r" :class="pnlClass(row.return1d)">{{ fmtPercent(row.return1d) }}</td>
                <td class="r" :class="pnlClass(row.return7d)">{{ fmtPercent(row.return7d) }}</td>
                <td class="r" :class="pnlClass(row.return30d)">{{ fmtPercent(row.return30d) }}</td>
                <td class="r" :class="pnlClass(row.returnAll)">{{ fmtPercent(row.returnAll) }}</td>
              </tr>
            </tbody>
          </table>
          <table class="cmp tx-num">
            <thead>
              <tr>
                <th>风险</th>
                <th class="r">当前净值</th>
                <th class="r">当前回撤</th>
                <th class="r">最大回撤</th>
                <th class="r">年化收益</th>
                <th class="r">夏普</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in metricRows" :key="row.key">
                <td><i class="dot" :style="{ background: colorOf(row.key) }" />{{ row.label }}</td>
                <td class="r">{{ fmtNav(row.currentNav) }}</td>
                <td class="r" :class="drawdownClass(row.currentDrawdown)">
                  {{ fmtDrawdown(row.currentDrawdown) }}<span v-if="row.drawdownExceeded" class="warn-mark">超提醒线</span>
                </td>
                <td class="r" :class="drawdownClass(row.maxDrawdown)">{{ fmtDrawdown(row.maxDrawdown) }}</td>
                <td class="r" :class="pnlClass(row.annualizedReturn)">{{ fmtPercent(row.annualizedReturn) }}</td>
                <td class="r">
                  <a-tooltip v-if="row.insufficientReason" :content="row.insufficientReason">
                    <span class="tx-muted">—</span>
                  </a-tooltip>
                  <template v-else>{{ fmtRatio(row.sharpeRatio) }}</template>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <p v-if="metricRows.length" class="foot tx-muted">
          指标按成立以来计算，不随时间范围变化；运行不足 30 个交易日的，年化与夏普显示“—”。
        </p>
      </SectionBlock>
    </div>
  </div>
</template>

<script setup lang="ts">
// 组合对比：左侧常驻勾选列表（标签在上、组合在下），右侧同一张图上的曲线和收益、风险两张对照表。
// 颜色按勾选顺序由图自动分配，不会重复。
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { default as VChart } from "@visactor/vchart";
import { getPortfolioPerformance, type GetPortfolioPerformanceRsp, type LogicalAccount, type PortfolioTag } from "@/api/trade";
import type { Environment } from "@/components/trade-confirm/environment";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { useSpaceStore } from "@/store/modules/space";
import { isCryptoSpace } from "./exposure-model";
import { fmtPercent, pnlClass } from "./shared/format";
import {
  PERF_RANGE_OPTIONS,
  buildComparisonChartSpec,
  comparisonColors,
  drawdownClass,
  fmtDrawdown,
  fmtNav,
  fmtRatio,
  perfRangeBounds,
  type CompareView,
  type ComparisonSeriesInput,
  type PerfRange
} from "./shared/performance-model";
import SectionBlock from "./shared/section-block.vue";
import { buildCompareMetricsRow, buildCompareTargetOptions, type CompareMetricsRow } from "./tag-compare-model";

const MAX_TARGETS = 8;

const props = defineProps<{
  env: Environment;
  tags: PortfolioTag[];
  logicals: LogicalAccount[];
  /** 从管理标签点“对比”进来时要选中的标签 */
  focusTagId?: string;
}>();

const emit = defineEmits<{ (event: "manageTags"): void }>();

const spaceStore = useSpaceStore();
const displayZone = useDisplayZone();
const isCrypto = computed(() => isCryptoSpace(spaceStore.selectedSpaceId));

const compareOptions = computed(() => buildCompareTargetOptions(props.tags, props.logicals, props.env));
const pickerGroups = computed(() => [
  { title: "标签", items: compareOptions.value.filter(item => item.kind === "tag") },
  { title: "组合", items: compareOptions.value.filter(item => item.kind === "logical") }
]);

const selectedKeys = ref<string[]>([]);
const hasInitializedSelection = ref(false);
// 已经应用过的聚焦标签：父页面重读带来新的选项时不再重复勾上
let appliedFocusTagId = "";
const view = ref<CompareView>("return");
const range = ref<PerfRange>("90d");
const btcDenominated = ref(false);
const comparing = ref(false);
const compareError = ref("");
const loadedResults = ref<{ option: (typeof compareOptions.value)[number]; perf: GetPortfolioPerformanceRsp }[]>([]);
const chartContainer = ref<HTMLElement>();
let chart: VChart | null = null;
let compareSeq = 0;
let renderSeq = 0;

// 颜色按勾选顺序分配，曲线、勾选列表和对照表用同一种颜色
const colors = computed(() => comparisonColors(selectedKeys.value));
const colorOf = (key: string) => colors.value.get(key);
// 勾选列表里的净值：组合用列表接口带的值；标签没有现成的值，勾选读到绩效后用读到的当前净值
function navOf(option: (typeof compareOptions.value)[number]): number | null {
  if (option.nav !== null) return option.nav;
  const loaded = loadedResults.value.find(item => item.option.key === option.key);
  const nav = Number(loaded?.perf.current_nav);
  return loaded && loaded.perf.current_nav !== undefined && Number.isFinite(nav) ? nav : null;
}

const chartTitle = computed(() => (view.value === "nav" ? "单位净值" : view.value === "drawdown" ? "水下回撤" : "累计收益率"));
const chartSub = computed(() =>
  view.value === "return" ? "各自从所选范围的第一个点算起" : view.value === "drawdown" ? "距各自历史高点" : "各自成立以来的净值"
);

const metricRows = computed<CompareMetricsRow[]>(() =>
  loadedResults.value.map(({ option, perf }) => buildCompareMetricsRow(option, perf))
);

const chartSpec = computed(() => {
  const inputs: ComparisonSeriesInput[] = loadedResults.value.map(({ option, perf }) => ({
    id: option.key,
    label: option.label,
    color: colorOf(option.key),
    perf
  }));
  return buildComparisonChartSpec(inputs, view.value, displayZone.value, range.value === "all");
});
const hasChartData = computed(() => chartSpec.value !== null);

function toggle(key: string, checked: boolean) {
  if (checked) {
    if (selectedKeys.value.includes(key) || selectedKeys.value.length >= MAX_TARGETS) return;
    selectedKeys.value = [...selectedKeys.value, key];
  } else {
    selectedKeys.value = selectedKeys.value.filter(item => item !== key);
  }
  void loadComparison();
}

function disposeChart() {
  renderSeq += 1;
  chart?.release();
  chart = null;
}

async function renderChart() {
  disposeChart();
  if (comparing.value || !chartSpec.value) return;
  const seq = renderSeq;
  await nextTick();
  if (seq !== renderSeq || !chartContainer.value || !chartSpec.value) return;
  chart = new VChart(chartSpec.value as never, { dom: chartContainer.value });
  chart.renderSync();
}

async function loadComparison() {
  const seq = ++compareSeq;
  const optionMap = new Map(compareOptions.value.map(item => [item.key, item]));
  const targets = selectedKeys.value
    .map(key => optionMap.get(key))
    .filter((item): item is NonNullable<typeof item> => Boolean(item));
  if (!targets.length) {
    comparing.value = false;
    loadedResults.value = [];
    compareError.value = "";
    disposeChart();
    return;
  }

  comparing.value = true;
  compareError.value = "";
  disposeChart();
  try {
    const bounds = perfRangeBounds(range.value, Date.now());
    const useBTC = isCrypto.value ? btcDenominated.value : false;
    const settled = await Promise.allSettled(
      targets.map(async option => {
        const perf = await getPortfolioPerformance({
          ...(option.kind === "tag" ? { tag_id: option.id } : { logical_account_id: option.id }),
          ...bounds,
          btc_denominated: useBTC
        });
        return { option, perf };
      })
    );
    if (seq !== compareSeq) return;
    const ok: typeof loadedResults.value = [];
    const failedNames: string[] = [];
    settled.forEach((result, idx) => {
      if (result.status === "fulfilled") ok.push(result.value);
      else failedNames.push(targets[idx].label);
    });
    loadedResults.value = ok;
    if (failedNames.length) compareError.value = `这些对象读取失败：${failedNames.join("、")}`;
    comparing.value = false;
    await renderChart();
  } finally {
    if (seq === compareSeq) comparing.value = false;
  }
}

watch(isCrypto, value => {
  if (!value && btcDenominated.value) {
    btcDenominated.value = false;
    void loadComparison();
  }
});

watch(
  () => props.env,
  () => {
    hasInitializedSelection.value = false;
  }
);

watch(
  [compareOptions, () => props.focusTagId],
  ([options, focusTagId]) => {
    const valid = new Set(options.map(item => item.key));
    let next = selectedKeys.value.filter(key => valid.has(key));
    const focusKey = focusTagId && focusTagId !== appliedFocusTagId ? `tag:${focusTagId}` : "";
    if (focusKey && valid.has(focusKey)) {
      appliedFocusTagId = focusTagId!;
      if (!next.includes(focusKey)) next = [focusKey, ...next].slice(0, MAX_TARGETS);
      hasInitializedSelection.value = true;
    }
    // 第一次有可选项时默认选前 3 个；用户自己清空后不再自动选
    if (!hasInitializedSelection.value && options.length > 0) {
      next = options.slice(0, 3).map(item => item.key);
      hasInitializedSelection.value = true;
    }
    selectedKeys.value = next;
    void loadComparison();
  },
  { immediate: true }
);

watch([view, displayZone], () => void renderChart());

onBeforeUnmount(() => {
  compareSeq += 1;
  disposeChart();
});
</script>

<style src="./shared/accounts.css"></style>
<style scoped>
.compare {
  display: grid;
  gap: var(--moox-space-3);
}

.tab-desc {
  margin: var(--moox-space-2) 0 0;
  font-size: 13px;
}

.layout {
  display: grid;
  grid-template-columns: minmax(240px, 300px) minmax(0, 1fr);
  gap: var(--moox-space-3);
  align-items: start;
}

@media (max-width: 900px) {
  .layout {
    grid-template-columns: minmax(0, 1fr);
  }
}

.picker {
  display: grid;
  gap: 2px;
  padding: 4px 8px 10px;
}

.picker-group {
  padding: 10px 8px 2px;
  color: var(--color-text-3);
  font-size: 12px;
}

.picker-item {
  display: grid;
  grid-template-columns: auto minmax(0, 1fr) auto;
  gap: 8px;
  align-items: center;
  padding: 5px 8px;
  border-radius: 3px;
  font-size: 13px;
  cursor: pointer;
}

.picker-item:hover {
  background: var(--color-fill-2);
}

.picker-item.disabled {
  cursor: not-allowed;
  opacity: 0.6;
}

.picker-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.picker-sub {
  margin-left: 4px;
  font-size: 12px;
}

.dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  margin-right: 6px;
  border-radius: 50%;
  vertical-align: 0;
}

.empty {
  margin: 8px;
  font-size: 12px;
}

.toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  margin-bottom: 12px;
}

.btc-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-2);
  cursor: pointer;
}

.alert {
  margin-bottom: 10px;
}

.chart {
  min-height: 300px;
  width: 100%;
}

.state {
  display: flex;
  align-items: center;
  justify-content: center;
}

.tables {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(340px, 1fr));
  gap: 16px;
  margin-top: 14px;
}

.cmp {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}

.cmp th {
  padding: 6px 8px;
  border-bottom: 1px solid var(--color-border-2);
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
  text-align: left;
  white-space: nowrap;
}

.cmp td {
  padding: 7px 8px;
  border-bottom: 1px solid var(--color-border-1);
  white-space: nowrap;
}

.cmp .r {
  text-align: right;
}

.warn-mark {
  margin-left: 4px;
  color: rgb(var(--orange-6));
  font-size: 12px;
}

.foot {
  margin: 10px 0 0;
  font-size: 12px;
}
</style>
