<template>
  <a-modal
    v-model:visible="visible"
    :modal-class="`tx-confirm tx-confirm--${tier.env}`"
    width="min(560px, calc(100vw - 24px))"
    :ok-text="pendingSubmission ? '使用原请求重试' : orderEntryLabel"
    :ok-button-props="{ status: tier.env === 'prod' ? 'danger' : 'normal', disabled: !nameOk }"
    :on-before-ok="submitManual"
    :ok-loading="submitting"
  >
    <template #title>
      <span>{{ orderEntryLabel }}</span>
      <EnvMark v-if="tier.env !== 'paper'" :env="tier.env" class="order-env" />
    </template>
    <a-alert v-if="tier.banner" :type="tier.env === 'prod' ? 'error' : 'warning'" class="section">{{ tier.banner }}</a-alert>
    <a-alert v-if="capabilities && !capabilities.can_place_order" type="error" class="section">
      {{ capabilities.unavailable_reason || "当前账户不可下单" }}
    </a-alert>
    <a-alert v-if="logical.control_mode === ControlMode.STRATEGY" type="warning" class="section">
      这是策略驱动的组合，提交前会暂停整个组合账户并取消活动目标订单，恢复前策略目标不会执行。
    </a-alert>
    <a-alert v-if="logical.risk_restricted" type="warning" class="section">
      {{ logical.risk_restricted_reason || "风控限制开仓" }}：只能平仓（合约减仓、现货卖出），开仓会被拒绝。
    </a-alert>
    <a-alert v-if="submissionError" type="warning" class="section">{{ submissionError }}</a-alert>
    <a-alert v-if="memberLoadError" type="error" class="section">
      读取这个执行账户的下单能力失败：{{ memberLoadError }}
      <template #action><a-button size="mini" @click="changeMember">重试</a-button></template>
    </a-alert>
    <a-form :model="manualForm" auto-label-width :disabled="!!pendingSubmission">
      <a-form-item v-if="memberOptions.length > 1" label="执行账户" required>
        <a-select v-model="memberId" @change="changeMember">
          <a-option v-for="item in memberOptions" :key="item.id" :value="item.id">{{ item.label }}</a-option>
        </a-select>
      </a-form-item>
      <a-form-item label="交易标的" required :extra="instrumentRuleHint(selectedInstrument)">
        <a-select v-model="manualForm.instrument_id" allow-search placeholder="搜索交易标的" @change="clearDraft">
          <a-option v-for="item in instruments" :key="item.instrument_id" :value="item.instrument_id">
            {{ instrumentName(item.instrument_id) }} · {{ marketLabel(marketOfInstrument(item.instrument_id)) }}
          </a-option>
        </a-select>
      </a-form-item>
      <div v-if="manualForm.instrument_id && !pendingSubmission" class="order-facts tx-num">
        <span
          >最新价 {{ quoteLoading && !quote ? "读取中" : fmtPrice(lastPrice)
          }}<span v-if="quote?.halted" class="tx-bad">（停牌）</span
          ><span v-if="quoteError" class="tx-muted">（{{ quoteError }}）</span>
          <a-link v-if="quote || quoteError" title="重新读取报价" @click="loadQuote">{{ quoteTime }}</a-link></span
        >
        <span
          >当前持仓 {{ fmtQtyShort(heldQuantity) }}<template v-if="sellableText">（可卖 {{ sellableText }}）</template>
          <a-link v-if="heldQuantity !== 0" @click="fillClose">平仓</a-link></span
        >
        <span>可用资金 {{ fmtMoney(availableFunds) }} {{ logical.settlement_asset }}</span>
      </div>
      <a-form-item label="方向" required>
        <a-radio-group v-model="manualForm.side" type="button" @change="closing = false">
          <a-radio :value="OrderSide.BUY">买入</a-radio><a-radio :value="OrderSide.SELL">卖出</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item label="订单类型">
        <a-radio-group v-model="manualForm.order_type" type="button">
          <a-radio v-if="capabilities?.order_types?.includes(OrderType.MARKET)" :value="OrderType.MARKET">市价</a-radio>
          <a-radio v-if="capabilities?.order_types?.includes(OrderType.LIMIT)" :value="OrderType.LIMIT">限价</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item v-if="manualForm.order_type === OrderType.LIMIT" label="成交策略">
        <a-select v-model="manualForm.fill_policy">
          <a-option
            v-for="policy in capabilities?.fill_policies || [FillPolicy.GTC, FillPolicy.IOC, FillPolicy.FOK]"
            :key="policy"
            :value="policy"
            >{{ fillPolicyLabels[policy] }}</a-option
          >
        </a-select>
      </a-form-item>
      <a-form-item v-if="manualForm.order_type === OrderType.LIMIT" label="限价" required>
        <a-input v-model="manualForm.limit_price" />
      </a-form-item>
      <a-form-item :label="byAmount ? '金额' : '数量'" required :extra="amountHint">
        <a-input v-if="byAmount" v-model="amount" aria-label="金额" @input="applyAmount">
          <template #suffix>{{ logical.settlement_asset }}</template>
        </a-input>
        <a-input v-else v-model="manualForm.quantity" aria-label="数量" @input="closing = false" />
        <a-link class="amount-toggle" :disabled="!byAmount && !orderPrice" @click="toggleAmount">{{
          byAmount ? "按数量" : "按金额"
        }}</a-link>
      </a-form-item>
      <a-form-item label="原因" required><a-input v-model="manualForm.reason" /></a-form-item>
      <a-form-item label="提交截止时间">
        <ZonedDatePicker v-model="manualForm.deadline_at" :zone="displayZone" allow-clear style="width: 100%" />
      </a-form-item>
    </a-form>
    <p v-if="tier.requiresName && orderSummary" class="order-summary">本次订单：{{ orderSummary }}</p>
    <a-form v-if="tier.requiresName" :model="{}" layout="vertical">
      <a-form-item :label="`输入组合名称「${logical.name}」确认`">
        <a-input v-model="typedName" autocomplete="off" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import { RequestError } from "@/api/http";
