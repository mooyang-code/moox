<template>
  <a-drawer
    :visible="Boolean(props.info)"
    :width="700"
    :footer="false"
    unmount-on-close
    :title="title"
    @cancel="emit('close')"
    @close="emit('close')"
  >
    <template v-if="props.info">
      <div class="detail-head">
        <a-tag :color="statusTag.color">{{ statusTag.label }}</a-tag>
        <HealthTag v-if="health.key !== set.status" :set="set" :last-run="props.info.last_run" />
        <span class="detail-head__id">{{ set.task_id }}</span>
        <a-space class="detail-head__actions" wrap>
          <a-button v-if="actionKind === 'retry'" size="small" type="primary" :loading="props.busy" @click="emit('retry', set)">
            重试激活
          </a-button>
          <a-popconfirm
            v-if="actionKind === 'disable'"
            content="停用后不再接收周期事件；结果数据集保留，确认停用？"
            @ok="emit('toggleStatus', set, 'disabled')"
          >
            <a-button size="small" status="danger" :loading="props.busy">停用</a-button>
          </a-popconfirm>
          <a-popconfirm v-if="actionKind === 'enable'" :content="ENABLE_ENGINE_HINT" @ok="emit('toggleStatus', set, 'enabled')">
            <a-button size="small" type="primary" status="success" :loading="props.busy">启用</a-button>
          </a-popconfirm>
        </a-space>
      </div>

      <section class="detail-section">
        <h3>基本信息</h3>
        <a-descriptions :column="2" bordered size="small">
          <a-descriptions-item label="任务名称">{{ set.name || "-" }}</a-descriptions-item>
          <a-descriptions-item label="计算任务 ID">{{ set.task_id }}</a-descriptions-item>
          <a-descriptions-item label="频率">{{ formatBar(set.frequency) }}</a-descriptions-item>
          <a-descriptions-item label="关联策略实例">
            <a-link v-if="set.bound_instance_id" @click="router.push(strategyInstanceDetailLink(set.bound_instance_id))">{{
              set.bound_instance_id
            }}</a-link>
            <span v-else class="detail-hint">尚未关联：创建策略实例时选择这个任务，关联后永久有效</span>
          </a-descriptions-item>
          <a-descriptions-item label="源数据集" :span="2">{{ sourceName }}（{{ set.source_dataset_id }}）</a-descriptions-item>
          <a-descriptions-item label="结果数据集" :span="2">{{ set.result_dataset_id }}</a-descriptions-item>
          <a-descriptions-item label="创建时间">{{ formatInstant(set.created_at, displayZone) }}</a-descriptions-item>
          <a-descriptions-item label="更新时间">{{ formatInstant(set.updated_at, displayZone) }}</a-descriptions-item>
        </a-descriptions>
      </section>

      <MemberSection class="detail-section" :info="props.info" :title="title" />

      <section class="detail-section">
        <h3>前往</h3>
        <a-space wrap>
          <a-button size="small" @click="goDefinitions">因子定义</a-button>
          <a-button size="small" @click="goTab('results')">计算结果</a-button>
          <a-button size="small" @click="goTab('recalc')">补算</a-button>
        </a-space>
      </section>

      <section class="detail-section danger-zone">
        <h3>危险区</h3>
        <a-tooltip :content="removeState.reason" :disabled="!removeState.disabled">
          <span>
            <a-button status="danger" :disabled="removeState.disabled" @click="emit('delete', set)">删除计算任务…</a-button>
          </span>
        </a-tooltip>
        <p class="detail-hint">
          删除前需要先停用并移除全部因子；已关联策略实例的任务不能删除；可选择同时清理结果数据集（purge，不可恢复）。
        </p>
      </section>
    </template>
  </a-drawer>
</template>

<script setup lang="ts">
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatBar } from "@/utils/frequency";
import { formatInstant } from "@/utils/time-zone";
import { computed } from "vue";
import { useRouter } from "vue-router";
import type { FactorTask, FactorTaskInfo } from "@/api/factor/types";
import { factorDefinitionsPath, factorTasksLocation, strategyInstanceDetailLink } from "@/router/links";
import { useFactorStore } from "@/store/modules/factor";
import { taskHealth } from "@/views/factor/shared/health";
import HealthTag from "@/views/factor/shared/health-tag.vue";
import { taskStatusTag } from "@/views/factor/shared/status";
import { deleteState, ENABLE_ENGINE_HINT, taskActionKind } from "./compute-tasks-model";
import MemberSection from "./member-section.vue";

defineOptions({ name: "FactorTaskDetailDrawer" });

// 页面时间按当前空间登记的时区显示
const displayZone = useDisplayZone();
const props = defineProps<{ info?: FactorTaskInfo; busy?: boolean }>();
const emit = defineEmits<{
  (e: "close"): void;
  (e: "retry", set: FactorTask): void;
  (e: "toggleStatus", set: FactorTask, next: "enabled" | "disabled"): void;
  (e: "delete", set: FactorTask): void;
}>();

const router = useRouter();
const store = useFactorStore();

const set = computed(() => props.info?.factor_task as FactorTask);
const title = computed(() => (props.info ? store.taskLabel(set.value) : ""));
const statusTag = computed(() => taskStatusTag(set.value?.status || ""));
const health = computed(() => taskHealth(set.value ?? { status: "pending", frequency: "" }, props.info?.last_run));
const actionKind = computed(() => (set.value ? taskActionKind(set.value) : "none"));
const removeState = computed(() => (props.info ? deleteState(props.info) : { disabled: true, reason: "" }));
const sourceName = computed(() =>
  set.value ? store.datasetNames[set.value.source_dataset_id] || set.value.source_dataset_id : ""
);
function goDefinitions() {
  void router.push(factorDefinitionsPath());
}

function goTab(tab: "results" | "recalc") {
  void router.push(factorTasksLocation({ tab, task: set.value.task_id }));
}
</script>

<style scoped>
.detail-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--moox-space-2);
}

.detail-head__id {
  color: var(--color-text-3);
  font-size: 12px;
}

.detail-head__actions {
  margin-left: auto;
}

.detail-section {
  margin-top: var(--moox-space-4);
}

.detail-section h3 {
  margin: 0 0 var(--moox-space-2);
  font-size: 15px;
  font-weight: 600;
}

.detail-hint {
  margin: var(--moox-space-2) 0 0;
  color: var(--color-text-3);
  font-size: 12px;
}

.danger-zone {
  padding-top: var(--moox-space-3);
  border-top: 1px dashed var(--color-border-2);
}
</style>
