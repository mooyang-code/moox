<template>
  <div class="moox-page tx-detail">
    <div class="moox-inner">
      <a-result v-if="loadError" status="error" :title="loadError">
        <template #extra>
          <a-space>
            <a-button v-if="!notFound" type="primary" @click="loadFirst">重新加载</a-button>
            <a-button @click="backToList">返回{{ environmentMenus[env].title }}</a-button>
          </a-space>
        </template>
      </a-result>
      <template v-else-if="logical">
        <div class="detail-head">
          <div class="detail-title">
            <a-button type="text" class="back" @click="backToList">
              <template #icon><icon-left /></template>
              {{ environmentMenus[env].title }}
            </a-button>
            <h2>{{ logical.name }}</h2>
            <div class="detail-meta">
              <EnvMark :env="env" />
              <span>{{ exchangesText }} · 结算 {{ logical.settlement_asset }}</span>
              <span v-if="strategy">
                关联策略
                <a-link @click="openStrategy">{{ strategy.name }}</a-link>
                <span class="tx-muted">（实例 {{ strategy.instanceId }}）</span>
              </span>
              <span v-else>{{
                logical.control_mode === ControlMode.MANUAL
                  ? "自主下单，没有关联策略"
                  : strategiesFailed
                    ? "策略读取失败"
                    : "尚未绑定策略"
              }}</span>
              <span class="tx-muted tx-mono">{{ logical.logical_account_id }}</span>
            </div>
          </div>
          <a-space wrap class="detail-actions">
            <template v-if="logical.control_mode === ControlMode.STRATEGY">
              <a-button
                v-if="logical.automation_state === 'ACTIVE'"
                status="warning"
                :disabled="flattenRunning"
                @click="pauseVisible = true"
              >
                暂停自动执行
              </a-button>
              <a-tooltip v-else :content="resumeBlockedReason" :disabled="!resumeBlockedReason">
                <a-button type="primary" :disabled="Boolean(resumeBlockedReason) || flattenRunning" @click="openResume">
                  恢复自动执行
                </a-button>
              </a-tooltip>
            </template>
            <a-button :loading="syncing" @click="syncAccounts(enabledAccounts)">同步</a-button>
            <a-button :disabled="flattenRunning" @click="openOrder()">下单</a-button>
            <!-- 清仓和日常操作隔开，避免紧挨着“下单”误点 -->
            <a-divider direction="vertical" class="action-gap" />
            <a-tooltip content="没有持仓" :disabled="snapshotCount > 0">
              <a-button status="danger" :disabled="flattenRunning || snapshotCount === 0" @click="openFlatten()">清仓</a-button>
            </a-tooltip>
          </a-space>
        </div>

        <dl class="facts">
          <div>
            <dt>权益</dt>
            <dd class="tx-num">
              {{ fmtMoney(totalEquity) }}<small v-if="totalEquity !== null">{{ logical.settlement_asset }}</small>
            </dd>
          </div>
          <div>
            <dt>单位净值</dt>
            <dd class="tx-num">{{ fmtNav(performance?.current_nav) }}</dd>
          </div>
          <div v-for="item in headerPeriods" :key="item.period">
            <dt>{{ item.label }}</dt>
            <dd class="tx-num" :class="pnlClass(item.rate)">
              {{ fmtPercentText(item.rate)
              }}<small v-if="item.pnl !== undefined" :class="pnlClass(item.pnl)">{{ fmtSigned(item.pnl) }}</small>
            </dd>
          </div>
          <div>
            <dt>当前回撤</dt>
            <dd class="tx-num" :class="drawdownClass(performance?.metrics?.current_drawdown)">
              {{ fmtDrawdown(performance?.metrics?.current_drawdown) }}
            </dd>
            <div class="facts-sub tx-num">最大 {{ fmtDrawdown(performance?.metrics?.max_drawdown) }}</div>
          </div>
        </dl>
        <div class="run-line tx-num">
          <span>可用资金 {{ fmtMoney(totals.available) }}</span>
          <template v-if="logical.markets?.includes('swap')">
            <span
              >保证金占用 {{ fmtMoney(totals.margin) }}（占权益
              {{ totalEquity ? fmtPercent(totals.margin / totalEquity, 1).replace("+", "") : "—" }}）</span
            >
            <span
              >未实现盈亏 <b :class="pnlClass(totals.unrealizedPnl)">{{ fmtSigned(totals.unrealizedPnl) }}</b></span
            >
          </template>
          <span v-if="logical.control_mode === ControlMode.STRATEGY"
            >持仓 {{ snapshotCount }} / 目标 {{ targetFailed && !target ? "读取失败" : `${targetCoins}（${offText}）` }}</span
          >
          <span v-else>持仓 {{ snapshotCount }}{{ positionTotalText ? `（${positionTotalText}）` : "" }}</span>
          <span>同步于 <TimeText :value="latestSync" :zone="displayZone" precision="minute" /></span>
          <span v-if="performanceError" class="tx-bad">净值读取失败：{{ performanceError }}</span>
        </div>

        <div class="banners">
          <a-alert v-if="failedReloads >= 3" type="warning" class="banner" :show-icon="false">
            读取失败{{ readAt ? `，显示的是 ${formatInstant(readAt, displayZone, "clock")} 的数据` : "，部分数据没有读到" }}
            <template #action><a-button size="mini" @click="reload().catch(() => undefined)">重试</a-button></template>
          </a-alert>
          <a-alert v-if="tracker.action.value" :type="actionAlertType" class="banner" :show-icon="false">
            <template #title>{{ actionTitle }}</template>
            <div>
              操作编号 <span class="tx-mono">{{ tracker.action.value.action_id }}</span>
              <template v-if="tracker.action.value.reason"> · 原因：{{ tracker.action.value.reason }}</template>
            </div>
            <div v-if="tracker.submittedOrder.value">
              订单 <span class="tx-mono">{{ tracker.submittedOrder.value.order_id }}</span
              >：{{ orderStateLabels[tracker.submittedOrder.value.state] || tracker.submittedOrder.value.state }}
            </div>
            <template v-if="flattenAccountStatuses.length">
              <div v-for="item in flattenAccountStatuses" :key="item.trading_account_id" class="banner-line">
                {{ accounts.get(item.trading_account_id)?.name || item.trading_account_id }}：{{
                  actionStateLabels[item.status] || item.status
                }}
                <template v-for="rest in item.remaining_positions || []" :key="(rest.instrument_id || '') + (rest.asset || '')">
                  ；剩余 {{ rest.instrument_id ? instrumentName(rest.instrument_id) : rest.asset }} {{ rest.quantity }}（{{
                    rest.reason
                  }}）
                </template>
                <template v-if="item.dust_positions?.length"
                  >；{{ item.dust_positions.length }} 个零头低于最小下单量，不算剩余</template
                >
                <template v-if="item.error">；{{ item.error }}</template>
              </div>
            </template>
            <div v-if="tracker.action.value.last_error" class="banner-line">{{ tracker.action.value.last_error }}</div>
            <div v-if="tracker.error.value" class="banner-line">{{ tracker.error.value }}</div>
            <template v-if="tracker.action.value.status !== 'RUNNING'" #action>
              <a-button size="mini" @click="tracker.reset()">知道了</a-button>
            </template>
          </a-alert>
          <a-alert v-if="restrictingEvents.length" type="error" class="banner" :show-icon="false">
            <template #title>风控限制开仓</template>
            <div v-for="event in restrictingEvents" :key="event.event_id" class="tx-num">
              {{ riskEventLine(event) }}
            </div>
            <div class="banner-line">解除前只能平仓。</div>
            <template #action>
              <a-button
                v-if="resumable"
                size="mini"
                type="primary"
                :disabled="Boolean(resumeBlockedReason) || flattenRunning"
                @click="openResume"
              >
                恢复自动执行
              </a-button>
              <a-button v-else size="mini" :disabled="flattenRunning" @click="openRelease">解除限制</a-button>
            </template>
          </a-alert>
          <a-alert v-if="totalRestricted" type="error" class="banner" :show-icon="false">
            <template #title>全部组合风控限制开仓</template>
            {{ logical.risk_restricted_reason }}。解除前只能平仓，请到
            <router-link :to="{ path: '/trading/risk', query: { tab: 'total' } }">风控管理页“全部组合”</router-link>
            查看并解除。
          </a-alert>
          <a-alert v-if="alertOnlyEvents.length" type="warning" class="banner" :show-icon="false">
            <template #title>风控告警</template>
            <div v-for="event in alertOnlyEvents" :key="event.event_id" class="banner-line tx-num">
              {{ riskEventLine(event) }}
              <a-button size="mini" type="text" :loading="acknowledging === event.event_id" @click="acknowledge(event)">
                知道了
              </a-button>
            </div>
          </a-alert>
          <a-alert
            v-if="logical.control_mode === ControlMode.STRATEGY && logical.automation_state === 'PAUSED'"
            type="warning"
            class="banner"
            :show-icon="false"
          >
            <template #title>自动执行已暂停</template>
            原因：{{ logical.pause_reason || "未填写" }}。策略目标照常更新，但不会下单。
            <template v-if="target">{{
              targetExpiredNow ? "当前目标已过期，恢复后等策略下一期目标。" : "当前目标仍有效，恢复后继续调整持仓。"
            }}</template>
          </a-alert>
          <a-alert v-if="!logical.ready" type="error" class="banner" :show-icon="false">
            <template #title>未就绪</template>
            <div v-for="reason in logical.readiness_reasons" :key="reason">{{ reason }}</div>
            <template #action>
              <a-button size="mini" @click="setTab('overview')">去看执行账户状态</a-button>
            </template>
          </a-alert>
          <a-alert v-if="(logical.pending_cashflow_count || 0) > 0" type="warning" class="banner" :show-icon="false">
            <template #title>有 {{ logical.pending_cashflow_count }} 笔待核对出入金</template>
            待核对记录暂不计入单位净值，请确认是否为真实出入金或将其忽略。
            <template #action>
              <a-button size="mini" @click="setTab('cashflows')">去核对</a-button>
            </template>
          </a-alert>
        </div>

        <!-- 页签样式与列表页、因子“计算任务”页一致 -->
        <PageTitleTabs :model-value="tab" :items="visibleTabs" aria-label="账户详情" class="detail-tabs" @change="setTab" />

        <OverviewTab v-if="tab === 'overview'" />
        <PositionsTab v-else-if="tab === 'positions'" />
        <PairsTab v-else-if="tab === 'pairs'" />
        <TradesTab v-else-if="tab === 'trades'" />
        <CashflowsTab v-else-if="tab === 'cashflows'" />
        <RiskTab v-else-if="tab === 'risk'" />
        <SettingsTab v-else />

        <OrderDialog
          ref="orderDialog"
          :logical="logical"
          :accounts="accounts"
          :snapshot="snapshot"
          :env="env"
          :tracker="tracker"
          @submitted="afterAction"
        />

        <ConfirmDialog
          v-model:visible="pauseVisible"
          title="暂停自动执行"
          :env="env"
          :combo-name="logical.name"
          :name-required="false"
          confirm-text="暂停"
          reason-placeholder="例如：手工检查仓位"
          :submit="submitPause"
        >
          <p class="dialog-text">
            暂停后不再按策略目标下单。已经提交的订单不会自动撤销，需要的话到「交易记录」的订单里撤。策略照常给出目标，恢复后从当时最新的目标继续调整。
          </p>
        </ConfirmDialog>

        <ConfirmDialog
          v-model:visible="resumeVisible"
          title="恢复自动执行"
          :env="env"
          :combo-name="logical.name"
          :need-reason="false"
          confirm-text="恢复"
          :submit="submitResume"
        >
          <a-descriptions v-if="target" :column="1" size="small" class="dialog-block">
            <a-descriptions-item label="当前目标"
              >{{ formatInstant(target.bar_end_time, displayZone) }} 的 K 线，{{
                target.targets.length
              }}
              个标的</a-descriptions-item
            >
            <a-descriptions-item label="有效至">{{ formatInstant(target.valid_until, displayZone) }}</a-descriptions-item>
            <a-descriptions-item label="暂停原因">{{ logical.pause_reason || "未填写" }}</a-descriptions-item>
          </a-descriptions>
          <p class="dialog-text">
            {{
              target && !targetExpiredNow ? "恢复后马上按这个目标继续调整持仓。" : "目标已过期，恢复后等策略下一期目标再下单。"
            }}
          </p>
          <a-alert v-if="seenEvents.length" type="warning" class="dialog-block" :show-icon="false">
            <template #title>同时解除这些风控记录</template>
            <div v-for="event in seenEvents" :key="event.event_id" class="tx-num">{{ riskEventLine(event) }}</div>
            <div class="banner-line">解除后{{ releaseHint(seenEvents) }}。</div>
          </a-alert>
          <a-alert v-if="env !== 'paper'" type="warning" class="dialog-block">恢复后会向交易所发送真实订单。</a-alert>
        </ConfirmDialog>

        <ConfirmDialog
          v-model:visible="releaseVisible"
          title="解除限制"
          :env="env"
          :combo-name="logical.name"
          confirm-text="解除"
          reason-placeholder="例如：已核对仓位，继续交易"
          :submit="submitRelease"
        >
          <div class="dialog-block">
            <div v-for="event in seenEvents" :key="event.event_id" class="tx-num">{{ riskEventLine(event) }}</div>
          </div>
          <p class="dialog-text">
            解除后可以重新开仓，{{ releaseHint(seenEvents) }}。{{
              logical.control_mode === ControlMode.STRATEGY ? "自动执行不会因此恢复。" : ""
            }}
          </p>
        </ConfirmDialog>

        <ConfirmDialog
          v-model:visible="flattenVisible"
          :title="flattenTarget ? `平掉「${flattenTarget.name}」的全部持仓` : '清仓整个组合'"
          :env="env"
          :combo-name="logical.name"
          danger
          :confirm-text="flattenTarget ? '开始平仓' : '开始清仓'"
          :submit="submitFlatten"
        >
          <a-descriptions :column="1" size="small" class="dialog-block">
            <a-descriptions-item label="范围">
              {{ flattenTarget ? "只动这一个执行账户，组合里其他账户不动" : `组合里全部 ${enabledAccounts.length} 个执行账户` }}
            </a-descriptions-item>
            <a-descriptions-item label="撤销订单">{{ flattenOrdersText }}</a-descriptions-item>
            <a-descriptions-item label="平掉持仓">
              {{ flattenInfo.positions }} 个，按市价，价值约 {{ fmtMoney(flattenInfo.value) }} {{ logical.settlement_asset }}
            </a-descriptions-item>
            <a-descriptions-item v-if="logical.control_mode === ControlMode.STRATEGY" label="自动执行"
              >会暂停，避免策略马上把仓位建回来</a-descriptions-item
            >
          </a-descriptions>
          <p class="dialog-text">低于交易所最小下单量的零头仓位平不掉，会在结果里列出。同一个组合同时只能有一个清仓在跑。</p>
          <a-alert v-if="env === 'prod'" type="error" class="dialog-block">会用真实资金按市价成交，滑点可能较大。</a-alert>
        </ConfirmDialog>

        <ConfirmDialog
          v-model:visible="cancelVisible"
          title="撤单"
          :env="env"
          :combo-name="logical.name"
          danger
          confirm-text="撤单"
          :submit="submitCancel"
        >
          <a-descriptions v-if="cancelOrderTarget" :column="1" size="small" class="dialog-block">
            <a-descriptions-item label="订单">
              {{ instrumentName(cancelOrderTarget.instrument_id) }}
              {{ marketLabel(cancelOrderTarget.market_type) }}
              {{ cancelOrderTarget.side === OrderSide.BUY ? "买入" : "卖出" }} {{ fmtQty(cancelOrderTarget.quantity) }}，{{
                orderStateLabels[cancelOrderTarget.state] || cancelOrderTarget.state
              }}
            </a-descriptions-item>
            <a-descriptions-item label="来源">{{
              orderOwnerLabels[cancelOrderTarget.owner_type] || cancelOrderTarget.owner_type
            }}</a-descriptions-item>
          </a-descriptions>
          <a-alert v-if="logical.control_mode === ControlMode.STRATEGY" type="warning" class="dialog-block">
            撤单会暂停这个组合的自动执行，否则策略会马上重新下单。
          </a-alert>
        </ConfirmDialog>
      </template>
      <a-spin v-else class="loading" />
    </div>
  </div>
