<template>
  <a-form
    :model="model"
    layout="horizontal"
    label-align="left"
    :label-col-props="{ flex: '160px' }"
    :wrapper-col-props="{ flex: '1' }"
    class="order-settings-form"
  >
    <section class="settings-group">
      <h4>调仓</h4>
      <a-form-item label="调仓阈值模式">
        <a-select v-model="model.rebalance_threshold_mode" :options="thresholdModeOptions" />
      </a-form-item>
      <a-form-item label="调仓阈值比例" extra="建仓和清仓不受阈值限制">
        <a-input v-model="model.rebalance_threshold_ratio" :disabled="model.rebalance_threshold_mode === 'ALWAYS'"
          ><template #suffix>%</template></a-input
        >
      </a-form-item>
      <a-form-item :label="stockOnly ? '最小下单额' : '现货最小下单额'">
        <a-input v-model="model.min_notional_spot"
          ><template #suffix>{{ unit }}</template></a-input
        >
      </a-form-item>
      <a-form-item v-if="!stockOnly" label="合约最小下单额" extra="合约减仓和清仓低于这个额度也能下">
        <a-input v-model="model.min_notional_swap"
          ><template #suffix>{{ unit }}</template></a-input
        >
      </a-form-item>
    </section>

    <section class="settings-group">
      <h4>拆单与节奏</h4>
      <a-form-item label="单笔上限" extra="拆单时每笔的名义金额上限">
        <a-input v-model="model.max_child_notional"
          ><template #suffix>{{ unit }}</template></a-input
        >
      </a-form-item>
      <a-form-item label="拆单随机化" extra="每笔金额在单笔上限的 50% 到 100% 之间随机">
        <a-switch v-model="model.randomize_split" />
      </a-form-item>
      <a-form-item label="批间隔（秒）" extra="0 表示用默认值：实盘 1 秒，模拟盘 0.3 秒">
        <a-input-number v-model="model.batch_interval_seconds" :min="0" :precision="0" />
      </a-form-item>
    </section>

    <section class="settings-group">
      <h4>下单方式</h4>
      <a-form-item label="下单方式">
        <a-select v-model="model.order_mode" :options="modeOptions" />
      </a-form-item>
      <template v-if="model.order_mode === 'PSEUDO_MARKET'">
        <a-form-item label="滑点" extra="首次相对参考价偏移，每次重试再加一份，直到上限">
          <a-input v-model="model.slippage_step"><template #suffix>%</template></a-input>
        </a-form-item>
        <a-form-item label="滑点上限">
          <a-input v-model="model.slippage_max"><template #suffix>%</template></a-input>
        </a-form-item>
        <a-form-item label="最多尝试次数" extra="用满次数仍没成交完的标的记为未到位，等下一份目标重算">
          <a-input-number v-model="model.max_attempts" :min="1" :precision="0" />
        </a-form-item>
      </template>
    </section>

    <section class="settings-group">
      <h4>挂单</h4>
      <a-form-item
        label="挂单比例"
        extra="按此比例把符合条件的动作改成买一/卖一 GTC 挂单（超过单笔上限时仅首片挂单）；默认仅用于加减仓调仓，0 表示不挂单"
      >
        <a-input v-model="model.resting_ratio"><template #suffix>%</template></a-input>
      </a-form-item>
      <a-form-item
        label="挂单寿命（秒）"
        extra="0 表示保留到下一份目标到达为止；到期撤单并转吃单。开启建仓或清仓挂单时须在 5～3600 秒之间，且实际最晚在半根 K 线处撤单转吃单"
      >
        <a-input-number v-model="model.resting_ttl_seconds" :min="0" :precision="0" />
      </a-form-item>
      <a-form-item
        label="允许建仓挂单"
        extra="开启后普通建仓（0 → 非 0）按挂单比例先挂单；配对目标与有交易时段的日线组合自动退回吃单。换仓期旧仓挂单与新仓吃单可能短暂抬高总敞口"
      >
        <a-switch v-model="model.resting_allow_open" />
      </a-form-item>
      <a-form-item
        label="允许清仓挂单"
        extra="开启后单成员普通清仓先挂单，但会延迟策略 stop / hold.exit 出场（最多一个寿命）；风控清仓、下架清仓、配对退场与多成员持仓仍强制吃单"
      >
        <a-switch v-model="model.resting_allow_close" />
      </a-form-item>
    </section>

    <a-alert v-if="props.error" type="error" class="settings-error">
      已保存的下单设置读不出来（{{ props.error }}），先修好再保存，否则会覆盖原来的设置。
    </a-alert>
    <a-space v-if="!embedded || props.error">
      <template v-if="!embedded">
        <a-button type="primary" :loading="saving" :disabled="!!props.error" @click="submit">保存下单设置</a-button>
        <a-button @click="restore">还原</a-button>
      </template>
      <a-popconfirm v-if="props.error" content="按默认值重置会丢掉原来保存的全部下单设置，确认重置？" @ok="resetToDefault">
        <a-button status="danger">按默认值重置</a-button>
      </a-popconfirm>
    </a-space>
  </a-form>
