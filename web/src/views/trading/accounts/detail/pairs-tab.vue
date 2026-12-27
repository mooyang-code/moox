<template>
  <SectionBlock title="配对" flush>
    <template #sub>
      <InfoTip
        text="每一对是一多一空两条腿，同进同出。比例是空腿名义除以多腿名义。一条腿下不了单超过两分钟，另一条腿会退回，24 小时内不再加仓。退出策略的配对保留 7 天。"
      />
      收益从建仓算起，单位 {{ asset }}<template v-if="env !== 'paper'">；不自动刷新</template>
      <InfoTip
        text="价差是两条腿涨跌相抵后的盈亏，资金费是收到减去付出，净收益 = 资金费 + 价差 − 手续费。成交明细按执行账户的保留天数清理，清理后价差算不出来；套利用的模拟账户建议把保留天数设为 0（不清理）。"
      />
    </template>
    <template #extra><a-button size="small" :loading="loading" @click="load">刷新</a-button></template>
    <a-alert v-if="error" type="error" class="pairs-alert" :show-icon="false">{{ error }}</a-alert>
    <a-table
      :bordered="false"
      size="small"
      row-key="key"
      :data="rows"
      :loading="loading && !rows.length"
      :pagination="false"
      :scroll="{ x: 1075 }"
    >
      <template #empty><a-empty description="没有配对" /></template>
      <template #columns>
        <a-table-column title="配对" :width="210">
          <template #cell="{ record }">
            <div v-for="leg in record.legs" :key="leg.side" class="pairs-leg">
              <span class="tx-muted">{{ leg.side }}</span> {{ leg.name }} <span class="tx-num">{{ leg.position }}</span>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="185">
          <template #cell="{ record }">
            <StatusMark :tone="record.state.tone">{{ record.state.text }}</StatusMark>
            <div v-if="record.state.hint" class="tx-muted pairs-sub tx-num">{{ record.state.hint }}</div>
          </template>
        </a-table-column>
        <a-table-column title="名义价值" align="right" :width="105">
          <template #cell="{ record }">
            <div v-for="leg in record.legs" :key="leg.side" class="tx-num">{{ leg.notional }}</div>
          </template>
        </a-table-column>
        <a-table-column title="比例" align="right" :width="130">
          <template #cell="{ record }">
            <span class="tx-num">{{ ratioText(record.pair.actual_ratio) }}</span>
            <div class="tx-muted pairs-sub tx-num">
              目标 {{ ratioText(record.pair.target_ratio) }}{{ record.gap === null ? "" : `，差 ${fmtPercent(record.gap, 1)}` }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="资金费" align="right" :width="85">
          <template #cell="{ record }">
            <span class="tx-num" :class="pnlClass(record.pair.funding)">{{ fmtSigned(record.pair.funding) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="价差" align="right" :width="85">
          <template #cell="{ record }">
            <span class="tx-num" :class="pnlClass(record.pair.spread)">{{ fmtSigned(record.pair.spread) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="手续费" align="right" :width="80">
          <template #cell="{ record }">
            <span class="tx-num">{{ feeText(record.pair.fee) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="净收益" align="right" :width="195">
          <template #cell="{ record }">
            <b class="tx-num" :class="pnlClass(record.pair.net)">{{ fmtSigned(record.pair.net) }}</b>
            <div v-if="hasInt64(record.pair.since)" class="tx-muted pairs-sub">
              自 <TimeText :value="record.pair.since" :zone="displayZone" precision="minute" />
            </div>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <p v-for="row in noted" :key="row.key" class="tx-muted pairs-note">
      {{ row.legs[0].name }} / {{ row.legs[1].name }}：{{ row.note }}
    </p>
  </SectionBlock>
</template>

<script setup lang="ts">
import { computed, inject, ref, watch } from "vue";
import InfoTip from "@/components/info-tip/index.vue";
import TimeText from "@/components/time-text/index.vue";
import { listPairs, type Pair, type PairLeg } from "@/api/trade";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { usePolling } from "@/hooks/usePolling";
import { hasInt64 } from "@/utils/int64";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { fmtMoney, fmtPercent, fmtQtyShort, fmtSigned, pnlClass } from "../shared/format";
import { instrumentName } from "../shared/markets";
import SectionBlock from "../shared/section-block.vue";
import StatusMark from "../shared/status-mark.vue";
import { detailContextKey } from "./context";
import { feeText, pairNote, pairStateView, ratioGap, ratioText } from "./pairs-model";

const displayZone = useDisplayZone();
const { logical, dataVersion, env } = inject(detailContextKey)!;
const asset = computed(() => logical.value.settlement_asset);

const pairs = ref<Pair[]>([]);
const loading = ref(false);
const error = ref("");
const requests = createLatestRequestGuard();

async function load() {
  const request = requests.begin();
  loading.value = true;
  try {
    const rsp = await listPairs(logical.value.logical_account_id);
    if (!request.isLatest()) return;
    pairs.value = rsp.pairs ?? [];
    error.value = "";
  } catch (cause) {
    if (!request.isLatest()) return;
    error.value = `配对读取失败：${cause instanceof Error ? cause.message : "请稍后重试"}`;
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

const legOf = (side: string, leg: PairLeg) => ({
  side,
  name: `${instrumentName(leg.instrument_id)}${leg.instrument_id.endsWith("-SPOT") ? " 现货" : ""}`,
  position: fmtQtyShort(leg.position),
  notional: fmtMoney(leg.notional)
});
const rows = computed(() =>
  pairs.value.map(pair => ({
    key: `${pair.pair_id}|${pair.long.instrument_id}|${pair.short.instrument_id}`,
    pair,
    legs: [legOf("多", pair.long), legOf("空", pair.short)],
    state: pairStateView(pair, displayZone.value),
    gap: ratioGap(pair),
    note: pairNote(pair)
  }))
);
const noted = computed(() => rows.value.filter(row => row.note));

watch(
  () => logical.value.logical_account_id,
  () => {
    pairs.value = [];
    void load();
  },
  { immediate: true }
);
watch(dataVersion, () => void load());
// 实盘的资金费要翻交易所流水，占接口额度：只在打开、点刷新和操作后读；模拟盘只读本地库
usePolling(
  () => load(),
  30_000,
  () => env.value === "paper"
);
</script>

<style src="../shared/accounts.css"></style>
<style scoped>
.pairs-alert {
  margin-bottom: var(--moox-space-3);
}

.pairs-leg {
  white-space: nowrap;
}

.pairs-sub {
  font-size: 12px;
  white-space: nowrap;
}

.pairs-note {
  margin: 0;
  padding: var(--moox-space-2) var(--moox-space-3);
  font-size: 12px;
}
</style>
