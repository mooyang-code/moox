<template>
  <a-form layout="vertical">
    <a-form-item v-if="form.instance_id" label="回放对象">
      <a-alert type="info" class="instance-alert"
        >按实例 <span class="mono">{{ form.instance_id }}</span>
        当前会话（停用时为最近一次会话）固化的 DSL 版本回放；重新启用实例会按定义的当前版本重新解析。
        <template #action
          ><a-button size="mini" type="text" @click="form.instance_id = ''">改为选择定义</a-button></template
        ></a-alert
      >
    </a-form-item>
    <template v-else>
      <a-form-item label="回放对象">
        <a-radio-group v-model="form.source" type="button" size="small">
          <a-radio value="definition">已保存的定义</a-radio>
          <a-radio value="dsl">DSL 文本（草稿）</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item v-if="form.source === 'definition'" label="策略定义" required>
        <a-select v-model="form.strategy_id" allow-search placeholder="选择定义">
          <a-option v-for="item in strategies" :key="item.strategy_id" :value="item.strategy_id"
            >{{ item.name }}（{{ item.strategy_id }}）</a-option
          >
        </a-select>
      </a-form-item>
      <a-form-item v-else label="DSL 文本" required>
        <div class="dsl-field">
          <div class="dsl-presets">
            <a-button size="mini" type="outline" @click="fillEqualWeightBenchmark">填入全池等权基准模板</a-button>
            <span class="muted">score: &quot;0&quot;, select.top: 10000（自动启用紧凑落盘，便于做对比基准）</span>
          </div>
          <a-textarea
            v-model="form.dsl_yaml"
            aria-label="回放用的 DSL 文本"
            :auto-size="{ minRows: 6, maxRows: 16 }"
            placeholder="粘贴未保存的策略 DSL，直接回放"
          />
        </div>
      </a-form-item>
    </template>
    <a-form-item v-if="form.instance_id" label="计算任务">
      <span class="mono">{{ tasksText(form.tasks) || "读取实例关联的计算任务" }}</span>
      <span class="muted task-note">（按实例关联的任务，不能更改）</span>
    </a-form-item>
    <template v-else>
      <a-alert v-if="requirementError" type="error" show-icon class="pool-alert"
        >读取策略要绑定的计算任务失败：{{ requirementError }}<a-link @click="reloadRequirement">重试</a-link></a-alert
      >
      <a-alert v-if="pool?.problems.length" type="warning" show-icon class="pool-alert"
        ><div v-for="item in pool.problems" :key="item">{{ item }}</div></a-alert
      >
      <a-form-item v-if="!requirementError && !declared" label="任务所属的市场" required>
        <a-radio-group v-model="form.single_market" type="button" size="small">
          <a-radio v-for="item in MARKET_ORDER" :key="item" :value="item">{{ marketLabel(item) }}</a-radio>
        </a-radio-group>
        <template #extra>策略没有写 market，只读一个计算任务：先选任务的数据所属的市场（要与任务源数据集的市场一致）。</template>
      </a-form-item>
      <a-form-item v-for="market in markets" :key="market" :label="`${taskLabel(market)}计算任务`" required>
        <a-select
          v-model="form.tasks[market]"
          allow-search
          :loading="tasksLoading"
          :placeholder="`选择${marketLabel(market)}计算任务`"
        >
          <a-option v-for="task in taskChoices(market)" :key="task.task_id" :value="task.task_id"
            >{{ task.name || task.task_id }}（{{ task.task_id }} ·
            {{ task.frequency ? formatBar(task.frequency) : "无周期" }}）</a-option
          >
        </a-select>
        <template v-if="market === markets[0]" #extra
          ><template v-if="pool">策略池按成员所需市场的并集读任务。</template
          ><template v-if="mainMarkets.length > 1">现货、永续各选一个，两个任务的周期、日历和用到的列要一致。</template></template
        >
      </a-form-item>
    </template>
    <a-form-item label="因子数据来源">
      <a-radio-group v-model="form.input" type="button" size="small">
        <a-radio value="view" :disabled="tuned">结果 View</a-radio>
        <a-radio value="compute" :disabled="pooled">因子现算</a-radio>
      </a-radio-group>
      <template #extra>{{ inputHint }}</template>
    </a-form-item>
    <a-form-item label="成交价模式">
      <a-radio-group v-model="form.fill_mode" type="button" size="small">
        <a-radio value="close">当期收盘价</a-radio>
        <a-radio value="next_open">次根开盘价（Delay 1）</a-radio>
      </a-radio-group>
      <template #extra>{{ fillModeHint }}</template>
    </a-form-item>
    <a-form-item label="区间" required>
      <!-- 表单项内容区是横向 flex：包一层纵向容器，选择器与说明上下排列。 -->
      <div class="range-block">
        <ZonedRangePicker
          v-model="form.range"
          :zone="zone"
          :show-time="!dateOnly"
          :quick-ranges="quickRanges"
          style="width: 100%"
        />
        <div class="muted range-hint">
          {{
            dateOnly ? "日线任务按日期回放：起止两天都含在内。" : "含开始时刻、不含结束时刻。A 股日线任务按日期回放（只选日期）。"
          }}
        </div>
        <div v-if="driftHint" class="muted range-hint">{{ driftHint }}</div>
      </div>
    </a-form-item>
    <a-form-item :label="usesSwap ? '现货单边手续费（bps）' : '单边手续费（bps）'">
      <a-input-number v-model="form.spot_fee_bps" :min="0" :max="1000" :step="1" />
    </a-form-item>
    <a-form-item v-if="usesSwap" label="永续单边手续费（bps）">
      <a-input-number v-model="form.swap_fee_bps" :min="0" :max="1000" :step="1" />
      <template #extra
        >模拟曲线未计强平；永续按收盘价逐期结算盈亏，{{
          pooled ? "资金费按池 DSL 的 fees.funding_column 结算。" : "资金费要在下面写资金费列才计入。"
        }}</template
      >
    </a-form-item>
    <a-form-item label="滑点（bps）">
      <a-input-number v-model="form.slippage_bps" :min="0" :max="200" :step="1" />
      <template #extra>{{
        form.fill_mode === "next_open"
          ? "成交价在次根开盘价上按方向加减这个比例：买入上浮、卖出下浮；0 表示按次根开盘价成交。"
          : "成交价在收盘价上按方向加减这个比例：买入上浮、卖出下浮；0 表示按收盘价成交。"
      }}</template>
    </a-form-item>
    <a-form-item label="调仓阈值（%）">
      <a-input-number v-model="form.rebalance_threshold_pct" :min="0" :max="50" :step="1" />
      <template #extra>差额不超过目标的这个比例就不调仓。填组合下单设置里的值，手续费才接近实盘；0 表示每根都精确调仓。</template>
    </a-form-item>
    <a-form-item v-if="usesSwap && !pooled" label="资金费列（可选）">
      <a-input v-model="form.funding_column" placeholder="funding_rate" allow-clear />
      <template #extra>{{
        form.fill_mode === "next_open"
          ? "写了就按这一列（本根累计的资金费率）给永续持仓结算资金费：上一根期末（本根开盘调仓前）持仓乘本根费率。"
          : "写了就按这一列（本根累计的资金费率）给永续持仓结算资金费：上一根收盘调仓之前的持仓乘本根费率。"
      }}</template>
    </a-form-item>
    <a-form-item label="紧凑落盘">
      <a-switch v-model="form.compact_bars" />
      <template #extra>{{ compactBarsHint }}</template>
    </a-form-item>
  </a-form>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { Modal } from "@arco-design/web-vue";