</template>

<script setup lang="ts">
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import TimeText from "@/components/time-text/index.vue";
import { computed, onBeforeUnmount, provide, ref, watch } from "vue";
import { usePolling } from "@/hooks/usePolling";
import { useRoute, useRouter } from "vue-router";
import { Message } from "@arco-design/web-vue";
import { createClientId } from "@/utils/client-id";
import { createLatestRequestGuard } from "@/utils/latest-request";
import {
  ControlMode,
  OrderSide,
  actionStateLabels,
  cancelOrder,
  exchangeLabel,
  flattenLogicalAccount,
  flattenTradingAccount,
  getLogicalAccount,
  getPortfolioPerformance,
  isTradeNotFound,
  listPairs,
  getLogicalAccountTarget,
  listOperatorActions,
  listOrders,
  listAllTradingAccounts,
  listRiskEvents,
  orderOwnerLabels,
  orderStateLabels,
  pauseLogicalAccount,
  releaseRiskEvents,
  resumeLogicalAccount,
  syncTradingAccount
} from "@/api/trade";
import type {
  GetPortfolioPerformanceRsp,
  LogicalAccount,
  LogicalAccountTarget,
  OperatorActionType,
  Order,
  RiskEvent,
  TargetLane,
  TradingAccount
} from "@/api/trade";
import { accountMapOf } from "../account-list";
import ConfirmDialog from "@/components/trade-confirm/confirm-dialog.vue";
import { strategyInstanceDetailLink } from "@/router/links";
import EnvMark from "@/components/trade-confirm/env-mark.vue";
import {
  environmentMenus,
  environmentOfRoute,
  logicalDetailPath,
  logicalEnvironment
} from "@/components/trade-confirm/environment";
import { fmtMoney, fmtPercent, fmtQty, fmtSigned, pnlClass } from "../shared/format";
import { drawdownClass, fmtDrawdown, fmtNav, fmtPercentText, periodReturnOf } from "../shared/performance-model";
import { instrumentName, isStockLogical, marketLabel, marketsTotalText } from "../shared/markets";
import { loadPositionSnapshot, positionCount, type PositionSnapshot } from "../shared/position-snapshot";
import { loadStrategyLinks, type StrategyLink } from "../shared/strategy-link";
import { useActionTracker } from "./action-tracker";
import { detailContextKey, type OrderPrefill } from "./context";
import {
  detailTabs,
  flattenPreview,
  isFlattenRunning,
  logicalEquity,
  memberTotals,
  runningAction,
  tabFromQuery,
  targetExpired
} from "./detail-model";
import { operatorActionTypeText } from "./operator-actions-model";
import CashflowsTab from "./cashflows-tab.vue";
import OrderDialog from "./order-dialog.vue";
import OverviewTab from "./overview-tab.vue";
import PairsTab from "./pairs-tab.vue";
import PositionsTab from "./positions-tab.vue";
import RiskTab from "./risk-tab.vue";
import { isRestricting, releaseHint, riskEventState, riskEventSummary } from "../../risk/risk-model";
import { buildCoinRows, targetCoinCount } from "./positions-model";
import SettingsTab from "./settings-tab.vue";
import TradesTab from "./trades-tab.vue";
import { formatInstant } from "@/utils/time-zone";
import { useDisplayZone } from "@/hooks/useDisplayZone";

