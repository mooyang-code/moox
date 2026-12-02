<template>
  <SectionBlock title="收益">
    <template #sub>成立以来、{{ logical.settlement_asset }} 口径</template>
    <p v-if="performanceError && !perf" class="placeholder">读取失败：{{ performanceError }}</p>
    <p v-else-if="!perf" class="placeholder">读取中…</p>
    <template v-else>
      <table class="perf-table tx-num">
        <thead>
          <tr>
            <th>周期</th>
            <th class="r">收益率</th>
            <th class="r">盈亏（{{ logical.settlement_asset }}）</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in periodRows" :key="row.period">
            <td>{{ periodLabel(row.period) }}</td>
            <td class="r" :class="pnlClass(row.return_rate)">{{ fmtPercentText(row.return_rate) }}</td>
            <td class="r" :class="pnlClass(row.net_pnl)">{{ row.net_pnl ? fmtSigned(row.net_pnl) : "—" }}</td>
          </tr>
        </tbody>
      </table>

      <div class="perf-head">
        <span>风险与指标</span>
        <small class="tx-muted">成立以来 {{ metrics?.trading_days ?? 0 }} 个交易日</small>
      </div>
      <p v-if="metrics?.insufficient_sample_reason" class="sample">{{ metrics.insufficient_sample_reason }}</p>
      <dl class="kv tx-num">
        <dt>当前回撤</dt>
        <dd :class="drawdownClass(metrics?.current_drawdown)">
          {{ fmtDrawdown(metrics?.current_drawdown) }}
          <span v-if="perf.drawdown_exceeds_threshold" class="warn-mark"
            >超过提醒线 {{ fmtUnsignedPercent(perf.drawdown_warning_threshold, 1) }}</span
          >
        </dd>
        <dt>最大回撤</dt>
        <dd :class="drawdownClass(metrics?.max_drawdown)">
          {{ fmtDrawdown(metrics?.max_drawdown) }}
          <div class="kv-sub">{{ maxDrawdownDetail }}</div>
        </dd>
        <template v-if="!metrics?.insufficient_sample_reason">
          <dt>年化收益</dt>
          <dd :class="pnlClass(metrics?.annualized_return)">{{ fmtPercentText(metrics?.annualized_return) }}</dd>
          <dt>年化波动</dt>
          <dd>{{ fmtUnsignedPercent(metrics?.annualized_volatility) }}</dd>
          <dt>夏普</dt>
          <dd>{{ fmtRatio(metrics?.sharpe_ratio) }}</dd>
          <dt>索提诺</dt>
          <dd>{{ fmtRatio(metrics?.sortino_ratio) }}</dd>
          <dt>卡玛</dt>
          <dd>{{ fmtRatio(metrics?.calmar_ratio) }}</dd>
        </template>
        <dt>日胜率</dt>
        <dd>
          {{ fmtUnsignedPercent(metrics?.daily_win_rate, 1) }}
          <span class="kv-sub">盈 {{ metrics?.profit_days ?? 0 }} · 亏 {{ metrics?.loss_days ?? 0 }}</span>
        </dd>
        <dt>日盈亏比</dt>
        <dd>{{ fmtRatio(metrics?.daily_payoff_ratio) }}</dd>
      </dl>
      <p class="foot">
        指标按成立以来每个交易日最后一个净值计算，不随左侧时间范围变化；夏普、索提诺的无风险利率按 0 计。出入金按分钟归桶，补录 7
        天以前的出入金时那段净值是近似值。
      </p>
    </template>
  </SectionBlock>
</template>

<script setup lang="ts">
// 概览右栏：多周期收益与成立以来的风险指标，数据来自详情页壳读到的绩效（与页头同一次请求）。
import { computed, inject } from "vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatInstant } from "@/utils/time-zone";
import { fmtSigned, pnlClass } from "../shared/format";
import {
  drawdownClass,
  fmtDrawdown,
  fmtPercentText,
  fmtRatio,
  fmtUnsignedPercent,
  parseOptionalNumber,
  periodLabel
} from "../shared/performance-model";
import SectionBlock from "../shared/section-block.vue";
import { detailContextKey } from "./context";

const displayZone = useDisplayZone();
const { logical, performance: perf, performanceError } = inject(detailContextKey)!;
const metrics = computed(() => perf.value?.metrics ?? null);
const periodRows = computed(() => perf.value?.period_returns || []);

const maxDrawdownDetail = computed(() => {
  const m = metrics.value;
  if (!m) return "";
  const maxDD = parseOptionalNumber(m.max_drawdown);
  if (maxDD === null || maxDD === 0) return "暂无回撤";
  const day = (value: string | number | undefined) => formatInstant(value, displayZone.value).slice(0, 10);
  const parts: string[] = [];
  if (Number(m.max_drawdown_peak_at) > 0 && Number(m.max_drawdown_trough_at) > 0) {
    parts.push(`${day(m.max_drawdown_peak_at)} → ${day(m.max_drawdown_trough_at)}`);
  }
  if (m.max_drawdown_recovery_days !== undefined && m.max_drawdown_recovery_days !== null) {
    parts.push(`已恢复，用了 ${m.max_drawdown_recovery_days} 天`);
  } else if (Number(m.max_drawdown_trough_at) > 0) {
    parts.push("尚未恢复");
  }
  return parts.join("，");
});
</script>

<style scoped>
.placeholder {
  margin: 0;
  color: var(--color-text-3);
  font-size: 13px;
}

.perf-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}

.perf-table th {
  padding: 6px 0;
  border-bottom: 1px solid var(--color-border-2);
  color: var(--color-text-3);
  font-size: 12px;
  font-weight: 400;
  text-align: left;
}

.perf-table td {
  padding: 7px 0;
  border-bottom: 1px solid var(--color-border-1);
}

.perf-table tr:last-child td {
  border-bottom: 0;
}

.perf-table .r {
  text-align: right;
}

.perf-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  margin-top: 18px;
  font-weight: 600;
}

.perf-head small {
  font-weight: 400;
  font-size: 12px;
}

.sample {
  margin: 8px 0 0;
  color: var(--color-text-3);
  font-size: 12px;
}

.kv {
  display: grid;
  grid-template-columns: auto 1fr;
  gap: 7px 16px;
  margin: 10px 0 0;
  font-size: 13px;
}

.kv dt {
  color: var(--color-text-3);
}

.kv dd {
  margin: 0;
  text-align: right;
}

.kv-sub {
  color: var(--color-text-3);
  font-size: 12px;
}

.warn-mark {
  margin-left: 6px;
  color: rgb(var(--orange-6));
  font-size: 12px;
}

.foot {
  margin: 12px 0 0;
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 1.6;
}
</style>
