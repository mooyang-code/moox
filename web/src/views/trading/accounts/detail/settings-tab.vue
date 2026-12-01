<template>
  <div class="settings">
    <!-- 这一页很长：左侧列出各段，点一下滚到对应位置 -->
    <nav class="settings-nav" aria-label="设置分段">
      <a-link v-for="item in sections" :key="item.id" @click="scrollTo(item.id)">{{ item.label }}</a-link>
    </nav>
    <div class="settings-body">
      <SectionBlock id="settings-members" title="成员" flush>
        <template #sub>
          账户本身的名称、密钥、杠杆在「执行账户」页签里改<template
            v-if="logical.control_mode === ControlMode.STRATEGY && !membersEditable"
            >；增删成员、改优先级和启用状态前，要先暂停自动执行</template
          >
        </template>
        <template #extra>
          <a-tooltip content="先暂停自动执行" :disabled="membersEditable">
            <a-button type="primary" status="success" size="small" :disabled="!membersEditable" @click="memberDialog?.openAdd()"
              >添加执行账户</a-button
            >
          </a-tooltip>
        </template>
        <a-table
          :bordered="{ cell: true }"
          row-key="trading_account_id"
          size="small"
          :data="rows"
          :pagination="false"
          :scroll="{ x: MEMBERS_WIDTH }"
        >
          <template #columns>
            <a-table-column title="执行账户" :width="220">
              <template #cell="{ record }">
                <a-link @click="openAccount(record.account)">{{ record.account.name }}</a-link>
                <div class="tx-muted tx-mono">{{ record.account.trading_account_id }}</div>
              </template>
            </a-table-column>
            <a-table-column title="交易所 · 市场" :width="190">
              <template #cell="{ record }"
                ><span class="tx-nowrap"
                  >{{ exchangeLabel(record.account.exchange) }} · {{ marketsText(record.account.markets) }}</span
                ></template
              >
            </a-table-column>
            <a-table-column title="优先级" :width="80" align="right">
              <template #cell="{ record }">{{ record.priority }}</template>
            </a-table-column>
            <a-table-column title="启用" :width="70">
              <template #cell="{ record }">{{ record.enabled ? "是" : "否" }}</template>
            </a-table-column>
            <a-table-column title="操作" :width="120" :fixed="isNarrow ? undefined : 'right'">
              <template #cell="{ record }">
                <a-space :size="0">
                  <a-tooltip content="先暂停自动执行" :disabled="membersEditable">
                    <a-button
                      size="mini"
                      type="text"
                      :disabled="!membersEditable"
                      @click="memberDialog?.openEdit(record, record.account.name)"
                      >编辑</a-button
                    >
                  </a-tooltip>
                  <a-tooltip content="先暂停自动执行" :disabled="membersEditable">
                    <a-button
                      size="mini"
                      type="text"
                      status="danger"
                      :disabled="!membersEditable"
                      @click="openRemove(record.account)"
                      >移出</a-button
                    >
                  </a-tooltip>
                </a-space>
              </template>
            </a-table-column>
          </template>
          <template #empty>组合里还没有执行账户</template>
        </a-table>
      </SectionBlock>

      <SectionBlock id="settings-order" title="下单设置">
        <OrderSettingsForm
          :settings="settingsOf.order_settings"
          :error="settingsOf.order_settings_error"
          :settlement-asset="logical.settlement_asset"
          :stock-only="isStockLogical(logical)"
          :saving="savingOrder"
          @save="saveOrderSettings"
          @refresh="reload"
        />
      </SectionBlock>

      <SectionBlock id="settings-fund" title="资金设置">
        <FundSettingsForm
          :settings="settingsOf.fund_settings"
          :error="settingsOf.fund_settings_error"
          :paper="logical.execution_mode === ExecutionMode.PAPER"
          :testnet="env === 'testnet'"
          :has-monitored-live="hasMonitoredLive"
          :non-binance="nonBinance"
          :standard-account="hasStandardAccount"
          :settlement-asset="logical.settlement_asset"
          :control-mode="logical.control_mode"
          :saving="savingFund"
          @save="saveFundSettings"
          @refresh="reload"
        />
      </SectionBlock>

      <SectionBlock id="settings-tags" title="所属标签">
        <template #sub>把当前组合归入一个或多个组合标签，便于在「标签对比」与「净敞口」里聚合分析</template>
        <template #extra>
          <a-link @click="openTagCompare">去管理全部标签</a-link>
        </template>
        <a-alert v-if="tagsError" type="warning" class="settings-alert" :show-icon="false">
          标签读取失败（{{ tagsError }}），为防覆盖现有绑定已禁止保存。
          <template #action>
            <a-button size="mini" @click="loadTags">重试</a-button>
          </template>
        </a-alert>
        <div class="tags-bind">
          <a-select
            v-model="selectedTagIds"
            multiple
            allow-clear
            :loading="loadingTags"
            :disabled="Boolean(tagsError) || savingTags"
            placeholder="选择要绑定的标签（仅列出同环境同结算币或空标签）"
            class="tags-select"
          >
            <a-option v-for="tag in availableTags" :key="tag.tag_id" :value="tag.tag_id" :label="tag.name">
              <span class="tag-option">
                <i class="tag-dot" :style="{ background: tag.color || '#165dff' }" />
                <span>{{ tag.name }}</span>
                <span class="tx-muted">（{{ tag.logical_account_ids?.length || 0 }} 个组合）</span>
              </span>
            </a-option>
          </a-select>
          <a-button
            type="primary"
            size="small"
            :loading="savingTags"
            :disabled="Boolean(tagsError) || loadingTags || !tagsDirty"
            @click="saveTags"
          >
            保存标签绑定
          </a-button>
        </div>
        <p v-if="!loadingTags && !tagsError && !availableTags.length" class="tx-muted settings-note">
          当前空间还没有可绑定的兼容标签，可前往「标签对比」页签新建。
        </p>
      </SectionBlock>

      <SectionBlock id="settings-digest" title="资产日报">
        <template #sub>每天按时区推送本组合的净值、收益率、回撤与集中度摘要至监控里用途为「仅日报 / 全部」的通知渠道</template>
        <a-alert v-if="digestError" type="warning" class="settings-alert" :show-icon="false">
          日报计划读取失败（{{ digestError }}），为防误覆盖已有计划与脱敏设置，当前禁止保存或删除。
          <template #action>
            <a-button size="mini" @click="loadDigest">重试</a-button>
          </template>
        </a-alert>
        <a-form :model="digestForm" layout="vertical" class="digest-form">
          <a-form-item label="启用计划">
            <a-switch v-model="digestForm.enabled" :disabled="Boolean(digestError) || loadingDigest || digestBusy" />
          </a-form-item>
          <a-form-item label="时区（IANA）" extra="例如 Asia/Shanghai、UTC、America/New_York">
            <a-select
              v-model="digestForm.timezone"
              allow-create
              allow-search
              :disabled="Boolean(digestError) || loadingDigest || digestBusy"
            >
              <a-option v-for="tz in DIGEST_TIMEZONES" :key="tz" :value="tz">{{ tz }}</a-option>
            </a-select>
          </a-form-item>
          <a-form-item label="每日发送时刻（HH:MM）" extra="24 小时制，例如 08:00">
            <a-input
              v-model="digestForm.send_time"
              placeholder="08:00"
              :max-length="5"
              :disabled="Boolean(digestError) || loadingDigest || digestBusy"
            />
          </a-form-item>
          <a-form-item label="金额脱敏" extra="开启后日报只推送收益率与回撤比例，隐藏权益与盈亏金额">
            <a-switch v-model="digestForm.redact_amount" :disabled="Boolean(digestError) || loadingDigest || digestBusy" />
          </a-form-item>
        </a-form>
        <div v-if="digestSchedule && !digestError" class="digest-status tx-muted">
          <span>最近成功日期：{{ digestSchedule.last_sent_date || "尚未发送" }}</span>
          <span v-if="digestSchedule.last_error" class="tx-neg"> · 最近失败：{{ digestSchedule.last_error }}</span>
        </div>
        <a-space wrap class="digest-actions">
          <a-button
            type="primary"
            size="small"
            :loading="savingDigest"
            :disabled="Boolean(digestError) || loadingDigest || digestBusy"
            @click="saveDigest"
          >
            {{ digestSchedule ? "保存计划" : "创建计划" }}
          </a-button>
          <a-tooltip content="计划配置有未保存的修改，请先保存后再试发" :disabled="!digestDirty">
            <a-button
              size="small"
              :disabled="Boolean(digestError) || loadingDigest || digestBusy || !digestSchedule || digestDirty"
              :loading="triggeringDigest"
              @click="runDigestNow"
            >
              立即试发
            </a-button>
          </a-tooltip>
          <a-button
            v-if="digestSchedule && !digestError"
            size="small"
            status="danger"
            :disabled="loadingDigest || digestBusy"
            :loading="deletingDigest"
            @click="confirmDeleteDigest"
          >
            删除计划
          </a-button>
        </a-space>
      </SectionBlock>

      <SectionBlock id="settings-combo" title="组合设置">
        <a-form :model="{}" layout="vertical" class="combo-form">
          <a-form-item label="名称"><a-input v-model="comboName" :max-length="64" /></a-form-item>
          <a-form-item label="运行方式" extra="创建后不能改">
            <a-input :model-value="logical.control_mode === ControlMode.STRATEGY ? '策略驱动' : '自主下单'" disabled />
          </a-form-item>
          <a-form-item label="关联策略" extra="在策略管理里绑定或换绑">
            <a-input :model-value="strategy ? `${strategy.name}（实例 ${strategy.instanceId}）` : '无'" disabled />
          </a-form-item>
          <a-form-item label="结算资产"><a-input :model-value="logical.settlement_asset" disabled /></a-form-item>
        </a-form>
        <a-button type="primary" size="small" :loading="renaming" :disabled="!nameDirty" @click="renameCombo">保存</a-button>
      </SectionBlock>
    </div>

    <MemberDialog ref="memberDialog" :logical="logical" :candidates="candidates" :env="env" @saved="onMemberSaved" />

    <a-modal v-model:visible="digestPreviewVisible" title="资产日报试发结果" width="min(680px, 100vw)" :footer="false">
      <div v-if="digestPreview" class="digest-preview">
        <div class="digest-preview__summary">
          投递结果：成功 {{ digestPreview.succeeded ?? 0 }} / {{ digestPreview.attempted ?? 0 }} 个渠道
        </div>
        <ul v-if="digestPreview.results?.length" class="digest-preview__targets">
          <li v-for="item in digestPreview.results" :key="item.target_id">
            <span>{{ digestChannelLabel(item.target_type) }}（{{ item.target_id }}）</span>
            <span :class="item.success ? 'tx-pos' : 'tx-neg'">
              {{ item.success ? "发送成功" : `失败：${item.error_message || "未知错误"}` }}
            </span>
          </li>
        </ul>
        <div class="digest-preview__title">{{ digestPreview.title }}</div>
        <pre class="digest-preview__body">{{ digestPreview.markdown_body }}</pre>
      </div>
    </a-modal>

    <ConfirmDialog
      v-model:visible="removeVisible"
      :title="`把「${removeTarget?.name ?? ''}」移出组合`"
      :env="env"
      :combo-name="logical.name"
      :need-reason="false"
      danger
      confirm-text="移出"
      :submit="submitRemove"
    >
      <p class="dialog-text">
        移出后这个执行账户不再算进组合，也不再被策略使用；交易所账户里其他资产不动。受管持仓和挂单要先平掉才能移出，能不能移出由后端判断，不能移出时这里会显示原因。
      </p>
      <a-descriptions :column="1" size="small">
        <a-descriptions-item label="账户里的持仓"
          >{{
            removeTarget ? positionCountOf(removeTarget.trading_account_id) : 0
          }}
          个（含不受组合管理的资产和零头，仅供参考）</a-descriptions-item
        >
      </a-descriptions>
    </ConfirmDialog>

    <ConfirmDialog
      v-model:visible="marginOffVisible"
      title="关闭保证金率监控"
      :env="env"
      :combo-name="logical.name"
      :need-reason="false"
      danger
      confirm-text="关闭并保存"
      :submit="submitMarginOff"
    >
      <p class="dialog-text">
        关闭后不再监控这个组合的保证金率，即使行情剧烈波动、保证金不足，也不会自动暂停组合或减仓，可能导致爆仓。资金设置里的其他修改会一起保存。
      </p>
    </ConfirmDialog>
  </div>