// 交易页的时间按当前空间登记的时区显示
const displayZone = useDisplayZone();
defineOptions({ name: "trading-account-detail" });

const route = useRoute();
const router = useRouter();

const logicalId = computed(() => String(route.params.logical_account_id || ""));
const tab = computed(() => tabFromQuery(route.query.tab));
const logical = ref<LogicalAccount | null>(null);
const loadError = ref("");
const notFound = ref(false);
const allAccounts = ref<TradingAccount[]>([]);
const target = ref<LogicalAccountTarget | null>(null);
// 后端按标的给的到位结论，和 target 同一次请求读回
const targetLanes = ref<TargetLane[]>([]);
const snapshot = ref<PositionSnapshot>({ swapPositions: [], spotHoldings: [] });
const strategy = ref<StrategyLink | null>(null);
// 关联策略读取失败：页头既没有关联策略也没有实例编号时写“策略读取失败”
const strategiesFailed = ref(false);
// 目标读取失败且从没读到过：不能写成“没有目标”
const targetFailed = ref(false);
// 后台刷新连续失败的次数与最近一次全部读到的时刻：连续 3 次后在页头写明显示的是什么时候的数据
const failedReloads = ref(0);
const readAt = ref(0);
// 未解除的风控触发记录：提示条与恢复、解除确认框用
const riskEvents = ref<RiskEvent[]>([]);
const dataVersion = ref(0);
const syncing = ref(false);
const orderDialog = ref<InstanceType<typeof OrderDialog>>();

