<template>
  <a-modal v-model:visible="visibleModel" :title="title" width="1080px" :footer="false">
    <a-spin class="kline-spin" :loading="loading">
      <div class="kline-modal-body">
        <div class="kline-toolbar">
          <div class="kline-symbol-block">
            <strong>{{ subjectId }}</strong>
            <span v-if="subtitle" class="kline-subtitle">{{ subtitle }}</span>
            <span>{{ formatBar(freq) }}</span>
            <span>{{ records.length }} 根</span>
          </div>
          <div class="kline-control-strip">
            <a-tooltip :content="playing ? '停止播放' : '播放K线'">
              <a-button
                class="kline-play-button"
                size="small"
                type="outline"
                shape="circle"
                :disabled="records.length === 0"
                @click="togglePlayback"
              >
                <template #icon>
                  <icon-pause v-if="playing" />
                  <icon-play-arrow v-else />
                </template>
              </a-button>
            </a-tooltip>
            <template v-if="!hideLimitControls">
              <span>数量</span>
              <a-input-number
                v-model="limitModel"
                class="kline-limit-input"
                size="small"
                :min="MIN_KLINE_LIMIT"
                :max="MAX_KLINE_LIMIT"
                :step="50"
                :precision="0"
              />
              <a-button size="small" type="outline" :loading="loading" @click="emit('reload')">
                <template #icon><icon-refresh /></template>
                应用
              </a-button>
            </template>
          </div>
          <div v-if="latest" class="kline-price-strip">
            <span class="kline-last-price" :class="changeClass">{{ formatKlineNumber(latest.close) }}</span>
            <span :class="changeClass">{{ changeText }}</span>
          </div>
        </div>
        <div v-if="notice" class="kline-notice" role="status">{{ notice }}</div>
        <div class="kline-indicator-bar">
          <div class="kline-indicator-group" role="group" aria-label="主图叠加指标">
            <span class="kline-indicator-label">主图</span>
            <button
              v-for="item in KLINE_MAIN_INDICATORS"
              :key="item.id"
              type="button"
              class="kline-indicator-chip"
              :class="{ 'is-active': isIndicatorEnabled(indicators, item.id) }"
              :aria-pressed="isIndicatorEnabled(indicators, item.id)"
              @click="onToggleIndicator(item.id)"
            >
              {{ item.label }}
            </button>
          </div>
          <span class="kline-indicator-divider" aria-hidden="true"></span>
          <div class="kline-indicator-group" role="group" aria-label="副图技术指标">
            <span class="kline-indicator-label">副图</span>
            <a-tooltip
              v-for="item in KLINE_SUB_INDICATORS"
              :key="item.id"
              :content="disabledReasonOf(item.id)"
              :disabled="!disabledReasonOf(item.id)"
            >
              <button
                type="button"
                class="kline-indicator-chip"
                :class="{
                  'is-active': isIndicatorEnabled(indicators, item.id),
                  'is-disabled': !canEnableIndicator(indicators, item.id)
                }"
                :aria-disabled="!canEnableIndicator(indicators, item.id)"
                :aria-pressed="isIndicatorEnabled(indicators, item.id)"
                @click="onToggleIndicator(item.id)"
              >
                {{ item.label }}
              </button>
            </a-tooltip>
            <span class="kline-indicator-hint">（除 VOL 外最多 {{ MAX_EXTRA_SUB_INDICATORS }} 个）</span>
          </div>
          <template v-if="markerCount > 0">
            <span class="kline-indicator-divider" aria-hidden="true"></span>
            <div class="kline-indicator-group" role="group" aria-label="回放交易信号">
              <button
                type="button"
                class="kline-indicator-chip kline-signal-toggle"
                :class="{ 'is-active': showSignals }"
                :aria-pressed="showSignals"
                @click="showSignals = !showSignals"
              >
                信号 ({{ markerCount }})
              </button>
            </div>
          </template>
        </div>
        <div v-if="records.length > 0" ref="chartHost" class="kline-chart-host" :style="chartHostStyle"></div>
        <a-empty v-else :description="emptyDescription || '当前结果缺少 open/high/low/close 字段，无法生成K线图'" />
      </div>
    </a-spin>
  </a-modal>
</template>

