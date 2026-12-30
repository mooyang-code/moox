<template>
  <div class="moox-page">
    <div class="moox-inner">
      <div class="page-head">
        <div>
          <a-button type="text" @click="goBackOr(router, instancesLink())"
            ><template #icon><icon-left /></template>返回</a-button
          >
          <h2>{{ detail.strategy?.name || detail.instance?.strategy_name || detail.instance?.strategy_id || "策略实例" }}</h2>
          <span class="mono">{{ detail.instance?.instance_id || instanceId }}</span>
          <span v-if="readAt" class="muted"> · 状态读取 {{ readAt }}</span>
        </div>
        <div class="page-actions">
          <a-switch v-model="autoRefresh" size="small" aria-label="自动刷新" /><span class="muted" aria-hidden="true"
            >自动刷新</span
          ><a-tooltip
            :content="
              reviewEligibility.eligible
                ? '按当前会话固化的 DSL 回放确认下单以来区间并对比组合实际净值'
                : reviewEligibility.reason
            "
          >
            <a-button :disabled="!reviewEligibility.eligible" @click="reviewVisible = true">实例复核</a-button> </a-tooltip
          ><a-button :disabled="!detail.instance" @click="openReplay">回放</a-button
          ><a-button :loading="refreshing" aria-label="刷新实例详情" @click="refreshDetail"
            ><template #icon><icon-refresh /></template>刷新</a-button
          >
        </div>
      </div>
      <a-alert v-if="detail.detailError" type="error" show-icon class="top-alert"
        >详情加载失败：{{ detail.detailError
        }}<template #action><a-button size="small" @click="refreshDetail">重试</a-button></template></a-alert
      >
      <a-alert v-if="logicalAccountError" type="warning" show-icon class="top-alert">
        组合账户读取失败：{{ logicalAccountError }}。账户是否暂停、能否执行目标暂时无法确认。
        <template #action><a-button size="small" @click="reloadLogicalAccount">重试</a-button></template>
      </a-alert>
      <a-alert v-if="detail.instance?.missing_factor_tasks?.length" type="warning" show-icon class="top-alert">
        引用的计算任务
        {{ detail.instance.missing_factor_tasks.join("、") }} 已不存在，删除实例即可清理（到运行实例列表删除）；启用会失败。
      </a-alert>
      <a-alert v-if="logicalAccount?.automation_state === 'PAUSED'" type="warning" show-icon class="top-alert">
        组合账户已暂停，目标不会执行，需要到组合账户恢复自动执行。
        <template #action>
          <a-button
            size="small"
            @click="
              logicalAccount?.logical_account_id &&
              router.push({ path: tradingAccountDetailPath(logicalAccount.logical_account_id) })
            "
            >去恢复</a-button
          >
        </template>
      </a-alert>
      <template v-if="detail.instance">
        <a-descriptions :column="{ xs: 1, md: 2, xl: 3 }" bordered size="small" class="summary">
          <a-descriptions-item label="实例状态"
            ><StatusBadge
              :enabled="detail.instance.enabled"
              :uncertain="controlUncertain"
              :health="detail.instance.health"
              :trial="isTrialInstance(detail.instance)"
              :pending-seed="Boolean(detail.instance.pending_reason)"
          /></a-descriptions-item>
          <a-descriptions-item label="模式"
            ><a-tag :color="detail.instance.logical_account_id ? 'orange' : 'blue'">{{
              detail.instance.logical_account_id ? "交易模式" : "仅计算"
            }}</a-tag></a-descriptions-item
          >
          <a-descriptions-item label="策略定义"
            >{{ detail.strategy?.name || detail.instance.strategy_name || definitionHint }} ·
            <span class="mono">{{ detail.instance.strategy_id }}</span>
            <div v-if="versionText" class="version-note">{{ versionText }}</div></a-descriptions-item
          >
          <a-descriptions-item label="计算任务"><FactorTaskLinks :tasks="detail.instance.factor_tasks" /></a-descriptions-item>
          <a-descriptions-item label="运行会话"
            ><span class="mono">{{ detail.instance.session_id || "无当前会话" }}</span></a-descriptions-item
          >
          <a-descriptions-item label="组合账户"
            ><a-link
              v-if="detail.instance.logical_account_id"
              @click="router.push({ path: tradingAccountDetailPath(detail.instance.logical_account_id) })"
              >{{ logicalAccount?.name || detail.instance.logical_account_id }}</a-link
            ><span v-else>未关联账户</span></a-descriptions-item
          >
        </a-descriptions>
        <OperationPanel
          :instance-id="instanceId"
          :enabled="detail.instance.enabled"
          :uncertain="controlUncertain"
          :logical-account-id="detail.instance.logical_account_id"
          :factor-tasks="detail.instance.factor_tasks"
          :enabled-before="Boolean(detail.instance.bar)"
          @started="handleControlStarted"
          @changed="reconcileControl"
          @failed="handleControlFailed"
        />
        <TrialPanel
          v-if="isTrialInstance(detail.instance)"
          :instance="detail.instance"
          :disabled="controlUncertain"
          @confirmed="reconcileControl"
        />
        <InstanceResults
          :instance="detail.instance"
          :snapshot="detail.targetSnapshot"
          :target-state="targetState"
          :results="detail.results"
          :total="detail.totalResults"
          :page="resultPage"
          :page-size="resultPageSize"
          :scope="resultScope"
          :loading="detail.resultsLoading"
          :error="detail.resultsError"
          :initial-loading="initialLoading"
          @page="loadResults"
          @retry="loadResults(resultPage, resultScope)"
        />
        <a-collapse :bordered="false" class="extra-sections">
          <a-collapse-item key="bindings" header="输入绑定（会话固化的结果 View 列与成员契约）"
            ><ResolvedTable :resolved-json="detail.instance.resolved_json"
          /></a-collapse-item>
          <a-collapse-item v-if="hasFactors" key="factor-params" header="因子参数（最近一次提交、各期投递状态与外显设置）">
            <StrategyFactorParams :instance="detail.instance" />
          </a-collapse-item>
          <a-collapse-item key="definition" header="DSL 定义">
            <pre class="code-block">{{ detail.strategy?.dsl_yaml || definitionEmptyText }}</pre>
          </a-collapse-item>
        </a-collapse>
      </template>
      <a-empty v-else-if="!detail.detailLoading" description="实例不存在或无法读取" />
      <InstanceReviewDrawer
        v-if="detail.instance"
        :visible="reviewVisible"
        :instance="detail.instance"
        :logical-account="logicalAccount"
        :current-strategy-dsl-hash="detail.strategy?.dsl_hash"
        @close="reviewVisible = false"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