const accounts = computed(() => accountMapOf(allAccounts.value));
// 组合读到后直接按后端返回的三值 environment 展示；读到前先按路由 meta.env 占位
const routeEnv = computed(() => environmentOfRoute(route));
const env = computed(() => (logical.value ? logicalEnvironment(logical.value) : (routeEnv.value ?? "paper")));
// 地址和组合实际的环境不一致（只带组合编号的通用地址、手工改过的地址）：换到所属环境的地址，侧栏高亮对应菜单
watch([logical, env], () => {
  if (!logical.value || logical.value.logical_account_id !== logicalId.value || routeEnv.value === env.value) return;
  void router.replace({ path: logicalDetailPath(env.value, logicalId.value), query: route.query });
});
const enabledAccounts = computed(() =>
  (logical.value?.members || [])
    .filter(member => member.enabled)
    .map(member => accounts.value.get(member.trading_account_id))
    .filter((item): item is TradingAccount => Boolean(item))
);
const totalEquity = computed(() => logicalEquity(logical.value));
const totals = computed(() => memberTotals(enabledAccounts.value));
const latestSync = computed(() => Math.max(0, ...enabledAccounts.value.map(item => Number(item.last_sync_at) || 0)));
const exchangesText = computed(() => {
  const names = [...new Set(enabledAccounts.value.map(item => exchangeLabel(item.exchange)))];
  return names.length ? names.join("、") : "-";
});
// “配对”页签只给配对组合：当前目标带配对 id，或最近 7 天有过配对（整对平仓后目标是空的，打开页面时问一次后端）
const pairsSeen = ref(false);
// 目标里出现过配对，或正停在这个页签上，就一直留着：整对平仓后正是要看收益的时候
watch(
  [target, tab],
  () => {
    if (tab.value === "pairs" || target.value?.targets?.some(item => item.pair_id)) pairsSeen.value = true;
  },
  { immediate: true }
);
const visibleTabs = computed(() => detailTabs.filter(item => item.key !== "pairs" || pairsSeen.value));
async function detectPairs() {
  const id = logicalId.value;
  // 目标不为空时看目标就够了，不多问一次：实盘的这个接口要翻交易所流水
  if (logical.value?.control_mode !== ControlMode.STRATEGY || target.value?.targets?.length || pairsSeen.value) return;
  const rsp = await listPairs(id).catch(() => null);
  if (rsp && id === logicalId.value) pairsSeen.value = Boolean(rsp.pairs?.length);
}
const targetExpiredNow = computed(() => targetExpired(target.value));
const coinRows = computed(() =>
  buildCoinRows({
    targets: target.value?.targets || [],
    blocked: target.value?.blocked_targets || [],
    swapPositions: snapshot.value.swapPositions,
    spotHoldings: snapshot.value.spotHoldings,
    converged: target.value?.status === "CONVERGED",
    // 各标的是否到位由后端给（执行器自己的判断），页面不再按阈值重算
    lanes: targetLanes.value,
    hasTarget: Boolean(target.value),
    targetUnread: targetFailed.value && !target.value
  })
);
const snapshotCount = computed(() => positionCount(snapshot.value));
const restrictingEvents = computed(() => riskEvents.value.filter(isRestricting));
// 全部组合记录造成的限制不在本组合的触发记录里
const totalRestricted = computed(() => Boolean(logical.value?.risk_total_restricted));
// 不能恢复自动执行的原因：全部组合记录未解除时后端会拒绝，其次是账户未就绪
const resumeBlockedReason = computed(() => {
  if (totalRestricted.value) return "全部组合风控限制开仓，先到风控管理页“全部组合”解除";
  if (logical.value && !logical.value.ready) return logical.value.readiness_reasons?.join("；") || "账户未就绪";
  return "";
});
const alertOnlyEvents = computed(() => riskEvents.value.filter(event => !isRestricting(event)));
// 暂停中的策略组合走“恢复自动执行”（同时解除记录）；其他情况走“解除限制”
const resumable = computed(
  () => logical.value?.control_mode === ControlMode.STRATEGY && logical.value.automation_state === "PAUSED"
);
function riskEventLine(event: RiskEvent): string {
  const triggered = formatInstant(event.triggered_at, displayZone.value, "minute");
  const summary = riskEventSummary(event, logical.value?.settlement_asset ?? "");
  return `${triggered} 触发：${summary}，${riskEventState(event).text}`;
}
// 成员全停用时市场并集为空，按结算币判断是不是股票组合（A 股、港股）；都判断不了就不显示
const positionTotalText = computed(() => {
  const current = logical.value;
  if (!current) return "";
  return marketsTotalText(current.markets) || (isStockLogical(current) ? "股票合计" : "");
});
const targetCoins = computed(() => targetCoinCount(target.value?.targets || []));
const offCount = computed(() => coinRows.value.filter(row => row.state !== "ok").length);
// 策略每期目标刚到时大部分标的都有差额，这时写“调仓中”；执行完还有差额的才叫未到位
const offText = computed(() => {
  const status = target.value?.status?.toUpperCase();
  return status === "PENDING" || status === "CONVERGING" ? `调仓中，还差 ${offCount.value} 个` : `${offCount.value} 个未到位`;
});
const membersEditable = computed(
  () => logical.value?.control_mode === ControlMode.MANUAL || logical.value?.automation_state === "PAUSED"
);

