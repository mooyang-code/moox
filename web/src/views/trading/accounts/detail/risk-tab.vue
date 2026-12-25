<template>
  <div class="risk-tab">
    <SectionBlock title="当前风险" flush>
      <template #sub>
        <InfoTip
          text="当日亏损按当日零点起算（股票空间用市场时区，其余用北京时间）。当前回撤按分钟权益点从最高净值起算，和页头按日收盘点算的不同。"
        />
        <template v-if="hasInt64(status?.latest_time)">
          数据时间 <TimeText :value="status?.latest_time" :zone="displayZone" precision="minute" />
        </template>
      </template>
      <template #extra><a-button size="small" :loading="statusLoading" @click="loadStatus">刷新</a-button></template>
      <a-alert v-if="statusError" type="error" class="alert" :show-icon="false">{{ statusError }}</a-alert>
      <a-alert v-if="status?.total_restriction" type="warning" class="alert" :show-icon="false">
        {{ status.total_restriction }}。请到
        <router-link :to="{ path: '/trading/risk', query: { tab: 'total' } }">风控管理页“全部组合”</router-link>
        查看并解除。
      </a-alert>
      <a-alert v-if="status?.settings_error" type="error" class="alert" :show-icon="false">{{ status.settings_error }}</a-alert>
      <a-alert v-if="status?.data_error" type="error" class="alert" :show-icon="false"
        >{{ status.data_error }}，暂不判断亏损。</a-alert
      >
      <a-alert v-if="status?.degraded" type="warning" class="alert" :show-icon="false">
        最新权益点里有持仓取不到价，算出的亏损可能偏大。如果今天零点时还取得到价，触发时只暂停、不自动清仓；长期取不到价的仍按设置清仓。
      </a-alert>
      <a-table
        :bordered="false"
        size="small"
        row-key="name"
        :data="readingRows"
        :loading="statusLoading && !status"
        :pagination="false"
        :scroll="{ x: 900 }"
      >
        <template #columns>
          <a-table-column title="规则" :width="140">
            <template #cell="{ record }">{{ riskReadingLabels[record.name] }}</template>
          </a-table-column>
          <a-table-column title="当前值" :width="170">
            <template #cell="{ record }">
              <span class="tx-num tx-nowrap">{{ fmtRiskValue(record.name, record.current, asset) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="上限与动作" :width="220">
            <template #cell="{ record }">
              <template v-if="record.setting.enabled">
                <span class="tx-num">{{ fmtRiskLimit(record.name, record.setting.limit, asset) }}</span>
                <div class="tx-muted sub">
                  {{ riskActionLabels[record.setting.action || ""]
                  }}{{ record.setting.reduce_ratio ? ` ${shiftDecimal(record.setting.reduce_ratio, 2)}%` : ""
                  }}{{ record.setting.overridden ? " · 未用默认" : "" }}
                </div>
              </template>
              <span v-else class="tx-muted">{{ record.setting.overridden ? "本组合已关闭" : "未开启" }}</span>
            </template>
          </a-table-column>
          <a-table-column title="计算依据">
            <template #cell="{ record }">
              <template v-if="isMarginRule(record.name)">
                <span v-if="status && marginBasisText(status, record.current)" class="tx-muted sub">{{
                  marginBasisText(status, record.current)
                }}</span>
                <div v-else class="tx-muted sub">
                  取各账户里最低的一个（<TimeText :value="record.point_time" :zone="displayZone" precision="minute" />）
                </div>
              </template>
              <template v-else-if="record.current">
                <div class="sub tx-num">
                  {{ record.name === "drawdown" ? "最高点" : "起点" }} {{ fmtMoney(record.base_equity) }}（<TimeText
                    :value="record.base_time"
                    :zone="displayZone"
                    precision="minute"
                  />）
                </div>
                <div class="tx-muted sub tx-num">
                  净流入 {{ fmtSigned(record.net_cashflow) }} · 当前权益 {{ fmtMoney(record.equity) }}
                </div>
              </template>
              <span v-else class="tx-muted">权益数据还不够，暂时算不出</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </SectionBlock>

    <RiskSettingsPanel
      :logical-account-id="logical.logical_account_id"
      :asset="asset"
      :stock-only="isStockLogical(logical)"
      @saved="onSaved"
    />

    <SectionBlock title="触发记录" flush>
      <a-alert v-if="eventsError" type="error" class="alert" :show-icon="false">{{ eventsError }}</a-alert>
      <RiskEventsTable
        :events="events"
        :loading="eventsLoading && events.length === 0"
        :asset="asset"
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
    </SectionBlock>
  </div>
</template>

<script setup lang="ts">
import { shiftDecimal } from "@/utils/decimal";
import { computed, inject, onBeforeUnmount, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import TimeText from "@/components/time-text/index.vue";
import { usePolling } from "@/hooks/usePolling";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { hasInt64 } from "@/utils/int64";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { listRiskEvents, listRiskStatus, releaseRiskEvents, type RiskEvent, type RiskStatus } from "@/api/trade";
import { fmtMoney, fmtSigned } from "../shared/format";
import SectionBlock from "../shared/section-block.vue";
import InfoTip from "@/components/info-tip/index.vue";
import RiskEventsTable from "../../risk/risk-events-table.vue";
import RiskSettingsPanel from "../../risk/risk-settings-panel.vue";
import {
  fmtRiskLimit,
  fmtRiskValue,
  isMarginRule,
  marginBasisText,
  riskActionLabels,
  riskReadingLabels
} from "../../risk/risk-model";
import { isStockLogical } from "../shared/markets";
import { detailContextKey } from "./context";

const PAGE_SIZE = 20;

const context = inject(detailContextKey);
if (!context) throw new Error("缺少账户详情上下文");
const { logical, dataVersion, reload, bumpDataVersion } = context;
const displayZone = useDisplayZone();
const asset = computed(() => logical.value.settlement_asset);
const logicalId = computed(() => logical.value.logical_account_id);

// ---- 当前风险 ----
const status = ref<RiskStatus | null>(null);
const statusLoading = ref(false);
const statusError = ref("");
const statusRequests = createLatestRequestGuard();
async function loadStatus() {
  const request = statusRequests.begin();
  statusLoading.value = true;
  try {
    const rsp = await listRiskStatus({ logical_account_id: logicalId.value });
    if (!request.isLatest()) return;
    status.value = rsp.statuses?.[0] ?? null;
    statusError.value = "";
  } catch (cause) {
    if (request.isLatest()) statusError.value = cause instanceof Error ? cause.message : "当前风险读取失败";
  } finally {
    if (request.isLatest()) statusLoading.value = false;
  }
}
// 触发记录也跟着刷新：停在这个页签时触发了新规则，或改设置后后端结束了旧的只告警记录，表格要能看到。
usePolling(() => Promise.all([loadStatus(), loadEvents()]), 30_000);
// 股票组合没有保证金率
const readingRows = computed(() =>
  (status.value?.rules || [])
    .filter(item => !(isStockLogical(logical.value) && isMarginRule(item.setting.rule)))
    .map(item => ({ ...item, name: item.setting.rule }))
);

// ---- 触发记录 ----
const events = ref<RiskEvent[]>([]);
const total = ref(0);
const page = ref(1);
const eventsLoading = ref(false);
const eventsError = ref("");
const acknowledging = ref("");
const eventRequests = createLatestRequestGuard();
async function loadEvents() {
  const request = eventRequests.begin();
  eventsLoading.value = true;
  try {
    const rsp = await listRiskEvents({ logical_account_id: logicalId.value, page: { page: page.value, size: PAGE_SIZE } });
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

watch(
  [logicalId, dataVersion],
  ([id], previous) => {
    if (id !== previous[0]) {
      status.value = null;
      events.value = [];
      page.value = 1;
    }
    void loadStatus();
    void loadEvents();
  },
  { immediate: true }
);

async function acknowledge(event: RiskEvent) {
  acknowledging.value = event.event_id;
  try {
    await releaseRiskEvents({ logical_account_id: event.logical_account_id, event_ids: [event.event_id], note: "已知晓" });
    bumpDataVersion?.();
    void reload().catch(() => undefined);
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "操作失败");
    void loadEvents();
  } finally {
    acknowledging.value = "";
  }
}

function onSaved() {
  void loadStatus();
  void loadEvents();
  void reload().catch(() => undefined);
}

onBeforeUnmount(() => {
  statusRequests.invalidate();
  eventRequests.invalidate();
});
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.risk-tab {
  display: grid;
  gap: var(--moox-space-4);
}

.sub {
  font-size: 12px;
}

.alert {
  margin: var(--moox-space-2) 16px;
}

.pager {
  justify-content: flex-end;
  padding: var(--moox-space-3) 16px;
}
</style>
