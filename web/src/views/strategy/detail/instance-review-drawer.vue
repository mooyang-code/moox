<template>
  <a-drawer
    :visible="visible"
    width="min(1040px, 94vw)"
    title="实例复核（同窗口回放 vs 组合实际净值）"
    unmount-on-close
    :footer="false"
    @cancel="emit('close')"
  >
    <div class="review-wrap">
      <a-alert type="info" show-icon class="review-alert">
        按当前会话固化的 DSL
        回放「确认下单以来」的同一区间，与组合实际净值叠加对照。仅作事实复核，不自动判定退化、不停用实例、不调整参数。
      </a-alert>

      <a-alert v-if="!eligibility.eligible" type="warning" show-icon class="review-alert">
        {{ eligibility.reason }}
      </a-alert>

      <template v-else>
        <!-- 发起与选择复核回放 -->
        <section class="review-card">
          <div class="review-card-head">
            <strong>复核窗口与回放参数</strong>
            <span class="muted">
              确认下单：{{ formatInstant(instance.confirmed_at, displayZone, "minute") }} · 会话
              <span class="mono">{{ instance.session_id }}</span>
            </span>
          </div>
          <a-alert v-if="reviewWindow?.truncationNote" type="warning" show-icon class="review-alert">
            {{ reviewWindow.truncationNote }}
          </a-alert>
          <a-alert v-if="sessionReplays.length" type="normal" class="review-alert">
            <div class="existing-row">
              <span>当前会话已有 {{ sessionReplays.length }} 条回放记录，可直接查看或重新发起最新区间的复核：</span>
              <a-select
                v-model="activeReplayId"
                size="small"
                style="width: min(380px, 100%)"
                placeholder="选择当前会话的回放"
                @change="onSelectExistingReplay"
              >
                <a-option v-for="item in sessionReplays" :key="item.replay_id" :value="item.replay_id">
                  {{ replayStatusLabel(item.status) }} · {{ replayRangeLabel(item, displayZone) }} ·
                  {{ item.replay_id.slice(-6) }}
                </a-option>
              </a-select>
            </div>
          </a-alert>

          <div class="param-grid">
            <label class="param-item">
              <span>复核区间</span>
              <a-select v-model="windowPreset" size="small">
                <a-option value="since_confirm">确认下单以来</a-option>
                <a-option value="7d">近 7 天（不早于确认时刻）</a-option>
                <a-option value="30d">近 30 天（不早于确认时刻）</a-option>
                <a-option value="90d">近 90 天（不早于确认时刻）</a-option>
              </a-select>
            </label>
            <label class="param-item">
              <span>{{ usesSwap ? "现货单边手续费（bps）" : "单边手续费（bps）" }}</span>
              <a-input-number v-model="params.spot_fee_bps" size="small" :min="0" :max="1000" :step="1" />
            </label>
            <label v-if="usesSwap" class="param-item">
              <span>永续单边手续费（bps）</span>
              <a-input-number v-model="params.swap_fee_bps" size="small" :min="0" :max="1000" :step="1" />
            </label>
            <label class="param-item">
              <span>滑点（bps）</span>
              <a-input-number v-model="params.slippage_bps" size="small" :min="0" :max="200" :step="1" />
            </label>
            <label class="param-item">
              <span>调仓阈值（%）</span>
              <a-input-number
                v-model="params.rebalance_threshold_pct"
                size="small"
                :min="0"
                :max="50"
                :step="1"
                @change="rebalanceDirty = true"
              />
            </label>
            <label v-if="usesSwap && !sessionMeta.pool" class="param-item">
              <span>资金费列（可选）</span>
              <a-input v-model="params.funding_column" size="small" placeholder="funding_rate" allow-clear />
            </label>
          </div>

          <div class="action-bar">
            <a-space wrap>
              <a-button type="primary" :loading="starting" :disabled="isReplayRunning" @click="launchReviewReplay">
                发起复核回放
              </a-button>
              <a-button v-if="isReplayRunning && activeReplay" status="warning" :loading="cancelling" @click="cancelActiveReplay">
                取消运行中的回放
              </a-button>
              <a-button v-if="activeReplay" size="small" @click="openFullReplay">在回放页查看完整明细</a-button>
            </a-space>
            <span class="muted"> 因子数据来源：{{ sessionMeta.tuned ? "因子现算（动态调参策略）" : "结果 View" }} </span>
          </div>
          <a-alert v-if="startError" type="error" show-icon class="review-alert">
            {{ startError }}
            <template #action>
              <a-button size="mini" @click="openCustomStartReplay">去回放页自定义起点</a-button>
            </template>
          </a-alert>
          <a-alert v-if="replayLoadError" type="error" show-icon class="review-alert">
            读取回放详情失败：{{ replayLoadError }}
            <template #action>
              <a-button v-if="activeReplayId" size="mini" @click="selectReplayById(activeReplayId)">重试</a-button>
            </template>
          </a-alert>
        </section>

        <!-- 回放进行中 / 失败 / 已取消状态 -->
        <a-alert
          v-if="activeReplay && (activeReplay.status === 'queued' || activeReplay.status === 'running')"
          type="info"
          show-icon
          class="review-alert"
        >
          复核回放 {{ replayStatusLabel(activeReplay.status) }}（<span class="mono">{{ activeReplay.replay_id }}</span
          >），每 5 秒自动刷新进度
          <template v-if="activeReplay.progress_time && toInstantMs(activeReplay.progress_time)">
            · 已推进至 {{ formatInstant(activeReplay.progress_time, displayZone, "minute") }}
          </template>
          。
        </a-alert>
        <a-alert v-else-if="activeReplay && activeReplay.status === 'failed'" type="error" show-icon class="review-alert">
          复核回放失败：{{ activeReplay.error === "interrupted" ? "进程重启中断，可重新发起" : activeReplay.error || "未知错误" }}
        </a-alert>
        <a-alert v-else-if="activeReplay && activeReplay.status === 'cancelled'" type="warning" show-icon class="review-alert">
          复核回放已取消。可重新发起或选择其他已完成的回放记录。
        </a-alert>

        <!-- 对比结果区 -->
        <section v-if="activeReplay && activeReplay.status === 'succeeded'" class="review-card">
          <div class="review-card-head">
            <strong>复核对比结果</strong>
            <span class="muted">
              <template v-if="comparison && comparison.overlapStart !== null && comparison.overlapEnd !== null">
                重叠对比区间：{{ formatInstant(comparison.overlapStart, displayZone, "minute") }} →
                {{ formatInstant(comparison.overlapEnd, displayZone, "minute") }}
              </template>
              <template v-else>回放区间：{{ replayRangeLabel(activeReplay, displayZone) }}</template>
            </span>
          </div>

          <a-alert v-if="compareError" type="error" show-icon class="review-alert">
            对比数据读取失败：{{ compareError }}
            <template #action><a-button size="mini" @click="loadComparison">重试</a-button></template>
          </a-alert>

          <a-alert v-if="comparison?.confounders.length" type="warning" show-icon class="review-alert">
            <div><strong>以下变动或人工干预会影响可比性，本页仅作事实展示，不下结论：</strong></div>
            <ul class="note-list">
              <li v-for="item in comparison.confounders" :key="item">{{ item }}</li>
            </ul>
          </a-alert>

          <a-alert v-if="comparison?.coverageNotes.length" type="info" show-icon class="review-alert">
            <ul class="note-list">
              <li v-for="note in comparison.coverageNotes" :key="note">{{ note }}</li>
            </ul>
          </a-alert>

          <a-spin :loading="compareLoading" class="chart-spin">
            <div
              v-if="comparison?.points.length"
              ref="chartHost"
              class="review-chart"
              role="img"
              aria-label="同窗口回放与组合实际净值累计收益对比"
            />
            <a-empty v-else-if="!compareLoading" description="暂无可叠加绘制的曲线数据" />
          </a-spin>

          <div v-if="comparison" class="table-scroll">
            <table class="diff-table tx-num">
              <thead>
                <tr>
                  <th>指标</th>
                  <th>同窗口回放（理论）</th>
                  <th>组合实际净值</th>
                  <th>实际 − 回放</th>
                  <th>口径说明</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="row in comparison.rows" :key="row.label">
                  <th>{{ row.label }}</th>
                  <td>{{ row.replayText }}</td>
                  <td>{{ row.actualText }}</td>
                  <td>{{ row.diffText }}</td>
                  <td class="muted">{{ row.note || "—" }}</td>
                </tr>
              </tbody>
            </table>
          </div>

          <div v-if="comparison" class="evidence-foot muted">
            回放编号 <span class="mono">{{ activeReplay.replay_id }}</span> · DSL
            <span class="mono" :title="activeReplay.dsl_hash">{{ shortHash(activeReplay.dsl_hash) }}</span> ·
            {{ replayCalendarLabel(activeReplay.calendar, comparison.calendarVersion) }}
            <template v-if="comparison.programVersion"> · 程序版本 {{ comparison.programVersion }}</template>
            <template v-if="comparison.metrics">
              · 周期 {{ comparison.metrics.ok_bars }} 正常 / {{ comparison.metrics.skipped_bars }} 跳过
            </template>
          </div>
        </section>

        <!-- 回放与实时已知差别 -->
        <section class="review-card">
          <div class="review-card-head">
            <strong>回放与实时已知差别（解读差异时请一并核对）</strong>
          </div>
          <ul class="note-list muted">
            <li v-for="item in REVIEW_KNOWN_DIFFERENCES" :key="item">{{ item }}</li>
          </ul>
        </section>
      </template>
    </div>
  </a-drawer>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import type VChart from "@visactor/vchart";