// 页头与概览右栏的净值、多周期收益和回撤：成立以来、结算币口径，不跟 5 秒轮询，只在打开组合和数据变化（出入金、成员、设置、操作）后重读。
const performance = ref<GetPortfolioPerformanceRsp | null>(null);
const performanceError = ref("");
const performanceRequests = createLatestRequestGuard();
async function loadPerformance() {
  const id = logicalId.value;
  if (!id) return;
  const request = performanceRequests.begin();
  try {
    const rsp = await getPortfolioPerformance({ logical_account_id: id });
    if (!request.isLatest() || id !== logicalId.value) return;
    performance.value = rsp;
    performanceError.value = "";
  } catch (cause) {
    if (!request.isLatest() || id !== logicalId.value) return;
    performanceError.value = cause instanceof Error ? cause.message : "请稍后重试";
  }
}
const HEADER_PERIODS = [
  { period: "1d", label: "近 1 天" },
  { period: "7d", label: "近 7 天" },
  { period: "30d", label: "近 30 天" },
  { period: "all", label: "成立以来" }
] as const;
const headerPeriods = computed(() =>
  HEADER_PERIODS.map(item => {
    const row = periodReturnOf(performance.value?.period_returns, item.period);
    // 只在近 1 天旁边写金额，其余周期看收益率
    const pnl = item.period === "1d" && row?.net_pnl ? row.net_pnl : undefined;
    return { ...item, rate: row?.return_rate, pnl };
  })
);