import { ErrorCode } from "@/api/ret-info";
import {
  ControlMode,
  FillPolicy,
  OrderSide,
  OrderType,
  getExecutionCapabilities,
  getInstrumentQuote,
  listTradableInstruments,
  submitOrder
} from "@/api/trade";
import type {
  ExecutionCapabilities,
  GetInstrumentQuoteRsp,
  LogicalAccount,
  SubmitOrderReq,
  TradableInstrument,
  TradingAccount
} from "@/api/trade";
import { createClientId } from "@/utils/client-id";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { formatInstant, toInstantMs } from "@/utils/time-zone";
import EnvMark from "@/components/trade-confirm/env-mark.vue";
import ZonedDatePicker from "@/components/zoned-date-picker/zoned-date-picker.vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { confirmTier, nameConfirmed, type Environment } from "@/components/trade-confirm/environment";
import { instrumentName, marketLabel, marketOfInstrument } from "../shared/markets";
import { fmtMoney, fmtPrice, fmtQtyShort } from "../shared/format";
import { floorToStep, instrumentRuleHint, orderRuleError } from "../shared/order-rules";
import type { PositionSnapshot } from "../shared/position-snapshot";
import type { OrderPrefill } from "./context";
import type { ActionTracker } from "./action-tracker";

defineOptions({ name: "trading-order-dialog" });

// 截止时间按当前空间登记的时区选择
const displayZone = useDisplayZone();

const props = defineProps<{
  logical: LogicalAccount;
  accounts: ReadonlyMap<string, TradingAccount>;
  /** 组合的实际持仓：显示所选账户、标的的当前持仓，平仓按它填方向和数量 */
  snapshot: PositionSnapshot;
  env: Environment;
  tracker: ActionTracker;
}>();
const emit = defineEmits<{ submitted: [] }>();

const visible = ref(false);
const submitting = ref(false);
const submissionError = ref("");
const typedName = ref("");
const memberId = ref("");
const capabilities = ref<ExecutionCapabilities | null>(null);
const instruments = ref<TradableInstrument[]>([]);
// 下单能力或可交易标的读取失败：订单类型、标的会是空的，要在对话框里说明原因并给重试，不能等提交时才提示。
const memberLoadError = ref("");
const pendingSubmission = ref<SubmitOrderReq | null>(null);
const capabilityRequests = createLatestRequestGuard();
const fillPolicyLabels: Record<FillPolicy, string> = {
  [FillPolicy.UNSPECIFIED]: "",
  [FillPolicy.GTC]: "一直有效（GTC）",
  [FillPolicy.IOC]: "立即成交（IOC）",
  [FillPolicy.FOK]: "全部成交（FOK）"
};

