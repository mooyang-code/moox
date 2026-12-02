<template>
  <SectionBlock title="资金流水" flush>
    <template #sub>实时查询交易所，不保存（模拟盘查本地成交和资金费记录），最长 90 天</template>
    <div class="toolbar">
      <a-select v-if="memberOptions.length > 1" v-model="accountId" style="width: 150px" @change="onAccountChange">
        <a-option v-for="item in memberOptions" :key="item.id" :value="item.id">{{ item.label }}</a-option>
      </a-select>
      <a-select v-if="showMarket" v-model="market" style="width: 150px" @change="load">
        <a-option v-for="item in accountMarkets" :key="item" :value="item">{{ marketLabel(item) }}</a-option>
      </a-select>
      <ZonedRangePicker
        v-model="range"
        :zone="displayZone"
        :show-time="false"
        :allow-clear="false"
        style="width: 320px"
        @update:model-value="load"
      />
      <a-select v-model="typeFilter" placeholder="全部类型" allow-clear style="width: 150px">
        <a-option v-for="item in ledgerTypeOptions" :key="item.value" :value="item.value">{{ item.label }}</a-option>
      </a-select>
      <a-button :loading="loading" @click="load">查询</a-button>
    </div>
    <!-- 合计只在取全了时间范围内的全部记录时显示；只取到一部分时不算合计 -->
    <dl v-if="!unsupported && !error && !hasMore && entries.length" class="tx-facts tx-num">
      <div v-for="item in ledgerTotals" :key="item.label">
        <dt>{{ item.label }}</dt>
        <dd>
          <template v-if="item.amounts.length">
            <span v-for="(amount, idx) in item.amounts" :key="amount.asset" :class="item.colored ? pnlClass(amount.value) : ''"
              >{{ idx ? " · " : "" }}{{ fmtSigned(amount.value) }}<small>{{ amount.asset }}</small></span
            >
          </template>
          <template v-else>—</template>
        </dd>
      </div>
      <div>
        <dt>记录</dt>
        <dd>{{ entries.length }}<small>条</small></dd>
      </div>
    </dl>
    <a-alert v-if="unsupported" type="info" class="alert">
      这个账户的交易所没有资金流水接口，不显示资金流水。订单和成交照常可查。
    </a-alert>
    <a-alert v-else-if="error" type="warning" class="alert">{{ error }}</a-alert>
    <a-alert v-else-if="hasMore" type="info" class="alert">
      只取到时间范围内最新的 {{ entries.length }} 条{{
        typeFilter ? "，类型筛选只在这些记录里进行" : ""
      }}；更早的记录请缩小时间范围后查询。这里不显示合计，取到的只是一部分。
    </a-alert>
    <a-table
      :bordered="{ cell: true }"
      :data="visibleEntries"
      :loading="loading"
      :pagination="{ pageSize: 20 }"
      row-key="id"
      size="small"
    >
      <template #columns>
        <a-table-column title="时间" :width="190">
          <template #cell="{ record }"
            ><span class="tx-muted tx-nowrap">{{ formatInstant(record.time, displayZone) }}</span></template
          >
        </a-table-column>
        <a-table-column title="类型" :width="110">
          <template #cell="{ record }">{{ ledgerTypeLabel(record.type) }}</template>
        </a-table-column>
        <a-table-column title="资产" data-index="asset" :width="80" />
        <a-table-column title="金额" :width="150" align="right">
          <template #cell="{ record }">
            <span class="tx-num" :class="amountClass(record.amount)">{{ fmtSigned(record.amount, 6) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="标的" :width="140">
          <template #cell="{ record }">{{ record.exchange_symbol || "—" }}</template>
        </a-table-column>
        <a-table-column title="交易所原始类型">
          <template #cell="{ record }"
            ><span class="tx-muted tx-mono">{{ record.info || record.exchange_type || "—" }}</span></template
          >
        </a-table-column>
      </template>
    </a-table>
  </SectionBlock>
</template>

<script setup lang="ts">
import { computed, inject, ref, watch } from "vue";
import { ExecutionMode, getExecutionCapabilities, listAccountLedger, type LedgerEntry, type MarketType } from "@/api/trade";
import { fmtSigned, pnlClass } from "../shared/format";
import {
  amountClass,
  defaultLedgerMarket,
  defaultLedgerRange,
  ledgerRangeError,
  ledgerTypeLabel,
  ledgerTypeOptions
} from "../shared/ledger";
import { marketLabel } from "../shared/markets";
import SectionBlock from "../shared/section-block.vue";
import ZonedRangePicker from "@/components/zoned-date-picker/zoned-range-picker.vue";
import { detailContextKey } from "./context";
import { formatInstant } from "@/utils/time-zone";
import { useDisplayZone } from "@/hooks/useDisplayZone";

// 交易页的时间按当前空间登记的时区显示
const displayZone = useDisplayZone();
const { logical, accounts } = inject(detailContextKey)!;

// 一次最多取的条数：多了交易所要连续翻页，容易撞上限频和超时。
const LEDGER_LIMIT = 500;

const accountId = ref("");
const market = ref<MarketType>("spot");
const range = ref<[number, number] | null>(defaultLedgerRange(displayZone.value));
const typeFilter = ref<string>();
const entries = ref<LedgerEntry[]>([]);
const hasMore = ref(false);
const loading = ref(false);
const error = ref("");
let token = 0;

const memberOptions = computed(() =>
  (logical.value.members || [])
    .filter(member => accounts.value.has(member.trading_account_id))
    .map(member => ({ id: member.trading_account_id, label: accounts.value.get(member.trading_account_id)!.name }))
);
const accountMarkets = computed(() => accounts.value.get(accountId.value)?.markets || []);
// 模拟盘由本地成交和资金费记录生成流水，不指定市场时返回全部市场，下拉没有作用
const showMarket = computed(
  () => accountMarkets.value.length > 1 && accounts.value.get(accountId.value)?.execution_mode !== ExecutionMode.PAPER
);
// 后端给的“能否查流水”标志（账户级）；false 时不发请求，直接说明
const supportedByAccount = ref<Record<string, boolean>>({});
const unsupported = computed(() => supportedByAccount.value[accountId.value] === false);
const visibleEntries = computed(() =>
  typeFilter.value ? entries.value.filter(entry => entry.type === typeFilter.value) : entries.value
);

function onAccountChange() {
  market.value = defaultLedgerMarket(accountMarkets.value);
  void load();
}

async function load() {
  const current = ++token;
  if (!accountId.value) return;
  const rangeError = ledgerRangeError(range.value);
  if (rangeError) {
    entries.value = [];
    hasMore.value = false;
    error.value = rangeError;
    return;
  }
  loading.value = true;
  error.value = "";
  try {
    if (supportedByAccount.value[accountId.value] === undefined) {
      const id = accountId.value;
      const capability = await getExecutionCapabilities(id).catch(() => undefined);
      if (current !== token) return;
      // proto3 的 false 不出现在 JSON 里，没有这个字段就是不支持；读不到标志时照常查询，由后端说明原因
      if (capability) supportedByAccount.value = { ...supportedByAccount.value, [id]: Boolean(capability.capabilities.ledger) };
    }
    if (unsupported.value) {
      entries.value = [];
      hasMore.value = false;
      return;
    }
    const rsp = await listAccountLedger({
      trading_account_id: accountId.value,
      // 账户只开通一个市场时可以省略，多个市场时必须指明；模拟盘不看市场
      market_type: showMarket.value ? market.value : undefined,
      // 结束是所选最后一天的次日零点，可能晚于现在：截到现在再给交易所
      start_time: String(range.value![0]),
      end_time: String(Math.min(range.value![1], Date.now())),
      limit: LEDGER_LIMIT
    });
    if (current !== token) return;
    entries.value = rsp.entries || [];
    hasMore.value = Boolean(rsp.has_more);
  } catch (cause) {
    if (current !== token) return;
    entries.value = [];
    hasMore.value = false;
    // 不支持的市场直接显示后端给的原因，不自己猜哪个市场支持。
    error.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    if (current === token) loading.value = false;
  }
}

watch(
  () => logical.value.logical_account_id,
  () => {
    accountId.value = memberOptions.value[0]?.id ?? "";
    market.value = defaultLedgerMarket(accountMarkets.value);
    range.value = defaultLedgerRange(displayZone.value);
    typeFilter.value = undefined;
    void load();
  },
  { immediate: true }
);

/** 按类型、资产合计金额（资金费、手续费、已实现盈亏），给上方的一行汇总用。 */
const LEDGER_TOTAL_TYPES = [
  { type: "FUNDING_FEE", label: "资金费", colored: true },
  { type: "FEE", label: "手续费", colored: false },
  { type: "REALIZED_PNL", label: "已实现盈亏", colored: true }
] as const;
const ledgerTotals = computed(() =>
  LEDGER_TOTAL_TYPES.map(item => {
    const byAsset = new Map<string, number>();
    for (const entry of entries.value) {
      if (entry.type !== item.type) continue;
      const value = Number(entry.amount);
      if (Number.isFinite(value)) byAsset.set(entry.asset, (byAsset.get(entry.asset) ?? 0) + value);
    }
    return { ...item, amounts: [...byAsset.entries()].map(([asset, value]) => ({ asset, value })) };
  })
);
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

.alert {
  width: auto;
  margin: 0 16px var(--moox-space-3);
}
</style>