import { formatBar } from "@/utils/frequency";
import type { Strategy } from "@/api/strategy/types";
import type { FactorTask } from "@/api/factor/types";
import ZonedRangePicker from "@/components/zoned-date-picker/zoned-range-picker.vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { EQUAL_WEIGHT_BENCHMARK_DSL } from "@/views/strategy/replay/compare-model";
import { classifyWideSignalDSL } from "@/views/strategy/dsl";
import { recentRange } from "@/views/strategy/replay/model";
import {
  type ReplayFormState,
  replayDateOnly,
  replayDeclared,
  replayDriftHint,
  replayIsPool,
  replayMarkets,
  replayMainMarkets,
  replayPool,
  replayTuned,
  wholeDays
} from "@/views/strategy/replay/replay-form-model";
import { MARKET_ORDER, marketLabel, tasksText } from "@/views/strategy/market-mode";
import { useTaskRequirement } from "@/views/strategy/use-task-requirement";

// 表单状态由页面持有（提交与预填都在页面里），这里直接编辑同一个响应式对象。
const form = defineModel<ReplayFormState>({ required: true });
const props = defineProps<{ strategies: Strategy[]; tasks: FactorTask[]; tasksLoading: boolean }>();
// 区间按当前空间登记的时区选择
const zone = useDisplayZone();

