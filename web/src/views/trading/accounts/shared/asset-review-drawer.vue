<template>
  <a-drawer
    :visible="visible"
    :title="drawerTitle"
    width="min(960px, 100vw)"
    :footer="false"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <div class="review-body">
      <div class="review-toolbar">
        <a-radio-group v-model="days" type="button" size="small" @change="load">
          <a-radio :value="7">近 7 天</a-radio>
          <a-radio :value="30">近 30 天</a-radio>
          <a-radio :value="90">近 90 天</a-radio>
        </a-radio-group>
        <span v-if="detail?.kline_symbol" class="tx-muted review-meta">
          公开 1 小时 K 线：{{ detail.kline_symbol }}（{{ marketLabel(detail.kline_market_type) }}）
        </span>
        <span class="spacer" />
        <a-button size="small" :loading="loading" @click="load">刷新</a-button>
      </div>

      <a-alert v-if="error" type="error" :show-icon="false">{{ error }}</a-alert>

      <a-alert v-if="detail?.fill_retention_note" type="warning" :show-icon="false">
        {{ detail.fill_retention_note }}
      </a-alert>
      <a-alert v-if="retention.allBeforeBoundary" type="info" :show-icon="false">
        {{ retention.label }}
      </a-alert>
      <a-alert v-if="detail?.fills_truncated" type="info" :show-icon="false">
        窗口内成交笔数超出单次展示上限，仅叠加并列出最新的 {{ detail.fills?.length || 0 }} 笔成交。
      </a-alert>

      <div class="review-legend tx-muted">
        <span><i class="badge badge--buy">买</i> 买入成交</span>
        <span><i class="badge badge--sell">卖</i> 卖出成交</span>
        <span><i class="dash dash--cost" /> 成本线（仅永续合约与模拟盘）</span>
        <span v-if="retention.showLine"><i class="dash dash--ret" /> 成交明细保留边界（左侧无成交明细）</span>
      </div>

      <a-spin :loading="loading" class="chart-wrap">
        <div v-show="bars.length > 0" ref="chartHost" class="kline-host" />
        <a-empty v-if="!loading && !error && bars.length === 0" description="暂无公开 1 小时 K 线数据" />
      </a-spin>

      <div class="review-section">
        <h4>当前持仓（{{ holdings.length }} 条）</h4>
        <a-table
          :bordered="{ cell: true }"
          size="small"
          :data="holdings"
          :pagination="false"
          :scroll="{ x: 820 }"
          row-key="rowKey"
        >
          <template #columns>
            <a-table-column title="组合" data-index="logical_account_name" :width="140" />
            <a-table-column title="执行账户" :width="150">
              <template #cell="{ record }">
                {{ record.trading_account_name }}
                <span class="tx-muted">（{{ exchangeLabel(record.exchange) }}）</span>
              </template>
            </a-table-column>
            <a-table-column title="市场" :width="80">
              <template #cell="{ record }">{{ marketLabel(record.market_type) }}</template>
            </a-table-column>
            <a-table-column title="净数量" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtQtyShort(record.signed_quantity) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="成本价" :width="120" align="right">
              <template #cell="{ record }">
                <span v-if="record.show_cost_line && record.entry_price" class="tx-num">
                  {{ fmtPrice(record.entry_price) }}
                </span>
                <a-tooltip v-else :content="record.show_cost_line ? '暂无开仓成本价' : '实盘现货无可靠开仓成本价，不画成本线'">
                  <span class="tx-muted">—</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="标记价" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtPrice(record.mark_price) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="市值" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtMoney(record.market_value) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="未实现盈亏" :width="120" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.unrealized_pnl)">{{ fmtSigned(record.unrealized_pnl) }}</span>
              </template>
            </a-table-column>
          </template>
          <template #empty>当前范围内没有该标的持仓</template>
        </a-table>
      </div>

      <div class="review-section">
        <h4>窗口内成交明细（{{ fills.length }} 笔）</h4>
        <a-table
          :bordered="{ cell: true }"
          size="small"
          :data="fills"
          :pagination="{ pageSize: 20 }"
          :scroll="{ x: 820 }"
          row-key="fill_id"
        >
          <template #columns>
            <a-table-column title="成交时间" :width="180">
              <template #cell="{ record }">
                <span class="tx-muted tx-nowrap">{{ formatInstant(record.traded_at, displayZone) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="组合" data-index="logical_account_name" :width="140" />
            <a-table-column title="市场" :width="70">
              <template #cell="{ record }">{{ marketLabel(record.market_type) }}</template>
            </a-table-column>
            <a-table-column title="方向" :width="70">
              <template #cell="{ record }">
                <span :class="record.side === OrderSide.BUY ? 'tx-pos' : 'tx-neg'">
                  {{ record.side === OrderSide.BUY ? "买入" : "卖出" }}
                </span>
              </template>
            </a-table-column>
            <a-table-column title="成交价" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtPrice(record.price) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="数量" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtQtyShort(record.quantity) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="手续费" :width="120" align="right">
              <template #cell="{ record }">
                <span class="tx-num">
                  {{ record.fee ? `${fmtQtyShort(record.fee)} ${record.fee_asset || ""}` : "—" }}
                </span>
              </template>
            </a-table-column>
            <a-table-column title="已实现盈亏" :width="120" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.realized_pnl)">{{ fmtSigned(record.realized_pnl) }}</span>
              </template>
            </a-table-column>
          </template>
          <template #empty>窗口内暂无成交记录</template>
        </a-table>
      </div>
    </div>
  </a-drawer>
</template>

<script setup lang="ts">
import { marketColors } from "@/utils/market-colors";
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { TooltipShowRule, TooltipShowType, dispose as disposeChartInstance, init as initChart, type Chart } from "klinecharts";
import {
  AccountEnvironment,
  OrderSide,
  exchangeLabel,
  getPositionAssetDetail,
  type GetPositionAssetDetailRsp
} from "@/api/trade";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatInstant } from "@/utils/time-zone";
import { fmtMoney, fmtPrice, fmtQtyShort, fmtSigned, pnlClass } from "./format";
import { marketLabel } from "./markets";
import {
  ASSET_REVIEW_GROUP_ID,
  alignFillsToBars,
  buildRetentionBoundary,
  buildReviewOverlays,
  ensureAssetReviewOverlaysRegistered,
  extractCostLines,
  toKlineBars
} from "./asset-review-model";

