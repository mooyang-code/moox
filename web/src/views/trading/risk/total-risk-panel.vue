<template>
  <div class="total">
    <div class="list-toolbar">
      <span class="list-count">
        本空间同一环境下的组合合计<template v-if="currency">（{{ currency }}）</template>
        <InfoTip
          text="只看当日亏损，当日起点和单个组合一样。每个组合按自己的口径算起点和亏损再相加，金额按本空间的计价币；按别的币种结算的组合不计入。触发后限制本空间该环境全部组合开仓，策略组合要在解除记录后分别恢复。"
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
      row-key="environment"
      :data="statuses"
      :loading="statusLoading && !statuses.length"
      :pagination="false"
      :scroll="{ x: 1180 }"
    >
      <template #columns>
        <a-table-column title="环境" :width="120">
          <template #cell="{ record }">
            {{ labelOf(record.environment) }}
            <div class="tx-muted sub">计入 {{ record.account_count || 0 }} 个组合</div>
          </template>
        </a-table-column>
        <a-table-column v-for="rule in totalRuleNames" :key="rule" :title="riskRuleLabels[rule]" :width="180">
          <template #cell="{ record }">
            <span class="tx-num">{{ fmtRiskValue(rule, ruleOf(record, rule)?.current, record.currency || "") }}</span>
            <div class="tx-muted tx-num sub">{{ limitText(record, rule) }}</div>
          </template>
        </a-table-column>
        <a-table-column title="合计权益" :width="160">
          <template #cell="{ record }">
            <span class="tx-num">{{
              record.latest_equity ? `${fmtMoney(record.latest_equity)} ${record.currency || ""}` : "—"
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
        <a-table-column title="数据时间" :width="140">
          <template #cell="{ record }">
            <span class="tx-muted tx-nowrap"
              ><TimeText :value="record.latest_time" :zone="displayZone" precision="minute"
            /></span>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="140" align="right">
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
      :asset="currency"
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
      :currency="currency"
      @saved="reload"
    />

    <a-modal
      v-model:visible="releaseVisible"
      :title="`解除全部组合限制（${labelOf(releasing?.environment)}）`"
      ok-text="解除限制"
      :ok-loading="releaseSaving"
      :on-before-ok="confirmRelease"
    >
      <ul class="release-list">
        <li v-for="event in releasingEvents" :key="event.event_id">{{ riskEventSummary(event, currency) }}</li>
      </ul>
      <p class="dialog-text">解除后当日亏损从现在起重新计算。本环境的策略组合不会自动恢复，要在各组合详情里分别恢复自动执行。</p>
      <a-textarea
        v-model="releaseNote"
        :auto-size="{ minRows: 2 }"
        placeholder="解除原因（记进触发记录）"
        aria-label="解除原因"
      />
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import InfoTip from "@/components/info-tip/index.vue";
import TimeText from "@/components/time-text/index.vue";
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
import { environmentLabel, logicalEnvironment } from "@/components/trade-confirm/environment";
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

// ---- 三个环境的合计读数 ----
const statuses = ref<TotalRiskStatus[]>([]);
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
usePolling(loadStatuses, 30_000);

// 本页只看当前空间，三个环境的计价币相同。
const currency = computed(() => statuses.value[0]?.currency || "");

function ruleOf(status: TotalRiskStatus, rule: string): RiskRuleStatus | undefined {
  return status.rules?.find(item => item.setting.rule === rule);
}
function limitText(status: TotalRiskStatus, rule: string): string {
  const setting = ruleOf(status, rule)?.setting;
  return setting?.enabled ? `上限 ${fmtRiskLimit(rule, setting.limit, status.currency || "")}` : "未开启";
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
function openSettings(status: TotalRiskStatus) {
  settingsEnvironment.value = status.environment;
  settingsVisible.value = true;
}

// ---- 解除限制 ----
const releaseVisible = ref(false);
const releaseSaving = ref(false);
const releasing = ref<TotalRiskStatus>();
const releaseNote = ref("");
const releasingEvents = computed(() => (releasing.value ? restrictingOf(releasing.value) : []));
function openRelease(status: TotalRiskStatus) {
  releasing.value = status;
  releaseNote.value = "";
  releaseVisible.value = true;
}
async function confirmRelease(): Promise<boolean> {
  if (!releaseNote.value.trim()) {
    Message.warning("请填写解除原因");
    return false;
  }
  releaseSaving.value = true;
  try {
    await releaseTotalRiskEvents({
      environment: releasing.value!.environment,
      event_ids: releasingEvents.value.map(event => event.event_id),
      note: releaseNote.value.trim()
    });
    Message.success("已解除，记得分别恢复策略组合");
    void reload();
    return true;
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "解除失败");
    return false;
  } finally {
    releaseSaving.value = false;
  }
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
  Object.fromEntries(entries.value.map(entry => [entry.event.event_id, `全部组合（${labelOf(entry.environment)}）`]))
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
void loadEvents();

async function acknowledge(event: RiskEvent) {
  const entry = entries.value.find(item => item.event.event_id === event.event_id);
  if (!entry) return;
  acknowledging.value = event.event_id;
  try {
    await releaseTotalRiskEvents({ environment: entry.environment, event_ids: [event.event_id], note: "已知晓" });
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
void loadStatuses();

onBeforeUnmount(() => {
  statusRequests.invalidate();
  eventRequests.invalidate();
});
</script>

<style src="../accounts/shared/accounts.css"></style>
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
