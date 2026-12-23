<template>
  <div class="moox-page tx-risk">
    <div class="moox-inner">
      <PageTitleTabs :model-value="tab" :items="TABS" aria-label="风控管理" @change="setTab" />

      <template v-if="tab === 'accounts'">
        <div class="list-toolbar">
          <span class="list-count">
            共 {{ statuses.length }} 个组合<template v-if="restrictedCount">，限制开仓 {{ restrictedCount }} 个</template>
            <InfoTip :text="readingTip" />
          </span>
          <span class="spacer" />
          <a-button :loading="statusLoading" @click="loadStatuses">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
        </div>
        <a-alert v-if="statusError" type="error" class="alert">{{ statusError }}</a-alert>
        <a-table
          :bordered="{ cell: true }"
          size="small"
          row-key="logical_account_id"
          :data="statuses"
          :loading="statusLoading && !statuses.length"
          :pagination="false"
          :scroll="{ x: 1100 }"
        >
          <template #columns>
            <a-table-column title="组合" :width="180">
              <template #cell="{ record }">
                <router-link :to="riskDetailLink(record.logical_account_id)">{{ record.name }}</router-link>
                <div class="tx-muted sub">
                  {{ environmentLabel(logicalEnvironment(record)) }} ·
                  {{ record.control_mode === ControlMode.MANUAL ? "自主下单" : "策略" }}
                </div>
              </template>
            </a-table-column>
            <a-table-column
              v-for="rule in lossRuleNames"
              :key="rule"
              :title="riskReadingLabels[rule]"
              :width="rule === 'daily_loss_amount' ? 180 : 140"
            >
              <template #cell="{ record }">
                <span class="tx-num tx-nowrap">{{
                  fmtRiskValue(rule, ruleOf(record, rule)?.current, record.settlement_asset)
                }}</span>
                <div class="tx-muted tx-num sub">{{ limitText(record, rule) }}</div>
              </template>
            </a-table-column>
            <a-table-column v-if="!stockCurrency" title="保证金率" :width="170">
              <template #cell="{ record }">
                <template v-if="marginReadingsOf(record).length">
                  <template v-for="item in marginReadingsOf(record)" :key="item.setting.rule">
                    <span class="tx-num">{{ fmtRiskValue(item.setting.rule, item.current, record.settlement_asset) }}</span>
                    <div class="tx-muted tx-num sub">
                      {{ item.setting.rule === "unified_mmr" ? "统一账户 " : "" }}{{ limitText(record, item.setting.rule) }}
                    </div>
                  </template>
                </template>
                <span v-else class="tx-muted sub">{{ marginBasisText(record, undefined) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="状态" :width="200">
              <template #cell="{ record }">
                <StatusMark :tone="stateOf(record).tone">{{ stateOf(record).text }}</StatusMark>
                <div v-if="record.total_restriction" class="tx-muted sub">{{ record.total_restriction }}</div>
                <div v-if="record.degraded" class="tx-muted sub">有持仓取不到价</div>
                <div v-if="record.data_error && record.restricted" class="tx-muted sub">数据停更，暂不判断</div>
              </template>
            </a-table-column>
            <a-table-column title="数据时间" :width="150">
              <template #cell="{ record }">
                <span class="tx-muted tx-nowrap"
                  ><TimeText :value="record.latest_time" :zone="displayZone" precision="minute"
                /></span>
              </template>
            </a-table-column>
          </template>
          <template #empty>这个空间还没有组合账户</template>
        </a-table>
      </template>

      <div v-else-if="tab === 'defaults'" class="defaults">
        <RiskSettingsPanel :stock-only="Boolean(stockCurrency)" :asset="stockCurrency" @saved="loadStatuses" />
      </div>

      <TotalRiskPanel v-else-if="tab === 'total'" />

      <template v-else>
        <div class="list-toolbar">
          <span class="list-count">共 {{ total }} 条</span>
          <span class="spacer" />
          <a-switch v-model="activeOnly" size="small" aria-label="只看未解除" />
          <span class="tx-muted">只看未解除</span>
          <a-button :loading="eventsLoading" @click="loadEvents">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
        </div>
        <a-alert v-if="eventsError" type="error" class="alert">{{ eventsError }}</a-alert>
        <RiskEventsTable
          :events="events"
          :loading="eventsLoading"
          show-name
          :names="names"
          :assets="assets"
          :acknowledging="acknowledging"
          @ack="acknowledge"
        />
        <a-pagination
          v-if="total > PAGE_SIZE"
          class="pager"
          :total="total"
          :current="page"
          :page-size="PAGE_SIZE"
          @change="changePage"
        />
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { Message } from "@arco-design/web-vue";
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import InfoTip from "@/components/info-tip/index.vue";
import TimeText from "@/components/time-text/index.vue";
import { usePolling } from "@/hooks/usePolling";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { useSpaceStore } from "@/store/modules/space";
import { createLatestRequestGuard } from "@/utils/latest-request";
import {
  ControlMode,
  listRiskEvents,
  listRiskStatus,
  releaseRiskEvents,
  type RiskEvent,
  type RiskRuleStatus,
  type RiskStatus
} from "@/api/trade";
import { environmentLabel, logicalEnvironment } from "@/components/trade-confirm/environment";
import { tradingAccountDetailLink } from "@/router/links";
import StatusMark from "../accounts/shared/status-mark.vue";
import RiskEventsTable from "./risk-events-table.vue";
import RiskSettingsPanel from "./risk-settings-panel.vue";
import TotalRiskPanel from "./total-risk-panel.vue";
import {
  fmtRiskLimit,
  fmtRiskValue,
  isMarginRule,
  lossRuleNames,
  marginBasisText,
  marginRuleNames,
  primaryRestriction,
  riskEventState,
  riskReadingLabels
} from "./risk-model";

defineOptions({ name: "trading-risk" });

const PAGE_SIZE = 20;
const TABS = [
  { key: "accounts", label: "组合" },
  { key: "defaults", label: "默认设置" },
  { key: "events", label: "触发记录" },
  { key: "total", label: "全部组合" }
] as const;
type Tab = (typeof TABS)[number]["key"];

const route = useRoute();
const router = useRouter();
const displayZone = useDisplayZone();
// 股票空间的计价币固定，下单前上限也只有一组每小时额度；与后端一样按空间 ID 判定
const STOCK_CURRENCIES: Record<string, string> = { stockcn: "CNY", stockhk: "HKD", stockus: "USD" };
const spaceStore = useSpaceStore();
const stockCurrency = computed(() => STOCK_CURRENCIES[spaceStore.selectedSpaceId] ?? "");
const readingTip = computed(
  () =>
    "当日亏损按当日零点起算（股票空间用市场时区，其余用北京时间），赚钱时写作盈利。当前回撤是距最高点的回落，按分钟权益点算，和页头、绩效页按日收盘点算的回撤不同。" +
    (stockCurrency.value ? "" : "保证金率按账户快照判断，只对实盘账户生效。")
);
const tab = computed<Tab>(() => TABS.find(item => item.key === route.query.tab)?.key ?? "accounts");
function setTab(key: string) {
  void router.replace({ query: { ...route.query, tab: key === "accounts" ? undefined : key } });
}

// ---- 组合读数 ----
const statuses = ref<RiskStatus[]>([]);
const statusLoading = ref(false);
const statusError = ref("");
const statusRequests = createLatestRequestGuard();
async function loadStatuses() {
  const request = statusRequests.begin();
  statusLoading.value = true;
  try {
    const rsp = await listRiskStatus();
    if (!request.isLatest()) return;
    statuses.value = rsp.statuses || [];
    statusError.value = "";
  } catch (cause) {
    if (request.isLatest()) statusError.value = cause instanceof Error ? cause.message : "风控状况读取失败";
  } finally {
    if (request.isLatest()) statusLoading.value = false;
  }
}
void loadStatuses();
usePolling(loadStatuses, 30_000);

const restrictedCount = computed(() => statuses.value.filter(item => item.restricted).length);
const names = computed(() => Object.fromEntries(statuses.value.map(item => [item.logical_account_id, item.name])));
const assets = computed(() => Object.fromEntries(statuses.value.map(item => [item.logical_account_id, item.settlement_asset])));

function ruleOf(status: RiskStatus, rule: string): RiskRuleStatus | undefined {
  return status.rules?.find(item => item.setting.rule === rule);
}
function limitText(status: RiskStatus, rule: string): string {
  const setting = ruleOf(status, rule)?.setting;
  if (!setting?.enabled) return setting?.overridden ? "单独关闭" : "未开启";
  const name = isMarginRule(rule) ? "阈值" : "上限";
  return `${name} ${fmtRiskLimit(rule, setting.limit, status.settlement_asset)}${setting.overridden ? " · 单独设置" : ""}`;
}
/** 有读数的保证金规则：普通账户和统一账户各一条。 */
function marginReadingsOf(status: RiskStatus): RiskRuleStatus[] {
  return marginRuleNames.map(rule => ruleOf(status, rule)).filter((item): item is RiskRuleStatus => Boolean(item?.current));
}
function stateOf(status: RiskStatus): { text: string; tone: "ok" | "warn" | "bad" | "" } {
  if (status.settings_error) return { text: status.settings_error, tone: "bad" };
  const events = status.active_events || [];
  const restricting = primaryRestriction(events);
  if (restricting) return riskEventState(restricting);
  if (status.total_restriction) return { text: "全部组合限制开仓", tone: "bad" };
  // 停更时只告警记录不能盖掉它：更严的规则这时已经不判断了
  if (status.data_error) return { text: "数据停更，暂不判断", tone: "bad" };
  if (events.length) return { text: "只告警", tone: "warn" };
  // 不在保证金率风控范围内的组合，默认开启的保证金规则不算开启
  const relevant = status.rules?.filter(item => status.margin_applicable || !isMarginRule(item.setting.rule));
  if (!relevant?.some(item => item.setting.enabled)) return { text: "未开启", tone: "" };
  return { text: "正常", tone: "ok" };
}
function riskDetailLink(logicalAccountId: string) {
  return { ...tradingAccountDetailLink(logicalAccountId), query: { tab: "risk" } };
}

// ---- 触发记录 ----
const events = ref<RiskEvent[]>([]);
const total = ref(0);
const page = ref(1);
const activeOnly = ref(false);
const eventsLoading = ref(false);
const eventsError = ref("");
const acknowledging = ref("");
const eventRequests = createLatestRequestGuard();
async function loadEvents() {
  const request = eventRequests.begin();
  eventsLoading.value = true;
  try {
    const rsp = await listRiskEvents({ active_only: activeOnly.value, page: { page: page.value, size: PAGE_SIZE } });
    if (!request.isLatest()) return;
    events.value = rsp.events || [];
    total.value = Number(rsp.page_result?.total || 0);
    eventsError.value = "";
  } catch (cause) {
    if (request.isLatest()) eventsError.value = cause instanceof Error ? cause.message : "触发记录读取失败";
  } finally {
    if (request.isLatest()) eventsLoading.value = false;
  }
}
function changePage(value: number) {
  page.value = value;
  void loadEvents();
}
watch(activeOnly, () => changePage(1));
watch(
  tab,
  value => {
    if (value === "events") void loadEvents();
  },
  { immediate: true }
);

async function acknowledge(event: RiskEvent) {
  acknowledging.value = event.event_id;
  try {
    await releaseRiskEvents({ logical_account_id: event.logical_account_id, event_ids: [event.event_id], note: "已知晓" });
    await Promise.all([loadEvents(), loadStatuses()]);
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "操作失败");
  } finally {
    acknowledging.value = "";
  }
}

onBeforeUnmount(() => {
  statusRequests.invalidate();
  eventRequests.invalidate();
});
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped src="../accounts/shared/list-toolbar.css"></style>
<style scoped>
.sub {
  font-size: 12px;
}

.alert {
  margin-bottom: var(--moox-space-3);
}

.defaults {
  max-width: 900px;
  padding-top: var(--moox-space-2);
}

.pager {
  justify-content: flex-end;
  margin-top: var(--moox-space-3);
}
</style>
