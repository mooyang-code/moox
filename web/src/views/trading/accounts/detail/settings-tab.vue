<template>
  <div class="settings">
    <!-- 左边是常改的下单和资金设置，右边是不常动的成员、标签、日报和组合信息 -->
    <div class="main">
      <SectionBlock id="settings-order" title="下单设置">
        <OrderSettingsForm
          ref="orderForm"
          embedded
          :settings="settingsOf.order_settings"
          :error="settingsOf.order_settings_error"
          :settlement-asset="logical.settlement_asset"
          :stock-only="isStockLogical(logical)"
          :saving="savingOrder"
          @save="saveOrderSettings"
          @refresh="reload"
          @dirty="(value: boolean) => (orderDirty = value)"
        />
      </SectionBlock>

      <SectionBlock id="settings-fund" title="资金设置">
        <FundSettingsForm
          ref="fundForm"
          embedded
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
          @dirty="(value: boolean) => (fundDirty = value)"
        />
      </SectionBlock>
    </div>

    <div class="side">
      <SectionBlock id="settings-members" title="成员" flush>
        <template #sub>{{ rows.length }} 个执行账户</template>
        <template #extra>
          <a-tooltip content="先暂停自动执行" :disabled="membersEditable">
            <a-link :disabled="!membersEditable" @click="memberDialog?.openAdd()">添加</a-link>
          </a-tooltip>
        </template>
        <div v-for="record in rows" :key="record.trading_account_id" class="member">
          <div class="member-main">
            <a-link class="member-name" @click="openAccount(record.account)">{{ record.account.name }}</a-link>
            <div class="tx-muted">
              {{ exchangeLabel(record.account.exchange) }} · {{ marketsText(record.account.markets) }} · 优先级
              {{ record.priority }} · {{ record.enabled ? "启用" : "停用" }}
            </div>
          </div>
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
              <a-button size="mini" type="text" status="danger" :disabled="!membersEditable" @click="openRemove(record.account)"
                >移出</a-button
              >
            </a-tooltip>
          </a-space>
        </div>
        <p v-if="!rows.length" class="tx-muted side-note">组合里还没有执行账户</p>
        <p v-if="logical.control_mode === ControlMode.STRATEGY && !membersEditable" class="tx-muted side-note">
          增删成员、改优先级和启用状态前，要先暂停自动执行。账户本身的名称、密钥、杠杆在「执行账户」页签里改。
        </p>
      </SectionBlock>

      <SectionBlock id="settings-tags" title="所属标签">
        <template #extra>
          <a-link @click="openTagCompare">管理标签</a-link>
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
            placeholder="选择标签（只列出同环境、同结算币的标签）"
            class="tags-select"
          >
            <a-option v-for="tag in availableTags" :key="tag.tag_id" :value="tag.tag_id" :label="tag.name">
              {{ tag.name }}<span class="tx-muted">（{{ tag.logical_account_ids?.length || 0 }} 个组合）</span>
            </a-option>
          </a-select>
          <a-button
            size="small"
            :loading="savingTags"
            :disabled="Boolean(tagsError) || loadingTags || !tagsDirty"
            @click="saveTags"
          >
            保存
          </a-button>
        </div>
        <p v-if="!loadingTags && !tagsError && !availableTags.length" class="tx-muted settings-note">
          还没有可以加入的标签，可以在「管理标签」里新建。
        </p>
      </SectionBlock>

      <SectionBlock id="settings-digest" title="资产日报">
        <template #sub>每天推送本组合的净值、收益与回撤摘要</template>
        <DigestSchedulePanel scope-type="LOGICAL_ACCOUNT" :scope-id="logical.logical_account_id" scope-label="本组合" />
      </SectionBlock>

      <SectionBlock id="settings-combo" title="组合">
        <div class="combo-name">
          <a-input v-model="comboName" :max-length="64" size="small" aria-label="组合名称" />
          <a-button size="small" :loading="renaming" :disabled="!nameDirty" @click="renameCombo">改名</a-button>
        </div>
        <dl class="combo-kv">
          <dt>运行方式</dt>
          <dd>
            {{ logical.control_mode === ControlMode.STRATEGY ? "策略驱动" : "自主下单"
            }}<span class="tx-muted">，创建后不能改</span>
          </dd>
          <dt>关联策略</dt>
          <dd>
            {{ strategy ? `${strategy.name}（实例 ${strategy.instanceId}）` : "无"
            }}<span class="tx-muted">，在策略管理里换绑</span>
          </dd>
          <dt>结算资产</dt>
          <dd>{{ logical.settlement_asset }}</dd>
        </dl>
      </SectionBlock>
    </div>

    <!-- 整页一个保存条：下单设置和资金设置各自提交、各自报告结果 -->
    <div v-if="orderDirty || fundDirty" class="save-bar">
      <span>有改动没保存：{{ [orderDirty ? "下单设置" : "", fundDirty ? "资金设置" : ""].filter(Boolean).join("、") }}</span>
      <a-space>
        <a-button size="small" @click="restoreAll">还原</a-button>
        <a-button type="primary" size="small" :loading="savingOrder || savingFund" @click="saveAll">保存</a-button>
      </a-space>
    </div>

    <MemberDialog ref="memberDialog" :logical="logical" :candidates="candidates" :env="env" @saved="onMemberSaved" />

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
import { computed, inject, onBeforeUnmount, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { Message } from "@arco-design/web-vue";
import { createSubmitScope } from "@/utils/submit-scope";
import {
  ControlMode,
  ExecutionMode,
  exchangeLabel,
  listLogicalAccounts,
  listPortfolioTags,
  removeLogicalAccountMember,
  setPortfolioTagMembers,
  updateLogicalAccount
} from "@/api/trade";
import type { LogicalAccount, PortfolioTag, TradingAccount } from "@/api/trade";
import { compatibleTagsForLogical } from "./cashflows-model";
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
import DigestSchedulePanel from "../shared/digest-schedule-panel.vue";
import SectionBlock from "../shared/section-block.vue";
import { detailContextKey } from "./context";
import MemberDialog from "./member-dialog.vue";

const router = useRouter();
const { logical, accounts, allAccounts, env, strategy, snapshot, membersEditable, reload, bumpDataVersion } =
  inject(detailContextKey)!;

const memberDialog = ref<InstanceType<typeof MemberDialog>>();
const orderForm = ref<InstanceType<typeof OrderSettingsForm>>();
const fundForm = ref<InstanceType<typeof FundSettingsForm>>();
const orderDirty = ref(false);
const fundDirty = ref(false);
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
/** 保存条：有改动的段各自校验、各自提交；资金设置关闭保证金率监控时仍会单独弹确认。 */
function saveAll() {
  const failed: { label: string; id: string }[] = [];
  if (orderDirty.value && orderForm.value?.submit() === false) failed.push({ label: "下单设置", id: "settings-order" });
  if (fundDirty.value && fundForm.value?.submit() === false) failed.push({ label: "资金设置", id: "settings-fund" });
  if (!failed.length) return;
  // 校验没通过的段没有提交：提示并滚到那一段，原因写在那一段底部
  Message.warning(`${failed.map(item => item.label).join("、")}有错误，没有提交`);
  document.getElementById(failed[0].id)?.scrollIntoView({ behavior: "smooth", block: "start" });
}
function restoreAll() {
  orderForm.value?.reset();
  fundForm.value?.reset();
  void reload();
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
  void router.push({ path: environmentMenus[env.value].path, query: { manage: "tags" } });
}

watch(
  () => logical.value.logical_account_id,
  () => {
    tagsSubmitScope.invalidate();
    savingTags.value = false;
    void loadTags();
  },
  { immediate: true }
);

onBeforeUnmount(() => {
  tagsSeq += 1;
  tagsSubmitScope.invalidate();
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
  grid-template-columns: minmax(0, 1fr) minmax(300px, 360px);
  gap: var(--moox-space-3);
  align-items: start;
}

.main,
.side {
  display: grid;
  gap: var(--moox-space-3);
  min-width: 0;
}

@media (max-width: 1000px) {
  .settings {
    grid-template-columns: minmax(0, 1fr);
  }
}

.member {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 10px 16px;
  border-bottom: 1px solid var(--color-border-1);
  font-size: 12px;
}

.member-main {
  min-width: 0;
}

.member-name {
  padding: 0;
  font-size: 13px;
  font-weight: 600;
}

.side-note {
  margin: 10px 16px;
  font-size: 12px;
}

.combo-name {
  display: flex;
  gap: 8px;
}

.combo-kv {
  display: grid;
  grid-template-columns: auto 1fr;
  gap: 6px 12px;
  margin: 12px 0 0;
  font-size: 13px;
}

.combo-kv dt {
  color: var(--color-text-3);
}

.combo-kv dd {
  margin: 0;
}

.save-bar {
  position: sticky;
  bottom: 0;
  z-index: 5;
  display: flex;
  flex-wrap: wrap;
  grid-column: 1 / -1;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  padding: 10px 16px;
  border: 1px solid rgb(var(--orange-3));
  border-radius: 4px;
  background: rgb(var(--orange-1));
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
  flex: 1 1 200px;
  min-width: 200px;
}

.settings-note {
  margin: 8px 0 0;
  font-size: 12px;
}

.settings-alert {
  margin-bottom: 10px;
}
</style>