import { readAllPages } from "@/api/read-all-pages";
import { cancelReplay, getReplay, listReplays, startReplay } from "@/api/strategy";
import type { Replay, StrategyInstance } from "@/api/strategy/types";
import { getPortfolioPerformance, listFills, listOperatorActions } from "@/api/trade";
import type { Fill, LogicalAccount } from "@/api/trade/types";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { usePolling } from "@/hooks/usePolling";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { formatInstant, msToWallClock, toInstantMs, zoneSuffix } from "@/utils/time-zone";
import { replayLink } from "@/views/strategy/links";
import { shortHash } from "@/views/strategy/model";
import { readAllBars } from "@/views/strategy/replay/compare-model";
import { replayCalendarLabel, replayRangeLabel, replayStatusLabel } from "@/views/strategy/replay/model";
import {
  REVIEW_KNOWN_DIFFERENCES,
  buildReviewComparison,
  comparisonBarWindow,
  comparisonQueryStartMs,
  computeReviewWindow,
  defaultRebalanceThresholdPct,
  defaultReviewParams,
  filterSessionReplays,
  instanceReviewEligibility,
  parseSessionResolved,
  pickDefaultSessionReplay,
  type ReviewComparison,
  type ReviewCurvePoint
} from "./instance-review-model";