<script setup lang="ts">
import { barKeyZone } from "@/utils/bar-time";
import { marketColors } from "@/utils/market-colors";
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import { TooltipShowRule, TooltipShowType, dispose as disposeChartInstance, init as initChart } from "klinecharts";
import type { Chart } from "klinecharts";
import { DEFAULT_KLINE_LIMIT, MAX_KLINE_LIMIT, MIN_KLINE_LIMIT, type KlineChartRecord } from "./view-browse-utils";
import {
  KLINE_SIGNAL_GROUP_ID,
  buildSignalOverlayCreates,
  ensureSignalOverlayRegistered,
  type KlineSignalMarker
} from "./kline-markers";
import {
  KLINE_MAIN_INDICATORS,
  KLINE_SUB_INDICATORS,
  MAX_EXTRA_SUB_INDICATORS,
  canEnableIndicator,
  getIndicatorOption,
  indicatorCreatePayload,
  indicatorDisabledReason,
  inferPricePrecision,
  inferVolumePrecision,
  isIndicatorEnabled,
  isMainIndicator,
  klineChartMinHeight,
  loadIndicatorSelection,
  saveIndicatorSelection,
  toggleIndicator,
  type KlineIndicatorId,
  type KlineIndicatorSelection,
  type KlineMainIndicatorId,
  type KlineSubIndicatorId,
  type StorageLike
} from "./kline-indicators";
import { formatBar } from "@/utils/frequency";

const props = defineProps<{
  visible: boolean;
  subjectId: string;
  subtitle?: string;
  freq: string;
  records: KlineChartRecord[];
  loading: boolean;
  zone: string;
  limit?: number;
  markers?: KlineSignalMarker[];
  notice?: string;
  hideLimitControls?: boolean;
  focusTimestamp?: number;
  emptyDescription?: string;
}>();

const emit = defineEmits<{
  (event: "update:visible", value: boolean): void;
  (event: "update:limit", value: number): void;
  (event: "reload"): void;
}>();

const visibleModel = computed({ get: () => props.visible, set: value => emit("update:visible", value) });
const limitModel = computed({ get: () => props.limit ?? DEFAULT_KLINE_LIMIT, set: value => emit("update:limit", value) });
const markerCount = computed(() => props.markers?.length ?? 0);
const title = computed(() => {
  if (!props.subjectId) return "K线图";
  return props.subtitle ? `${props.subjectId}（${props.subtitle}） K线` : `${props.subjectId} K线`;
});
const latest = computed(() => props.records[props.records.length - 1]);
const previous = computed(() => props.records[props.records.length - 2]);
const priceChange = computed(() => (latest.value && previous.value ? latest.value.close - previous.value.close : 0));
const priceChangePercent = computed(() => (previous.value?.close ? (priceChange.value / previous.value.close) * 100 : 0));
const changeClass = computed(() => (priceChange.value > 0 ? "is-up" : priceChange.value < 0 ? "is-down" : "is-flat"));
const changeText = computed(() => {
  const sign = priceChange.value > 0 ? "+" : "";
  return `${sign}${formatKlineNumber(priceChange.value)} (${sign}${priceChangePercent.value.toFixed(2)}%)`;
});

const chartHost = ref<HTMLElement>();
const playing = ref(false);
const playbackCursor = ref(0);
const showSignals = ref(true);
const indicators = ref<KlineIndicatorSelection>(loadIndicatorSelection(browserStorage()));
const chartHostStyle = computed(() => ({
  "--kline-chart-min-height": `${klineChartMinHeight(indicators.value.sub.length)}px`
}));
let chart: Chart | null = null;
let resizeObserver: ResizeObserver | null = null;
let playbackTimer: ReturnType<typeof setInterval> | null = null;
let unmounted = false;
let hasMountedSignals = false;
const subPaneIds = new Map<KlineSubIndicatorId, string>();
const PLAYBACK_INTERVAL_MS = 320;
const CANDLE_PANE_ID = "candle_pane";

function browserStorage(): StorageLike | null {
  try {
    return typeof window !== "undefined" ? window.localStorage : null;
  } catch {
    return null;
  }
}

function disabledReasonOf(id: KlineIndicatorId): string {
  return indicatorDisabledReason(indicators.value, id);
}

function mountMainIndicator(id: KlineMainIndicatorId) {
  if (!chart) return;
  chart.createIndicator(indicatorCreatePayload(id), true, { id: CANDLE_PANE_ID });
}

function mountSubIndicator(id: KlineSubIndicatorId) {
  if (!chart || subPaneIds.has(id)) return;
  const option = getIndicatorOption(id);
  const paneId = chart.createIndicator(indicatorCreatePayload(id), false, {
    height: option.paneHeight ?? 104,
    minHeight: option.paneMinHeight ?? 80
  });
  if (paneId) subPaneIds.set(id, paneId);
}