// 要读哪些市场的任务由后端按定义或 DSL 草稿推出（策略池取成员市场的并集）；没写 market 时只读一个，市场由用户选。
// 从实例发起时任务已预填。
const {
  requirement,
  error: requirementError,
  reload: reloadRequirement
} = useTaskRequirement(
  computed(() =>
    form.value.instance_id
      ? { strategyId: form.value.instance_strategy_id }
      : form.value.source === "dsl"
        ? { dsl: form.value.dsl_yaml }
        : { strategyId: form.value.strategy_id }
  )
);
watch(
  requirement,
  next => {
    form.value.requirement = next;
  },
  { immediate: true }
);
watch(
  requirementError,
  next => {
    form.value.requirement_error = next;
  },
  { immediate: true }
);
const pool = computed(() => replayPool(form.value));
// 资金费列与说明看回放对象是不是策略池（读后端 requirement.pool）：池的资金费写在池 DSL 里。
const pooled = computed(() => replayIsPool(form.value));
const declared = computed(() => replayDeclared(form.value));
const driftHint = computed(() => replayDriftHint(form.value));
const markets = computed(() => replayMarkets(form.value));
// 声明了 factor_params 的策略只能用因子现算（可变成员的参数随策略逐期变化）：选中这种策略时自动切过去；策略池只能读结果 View。
const tuned = computed(() => replayTuned(form.value));
watch(
  [tuned, pooled],
  ([isTuned, isPool]) => {
    if (isTuned) form.value.input = "compute";
    else if (isPool) form.value.input = "view";
  },
  { immediate: true }
);
const inputHint = computed(() => {
  if (tuned.value) return "策略声明了 factor_params：因子按回放中逐期求出的参数现算，只能用因子现算。";
  if (form.value.input === "compute")
    return "经主机网关调因子引擎，按因子机本地 K 线现算主帧的因子，不受 View 保留根数限制；附加来源仍读 View。不支持策略池与股票。";
  return "读计算任务的结果 View：区间受 View 保留的根数限制。";
});
const fillModeHint = computed(() =>
  form.value.fill_mode === "next_open"
    ? "当期收盘产生信号，下一根 K 线开盘价执行调仓（Delay 1），消除收盘信号按同根收盘价成交的理想化偏差；要求 View 含 open 列。"
    : "按当期收盘价成交的理想化假设；A 股或短周期策略建议改用次根开盘价（Delay 1）交叉验证。"
);
// 宽截面连续信号配权（method: signal 且候选 > 50）默认开启紧凑落盘：
// - 同一来源下用户手动关闭或由历史回放“按此配置重新发起”预填（preserve_compact_bars）后不再覆盖；
// - 草稿编辑中途出现 YAML 语法错误时保持上一次宽截面判断，不重置手动关闭状态；
// - 离开宽截面来源时，仅撤回此前由系统自动勾选的那一次，不改动用户手动开启的开关。
const activeDSLYaml = computed(() => {
  if (form.value.instance_id) {
    return props.strategies.find(item => item.strategy_id === form.value.instance_strategy_id)?.dsl_yaml ?? "";
  }
  if (form.value.source === "dsl") return form.value.dsl_yaml;
  return props.strategies.find(item => item.strategy_id === form.value.strategy_id)?.dsl_yaml ?? "";
});
const activeSourceKey = computed(() => {
  if (form.value.instance_id) return `instance:${form.value.instance_id}`;
  if (form.value.source === "dsl") return "dsl";
  return `definition:${form.value.strategy_id}`;
});
const wideSignal = ref(false);
let applyingAutoCompact = false;
let autoCompactApplied = false;
let manualCompactForSource = "";
function setAutoCompact(next: boolean) {
  applyingAutoCompact = true;
  form.value.compact_bars = next;
  applyingAutoCompact = false;
}
watch(
  () => form.value.compact_bars,
  () => {
    if (applyingAutoCompact) return;
    autoCompactApplied = false;
    manualCompactForSource = activeSourceKey.value;
  },
  { flush: "sync" }
);
watch(
  [activeSourceKey, activeDSLYaml, () => form.value.preserve_compact_bars],
  ([sourceKey, dslYaml, preserve], prev) => {
    const prevSourceKey = prev?.[0] ?? "";
    const sourceChanged = prev !== undefined && sourceKey !== prevSourceKey;
    if (sourceChanged && manualCompactForSource !== sourceKey) {
      manualCompactForSource = "";
    }
    const status = classifyWideSignalDSL(dslYaml);
    if (status === "wide") {
      wideSignal.value = true;
    } else if (status === "narrow") {
      wideSignal.value = false;
      if (sourceKey === "dsl" && !dslYaml.trim() && !preserve) {
        manualCompactForSource = "";
      }
    } else if (sourceChanged) {
      wideSignal.value = false;
    }
    if (preserve) {
      form.value.preserve_compact_bars = false;
      manualCompactForSource = sourceKey;
      autoCompactApplied = false;
      return;
    }
    if (wideSignal.value) {
      if (manualCompactForSource !== sourceKey && !form.value.compact_bars) {
        setAutoCompact(true);
        autoCompactApplied = true;
      }
    } else if (autoCompactApplied && status === "narrow") {
      setAutoCompact(false);
      autoCompactApplied = false;
    }
  },
  { immediate: true }
);
const compactBarsHint = computed(() => {
  if (wideSignal.value) {
    return form.value.compact_bars
      ? "当前策略使用 method: signal 且候选超过 50 个标的，已开启紧凑落盘以防撑爆数据库；如需逐期明细可手动关闭。"
      : "当前策略使用 method: signal 且候选超过 50 个标的，建议开启紧凑落盘以防撑爆数据库（当前已关闭）。";
  }
  return "开启后不保存逐期目标与持仓快照，仅保留曲线、指标、摘要与仓位变动事件，用于宽截面长历史回放以大幅减少磁盘占用。";
});
// 永续手续费只在主帧读永续时用到
const mainMarkets = computed(() => replayMainMarkets(form.value));
const usesSwap = computed(() => mainMarkets.value.includes("swap"));
function taskLabel(market: string) {
  return marketLabel(market);
}