defineOptions({ name: "InstanceReviewDrawer" });

const FILLS_PAGE_SIZE = 500;
const FILLS_MAX_PAGES = 10;
const REPLAY_LIST_PAGE_SIZE = 100;
const REPLAY_LIST_MAX_PAGES = 5;

type WindowPreset = "since_confirm" | "7d" | "30d" | "90d";
const PRESET_DAYS: Record<WindowPreset, number | undefined> = {
  since_confirm: undefined,
  "7d": 7,
  "30d": 30,
  "90d": 90
};

const props = defineProps<{
  visible: boolean;
  instance: StrategyInstance;
  logicalAccount: LogicalAccount | null;
  currentStrategyDslHash?: string;
}>();
const emit = defineEmits<{ close: [] }>();

const router = useRouter();
const displayZone = useDisplayZone();

const eligibility = computed(() => instanceReviewEligibility(props.instance));
const sessionMeta = computed(() => parseSessionResolved(props.instance.resolved_json));
const usesSwap = computed(() => sessionMeta.value.usesSwap || Boolean(props.instance.factor_tasks?.swap));
const effectiveBar = computed(() => props.instance.bar || sessionMeta.value.bar);

const windowPreset = ref<WindowPreset>("since_confirm");
const rebalanceDirty = ref(false);
const params = reactive(defaultReviewParams(props.logicalAccount, usesSwap.value));

const reviewWindow = computed(() => {
  const confirmed = toInstantMs(props.instance.confirmed_at);
  if (confirmed === null || confirmed <= 0) return null;
  return computeReviewWindow(
    confirmed,
    Date.now(),
    effectiveBar.value,
    displayZone.value,
    sessionMeta.value.calendar,
    PRESET_DAYS[windowPreset.value]
  );
});