function applySelectedIndicators() {
  if (!chart) return;
  for (const id of indicators.value.main) mountMainIndicator(id);
  for (const id of indicators.value.sub) mountSubIndicator(id);
}

function syncSignalMarkers(maxTimestamp?: number) {
  if (!chart) return;
  if (hasMountedSignals) {
    chart.removeOverlay({ groupId: KLINE_SIGNAL_GROUP_ID });
    hasMountedSignals = false;
  }
  if (!showSignals.value || !props.markers?.length) return;
  ensureSignalOverlayRegistered();
  const overlays = buildSignalOverlayCreates(props.markers, maxTimestamp);
  if (overlays.length > 0) {
    chart.createOverlay(overlays, CANDLE_PANE_ID);
    hasMountedSignals = true;
  }
}

function appendSignalMarkers(afterTimestamp: number | undefined, maxTimestamp: number) {
  if (!chart || !showSignals.value || !props.markers?.length) return;
  const overlays = buildSignalOverlayCreates(props.markers, maxTimestamp, afterTimestamp);
  if (overlays.length === 0) return;
  ensureSignalOverlayRegistered();
  chart.createOverlay(overlays, CANDLE_PANE_ID);
  hasMountedSignals = true;
}

function onToggleIndicator(id: KlineIndicatorId) {
  const { next, enabled, blockedReason } = toggleIndicator(indicators.value, id);
  if (blockedReason) {
    Message.warning(blockedReason);
    return;
  }
  indicators.value = next;
  saveIndicatorSelection(next, browserStorage());
  if (!chart) return;
  if (isMainIndicator(id)) {
    if (enabled) mountMainIndicator(id);
    else chart.removeIndicator(CANDLE_PANE_ID, id);
    return;
  }
  if (enabled) {
    mountSubIndicator(id);
  } else {
    const paneId = subPaneIds.get(id);
    if (paneId) {
      chart.removeIndicator(paneId, id);
      subPaneIds.delete(id);
    }
  }
  nextTick(() => chart?.resize());
}

function renderChart() {
  if (unmounted) return;
  const host = chartHost.value;
  if (!props.visible || !host || props.records.length === 0) {
    disposeChart();
    return;
  }
  disposeChart();
  const colors = marketColors();
  chart = initChart(host, {
    locale: "zh-CN",
    // 时间轴按调用方给的时区（当前空间）；日线及以上的行键只表示日期，按 UTC 显示
    timezone: barKeyZone(props.freq, props.zone),
    styles: {
      grid: {
        horizontal: { color: "rgba(160, 174, 192, 0.12)" },
        vertical: { color: "rgba(160, 174, 192, 0.12)" }
      },
      candle: {
        bar: {
          upColor: colors.up,
          downColor: colors.down,
          noChangeColor: "#9ba8b7",
          upBorderColor: colors.up,
          downBorderColor: colors.down,
          noChangeBorderColor: "#9ba8b7",
          upWickColor: colors.up,
          downWickColor: colors.down,
          noChangeWickColor: "#9ba8b7"
        },
        priceMark: {
          last: {
            upColor: colors.up,
            downColor: colors.down,
            noChangeColor: "#9ba8b7"
          }
        },
        tooltip: {
          showRule: TooltipShowRule.FollowCross,
          showType: TooltipShowType.Standard,
          custom: [
            { title: "time", value: "{time}" },
            { title: "open", value: "{open}" },
            { title: "high", value: "{high}" },
            { title: "low", value: "{low}" },
            { title: "close", value: "{close}" },
            { title: "change", value: "{change}" },
            { title: "volume", value: "{volume}" }
          ],
          text: { color: "#d9e1ec", size: 12 }
        }
      },
      indicator: {
        bars: [
          {
            upColor: `${colors.up}b8`,
            downColor: `${colors.down}b8`,
            noChangeColor: "rgba(155, 168, 183, 0.72)"
          }
        ],
        tooltip: { showRule: TooltipShowRule.Always, showName: true, showParams: true, text: { color: "#9ba8b7", size: 12 } }
      },
      xAxis: { axisLine: { color: "rgba(160, 174, 192, 0.22)" }, tickText: { color: "#8c9bab" } },
      yAxis: { axisLine: { color: "rgba(160, 174, 192, 0.22)" }, tickText: { color: "#8c9bab" } },
      separator: { color: "#222b35" },
      crosshair: {
        horizontal: { line: { color: "rgba(217, 225, 236, 0.45)" }, text: { backgroundColor: "#263241" } },
        vertical: { line: { color: "rgba(217, 225, 236, 0.45)" }, text: { backgroundColor: "#263241" } }
      }
    }
  });
  if (!chart) {
    Message.error("K线图初始化失败");
    return;
  }
  chart.setPriceVolumePrecision(inferPricePrecision(props.records), inferVolumePrecision(props.records));
  chart.setBarSpace(10);
  chart.applyNewData(props.records);
  applySelectedIndicators();
  syncSignalMarkers();
  if (typeof props.focusTimestamp === "number" && Number.isFinite(props.focusTimestamp)) {
    chart.scrollToTimestamp?.(props.focusTimestamp);
  }
  playbackCursor.value = props.records.length;
  resizeObserver = new ResizeObserver(([entry]) => {
    if (chart && entry.contentRect.width > 0 && entry.contentRect.height > 0) chart.resize();
  });
  resizeObserver.observe(host);
}

