<template>
  <SectionBlock title="出入金记录" flush>
    <template #sub>已确认的记录会从单位净值里剔除，不算成盈亏</template>
    <template #extra>
      <a-space>
        <a-button size="small" :loading="loading" @click="load">刷新</a-button>
        <a-button type="primary" status="success" size="small" @click="openCreate">手工补录</a-button>
      </a-space>
    </template>

    <!-- 待核对的记录单独放在最上面，一条一行，直接选“是出入金”还是“是盈亏” -->
    <div v-if="pendingRows.length" class="pending">
      <div class="pending-title">待核对 {{ pendingRows.length }} 条</div>
      <div v-for="row in pendingRows" :key="row.cashflow_id" class="pending-row">
        <div class="pending-text">
          <span class="tx-num">{{ formatInstant(row.occurred_at, displayZone) }}</span>
          权益变化
          <strong class="tx-num" :class="pnlClass(row.value)">{{ fmtSigned(row.value) }} {{ logical.settlement_asset }}</strong>
          <span class="tx-muted">，{{ row.note || "交易所流水里没有对应的充值、提现或划转" }}</span>
        </div>
        <a-space :size="8">
          <a-button
            size="small"
            type="primary"
            :loading="updatingIds.has(row.cashflow_id)"
            @click="requestStatusChange(row, 'CONFIRMED')"
            >这是出入金</a-button
          >
          <a-button size="small" :disabled="updatingIds.has(row.cashflow_id)" @click="requestStatusChange(row, 'IGNORED')"
            >这是盈亏</a-button
          >
        </a-space>
      </div>
      <div class="tx-muted pending-hint">
        选“这是出入金”会把这笔金额从净值里剔除；选“这是盈亏”则计入收益。之后都可以在下表里改回来。
      </div>
    </div>

    <div class="toolbar">
      <a-radio-group v-model="statusFilter" type="button" size="small">
        <a-radio value="">全部 {{ cashflows.length }}</a-radio>
        <a-radio value="CONFIRMED">已确认 {{ countOf("CONFIRMED") }}</a-radio>
        <a-radio value="PENDING_REVIEW">待核对 {{ countOf("PENDING_REVIEW") }}</a-radio>
        <a-radio value="IGNORED">已忽略 {{ countOf("IGNORED") }}</a-radio>
      </a-radio-group>
    </div>

    <a-alert v-if="error" type="error" class="alert" :show-icon="false">{{ error }}</a-alert>

    <a-table
      :bordered="false"
      size="small"
      row-key="cashflow_id"
      :data="visibleRows"
      :loading="loading"
      :pagination="visibleRows.length > 20 ? { pageSize: 20, showTotal: true } : false"
      :scroll="{ x: 820 }"
    >
      <template #columns>
        <a-table-column :title="`时间（${zoneLabel}）`" :width="170">
          <template #cell="{ record }">
            <span class="tx-num tx-nowrap">{{ shortTime(record.occurred_at) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="来源">
          <template #cell="{ record }">
            {{ cashflowSourceLabels[record.cashflow_source] || record.cashflow_source }}
            <div
              v-if="detailText(record)"
              class="sub"
              :class="record.valuation_source === 'CURRENT_FALLBACK' ? 'tx-warn' : 'tx-muted'"
            >
              {{ detailText(record) }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="执行账户" :width="150">
          <template #cell="{ record }">
            <span v-if="record.trading_account_id">
              {{ accounts.get(record.trading_account_id)?.name || record.trading_account_id }}
            </span>
            <span v-else class="tx-muted">—</span>
          </template>
        </a-table-column>
        <a-table-column :title="`金额（${logical.settlement_asset}）`" :width="140" align="right">
          <template #cell="{ record }">
            <span class="tx-num" :class="record.status === 'IGNORED' ? 'tx-muted' : pnlClass(record.value)">{{
              fmtSigned(record.value)
            }}</span>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="90">
          <template #cell="{ record }">
            <StatusMark :tone="statusTone(record.status)">
              {{ cashflowStatusLabels[record.status] || record.status }}
            </StatusMark>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="170" align="right">
          <template #cell="{ record }">
            <a-space :size="0">
              <a-button
                v-if="record.status === 'PENDING_REVIEW'"
                size="mini"
                type="text"
                :loading="updatingIds.has(record.cashflow_id)"
                @click="requestStatusChange(record, 'CONFIRMED')"
              >
                确认
              </a-button>
              <a-button
                v-if="record.status === 'IGNORED'"
                size="mini"
                type="text"
                :loading="updatingIds.has(record.cashflow_id)"
                @click="requestStatusChange(record, 'CONFIRMED')"
              >
                恢复
              </a-button>
              <a-button
                v-if="record.status === 'PENDING_REVIEW' || record.status === 'CONFIRMED'"
                size="mini"
                type="text"
                :loading="updatingIds.has(record.cashflow_id)"
                @click="requestStatusChange(record, 'IGNORED')"
              >
                忽略
              </a-button>
              <a-button size="mini" type="text" :disabled="updatingIds.has(record.cashflow_id)" @click="openEditNote(record)">
                备注
              </a-button>
            </a-space>
          </template>
        </a-table-column>
      </template>
      <template #empty>没有出入金记录</template>
    </a-table>

    <!-- 手工补录弹窗 -->
    <a-modal v-model:visible="createVisible" title="手工补录出入金" :ok-loading="creating" @before-ok="submitCreate">
      <a-form :model="draft" layout="vertical">
        <a-form-item label="方向" required>
          <a-radio-group v-model="draft.direction" type="button">
            <a-radio value="in">资金转入（+）</a-radio>
            <a-radio value="out">资金转出（-）</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item :label="`折算金额（${logical.settlement_asset}）`" required extra="填写正数，系统按所选方向自动带符号">
          <a-input v-model="draft.valueInput" placeholder="例如：1000" />
        </a-form-item>
        <a-form-item label="资产" :extra="`留空默认取结算币 ${logical.settlement_asset}`">
          <a-input v-model="draft.asset" :max-length="32" :placeholder="logical.settlement_asset" />
        </a-form-item>
        <a-form-item
          v-if="isNonSettlementDraft"
          :label="`原始数量（${draft.asset.trim().toUpperCase()}）`"
          required
          extra="非结算币补录时必须填写原始数量（正数）"
        >
          <a-input v-model="draft.amountInput" placeholder="例如：0.05" />
        </a-form-item>
        <a-form-item label="关联执行账户（选填）">
          <a-select v-model="draft.tradingAccountId" allow-clear placeholder="不选则记为组合级现金流">
            <a-option v-for="member in memberOptions" :key="member.id" :value="member.id">{{ member.label }}</a-option>
          </a-select>
        </a-form-item>
        <a-form-item
          label="发生时间"
          required
          extra="按实际到账或转出的时间填写，填错会被风控算成亏损；补录 7 天以前的记录时，那段权益点已经变稀，净值是近似值"
        >
          <ZonedDatePicker v-model="draft.occurredAt" :zone="displayZone" show-time placeholder="实际到账或转出时间" />
        </a-form-item>
        <a-form-item label="备注">
          <a-input v-model="draft.note" :max-length="200" placeholder="例如：手工补充一笔转入记录" />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- 改备注弹窗 -->
    <a-modal v-model:visible="noteVisible" title="修改备注" :ok-loading="savingNote" @before-ok="submitNote">
      <a-form :model="{}" layout="vertical">
        <a-form-item label="备注">
          <a-input v-model="editingNote" :max-length="200" placeholder="填写备注说明" />
        </a-form-item>
      </a-form>
    </a-modal>
  </SectionBlock>
</template>

<script setup lang="ts">
import { computed, inject, onBeforeUnmount, reactive, ref, watch } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import {
  cashflowSourceLabels,
  cashflowStatusLabels,
  createManualCashflow,
  listCashflows,
  updateCashflow,
  valuationSourceLabels,
  type Cashflow,
  type CashflowStatus
} from "@/api/trade";
import ZonedDatePicker from "@/components/zoned-date-picker/zoned-date-picker.vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { createSubmitScope } from "@/utils/submit-scope";
import { formatInstant, msToWallClock, zoneSuffix } from "@/utils/time-zone";
import { fmtQtyShort, fmtSigned, pnlClass } from "../shared/format";
import SectionBlock from "../shared/section-block.vue";
import StatusMark from "../shared/status-mark.vue";
import { buildManualCashflowReq, type ManualCashflowDraft } from "./cashflows-model";
import { detailContextKey } from "./context";

const displayZone = useDisplayZone();
const { logical, accounts, dataVersion, reload, bumpDataVersion } = inject(detailContextKey)!;

const statusFilter = ref<"" | CashflowStatus>("");
const cashflows = ref<Cashflow[]>([]);
const loading = ref(false);
const error = ref("");
const updatingIds = ref<Set<string>>(new Set());
let reqSeq = 0;
let tabSession = 0;
const createScope = createSubmitScope();
const noteScope = createSubmitScope();
let activeConfirmModal: { close: () => void } | null = null;
function closeConfirmModal() {
  activeConfirmModal?.close();
  activeConfirmModal = null;
}

function setRowUpdating(id: string, busy: boolean) {
  const next = new Set(updatingIds.value);
  if (busy) next.add(id);
  else next.delete(id);
  updatingIds.value = next;
}

const memberOptions = computed(() =>
  (logical.value.members || [])
    .filter(member => accounts.value.has(member.trading_account_id))
    .map(member => ({ id: member.trading_account_id, label: accounts.value.get(member.trading_account_id)!.name }))
);

const pendingRows = computed(() => cashflows.value.filter(row => row.status === "PENDING_REVIEW"));
const visibleRows = computed(() =>
  statusFilter.value ? cashflows.value.filter(row => row.status === statusFilter.value) : cashflows.value
);
function countOf(status: CashflowStatus) {
  return cashflows.value.filter(row => row.status === status).length;
}
// 时间列只写日期和时刻，时区写在列头
const zoneLabel = computed(() => zoneSuffix(Date.now(), displayZone.value));
function shortTime(value: string) {
  const ms = Number(value);
  return Number.isFinite(ms) && ms > 0 ? msToWallClock(ms, displayZone.value) : "—";
}
/** 来源下面的一行小字：非结算币写原始数量和折算方式，再加备注。 */
function detailText(row: Cashflow) {
  const parts: string[] = [];
  if (row.asset && row.asset.toUpperCase() !== logical.value.settlement_asset.toUpperCase()) {
    parts.push(`${fmtQtyShort(row.amount)} ${row.asset}`);
  }
  if (row.valuation_source && row.valuation_source !== "SETTLEMENT_PARITY" && row.valuation_source !== "SNAPSHOT") {
    parts.push(valuationSourceLabels[row.valuation_source] || row.valuation_source);
  }
  if (row.note) parts.push(`备注：${row.note}`);
  return parts.join(" · ");
}

function statusTone(status: string): "ok" | "warn" | "" {
  if (status === "CONFIRMED") return "ok";
  if (status === "PENDING_REVIEW") return "warn";
  return "";
}

async function load() {
  const seq = ++reqSeq;
  loading.value = true;
  error.value = "";
  try {
    // 一次取全部状态，状态筛选在页面上做：待核对的记录始终显示在最上面
    const rsp = await listCashflows({ logical_account_id: logical.value.logical_account_id, limit: 500 });
    if (seq !== reqSeq) return;
    cashflows.value = rsp.cashflows || [];
  } catch (cause) {
    if (seq === reqSeq) error.value = cause instanceof Error ? cause.message : "出入金记录读取失败";
  } finally {
    if (seq === reqSeq) loading.value = false;
  }
}

watch(
  () => logical.value.logical_account_id,
  () => {
    tabSession += 1;
    closeConfirmModal();
    createVisible.value = false;
    noteVisible.value = false;
    noteTarget.value = null;
    createScope.invalidate();
    noteScope.invalidate();
    creating.value = false;
    savingNote.value = false;
    updatingIds.value = new Set();
  }
);
watch([() => logical.value.logical_account_id, dataVersion], () => void load(), { immediate: true });

// ---- 手工补录 ----
const createVisible = ref(false);
const creating = ref(false);
const draft = reactive<ManualCashflowDraft>({
  direction: "in",
  valueInput: "",
  asset: "",
  amountInput: "",
  tradingAccountId: "",
  occurredAt: null,
  note: ""
});

const isNonSettlementDraft = computed(() => {
  const asset = draft.asset.trim().toUpperCase();
  return Boolean(asset) && asset !== logical.value.settlement_asset.toUpperCase();
});

// 资产改回结算币（或清空）时，立即清空非结算币原始数量输入框，避免残留。
watch(isNonSettlementDraft, nonSettlement => {
  if (!nonSettlement && draft.amountInput) draft.amountInput = "";
});

watch(createVisible, visible => {
  if (!visible) {
    createScope.invalidate();
    creating.value = false;
  }
});

function openCreate() {
  draft.direction = "in";
  draft.valueInput = "";
  draft.asset = "";
  draft.amountInput = "";
  draft.tradingAccountId = "";
  draft.occurredAt = null;
  draft.note = "";
  createVisible.value = true;
}

async function submitCreate(): Promise<boolean> {
  const { req, error: errText } = buildManualCashflowReq(logical.value.logical_account_id, logical.value.settlement_asset, draft);
  if (!req) {
    Message.warning(errText || "请检查输入");
    return false;
  }
  const submission = createScope.begin();
  creating.value = true;
  try {
    await createManualCashflow(req);
    if (!submission.isCurrent()) return false;
    Message.success("已补录出入金记录");
    // bumpDataVersion 会触发本页签的 dataVersion watcher 重拉列表并同步刷新概览净值曲线；无注入时回退直接 load。
    if (bumpDataVersion) bumpDataVersion();
    else await load();
    void reload().catch(() => undefined);
    return true;
  } catch (cause) {
    if (submission.isCurrent()) Message.error(cause instanceof Error ? cause.message : "补录失败");
    return false;
  } finally {
    if (submission.isCurrent()) creating.value = false;
  }
}

// ---- 状态流转 ----
function requestStatusChange(row: Cashflow, nextStatus: CashflowStatus) {
  if (updatingIds.value.has(row.cashflow_id)) return;
  const session = tabSession;
  // 已确认记录改为已忽略会改变净值，二次确认；之后可以在列表里恢复为已确认。
  if (row.status === "CONFIRMED" && nextStatus === "IGNORED") {
    closeConfirmModal();
    let handle: { close: () => void } | null = null;
    handle = Modal.warning({
      title: "忽略已确认的出入金记录",
      content: `忽略后该笔 ${fmtSigned(row.value)} ${logical.value.settlement_asset} 现金流将不再参与净值递推，之后可以在列表里恢复为已确认。是否继续？`,
      hideCancel: false,
      onClose: () => {
        if (activeConfirmModal === handle) activeConfirmModal = null;
      },
      onOk: () => {
        if (session !== tabSession) return;
        void changeStatus(row, nextStatus, session);
      }
    });
    activeConfirmModal = handle;
    return;
  }
  void changeStatus(row, nextStatus, session);
}

async function changeStatus(row: Cashflow, nextStatus: CashflowStatus, session = tabSession) {
  if (session !== tabSession || updatingIds.value.has(row.cashflow_id)) return;
  setRowUpdating(row.cashflow_id, true);
  try {
    await updateCashflow({ cashflow_id: row.cashflow_id, status: nextStatus });
    if (session !== tabSession) return;
    Message.success(nextStatus === "CONFIRMED" ? "已确认出入金记录，计入净值" : "已忽略该记录");
    if (bumpDataVersion) bumpDataVersion();
    else await load();
    void reload().catch(() => undefined);
  } catch (cause) {
    if (session === tabSession) Message.error(cause instanceof Error ? cause.message : "状态更新失败");
  } finally {
    if (session === tabSession) setRowUpdating(row.cashflow_id, false);
  }
}

// ---- 修改备注 ----
const noteVisible = ref(false);
const savingNote = ref(false);
const noteTarget = ref<Cashflow | null>(null);
const editingNote = ref("");

watch(noteVisible, visible => {
  if (!visible) {
    noteScope.invalidate();
    savingNote.value = false;
  }
});

function openEditNote(row: Cashflow) {
  noteTarget.value = row;
  editingNote.value = row.note || "";
  noteVisible.value = true;
}

async function submitNote(): Promise<boolean> {
  const target = noteTarget.value;
  if (!target) return false;
  const submission = noteScope.begin();
  savingNote.value = true;
  try {
    await updateCashflow({ cashflow_id: target.cashflow_id, note: editingNote.value.trim() });
    if (!submission.isCurrent()) return false;
    Message.success("备注已更新");
    if (bumpDataVersion) bumpDataVersion();
    else await load();
    return true;
  } catch (cause) {
    if (submission.isCurrent()) Message.error(cause instanceof Error ? cause.message : "更新备注失败");
    return false;
  } finally {
    if (submission.isCurrent()) savingNote.value = false;
  }
}

onBeforeUnmount(() => {
  reqSeq += 1;
  tabSession += 1;
  closeConfirmModal();
  createScope.invalidate();
  noteScope.invalidate();
});
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-3);
  padding: 12px 16px;
}

.pending {
  display: grid;
  gap: 8px;
  margin: 12px 16px 0;
  padding: 10px 14px;
  border-radius: 4px;
  background: rgb(var(--orange-1));
}

.pending-title {
  font-weight: 600;
}

.pending-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  font-size: 13px;
}

.pending-text {
  min-width: 0;
  flex: 1 1 360px;
}

.pending-hint {
  font-size: 12px;
}

.sub {
  font-size: 12px;
}

.tx-warn {
  color: rgb(var(--orange-6));
}

.alert {
  width: auto;
  margin: 0 16px 12px;
}
</style>
