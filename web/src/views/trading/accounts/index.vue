<template>
  <div class="moox-page tx-accounts">
    <div class="moox-inner">
      <!-- 页签样式与因子“计算任务”页一致：页签即页面标题，数量和说明放在下面一行 -->
      <PageTitleTabs :model-value="list" :items="LIST_TABS" aria-label="交易账户" @change="changeList" />

      <HistorySeedNotice v-if="env === 'paper'" />

      <dl v-if="list === 'combo' && envGroups.length" class="facts">
        <template v-for="group in envGroups" :key="group.settlementAsset">
          <div>
            <dt>
              合计权益（{{ group.count }} 个组合<template v-if="group.missing">，{{ group.missing }} 个还没有权益</template>）
            </dt>
            <dd class="tx-num">
              {{ fmtMoney(group.equity) }}<small>{{ group.settlementAsset }}</small>
            </dd>
          </div>
          <div v-for="item in envPeriods(group.settlementAsset)" :key="item.period">
            <dt>{{ item.label }}</dt>
            <dd class="tx-num" :class="pnlClass(item.rate)">
              {{ fmtPercentText(item.rate) }}<small v-if="item.pnl" :class="pnlClass(item.pnl)">{{ fmtSigned(item.pnl) }}</small>
            </dd>
          </div>
        </template>
        <div v-if="pendingTotal > 0">
          <dt>待核对出入金</dt>
          <dd class="tx-num tx-warn">{{ pendingTotal }}<small>条</small></dd>
        </div>
      </dl>

      <div v-if="list === 'combo' || list === 'execution'" class="list-toolbar">
        <span class="list-count">
          {{ environmentMenus[env].title }}，共 {{ list === "execution" ? execution.length : filteredRows.length }} 个{{
            list === "execution" ? "执行" : "组合"
          }}账户
          <InfoTip :text="listDesc" />
        </span>
        <span v-if="list === 'combo'" class="tag-filter" role="group" aria-label="按标签筛选">
          <span class="tx-muted">标签</span>
          <a-link :class="{ on: !selectedTagId }" @click="selectedTagId = undefined">全部</a-link>
          <a-link
            v-for="tag in filterTags"
            :key="tag.tag_id"
            :class="{ on: selectedTagId === tag.tag_id }"
            @click="selectedTagId = tag.tag_id"
          >
            {{ tag.name }}
          </a-link>
          <span class="tx-muted">·</span>
          <a-link @click="tagDialogVisible = true">管理标签</a-link>
        </span>
        <span class="spacer" />
        <a-button :loading="loading" aria-label="刷新交易账户" @click="load">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
        <a-button type="primary" status="success" @click="createDialog?.open(env)">
          <template #icon><icon-plus /></template>
          新建账户
        </a-button>
      </div>

      <a-alert v-if="loadError" type="error" class="alert">{{ loadError }}</a-alert>
      <a-alert v-if="tagsError" type="warning" class="alert" :show-icon="false">
        组合标签加载失败：{{ tagsError }}
        <template #action>
          <a-button size="mini" @click="load">重试</a-button>
        </template>
      </a-alert>
      <ExecutionTab
        v-if="list === 'execution'"
        :env="env"
        :rows="execution"
        :logicals="logicals"
        :loading="loading"
        :focus-account-id="focusAccountId"
        @changed="load"
        @create="createDialog?.open(env)"
      />
      <TagCompareTab
        v-else-if="list === 'tags'"
        :env="env"
        :tags="tags"
        :logicals="logicals"
        :focus-tag-id="focusTagId"
        @manage-tags="tagDialogVisible = true"
      />
      <ExposureTab v-else-if="list === 'exposure'" :env="env" :tags="tags" :logicals="logicals" :initialized="loadedOnce" />
      <a-table
        v-else
        :bordered="{ cell: true }"
        size="small"
        row-key="key"
        :data="filteredRows"
        :loading="loading"
        :pagination="false"
        :scroll="{ x: LIST_WIDTH }"
        row-class="combo-row"
        @row-click="onRowClick"
      >
        <template #columns>
          <a-table-column title="组合" :width="230">
            <template #cell="{ record }">
              <!-- 组合名是去详情的链接：支持 Ctrl/Cmd 点击在新标签页打开；整行点击也进详情 -->
              <router-link class="combo-name" :to="logicalDetailPath(env, record.key)">{{ record.logical.name }}</router-link>
              <span v-if="record.pendingCashflowCount > 0" class="pending-cf">待核对 {{ record.pendingCashflowCount }}</span>
              <div class="combo-sub">
                <span v-if="record.exchangesText !== '-'">{{ record.exchangesText }}</span>
                <a-tooltip v-if="record.members.length" :content="memberNames(record)">
                  <span>{{ record.members.length }} 个执行账户</span>
                </a-tooltip>
                <span v-else>没有执行账户</span>
                <a-link v-if="strategyOf(record)" @click.stop="openStrategy(strategyOf(record)!.instanceId)">
                  {{ strategyOf(record)!.name }}{{ strategyOf(record)!.enabled ? "" : "（实例已停用）"
                  }}{{ strategyOf(record)!.health === "degraded" ? "（降级）" : "" }}
                </a-link>
                <span v-else>{{
                  record.logical.control_mode === ControlMode.MANUAL
                    ? "自主下单"
                    : strategiesFailed
                      ? "策略读取失败"
                      : "尚未绑定策略"
                }}</span>
                <span v-for="tag in tagsOf(record)" :key="tag.tag_id">{{ tag.name }}</span>
              </div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="110">
            <template #cell="{ record }">
              <span v-if="record.logical.control_mode !== ControlMode.STRATEGY" class="tx-muted">自主下单</span>
              <a-tooltip
                v-else-if="record.logical.automation_state !== 'ACTIVE'"
                :content="record.logical.pause_reason || '已暂停'"
              >
                <StatusMark tone="warn">已暂停</StatusMark>
              </a-tooltip>
              <StatusMark v-else tone="run">运行中</StatusMark>
              <a-tooltip v-if="record.logical.risk_restricted" :content="record.logical.risk_restricted_reason">
                <div><StatusMark tone="bad">风控限制开仓</StatusMark></div>
              </a-tooltip>
              <a-tooltip v-if="!record.logical.ready" :content="(record.logical.readiness_reasons || []).join('；')">
                <div>
                  <StatusMark tone="bad">未就绪 · {{ record.logical.readiness_reasons?.length || 0 }} 项</StatusMark>
                </div>
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column title="权益" :width="150" align="right">
            <template #cell="{ record }">
              <span class="tx-num tx-nowrap">
                <strong>{{ fmtMoney(record.equity) }}</strong>
                <span v-if="record.equity !== null" class="tx-muted tx-unit">{{ record.settlementAsset }}</span>
              </span>
              <div class="tx-muted tx-num combo-sub-right">持仓 {{ record.positionCount }}</div>
            </template>
          </a-table-column>
          <a-table-column title="净值 · 近 30 个交易日" :width="176">
            <template #cell="{ record }">
              <div class="spark-cell">
                <NavSparkline :values="record.navSparkline" />
                <span class="tx-num">{{ fmtNav(record.currentNav) }}</span>
              </div>
            </template>
          </a-table-column>
          <a-table-column v-for="col in RETURN_COLUMNS" :key="col.key" :title="col.title" :width="84" align="right">
            <template #cell="{ record }">
              <span class="tx-num tx-nowrap" :class="pnlClass(record[col.key])">{{ fmtPercent(record[col.key]) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="当前回撤" :width="88" align="right">
            <template #cell="{ record }">
              <span class="tx-num tx-nowrap" :class="drawdownClass(record.currentDrawdown)">{{
                fmtDrawdown(record.currentDrawdown)
              }}</span>
            </template>
          </a-table-column>
          <a-table-column :width="40" align="center" :fixed="isNarrow ? undefined : 'right'">
            <template #cell>
              <icon-right class="row-enter" aria-hidden="true" />
            </template>
          </a-table-column>
        </template>
        <template #empty>
          {{ environmentLabel(env) }}还没有组合账户。<a-link @click="createDialog?.open(env)">新建一个</a-link>
        </template>
      </a-table>
      <CreateAccount ref="createDialog" :logicals="logicals" @created="onCreated" />
      <TagManageDialog
        v-if="tagDialogVisible"
        v-model:visible="tagDialogVisible"
        :env="env"
        :tags="tags"
        :logicals="logicals"
        @changed="load"
        @compare="openTagCompare"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
import HistorySeedNotice from "@/components/history-seed-notice/index.vue";
import InfoTip from "@/components/info-tip/index.vue";
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import { useWindowSize } from "@vueuse/core";
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { strategyInstanceDetailLink } from "@/router/links";
import {
  ControlMode,
  getPortfolioPerformance,
  listAllLogicalAccounts,
  listAllTradingAccounts,
  listPortfolioTags
} from "@/api/trade";
import type { GetPortfolioPerformanceRsp, LogicalAccount, PortfolioTag, TradingAccount } from "@/api/trade";
import { createLatestRequestGuard } from "@/utils/latest-request";
import {
  accountMapOf,
  comboRows,
  envSummaryGroups,
  executionRows,
  filterComboRowsByTag,
  tagsForEnvironment,
  type ComboRow
} from "./account-list";
import CreateAccount from "./create/index.vue";
import {
  environmentLabel,
  environmentMenus,
  environmentOfRoute,
  environmentTabs,
  logicalDetailPath,
  toAccountEnvironment,
  type Environment
} from "@/components/trade-confirm/environment";
import { fmtMoney, fmtPercent, fmtSigned, pnlClass } from "./shared/format";
import NavSparkline from "./shared/nav-sparkline.vue";
import { drawdownClass, fmtDrawdown, fmtNav, fmtPercentText, periodReturnOf } from "./shared/performance-model";
import StatusMark from "./shared/status-mark.vue";
import { loadStrategyLinks, type StrategyLink } from "./shared/strategy-link";
import ExecutionTab from "./execution-tab.vue";
import ExposureTab from "./exposure-tab.vue";
import TagCompareTab from "./tag-compare-tab.vue";
import TagManageDialog from "./tag-manage-dialog.vue";

defineOptions({ name: "trading-accounts" });

// 各列宽度之和：窄屏时表格横向滚动，每一列都保持自己的宽度，不会被挤成 0
const LIST_WIDTH = 230 + 110 + 150 + 176 + 84 * 4 + 88 + 40;
const RETURN_COLUMNS = [
  { key: "return1d", title: "近 1 天" },
  { key: "return7d", title: "近 7 天" },
  { key: "return30d", title: "近 30 天" },
  { key: "returnAll", title: "成立以来" }
] as const;

const route = useRoute();
const router = useRouter();
// 窄屏时右侧箭头列不固定，不然会盖住数据列
const { width: viewportWidth } = useWindowSize();
const isNarrow = computed(() => viewportWidth.value < 768);

// 三个环境各一个菜单，共用这个页面：环境写在路由 meta 里
const env = computed<Environment>(() => environmentOfRoute(route) ?? "paper");
// 子页签：组合账户（默认，不写进 URL）、执行账户、组合对比、持仓集中度
type ListTab = "combo" | "execution" | "tags" | "exposure";
const LIST_TABS = [
  { key: "combo", label: "组合账户" },
  { key: "execution", label: "执行账户" },
  { key: "tags", label: "组合对比" },
  { key: "exposure", label: "持仓集中度" }
] as const;
const list = computed<ListTab>(() => {
  const value = route.query.list;
  if (value === "execution" || value === "tags" || value === "exposure") return value;
  return "combo";
});
const focusAccountId = computed(() => (typeof route.query.account === "string" ? route.query.account : ""));
const focusTagId = computed(() => (typeof route.query.tag === "string" ? route.query.tag : ""));
const tagDialogVisible = ref(false);
// 从组合详情的“管理标签”过来时带 ?manage=tags：打开管理弹窗，并把参数从地址里去掉
watch(
  () => route.query.manage,
  value => {
    if (value !== "tags") return;
    tagDialogVisible.value = true;
    void router.replace({ query: { ...route.query, manage: undefined } });
  },
  { immediate: true }
);
const currentDesc = computed(() => environmentTabs.find(item => item.key === env.value)?.desc ?? "");
const listDesc = computed(() => `${currentDesc.value}策略按组合账户下目标，组合里的执行账户负责下单。`);
const logicals = ref<LogicalAccount[]>([]);
const accounts = ref<TradingAccount[]>([]);
const tags = ref<PortfolioTag[]>([]);
const tagsError = ref("");
const selectedTagId = ref<string | undefined>(undefined);
watch(env, () => {
  selectedTagId.value = undefined;
  envPerf.value = new Map();
  if (loadedOnce.value) void loadEnvPerformance();
});
const strategies = ref<Map<string, StrategyLink>>(new Map());
// 关联策略读取失败：列表里写“策略读取失败”，不当成没有绑定
const strategiesFailed = ref(false);
const loading = ref(false);
const loadedOnce = ref(false);
const loadError = ref("");
const createDialog = ref<InstanceType<typeof CreateAccount>>();

const accountMap = computed(() => accountMapOf(accounts.value));
const tagMap = computed(() => new Map(tags.value.map(tag => [tag.tag_id, tag])));
const filterTags = computed(() => tagsForEnvironment(tags.value, env.value, false));
const rows = computed(() => comboRows(logicals.value, accountMap.value, env.value));
const filteredRows = computed(() => filterComboRowsByTag(rows.value, selectedTagId.value));
const execution = computed(() => executionRows(accounts.value, logicals.value, env.value));
// 环境合计：权益按结算币分组前端加总；收益率不能用各组合平均，按环境汇总的绩效由后端算（只在打开和刷新时读）
const envGroups = computed(() => envSummaryGroups(rows.value));
const pendingTotal = computed(() => rows.value.reduce((sum, row) => sum + row.pendingCashflowCount, 0));
const envPerf = ref<Map<string, GetPortfolioPerformanceRsp>>(new Map());
const ENV_PERIODS = [
  { period: "1d", label: "近 1 天" },
  { period: "7d", label: "近 7 天" },
  { period: "30d", label: "近 30 天" }
] as const;
function envPeriods(asset: string) {
  const perf = envPerf.value.get(asset);
  return ENV_PERIODS.map(item => {
    const row = periodReturnOf(perf?.period_returns, item.period);
    return { ...item, rate: row?.return_rate, pnl: row?.net_pnl };
  });
}
const envRequests = createLatestRequestGuard();
async function loadEnvPerformance() {
  const request = envRequests.begin();
  const assets = envGroups.value.map(group => group.settlementAsset).filter(Boolean);
  const environment = toAccountEnvironment(env.value);
  const results = await Promise.allSettled(
    assets.map(asset => getPortfolioPerformance({ environment, settlement_asset: asset }))
  );
  if (!request.isLatest()) return;
  const next = new Map<string, GetPortfolioPerformanceRsp>();
  results.forEach((result, idx) => {
    if (result.status === "fulfilled") next.set(assets[idx], result.value);
  });
  envPerf.value = next;
}

// 空间切换后，旧空间迟到的响应不能覆盖新空间的列表：只有最新一次请求可以更新页面。
const listRequests = createLatestRequestGuard();

async function load() {
  const request = listRequests.begin();
  loading.value = true;
  loadError.value = "";
  tagsError.value = "";
  try {
    // 两个子页签的数量都要看全量，这里一次取完，表格不分页。
    const [logicalList, accountList, tagsResult] = await Promise.all([
      listAllLogicalAccounts(),
      listAllTradingAccounts(),
      listPortfolioTags()
        .then(rsp => ({ ok: true as const, tags: rsp.tags || [] }))
        .catch(err => ({ ok: false as const, error: err instanceof Error ? err.message : "请稍后重试" }))
    ]);
    if (!request.isLatest()) return;
    logicals.value = logicalList;
    accounts.value = accountList;
    if (tagsResult.ok) {
      tags.value = tagsResult.tags;
    } else {
      tagsError.value = tagsResult.error;
    }
    loadedOnce.value = true;
    if (selectedTagId.value && !filterTags.value.some(tag => tag.tag_id === selectedTagId.value)) {
      selectedTagId.value = undefined;
    }
    void loadStrategies(request);
    void loadEnvPerformance();
  } catch (error) {
    if (request.isLatest()) {
      loadError.value = error instanceof Error ? error.message : "读取交易账户失败，请稍后重试";
      loadedOnce.value = true;
    }
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

async function loadStrategies(request: { isLatest(): boolean }) {
  const links = await loadStrategyLinks(logicals.value);
  if (!request.isLatest()) return;
  strategiesFailed.value = links === null;
  strategies.value = links ?? new Map();
}

const strategyOf = (row: ComboRow) => strategies.value.get(row.key);
const memberNames = (row: ComboRow) => row.members.map(item => item.name).join("、");
const tagsOf = (row: ComboRow) =>
  row.tagIds.map(id => tagMap.value.get(id)).filter((item): item is PortfolioTag => Boolean(item));

function changeList(key: string) {
  const next = key === "execution" || key === "tags" || key === "exposure" ? key : undefined;
  void router.replace({ query: { ...route.query, list: next, account: undefined, tag: undefined } });
}

/** 从管理标签里点“对比”：切到组合对比并选中这个标签。 */
function openTagCompare(tag: PortfolioTag) {
  tagDialogVisible.value = false;
  void router.replace({ query: { ...route.query, list: "tags", account: undefined, tag: tag.tag_id } });
}

function onRowClick(record: ComboRow, event: Event) {
  // 选中文字（复制组合编号）时不当作点击
  if (window.getSelection()?.toString()) return;
  if ((event.target as HTMLElement).closest(".arco-link, a, button")) return;
  // 详情地址带着当前环境：没有成员的实盘组合在测试账户、实盘账户两个菜单都列出，详情按进来的菜单显示环境
  void router.push(logicalDetailPath(env.value, record.key));
}

function openStrategy(instanceId: string) {
  void router.push(strategyInstanceDetailLink(instanceId));
}

/** 新建的账户属于别的环境时，跳到那个环境的菜单；否则重读当前列表。 */
function onCreated(kind: Environment) {
  if (kind !== env.value) void router.push(environmentMenus[kind].path);
  else void load();
}

onBeforeUnmount(() => {
  listRequests.invalidate();
  envRequests.invalidate();
});

void load();
</script>

<style src="./shared/accounts.css"></style>
<style scoped>
.list-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-3);
  margin: var(--moox-space-3) 0;
}

.list-count {
  color: var(--color-text-2);
}

.spacer {
  flex: 1;
}

.alert {
  margin-bottom: var(--moox-space-3);
}

:deep(.combo-row) {
  cursor: pointer;
}

:deep(.arco-table-th) {
  white-space: nowrap;
}

/* 整行可点：悬停时整行加底色，组合名加下划线，右侧箭头变成主色 */
:deep(.combo-row:hover > .arco-table-td) {
  background: var(--color-fill-2);
}

.combo-name {
  color: rgb(var(--primary-6));
  font-weight: 600;
  text-decoration: none;
}

.combo-name:hover,
:deep(.combo-row:hover) .combo-name {
  text-decoration: underline;
  text-underline-offset: 3px;
}

.combo-name:focus-visible {
  outline: 2px solid rgb(var(--primary-6));
  outline-offset: 2px;
}

.row-enter {
  color: var(--color-text-4);
}

:deep(.combo-row:hover) .row-enter {
  color: rgb(var(--primary-6));
}

.facts {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 0;
  margin: var(--moox-space-3) 0 0;
}

.facts > div {
  min-width: 0;
  padding: 0 24px;
  border-left: 1px solid var(--color-border-2);
}

.facts > div:first-child {
  padding-left: 0;
  border-left: 0;
}

.facts dt {
  color: var(--color-text-3);
  font-size: 12px;
}

.facts dd {
  margin: 2px 0 0;
  font-size: 20px;
  font-weight: 600;
  line-height: 28px;
  white-space: nowrap;
}

.facts dd small {
  margin-left: 4px;
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
}

.facts dd small.tx-pos,
.facts dd small.tx-neg {
  color: inherit;
}

.tx-warn {
  color: rgb(var(--orange-6));
}

.tag-filter {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 2px 10px;
  font-size: 13px;
}

.tag-filter :deep(.arco-link) {
  padding: 0;
  color: var(--color-text-2);
}

.tag-filter :deep(.arco-link.on) {
  color: var(--color-text-1);
  font-weight: 600;
}

.combo-sub {
  display: flex;
  flex-wrap: wrap;
  gap: 0 10px;
  margin-top: 2px;
  color: var(--color-text-3);
  font-size: 12px;
}

.combo-sub :deep(.arco-link) {
  padding: 0;
  font-size: 12px;
}

.combo-sub-right {
  font-size: 12px;
}

.spark-cell {
  display: flex;
  align-items: center;
  gap: 8px;
  white-space: nowrap;
}

.pending-cf {
  margin-left: 8px;
  color: rgb(var(--orange-6));
  font-size: 12px;
}
</style>
