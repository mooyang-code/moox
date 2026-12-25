<template>
  <div class="moox-page home-page">
    <div class="moox-inner home">
      <section v-if="!selectedSpaceId" class="home-empty">
        <h2>还没有可用的空间</h2>
        <p>空间是采集、因子、策略与交易的隔离边界。先创建一个空间，再配置数据源和采集任务。</p>
        <a-button type="primary" status="success" @click="go(settingsSpacesPath())">新建空间</a-button>
      </section>

      <template v-else>
        <section class="banner" :class="`is-${status.tone}`">
          <div class="banner-main">
            <div class="banner-status">
              <h2 :title="status.detail || undefined">{{ status.title }}</h2>
              <span class="banner-time"
                >更新于 {{ updatedAt || "—" }}
                <a class="refresh" :class="{ 'is-busy': refreshing }" @click="manualRefresh">刷新</a></span
              >
            </div>
            <div v-if="stage" class="banner-stage" :title="stage.issues.join('\n')">
              <span class="stage-dot" :class="`is-${stage.color}`" />
              <b>{{ stage.label }}</b>
              <small v-for="issue in stage.issues" :key="issue" class="stage-issue">{{ issue }}</small>
            </div>
            <div v-for="line in seedLines" :key="line.spaceId" class="banner-stage banner-seed">
              <span class="stage-dot is-blue" />
              <b>{{ line.title }}</b>
              <small class="stage-issue">{{ line.space ? `${line.space} · ` : "" }}{{ line.text }}</small>
            </div>
            <nav class="banner-links" aria-label="常用入口">
              <button v-for="link in quickLinks" :key="link.label" type="button" class="quick" @click="go(link.target)">
                <component :is="link.icon" />{{ link.label }}
              </button>
            </nav>
          </div>
        </section>

        <section class="kpis" aria-label="关键指标">
          <button v-for="card in kpis" :key="card.key" type="button" class="kpi" :title="card.hint" @click="go(card.target)">
            <span class="kpi-label"><component :is="card.icon" :class="`is-${card.tone}`" />{{ card.label }}</span>
            <span class="kpi-value"
              >{{ card.value }}<small>{{ card.unit }}</small></span
            >
            <span class="kpi-note" :class="`is-${card.tone}`">{{ card.note }}</span>
          </button>
        </section>

        <div class="tiles">
          <section class="tile tile-strategy" aria-label="策略持仓">
            <header class="tile-head">
              <h3>
                策略持仓<small>{{ strategies.length }}</small>
              </h3>
              <span class="tile-head__side">
                <template v-if="strategies.length > 1">
                  <a aria-label="上一个实例" @click="stepStrategy(-1)"><icon-left /></a>
                  <span>{{ Math.min(strategyIndex, strategies.length - 1) + 1 }} / {{ strategies.length }}</span>
                  <a aria-label="下一个实例" @click="stepStrategy(1)"><icon-right /></a>
                </template>
                <a @click="go(instancesLink())">运行实例 →</a>
              </span>
            </header>
            <div class="tile-body">
              <p v-if="!currentStrategy" class="tile-empty">
                <template v-if="strategyLoaded">
                  还没有策略实例 <a @click="go(instancesLink({ create: true }))">新建实例</a>
                </template>
                <template v-else-if="liveErrors.strategy">读取失败 · <a @click="manualRefresh">重试</a></template>
                <template v-else>读取中…</template>
              </p>
              <template v-else>
                <button type="button" class="strategy-head" @click="go(currentStrategy.link)">
                  <span class="dot" :class="`is-${currentStrategy.tone}`" />
                  <b class="ellipsis">{{ currentStrategy.name }}</b>
                  <span class="strategy-state" :class="`is-${currentStrategy.tone}`">{{ currentStrategy.state.label }}</span>
                  <span class="strategy-when" :title="currentStrategy.lastBarTitle">最近一期 {{ currentStrategy.lastBar }}</span>
                </button>
                <p v-if="!currentStrategy.holdings.length" class="tile-empty">
                  {{
                    !currentStrategy.enabled
                      ? "已停用，不再产出目标"
                      : currentStrategy.holdingsLoaded || !currentStrategy.holdingCount
                        ? "暂无目标"
                        : liveErrors.strategy
                          ? "目标读取失败"
                          : "读取中…"
                  }}
                </p>
                <div v-else class="weights">
                  <template v-for="item in currentStrategy.holdings" :key="item.id">
                    <span class="ellipsis" :title="item.id">{{ item.id }}</span>
                    <div class="meter">
                      <i :class="item.short ? 'is-short' : 'is-long'" :style="{ width: `${item.ratio * 100}%` }" />
                    </div>
                    <span class="num">{{ item.weight }}</span>
                  </template>
                  <template v-if="currentStrategy.cash">
                    <span class="muted">现金</span>
                    <div class="meter"><i class="is-idle" :style="{ width: `${currentStrategy.cash.ratio * 100}%` }" /></div>
                    <span class="num muted">{{ currentStrategy.cash.text }}</span>
                  </template>
                </div>
              </template>
            </div>
            <footer class="tile-foot">
              <a v-if="currentStrategy && currentStrategy.more" @click="go(currentStrategy.link)"
                >另有 {{ currentStrategy.more }} 个标的</a
              >
            </footer>
          </section>

          <section class="tile tile-attention" aria-label="需要处理">
            <header class="tile-head">
              <h3>
                需要处理<small v-if="attention.length" class="is-warn">{{ attention.length }}</small>
              </h3>
              <a @click="go(opsMonitorPath())">监控 →</a>
            </header>
            <div class="tile-body">
              <div v-if="!attention.length" class="all-clear">
                <span>{{ allClearText }}</span>
                <small v-if="updatedAt">最近检查 {{ updatedAt }}</small>
              </div>
              <button
                v-for="item in foldedAttention.shown"
                :key="item.key"
                type="button"
                class="line attention-line"
                :title="item.detail"
                @click="openAttention(item)"
              >
                <span class="dot" :class="`is-${item.tone}`" />
                <span class="ellipsis"
                  >{{ item.title }}<em v-if="item.detail"> · {{ item.detail }}</em></span
                >
                <span class="muted" :title="item.whenTitle">{{ item.when || item.source }}</span>
              </button>
            </div>
            <footer class="tile-foot">
              <a v-if="foldedAttention.hidden" @click="go(opsMonitorPath())">另有 {{ foldedAttention.hidden }} 项</a>
            </footer>
          </section>

          <section class="tile tile-third" aria-label="因子计算">
            <header class="tile-head">
              <h3>
                因子计算<small>{{ factors.length }}</small>
              </h3>
              <a @click="go(factorTasksPath({ tab: 'results' }))">计算结果 →</a>
            </header>
            <div class="tile-body">
              <p v-if="!factors.length" class="tile-empty">
                <template v-if="factorLoaded">当前空间没有计算任务</template>
                <template v-else-if="liveErrors.factor">读取失败 · <a @click="manualRefresh">重试</a></template>
                <template v-else>读取中…</template>
              </p>
              <div v-else class="factor-table">
                <div class="line line-head factor-cols"><span>任务</span><span>最近周期</span><span>进度</span></div>
                <button
                  v-for="row in foldedFactors.shown"
                  :key="row.taskId"
                  type="button"
                  class="line factor-cols"
                  :title="`${row.label}：${row.factors} 个因子`"
                  @click="go(row.path)"
                >
                  <span class="ellipsis"><span class="dot" :class="`is-${row.tone}`" />{{ row.label }}</span>
                  <span>{{ row.lastPeriod }}</span>
                  <span :class="{ 'is-warn': row.tone !== 'ok' }">{{ row.lag }}</span>
                </button>
              </div>
            </div>
            <footer class="tile-foot">
              <a v-if="foldedFactors.hidden" @click="go(factorTasksPath())">另有 {{ foldedFactors.hidden }} 项</a>
            </footer>
          </section>

          <section class="tile tile-third" aria-label="数据新鲜度">
            <header class="tile-head">
              <h3>
                数据新鲜度<small>{{ freshness.length }}</small>
              </h3>
              <a @click="go(collectorTasksPath({ tab: 'results' }))">采集结果 →</a>
            </header>
            <div class="tile-body">
              <p v-if="monitorError" class="tile-empty">监控数据暂不可用</p>
              <p v-else-if="!freshness.length" class="tile-empty">
                {{ overview ? "暂无数据链路观测" : "读取中…" }}
              </p>
              <p v-else-if="!foldedFreshness.shown.length" class="tile-empty">没有需要关注的数据链路</p>
              <template v-else>
                <button
                  v-for="row in foldedFreshness.shown"
                  :key="row.key"
                  type="button"
                  class="line fresh-cols"
                  :title="row.reason || `${row.stage} · ${row.name} ${row.freq}`"
                  @click="go(row.path)"
                >
                  <span class="ellipsis"
                    ><span class="dot" :class="`is-${row.tone}`" /><span class="muted">{{ row.stage }} · </span>{{ row.name
                    }}<em v-if="row.freq"> · {{ row.freq }}</em></span
                  >
                  <span :class="{ 'is-warn': row.tone === 'warn', 'is-bad': row.tone === 'bad' }">{{ row.lag }}</span>
                </button>
              </template>
            </div>
            <footer class="tile-foot">
              <a v-if="foldedFreshness.hidden" @click="go(opsMonitorPath())">另有 {{ foldedFreshness.hidden }} 项</a>
            </footer>
          </section>

          <section class="tile tile-third" aria-label="主机工作台">
            <header class="tile-head">
              <h3>
                主机工作台<small>{{ hosts.length }}</small>
              </h3>
              <a @click="go(opsHostsPath({ tab: 'monitor' }))">全部主机 →</a>
            </header>
            <div class="tile-body">
              <p v-if="monitorError" class="tile-empty">监控数据暂不可用</p>
              <p v-else-if="!hosts.length" class="tile-empty">
                {{ overview ? "没有上报的主机" : "读取中…" }}
              </p>
              <p v-else-if="!foldedHosts.shown.length" class="tile-empty">没有需要关注的主机</p>
              <template v-else>
                <div class="line line-head host-cols"><span>主机</span><span>CPU</span><span>内存</span><span>磁盘</span></div>
                <button
                  v-for="row in foldedHosts.shown"
                  :key="row.key"
                  type="button"
                  class="line host-cols"
                  @click="go(row.path)"
                >
                  <span class="ellipsis" :title="row.name"><span class="dot" :class="`is-${row.tone}`" />{{ row.name }}</span>
                  <span>{{ row.cpu }}</span>
                  <span>{{ row.memory }}</span>
                  <span>{{ row.disk }}</span>
                </button>
              </template>
            </div>
            <footer class="tile-foot">
              <a v-if="foldedHosts.hidden" @click="go(opsHostsPath({ tab: 'monitor' }))">另有 {{ foldedHosts.hidden }} 台</a>
            </footer>
          </section>

          <section class="tile tile-wide" aria-label="最近动态">
            <header class="tile-head">
              <h3>最近动态</h3>
              <a @click="go(opsLogsPath('events'))">日志中心 →</a>
            </header>
            <div class="tile-body activity-body">
              <p v-if="!activity.length" class="tile-empty">
                <template v-if="activityLoaded">暂无动态</template>
                <template v-else-if="liveErrors.activity">读取失败 · <a @click="manualRefresh">重试</a></template>
                <template v-else>读取中…</template>
              </p>
              <button
                v-for="row in activity"
                :key="row.key"
                type="button"
                class="line activity-line"
                :title="row.title"
                @click="go(opsLogsPath('events'))"
              >
                <span class="muted" :title="row.whenTitle">{{ row.when }}</span>
                <span class="ellipsis">{{ row.title }}</span>
              </button>
            </div>
          </section>
        </div>

        <footer class="inventory" aria-label="资产">
          <a v-for="item in inventory" :key="item.label" @click="go(item.path)"
            >{{ item.label }} <b>{{ fmt(item.value) }}</b></a
          >
        </footer>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from "vue";
