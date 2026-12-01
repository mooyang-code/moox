<template>
  <div class="moox-page tx-accounts">
    <div class="moox-inner">
      <!-- 页签样式与因子“计算任务”页一致：页签即页面标题，数量和说明放在下面一行 -->
      <PageTitleTabs :model-value="list" :items="LIST_TABS" aria-label="交易账户" @change="changeList" />

      <div v-if="list === 'combo' || list === 'execution'" class="list-toolbar">
        <span class="list-count">
          {{ environmentMenus[env].title }}，共 {{ list === "execution" ? execution.length : filteredRows.length }} 个{{
            list === "execution" ? "执行" : "组合"
          }}账户
          <InfoTip :text="listDesc" />
        </span>
        <a-select
          v-if="list === 'combo' && filterTags.length"
          v-model="selectedTagId"
          size="small"
          allow-clear
          aria-label="按标签筛选"
          placeholder="按标签筛选"
          style="width: 180px"
        >
          <a-option v-for="tag in filterTags" :key="tag.tag_id" :value="tag.tag_id">
            {{ tag.name }}
          </a-option>
        </a-select>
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
        :loading="loading"
        @changed="load"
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
          <a-table-column title="组合账户" :width="230">
            <template #cell="{ record }">
              <!-- 组合名是去详情的链接：支持 Ctrl/Cmd 点击在新标签页打开；整行点击也进详情 -->
              <router-link class="combo-name" :to="logicalDetailPath(env, record.key)">{{ record.logical.name }}</router-link>
              <div class="tx-muted tx-mono">{{ record.logical.logical_account_id }}</div>
            </template>
          </a-table-column>
          <a-table-column title="交易所" :width="180">
            <template #cell="{ record }">{{ record.exchangesText }}</template>
          </a-table-column>
          <a-table-column title="执行账户" :width="100">
            <template #cell="{ record }">
              <a-tooltip v-if="record.members.length" :content="memberNames(record)">
                <span>{{ record.members.length }} 个</span>
              </a-tooltip>
              <span v-else class="tx-muted">无</span>
            </template>
          </a-table-column>
          <a-table-column title="关联策略" :width="200">
            <template #cell="{ record }">
              <template v-if="strategyOf(record)">
                <a-link @click.stop="openStrategy(strategyOf(record)!.instanceId)">{{ strategyOf(record)!.name }}</a-link>
                <div class="tx-muted">
                  实例{{ strategyOf(record)!.enabled ? "已启用" : "已停用"
                  }}{{ strategyOf(record)!.health === "degraded" ? " · 降级" : "" }}
                </div>
              </template>
              <template v-else>
                <span class="tx-muted">无</span>
                <div class="tx-muted">
                  {{
                    record.logical.control_mode === ControlMode.MANUAL
                      ? "自主下单"
                      : strategiesFailed
                        ? "策略读取失败"
                        : "尚未绑定策略"
                  }}
                </div>
              </template>
            </template>
          </a-table-column>
          <a-table-column title="自动执行" :width="130">
            <template #cell="{ record }">
              <span v-if="record.logical.control_mode !== ControlMode.STRATEGY" class="tx-muted">不适用</span>
              <a-tooltip
                v-else-if="record.logical.automation_state !== 'ACTIVE'"
                :content="record.logical.pause_reason || '已暂停'"
              >
                <StatusMark tone="warn">已暂停</StatusMark>
              </a-tooltip>
              <StatusMark v-else tone="run">运行中</StatusMark>
            </template>
          </a-table-column>
          <a-table-column title="权益" :width="170" align="right">
            <template #cell="{ record }">
              <span class="tx-num tx-nowrap">
                <strong>{{ fmtMoney(record.equity) }}</strong>
                <span v-if="record.equity !== null" class="tx-muted tx-unit">{{ record.settlementAsset }}</span>
              </span>
            </template>
          </a-table-column>
          <a-table-column title="单位净值" :width="105" align="right">
            <template #cell="{ record }">
              <span class="tx-num tx-nowrap">{{ fmtNav(record.currentNav) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="收益率（1d / 7d / 30d / 全部）" :width="220" align="right">
            <template #cell="{ record }">
              <div class="ret-grid tx-num">
                <span class="tx-muted">1d</span>
                <span :class="pnlClass(record.return1d)">{{ fmtPercent(record.return1d) }}</span>
                <span class="tx-muted">7d</span>
                <span :class="pnlClass(record.return7d)">{{ fmtPercent(record.return7d) }}</span>
                <span class="tx-muted">30d</span>
                <span :class="pnlClass(record.return30d)">{{ fmtPercent(record.return30d) }}</span>
                <span class="tx-muted">全</span>
                <span :class="pnlClass(record.returnAll)">{{ fmtPercent(record.returnAll) }}</span>
              </div>
            </template>
          </a-table-column>
          <a-table-column title="标签" :width="165">
            <template #cell="{ record }">
              <div class="tag-list">
                <span v-for="tag in tagsOf(record)" :key="tag.tag_id" class="tag-chip">
                  <i class="tag-dot" :style="{ background: tag.color || '#165dff' }" />
                  {{ tag.name }}
                </span>
                <span v-if="!tagsOf(record).length" class="tx-muted">—</span>
              </div>
              <div v-if="record.pendingCashflowCount > 0" class="pending-cf">
                待核对出入金 {{ record.pendingCashflowCount }} 笔
              </div>
            </template>
          </a-table-column>
          <a-table-column title="持仓" :width="70" align="right">
            <template #cell="{ record }">
              <span class="tx-num">{{ record.positionCount }}</span>
            </template>
          </a-table-column>
          <a-table-column title="就绪" :width="140">
            <template #cell="{ record }">
              <StatusMark v-if="record.logical.ready" tone="ok">就绪</StatusMark>
              <a-tooltip v-else :content="(record.logical.readiness_reasons || []).join('；')">
                <StatusMark tone="bad">未就绪 · {{ record.logical.readiness_reasons?.length || 0 }} 项</StatusMark>
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column :width="44" align="center" :fixed="isNarrow ? undefined : 'right'">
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
    </div>
  </div>
</template>

<script setup lang="ts">
import InfoTip from "@/components/info-tip/index.vue";
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import { useWindowSize } from "@vueuse/core";
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { strategyInstanceDetailLink } from "@/router/links";
import { ControlMode, listLogicalAccounts, listPortfolioTags, listTradingAccounts } from "@/api/trade";
import type { LogicalAccount, PortfolioTag, TradingAccount } from "@/api/trade";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { accountMapOf, comboRows, executionRows, filterComboRowsByTag, tagsForEnvironment, type ComboRow } from "./account-list";
import CreateAccount from "./create/index.vue";
import {
  environmentLabel,
  environmentMenus,
  environmentOfRoute,
  environmentTabs,
  logicalDetailPath,
  type Environment
} from "@/components/trade-confirm/environment";
import { fmtMoney, fmtPercent, pnlClass } from "./shared/format";
import { fmtNav } from "./shared/performance-model";
import StatusMark from "./shared/status-mark.vue";
import { loadStrategyLinks, type StrategyLink } from "./shared/strategy-link";
import ExecutionTab from "./execution-tab.vue";
import ExposureTab from "./exposure-tab.vue";
import TagCompareTab from "./tag-compare-tab.vue";

defineOptions({ name: "trading-accounts" });

// 各列宽度之和：窄屏时表格横向滚动，每一列都保持自己的宽度，不会被挤成 0
const LIST_WIDTH = 230 + 180 + 100 + 200 + 130 + 170 + 105 + 220 + 165 + 70 + 140 + 44;

const route = useRoute();
const router = useRouter();
// 窄屏时右侧箭头列不固定，不然会盖住数据列
const { width: viewportWidth } = useWindowSize();
const isNarrow = computed(() => viewportWidth.value < 768);

// 三个环境各一个菜单，共用这个页面：环境写在路由 meta 里
const env = computed<Environment>(() => environmentOfRoute(route) ?? "paper");
// 子页签：组合账户（默认，不写进 URL）、执行账户、标签对比、净敞口
type ListTab = "combo" | "execution" | "tags" | "exposure";
const LIST_TABS = [
  { key: "combo", label: "组合账户" },
  { key: "execution", label: "执行账户" },
  { key: "tags", label: "标签对比" },
  { key: "exposure", label: "净敞口" }
] as const;
const list = computed<ListTab>(() => {
  const value = route.query.list;
  if (value === "execution" || value === "tags" || value === "exposure") return value;
  return "combo";
});
const focusAccountId = computed(() => (typeof route.query.account === "string" ? route.query.account : ""));
const currentDesc = computed(() => environmentTabs.find(item => item.key === env.value)?.desc ?? "");
const listDesc = computed(() => `${currentDesc.value}策略按组合账户下目标，组合里的执行账户负责下单。`);
const logicals = ref<LogicalAccount[]>([]);
const accounts = ref<TradingAccount[]>([]);
const tags = ref<PortfolioTag[]>([]);
const tagsError = ref("");
const selectedTagId = ref<string | undefined>(undefined);
watch(env, () => {
  selectedTagId.value = undefined;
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

// 空间切换后，旧空间迟到的响应不能覆盖新空间的列表：只有最新一次请求可以更新页面。
const listRequests = createLatestRequestGuard();

async function load() {
  const request = listRequests.begin();
  loading.value = true;
  loadError.value = "";
  tagsError.value = "";
  try {
    // 两个子页签的数量都要看全量，这里一次取完，表格不分页。
    const [logicalRsp, accountRsp, tagsResult] = await Promise.all([
      listLogicalAccounts({ page: 1, size: 500 }),
      listTradingAccounts({ page: { page: 1, size: 200 } }),
      listPortfolioTags()
        .then(rsp => ({ ok: true as const, tags: rsp.tags || [] }))
        .catch(err => ({ ok: false as const, error: err instanceof Error ? err.message : "请稍后重试" }))
    ]);
    if (!request.isLatest()) return;
    logicals.value = logicalRsp.logical_accounts || [];
    accounts.value = accountRsp.accounts || [];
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
  void router.replace({ query: { ...route.query, list: next, account: undefined } });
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

.ret-grid {
  display: grid;
  grid-template-columns: auto 1fr auto 1fr;
  gap: 2px 6px;
  font-size: 12px;
  white-space: nowrap;
}

.tag-list {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}

.tag-chip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 1px 6px;
  border-radius: 3px;
  background: var(--color-fill-2);
  font-size: 12px;
  white-space: nowrap;
}

.tag-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex: none;
}

.pending-cf {
  margin-top: 2px;
  color: rgb(var(--orange-6));
  font-size: 11px;
}
</style>