const tracker = useActionTracker({
  logicalAccountId: () => logical.value?.logical_account_id,
  // 动作状态变了（开始、完成）：订单、成交等页签按 dataVersion 重读，组合和持仓跟着刷新
  onChanged: () => afterAction()
});
// 后台触发的风控清仓要到下一次刷新才接回跟踪，本页正在跟踪别的操作时接不回，所以同时按触发记录里的清仓状态置灰
const flattenRunning = computed(
  () => isFlattenRunning(tracker.action.value) || riskEvents.value.some(event => event.flatten_status === "RUNNING")
);
const flattenAccountStatuses = computed(() => tracker.action.value?.result?.account_statuses ?? []);
const actionTitle = computed(() => {
  const action = tracker.action.value;
  if (!action) return "";
  const name = operatorActionTypeText(action.action_type);
  if (action.status === "RUNNING") return `${name}进行中`;
  if (action.status === "COMPLETED") return action.action_type === "MANUAL_ORDER" ? `${name}：订单已提交` : `${name}完成`;
  return `${name}${actionStateLabels[action.status] || ""}`;
});
const actionAlertType = computed(() => {
  switch (tracker.action.value?.status) {
    case "COMPLETED":
      return "success";
    case "RUNNING":
      return "info";
    default:
      return "warning";
  }
});

// 同一时刻只认最新一次读取：空间切换、页签切换后迟到的响应不能覆盖当前数据。
const reloads = createLatestRequestGuard();
/** 每 5 秒的后台刷新与手动刷新共用：失败保留上次的数据，下一轮再试。 */
async function reload() {
  const id = logicalId.value;
  if (!id) return;
  const request = reloads.begin();
  const failed = () => {
    if (request.isLatest()) failedReloads.value += 1;
  };
  const [logicalRsp, targetRsp, accountList, riskRsp] = await Promise.all([
    getLogicalAccount(id),
    // 只有后端明确说没有目标才当作没有，其他失败保留上一次的内容
    getLogicalAccountTarget(id).catch(cause => (isTradeNotFound(cause) ? { target: undefined, lanes: undefined } : null)),
    listAllTradingAccounts(),
    // 读不到时保留上一次的记录：恢复、解除时记录 ID 对不上后端会拒绝
    listRiskEvents({ logical_account_id: id, active_only: true }).catch(() => null)
  ]).catch(cause => {
    failed();
    throw cause;
  });
  if (!request.isLatest() || id !== logicalId.value) return;
  loadError.value = "";
  logical.value = logicalRsp.logical_account;
  targetFailed.value = !targetRsp;
  if (targetRsp) {
    target.value = targetRsp.target || null;
    targetLanes.value = targetRsp.lanes || [];
  }
  allAccounts.value = accountList;
  if (riskRsp) riskEvents.value = riskRsp.events || [];
  // 后台发起的风控清仓按操作记录接回进度（全部组合的清仓不在本组合的触发记录里）
  if (totalRestricted.value || riskEvents.value.some(event => event.flatten_status === "RUNNING"))
    void resumeRunningAction("FLATTEN");
  const next = await loadPositionSnapshot(logicalRsp.logical_account).catch(() => null);
  if (!request.isLatest() || id !== logicalId.value) return;
  if (next) snapshot.value = next;
  if (targetRsp && riskRsp && next) {
    failedReloads.value = 0;
    readAt.value = Date.now();
  } else failed();
}

/**
 * 接回进行中的操作（例如清仓）：页头继续显示进度，结束后订单、成交跟着刷新。已经结束的旧提示条会被换掉；
 * 正在跟踪别的操作（含下单弹窗等结果、限价单跟踪成交）时不抢。给了 actionType 时只找这一类。
 */
