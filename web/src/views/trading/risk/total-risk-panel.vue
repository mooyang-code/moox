<template>
  <div class="total">
    <div class="list-toolbar">
      <span class="list-count">
        本空间按（环境，结算币）分桶的组合合计
        <InfoTip
          text="只看当日亏损，当日起点和单个组合一样。按（环境，结算币）分别汇总同结算币组合的权益与盈亏（如 USDT 与 USDC 各自独立）。触发后只暂停并限制同环境同结算币的组合开仓，不影响另一结算币组合；策略组合要在解除记录后分别恢复。"
        />
      </span>
      <span class="spacer" />
      <a-button :loading="statusLoading" @click="reload">
        <template #icon><icon-refresh /></template>
        刷新
      </a-button>
    </div>
    <a-alert v-if="statusError" type="error" class="alert">{{ statusError }}</a-alert>
    <a-table
      :bordered="{ cell: true }"
      size="small"
      row-key="row_key"
      :data="tableRows"
      :loading="statusLoading && !statuses.length"
      :pagination="false"
      :scroll="{ x: 1120 }"
    >
      <template #columns>
        <a-table-column title="环境 / 结算币" :width="150">
          <template #cell="{ record }">
            <a-space size="mini">
              <span>{{ labelOf(record.environment) }}</span>
              <a-tag size="small">{{ record.settlement_asset }}</a-tag>
            </a-space>
            <div class="tx-muted sub">计入 {{ record.account_count || 0 }} 个组合</div>
          </template>
        </a-table-column>
        <a-table-column
          v-for="rule in totalRuleNames"
          :key="rule"
          :title="riskRuleLabels[rule]"
          :width="rule === 'daily_loss_amount' ? 180 : 140"
        >
          <template #cell="{ record }">
            <span class="tx-num tx-nowrap">{{
              fmtRiskValue(rule, ruleOf(record, rule)?.current, record.settlement_asset || "")
            }}</span>
            <div class="tx-muted tx-num sub">{{ limitText(record, rule) }}</div>
          </template>
        </a-table-column>
        <a-table-column title="合计权益" :width="160">
          <template #cell="{ record }">
            <span class="tx-num">{{
              record.latest_equity ? `${fmtMoney(record.latest_equity)} ${record.settlement_asset || ""}` : "—"
            }}</span>
            <div v-if="record.degraded" class="tx-muted sub">有持仓取不到价</div>
          </template>
        </a-table-column>
        <a-table-column title="状态">
          <template #cell="{ record }">
            <StatusMark :tone="totalRiskState(record).tone">{{ totalRiskState(record).text }}</StatusMark>
            <div v-for="text in totalRiskNotes(record)" :key="text" class="tx-muted sub">{{ text }}</div>
          </template>
        </a-table-column>
        <a-table-column title="数据时间" :width="150">
          <template #cell="{ record }">
            <span class="tx-muted tx-nowrap"
              ><TimeText :value="record.latest_time" :zone="displayZone" precision="minute"
            /></span>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="130" align="right">
          <template #cell="{ record }">
            <a-button size="mini" type="text" @click="openSettings(record)">设置</a-button>
            <a-tooltip v-if="restrictingOf(record).length" :content="releaseBlocked(record)" :disabled="!releaseBlocked(record)">
              <a-button size="mini" type="text" :disabled="Boolean(releaseBlocked(record))" @click="openRelease(record)">
                解除限制
              </a-button>
            </a-tooltip>
          </template>
        </a-table-column>
      </template>
      <template #empty>没有数据</template>
    </a-table>

    <div class="list-toolbar events-head">
      <span class="list-count">触发记录 {{ total }} 条</span>
      <span class="spacer" />
      <a-switch v-model="activeOnly" size="small" aria-label="只看未解除的全部组合记录" />
      <span class="tx-muted">只看未解除</span>
    </div>
    <a-alert v-if="eventsError" type="error" class="alert">{{ eventsError }}</a-alert>
    <RiskEventsTable
      :events="rows"
      :loading="eventsLoading"
      :scopes="scopes"
      :notes="notes"
      :event-assets="eventAssets"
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

    <TotalSettingsDialog
      v-model:visible="settingsVisible"
      :environment="settingsEnvironment"
      :settlement-asset="settingsAsset"
      :restricted="settingsRestricted"
      @saved="reload"
    />

    <ConfirmDialog
      v-model:visible="releaseVisible"
      :title="`解除全部组合限制（${labelOf(releasing?.environment)} · ${releasing?.settlement_asset || ''}）`"
      :env="releaseEnv"
      :combo-name="`全部组合（${releasing?.settlement_asset || ''}）`"
      name-label="范围"
      confirm-text="解除限制"
      reason-placeholder="解除原因（记进触发记录）"
      :submit="submitRelease"
    >
      <ul class="release-list">
        <li v-for="event in releasingEvents" :key="event.event_id">
          {{ riskEventSummary(event, releasing?.settlement_asset || "") }}
        </li>
      </ul>
      <p class="dialog-text">
        解除后该分桶（{{ labelOf(releasing?.environment) }} ·
        {{
          releasing?.settlement_asset || ""
        }}）的当日亏损从现在起重新计算。策略组合不会自动恢复，要在各组合详情里分别恢复自动执行。
      </p>
    </ConfirmDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import InfoTip from "@/components/info-tip/index.vue";