const sessionReplays = ref<Replay[]>([]);
const activeReplayId = ref("");
const activeReplay = ref<Replay | null>(null);
const starting = ref(false);
const cancelling = ref(false);
const startError = ref("");
const replayLoadError = ref("");
const compareLoading = ref(false);
const compareError = ref("");
const comparison = ref<ReviewComparison | null>(null);
const chartHost = ref<HTMLElement>();

const initGuard = createLatestRequestGuard();
const compareGuard = createLatestRequestGuard();
const launchGuard = createLatestRequestGuard();
const pollGuard = createLatestRequestGuard();
const cancelGuard = createLatestRequestGuard();
let chart: VChart | null = null;

const isReplayRunning = computed(() => activeReplay.value?.status === "queued" || activeReplay.value?.status === "running");

function releaseChart() {
  chart?.release();
  chart = null;
}

function invalidateAll() {
  initGuard.invalidate();
  compareGuard.invalidate();
  launchGuard.invalidate();
  pollGuard.invalidate();
  cancelGuard.invalidate();
}

async function fetchWindowFills(
  logicalAccountId: string,
  startMs: number,
  endMs: number
): Promise<{ fills: Fill[]; truncated: boolean }> {
  const all: Fill[] = [];
  for (let page = 1; page <= FILLS_MAX_PAGES; page += 1) {
    const rsp = await listFills({
      logical_account_id: logicalAccountId,
      start_time: String(startMs),
      end_time: String(endMs),
      page: { page, size: FILLS_PAGE_SIZE }
    });
    const batch = rsp.fills ?? [];
    all.push(...batch);
    const total = Number(rsp.page_result?.total ?? all.length);
    const hasMore = rsp.page_result?.has_more ?? (batch.length >= FILLS_PAGE_SIZE && all.length < total);
    if (!batch.length || !hasMore) {
      return { fills: all, truncated: false };
    }
    if (page === FILLS_MAX_PAGES) {
      return { fills: all, truncated: true };
    }
  }
  return { fills: all, truncated: false };
}

async function loadExistingSessionReplays() {
  const req = initGuard.begin();
  startError.value = "";
  replayLoadError.value = "";
  try {
    let read = 0;
    const allReplays = await readAllPages(async page => {
      const rsp = await listReplays({ page, size: REPLAY_LIST_PAGE_SIZE });
      read += rsp.items.length;
      const hasMore = page < REPLAY_LIST_MAX_PAGES && (rsp.page.has_more || read < rsp.page.total);
      return { items: rsp.items, hasMore };
    });
    if (!req.isLatest()) return;
    const matched = filterSessionReplays(allReplays, props.instance.instance_id, props.instance.session_id);
    sessionReplays.value = matched;
    const preferred = pickDefaultSessionReplay(matched, toInstantMs(props.instance.confirmed_at));
    if (preferred && !activeReplayId.value) {
      activeReplayId.value = preferred.replay_id;
      await selectReplayById(preferred.replay_id);
    }
  } catch (cause) {
    if (!req.isLatest()) return;
    startError.value = cause instanceof Error && cause.message ? cause.message : "读取历史复核记录失败";
  }
}

async function selectReplayById(replayId: string) {
  // 切换或重读前立即清空上一条回放的详情、对比表与图表，避免加载期间旧结果区与空状态闪烁。
  pollGuard.invalidate();
  cancelGuard.invalidate();
  cancelling.value = false;
  activeReplay.value = null;
  comparison.value = null;
  releaseChart();
  replayLoadError.value = "";
  compareError.value = "";
  if (!replayId) {
    compareGuard.invalidate();
    compareLoading.value = false;
    return;
  }
  const req = compareGuard.begin();
  try {
    const detail = await getReplay(replayId);
    if (!req.isLatest()) return;
    activeReplay.value = detail;
    if (detail.status === "succeeded") {
      await loadComparisonFor(detail, req.isLatest);
    } else {
      compareLoading.value = false;
    }
  } catch (cause) {
    if (!req.isLatest()) return;
    activeReplay.value = null;
    compareLoading.value = false;
    replayLoadError.value = cause instanceof Error && cause.message ? cause.message : "读取回放详情失败";
  }
}

function onSelectExistingReplay(
  value: string | number | boolean | Record<string, unknown> | (string | number | boolean | Record<string, unknown>)[]
) {
  const id = typeof value === "string" ? value : "";
  activeReplayId.value = id;
  void selectReplayById(id);
}

