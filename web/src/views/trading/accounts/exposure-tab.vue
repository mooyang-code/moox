<template>
  <div class="exposure-tab">
    <div class="scope-bar">
      <a-radio-group v-model="scopeMode" type="button" size="small" @change="loadAll">
        <a-radio value="env">按当前环境</a-radio>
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
          {{ tag.name }}（{{ tag.logical_account_ids?.length || 0 }} 个组合 · {{ tag.settlement_asset || "—" }}）
        </a-option>
      </a-select>

      <span class="spacer" />
      <a-button size="small" :loading="loadingExposure || loadingLeaders" @click="loadAll">刷新</a-button>
    </div>

    <!-- 跨组合净敞口 -->
    <SectionBlock title="跨组合净敞口">
      <template #sub>按基础标的汇总范围内现货/股票余额与合约持仓，多头为正、空头为负</template>
      <a-alert v-if="exposureError" type="error" class="alert" :show-icon="false">{{ exposureError }}</a-alert>

      <div v-if="exposure" class="summary-strip">
        <div class="summary-cell">
          <span class="k">纳入组合</span>
          <strong class="v tx-num">{{ exposure.logical_account_count ?? 0 }} 个</strong>
        </div>
        <div class="summary-cell">
          <span class="k">范围总权益</span>
          <strong class="v tx-num">
            {{ fmtMoney(exposure.total_equity) }}
            <small v-if="exposure.settlement_asset" class="tx-muted">{{ exposure.settlement_asset }}</small>
          </strong>
          <span v-if="exposure.total_equity_incomplete" class="tx-st tx-st--warn summary-note"
            >部分成员缺少权益快照，暂不算占比</span
          >
        </div>
        <div class="summary-cell">
          <span class="k">集中度提醒阈值</span>
          <strong class="v tx-num">{{ fmtUnsignedPercent(exposure.concentration_threshold, 1) }}</strong>
        </div>
        <div class="summary-cell">
          <span class="k">超阈值标的</span>
          <strong class="v tx-num" :class="exceededCount > 0 ? 'tx-neg' : ''">{{ exceededCount }} 个</strong>
        </div>
      </div>

      <div v-show="!loadingExposure && hasBarData" ref="barContainer" class="bar-chart" :style="{ height: `${barHeight}px` }" />
      <div v-if="loadingExposure" class="state"><a-spin /></div>
      <a-empty v-else-if="!exposureError && !exposureItems.length" description="当前范围内没有非零持仓敞口" />

      <a-table
        v-if="exposureItems.length"
        :bordered="{ cell: true }"
        size="small"
        row-key="asset"
        :data="exposureItems"
        :pagination="{ pageSize: 20, showTotal: true }"
        :scroll="{ x: 960 }"
        class="exposure-table"
      >
        <template #columns>
          <a-table-column title="标的" :width="130" fixed="left">
            <template #cell="{ record }">
              <a-link v-if="cryptoMode" @click="openReview(record.asset)">{{ record.asset }}</a-link>
              <strong v-else>{{ record.asset }}</strong>
            </template>
          </a-table-column>
          <a-table-column title="净数量" :width="120" align="right">
            <template #cell="{ record }">
              <span class="tx-num" :class="pnlClass(record.signed_quantity)">{{ fmtQtyShort(record.signed_quantity) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="净名义敞口" :width="140" align="right">
            <template #cell="{ record }">
              <span class="tx-num" :class="pnlClass(record.net_notional)">
                {{ fmtSigned(record.net_notional) }}
              </span>
            </template>
          </a-table-column>
          <a-table-column title="总名义敞口" :width="130" align="right">
            <template #cell="{ record }">
              <span class="tx-num">{{ fmtMoney(record.gross_notional) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="多头名义" :width="120" align="right">
            <template #cell="{ record }">
              <span class="tx-num">{{ fmtMoney(record.long_notional) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="空头名义" :width="120" align="right">
            <template #cell="{ record }">
              <span class="tx-num">{{ fmtMoney(record.short_notional) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="占总权益比" :width="130" align="right">
            <template #cell="{ record }">
              <span class="tx-num" :class="record.exceeds_threshold ? 'tx-neg' : ''">
                {{ fmtPercentText(record.equity_ratio) }}
              </span>
              <span v-if="record.exceeds_threshold" class="warn-chip">超阈值</span>
              <a-tooltip v-if="record.valuation_incomplete" content="该标的部分腿缺少参考价，净名义敞口不完整">
                <span class="warn-chip warn-chip--muted">缺价</span>
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column title="涉及组合" :width="90" align="right">
            <template #cell="{ record }">
              <span class="tx-num">{{ record.logical_account_count }} 个</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </SectionBlock>

    <!-- 盈亏贡献榜（仅加密货币空间显示） -->
    <SectionBlock v-if="cryptoMode" title="盈亏贡献榜">
      <template #sub>{{ leaders?.note || "按当前持仓估算，不含窗口内已平掉的部分；点击标的打开 1 小时 K 线复盘抽屉" }}</template>
      <template #extra>
        <a-radio-group v-model="windowHours" type="button" size="mini" @change="loadLeaders">
          <a-radio :value="24">24 小时</a-radio>
          <a-radio :value="72">72 小时</a-radio>
          <a-radio :value="168">7 天</a-radio>
          <a-radio :value="720">30 天</a-radio>
        </a-radio-group>
      </template>

      <a-alert v-if="leadersError" type="warning" class="alert" :show-icon="false">{{ leadersError }}</a-alert>
      <a-alert v-if="leaders?.skipped_assets?.length" type="info" class="alert" :show-icon="false">
        以下标的公开 K 线暂不可用，未计入榜单：{{ leaders.skipped_assets.join("、") }}
      </a-alert>

      <a-spin :loading="loadingLeaders" class="leaders-spin">
        <div class="leaders-grid">
          <div class="leader-panel">
            <h4 class="tx-pos">盈利贡献前十</h4>
            <a-table
              :bordered="{ cell: true }"
              size="small"
              row-key="asset"
              :data="leaders?.gainers || []"
              :pagination="false"
              :scroll="{ x: 520 }"
            >
              <template #columns>
                <a-table-column title="标的" :width="90">
                  <template #cell="{ record }">
                    <a-link @click="openReview(record.asset)">{{ record.asset }}</a-link>
                  </template>
                </a-table-column>
                <a-table-column title="估算盈亏" :width="115" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num tx-pos">{{ fmtSigned(record.estimated_pnl) }}</span>
                  </template>
                </a-table-column>
                <a-table-column title="区间涨跌" :width="95" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num" :class="pnlClass(record.price_change_pct)">
                      {{ fmtPercentText(record.price_change_pct) }}
                    </span>
                  </template>
                </a-table-column>
                <a-table-column title="现价 / 期初" :width="135" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num">{{ fmtPrice(record.current_price) }}</span>
                    <span class="tx-muted"> / {{ fmtPrice(record.past_price) }}</span>
                  </template>
                </a-table-column>
                <a-table-column title="当前名义" :width="100" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num">{{ fmtMoney(record.current_notional, 0) }}</span>
                  </template>
                </a-table-column>
              </template>
              <template #empty>暂无盈利贡献标的</template>
            </a-table>
          </div>

          <div class="leader-panel">
            <h4 class="tx-neg">亏损贡献前十</h4>
            <a-table
              :bordered="{ cell: true }"
              size="small"
              row-key="asset"
              :data="leaders?.losers || []"
              :pagination="false"
              :scroll="{ x: 520 }"
            >
              <template #columns>
                <a-table-column title="标的" :width="90">
                  <template #cell="{ record }">
                    <a-link @click="openReview(record.asset)">{{ record.asset }}</a-link>
                  </template>
                </a-table-column>
                <a-table-column title="估算盈亏" :width="115" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num tx-neg">{{ fmtSigned(record.estimated_pnl) }}</span>
                  </template>
                </a-table-column>
                <a-table-column title="区间涨跌" :width="95" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num" :class="pnlClass(record.price_change_pct)">
                      {{ fmtPercentText(record.price_change_pct) }}
                    </span>
                  </template>
                </a-table-column>
                <a-table-column title="现价 / 期初" :width="135" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num">{{ fmtPrice(record.current_price) }}</span>
                    <span class="tx-muted"> / {{ fmtPrice(record.past_price) }}</span>
                  </template>
                </a-table-column>
                <a-table-column title="当前名义" :width="100" align="right">
                  <template #cell="{ record }">
                    <span class="tx-num">{{ fmtMoney(record.current_notional, 0) }}</span>
                  </template>
                </a-table-column>
              </template>
              <template #empty>暂无亏损贡献标的</template>
            </a-table>
          </div>
        </div>
      </a-spin>
    </SectionBlock>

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
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { default as VChart } from "@visactor/vchart";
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
import { buildExposureBarSpec, isCryptoSpace, settlementOptionsForEnv, toExposureBarData } from "./exposure-model";
import AssetReviewDrawer from "./shared/asset-review-drawer.vue";
import { fmtMoney, fmtPrice, fmtQtyShort, fmtSigned, pnlClass } from "./shared/format";
import { fmtPercentText, fmtUnsignedPercent } from "./shared/performance-model";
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
const barContainer = ref<HTMLElement>();
let barChart: VChart | null = null;
let exposureSeq = 0;
let renderSeq = 0;

const leaders = ref<QueryPositionPnlLeadersRsp | null>(null);
const loadingLeaders = ref(false);
const leadersError = ref("");
let leadersSeq = 0;

const reviewVisible = ref(false);
const reviewAsset = ref("");

const exposureItems = computed(() => exposure.value?.items || []);
const exceededCount = computed(() => exposureItems.value.filter(item => item.exceeds_threshold).length);
const barData = computed(() => toExposureBarData(exposureItems.value));
const hasBarData = computed(() => barData.value.length > 0);
const barHeight = computed(() => Math.min(520, Math.max(220, barData.value.length * 28 + 64)));

function openReview(asset: string) {
  if (!cryptoMode.value || !asset) return;
  reviewAsset.value = asset;
  reviewVisible.value = true;
}

function disposeBarChart() {
  renderSeq += 1;
  barChart?.release();
  barChart = null;
}

async function renderBarChart() {
  disposeBarChart();
  if (loadingExposure.value || exposureError.value) return;
  const spec = buildExposureBarSpec(exposure.value);
  if (!spec) return;
  const seq = renderSeq;
  await nextTick();
  if (seq !== renderSeq || !barContainer.value) return;
  barChart = new VChart(spec as never, { dom: barContainer.value });
  barChart.renderSync();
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
    disposeBarChart();
    return;
  }
  loadingExposure.value = true;
  exposureError.value = "";
  disposeBarChart();
  try {
    const rsp = await queryCrossAccountExposure(req);
    if (seq !== exposureSeq) return;
    exposure.value = rsp;
    loadingExposure.value = false;
    await renderBarChart();
  } catch (error) {
    if (seq === exposureSeq) {
      exposure.value = null;
      exposureError.value = error instanceof Error ? error.message : "净敞口加载失败";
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
      leadersError.value = error instanceof Error ? error.message : "盈亏贡献榜加载失败";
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
  disposeBarChart();
});
</script>

<style src="./shared/accounts.css"></style>
<style scoped>
.exposure-tab {
  display: grid;
  gap: var(--moox-space-3);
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

.alert {
  margin-bottom: 10px;
}

.summary-strip {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: 8px;
  margin-bottom: 12px;
}

.summary-cell {
  display: grid;
  gap: 2px;
  padding: 8px 10px;
  border: 1px solid var(--color-border-2);
  border-radius: 4px;
  background: var(--color-fill-1);
}

.summary-cell .k {
  font-size: 12px;
  color: var(--color-text-3);
}

.summary-cell .v {
  font-size: 15px;
  font-weight: 600;
}

.summary-note {
  font-size: 11px;
}

.bar-chart {
  width: 100%;
  margin-bottom: 12px;
}

.state {
  display: flex;
  min-height: 160px;
  align-items: center;
  justify-content: center;
}

.exposure-table {
  margin-top: 8px;
}

.warn-chip {
  margin-left: 4px;
  padding: 0 4px;
  border-radius: 3px;
  background: rgb(var(--orange-6));
  color: #ffffff;
  font-size: 11px;
}

.warn-chip--muted {
  background: var(--color-fill-3);
  color: var(--color-text-2);
}

.leaders-spin {
  display: block;
  width: 100%;
}

.leaders-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--moox-space-3);
}

.leader-panel h4 {
  margin: 0 0 8px;
  font-size: 13px;
  font-weight: 600;
}

@media (max-width: 1080px) {
  .leaders-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