import TimeText from "@/components/time-text/index.vue";
import ConfirmDialog from "@/components/trade-confirm/confirm-dialog.vue";
import { usePolling } from "@/hooks/usePolling";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { createLatestRequestGuard } from "@/utils/latest-request";
import {
  AccountEnvironment,
  listTotalRiskEvents,
  listTotalRiskStatus,
  releaseTotalRiskEvents,
  type RiskEvent,
  type RiskRuleStatus,
  type TotalRiskEvent,
  type TotalRiskStatus
} from "@/api/trade";
import { environmentLabel, logicalEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { fmtMoney } from "../accounts/shared/format";
import StatusMark from "../accounts/shared/status-mark.vue";
import RiskEventsTable from "./risk-events-table.vue";
import TotalSettingsDialog from "./total-settings-dialog.vue";
import {
  fmtRiskLimit,
  fmtRiskValue,
  isRestricting,
  riskEventSummary,
  riskRuleLabels,
  totalRiskNotes,
  totalRiskState,
  totalRuleNames
} from "./risk-model";

const PAGE_SIZE = 20;
const displayZone = useDisplayZone();

function labelOf(environment: AccountEnvironment | undefined) {
  return environment ? environmentLabel(logicalEnvironment({ environment })) : "";
}

type TotalRiskRow = TotalRiskStatus & { row_key: string };

// ---- 各（环境，结算币）分桶的合计数值 ----
const statuses = ref<TotalRiskStatus[]>([]);
const tableRows = computed<TotalRiskRow[]>(() =>
  statuses.value.map(item => ({
    ...item,
    row_key: `${item.environment}:${item.settlement_asset}`
  }))
);
const statusLoading = ref(false);
const statusError = ref("");
const statusRequests = createLatestRequestGuard();
async function loadStatuses() {
  const request = statusRequests.begin();
  statusLoading.value = true;
  try {
    const rsp = await listTotalRiskStatus();
    if (!request.isLatest()) return;
    statuses.value = rsp.statuses || [];
    statusError.value = "";
  } catch (cause) {
    if (request.isLatest()) statusError.value = cause instanceof Error ? cause.message : "全部组合风控状况读取失败";
  } finally {
    if (request.isLatest()) statusLoading.value = false;
  }
}

function ruleOf(status: TotalRiskStatus, rule: string): RiskRuleStatus | undefined {
  return status.rules?.find(item => item.setting.rule === rule);
}
function limitText(status: TotalRiskStatus, rule: string): string {
  const setting = ruleOf(status, rule)?.setting;
  return setting?.enabled ? `上限 ${fmtRiskLimit(rule, setting.limit, status.settlement_asset || "")}` : "未开启";
}
function restrictingOf(status: TotalRiskStatus): RiskEvent[] {
  return (status.active_events || []).map(item => item.event).filter(isRestricting);
}
function releaseBlocked(status: TotalRiskStatus): string {
  return restrictingOf(status).some(event => event.flatten_status === "RUNNING") ? "清仓还在进行中，结束后才能解除" : "";
}

// ---- 设置 ----
const settingsVisible = ref(false);
const settingsEnvironment = ref<AccountEnvironment>(AccountEnvironment.PAPER);
const settingsAsset = ref("");
const settingsRestricted = computed(() =>
  statuses.value.some(
    status =>
      status.environment === settingsEnvironment.value && status.settlement_asset === settingsAsset.value && status.restricted
  )
);
function openSettings(status: TotalRiskStatus) {
  settingsEnvironment.value = status.environment;
  settingsAsset.value = status.settlement_asset;
  settingsVisible.value = true;
}

// ---- 解除限制 ----
const releaseVisible = ref(false);
const releasing = ref<TotalRiskStatus>();
const releaseEnv = computed<Environment>(() => (releasing.value ? logicalEnvironment(releasing.value) : "paper"));
const releasingEvents = computed(() => (releasing.value ? restrictingOf(releasing.value) : []));
function openRelease(status: TotalRiskStatus) {
  releasing.value = status;
  releaseVisible.value = true;
}
// 失败时抛出，原因显示在确认框里
async function submitRelease(note: string) {
  await releaseTotalRiskEvents({
    environment: releasing.value!.environment,
    settlement_asset: releasing.value!.settlement_asset,
    event_ids: releasingEvents.value.map(event => event.event_id),
    note
  });
  Message.success("已解除，记得分别恢复策略组合");
  void reload();
}

// ---- 触发记录 ----
const entries = ref<TotalRiskEvent[]>([]);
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
    const rsp = await listTotalRiskEvents({ active_only: activeOnly.value, page: { page: page.value, size: PAGE_SIZE } });
    if (!request.isLatest()) return;
    entries.value = rsp.events || [];
    total.value = Number(rsp.page_result?.total || 0);
    eventsError.value = "";
  } catch (cause) {
    if (request.isLatest()) eventsError.value = cause instanceof Error ? cause.message : "触发记录读取失败";
  } finally {
    if (request.isLatest()) eventsLoading.value = false;
  }
}
const rows = computed(() => entries.value.map(entry => entry.event));
const scopes = computed(() =>
  Object.fromEntries(
    entries.value.map(entry => [entry.event.event_id, `全部组合（${labelOf(entry.environment)} · ${entry.settlement_asset}）`])
  )
);
const eventAssets = computed(() =>
  Object.fromEntries(entries.value.map(entry => [entry.event.event_id, entry.settlement_asset]))
);
const notes = computed(() =>
  Object.fromEntries(
    entries.value
      .filter(entry => entry.flatten_incomplete?.length)
      .map(entry => [entry.event.event_id, `清仓未完成：${entry.flatten_incomplete!.join("、")}`])
  )
);
function changePage(value: number) {
  page.value = value;
  void loadEvents();
}
watch(activeOnly, () => changePage(1));

async function acknowledge(event: RiskEvent) {
  const entry = entries.value.find(item => item.event.event_id === event.event_id);
  if (!entry) return;
  acknowledging.value = event.event_id;
  try {
    await releaseTotalRiskEvents({
      environment: entry.environment,
      settlement_asset: entry.settlement_asset,
      event_ids: [event.event_id],
      note: "已知晓"
    });
    await reload();
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "操作失败");
  } finally {
    acknowledging.value = "";
  }
}

async function reload() {
  await Promise.all([loadStatuses(), loadEvents()]);
}
// 两张表同屏，一起刷新：停在这个页签时触发或跨日结束的记录，下面的表也要跟上
usePolling(reload, 30_000);
void reload();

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

.events-head {
  margin-top: var(--moox-space-5);
}

.pager {
  justify-content: flex-end;
  margin-top: var(--moox-space-3);
}

.release-list {
  margin: 0 0 var(--moox-space-3);
  padding-left: 18px;
}

.dialog-text {
  margin: 0 0 var(--moox-space-3);
}
</style>