</template>

<script setup lang="ts">
import { useWindowSize } from "@vueuse/core";
import { computed, inject, onBeforeUnmount, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { Message, Modal } from "@arco-design/web-vue";
import { RequestError } from "@/api/http";
import { createSubmitScope } from "@/utils/submit-scope";
import {
  ControlMode,
  ExecutionMode,
  deleteDigestSchedule,
  exchangeLabel,
  listDigestSchedules,
  listLogicalAccounts,
  listPortfolioTags,
  removeLogicalAccountMember,
  setPortfolioTagMembers,
  triggerDigestNow,
  updateLogicalAccount,
  upsertDigestSchedule
} from "@/api/trade";
import type { DigestSchedule, LogicalAccount, PortfolioTag, TradingAccount, TriggerDigestNowRsp } from "@/api/trade";
import { compatibleTagsForLogical, isValidSendTime } from "./cashflows-model";
import {
  updateLogicalAccountFundSettings,
  updateLogicalAccountOrderSettings,
  type FundSettings,
  type LogicalAccountWithSettings,
  type OrderSettings
} from "@/api/trade/settings";
import FundSettingsForm from "../../settings/fund-settings-form.vue";
import { turnsOffMarginMonitor } from "../../settings/fund-settings-form";
import OrderSettingsForm from "../../settings/order-settings-form.vue";
import ConfirmDialog from "@/components/trade-confirm/confirm-dialog.vue";
import { accountEnvironment, environmentMenus } from "@/components/trade-confirm/environment";
import { isStockLogical, marketsText } from "../shared/markets";
import { eligibleAccounts } from "../shared/membership";
import SectionBlock from "../shared/section-block.vue";
import { detailContextKey } from "./context";
import MemberDialog from "./member-dialog.vue";

const router = useRouter();
const { logical, accounts, allAccounts, env, strategy, snapshot, membersEditable, reload, bumpDataVersion } =
  inject(detailContextKey)!;
// 窄屏时右侧操作列不固定，不然会盖住数据列
const { width: viewportWidth } = useWindowSize();
const isNarrow = computed(() => viewportWidth.value < 768);

// 各列宽度之和：窄屏时横向滚动，不折行
const MEMBERS_WIDTH = 220 + 190 + 80 + 70 + 120;
const memberDialog = ref<InstanceType<typeof MemberDialog>>();
const allLogicals = ref<LogicalAccount[]>([]);
const comboName = ref(logical.value.name);
const renaming = ref(false);
const removeVisible = ref(false);
const savingOrder = ref(false);
const savingFund = ref(false);
const marginOffVisible = ref(false);
const pendingFund = ref<FundSettings | null>(null);
const removeTarget = ref<TradingAccount | null>(null);

const rows = computed(() =>
  (logical.value.members || [])
    .map(member => ({ ...member, account: accounts.value.get(member.trading_account_id) }))
    .filter((item): item is typeof item & { account: TradingAccount } => Boolean(item.account))
);
// 组合详情里带着当前生效的下单设置和资金设置（读不出来时带 *_error，表单会禁止保存）
const settingsOf = computed(() => logical.value as LogicalAccountWithSettings);
// 后端按全部成员（含停用的）判断组合里有没有非币安账户；查不到账户信息的成员按非币安算，宁可少开放
const nonBinance = computed(() =>
  (logical.value.members || []).some(member => accounts.value.get(member.trading_account_id)?.exchange !== "binance")
);
// 资金设置里保证金率监控是否生效：有已启用的币安或 OKX 生产实盘成员，开通了永续，并且账户本身是启用状态
const hasMonitoredLive = computed(() =>
  (logical.value.members || []).some(member => {
    const account = accounts.value.get(member.trading_account_id);
    return (
      member.enabled &&
      (account?.exchange === "binance" || account?.exchange === "okx") &&
      accountEnvironment(account) === "prod" &&
      Boolean(account.markets?.includes("swap")) &&
      account.status === "ENABLED"
    );
  })
);
// 组合里有币安普通账户（account_mode 由交易所检测写入，没检测过的不算）：资金设置里说明 BNB 补买只到现货钱包
const hasStandardAccount = computed(() =>
  rows.value.some(item => item.account.exchange === "binance" && item.account.account_mode === "BINANCE_STANDARD")
);
const candidates = computed(() => eligibleAccounts(allAccounts.value, allLogicals.value, logical.value));
// 左侧分段导航：关闭模拟账户与停用实盘账户统一在「执行账户」页签（需先移出组合）
const sections = computed(() => [
  { id: "settings-members", label: "成员" },
  { id: "settings-order", label: "下单设置" },
  { id: "settings-fund", label: "资金设置" },
  { id: "settings-tags", label: "所属标签" },
  { id: "settings-digest", label: "资产日报" },
  { id: "settings-combo", label: "组合设置" }
]);
function scrollTo(id: string) {
  document.getElementById(id)?.scrollIntoView({ behavior: "smooth", block: "start" });
}
const nameDirty = computed(() => comboName.value.trim() !== "" && comboName.value.trim() !== logical.value.name);

// 候选账户要排除所有组合里的成员，所以读全部组合；成员变化后重读。
async function loadLogicals() {
  try {
    allLogicals.value = (await listLogicalAccounts({ page: 1, size: 500 })).logical_accounts || [];
  } catch {
    allLogicals.value = [];
  }
}
watch(() => (logical.value.members || []).map(item => item.trading_account_id).join(","), loadLogicals, { immediate: true });
watch(
  () => logical.value.name,
  name => {
    comboName.value = name;
  }
);

// 账户里的持仓数，只在移出确认框里作提示：永续仓位和有标的的非零现货余额。这里分不出受管、被排除的资产和零头，
// 能不能移出以后端（只看受管持仓和挂单）为准，所以不拿它禁用按钮。
function positionCountOf(accountId: string): number {
  return (
    snapshot.value.swapPositions.filter(item => item.trading_account_id === accountId).length +
    snapshot.value.spotHoldings.filter(
      item => item.trading_account_id === accountId && item.instrument_id && Number(item.signed_quantity) !== 0
    ).length
  );
}

/** 到执行账户页签并展开这个账户的设置。 */
function openAccount(account: TradingAccount) {
  void router.push({
    path: environmentMenus[env.value].path,
    query: { list: "execution", account: account.trading_account_id }
  });
}

function openRemove(account: TradingAccount) {
  removeTarget.value = account;
  removeVisible.value = true;
}

// 后端拒绝时抛出的错误由确认框显示（中文原因）；凭证失效等原因只按本地记录确认时，成功响应里带着提示。
async function submitRemove() {
  const account = removeTarget.value;
  if (!account) return false;
  const rsp = await removeLogicalAccountMember(logical.value.logical_account_id, account.trading_account_id);
  const warning = rsp.ret_info?.msg?.trim();
  // 只按本地记录确认、交易所侧没有核对：这条提示要用户看过、手动关掉，不能几秒后自己消失。
  if (warning)
    Message.warning({
      content: `已移出组合：${warning}。请到交易所确认这个账户没有残留的挂单和仓位。`,
      duration: 0,
      closable: true
    });
  else Message.success("已移出组合");
  bumpDataVersion?.();
  await reload();
  return true;
}

function onMemberSaved() {
  bumpDataVersion?.();
  void reload();
}

async function saveOrderSettings(settings: OrderSettings) {
  savingOrder.value = true;
  try {
    await updateLogicalAccountOrderSettings(logical.value.logical_account_id, settings);
    Message.success("下单设置已保存");
    await reload();
  } catch (error) {
    Message.error(error instanceof Error ? error.message : "保存失败");
  } finally {
    savingOrder.value = false;
  }
}

// 关闭保证金率监控会让组合失去自动减仓的保护，单独确认；其他设置照常直接保存。
function saveFundSettings(settings: FundSettings) {
  if (turnsOffMarginMonitor(settingsOf.value.fund_settings, settings, env.value === "paper")) {
    pendingFund.value = settings;
    marginOffVisible.value = true;
    return;
  }
  void persistFundSettings(settings);
}

async function submitMarginOff() {
  if (!pendingFund.value) return false;
  await updateLogicalAccountFundSettings(logical.value.logical_account_id, pendingFund.value);
  Message.success("资金设置已保存");
  bumpDataVersion?.();
  await reload();
  return true;
}

async function persistFundSettings(settings: FundSettings) {
  savingFund.value = true;
  try {
    await updateLogicalAccountFundSettings(logical.value.logical_account_id, settings);
    Message.success("资金设置已保存");
    bumpDataVersion?.();
    await reload();
  } catch (error) {
    Message.error(error instanceof Error ? error.message : "保存失败");
  } finally {
    savingFund.value = false;
  }
}

// ---- 所属标签绑定 ----
const allTags = ref<PortfolioTag[]>([]);
const selectedTagIds = ref<string[]>([]);
const initialTagIds = ref<string[]>([]);
const loadingTags = ref(false);
const tagsError = ref("");
const savingTags = ref(false);
const tagsSubmitScope = createSubmitScope();
let tagsSeq = 0;

const availableTags = computed(() => compatibleTagsForLogical(allTags.value, logical.value));
const tagsDirty = computed(() => {
  const a = [...selectedTagIds.value].sort().join(",");
  const b = [...initialTagIds.value].sort().join(",");
  return a !== b;
});

async function loadTags() {
  const seq = ++tagsSeq;
  const logicalId = logical.value.logical_account_id;
  loadingTags.value = true;
  tagsError.value = "";
  try {
    const rsp = await listPortfolioTags();
    if (seq !== tagsSeq) return;
    allTags.value = rsp.tags || [];
    const bound = allTags.value.filter(tag => (tag.logical_account_ids || []).includes(logicalId)).map(tag => tag.tag_id);
    initialTagIds.value = bound;
    selectedTagIds.value = [...bound];
  } catch (error) {
    if (seq === tagsSeq) {
      tagsError.value = error instanceof Error ? error.message : "请稍后重试";
    }
  } finally {
    if (seq === tagsSeq) loadingTags.value = false;
  }
}

async function saveTags() {
  if (tagsError.value || savingTags.value) return;
  const logicalId = logical.value.logical_account_id;
  const prevSet = new Set(initialTagIds.value);
  const nextSet = new Set(selectedTagIds.value);
  const changed = allTags.value.filter(tag => prevSet.has(tag.tag_id) !== nextSet.has(tag.tag_id));
  if (!changed.length) return;
  const submission = tagsSubmitScope.begin();
  savingTags.value = true;
  let anySucceeded = false;
  try {
    for (const tag of changed) {
      const members = new Set(tag.logical_account_ids || []);
      if (nextSet.has(tag.tag_id)) members.add(logicalId);
      else members.delete(logicalId);
      await setPortfolioTagMembers({ tag_id: tag.tag_id, logical_account_ids: Array.from(members) });
      anySucceeded = true;
      if (!submission.isCurrent()) return;
    }
    Message.success("标签绑定已保存");
    await loadTags();
    if (submission.isCurrent()) await reload();
  } catch (error) {
    if (submission.isCurrent()) {
      Message.error(error instanceof Error ? error.message : "保存标签绑定失败");
      // 部分保存成功后必须重拉最新状态，防止前端 initialTagIds 与后端脱节。
      if (anySucceeded) {
        await loadTags();
        await reload();
      }
    }
  } finally {
    if (submission.isCurrent()) savingTags.value = false;
  }
}

function openTagCompare() {
  void router.push({ path: environmentMenus[env.value].path, query: { list: "tags" } });
}

// ---- 资产日报计划 ----
const DIGEST_TIMEZONES = ["Asia/Shanghai", "UTC", "Asia/Hong_Kong", "America/New_York", "Asia/Tokyo"] as const;
const DIGEST_CHANNEL_LABELS: Record<string, string> = {
  wecom: "企业微信",
  feishu: "飞书",
  dingtalk: "钉钉",
  webhook: "通用 Webhook"
};
function digestChannelLabel(type: string): string {
  return DIGEST_CHANNEL_LABELS[type] || type;
}

const digestSchedule = ref<DigestSchedule | null>(null);
const loadingDigest = ref(false);
const digestError = ref("");
const savingDigest = ref(false);
const deletingDigest = ref(false);
const triggeringDigest = ref(false);
const digestBusy = computed(() => savingDigest.value || deletingDigest.value || triggeringDigest.value);
const digestPreviewVisible = ref(false);
const digestPreview = ref<TriggerDigestNowRsp | null>(null);
const digestSubmitScope = createSubmitScope();
let digestModalSession = 0;
let activeConfirmModal: { close: () => void } | null = null;
function closeConfirmModal() {
  activeConfirmModal?.close();
  activeConfirmModal = null;
}
const digestForm = reactive({
  enabled: true,
  timezone: "Asia/Shanghai",
  send_time: "08:00",
  redact_amount: false
});
let digestSeq = 0;

const digestDirty = computed(() => {
  const s = digestSchedule.value;
  if (!s) return false;
  return (
    Boolean(s.enabled) !== digestForm.enabled ||
    (s.timezone || "Asia/Shanghai") !== (digestForm.timezone || "").trim() ||
    (s.send_time || "08:00") !== (digestForm.send_time || "").trim() ||
    Boolean(s.redact_amount) !== digestForm.redact_amount
  );
});

async function loadDigest() {
  const seq = ++digestSeq;
  const logicalId = logical.value.logical_account_id;
  loadingDigest.value = true;
  digestError.value = "";
  try {
    const rsp = await listDigestSchedules();
    if (seq !== digestSeq) return;
    const matched = (rsp.schedules || []).find(item => item.scope_type === "LOGICAL_ACCOUNT" && item.scope_id === logicalId);
    digestSchedule.value = matched ?? null;
    if (matched) {
      digestForm.enabled = Boolean(matched.enabled);
      digestForm.timezone = matched.timezone || "Asia/Shanghai";
      digestForm.send_time = matched.send_time || "08:00";
      digestForm.redact_amount = Boolean(matched.redact_amount);
    } else {
      digestForm.enabled = true;
      digestForm.timezone = "Asia/Shanghai";
      digestForm.send_time = "08:00";
      digestForm.redact_amount = false;
    }
  } catch (error) {
    if (seq === digestSeq) {
      digestError.value = error instanceof Error ? error.message : "请稍后重试";
    }
  } finally {
    if (seq === digestSeq) loadingDigest.value = false;
  }
}

async function saveDigest() {
  if (digestError.value || loadingDigest.value || digestBusy.value) return;
  const sendTime = (digestForm.send_time || "").trim();
  const timezone = (digestForm.timezone || "").trim();
  if (!timezone) {
    Message.warning("请填写时区");
    return;
  }
  if (!isValidSendTime(sendTime)) {
    Message.warning("发送时刻需为 HH:MM 格式（00:00～23:59）");
    return;
  }
  const submission = digestSubmitScope.begin();
  savingDigest.value = true;
  try {
    const rsp = await upsertDigestSchedule({
      ...(digestSchedule.value?.schedule_id ? { schedule_id: digestSchedule.value.schedule_id } : {}),
      scope_type: "LOGICAL_ACCOUNT",
      scope_id: logical.value.logical_account_id,
      enabled: digestForm.enabled,
      timezone,
      send_time: sendTime,
      redact_amount: digestForm.redact_amount
    });
    if (!submission.isCurrent()) return;
    digestSchedule.value = rsp.schedule;
    digestForm.enabled = Boolean(rsp.schedule.enabled);
    digestForm.timezone = rsp.schedule.timezone || timezone;
    digestForm.send_time = rsp.schedule.send_time || sendTime;
    digestForm.redact_amount = Boolean(rsp.schedule.redact_amount);
    Message.success("资产日报计划已保存");
  } catch (error) {
    if (submission.isCurrent()) Message.error(error instanceof Error ? error.message : "保存日报计划失败");
  } finally {
    if (submission.isCurrent()) savingDigest.value = false;
  }
}

async function runDigestNow() {
  const scheduleId = digestSchedule.value?.schedule_id;
  if (!scheduleId || digestDirty.value || digestError.value || loadingDigest.value || digestBusy.value) return;
  const submission = digestSubmitScope.begin();
  triggeringDigest.value = true;
  try {
    const rsp = await triggerDigestNow(scheduleId);
    if (!submission.isCurrent()) return;
    digestPreview.value = rsp;
    digestPreviewVisible.value = true;
    await loadDigest();
  } catch (error) {
    if (!submission.isCurrent()) return;
    Message.error(error instanceof Error ? error.message : "试发资产日报失败");
    // 推送失败或无渠道时，后端响应体仍带有渲染好的正文与逐渠道失败原因，弹出预览方便排查。
    if (error instanceof RequestError && error.response) {
      const partial = error.response as Partial<TriggerDigestNowRsp>;
      if (partial.markdown_body || partial.results?.length) {
        digestPreview.value = {
          ret_info: partial.ret_info || { code: 1, msg: error.message },
          title: partial.title,
          markdown_body: partial.markdown_body,
          attempted: partial.attempted ?? 0,
          succeeded: partial.succeeded ?? 0,
          results: partial.results || []
        };
        digestPreviewVisible.value = true;
      }
    }
    await loadDigest();
  } finally {
    if (submission.isCurrent()) triggeringDigest.value = false;
  }
}

function confirmDeleteDigest() {
  const scheduleId = digestSchedule.value?.schedule_id;
  if (!scheduleId || digestError.value || loadingDigest.value || digestBusy.value) return;
  closeConfirmModal();
  const session = digestModalSession;
  let handle: { close: () => void } | null = null;
  handle = Modal.warning({
    title: "删除资产日报计划",
    content: "删除后不再定时发送本组合的资产日报。是否继续？",
    hideCancel: false,
    onClose: () => {
      if (activeConfirmModal === handle) activeConfirmModal = null;
    },
    onOk: () => {
      if (session !== digestModalSession) return;
      void handleDeleteDigest(scheduleId);
    }
  });
  activeConfirmModal = handle;
}

async function handleDeleteDigest(scheduleId: string) {
  if (digestBusy.value) return;
  const submission = digestSubmitScope.begin();
  deletingDigest.value = true;
  try {
    await deleteDigestSchedule(scheduleId);
    if (!submission.isCurrent()) return;
    Message.success("已删除资产日报计划");
    await loadDigest();
  } catch (error) {
    if (submission.isCurrent()) Message.error(error instanceof Error ? error.message : "删除日报计划失败");
  } finally {
    if (submission.isCurrent()) deletingDigest.value = false;
  }
}

watch(
  () => logical.value.logical_account_id,
  () => {
    digestModalSession += 1;
    closeConfirmModal();
    tagsSubmitScope.invalidate();
    digestSubmitScope.invalidate();
    savingTags.value = false;
    savingDigest.value = false;
    deletingDigest.value = false;
    triggeringDigest.value = false;
    digestSchedule.value = null;
    digestPreviewVisible.value = false;
    digestPreview.value = null;
    void loadTags();
    void loadDigest();
  },
  { immediate: true }
);

onBeforeUnmount(() => {
  tagsSeq += 1;
  digestSeq += 1;
  digestModalSession += 1;
  closeConfirmModal();
  tagsSubmitScope.invalidate();
  digestSubmitScope.invalidate();
});

async function renameCombo() {
  renaming.value = true;
  try {
    await updateLogicalAccount(logical.value.logical_account_id, comboName.value.trim());
    Message.success("组合名称已保存");
    await reload();
  } catch (error) {
    Message.error(error instanceof Error ? error.message : "保存失败");
  } finally {
    renaming.value = false;
  }
}
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.settings {
  display: grid;
  grid-template-columns: 120px minmax(0, 1fr);
  align-items: start;
  gap: var(--moox-space-4);
}

.settings-nav {
  position: sticky;
  top: var(--moox-space-3);
  display: grid;
  gap: var(--moox-space-2);
  justify-items: start;
}

.settings-body {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--moox-space-3);
}