import { goBackOr } from "@/utils/navigate-back";
import FactorTaskLinks from "@/views/strategy/components/factor-task-links.vue";
import { useLogicalAccount } from "@/views/strategy/components/use-logical-account";
import { computed, onMounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useSpaceStore } from "@/store/modules/space";
import InstanceResults from "@/views/strategy/components/strategy-instance-results.vue";
import OperationPanel from "@/views/strategy/components/strategy-operation-panel.vue";
import ResolvedTable from "@/views/strategy/components/strategy-resolved-table.vue";
import TrialPanel from "@/views/strategy/components/trial-panel.vue";
import StatusBadge from "@/views/strategy/components/strategy-status-badge.vue";
import { isTrialInstance } from "@/views/strategy/running/running-model";
import StrategyFactorParams from "@/views/strategy/components/strategy-factor-params.vue";
import { parseFactorBinding } from "@/views/strategy/factor-params-model";
import { tradingAccountDetailPath } from "@/router/links";
import { instancesLink, replayLink } from "@/views/strategy/links";
import { runningVersionText } from "@/views/strategy/model";
import { useInstanceResults } from "@/views/strategy/use-instance-results";
import InstanceReviewDrawer from "@/views/strategy/detail/instance-review-drawer.vue";
import { instanceReviewEligibility } from "@/views/strategy/detail/instance-review-model";

