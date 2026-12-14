<template>
  <div class="moox-page tx-blocked">
    <div class="moox-inner">
      <!-- 页签样式与因子“计算任务”页一致：页签即页面标题，数量和说明放在下面一行 -->
      <PageTitleTabs :model-value="tab" :items="TABS" aria-label="下架名单" @change="key => (tab = key as Tab)" />

      <div class="list-toolbar">
        <span class="list-count">
          <template v-if="tab === 'delist'">
            共 {{ delists.length }} 条下架记录<template v-if="activeCount">，进行中 {{ activeCount }} 条</template>
          </template>
          <template v-else>共 {{ rows.length }} 个禁止交易的标的</template>
          <InfoTip :text="tabDesc" />
        </span>
        <span class="spacer" />
        <a-button :loading="loading" aria-label="刷新下架名单" @click="load">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
        <a-button type="primary" aria-label="手工登记下架" @click="dialogVisible = true">
          <template #icon><icon-plus /></template>
          手工登记下架
        </a-button>
      </div>
      <a-alert v-if="loadError" type="error" class="alert">{{ loadError }}</a-alert>

      <a-table
        v-if="tab === 'delist'"
        ref="delistTable"
        :bordered="{ cell: true }"
        size="small"
        row-key="delist_id"
        :data="delists"
        :loading="loading"
        :pagination="false"
        :scroll="{ x: DELIST_WIDTH }"
        :expandable="{ width: 40 }"
        v-model:expanded-keys="expandedKeys"
        :row-class="delistRowClass"
        @row-click="toggleDelist"
      >
        <template #columns>
          <a-table-column title="标的" :width="240">
            <template #cell="{ record }">
              <strong>{{ record.exchange_symbol }}</strong>
              <span class="tx-muted tx-unit">{{ exchangeLabel(record.exchange) }} {{ marketLabel(record.market_type) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="范围" :width="90">
            <template #cell="{ record }">{{ scopeLabel(record.scope) }}</template>
          </a-table-column>
          <a-table-column title="下架时间" :width="190">
            <template #cell="{ record }">
              <span class="tx-nowrap"><TimeText :value="record.delist_at" zone="UTC" /></span>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="120">
            <template #cell="{ record }">
              <a-tag size="small" :color="delistStatusColor(record.status)">{{ delistStatusText(record.status) }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="已规划轮次" :width="170">
            <template #cell="{ record }">{{ plannedRoundText(record.planned_round) }}</template>
          </a-table-column>
          <a-table-column title="说明" :width="320" ellipsis tooltip>
            <template #cell="{ record }">{{ record.result || record.note || "—" }}</template>
          </a-table-column>
        </template>
        <template #expand-row="{ record }">
          <div class="delist-detail">
            <p v-if="record.note" class="tx-muted">最近一次规划：{{ record.note }}</p>
            <p v-if="record.result" class="tx-muted">结论：{{ record.result }}</p>
            <p v-if="!record.flattens.length" class="tx-muted">还没有清仓：没到下架前 24 小时，或查到没有组合持有。</p>
            <ul v-else class="flatten-list">
              <li v-for="flatten in record.flattens" :key="`${flatten.round}/${flatten.space_id}/${flatten.logical_account_id}`">
                第 {{ flatten.round }} 轮
                <a-link @click="openAccount(flatten)">{{ flatten.space_id }} / {{ flatten.logical_account_id }}</a-link>
                ：{{ actionStatusText(flatten.action_status) }}
                <span class="tx-muted tx-mono">（动作号 {{ flatten.action_id }}）</span>
                <span v-if="flatten.last_error" class="tx-muted">{{ flatten.last_error }}</span>
              </li>
            </ul>
          </div>
        </template>
        <template #empty>没有下架处理记录。</template>
      </a-table>

      <BlockedTab v-else :rows="rows" :loading="loading" @changed="load" @locate="locate" />
    </div>
    <DelistDialog v-model:visible="dialogVisible" @registered="load" />
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref } from "vue";
import { useRouter } from "vue-router";
import InfoTip from "@/components/info-tip/index.vue";
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import { tradingAccountDetailPath } from "@/router/links";
import TimeText from "@/components/time-text/index.vue";
import { exchangeLabel, listBlockedInstruments } from "@/api/trade";
import type { BlockedInstrument } from "@/api/trade";
import { listDelists, type DelistFlatten, type DelistRecord } from "@/api/trade/delist";
import { usePolling } from "@/hooks/usePolling";
import { useSpaceStore } from "@/store/modules/space";
import { createLatestRequestGuard } from "@/utils/latest-request";
import BlockedTab from "./blocked-tab.vue";
import { marketLabel } from "../accounts/shared/markets";
import DelistDialog from "./delist-dialog.vue";
import { actionStatusText, delistStatusColor, delistStatusText, plannedRoundText, scopeLabel, sortDelists } from "./delist-utils";

defineOptions({ name: "trading-blocked" });

// 进行中的全部列出，另带最近结束的若干条
const RECENT_LIMIT = 50;
const DELIST_WIDTH = 40 + 240 + 90 + 190 + 120 + 170 + 320;

const router = useRouter();
const spaceStore = useSpaceStore();
const rows = ref<BlockedInstrument[]>([]);
const delists = ref<DelistRecord[]>([]);
const loading = ref(false);
const loadError = ref("");
const dialogVisible = ref(false);
const highlighted = ref("");
const requests = createLatestRequestGuard();

// 两个页签：下架处理（默认）、名单
const GLOBAL_NOTE = "全局生效，不分环境和空间：名单里的标的只减不增，不能交易时整项跳过；时间按 UTC 显示。";
type Tab = "delist" | "blocked";
const TABS = [
  { key: "delist", label: "下架处理" },
  { key: "blocked", label: "禁止交易名单" }
] as const;
const tab = ref<Tab>("delist");
const tabDesc = computed(() =>
  tab.value === "delist"
    ? `Trade 收到下架后立即禁止买入，下架前 24 小时、2 小时各规划一轮清仓（只平策略持有的部分），下架后 10 分钟核对；进行中的记录每 30 秒刷新，点一行查看清仓明细。${GLOBAL_NOTE}`
    : `名单里的标的禁止买入，策略目标里加仓的部分会被截掉。${GLOBAL_NOTE}`
);
const delistTable = ref<{ $el: HTMLElement }>();
const expandedKeys = ref<string[]>([]);

const activeCount = computed(() => delists.value.filter(item => item.status === "ACTIVE").length);
const hasActive = computed(() => activeCount.value > 0);

function delistRowClass(record: DelistRecord): string {
  return record.delist_id === highlighted.value ? "delist-row is-highlighted" : "delist-row";
}

/** 点一行展开或收起清仓明细；点到行里的链接、按钮时不处理。 */
function toggleDelist(record: DelistRecord, event: Event) {
  // 选中文字（复制代码、编号）时不当作点击
  if (window.getSelection()?.toString()) return;
  if ((event.target as HTMLElement).closest(".arco-link, a, button, .arco-table-expand-btn")) return;
  const key = record.delist_id;
  expandedKeys.value = expandedKeys.value.includes(key)
    ? expandedKeys.value.filter(item => item !== key)
    : [...expandedKeys.value, key];
}

async function load() {
  const request = requests.begin();
  loading.value = true;
  loadError.value = "";
  try {
    const [blocked, records] = await Promise.all([listBlockedInstruments(), listDelists(false, RECENT_LIMIT)]);
    if (!request.isLatest()) return;
    rows.value = blocked.instruments || [];
    delists.value = sortDelists(records);
  } catch (error) {
    if (request.isLatest()) loadError.value = error instanceof Error ? error.message : "读取下架名单失败，请稍后重试";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

/** 名单里的“下架记录”点过来：切到下架处理页签，高亮并展开对应记录，滚动到它。 */
async function locate(delistId: string) {
  tab.value = "delist";
  highlighted.value = delistId;
  if (!expandedKeys.value.includes(delistId)) expandedKeys.value = [...expandedKeys.value, delistId];
  await nextTick();
  delistTable.value?.$el?.querySelector(".is-highlighted")?.scrollIntoView({ block: "center", behavior: "smooth" });
}

/** 组合账户属于某个空间：先切到那个空间再打开账户详情。 */
function openAccount(flatten: DelistFlatten) {
  spaceStore.setSelectedSpace(flatten.space_id);
  void router.push(tradingAccountDetailPath(flatten.logical_account_id));
}

onBeforeUnmount(() => requests.invalidate());

void load();
// 进行中的记录每 30 秒刷新
usePolling(load, 30_000, hasActive);
</script>

<style src="../accounts/shared/accounts.css"></style>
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

:deep(.delist-row) {
  cursor: pointer;
}

.alert {
  margin-bottom: var(--moox-space-3);
}

.delist-detail p {
  margin: 0 0 var(--moox-space-2);
}

.flatten-list {
  margin: 0;
  padding-left: 18px;
  line-height: 1.8;
}

:deep(.is-highlighted td) {
  background: var(--color-primary-light-1);
}
</style>