function togglePlayback() {
  if (playing.value) {
    stopPlayback();
    return;
  }
  if (!chart || props.records.length === 0) return;
  stopPlayback();
  const needsReset = playbackCursor.value <= 0 || playbackCursor.value >= props.records.length;
  if (needsReset) {
    playbackCursor.value = 1;
    applyPlaybackResetFrame();
  }
  if (playbackCursor.value >= props.records.length) return;
  playing.value = true;
  playbackTimer = setInterval(() => {
    if (!playing.value || !chart || playbackCursor.value >= props.records.length) {
      stopPlayback();
      return;
    }
    const prevBar = props.records[playbackCursor.value - 1];
    const nextBar = props.records[playbackCursor.value];
    playbackCursor.value += 1;
    applyPlaybackStep(prevBar, nextBar);
    if (playbackCursor.value >= props.records.length) stopPlayback();
  }, PLAYBACK_INTERVAL_MS);
}

function applyPlaybackResetFrame() {
  if (!chart || props.records.length === 0) return;
  const cursor = Math.min(props.records.length, Math.max(1, playbackCursor.value));
  const slice = props.records.slice(0, cursor);
  chart.applyNewData(slice);
  syncSignalMarkers(slice[slice.length - 1]?.timestamp);
}

function applyPlaybackStep(prevBar: KlineChartRecord | undefined, nextBar: KlineChartRecord | undefined) {
  if (!chart || !nextBar) return;
  chart.updateData(nextBar);
  appendSignalMarkers(prevBar?.timestamp, nextBar.timestamp);
}

function stopPlayback() {
  if (playbackTimer) clearInterval(playbackTimer);
  playbackTimer = null;
  playing.value = false;
}

function disposeChart() {
  stopPlayback();
  resizeObserver?.disconnect();
  resizeObserver = null;
  subPaneIds.clear();
  hasMountedSignals = false;
  if (chart) disposeChartInstance(chart);
  chart = null;
}

function formatKlineNumber(value: number) {
  return Number.isFinite(value) ? value.toLocaleString(undefined, { maximumFractionDigits: 8 }) : "-";
}

watch(
  () => [props.visible, props.records, props.records.length, props.zone] as const,
  ([visible], prev) => {
    const wasVisible = prev?.[0] ?? false;
    if (visible) {
      // 每次从隐藏态重新打开弹窗（含 keep-alive 复原与多页签修改后）重新同步本地指标偏好，并重置信号展示开关。
      if (prev && !wasVisible) {
        indicators.value = loadIndicatorSelection(browserStorage());
        showSignals.value = true;
      }
      nextTick(renderChart);
    } else {
      disposeChart();
    }
  },
  { immediate: true, flush: "post" }
);

function currentPlaybackMaxTimestamp(): number | undefined {
  if (playbackCursor.value > 0 && playbackCursor.value < props.records.length) {
    return props.records[playbackCursor.value - 1]?.timestamp;
  }
  return undefined;
}

watch(
  () => [props.markers, showSignals.value] as const,
  () => {
    if (!props.visible || !chart) return;
    syncSignalMarkers(currentPlaybackMaxTimestamp());
  },
  { flush: "post" }
);

watch(
  () => props.focusTimestamp,
  ts => {
    if (props.visible && chart && typeof ts === "number" && Number.isFinite(ts)) {
      chart.scrollToTimestamp?.(ts);
    }
  },
  { flush: "post" }
);