async function loadComparison() {
  if (!activeReplay.value || activeReplay.value.status !== "succeeded") return;
  const req = compareGuard.begin();
  await loadComparisonFor(activeReplay.value, req.isLatest);
}

async function loadComparisonFor(replay: Replay, isLatest: () => boolean) {
  const confirmedAtMs = toInstantMs(props.instance.confirmed_at);
  const replayStartMs = toInstantMs(replay.start_time) ?? confirmedAtMs ?? Date.now();
  const replayEndMs = toInstantMs(replay.end_time) ?? Date.now();
  compareLoading.value = true;
  compareError.value = "";
  try {
    const bars = await readAllBars(replay.replay_id);
    if (!isLatest()) return;
    const barWindow = comparisonBarWindow(bars, confirmedAtMs);
    if (confirmedAtMs !== null && !barWindow.hasConfirmedBars) {
      // 所选回放没有任何 bar_end_time >= confirmed_at 的周期：跳过 Trade 实盘净值、成交与人工操作查询。
      comparison.value = buildReviewComparison({
        replay,
        replayBars: bars,
        performance: null,
        fills: [],
        fillsTruncated: false,
        operatorActions: [],
        operatorActionTotal: 0,
        confirmedAtMs,
        currentStrategyDslHash: props.currentStrategyDslHash,
        zone: displayZone.value
      });
      releaseChart();
      return;
    }
    // 查询终点取确认后实际末根的 bar_end_time，与 buildReviewComparison 的对比窗口保持严格一致。
    const queryEndMs = barWindow.lastConfirmedEndMs ?? replayEndMs;
    const queryStartMs = comparisonQueryStartMs(replayStartMs, queryEndMs, confirmedAtMs);
    const [perf, fillsResult, actionsRsp] = await Promise.all([
      getPortfolioPerformance({
        logical_account_id: props.instance.logical_account_id,
        start_time: String(queryStartMs),
        end_time: String(queryEndMs)
      }),
      fetchWindowFills(props.instance.logical_account_id, queryStartMs, queryEndMs),
      listOperatorActions({
        logical_account_id: props.instance.logical_account_id,
        start_time: String(queryStartMs),
        end_time: String(queryEndMs),
        page: { page: 1, size: 100 }
      })
    ]);
    if (!isLatest()) return;
    const actions = actionsRsp.actions ?? [];
    const result = buildReviewComparison({
      replay,
      replayBars: bars,
      performance: perf,
      fills: fillsResult.fills,
      fillsTruncated: fillsResult.truncated,
      operatorActions: actions,
      operatorActionTotal: Number(actionsRsp.page_result?.total ?? actions.length),
      confirmedAtMs: confirmedAtMs ?? replayStartMs,
      currentStrategyDslHash: props.currentStrategyDslHash,
      zone: displayZone.value
    });
    comparison.value = result;
    await renderChart(result.points, isLatest);
  } catch (cause) {
    if (!isLatest()) return;
    comparison.value = null;
    releaseChart();
    compareError.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
  } finally {
    if (isLatest()) compareLoading.value = false;
  }
}