const manualForm = reactive({
  action_id: "",
  trading_account_id: "",
  client_order_id: "",
  instrument_id: "",
  order_type: OrderType.MARKET as typeof OrderType.MARKET | typeof OrderType.LIMIT,
  fill_policy: FillPolicy.UNSPECIFIED as FillPolicy,
  side: OrderSide.BUY as typeof OrderSide.BUY | typeof OrderSide.SELL,
  quantity: "",
  limit_price: "",
  reason: "",
  // 毫秒时刻，按空间时区选择；不填为 null
  deadline_at: null as number | null
});

const tier = computed(() => confirmTier(props.env));
const nameOk = computed(() => nameConfirmed(tier.value, typedName.value, props.logical.name));
const orderEntryLabel = computed(() => (props.logical.control_mode === ControlMode.MANUAL ? "下单" : "接管并下单"));
const selectedInstrument = computed(() => instruments.value.find(item => item.instrument_id === manualForm.instrument_id));
// 生产环境确认前再看一眼订单内容：方向、标的、数量、限价或市价，以及下在哪个执行账户上（只有一个成员时上面不显示账户选择）
const orderSummary = computed(() => {
  const id = manualForm.instrument_id;
  const quantity = manualForm.quantity.trim();
  if (!id || !quantity) return "";
  const side = manualForm.side === OrderSide.BUY ? "买入" : "卖出";
  const price = manualForm.order_type === OrderType.LIMIT ? `限价 ${manualForm.limit_price.trim() || "未填"}` : "市价";
  const account = props.accounts.get(memberId.value)?.name || memberId.value;
  return `${side} ${instrumentName(id)} · ${marketLabel(marketOfInstrument(id))} ${quantity}，${price}，执行账户 ${account}`;
});

// ---- 报价、持仓与按金额换算 ----
const quote = ref<GetInstrumentQuoteRsp | null>(null);
const quoteLoading = ref(false);
const quoteError = ref("");
const quoteRequests = createLatestRequestGuard();
const byAmount = ref(false);
const amount = ref("");
/** 报价的时刻：弹窗开久了价格会旧，点它重新读。 */
const quoteTime = computed(() =>
  toInstantMs(quote.value?.source_time) === null ? "刷新" : formatInstant(quote.value?.source_time, displayZone.value, "clock")
);
const lastPrice = computed(() => Number(quote.value?.last || quote.value?.ask || quote.value?.bid) || 0);
/** 换算用的价格：限价单用填的限价，市价单买按卖一、卖按买一，没有时用最新价；都没有为 0。 */
const orderPrice = computed(() => {
  if (manualForm.order_type === OrderType.LIMIT && Number(manualForm.limit_price) > 0) return Number(manualForm.limit_price);
  const side = manualForm.side === OrderSide.BUY ? quote.value?.ask : quote.value?.bid;
  return Number(side) || lastPrice.value;
});
const held = computed(() =>
  [...props.snapshot.swapPositions, ...props.snapshot.spotHoldings].find(
    item => item.trading_account_id === memberId.value && item.instrument_id === manualForm.instrument_id
  )
);
const heldQuantity = computed(() => Number(held.value?.signed_quantity) || 0);
/** 现货、股票可卖的比持仓少时写出来：平仓只会填可卖的部分。 */
const sellableText = computed(() => {
  const sellable = held.value?.sellable;
  return sellable && Number(sellable) < heldQuantity.value ? fmtQtyShort(Number(sellable)) : "";
});
const availableFunds = computed(() => props.accounts.get(memberId.value)?.snapshot?.available_funds);
/** 数量下面一行：约多少钱、占组合权益多少；按金额填时再写换算出的数量。 */
const amountHint = computed(() => {
  const quantity = Number(manualForm.quantity);
  if (closing.value && !(quantity > 0)) return "现在没有可以卖出的数量：当天买入、被挂单占用，或不足一个数量步长";
  if (!orderPrice.value || !(quantity > 0)) {
    const tooSmall = byAmount.value && Number(amount.value) > 0 && orderPrice.value > 0 && selectedInstrument.value;
    return tooSmall ? "金额不够一个数量步长" : "";
  }
  const value = quantity * orderPrice.value;
  const equity = Number(props.logical.total_equity);
  const share = equity > 0 ? `，占权益 ${((value / equity) * 100).toFixed(1)}%` : "";
  return `${byAmount.value ? `数量 ${manualForm.quantity}，` : ""}约 ${fmtMoney(value)} ${props.logical.settlement_asset}${share}`;
});

