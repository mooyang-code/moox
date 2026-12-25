<template>
  <SectionBlock title="持仓与目标" flush>
    <template #sub>{{
      stockMode
        ? "按股票一行；差额按最新价折算成金额，可卖是扣掉冻结和当日买入后的数量"
        : "按币一行，现货和永续合在一行；差额按标记价折算成金额"
    }}</template>
    <dl class="facts tx-num">
      <div>
        <dt>持仓</dt>
        <dd>
          {{ summary.holding }}<small>{{ stockMode ? "只股票" : "个币" }}</small>
        </dd>
      </div>
      <div>
        <dt>多头</dt>
        <dd>
          {{ fmtMoney(summary.longNotional) }}<small v-if="equity">占权益 {{ ratioText(summary.longNotional) }}</small>
        </dd>
      </div>
      <div v-if="!stockMode">
        <dt>空头</dt>
        <dd>
          {{ fmtMoney(summary.shortNotional) }}<small v-if="equity">占权益 {{ ratioText(summary.shortNotional) }}</small>
        </dd>
      </div>
      <div v-if="logical.control_mode === ControlMode.STRATEGY">
        <dt>未到位</dt>
        <dd v-if="targetFailed && !target">—</dd>
        <dd v-else :class="summary.off ? 'tx-warn' : ''">
          {{ summary.off
          }}<small
            >个<template v-if="summary.offAmount">，还差 {{ fmtMoney(summary.offAmount) }}</template></small
          >
        </dd>
      </div>
    </dl>
    <div class="toolbar">
      <a-radio-group v-model="filter" type="button" size="small" @change="page = 1">
        <a-radio v-for="item in filters" :key="item.key" :value="item.key">{{ item.label }} {{ item.count }}</a-radio>
      </a-radio-group>
      <a-input-search
        v-model="search"
        allow-clear
        size="small"
        :placeholder="stockMode ? '搜索股票代码' : '搜索币'"
        style="width: 180px"
        @input="page = 1"
      />
    </div>
    <a-table
      row-key="coin"
      size="small"
      :data="rows"
      :bordered="false"
      :pagination="rows.length > 50 ? { pageSize: 50, current: page, showTotal: true } : false"
      :scroll="{ x: 1120 }"
      @page-change="(value: number) => (page = value)"
    >
      <template #columns>
        <a-table-column
          :title="stockMode ? '股票' : '币'"
          data-index="coin"
          :width="100"
          :sortable="{ sortDirections: ['ascend', 'descend'] }"
        >
          <template #cell="{ record }">
            <a-link v-if="cryptoMode" class="tx-nowrap" @click="openReview(record.coin)">
              <strong>{{ record.coin }}</strong>
            </a-link>
            <strong v-else class="tx-nowrap">{{ record.coin }}</strong>
            <div class="sub tx-muted">{{ sidesText(record) }}</div>
          </template>
        </a-table-column>
        <a-table-column
          :title="`市值（${logical.settlement_asset}）`"
          data-index="value"
          :width="140"
          align="right"
          :sortable="{ sortDirections: ['descend', 'ascend'], defaultSortOrder: 'descend' }"
        >
          <template #cell="{ record }">
            <span class="tx-num">{{ record.value ? fmtMoney(record.value) : "—" }}</span>
          </template>
        </a-table-column>
        <a-table-column title="占权益" :width="74" align="right">
          <template #cell="{ record }">
            <span class="tx-num">{{ record.value && equity ? ratioText(record.value) : "—" }}</span>
          </template>
        </a-table-column>
        <a-table-column title="持仓" :width="130" align="right">
          <template #cell="{ record }">
            <span class="tx-num">{{ holdingText(record) }}</span>
            <div v-for="line in splitLines(record)" :key="line" class="sub tx-muted tx-num tx-nowrap">{{ line }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="logical.control_mode === ControlMode.STRATEGY" title="目标" :width="120" align="right">
          <template #cell="{ record }">
            <span class="tx-num">{{ targetCellText(record) }}</span>
            <div v-for="line in targetSplitLines(record)" :key="line" class="sub tx-muted tx-num tx-nowrap">{{ line }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="logical.control_mode === ControlMode.STRATEGY" title="差额" :width="176" align="right">
          <template #cell="{ record }">
            <span v-if="record.state === 'blocked'" class="tx-bad">未执行：{{ record.blockedReason }}</span>
            <span v-else-if="record.state === 'extra'" class="tx-warn">不在目标内</span>
            <a-tooltip
              v-else-if="record.state === 'unknown'"
              content="后端没有给出这个标的是否到位的结论：判断要用的报价不在缓存里（组合暂停、目标过期或休市时常见），或读取失败"
            >
              <span class="tx-warn">未知</span>
            </a-tooltip>
            <template v-else>
              <template v-if="gapLines(record).some(line => line.off)">
                <div v-for="line in gapLines(record).filter(item => item.off)" :key="line.market" class="tx-num tx-warn">
                  {{ showSpot && showSwap ? `${line.market === "spot" ? spotTitle : "永续"} ` : "" }}还差{{
                    line.side === "buy" ? "买" : "卖"
                  }}
                  {{ line.amount !== null ? fmtMoney(line.amount) : fmtQtyShort(line.quantity) }}
                  <div class="sub tx-muted">{{ fmtQtyShort(line.quantity) }} {{ record.coin }}</div>
                </div>
              </template>
              <!-- 后端判未到位、但差额合计为 0 或目标是保持（例如两个成员一多一空）：写出哪个市场未到位，不能写成已到位 -->
              <template v-else-if="record.state === 'off'">
                <div v-if="record.offSpot" class="tx-warn">{{ spotTitle }} 未到位</div>
                <div v-if="record.offSwap" class="tx-warn">永续 未到位</div>
              </template>
              <span v-else-if="record.targetSpot?.hold || record.targetSwap?.hold" class="tx-muted">保持</span>
              <span v-else class="tx-muted">已到位</span>
            </template>
            <div v-if="record.settledReason" class="sub tx-muted">{{ record.settledReason }}</div>
            <div v-if="record.deferredReason" class="sub tx-muted">顺延：{{ record.deferredReason }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="showSwap" title="开仓均价" :width="100" align="right">
          <template #cell="{ record }">
            <span class="tx-num">{{ record.entrySwap ? fmtPrice(record.entrySwap) : "—" }}</span>
          </template>
        </a-table-column>
        <a-table-column
          title="未实现盈亏"
          data-index="unrealizedPnl"
          :width="120"
          align="right"
          :sortable="{ sortDirections: ['descend', 'ascend'] }"
        >
          <template #cell="{ record }">
            <span class="tx-num" :class="pnlClass(record.unrealizedPnl)">{{ fmtSigned(record.unrealizedPnl) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="cryptoMode ? 170 : 130" align="right" :fixed="isNarrow ? undefined : 'right'">
          <template #cell="{ record }">
            <a-space :size="0">
              <a-button v-if="cryptoMode" size="mini" type="text" @click="openReview(record.coin)">复盘</a-button>
              <a-dropdown
                v-if="orderHints(record).length > 1"
                trigger="click"
                @select="(market: unknown) => openRowOrderByMarket(record, String(market))"
              >
                <a-button size="mini" type="text" :disabled="!canOrder">下单</a-button>
                <template #content>
                  <a-doption
                    v-for="hint in orderHints(record)"
                    :key="hint.market"
                    :value="hint.market"
                    :disabled="!memberFor(record, hint)"
                    >{{ marketLabel(hint.market) }}</a-doption
                  >
                </template>
              </a-dropdown>
              <a-button
                v-else-if="orderHints(record).length === 1"
                size="mini"
                type="text"
                :disabled="!canOrder || !memberFor(record, orderHints(record)[0])"
                @click="openRowOrder(record, orderHints(record)[0])"
                >下单</a-button
              >
              <a-dropdown
                v-if="closeHints(record).length > 1"
                trigger="click"
                @select="(market: unknown) => closeRow(record, String(market))"
              >
                <a-button size="mini" type="text" :disabled="!canOrder">平仓</a-button>
                <template #content>
                  <a-doption
                    v-for="hint in closeHints(record)"
                    :key="hint.market"
                    :value="hint.market"
                    :disabled="!closeMemberFor(record, hint)"
                    >{{ marketLabel(hint.market) }}</a-doption
                  >
                </template>
              </a-dropdown>
              <a-button
                v-else-if="closeHints(record).length === 1"
                size="mini"
                type="text"
                :disabled="!canOrder || !closeMemberFor(record, closeHints(record)[0])"
                :title="closeMemberFor(record, closeHints(record)[0]) ? undefined : '持仓所在的执行账户已停用'"
                @click="closeRow(record, closeHints(record)[0].market)"
                >平仓</a-button
              >
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <a-alert v-if="target?.last_error" type="warning" class="alert">{{ target.last_error }}</a-alert>
    <AssetReviewDrawer
      v-if="cryptoMode"
      v-model:visible="reviewVisible"
      :asset="reviewAsset"
      :logical-account-id="logical.logical_account_id"
      :settlement-asset="logical.settlement_asset"
    />
  </SectionBlock>
</template>

<script setup lang="ts">
import { useWindowSize } from "@vueuse/core";
import { computed, inject, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ControlMode } from "@/api/trade";
import { fmtMoney, fmtPercent, fmtPrice, fmtQtyShort, fmtSigned, pnlClass } from "../shared/format";
import { marketLabel } from "../shared/markets";
import AssetReviewDrawer from "../shared/asset-review-drawer.vue";
import SectionBlock from "../shared/section-block.vue";
import { useSpaceStore } from "@/store/modules/space";
import { isCryptoSpace } from "../exposure-model";
import { detailContextKey } from "./context";
import {
  cleanNumber,
  filterCoinRows,
  gapLines,
  hasSpotSide,
  hasSwapSide,
  largestHolder,
  positionSummary,
  rowOrderHints,
  type CoinRow,
  type OrderHint,
  type PositionFilter
} from "./positions-model";
import { logicalEquity } from "./detail-model";

const { logical, accounts, target, targetFailed, coinRows, flattenRunning, openOrder } = inject(detailContextKey)!;
// 窄屏时右侧操作列不固定，不然会盖住数据列
const { width: viewportWidth } = useWindowSize();
const isNarrow = computed(() => viewportWidth.value < 768);
const route = useRoute();

const router = useRouter();
const filter = ref<PositionFilter>(route.query.filter === "off" ? "off" : "all");
// filter=off 只是概览“查看未到位”带过来的一次性入口：读到后从地址里去掉，之后切换筛选、换页签都不再带着它
if (route.query.filter !== undefined) void router.replace({ query: { ...route.query, filter: undefined } });
const search = ref("");
const page = ref(1);

const filters = computed(() => [
  { key: "all" as const, label: "全部", count: coinRows.value.length },
  ...(logical.value.control_mode === ControlMode.STRATEGY && !(targetFailed.value && !target.value)
    ? [{ key: "off" as const, label: "未到位", count: filterCoinRows(coinRows.value, "off", "").length }]
    : []),
  { key: "holding" as const, label: "有持仓", count: filterCoinRows(coinRows.value, "holding", "").length }
]);
const rows = computed(() => filterCoinRows(coinRows.value, filter.value, search.value));
// 股票组合（A 股、港股）：一列股票、加“可卖”列，没有永续
const stockMode = computed(() => Boolean(logical.value.markets?.includes("equity")));
const spotTitle = computed(() => (stockMode.value ? "股票" : "现货"));
// 组合里完全没有现货（或永续）一侧的目标和持仓时，不显示那一侧的列
const showSpot = computed(() => stockMode.value || hasSpotSide(coinRows.value));
const showSwap = computed(() => !stockMode.value && hasSwapSide(coinRows.value));
const canOrder = computed(
  () =>
    (logical.value.control_mode === ControlMode.STRATEGY || logical.value.control_mode === ControlMode.MANUAL) &&
    !flattenRunning.value
);

const summary = computed(() => positionSummary(coinRows.value));
const equity = computed(() => logicalEquity(logical.value));
function ratioText(value: number) {
  return equity.value ? fmtPercent(value / equity.value, 1).replace("+", "") : "—";
}

/** 这个币有哪几种持仓或目标：现货 + 永续、只有永续等。 */
function sidesText(row: CoinRow) {
  if (row.stock) return "";
  const spot = row.actualSpot !== 0 || Boolean(row.targetSpot);
  const swap = row.actualSwap !== 0 || Boolean(row.targetSwap);
  if (spot && swap) return "现货 + 永续";
  return spot ? "现货" : swap ? "永续" : "";
}
function directed(value: number) {
  const clean = cleanNumber(value);
  if (clean === 0) return "0";
  return clean > 0 ? fmtQtyShort(clean) : `空 ${fmtQtyShort(-clean)}`;
}
/** 持仓数量：现货与永续合计（永续空头为负）；只有一种时直接写那一种。 */
function holdingText(row: CoinRow) {
  if (row.stock) return row.actualSpot ? fmtQtyShort(cleanNumber(row.actualSpot)) : "—";
  if (row.actualSpot === 0 && row.actualSwap === 0) return "—";
  if (row.actualSwap === 0) return fmtQtyShort(cleanNumber(row.actualSpot));
  if (row.actualSpot === 0)
    return row.actualSwap > 0 ? `多 ${fmtQtyShort(cleanNumber(row.actualSwap))}` : directed(row.actualSwap);
  return directed(row.actualSpot + row.actualSwap);
}
/** 现货、永续都有时，在合计下面一行一个拆开写；股票写可卖数量。 */
function splitLines(row: CoinRow): string[] {
  if (row.stock) return row.actualSpot ? [`可卖 ${fmtQtyShort(row.sellable)}`] : [];
  const parts: string[] = [];
  if (row.actualSpot !== 0 && row.actualSwap !== 0) {
    parts.push(
      `${spotTitle.value} ${fmtQtyShort(cleanNumber(row.actualSpot))}`,
      `永续 ${row.actualSwap > 0 ? "多" : "空"} ${fmtQtyShort(cleanNumber(Math.abs(row.actualSwap)))}`
    );
  }
  // 现货钱包里这个币比受管数量多（有自己放进去的币）：写出钱包合计，受管之外的部分组合不动
  if (row.spotBalance > Math.abs(row.actualSpot) + 1e-12) parts.push(`现货钱包共 ${fmtQtyShort(row.spotBalance)}`);
  return parts;
}
/** 目标数量：同样把现货与永续合在一起写；两侧都有目标时在下面拆开，“保持”只标在对应那一侧。 */
function targetCellText(row: CoinRow) {
  const cells = [row.targetSpot, row.targetSwap].filter((cell): cell is NonNullable<typeof cell> => Boolean(cell));
  if (!cells.length) return "—";
  if (cells.length === 1) return cells[0].hold ? "保持" : directed(cells[0].quantity ?? 0);
  if (cells.some(cell => cell.hold)) return "见下";
  return directed(cells.reduce((sum, cell) => sum + (cell.quantity ?? 0), 0));
}
function targetSplitLines(row: CoinRow): string[] {
  if (!row.targetSpot || !row.targetSwap) return [];
  const side = (cell: NonNullable<CoinRow["targetSpot"]>) => (cell.hold ? "保持" : directed(cell.quantity ?? 0));
  return [`${spotTitle.value} ${side(row.targetSpot)}`, `永续 ${side(row.targetSwap)}`];
}
/** 启用并开通了标的所在市场的成员。 */
function candidatesFor(hint: OrderHint): string[] {
  return (logical.value.members || [])
    .filter(member => member.enabled && accounts.value.get(member.trading_account_id)?.markets?.includes(hint.market))
    .map(member => member.trading_account_id);
}
/** 下单默认的执行账户：能用的成员里这个市场持仓最大的；都没有持仓时取第一个。 */
function memberFor(row: CoinRow, hint: OrderHint): string | undefined {
  return closeMemberFor(row, hint) ?? candidatesFor(hint)[0];
}
/** 平仓只能在有持仓的账户上做：持仓在停用的账户上时没有可用的，按钮置灰，换个账户下单会变成开仓。 */
function closeMemberFor(row: CoinRow, hint: OrderHint): string | undefined {
  return largestHolder(row, hint.market, candidatesFor(hint));
}
/** 行内下单：每个有目标或有持仓的市场一个入口，带上市场、方向和与目标的差额。 */
function orderHints(row: CoinRow) {
  return rowOrderHints(row, logical.value.settlement_asset);
}
/** 有持仓的市场各给一个“平仓”：下单弹窗按持仓最大的那个执行账户填好方向和数量。 */
function closeHints(row: CoinRow) {
  return orderHints(row).filter(hint => (hint.market === "swap" ? row.actualSwap : row.actualSpot) !== 0);
}
function closeRow(row: CoinRow, market: string) {
  const hint = closeHints(row).find(item => item.market === market);
  if (hint) openOrder(hint.instrumentId, closeMemberFor(row, hint), { close: true });
}
const spaceStore = useSpaceStore();
const cryptoMode = computed(() => isCryptoSpace(spaceStore.selectedSpaceId));
const reviewVisible = ref(false);
const reviewAsset = ref("");
function openReview(coin: string) {
  if (!cryptoMode.value || !coin) return;
  reviewAsset.value = coin;
  reviewVisible.value = true;
}
function openRowOrder(row: CoinRow, hint: OrderHint) {
  openOrder(hint.instrumentId, memberFor(row, hint), { side: hint.side, quantity: hint.quantity });
}
function openRowOrderByMarket(row: CoinRow, market: string) {
  const hint = orderHints(row).find(item => item.market === market);
  if (hint) openRowOrder(row, hint);
}
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.facts {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 0;
  margin: 12px 16px 0;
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
  font-size: 18px;
  font-weight: 600;
  white-space: nowrap;
}

.facts dd small {
  margin-left: 4px;
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
}

.toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--moox-space-3);
  padding: 12px 16px;
}

.sub {
  font-size: 12px;
}

:deep(.arco-table-th) {
  white-space: nowrap;
}

.tx-warn {
  color: rgb(var(--orange-6));
}

.alert {
  width: auto;
  margin: var(--moox-space-3) 16px;
}
</style>