async function renderChart(points: ReviewCurvePoint[], isLatest: () => boolean) {
  releaseChart();
  if (!points.length) return;
  const { default: ChartClass } = await import("@visactor/vchart");
  await nextTick();
  if (!isLatest() || !chartHost.value) return;
  let first = Infinity;
  let last = -Infinity;
  for (const point of points) {
    if (point.time < first) first = point.time;
    if (point.time > last) last = point.time;
  }
  const long = last - first > 14 * 86_400_000;
  const crossYear =
    msToWallClock(first, displayZone.value, "date").slice(0, 4) !== msToWallClock(last, displayZone.value, "date").slice(0, 4);
  const percentText = (value: unknown) => `${(Number(value) * 100).toFixed(2)}%`;
  const tooltip = {
    title: { value: (datum: { time?: number }) => formatInstant(datum?.time, displayZone.value) },
    content: [
      { key: (datum: { series?: string }) => datum?.series, value: (datum: { value?: number }) => percentText(datum?.value) }
    ]
  };
  chart = new ChartClass(
    {
      type: "line",
      animation: false,
      data: [{ id: "review_returns", values: points }],
      xField: "time",
      yField: "value",
      seriesField: "series",
      color: {
        type: "ordinal",
        domain: ["同窗口回放（理论）", "组合实际净值"],
        range: ["#165dff", "#ff7d00"]
      },
      line: { style: { lineWidth: 2 } },
      point: { visible: false },
      legends: { visible: true, orient: "top" },
      axes: [
        {
          orient: "bottom",
          type: "linear",
          zero: false,
          nice: false,
          title: { visible: true, text: `时间（${zoneSuffix(first, displayZone.value)}）` },
          label: {
            formatMethod: (text: string | string[]) => {
              const value = msToWallClock(Number(text), displayZone.value, "minute");
              return crossYear && long ? value.slice(0, 10) : long ? value.slice(5, 10) : value.slice(5);
            }
          }
        },
        {
          orient: "left",
          type: "linear",
          zero: false,
          title: { visible: true, text: "累计收益" },
          label: { formatMethod: (text: string | string[]) => percentText(text) }
        }
      ],
      tooltip: { mark: tooltip, dimension: tooltip }
    } as never,
    { dom: chartHost.value }
  );
  chart.renderSync();
}

async function launchReviewReplay() {
  if (!eligibility.value.eligible) return;
  const confirmed = toInstantMs(props.instance.confirmed_at);
  if (confirmed === null || confirmed <= 0) return;
  const targetInstanceId = props.instance.instance_id;
  const targetSessionId = props.instance.session_id;
  const win = computeReviewWindow(
    confirmed,
    Date.now(),
    effectiveBar.value,
    displayZone.value,
    sessionMeta.value.calendar,
    PRESET_DAYS[windowPreset.value]
  );
  const launchReq = launchGuard.begin();
  starting.value = true;
  startError.value = "";
  try {
    const started = await startReplay({
      instance_id: targetInstanceId,
      factor_tasks: props.instance.factor_tasks,
      start_time: win.startMs,
      end_time: win.endMs,
      spot_fee_bps: Number(params.spot_fee_bps) || 0,
      swap_fee_bps: usesSwap.value ? Number(params.swap_fee_bps) || 0 : 0,
      slippage_bps: Number(params.slippage_bps) || 0,
      rebalance_threshold: (Number(params.rebalance_threshold_pct) || 0) / 100,
      funding_column: usesSwap.value && !sessionMeta.value.pool ? params.funding_column.trim() : "",
      input: sessionMeta.value.tuned ? "compute" : "view"
    });
    if (
      !launchReq.isLatest() ||
      !props.visible ||
      props.instance.instance_id !== targetInstanceId ||
      props.instance.session_id !== targetSessionId
    ) {
      return;
    }
    // 发起成功后再作废旧列表/旧对比/旧轮询并清空上一条回放的展示，保证发起失败时原结果与加载态完好保留。
    initGuard.invalidate();
    compareGuard.invalidate();
    pollGuard.invalidate();
    cancelGuard.invalidate();
    compareLoading.value = false;
    cancelling.value = false;
    replayLoadError.value = "";
    compareError.value = "";
    comparison.value = null;
    releaseChart();
    activeReplayId.value = started.replay.replay_id;
    activeReplay.value = started.replay;
    sessionReplays.value = filterSessionReplays(
      [started.replay, ...sessionReplays.value.filter(item => item.replay_id !== started.replay.replay_id)],
      targetInstanceId,
      targetSessionId
    );
    if (started.replay.status === "succeeded") {
      await loadComparison();
    }
  } catch (cause) {
    if (!launchReq.isLatest() || !props.visible) return;
    startError.value = cause instanceof Error && cause.message ? cause.message : "发起复核回放失败";
  } finally {
    if (launchReq.isLatest()) starting.value = false;
  }
}