async function loadQuote() {
  const request = quoteRequests.begin();
  quote.value = null;
  quoteError.value = "";
  const instrumentId = manualForm.instrument_id;
  if (!visible.value || !memberId.value || !instrumentId) return;
  quoteLoading.value = true;
  try {
    const rsp = await getInstrumentQuote(memberId.value, instrumentId);
    if (request.isLatest()) quote.value = rsp;
  } catch {
    // 报价只用来换算金额，读不到不挡下单
    if (request.isLatest()) quoteError.value = "没有读到，不能按金额填";
  } finally {
    if (request.isLatest()) quoteLoading.value = false;
  }
}
watch([visible, memberId, () => manualForm.instrument_id], () => void loadQuote());

function applyAmount() {
  // 结果不明的原请求已经定下数量，重开弹窗刷新报价时不能改
  if (!byAmount.value || pendingSubmission.value) return;
  const value = Number(amount.value);
  const step = selectedInstrument.value?.quantity_step;
  manualForm.quantity = value > 0 && orderPrice.value && step ? floorToStep(value / orderPrice.value, step) : "";
}
// 金额不变，换标的、换方向、改限价或报价刷新后数量跟着重算
watch([orderPrice, selectedInstrument], applyAmount);

function toggleAmount() {
  closing.value = false;
  if (!byAmount.value && !orderPrice.value) return;
  byAmount.value = !byAmount.value;
  const value = Number(manualForm.quantity) * orderPrice.value;
  if (byAmount.value) amount.value = value > 0 ? value.toFixed(2) : "";
}

// 点了“平仓”、数量还没被改过：标的规则晚于点击读到时，按步长重算一次
const closing = ref(false);
/**
 * 平掉所选账户里这个标的的持仓：方向与持仓相反。现货、股票只能卖可卖的部分（扣掉挂单占用和当天买入的），
 * 现货再按数量步长去掉卖不出的零头；股票的零股可以一次卖完，不取整。
 */
function fillClose() {
  if (!held.value || !heldQuantity.value) return;
  closing.value = true;
  byAmount.value = false;
  manualForm.side = heldQuantity.value > 0 ? OrderSide.SELL : OrderSide.BUY;
  const quantity = (held.value.sellable || held.value.signed_quantity).replace(/^-/, "");
  const step = selectedInstrument.value?.quantity_step;
  const spot = marketOfInstrument(manualForm.instrument_id) === "spot";
  const closable = spot && step ? floorToStep(Number(quantity), step) : quantity;
  manualForm.quantity = Number(closable) > 0 ? closable : "";
}
watch(selectedInstrument, () => {
  if (closing.value) fillClose();
});

/** 换了标的：上一个标的的限价和数量不能留着；按金额时金额不变，数量按新标的重算。 */
function clearDraft() {
  closing.value = false;
  manualForm.limit_price = "";
  if (!byAmount.value) manualForm.quantity = "";
}
function changeMember() {
  clearDraft();
  loadMember();
}

const memberOptions = computed(() =>
  (props.logical.members || [])
    .filter(member => member.enabled)
    .map(member => ({
      id: member.trading_account_id,
      label: props.accounts.get(member.trading_account_id)?.name || member.trading_account_id
    }))
);