import { useRouter } from "vue-router";
import { logCenterApi, type LogRow } from "@/api/logcenter";
import { keyEventsLogsQL } from "@/components/key-events/key-events";
import { serverNow } from "@/api/http";
import { GetTaskList } from "@/api/collector";
import { getCollectorStatus, listHistorySeeds, type HistorySeed } from "@/api/collector/runtime-status";
import { SEED_STAGE_TITLES, seedSummary, seedSummaryText } from "@/views/collector/runtime-status/runtime-status-model";
import { listAllFactorTasks } from "@/api/factor";
import type { FactorTaskInfo } from "@/api/factor/types";
import { monitorApi, type HealthOverview } from "@/api/monitor";
import { listAllDatasets, listDataSources } from "@/api/storage/metadata";
import { listAllInstances, listStrategyTargets } from "@/api/strategy";
import type { StrategyInstance, StrategyTargetSnapshot } from "@/api/strategy/types";
import {
  getPortfolioPerformance,
  listAllLogicalAccounts,
  listTradingAccounts,
  type GetPortfolioPerformanceRsp
} from "@/api/trade";
import { toAccountEnvironment } from "@/components/trade-confirm/environment";
import { equityCard, equityScope, type EquityScope } from "./equity-model";
import { usePolling } from "@/hooks/usePolling";
import { isSystemSpace, useSpaceStore } from "@/store/modules/space";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { datasetMatchesAttribution, isFactorResultDataset } from "@/views/data/shared/module-attribution";
import { alertHref } from "@/views/ops/monitor/health-display";
import { verdict } from "@/views/ops/monitor/monitor-model";
import {
  collectorTasksPath,
  dataSourcesPath,
  factorDefinitionsPath,
  factorTasksPath,
  opsHostsPath,
  opsLogsPath,
  opsMonitorPath,
  settingsSpacesPath,
  strategyTasksPath,
  tradingAccountsPath
} from "@/router/links";
import { instancesLink, replayLink } from "@/views/strategy/links";
import {
  TILE_LIMITS,
  activityRows,
  attentionItems,
  factorRows,
  fold,
  freshnessRows,
  hostRows,
  kpiCards,
  scopeOverviewToSpace,
  strategyRows,
  systemStage,
  type HomeTarget
} from "./home-model";
import { formatInstant } from "@/utils/time-zone";
import { useDisplayZone } from "@/hooks/useDisplayZone";