async function resumeRunningAction(actionType?: OperatorActionType) {
  const id = logicalId.value;
  if (!id || tracker.isPolling()) return;
  try {
    const rsp = await listOperatorActions({ logical_account_id: id, action_type: actionType, page: { page: 1, size: 20 } });
    if (id !== logicalId.value || tracker.isPolling()) return;
    const running = runningAction(rsp.actions);
    if (!running) return;
    tracker.submittedOrder.value = null;
    tracker.action.value = running;
    tracker.start(running.action_id);
  } catch {
    // 只用于接回进度；读不到时不提示，操作记录页签里仍能看到
  }
}

async function loadFirst() {
  loadError.value = "";
  try {
    await reload();
    void resumeRunningAction();
    void detectPairs();
    const links = await loadStrategyLinks(logical.value ? [logical.value] : []);
    // 关联策略读 Strategy 的实例列表（绑了这个账户的实例，启用中的优先）；读取失败时保留上一次读到的，
    // 没有的话写“策略读取失败”，不当成没有绑定
    strategiesFailed.value = links === null;
    if (links) strategy.value = links.get(logicalId.value) ?? null;
  } catch (cause) {
    if (logical.value) return;
    // 不存在和其他失败（网络、服务暂时不可用）分开说：后者可以重试，轮询读到后也会自动恢复
    loadError.value = isTradeNotFound(cause)
      ? "组合账户不存在或无权限"
      : `组合账户加载失败：${cause instanceof Error ? cause.message : "请稍后重试"}`;
    notFound.value = isTradeNotFound(cause);
  }
}

// 每 5 秒后台刷新（页面隐藏时暂停、不叠加；组合不存在后停止轮询）
usePolling(
  () => reload(),
  5000,
  () => Boolean(logicalId.value) && !notFound.value
);

watch(
  logicalId,
  () => {
    reloads.invalidate();
    tracker.reset();
    notFound.value = false;
    logical.value = null;
    target.value = null;
    targetLanes.value = [];
    targetFailed.value = false;
    failedReloads.value = 0;
    readAt.value = 0;
    strategy.value = null;
    pairsSeen.value = tab.value === "pairs";
    riskEvents.value = [];
    snapshot.value = { swapPositions: [], spotHoldings: [] };
    performanceRequests.invalidate();
    performance.value = null;
    performanceError.value = "";
    void loadFirst();
  },
  { immediate: true }
);
watch([logicalId, dataVersion], () => void loadPerformance(), { immediate: true });
// 页面一直开着时，净值和收益每分钟跟着重算一次（权益数字仍是 5 秒刷新）
usePolling(
  () => loadPerformance(),
  60_000,
  () => Boolean(logicalId.value) && !notFound.value
);
onBeforeUnmount(() => {
  reloads.invalidate();
  performanceRequests.invalidate();
});

function setTab(key: string) {
  const next = tabFromQuery(key);
  if (next === tab.value) return;
  void router.replace({ query: { ...route.query, tab: next === "overview" ? undefined : next } });
}

/** 回到进来时的列表子页签：从执行账户页签点“所属组合”进来的带着 ?list=execution。 */
function backToList() {
  void router.push({
    path: environmentMenus[env.value].path,
    query: { list: route.query.list === "execution" ? "execution" : undefined }
  });
}

function openStrategy() {
  if (strategy.value) void router.push(strategyInstanceDetailLink(strategy.value.instanceId));
}

function afterAction() {
  dataVersion.value += 1;
  void reload().catch(() => undefined);
}

// ---- 对话框 ----
const pauseVisible = ref(false);
const resumeVisible = ref(false);
const flattenVisible = ref(false);
const flattenTarget = ref<TradingAccount | null>(null);
// 未完成订单数：null 表示读取中，undefined 表示读取失败
const flattenOrders = ref<number | null | undefined>(null);
const flattenActionId = ref("");
const cancelVisible = ref(false);
const cancelOrderTarget = ref<Order | null>(null);
const cancelActionId = ref("");
const flattenOrdersText = computed(() => {
  if (flattenOrders.value === null) return "读取中…";
  if (flattenOrders.value === undefined) return "未完成订单数读取失败，清仓时仍会全部撤销";
  return `${flattenOrders.value} 个未完成订单`;
});
const flattenInfo = computed(() => flattenPreview(snapshot.value, flattenTarget.value?.trading_account_id));

/** 提交期间组合账户被切走：请求已经发出，但不再改动当前页面。 */
function abandoned(id: string): boolean {
  if (logical.value?.logical_account_id === id) return false;
  Message.info("操作已提交到原来的组合账户，当前页面已切换；请回到原账户确认结果");
  return true;
}

async function submitPause(reason: string) {
  const id = logicalId.value;
  await pauseLogicalAccount(id, reason);
  if (!abandoned(id)) await reload();
}

const releaseVisible = ref(false);
// 确认框打开时看到的未解除记录；提交时原样带上，期间又触发了新记录后端会拒绝
const seenEvents = ref<RiskEvent[]>([]);
const acknowledging = ref("");

function openResume() {
  seenEvents.value = [...riskEvents.value];
  resumeVisible.value = true;
}

async function submitResume() {
  const id = logicalId.value;
  const rsp = await resumeLogicalAccount(
    id,
    seenEvents.value.map(event => event.event_id)
  );
  if (rsp.warning) Message.warning(rsp.warning);
  if (!abandoned(id)) {
    afterAction();
  }
}

function openRelease() {
  seenEvents.value = [...riskEvents.value];
  releaseVisible.value = true;
}