watch(
  () => manualForm.order_type,
  type => {
    if (type === OrderType.LIMIT && !manualForm.fill_policy) manualForm.fill_policy = FillPolicy.GTC;
  }
);
// 关闭或切换组合时放弃未确认的请求之外的草稿状态：结果不明的请求保留，不能丢掉它的编号
watch(
  () => props.logical.logical_account_id,
  () => {
    visible.value = false;
    pendingSubmission.value = null;
    submissionError.value = "";
  }
);

function loadMember() {
  const accountId = memberId.value;
  manualForm.trading_account_id = accountId;
  manualForm.instrument_id = "";
  capabilities.value = null;
  instruments.value = [];
  memberLoadError.value = "";
  const request = capabilityRequests.begin();
  const failed = (cause: unknown) => {
    if (request.isLatest()) memberLoadError.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
  };
  getExecutionCapabilities(accountId)
    .then(response => {
      if (!request.isLatest()) return;
      capabilities.value = response.capabilities;
      // 场所不支持当前选中的下单方式时（A 股只有限价），改成它支持的第一种，不能让隐藏的市价单被提交
      const types = response.capabilities?.order_types || [];
      if (types.length && !types.includes(manualForm.order_type)) {
        manualForm.order_type = types[0] as typeof OrderType.MARKET | typeof OrderType.LIMIT;
      }
    })
    .catch(failed);
  listTradableInstruments(accountId)
    .then(response => {
      if (request.isLatest()) instruments.value = response.instruments || [];
    })
    .catch(failed);
}

/** 打开下单对话框。有结果不明的旧请求时，只能对同一个执行账户重试原请求。 */
function openManual(accountId: string, instrumentId = "", prefill: OrderPrefill = {}) {
  if (!([ControlMode.STRATEGY, ControlMode.MANUAL] as ControlMode[]).includes(props.logical.control_mode)) return;
  if (pendingSubmission.value) {
    const pending = pendingSubmission.value;
    if (pending.trading_account_id !== accountId || pending.logical_account_id !== props.logical.logical_account_id) {
      Message.warning("另一个账户的请求仍待确认，请先查询原操作");
      return;
    }
    visible.value = true;
    props.tracker.start(pending.action_id, observed => {
      if (pendingSubmission.value?.action_id === observed.action_id) {
        pendingSubmission.value = null;
        visible.value = false;
      }
    });
    return;
  }
  submissionError.value = "";
  typedName.value = "";
  props.tracker.reset();
  Object.assign(manualForm, {
    action_id: createClientId(),
    client_order_id: createClientId().replace(/-/g, ""),
    order_type: OrderType.MARKET,
    fill_policy: FillPolicy.UNSPECIFIED,
    side: prefill.side ?? OrderSide.BUY,
    quantity: prefill.quantity ?? "",
    limit_price: "",
    reason: "手工下单",
    deadline_at: null
  });
  byAmount.value = false;
  closing.value = false;
  amount.value = "";
  memberId.value = accountId;
  loadMember();
  manualForm.instrument_id = instrumentId;
  if (prefill.close) fillClose();
  visible.value = true;
}

/** 从页头进入：只有一个启用成员就直接用它，否则用第一个。 */
function open(instrumentId = "", accountId = "", prefill: OrderPrefill = {}) {
  const first = accountId || memberOptions.value[0]?.id;
  if (!first) {
    Message.warning("组合里没有启用的执行账户");
    return;
  }
  openManual(first, instrumentId, prefill);
}

