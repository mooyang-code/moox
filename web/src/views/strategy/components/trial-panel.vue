<template>
  <section class="trial">
    <header class="trial-head">
      <strong>试运行中</strong>
      <span class="muted">目标只换算成数量记下来，不下单。看过下面最近几期没有问题，再点“开始下单”。</span>
      <a-button type="primary" status="warning" size="small" :disabled="disabled" @click="open">开始下单</a-button>
    </header>
    <a-alert v-if="error" type="warning" :show-icon="false">
      影子目标读取失败：{{ error }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <ShadowTargetTable v-else-if="targets.length" :targets="targets" />
    <p v-else class="muted">{{ loading ? "读取中…" : "还没有影子目标：要等第一期收盘。" }}</p>
    <InstanceConfirmDialog ref="dialog" />
  </section>
</template>

<script setup lang="ts">
import { ref, watch } from "vue";
import type { StrategyInstance } from "@/api/strategy/types";
import { listShadowTargets } from "@/api/trade";
import type { ShadowTarget } from "@/api/trade/types";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { currentSessionTargets } from "./instance-confirm";
import InstanceConfirmDialog from "./instance-confirm-dialog.vue";
import ShadowTargetTable from "./shadow-target-table.vue";

defineOptions({ name: "TrialPanel" });

/** 实例详情页在试运行时显示：最近几期影子目标与“开始下单”。 */
const props = defineProps<{ instance: StrategyInstance; disabled?: boolean }>();
const emit = defineEmits<{ confirmed: [] }>();

const SHADOW_LIMIT = 5;
const targets = ref<ShadowTarget[]>([]);
const loading = ref(false);
const error = ref("");
const dialog = ref<InstanceType<typeof InstanceConfirmDialog> | null>(null);
const requests = createLatestRequestGuard();

async function load() {
  const request = requests.begin();
  loading.value = true;
  try {
    const rsp = await listShadowTargets(props.instance.instance_id, SHADOW_LIMIT);
    if (!request.isLatest()) return;
    targets.value = currentSessionTargets(rsp.targets || [], props.instance.session_id);
    error.value = "";
  } catch (cause) {
    if (request.isLatest()) error.value = cause instanceof Error && cause.message ? cause.message : "请稍后重试";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}
// 出了新的一期或换了会话就重读
watch([() => props.instance.instance_id, () => props.instance.session_id, () => props.instance.last_bar_end_time], load, {
  immediate: true
});

function open() {
  dialog.value?.open(props.instance, { onSettled: () => emit("confirmed") });
}
</script>

<style scoped>
.trial {
  display: grid;
  gap: var(--moox-space-2);
  margin-bottom: var(--moox-space-3);
}

.trial-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 12px;
}

.trial-head .arco-btn {
  margin-left: auto;
}

.muted {
  margin: 0;
  color: var(--color-text-3);
  font-size: 12px;
}
</style>