const props = defineProps<{
  visible: boolean;
  asset: string;
  logicalAccountId?: string;
  tagId?: string;
  environment?: AccountEnvironment;
  settlementAsset?: string;
}>();

const emit = defineEmits<{ (event: "update:visible", value: boolean): void }>();

const displayZone = useDisplayZone();
const days = ref<7 | 30 | 90>(7);
const loading = ref(false);
const error = ref("");
const detail = ref<GetPositionAssetDetailRsp | null>(null);
const chartHost = ref<HTMLElement>();
let chart: Chart | null = null;
let resizeObserver: ResizeObserver | null = null;
let requestSeq = 0;
let renderSeq = 0;

const drawerTitle = computed(() => {
  const asset = props.asset || detail.value?.asset || "";
  const unit = detail.value?.settlement_asset || props.settlementAsset || "";
  return asset ? `${asset}${unit ? ` / ${unit}` : ""} · 持仓 K 线复盘` : "持仓 K 线复盘";
});

const bars = computed(() => toKlineBars(detail.value?.klines));
const holdings = computed(() =>
  (detail.value?.holdings || []).map((item, idx) => ({
    ...item,
    rowKey: `${item.logical_account_id}:${item.trading_account_id}:${item.market_type}:${idx}`
  }))
);
const fills = computed(() => detail.value?.fills || []);
const markers = computed(() => alignFillsToBars(fills.value, bars.value));
const costLines = computed(() => extractCostLines(detail.value?.holdings));
const retention = computed(() => buildRetentionBoundary(detail.value?.fill_retention_boundary_at, bars.value));

function inferPricePrecision(sample: number): number {
  let rawDecimals = 0;
  for (const kline of detail.value?.klines || []) {
    for (const raw of [kline.open, kline.high, kline.low, kline.close]) {
      const idx = raw.indexOf(".");
      if (idx >= 0) {
        const trimmed = raw.slice(idx + 1).replace(/0+$/, "");
        if (trimmed.length > rawDecimals) rawDecimals = trimmed.length;
      }
    }
  }
  if (rawDecimals > 0) return Math.min(8, Math.max(2, rawDecimals));
  if (!Number.isFinite(sample) || sample <= 0) return 2;
  if (sample >= 1000) return 2;
  if (sample >= 1) return 4;
  if (sample >= 0.01) return 5;
  if (sample >= 0.0001) return 6;
  return 8;
}