</template>

<script setup lang="ts">
import { computed, reactive, watch } from "vue";
import type { OrderSettings } from "@/api/trade/settings";
import { buildOrderSettingsRequest, orderModeOptions, orderSettingsToModel, thresholdModeOptions } from "./order-settings-form";

/**
 * 下单设置表单，可以独立挂载：当前设置由父组件传入，点保存只发出 save 事件（取值区间由 Trade 校验），
 * 由父组件调用 updateLogicalAccountOrderSettings 并重新取组合账户；点还原发出 refresh，让父组件重新取数。
 */
const props = defineProps<{
  settings?: OrderSettings;
  saving?: boolean;
  /** 存的设置读不出来时的说明（LogicalAccount.order_settings_error）：显示提示并禁止保存，不按默认值显示 */
  error?: string;
  /** 组合的结算币，默认 USDT：金额类设置的单位 */
  settlementAsset?: string;
  /** 股票组合：最小下单额只有一项，下单方式不能选市价单 */
  stockOnly?: boolean;
  /** 嵌在设置页里时不显示自己的保存、还原按钮，由页面统一的保存条调用 submit */
  embedded?: boolean;
}>();
const emit = defineEmits<{ save: [settings: Partial<OrderSettings>]; refresh: []; dirty: [value: boolean] }>();

const model = reactive(orderSettingsToModel(props.settings));
// 股票组合不能用市价单：不经过涨跌停、价格笼子和价位表的对齐，后端也会拒绝
const modeOptions = computed(() =>
  props.stockOnly ? orderModeOptions.filter(item => item.value !== "MARKET") : orderModeOptions
);
const unit = computed(() => (props.settlementAsset || "USDT").toUpperCase());

function reset() {
  Object.assign(model, orderSettingsToModel(props.settings));
}

// 详情页每 5 秒整体换一次组合对象：只有保存的设置内容真的变了才重置表单，否则正在改的内容会被悄悄还原。
watch(() => JSON.stringify(props.settings ?? null), reset);

// 已保存的设置读不出来时的出路：用户确认后提交空设置整个覆盖（由父组件调保存接口），Trade 对空设置按默认值生效。
function resetToDefault() {
  emit("save", {});
}

function restore() {
  reset();
  emit("refresh");
}

/** 能提交时发出 save 并返回 true；页面统一的保存条用返回值判断这一段有没有提交。 */
function submit(): boolean {
  // 已保存的设置读不出来时表单是空的，不能拿它覆盖原设置；出路只有“按默认值重置”
  if (props.error) return false;
  emit("save", buildOrderSettingsRequest(model));
  return true;
}

// 有没有没保存的改动：和已保存的设置比较（详情页轮询换来的同内容对象不算改动）
const dirty = computed(() => !props.error && JSON.stringify(model) !== JSON.stringify(orderSettingsToModel(props.settings)));
watch(dirty, value => emit("dirty", value), { immediate: true });

defineExpose({ submit, reset });
</script>

<style scoped lang="scss">
.settings-group {
  margin-bottom: 20px;

  h4 {
    margin: 0 0 12px;
    font-weight: 600;
  }
}

.settings-hint {
  margin: 0 0 8px;
  color: var(--color-text-3);
  font-size: 12px;
}

.settings-error {
  margin-bottom: 12px;
}

/* 一项一行：名称在左，输入框只有内容那么宽，说明写在输入框下面 */
:deep(.arco-form-item) {
  margin-bottom: 12px;
}

:deep(.arco-input-wrapper),
:deep(.arco-input-number) {
  max-width: 220px;
}

:deep(.arco-select-view-single) {
  max-width: 420px;
}
</style>