defineOptions({ name: "StrategyDetail" });
const route = useRoute();
const router = useRouter();
const spaceStore = useSpaceStore();
const instanceId = computed(() => String(route.params.instanceId || ""));
const controlUncertain = ref(false);
const autoRefresh = ref(true);
const reviewVisible = ref(false);

// 读取到的实例不属于当前空间（例如从别的空间的链接进入）：停止刷新并回到实例列表。
function leaveIfOtherSpace() {
  const currentSpaceId = spaceStore.selectedSpaceId;
  if (detail.instance && currentSpaceId && detail.instance.space_id !== currentSpaceId) {
    // 离开本页后组件卸载，轮询随之停止
    detail.clearDetail();
    router.replace(instancesLink());
    return true;
  }
  return false;
}

const {
  detail,
  resultPage,
  resultScope,
  resultPageSize,
  readAt,
  refreshing,
  initialLoading,
  targetState,
  load,
  refresh,
  loadResults,
  start
} = useInstanceResults(instanceId, {
  autoRefresh,
  controlUncertain,
  onLoaded: () => void leaveIfOtherSpace(),
  onReset: () => {
    controlUncertain.value = false;
    reviewVisible.value = false;
  }
});
const {
  account: logicalAccount,
  error: logicalAccountError,
  reload: reloadLogicalAccount
} = useLogicalAccount(computed(() => detail.instance?.logical_account_id));
const reviewEligibility = computed(() => instanceReviewEligibility(detail.instance));

// 引用的计算任务已经不在的实例不再读因子参数：读取只会报错。
const hasFactors = computed(
  () =>
    Boolean(detail.instance && parseFactorBinding(detail.instance.resolved_json)) &&
    !detail.instance?.missing_factor_tasks?.length
);
// 实际运行的 DSL 版本（本会话最新结果的 dsl_hash），定义改过时提示停用再启用后生效
const versionText = computed(() =>
  detail.instance ? runningVersionText(detail.instance.session_id, detail.results, detail.strategy?.dsl_hash) : ""
);
const definitionHint = computed(() =>
  detail.strategyStatus === "missing" ? "定义已删除" : detail.strategyStatus === "error" ? "定义读取失败" : "定义读取中"
);
const definitionEmptyText = computed(() =>
  detail.strategyStatus === "missing"
    ? "定义已删除；历史结果的解释里保留了当时的 DSL 版本"
    : detail.strategyStatus === "error"
      ? "定义读取失败（并非已删除），将在下次刷新时重试"
      : "定义读取中"
);

async function refreshDetail() {
  const account = reloadLogicalAccount();
  if (controlUncertain.value) await reconcileControl();
  else await refresh();
  await account;
}
/** 启停结果未知时重新读取实例，读到最新状态后解除“状态未知”。 */
async function reconcileControl() {
  const applied = await load();
  if (applied && !detail.detailError) controlUncertain.value = false;
}
function handleControlStarted() {
  controlUncertain.value = true;
}
function handleControlFailed() {
  controlUncertain.value = true;
}
function openReplay() {
  if (detail.instance)
    router.push(replayLink({ instanceId: detail.instance.instance_id, factorTasks: detail.instance.factor_tasks }));
}
onMounted(start);
</script>

<style scoped>
.version-note {
  margin-top: 2px;
  color: var(--color-text-3);
  font-size: 12px;
}

.page-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: var(--moox-space-2);
}
.page-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}
.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
.page-head h2 {
  margin: 8px 0 4px;
}
.page-head span {
  color: var(--color-text-3);
}
.summary,
.top-alert {
  margin-bottom: var(--moox-space-2);
}
.extra-sections {
  margin-top: var(--moox-space-3);
}
.mono,
.code-block {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.code-block {
  max-height: 620px;
  overflow: auto;
  margin: 0;
  padding: 14px;
  background: var(--color-fill-2);
  white-space: pre-wrap;
  font-size: 12px;
  line-height: 1.6;
}
@media (max-width: 640px) {
  .page-head {
    align-items: flex-start;
    flex-direction: column;
  }
  .page-actions {
    width: 100%;
    justify-content: flex-end;
  }
}
</style>