function disposeChart() {
  renderSeq += 1;
  resizeObserver?.disconnect();
  resizeObserver = null;
  if (chart) {
    disposeChartInstance(chart);
  }
  chart = null;
}

async function renderChart() {
  disposeChart();
  if (!props.visible || !bars.value.length) return;
  const seq = renderSeq;
  await nextTick();
  const host = chartHost.value;
  if (seq !== renderSeq || !host || !props.visible) return;

  const colors = marketColors();
  chart = initChart(host, {
    locale: "zh-CN",
    timezone: displayZone.value,
    styles: {
      grid: {
        horizontal: { color: "rgba(160, 174, 192, 0.14)" },
        vertical: { color: "rgba(160, 174, 192, 0.14)" }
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
        tooltip: {
          showRule: TooltipShowRule.FollowCross,
          showType: TooltipShowType.Standard
        }
      }
    }
  });
  if (!chart) return;
  const lastClose = bars.value[bars.value.length - 1]?.close ?? 1;
  chart.setPriceVolumePrecision(inferPricePrecision(lastClose), 2);
  chart.applyNewData(bars.value);

  ensureAssetReviewOverlaysRegistered();
  chart.removeOverlay({ groupId: ASSET_REVIEW_GROUP_ID });
  const overlays = buildReviewOverlays(bars.value, markers.value, costLines.value, retention.value);
  if (overlays.length > 0) {
    chart.createOverlay(overlays, "candle_pane");
  }

  if (typeof ResizeObserver !== "undefined") {
    resizeObserver = new ResizeObserver(() => chart?.resize());
    resizeObserver.observe(host);
  }
}

async function load() {
  if (!props.visible || !props.asset) return;
  const seq = ++requestSeq;
  loading.value = true;
  error.value = "";
  disposeChart();
  try {
    const rsp = await getPositionAssetDetail({
      asset: props.asset,
      ...(props.logicalAccountId ? { logical_account_id: props.logicalAccountId } : {}),
      ...(props.tagId ? { tag_id: props.tagId } : {}),
      ...(props.environment ? { environment: props.environment } : {}),
      ...(props.settlementAsset ? { settlement_asset: props.settlementAsset } : {}),
      days: days.value
    });
    if (seq !== requestSeq) return;
    detail.value = rsp;
    loading.value = false;
    await renderChart();
  } catch (reason) {
    if (seq === requestSeq) {
      detail.value = null;
      error.value = reason instanceof Error ? reason.message : "加载标的复盘数据失败";
    }
  } finally {
    if (seq === requestSeq) loading.value = false;
  }
}

watch(
  () => [props.visible, props.asset, props.logicalAccountId, props.tagId, props.environment, props.settlementAsset] as const,
  ([visible]) => {
    detail.value = null;
    error.value = "";
    if (visible) {
      void load();
    } else {
      requestSeq += 1;
      loading.value = false;
      disposeChart();
    }
  }
);

watch(displayZone, () => {
  if (props.visible && detail.value) void renderChart();
});

onBeforeUnmount(() => {
  requestSeq += 1;
  disposeChart();
});
</script>

<style src="./accounts.css"></style>
<style scoped>
.review-body {
  display: grid;
  gap: 12px;
}

.review-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}

.review-meta {
  font-size: 12px;
}

.spacer {
  flex: 1;
}

.review-legend {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 14px;
  font-size: 12px;
}

.review-legend span {
  display: inline-flex;
  align-items: center;
  gap: 5px;
}

.badge {
  display: inline-block;
  padding: 0 5px;
  border-radius: 3px;
  color: #ffffff;
  font-style: normal;
  font-size: 11px;
  font-weight: 600;
}

.badge--buy {
  background: rgb(var(--moox-up));
}

.badge--sell {
  background: rgb(var(--moox-down));
}

.dash {
  display: inline-block;
  width: 16px;
  border-top: 2px dashed;
}

.dash--cost {
  border-color: #165dff;
}

.dash--ret {
  border-color: #ff7d00;
}

.chart-wrap {
  display: block;
  width: 100%;
}

.kline-host {
  width: 100%;
  height: 360px;
  border: 1px solid var(--color-border-2);
  border-radius: 4px;
}

.review-section h4 {
  margin: 0 0 8px;
  font-size: 13px;
  font-weight: 600;
}
</style>