/** 填入全池等权基准 DSL 模板并开启紧凑落盘（已有非空且不同的草稿时先二次确认，避免覆盖未保存编辑）。 */
function fillEqualWeightBenchmark() {
  const apply = () => {
    autoCompactApplied = false;
    manualCompactForSource = "dsl";
    form.value.dsl_yaml = EQUAL_WEIGHT_BENCHMARK_DSL;
    form.value.compact_bars = true;
  };
  const current = form.value.dsl_yaml.trim();
  if (current && current !== EQUAL_WEIGHT_BENCHMARK_DSL.trim()) {
    Modal.confirm({
      title: "覆盖当前 DSL 草稿？",
      content: "将用全池等权基准模板替换当前未保存的 DSL 文本，并开启紧凑落盘。",
      okText: "确认覆盖",
      cancelText: "取消",
      onOk: apply
    });
    return;
  }
  apply();
}

/** 一个市场可选的任务：已被别的市场选走的不再出现。 */
function taskChoices(market: string) {
  const taken = new Set(markets.value.filter(item => item !== market).map(item => form.value.tasks[item]));
  return props.tasks.filter(task => !taken.has(task.task_id));
}

// 选的任务都是日线时只选日期（按空间时区的整天）
const dateOnly = computed(() => replayDateOnly(form.value, props.tasks));
// 换成日线任务时，把已有的区间（默认的整点区间，或先按分钟选好的）吸附成显示的那几个整天
watch(
  [dateOnly, () => form.value.range, zone],
  () => {
    const range = form.value.range;
    if (!dateOnly.value || !range) return;
    const snapped = wholeDays(range, zone.value);
    if (snapped[0] !== range[0] || snapped[1] !== range[1]) form.value.range = snapped;
  },
  { immediate: true }
);
const quickRanges = [1, 7, 30].map(days => ({ label: `近 ${days} 天`, range: () => recentRange(days) }));
</script>

<style scoped>
.instance-alert {
  width: 100%;
}
.pool-alert {
  margin-bottom: 12px;
}
.range-block {
  display: grid;
  gap: 6px;
  width: 100%;
}
.dsl-field {
  width: 100%;
}
.dsl-presets {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-bottom: 6px;
  font-size: 12px;
}
.range-hint {
  font-size: 12px;
}
.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
.task-note {
  margin-left: 6px;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
</style>
