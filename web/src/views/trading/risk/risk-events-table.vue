<template>
  <a-table
    :bordered="false"
    size="small"
    row-key="event_id"
    :data="events"
    :loading="loading"
    :pagination="false"
    :scroll="{ x: showName || scopes ? 1080 : 900 }"
  >
    <template #columns>
      <a-table-column :title="`触发时间（${zoneLabel}）`" :width="170">
        <template #cell="{ record }">
          <span class="tx-num tx-nowrap">{{ wallClock(record.triggered_at) }}</span>
        </template>
      </a-table-column>
      <a-table-column v-if="showName" title="组合" :width="180">
        <template #cell="{ record }">
          <router-link :to="tradingAccountDetailLink(record.logical_account_id)">
            {{ names?.[record.logical_account_id] || record.logical_account_id }}
          </router-link>
        </template>
      </a-table-column>
      <a-table-column v-if="scopes" title="范围" :width="180">
        <template #cell="{ record }">{{ scopes?.[record.event_id] }}</template>
      </a-table-column>
      <a-table-column title="规则与触发值" :width="260">
        <template #cell="{ record }">
          <span class="tx-num tx-nowrap">{{ partsOf(record)[0] }}</span>
          <wbr />
          <span class="tx-num tx-nowrap">{{ partsOf(record)[1] }}</span>
          <div class="tx-muted sub">{{ riskActionLabels[record.action] || record.action }}</div>
        </template>
      </a-table-column>
      <a-table-column title="计算依据" :width="230">
        <template #cell="{ record }">
          <div v-if="isMarginRule(record.rule)" class="tx-muted sub">按账户保证金快照判断</div>
          <template v-else>
            <div class="tx-muted tx-num sub">
              起点 {{ fmtMoney(record.base_equity) }} · 净流入 {{ fmtSigned(record.net_cashflow) }}
            </div>
            <div class="tx-muted tx-num sub">触发时权益 {{ fmtMoney(record.equity) }}</div>
          </template>
        </template>
      </a-table-column>
      <a-table-column title="现状">
        <template #cell="{ record }">
          <StatusMark :tone="riskEventState(record).tone">{{ riskEventState(record).text }}</StatusMark>
          <div v-if="isActiveEvent(record) && notes?.[record.event_id]" class="tx-muted sub">{{ notes[record.event_id] }}</div>
          <div v-if="!isActiveEvent(record)" class="tx-muted sub">
            {{ wallClock(record.released_at) }}{{ record.release_note ? ` · ${record.release_note}` : "" }}
          </div>
        </template>
      </a-table-column>
      <a-table-column title="操作" :width="90" align="right">
        <template #cell="{ record }">
          <a-button
            v-if="isActiveEvent(record) && record.action === 'ALERT'"
            size="mini"
            type="text"
            :loading="acknowledging === record.event_id"
            @click="emit('ack', record)"
          >
            知道了
          </a-button>
        </template>
      </a-table-column>
    </template>
    <template #empty>没有触发记录</template>
  </a-table>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { RiskEvent } from "@/api/trade";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { tradingAccountDetailLink } from "@/router/links";
import { msToWallClock, zoneSuffix } from "@/utils/time-zone";
import { fmtMoney, fmtSigned } from "../accounts/shared/format";
import StatusMark from "../accounts/shared/status-mark.vue";
import { isActiveEvent, isMarginRule, riskActionLabels, riskEventParts, riskEventState } from "./risk-model";

const props = defineProps<{
  events: RiskEvent[];
  loading?: boolean;
  /** 多个组合的列表要显示组合名 */
  showName?: boolean;
  names?: Record<string, string>;
  /** 组合结算币：单组合页传 asset，多组合页传 assets，按事件分桶页传 eventAssets */
  asset?: string;
  assets?: Record<string, string>;
  eventAssets?: Record<string, string>;
  acknowledging?: string;
  /** 全部组合记录没有单个组合，按记录 ID 给出“范围”列的文字 */
  scopes?: Record<string, string>;
  /** 按记录 ID 给未解除记录的补充说明（例如清仓没做完的组合） */
  notes?: Record<string, string>;
}>();
const emit = defineEmits<{ ack: [event: RiskEvent] }>();

const displayZone = useDisplayZone();
const zoneLabel = computed(() => zoneSuffix(Date.now(), displayZone.value));
function wallClock(value: string | undefined) {
  const ms = Number(value);
  return Number.isFinite(ms) && ms > 0 ? msToWallClock(ms, displayZone.value) : "—";
}
function partsOf(event: RiskEvent) {
  return riskEventParts(
    event,
    props.eventAssets?.[event.event_id] || props.asset || props.assets?.[event.logical_account_id] || ""
  );
}
</script>

<style src="../accounts/shared/accounts.css"></style>
<style scoped>
.sub {
  font-size: 12px;
}
</style>