onBeforeUnmount(() => {
  unmounted = true;
  disposeChart();
});
</script>

<style scoped>
.kline-modal-body {
  display: flex;
  flex-direction: column;
  gap: var(--moox-space-3);
  width: 100%;
  min-width: 0;
  box-sizing: border-box;
  overflow: hidden;
}
.kline-spin {
  display: block;
  width: 100%;
  min-width: 0;
}
.kline-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--moox-space-4);
  min-height: 48px;
  width: 100%;
  padding: 10px 14px;
  border: 1px solid #222b35;
  border-radius: 8px;
  box-sizing: border-box;
  color: #d9e1ec;
  background: #151a21;
  overflow: hidden;
}
.kline-symbol-block,
.kline-control-strip,
.kline-price-strip {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
  min-width: 0;
}
.kline-symbol-block strong {
  color: #fff;
  font-size: 18px;
  font-weight: 700;
}
.kline-subtitle {
  padding: 1px 6px;
  border: 1px solid #2f3b4a;
  border-radius: 4px;
  color: #d9e1ec;
  background: #1b232e;
}
.kline-notice {
  padding: 7px 12px;
  border: 1px solid rgba(60, 137, 232, 0.35);
  border-radius: 6px;
  color: #c8ddf6;
  font-size: 12px;
  line-height: 18px;
  background: rgba(60, 137, 232, 0.12);
}
.kline-symbol-block span,
.kline-control-strip {
  color: #9ba8b7;
  font-size: 12px;
}
.kline-control-strip {
  justify-content: center;
}
.kline-control-strip :deep(.arco-btn-outline) {
  border-color: #2f3b4a;
  color: #d9e1ec;
  background: transparent;
}
.kline-play-button {
  flex: 0 0 auto;
}
.kline-play-button:not(:disabled):hover {
  border-color: #26a69a;
  color: #26a69a;
}
.kline-limit-input {
  width: 108px;
}
.kline-limit-input :deep(.arco-input-wrapper) {
  border-color: #2f3b4a;
  color: #d9e1ec;
  background: #101318;
}
.kline-price-strip {
  justify-content: flex-end;
  font-weight: 600;
}
.kline-last-price {
  font-size: 20px;
}
.is-up {
  color: rgb(var(--moox-up));
}
.is-down {
  color: rgb(var(--moox-down));
}
.is-flat {
  color: #9ba8b7;
}
.kline-indicator-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px 12px;
  width: 100%;
  padding: 8px 14px;
  border: 1px solid #222b35;
  border-radius: 8px;
  box-sizing: border-box;
  background: #131820;
}
.kline-indicator-group {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}
.kline-indicator-label,
.kline-indicator-hint {
  color: #8c9bab;
  font-size: 12px;
}
.kline-indicator-divider {
  width: 1px;
  height: 16px;
  background: #273240;
}
.kline-indicator-chip {
  padding: 2px 9px;
  border: 1px solid #2f3b4a;
  border-radius: 4px;
  color: #b7c4d3;
  font-size: 12px;
  line-height: 20px;
  background: #101318;
  cursor: pointer;
  transition:
    border-color 0.15s ease,
    color 0.15s ease,
    background-color 0.15s ease;
}
.kline-indicator-chip:hover:not(.is-disabled) {
  border-color: #4f6b8a;
  color: #fff;
}
.kline-indicator-chip:focus-visible {
  outline: 2px solid #59a6ff;
  outline-offset: 1px;
}
.kline-indicator-chip.is-active {
  border-color: #3c89e8;
  color: #e6f4ff;
  background: rgba(60, 137, 232, 0.22);
}
.kline-indicator-chip.is-disabled {
  border-color: #202833;
  color: #556272;
  background: #101318;
  cursor: not-allowed;
}
.kline-chart-host {
  width: 100%;
  max-width: 100%;
  min-height: var(--kline-chart-min-height, 420px);
  height: max(min(62vh, 560px), var(--kline-chart-min-height, 420px));
  box-sizing: border-box;
  overflow: hidden;
  border: 1px solid #222b35;
  border-radius: 8px;
  background: #101318;
}
@media (max-width: 560px) {
  .kline-toolbar {
    align-items: flex-start;
    flex-direction: column;
  }
  .kline-price-strip,
  .kline-control-strip {
    justify-content: flex-start;
  }
  .kline-indicator-divider {
    display: none;
  }
}
</style>