async function submitRelease(reason: string) {
  const id = logicalId.value;
  await releaseRiskEvents({ logical_account_id: id, event_ids: seenEvents.value.map(event => event.event_id), note: reason });
  if (!abandoned(id)) afterAction();
}

async function acknowledge(event: RiskEvent) {
  const id = logicalId.value;
  acknowledging.value = event.event_id;
  try {
    await releaseRiskEvents({ logical_account_id: id, event_ids: [event.event_id], note: "已知晓" });
    if (!abandoned(id)) afterAction();
  } catch (cause) {
    Message.error(cause instanceof Error ? cause.message : "操作失败");
  } finally {
    acknowledging.value = "";
  }
}

function openFlatten(account?: TradingAccount) {
  flattenTarget.value = account ?? null;
  flattenOrders.value = null;
  // 每次打开生成新的操作编号；同一次弹窗内重试复用它，保证幂等。
  flattenActionId.value = createClientId();
  flattenVisible.value = true;
  const id = logicalId.value;
  const scope = account ? { trading_account_id: account.trading_account_id } : { logical_account_id: id };
  listOrders({ ...scope, only_open: true, page: { page: 1, size: 1 } })
    .then(rsp => {
      if (flattenVisible.value && logicalId.value === id) flattenOrders.value = rsp.page_result?.total ?? 0;
    })
    .catch(() => {
      if (flattenVisible.value && logicalId.value === id) flattenOrders.value = undefined;
    });
}

async function submitFlatten(reason: string) {
  const id = logicalId.value;
  const account = flattenTarget.value;
  const rsp = account
    ? await flattenTradingAccount(flattenActionId.value, account.trading_account_id, reason)
    : await flattenLogicalAccount(flattenActionId.value, id, reason);
  if (abandoned(id)) return true;
  if (rsp.action.action_id !== flattenActionId.value) Message.info("该组合账户已有正在执行的清仓，显示的是那次清仓的进度");
  tracker.action.value = rsp.action;
  tracker.submittedOrder.value = null;
  if (rsp.action.status === "RUNNING") tracker.start(rsp.action.action_id);
  afterAction();
  return true;
}

function openCancel(order: Order) {
  cancelOrderTarget.value = order;
  cancelActionId.value = createClientId();
  cancelVisible.value = true;
}

async function submitCancel(reason: string) {
  const order = cancelOrderTarget.value;
  if (!order) return false;
  const id = logicalId.value;
  const rsp = await cancelOrder(cancelActionId.value, order.order_id, reason);
  if (abandoned(id)) return true;
  tracker.action.value = rsp.action;
  tracker.submittedOrder.value = null;
  if (rsp.action.status === "RUNNING") tracker.start(rsp.action.action_id);
  afterAction();
  return true;
}

async function syncAccounts(list: TradingAccount[]) {
  if (!list.length) return;
  syncing.value = true;
  try {
    const results = await Promise.allSettled(list.map(item => syncTradingAccount(item.trading_account_id)));
    const failed = results.filter(item => item.status === "rejected").length;
    if (failed) Message.warning(`${list.length} 个执行账户同步完成，${failed} 个失败`);
    else Message.success(`已同步 ${list.length} 个执行账户`);
    await reload();
  } finally {
    syncing.value = false;
  }
}

function openOrder(instrumentId?: string, accountId?: string, prefill?: OrderPrefill) {
  orderDialog.value?.open(instrumentId, accountId, prefill);
}

// 页签只在组合账户读到之后才渲染，这里可以放心当作非空。
const loadedLogical = computed(() => logical.value as LogicalAccount);

provide(detailContextKey, {
  logical: loadedLogical,
  allAccounts,
  accounts,
  env,
  target,
  targetFailed,
  targetExpired: targetExpiredNow,
  snapshot,
  coinRows,
  strategy,
  performance,
  performanceError,
  tracker,
  dataVersion,
  membersEditable,
  flattenRunning,
  reload,
  bumpDataVersion: () => {
    dataVersion.value += 1;
  },
  openOrder,
  openFlatten,
  openCancel,
  syncAccounts
});
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.detail-head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--moox-space-3);
}

.detail-title {
  min-width: 0;
}

.detail-title h2 {
  margin: 0;
  font-size: 20px;
  line-height: 28px;
}

.back {
  margin-left: -8px;
  color: var(--color-text-3);
}

.detail-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 16px;
  margin-top: 4px;
  color: var(--color-text-2);
  font-size: 13px;
}

.facts {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 0;
  margin: var(--moox-space-4) 0 var(--moox-space-2);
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

.facts-sub {
  color: var(--color-text-3);
  font-size: 12px;
}

.run-line {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 16px;
  margin-bottom: var(--moox-space-3);
  color: var(--color-text-3);
  font-size: 12px;
}

.run-line b {
  font-weight: 400;
}

.action-gap {
  margin: 0 4px;
}

.banners {
  display: grid;
  gap: var(--moox-space-2);
}

.banners:empty {
  display: none;
}

.banner-line {
  margin-top: 4px;
}

.detail-tabs {
  margin: var(--moox-space-4) 0 var(--moox-space-3);
}

.dialog-text {
  margin: 0 0 var(--moox-space-3);
  color: var(--color-text-2);
  font-size: 13px;
}

.dialog-block {
  margin-bottom: var(--moox-space-3);
}

.loading {
  display: block;
  margin: 80px auto;
}
</style>