async function cancelActiveReplay() {
  if (!activeReplay.value) return;
  const targetId = activeReplay.value.replay_id;
  const targetInstanceId = props.instance.instance_id;
  const targetSessionId = props.instance.session_id;
  // 取消前作废在途轮询，避免晚返回的 getReplay 把已取消状态回弹回 running。
  pollGuard.invalidate();
  const cancelReq = cancelGuard.begin();
  cancelling.value = true;
  try {
    const updated = await cancelReplay(targetId);
    if (
      !cancelReq.isLatest() ||
      !props.visible ||
      props.instance.instance_id !== targetInstanceId ||
      props.instance.session_id !== targetSessionId
    ) {
      return;
    }
    if (activeReplay.value?.replay_id === targetId) {
      activeReplay.value = updated;
    }
    sessionReplays.value = sessionReplays.value.map(item => (item.replay_id === targetId ? updated : item));
  } catch (cause) {
    if (
      !cancelReq.isLatest() ||
      !props.visible ||
      props.instance.instance_id !== targetInstanceId ||
      props.instance.session_id !== targetSessionId
    ) {
      return;
    }
    startError.value = cause instanceof Error && cause.message ? cause.message : "取消回放失败";
  } finally {
    if (cancelReq.isLatest()) cancelling.value = false;
  }
}

function openFullReplay() {
  if (!activeReplay.value) return;
  emit("close");
  router.push(replayLink({ replayId: activeReplay.value.replay_id }));
}

function openCustomStartReplay() {
  emit("close");
  router.push(replayLink({ instanceId: props.instance.instance_id, factorTasks: props.instance.factor_tasks }));
}

usePolling(
  async () => {
    if (!activeReplay.value || !isReplayRunning.value) return;
    const pollReq = pollGuard.begin();
    const pollingId = activeReplay.value.replay_id;
    const latest = await getReplay(pollingId);
    if (!pollReq.isLatest() || !props.visible || activeReplay.value?.replay_id !== pollingId || !isReplayRunning.value) return;
    activeReplay.value = latest;
    sessionReplays.value = sessionReplays.value.map(item => (item.replay_id === latest.replay_id ? latest : item));
    if (latest.status === "succeeded") {
      await loadComparison();
    }
  },
  5000,
  () => props.visible && isReplayRunning.value
);

watch(
  () => props.logicalAccount,
  account => {
    if (props.visible && !rebalanceDirty.value) {
      params.rebalance_threshold_pct = defaultRebalanceThresholdPct(account);
    }
  }
);

watch(
  () => [props.visible, props.instance.instance_id, props.instance.session_id] as const,
  ([visible], prev) => {
    const [prevVisible, prevInstanceId, prevSessionId] = prev ?? [false, "", ""];
    if (!visible) {
      invalidateAll();
      starting.value = false;
      cancelling.value = false;
      compareLoading.value = false;
      releaseChart();
      return;
    }
    if (!prevVisible || props.instance.instance_id !== prevInstanceId || props.instance.session_id !== prevSessionId) {
      invalidateAll();
      releaseChart();
      starting.value = false;
      cancelling.value = false;
      compareLoading.value = false;
      windowPreset.value = "since_confirm";
      rebalanceDirty.value = false;
      Object.assign(params, defaultReviewParams(props.logicalAccount, usesSwap.value));
      sessionReplays.value = [];
      activeReplayId.value = "";
      activeReplay.value = null;
      comparison.value = null;
      replayLoadError.value = "";
      compareError.value = "";
      startError.value = "";
      if (eligibility.value.eligible) {
        void loadExistingSessionReplays();
      }
    }
  },
  { immediate: true }
);

onBeforeUnmount(() => {
  invalidateAll();
  releaseChart();
});
</script>

<style scoped>
.review-wrap {
  display: grid;
  gap: 12px;
}
.review-alert {
  margin-bottom: 0;
}
.review-card {
  display: grid;
  gap: 12px;
  padding: 12px 14px;
  border: 1px solid var(--color-border-2);
  border-radius: 6px;
}
.review-card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.existing-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.param-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
  gap: 10px 14px;
}
.param-item {
  display: grid;
  gap: 4px;
  font-size: 12px;
  color: var(--color-text-2);
}
.action-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.chart-spin {
  display: block;
}
.review-chart {
  height: 320px;
}
.table-scroll {
  overflow-x: auto;
}
.diff-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}
.diff-table th,
.diff-table td {
  padding: 8px 10px;
  border-bottom: 1px solid var(--color-border-2);
  text-align: left;
  white-space: nowrap;
}
.diff-table th {
  color: var(--color-text-2);
  font-weight: 500;
}
.evidence-foot {
  font-size: 12px;
}
.note-list {
  margin: 4px 0 0;
  padding-left: 18px;
  display: grid;
  gap: 4px;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
</style>