const router = useRouter();
const spaceStore = useSpaceStore();
const selectedSpaceId = computed(() => spaceStore.selectedSpaceId);
// 空间磁贴（因子、策略、数据新鲜度、动态）按当前空间的时区；告警、主机等全局部分按 UTC
const displayZone = useDisplayZone();

const nowMs = ref(Date.now());
const updatedAt = ref("");
const refreshing = ref(false);

// 空间范围的资产数量：切空间时整体重读，旧空间晚到的响应由 spaceLoadGate 丢弃。
const counts = reactive<Record<string, number | null>>({
  sources: null,
  rules: null,
  datasets: null,
  factorTasks: null,
  factors: null,
  instances: null,
  accounts: null,
  nodes: null
});
const spaceLoadGate = createLatestRequestGuard();

// 实时部分：监控概览、计算任务、策略实例与目标、最近动态，定时刷新。
const overview = ref<HealthOverview>();
const monitorError = ref("");
const factorTasks = ref<FactorTaskInfo[]>([]);
const factorLoaded = ref(false);
const instances = ref<StrategyInstance[]>([]);
const targets = ref<Record<string, StrategyTargetSnapshot>>({});
const strategyLoaded = ref(false);
const activityItems = ref<LogRow[]>([]);
const activityLoaded = ref(false);
// 监控以外各路读取的失败原因：读不到的部分不能显示成正常，也不能刷新“更新于”。
const liveErrors = reactive({ factor: "", strategy: "", activity: "", equity: "" });
// 组合权益：当前空间一个环境的合计，与近 1 天收益
const equity = ref<EquityScope | null>(null);
const equityPerformance = ref<GetPortfolioPerformanceRsp | null>(null);
const equityLoaded = ref(false);
const failedCount = computed(() => Object.values(liveErrors).filter(Boolean).length);
const liveLoadGate = createLatestRequestGuard();
const equityLoadGate = createLatestRequestGuard();
// 各空间的历史补齐记录：单次轻量查询全部空间，读不到时不显示这一行，不影响首页其他内容。
const seedsBySpace = ref<Record<string, HistorySeed[]>>({});
const seedLines = computed(() =>
  Object.entries(seedsBySpace.value).flatMap(([spaceId, seeds]) => {
    const summary = seedSummary(seeds);
    return summary
      ? [{ spaceId, space: spaceLabel(spaceId), title: SEED_STAGE_TITLES[summary.stage], text: seedSummaryText(summary) }]
      : [];
  })
);