/* 窄屏：导航横排放在最上面 */
@media (max-width: 900px) {
  .settings {
    grid-template-columns: minmax(0, 1fr);
  }

  .settings-nav {
    position: static;
    display: flex;
    flex-wrap: wrap;
  }
}

.combo-form {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
  column-gap: var(--moox-space-6);
}

.dialog-text {
  margin: 0 0 var(--moox-space-3);
  color: var(--color-text-2);
  font-size: 13px;
}

.tags-bind {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-3);
}

.tags-select {
  min-width: 260px;
  flex: 1 1 320px;
}

.tag-option {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.tag-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex: none;
}

.settings-note {
  margin: 8px 0 0;
  font-size: 12px;
}

.settings-alert {
  margin-bottom: 10px;
}

.digest-form {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  column-gap: var(--moox-space-5);
}

.digest-status {
  margin-bottom: 10px;
  font-size: 12px;
}

.digest-actions {
  margin-top: 4px;
}

.digest-preview {
  display: grid;
  gap: 10px;
  font-size: 13px;
}

.digest-preview__summary {
  font-weight: 600;
}

.digest-preview__targets {
  margin: 0;
  padding-left: 18px;
}

.digest-preview__targets li {
  display: flex;
  justify-content: space-between;
  gap: 12px;
}

.digest-preview__title {
  font-weight: 600;
}

.digest-preview__body {
  margin: 0;
  padding: 10px 12px;
  border-radius: 4px;
  background: var(--color-fill-1);
  font-size: 12px;
  white-space: pre-wrap;
  word-break: break-word;
}
</style>
