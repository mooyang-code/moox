<template>
  <div class="exposure-tab">
    <p class="tab-desc tx-muted">
      把所有组合的持仓按币种加总，看你在每个币上总共押了多少、方向是多还是空，找出几个策略同时押同一个币的情况。
    </p>
    <div class="scope-bar">
      <a-radio-group v-model="scopeMode" type="button" size="small" @change="loadAll">
        <a-radio value="env">当前环境</a-radio>
        <a-radio value="tag" :disabled="!envTags.length">按标签</a-radio>
      </a-radio-group>

      <a-select
        v-if="scopeMode === 'env' && settlementOptions.length > 1"
        v-model="settlementAsset"
        size="small"
        style="width: 140px"
        @change="loadAll"
      >
        <a-option v-for="asset in settlementOptions" :key="asset" :value="asset">结算 {{ asset }}</a-option>
      </a-select>

      <a-select
        v-if="scopeMode === 'tag'"
        v-model="selectedTagId"
        size="small"
        placeholder="选择标签"
        style="width: 220px"
        @change="loadAll"
      >
        <a-option v-for="tag in envTags" :key="tag.tag_id" :value="tag.tag_id">
          {{ tag.name }}（{{ tag.logical_account_ids?.length || 0 }} 个组合）
        </a-option>
      </a-select>

      <span class="spacer" />
      <a-button size="small" :loading="loadingExposure || loadingLeaders" @click="loadAll">刷新</a-button>
    </div>

    <div class="layout" :class="{ single: !cryptoMode }">
      <SectionBlock title="持仓集中度" flush>
        <template #sub>
          <template v-if="exposure">
            {{ exposure.logical_account_count ?? 0 }} 个组合 · 合计权益 {{ fmtMoney(exposure.total_equity) }}
            {{ exposure.settlement_asset }} · 提醒线 {{ fmtUnsignedPercent(exposure.concentration_threshold, 0) }}
            <span v-if="exceededCount > 0" class="tx-warn"> · {{ exceededCount }} 个币超过提醒线</span>
            <span v-if="exposure.total_equity_incomplete" class="tx-warn"> · 有组合缺少权益，暂不算占比</span>
          </template>
          <template v-else>多头为正、空头为负</template>
        </template>
        <a-alert v-if="exposureError" type="error" class="alert" :show-icon="false">{{ exposureError }}</a-alert>
        <div v-if="loadingExposure" class="state"><a-spin /></div>
        <a-empty v-else-if="!exposureError && !exposureItems.length" class="state" description="当前范围内没有持仓" />
        <a-table
          v-else-if="exposureItems.length"
          :bordered="false"
          size="small"
          row-key="asset"
          :data="exposureItems"
          :pagination="exposureItems.length > 20 ? { pageSize: 20, showTotal: true } : false"
          :scroll="{ x: 760 }"
        >
          <template #columns>
            <a-table-column title="币" :width="110">
              <template #cell="{ record }">
                <a-link v-if="cryptoMode" @click="openReview(record.asset)">{{ record.asset }}</a-link>
                <strong v-else>{{ record.asset }}</strong>
                <div class="tx-muted tx-num sub">{{ fmtQtyShort(record.signed_quantity) }}</div>
              </template>
            </a-table-column>
            <a-table-column :title="`净名义（${exposure?.settlement_asset || ''}）`" :width="130" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.net_notional)">{{ fmtSigned(record.net_notional) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="占权益" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="record.exceeds_threshold ? 'tx-warn' : ''">{{
                  fmtPercentText(record.equity_ratio, 1)
                }}</span>
                <a-tooltip v-if="record.valuation_incomplete" content="这个币有一部分取不到价格，净名义不完整">
                  <span class="tx-muted sub-mark">缺价</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="空 ← 0 → 多" :width="BAR_WIDTH + 24">
              <template #cell="{ record }">
                <svg
                  :viewBox="`0 0 ${BAR_WIDTH} 16`"
                  :width="BAR_WIDTH"
                  height="16"
                  role="img"
                  :aria-label="`占权益 ${fmtPercentText(record.equity_ratio, 1)}`"
                  class="bar"
                >
                  <line
                    v-if="thresholdOffset !== null"
                    :x1="BAR_HALF + thresholdOffset"
                    :x2="BAR_HALF + thresholdOffset"
                    y1="0"
                    y2="16"
                    class="bar-limit"
                  />
                  <line
                    v-if="thresholdOffset !== null"
                    :x1="BAR_HALF - thresholdOffset"
                    :x2="BAR_HALF - thresholdOffset"
                    y1="0"
                    y2="16"
                    class="bar-limit"
                  />
                  <rect
                    v-if="barOf(record.equity_ratio, record.net_notional)"
                    :x="barOf(record.equity_ratio, record.net_notional)!.x"
                    y="4"
                    :width="barOf(record.equity_ratio, record.net_notional)!.width"
                    height="8"
                    :class="barOf(record.equity_ratio, record.net_notional)!.long ? 'bar-long' : 'bar-short'"
                  />
                  <line :x1="BAR_HALF" :x2="BAR_HALF" y1="0" y2="16" class="bar-axis" />
                </svg>
              </template>
            </a-table-column>
            <a-table-column title="多头" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtMoney(record.long_notional) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="空头" :width="110" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtMoney(record.short_notional) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="组合" :width="60" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ record.logical_account_count }}</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
        <p v-if="exposureItems.length" class="foot tx-muted">横条长度是占合计权益的比例，虚线是提醒线。</p>
      </SectionBlock>

      <!-- 盈亏贡献（仅加密货币空间） -->
      <SectionBlock v-if="cryptoMode" title="盈亏贡献">
        <template #sub>按当前持仓估算</template>
        <template #extra>
          <a-radio-group v-model="windowHours" type="button" size="mini" @change="loadLeaders">
            <a-radio :value="24">24 小时</a-radio>
            <a-radio :value="72">3 天</a-radio>
            <a-radio :value="168">7 天</a-radio>
            <a-radio :value="720">30 天</a-radio>
          </a-radio-group>
        </template>
        <a-alert v-if="leadersError" type="warning" class="alert" :show-icon="false">{{ leadersError }}</a-alert>
        <a-spin :loading="loadingLeaders" class="leaders-spin">
          <div class="leaders">
            <table v-for="side in leaderSides" :key="side.title" class="leader-table tx-num">
              <thead>
                <tr>
                  <th>{{ side.title }}</th>
                  <th class="r">{{ exposure?.settlement_asset || "估算盈亏" }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="row in side.rows" :key="row.asset">
                  <td>
                    <a-link @click="openReview(row.asset)">{{ row.asset }}</a-link>
                    <div class="tx-muted sub">{{ fmtPercentText(row.price_change_pct) }}</div>
                  </td>
                  <td class="r" :class="pnlClass(row.estimated_pnl)">{{ fmtSigned(row.estimated_pnl) }}</td>
                </tr>
                <tr v-if="!side.rows.length">
                  <td colspan="2" class="tx-muted">没有</td>
                </tr>
              </tbody>
            </table>
          </div>
        </a-spin>
        <p class="foot tx-muted">
          不含这段时间内已经平掉的部分；点币名打开 1 小时 K 线复盘。<template v-if="leaders?.skipped_assets?.length"
            >取不到行情、没有计入：{{ leaders.skipped_assets.join("、") }}。</template
          >
        </p>
      </SectionBlock>
    </div>

    <AssetReviewDrawer
      v-if="cryptoMode"
      v-model:visible="reviewVisible"
      :asset="reviewAsset"
      :tag-id="scopeMode === 'tag' ? selectedTagId : undefined"
      :environment="scopeMode === 'env' ? toAccountEnvironment(env) : undefined"
      :settlement-asset="scopeMode === 'env' ? activeSettlement : undefined"
    />
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import {
  queryCrossAccountExposure,
  queryPositionPnlLeaders,
  type LogicalAccount,
  type PortfolioTag,
  type QueryCrossAccountExposureRsp,
  type QueryPositionPnlLeadersRsp
} from "@/api/trade";
import { toAccountEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { useSpaceStore } from "@/store/modules/space";
import { tagsForEnvironment } from "./account-list";
import { exposureBarGeometry, exposureBarScale, isCryptoSpace, settlementOptionsForEnv } from "./exposure-model";
import AssetReviewDrawer from "./shared/asset-review-drawer.vue";
import { fmtMoney, fmtQtyShort, fmtSigned, pnlClass } from "./shared/format";
import { fmtPercentText, fmtUnsignedPercent, parseOptionalNumber } from "./shared/performance-model";
import SectionBlock from "./shared/section-block.vue";

const props = withDefaults(
  defineProps<{
    env: Environment;
    tags: PortfolioTag[];
    logicals: LogicalAccount[];
    initialized?: boolean;
  }>(),
  { initialized: true }
);

const spaceStore = useSpaceStore();
const cryptoMode = computed(() => isCryptoSpace(spaceStore.selectedSpaceId));
const envTags = computed(() => tagsForEnvironment(props.tags, props.env, false));
const settlementOptions = computed(() => settlementOptionsForEnv(props.logicals, props.env));

const scopeMode = ref<"env" | "tag">("env");
const settlementAsset = ref("");
const selectedTagId = ref("");
const windowHours = ref<24 | 72 | 168 | 720>(24);

const activeSettlement = computed(() => {
  if (settlementAsset.value && settlementOptions.value.includes(settlementAsset.value)) return settlementAsset.value;
  return settlementOptions.value[0] || "";
});

const exposure = ref<QueryCrossAccountExposureRsp | null>(null);
const loadingExposure = ref(false);
const exposureError = ref("");
let exposureSeq = 0;

const leaders = ref<QueryPositionPnlLeadersRsp | null>(null);
const loadingLeaders = ref(false);
const leadersError = ref("");
let leadersSeq = 0;

const reviewVisible = ref(false);
const reviewAsset = ref("");

const exposureItems = computed(() => exposure.value?.items || []);
const exceededCount = computed(() => exposureItems.value.filter(item => item.exceeds_threshold).length);
// 行内横条：以 0 为中线，多头向右、空头向左，长度是占合计权益的比例
const BAR_WIDTH = 200;
const BAR_HALF = BAR_WIDTH / 2;
const threshold = computed(() => parseOptionalNumber(exposure.value?.concentration_threshold));
const barScale = computed(() => exposureBarScale(exposureItems.value, threshold.value));
const thresholdOffset = computed(() =>
  threshold.value && threshold.value > 0 ? Math.min(threshold.value / barScale.value, 1) * BAR_HALF : null
);
const maxNet = computed(() =>
  Math.max(0, ...exposureItems.value.map(item => Math.abs(parseOptionalNumber(item.net_notional) ?? 0)))
);
function barOf(ratio: string | undefined, net?: string) {
  const value = parseOptionalNumber(ratio);
  if (value !== null) return exposureBarGeometry(value, barScale.value, BAR_HALF);
  const netValue = parseOptionalNumber(net);
  return netValue !== null && maxNet.value > 0 ? exposureBarGeometry(netValue / maxNet.value, 1, BAR_HALF) : null;
}
const leaderSides = computed(() => [
  { title: "盈利", rows: leaders.value?.gainers || [] },
  { title: "亏损", rows: leaders.value?.losers || [] }
]);

function openReview(asset: string) {
  if (!cryptoMode.value || !asset) return;
  reviewAsset.value = asset;
  reviewVisible.value = true;
}

function currentScopeReq() {
  if (scopeMode.value === "tag") {
    return selectedTagId.value ? { tag_id: selectedTagId.value } : null;
  }
  return {
    environment: toAccountEnvironment(props.env),
    ...(activeSettlement.value ? { settlement_asset: activeSettlement.value } : {})
  };
}

async function loadExposure() {
  const req = currentScopeReq();
  const seq = ++exposureSeq;
  if (!req) {
    loadingExposure.value = false;
    exposure.value = null;
    exposureError.value = "";
    return;
  }
  loadingExposure.value = true;
  exposureError.value = "";
  try {
    const rsp = await queryCrossAccountExposure(req);
    if (seq !== exposureSeq) return;
    exposure.value = rsp;
  } catch (error) {
    if (seq === exposureSeq) {
      exposure.value = null;
      exposureError.value = error instanceof Error ? error.message : "持仓集中度读取失败";
    }
  } finally {
    if (seq === exposureSeq) loadingExposure.value = false;
  }
}

async function loadLeaders() {
  const seq = ++leadersSeq;
  if (!cryptoMode.value) {
    loadingLeaders.value = false;
    leaders.value = null;
    leadersError.value = "";
    return;
  }
  const req = currentScopeReq();
  if (!req) {
    loadingLeaders.value = false;
    leaders.value = null;
    leadersError.value = "";
    return;
  }
  loadingLeaders.value = true;
  leadersError.value = "";
  try {
    const rsp = await queryPositionPnlLeaders({ ...req, window_hours: windowHours.value });
    if (seq !== leadersSeq) return;
    leaders.value = rsp;
  } catch (error) {
    if (seq === leadersSeq) {
      leaders.value = null;
      leadersError.value = error instanceof Error ? error.message : "盈亏贡献读取失败";
    }
  } finally {
    if (seq === leadersSeq) loadingLeaders.value = false;
  }
}

function loadAll() {
  void loadExposure();
  void loadLeaders();
}

watch(
  [() => props.initialized, () => props.env, settlementOptions, envTags],
  ([initialized]) => {
    if (!initialized) return;
    if (!settlementOptions.value.includes(settlementAsset.value)) {
      settlementAsset.value = settlementOptions.value[0] || "";
    }
    if (scopeMode.value === "tag" && !envTags.value.some(tag => tag.tag_id === selectedTagId.value)) {
      selectedTagId.value = envTags.value[0]?.tag_id || "";
      if (!selectedTagId.value) scopeMode.value = "env";
    } else if (!selectedTagId.value && envTags.value.length) {
      selectedTagId.value = envTags.value[0].tag_id;
    }
    loadAll();
  },
  { immediate: true }
);

watch(cryptoMode, () => {
  if (!cryptoMode.value) reviewVisible.value = false;
  if (props.initialized) void loadLeaders();
});

onBeforeUnmount(() => {
  exposureSeq += 1;
  leadersSeq += 1;
});
</script>

<style src="./shared/accounts.css"></style>
<style scoped>
.exposure-tab {
  display: grid;
  gap: var(--moox-space-3);
}

.tab-desc {
  margin: var(--moox-space-2) 0 0;
  font-size: 13px;
}

.scope-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}

.spacer {
  flex: 1;
}

.layout {
  display: grid;
  grid-template-columns: minmax(0, 2fr) minmax(280px, 1fr);
  gap: var(--moox-space-3);
  align-items: start;
}

.layout.single {
  grid-template-columns: minmax(0, 1fr);
}

@media (max-width: 1080px) {
  .layout {
    grid-template-columns: minmax(0, 1fr);
  }
}

.alert {
  margin: 0 16px 10px;
}

.state {
  display: flex;
  min-height: 160px;
  align-items: center;
  justify-content: center;
}

.sub {
  font-size: 12px;
}

.sub-mark {
  margin-left: 4px;
  font-size: 12px;
}

.tx-warn {
  color: rgb(var(--orange-6));
}

.bar {
  display: block;
}

.bar-axis {
  stroke: var(--color-text-3);
}

.bar-limit {
  stroke: rgb(var(--orange-6));
  stroke-dasharray: 2 2;
}

.bar-long {
  fill: rgb(var(--moox-up));
}

.bar-short {
  fill: rgb(var(--moox-down));
}

.foot {
  margin: 8px 16px 12px;
  font-size: 12px;
}

.leaders-spin {
  display: block;
  width: 100%;
}

.leaders {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
}

.leader-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}

.leader-table th {
  padding: 6px 0;
  border-bottom: 1px solid var(--color-border-2);
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
  text-align: left;
}

.leader-table td {
  padding: 6px 0;
  border-bottom: 1px solid var(--color-border-1);
}

.leader-table .r {
  text-align: right;
}
</style>