const factors = computed(() => factorRows(factorTasks.value, selectedSpaceId.value || "", nowMs.value, displayZone.value));
const strategies = computed(() => strategyRows(instances.value, targets.value, nowMs.value, displayZone.value));
// 监控概览取的是全部空间：告警、主机、组件看全局，数据新鲜度只看当前空间。Monitor 报错时不沿用旧快照。
const freshness = computed(() =>
  monitorError.value ? [] : freshnessRows(scopeOverviewToSpace(overview.value, selectedSpaceId.value || ""), nowMs.value)
);
const hosts = computed(() => (monitorError.value ? [] : hostRows(overview.value?.hosts || [])));
// 新鲜度和主机两格只列需要关注的行（classify 判断，已停用、不检查的不占位）：首页只回答“有没有问题、去哪处理”
const foldedFreshness = computed(() =>
  fold(
    freshness.value.filter(row => row.attention),
    TILE_LIMITS.freshness
  )
);
const foldedFactors = computed(() => fold(factors.value, TILE_LIMITS.factors));
const foldedHosts = computed(() =>
  fold(
    hosts.value.filter(row => row.attention),
    TILE_LIMITS.hosts
  )
);
const foldedAttention = computed(() => fold(attention.value, TILE_LIMITS.attention));
const activity = computed(() => activityRows(activityItems.value, nowMs.value, displayZone.value).slice(0, TILE_LIMITS.activity));
const attention = computed(() =>
  attentionItems({
    alerts: monitorError.value ? [] : overview.value?.alerts || [],
    strategy: { instances: instances.value },
    nowMs: nowMs.value,
    alertTarget: alert => alertHref(alert).replace(/^#/, ""),
    spaceLabel
  })
);
// 顶部结论与监控页同一个函数：依据 Monitor 概览，另计策略待办与监控以外的读取失败。
const status = computed(() => {
  const pending = attention.value.filter(item => item.source === "策略");
  return verdict({
    overview: overview.value,
    loaded: Boolean(overview.value),
    error: monitorError.value,
    nowMs: nowMs.value,
    pending: { count: pending.length, bad: pending.some(item => item.tone === "bad") },
    failed: failedCount.value
  });
});
const stage = computed(() => (monitorError.value ? undefined : systemStage(overview.value, instances.value)));
// 没有告警与策略待办时这一格的说明：别的格子读取失败、或监控有需要关注的项时不能写“一切正常”
const allClearText = computed(() => {
  if (monitorError.value) return "监控数据暂不可用";
  if (!overview.value) return "读取中…";
  if (failedCount.value) return `监控没有告警，另有 ${failedCount.value} 项读取失败`;
  return status.value.tone === "ok" ? "一切正常" : "没有告警与策略待办";
});
const kpis = computed(() =>
  kpiCards({
    strategies: strategies.value,
    strategyLoaded: strategyLoaded.value,
    equity: equityCard({
      loaded: equityLoaded.value,
      error: liveErrors.equity,
      scope: equity.value,
      performance: equityPerformance.value
    }),
    factors: factors.value,
    factorLoaded: factorLoaded.value,
    freshness: freshness.value,
    alerts: overview.value ? overview.value.alerts || [] : undefined,
    monitorError: monitorError.value,
    nowMs: nowMs.value,
    zone: displayZone.value
  })
);

// 策略磁贴一次只显示一个实例，多个实例左右切换，磁贴高度不变。
const strategyIndex = ref(0);
const currentStrategy = computed(() => strategies.value[Math.min(strategyIndex.value, Math.max(0, strategies.value.length - 1))]);
function stepStrategy(delta: number) {
  const total = strategies.value.length;
  if (total <= 1) return;
  strategyIndex.value = (strategyIndex.value + delta + total) % total;
  const instanceId = currentStrategy.value?.instanceId;
  void loadCurrentTarget().then(
    () => (liveErrors.strategy = ""),
    error => {
      if (currentStrategy.value?.instanceId === instanceId) liveErrors.strategy = errorText(error);
    }
  );
}

const quickLinks: { label: string; icon: string; target: HomeTarget }[] = [
  { label: "采集结果", icon: "icon-bar-chart", target: collectorTasksPath({ tab: "results" }) },
  { label: "因子结果", icon: "icon-experiment", target: factorTasksPath({ tab: "results" }) },
  { label: "策略实例", icon: "icon-compass", target: instancesLink() },
  { label: "策略回放", icon: "icon-history", target: replayLink() },
  { label: "交易账户", icon: "icon-safe", target: tradingAccountsPath("paper") },
  { label: "监控告警", icon: "icon-notification", target: opsMonitorPath() }
];

const inventory = computed(() => [
  { label: "数据源", value: counts.sources, path: dataSourcesPath() },
  { label: "采集任务", value: counts.rules, path: collectorTasksPath({ tab: "tasks" }) },
  { label: "采集结果", value: counts.datasets, path: collectorTasksPath({ tab: "results" }) },
  { label: "因子", value: counts.factors, path: factorDefinitionsPath() },
  { label: "计算任务", value: counts.factorTasks, path: factorTasksPath() },
  { label: "策略实例", value: counts.instances, path: strategyTasksPath() },
  { label: "执行账户", value: counts.accounts, path: tradingAccountsPath("paper", { list: "execution" }) },
  { label: "云函数", value: counts.nodes, path: collectorTasksPath({ tab: "status" }) }
]);

function fmt(value: number | null | undefined) {
  return value === null || value === undefined ? "—" : String(value);
}

function go(target: HomeTarget) {
  void router.push(target);
}

/** 待处理项属于别的空间时（例如别的空间的数据集告警），先切到那个空间再打开。 */
function openAttention(item: { target: HomeTarget; spaceId?: string }) {
  if (item.spaceId && item.spaceId !== selectedSpaceId.value) spaceStore.setSelectedSpace(item.spaceId);
  go(item.target);
}

/** 告警所属空间的显示名：当前空间不加前缀，系统内部空间写“系统”。 */
function spaceLabel(spaceId: string): string {
  if (!spaceId || spaceId === selectedSpaceId.value) return "";
  if (isSystemSpace(spaceId)) return "系统";
  return (spaceStore.spaces || []).find(item => item.space_id === spaceId)?.name || spaceId;
}

/** 推进页面时钟；只有这一轮全部读到时才更新“更新于”，部分失败时保留上一次成功的时间。 */
function stamp(allOk: boolean) {
  nowMs.value = Date.now();
  // 页面整体的更新时间属于全局部分，按 UTC
  if (allOk) updatedAt.value = formatInstant(nowMs.value, "UTC", "clock");
}

function errorText(error: unknown): string {
  return error instanceof Error && error.message ? error.message : String(error);
}

/** 空间范围：资产数量。单项失败不影响其它项。 */
async function loadSpaceScoped() {
  const token = spaceLoadGate.begin();
  const spaceId = selectedSpaceId.value;
  if (!spaceId) return;
  const isCurrent = () => token.isLatest();
  const page = { page: 1, size: 1 };
  await Promise.allSettled([
    listAllDatasets(spaceId).then(datasets => {
      if (!isCurrent()) return;
      counts.datasets = datasets.filter(
        item =>
          !isFactorResultDataset(item) &&
          datasetMatchesAttribution(item, {
            ownerModules: ["collector"],
            datasetRoles: ["raw_collection", "kline_resample_result"],
            includeUnowned: true
          })
      ).length;
    }),
    listDataSources({ space_id: spaceId, page }).then(rsp => {
      if (isCurrent()) counts.sources = Number(rsp.page_result?.total ?? rsp.data_sources?.length ?? 0);
    }),
    GetTaskList({ space_id: spaceId, page: { page: 1, size: 1 } }).then(rsp => {
      if (isCurrent()) counts.rules = Number(rsp.page_result?.total) || rsp.tasks?.length || 0;
    }),
    listTradingAccounts({ page: { page: 1, size: 1 } }).then(rsp => {
      if (isCurrent()) counts.accounts = Number(rsp.page_result?.total ?? rsp.accounts?.length ?? 0);
    }),
    // 云函数个数取采集计划里由 SCF 执行的函数（推送与本地执行端不算）
    getCollectorStatus(spaceId).then(rsp => {
      if (isCurrent()) counts.nodes = (rsp.functions || []).filter(item => (item.executor || "scf") === "scf").length;
    })
  ]);
}

/** 最近动态查最近 7 天：与日志中心保存关键事件的时长一致，更早的已经删掉了。 */
const ACTIVITY_WINDOW_MS = 7 * 24 * 60 * 60 * 1000;

/**
 * 实时部分：监控概览、计算任务、策略实例与最新目标、最近动态。
 * 动态多取一些（30 条）：“新增 0、移除 0”的无变化事件会被过滤掉，仍要凑满磁贴的固定条数。
 */
async function loadLive() {
  const token = liveLoadGate.begin();
  const spaceId = selectedSpaceId.value;
  if (!spaceId) return;
  const isCurrent = () => token.isLatest();
  await Promise.allSettled([
    // 不带空间：首页的健康结论要和监控页一致，别的空间断了数据也要看得到
    // 首页每路读取的失败都写在页面上，后台读取一律不弹全局提示
    monitorApi
      .getOverview({})
      .then(result => {
        if (!isCurrent()) return;
        overview.value = result.overview;
        monitorError.value = result.overview ? "" : "Monitor 未返回健康概览";
      })
      .catch(error => {
        if (isCurrent()) monitorError.value = error instanceof Error ? error.message : String(error);
      }),
    listAllFactorTasks()
      .then(tasks => {
        if (!isCurrent()) return;
        factorTasks.value = tasks;
        const own = factorTasks.value.filter(item => item.factor_task.space_id === spaceId);
        counts.factorTasks = own.length;
        counts.factors = own.reduce((total, item) => total + (item.members ?? []).filter(m => m.status === "enabled").length, 0);
        factorLoaded.value = true;
        liveErrors.factor = "";
      })
      .catch(error => {
        if (isCurrent()) liveErrors.factor = errorText(error);
      }),
    loadSeeds(isCurrent).catch(() => undefined),
    loadStrategies(isCurrent)
      .then(() => {
        if (isCurrent()) liveErrors.strategy = "";
      })
      .catch(error => {
        if (isCurrent()) liveErrors.strategy = errorText(error);
      }),
    loadActivity(spaceId, isCurrent)
      .then(() => {
        if (!isCurrent()) return;
        activityLoaded.value = true;
        liveErrors.activity = "";
      })
      .catch(error => {
        if (isCurrent()) liveErrors.activity = errorText(error);
      })
  ]);
  if (isCurrent()) stamp(!monitorError.value && failedCount.value === 0);
}

/**
 * 最近动态：查日志中心里这个空间的全部关键事件（只保存 7 天），与点进去的“关键事件 › 当前空间”同一个条件，
 * 这样以后别的模块往空间里写关键事件时首页不会静默漏掉。终点按服务端时钟算（浏览器时钟慢几秒会截掉刚写出的事件）。
 */
async function loadActivity(spaceId: string, isCurrent: () => boolean) {
  const endMs = serverNow() ?? Date.now();
  const rsp = await logCenterApi.query({
    start_at: String(endMs - ACTIVITY_WINDOW_MS),
    end_at: String(endMs),
    logsql: keyEventsLogsQL([], { spaceId }),
    limit: 30,
    order: "desc"
  });
  if (isCurrent()) activityItems.value = rsp.rows ?? [];
}

async function loadSeeds(isCurrent: () => boolean) {
  // ListHistorySeeds 在服务目录里是 global：管理台不注入空间头，请求体 space_id 为空即查全部空间。
  const rsp = await listHistorySeeds({ only_running: true });
  if (!isCurrent()) return;
  const next: Record<string, HistorySeed[]> = {};
  for (const seed of rsp.seeds || []) {
    const spaceId = seed.space_id || selectedSpaceId.value;
    if (!spaceId) continue;
    (next[spaceId] ??= []).push(seed);
  }
  seedsBySpace.value = next;
}

async function loadStrategies(isCurrent: () => boolean) {
  const all = await listAllInstances();
  if (!isCurrent()) return;
  instances.value = all;
  counts.instances = all.length;
  strategyLoaded.value = true;
  await loadCurrentTarget();
}

/** 目标明细只读磁贴正在显示的那个实例；目标是否有效、最近一期由实例列表带出，不逐个读。 */
async function loadCurrentTarget() {
  const current = currentStrategy.value;
  if (!current?.enabled) return;
  const snapshot = await listStrategyTargets(current.instanceId);
  targets.value = { ...targets.value, [current.instanceId]: snapshot };
}

/** 组合权益与近 1 天收益：后端每次都要把净值重算一遍，每 5 分钟读一次，不跟 30 秒的轮询。 */
async function loadEquity() {
  const token = equityLoadGate.begin();
  try {
    const scope = equityScope(await listAllLogicalAccounts());
    if (!token.isLatest()) return;
    equity.value = scope;
    equityLoaded.value = true;
    if (!scope) {
      liveErrors.equity = "";
      return;
    }
    // 权益已经是新的，只有收益没读到时清掉旧收益
    const performance = await getPortfolioPerformance({
      environment: toAccountEnvironment(scope.env),
      settlement_asset: scope.asset
    }).catch(error => {
      if (token.isLatest()) equityPerformance.value = null;
      throw error;
    });
    if (!token.isLatest()) return;
    equityPerformance.value = performance;
    liveErrors.equity = "";
  } catch (error) {
    if (token.isLatest()) liveErrors.equity = errorText(error);
  }
}

async function manualRefresh() {
  refreshing.value = true;
  try {
    await Promise.all([loadSpaceScoped(), loadLive(), loadEquity()]);
  } finally {
    refreshing.value = false;
  }
}

usePolling(
  () => {
    // 权益读取失败过就跟着这一轮补读，不等 5 分钟
    if (liveErrors.equity) void loadEquity();
    return loadLive();
  },
  30_000,
  () => Boolean(selectedSpaceId.value)
);
usePolling(loadEquity, 5 * 60_000, () => Boolean(selectedSpaceId.value));
onMounted(() => {
  if (!selectedSpaceId.value) return;
  void loadSpaceScoped();
  void loadLive();
  void loadEquity();
});
onBeforeUnmount(() => {
  spaceLoadGate.invalidate();
  liveLoadGate.invalidate();
  equityLoadGate.invalidate();
});
</script>

<style lang="scss" scoped>
// 状态色：正常绿、需关注橙、异常红、无观测灰；界面不用细线装饰，层次靠底色与留白。
.is-ok {
  --tone: rgb(var(--green-6));
  --tone-bg: rgb(var(--green-1));
}

.is-warn {
  --tone: rgb(var(--orange-6));
  --tone-bg: rgb(var(--orange-1));
}

.is-bad {
  --tone: rgb(var(--red-6));
  --tone-bg: rgb(var(--red-1));
}

.is-idle {
  --tone: var(--color-text-3);
  --tone-bg: var(--color-fill-2);
}

.home {
  display: grid;
  gap: var(--moox-space-3);
  font-variant-numeric: tabular-nums;
}

a {
  color: rgb(var(--primary-6));
  cursor: pointer;
}

.muted {
  color: var(--color-text-3);
}

.ellipsis {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.num {
  text-align: right;
}

.dot {
  display: inline-block;
  flex: none;
  width: 7px;
  height: 7px;
  margin-right: 6px;
  border-radius: 50%;
  background: var(--tone, var(--color-text-4));
  vertical-align: 1px;
}

.meter {
  height: 6px;
  overflow: hidden;
  border-radius: 3px;
  background: var(--color-fill-2);
}

.meter i {
  display: block;
  height: 100%;
  border-radius: 3px;
  background: var(--tone, var(--color-text-4));
}

.meter .is-long {
  background: rgb(var(--moox-up));
}

.meter .is-short {
  background: rgb(var(--moox-down));
}

.home-empty {
  max-width: 560px;
  padding: var(--moox-space-6) 0;
}

.home-empty h2 {
  margin: 0 0 var(--moox-space-2);
  font-size: 18px;
}

.home-empty p {
  margin: 0 0 var(--moox-space-4);
  color: var(--color-text-2);
}

/* Banner：浅底色整块，状态用文字颜色表达，不画边框与色条 */
.banner {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--moox-space-4);
  padding: var(--moox-space-4);
  border-radius: 8px;
  background: var(--color-fill-1);
}

.banner-main {
  display: flex;
  min-width: 0;
  flex-direction: column;
  gap: var(--moox-space-2);
}

.banner-status {
  display: flex;
  align-items: center;
  gap: 10px;
}

.banner-status h2 {
  margin: 0;
  font-size: 22px;
  font-weight: 600;
}

.banner-time {
  color: var(--color-text-3);
  font-size: 12px;
}

.banner-stage {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 10px;
  font-size: 13px;
  color: var(--color-text-2);
}

.banner-stage b {
  color: var(--color-text-1);
  font-weight: 600;
}

.stage-dot {
  width: 9px;
  height: 9px;
  border-radius: 50%;
  background: var(--color-neutral-5);
}

.stage-dot.is-red {
  background: rgb(var(--danger-6));
}

.stage-dot.is-cyan {
  background: rgb(var(--cyan-6));
}

.stage-dot.is-orange {
  background: rgb(var(--orange-6));
}

.stage-dot.is-yellow {
  background: rgb(var(--warning-6));
}

.stage-dot.is-blue {
  background: rgb(var(--primary-6));
}

.stage-dot.is-green {
  background: rgb(var(--success-6));
}

.stage-issue {
  color: var(--color-text-3);
}

.banner-links {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 2px;
}

.quick {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 28px;
  padding: 0 12px;
  border: 0;
  border-radius: 6px;
  background: var(--color-bg-2);
  color: var(--color-text-2);
  font-size: 12px;
  cursor: pointer;
}

.quick:hover {
  color: rgb(var(--primary-6));
}

.refresh.is-busy {
  pointer-events: none;
  opacity: 0.5;
}

/* 指标卡：固定高度，图标只做小号线条，状态色只落在图标与说明文字 */
.kpis {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: var(--moox-space-3);
}

.kpi {
  display: flex;
  height: 84px;
  flex-direction: column;
  justify-content: space-between;
  padding: 12px 14px;
  border: 0;
  border-radius: 8px;
  background: var(--color-bg-2);
  box-shadow: 0 0 0 1px var(--color-neutral-3);
  color: inherit;
  text-align: left;
  cursor: pointer;
}

.kpi:hover {
  background: var(--color-fill-1);
}

.kpi-label {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: var(--color-text-2);
  font-size: 12px;
}

.kpi-label svg {
  font-size: 16px;
  color: var(--tone);
}

.kpi-value {
  font-size: 22px;
  font-weight: 600;
  line-height: 1.1;
}

.kpi-value small {
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
}

.kpi-note {
  overflow: hidden;
  color: var(--color-text-3);
  font-size: 12px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.kpi-note.is-warn,
.kpi-note.is-bad {
  color: var(--tone);
}

/* 磁贴：12 栅格，每个磁贴固定高度；超出内容折叠成“另有 N 项”，不撑高 */
.tiles {
  display: grid;
  grid-template-columns: repeat(12, minmax(0, 1fr));
  gap: var(--moox-space-3);
}

.tile {
  display: flex;
  min-width: 0;
  flex-direction: column;
  overflow: hidden;
  border-radius: 8px;
  background: var(--color-bg-2);
  box-shadow: 0 0 0 1px var(--color-neutral-3);
}

.tile-strategy {
  grid-column: span 7;
  height: 232px;
}

.tile-attention {
  grid-column: span 5;
  height: 232px;
}

.tile-third {
  grid-column: span 4;
  height: 188px;
}

.tile-wide {
  grid-column: span 12;
  height: 136px;
}

.tile-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  padding: 12px 14px 4px;
  font-size: 12px;
}

.tile-head h3 {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
}

.tile-head h3 small {
  margin-left: 6px;
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
}

.tile-head h3 small.is-warn {
  color: var(--tone);
  font-weight: 600;
}

.tile-head__side {
  display: inline-flex;
  align-items: baseline;
  gap: 8px;
  color: var(--color-text-3);
}

.tile-body {
  flex: 1;
  min-height: 0;
  padding: 2px 14px;
  overflow: hidden;
}

.tile-foot {
  height: 28px;
  padding: 6px 14px 0;
  font-size: 12px;
}

.tile-empty {
  margin: 8px 0;
  color: var(--color-text-3);
  font-size: 13px;
}

/* 行：固定行高，整行可点；悬停只换底色 */
.line {
  display: grid;
  // 表头行是 div、数据行是 button（浏览器默认 border-box），统一后表头不会比数据行宽出 12px、列错开
  box-sizing: border-box;
  width: calc(100% + 12px);
  height: 28px;
  align-items: center;
  gap: 8px;
  margin: 0 -6px;
  padding: 0 6px;
  border: 0;
  border-radius: 4px;
  background: transparent;
  color: inherit;
  font: inherit;
  font-size: 13px;
  text-align: left;
}

button.line {
  cursor: pointer;
}

button.line:hover {
  background: var(--color-fill-1);
}

.line em {
  color: var(--color-text-3);
  font-style: normal;
}

.line-head {
  color: var(--color-text-3);
  font-size: 12px;
}

.is-warn.num,
.line .is-warn {
  color: var(--tone);
}

.line .is-bad {
  color: var(--tone);
}

.strategy-head {
  display: flex;
  width: calc(100% + 12px);
  height: 28px;
  align-items: center;
  gap: 4px;
  margin: 0 -6px 6px;
  padding: 0 6px;
  border: 0;
  border-radius: 4px;
  background: transparent;
  color: inherit;
  font: inherit;
  font-size: 13px;
  text-align: left;
  cursor: pointer;
}

.strategy-head:hover {
  background: var(--color-fill-1);
}

.strategy-head b {
  min-width: 0;
  font-weight: 600;
}

.strategy-state {
  margin-left: 6px;
  color: var(--tone);
  font-size: 12px;
}

.strategy-when {
  margin-left: auto;
  color: var(--color-text-3);
  font-size: 12px;
  white-space: nowrap;
}

.weights {
  display: grid;
  grid-template-columns: 96px minmax(0, 1fr) 52px;
  align-items: center;
  gap: 8px 10px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}

.attention-line {
  grid-template-columns: minmax(0, 1fr) auto;
}

.attention-line > .dot {
  display: none;
}

.all-clear {
  display: flex;
  height: 100%;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 6px;
  color: var(--color-text-2);
  font-size: 13px;
}

.all-clear small {
  color: var(--color-text-3);
}

/*
 * 时间、时长列不写死宽度：跨天的“12-05 20:50 UTC+8”、“落后 23 小时 59 分”比当天的“13:20 UTC”宽得多，
 * 写死的列宽放不下时会折行或压到相邻的文字。
 * 因子表的表头与各行共用外层网格的列（subgrid），最近周期、进度两列按各行里最宽的内容定宽，任务名让出空间。
 */
.factor-table {
  display: grid;
  grid-template-columns: minmax(0, 1fr) max-content max-content;
  column-gap: 8px;
}

.factor-cols {
  grid-column: 1 / -1;
  grid-template-columns: subgrid;
}

// 等待时长列至少容下整段文字，平时仍是 92px
.fresh-cols {
  grid-template-columns: minmax(0, 1fr) minmax(max-content, 92px);
}

.fresh-cols > :last-child {
  text-align: right;
}

.host-cols {
  grid-template-columns: minmax(0, 1fr) 38px 38px 38px;
}

.activity-body {
  display: grid;
  grid-auto-flow: column;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  grid-template-rows: repeat(3, 28px);
  gap: 0 32px;
  align-content: start;
}

// 时间列至少容下整段时间；120px 放得下跨天的“12-05 20:50 UTC+8”，各行标题对齐
.activity-line {
  grid-template-columns: minmax(max-content, 120px) minmax(0, 1fr);
  font-size: 12px;
}

.inventory {
  display: flex;
  flex-wrap: wrap;
  gap: 6px 22px;
  font-size: 12px;
}

.inventory a {
  color: var(--color-text-3);
}

.inventory a:hover {
  color: rgb(var(--primary-6));
}

.inventory b {
  margin-left: 2px;
  color: var(--color-text-1);
  font-weight: 600;
}

@media (max-width: 1100px) {
  .banner {
    grid-template-columns: minmax(0, 1fr);
  }

  .kpis {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .tile-strategy,
  .tile-attention,
  .tile-third {
    grid-column: span 12;
  }

  .activity-body {
    grid-auto-flow: row;
    grid-template-columns: minmax(0, 1fr);
    grid-template-rows: none;
  }

  .tile-wide {
    height: auto;
    min-height: 136px;
  }
}

@media (max-width: 640px) {
  .kpis {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