async function submitManual() {
  if (submitting.value || !([ControlMode.STRATEGY, ControlMode.MANUAL] as ControlMode[]).includes(props.logical.control_mode))
    return false;
  if (
    !manualForm.action_id.trim() ||
    !manualForm.client_order_id.trim() ||
    !manualForm.instrument_id.trim() ||
    !manualForm.quantity.trim() ||
    !manualForm.reason.trim() ||
    (manualForm.order_type === OrderType.LIMIT && !manualForm.limit_price.trim())
  ) {
    Message.warning("请填写所有必填字段");
    return false;
  }
  if (!pendingSubmission.value && !capabilities.value?.can_place_order) {
    Message.warning(capabilities.value?.unavailable_reason || "账户下单能力尚未确认");
    return false;
  }
  if (!pendingSubmission.value) {
    const limitPrice = manualForm.order_type === OrderType.LIMIT ? manualForm.limit_price : undefined;
    const oddLotSell = marketOfInstrument(manualForm.instrument_id.trim()) === "equity" && manualForm.side === OrderSide.SELL;
    const ruleError = orderRuleError(manualForm.quantity, limitPrice, selectedInstrument.value, oddLotSell);
    if (ruleError) {
      Message.warning(ruleError);
      return false;
    }
    const deadline = manualForm.deadline_at ?? undefined;
    if (deadline !== undefined && deadline <= Date.now()) {
      Message.warning("提交截止时间必须晚于当前时间");
      return false;
    }
    const instrumentId = manualForm.instrument_id.trim().toUpperCase();
    const market = marketOfInstrument(instrumentId);
    pendingSubmission.value = {
      ...manualForm,
      logical_account_id: props.logical.logical_account_id,
      action_id: manualForm.action_id.trim(),
      client_order_id: manualForm.client_order_id.trim(),
      instrument_id: instrumentId,
      market_type: market,
      quantity: manualForm.quantity.trim(),
      fill_policy: manualForm.order_type === OrderType.MARKET ? FillPolicy.UNSPECIFIED : manualForm.fill_policy,
      limit_price: manualForm.order_type === OrderType.LIMIT ? manualForm.limit_price.trim() : undefined,
      reason: manualForm.reason.trim(),
      deadline_at: deadline === undefined ? undefined : String(deadline)
    };
  }
  const pending = pendingSubmission.value;
  const tracker = props.tracker;
  submitting.value = true;
  submissionError.value = "";
  try {
    // 要不要先暂停组合由后端按控制模式决定，两种组合都走这一个接口
    const rsp = await submitOrder(pending);
    if (props.logical.logical_account_id !== pending.logical_account_id) return true;
    pendingSubmission.value = null;
    tracker.action.value = rsp.action;
    tracker.submittedOrder.value = rsp.order?.order_id ? rsp.order : null;
    visible.value = false;
    tracker.start(rsp.action.action_id);
    emit("submitted");
    return true;
  } catch (error) {
    if (props.logical.logical_account_id !== pending.logical_account_id) return false;
    submissionError.value = error instanceof Error ? error.message : "请求未确认";
    // 业务失败才带响应体；网络与 HTTP 失败都可能已被受理，走下面的“未确认”
    const requestError = error instanceof RequestError ? error : undefined;
    const response = requestError?.response;
    if (response) {
      if (response.action?.action_id === pending.action_id) {
        tracker.action.value = response.action;
        tracker.submittedOrder.value = response.order?.order_id ? response.order : null;
        pendingSubmission.value = null;
        visible.value = false;
        emit("submitted");
      } else if (
        !response.action &&
        requestError?.hasCode(
          ErrorCode.INVALID_PARAM,
          ErrorCode.NO_AUTH,
          ErrorCode.NO_PERMISSION,
          ErrorCode.NOT_FOUND,
          ErrorCode.CONFLICT,
          ErrorCode.SPACE_NOT_FOUND,
          ErrorCode.TRADE_SESSION_NOT_READY
        )
      ) {
        // 只有明确的受理前错误才允许修改后重填；编号保留。会话未启动（19）时请求没有发到交易所，也算受理前。
        // 缺失、系统错误和传输错误都可能已被受理。
        pendingSubmission.value = null;
        tracker.stop();
        return false;
      }
    }
    tracker.start(pending.action_id, observed => {
      if (pendingSubmission.value?.action_id === observed.action_id) {
        pendingSubmission.value = null;
        visible.value = false;
      }
    });
    return false;
  } finally {
    submitting.value = false;
  }
}

defineExpose({ open, openManual, submitManual, manualForm, visible, pendingSubmission });
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.section {
  margin-bottom: var(--moox-space-3);
}

.order-summary {
  margin: 0 0 var(--moox-space-3);
  font-size: 13px;
}

.order-facts {
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 4px 20px;
  margin: 0 0 var(--moox-space-3);
  color: var(--color-text-2);
  font-size: 13px;
}

.amount-toggle {
  flex: none;
  margin-left: var(--moox-space-2);
}

.order-env {
  margin-left: var(--moox-space-3);
  font-size: 13px;
}
</style>
