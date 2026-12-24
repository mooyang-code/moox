<template>
  <div class="moox-page compute-tasks-page">
    <div class="moox-inner">
      <a-alert v-if="!spaceId" type="warning" show-icon>请先在顶部选择空间</a-alert>
      <template v-else>
        <a-alert v-if="store.loadError" type="error" show-icon class="tasks-alert">
          {{ store.loadError }}
          <template #action><a-button size="mini" @click="reload">重试</a-button></template>
        </a-alert>

        <HistorySeedNotice />

        <EngineStatusStrip ref="engineStatus" />

        <div class="result-toolbar">
          <span class="result-count">
            共 {{ filteredTasks.length }} 个计算任务
            <InfoTip
              text="一个计算任务 = 一个源数据集 × 一个频率，持续计算一组因子，写入一个结果数据集和默认视图；一个任务只能被一个策略实例独占使用，关联永久有效。"
            />
          </span>
          <a-space wrap>
            <a-input-search v-model="filters.keyword" allow-clear placeholder="搜索计算任务或源数据集" class="tasks-search" />
            <a-select v-model="filters.status" allow-clear placeholder="全部状态" class="tasks-status">
              <a-option v-for="option in statusOptions" :key="option.value" :value="option.value">{{ option.label }}</a-option>
            </a-select>
            <a-button type="primary" status="success" @click="createVisible = true">
              <template #icon><icon-plus /></template>
              新建计算任务
            </a-button>
          </a-space>
        </div>

        <a-table
          row-key="task_id"
          size="small"
          :bordered="{ cell: true }"
          :data="rows"
          :loading="store.loading && !store.tasks.length"
          :pagination="false"
          :scroll="{ x: 'max-content' }"
        >
          <template #empty>
            <a-empty :description="emptyText" />
          </template>
          <template #columns>
            <a-table-column title="计算任务" :width="240">
              <template #cell="{ record }">
                <a-link @click="openDetail(record.task_id)">{{ record.label }}</a-link>
                <div class="cell-sub">{{ record.task_id }}</div>
              </template>
            </a-table-column>
            <a-table-column title="源数据集" :width="200" :ellipsis="true" :tooltip="true">
              <template #cell="{ record }">{{ record.sourceName }}</template>
            </a-table-column>
            <a-table-column title="频率" :width="130">
              <template #cell="{ record }">{{ formatBar(record.freq) }}</template>
            </a-table-column>
            <a-table-column title="关联实例" :width="150" :ellipsis="true" :tooltip="true">
              <template #cell="{ record }">{{ record.boundInstance || "-" }}</template>
            </a-table-column>
            <a-table-column title="因子" :width="90" align="center">
              <template #cell="{ record }">{{ record.members }}</template>
            </a-table-column>
            <a-table-column title="状态" :width="90" align="center">
              <template #cell="{ record }">
                <a-tag size="small" :color="record.statusTag.color">{{ record.statusTag.label }}</a-tag>
              </template>
            </a-table-column>
            <a-table-column title="周期健康" :width="100" align="center">
              <template #cell="{ record }">
                <HealthTag :set="record.info.factor_task" :last-run="record.info.last_run" />
              </template>
            </a-table-column>
            <a-table-column title="最近周期" :width="190">
              <template #cell="{ record }">
                <span>{{ record.lastPeriod }}</span>
                <div v-if="record.lag" class="cell-sub">{{ record.lag }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="230" align="center" fixed="right">
              <template #cell="{ record }">
                <a-space wrap>
                  <a-button size="mini" type="text" @click="openDetail(record.task_id)">详情</a-button>
                  <a-button
                    v-if="record.action === 'retry'"
                    size="mini"
                    type="text"
                    :loading="busyTaskIds.has(record.task_id)"
                    @click="retryActivation(record.info.factor_task)"
                  >
                    重试激活
                  </a-button>
                  <a-popconfirm
                    v-if="record.action === 'disable'"
                    content="停用后不再接收周期事件；结果数据集和 View 保留，确认停用？"
                    @ok="toggleStatus(record.info.factor_task, 'disabled')"
                  >
                    <a-button size="mini" type="text" status="danger" :loading="busyTaskIds.has(record.task_id)">停用</a-button>
                  </a-popconfirm>
                  <a-popconfirm
                    v-if="record.action === 'enable'"
                    :content="ENABLE_ENGINE_HINT"
                    @ok="toggleStatus(record.info.factor_task, 'enabled')"
                  >
                    <a-button size="mini" type="text" status="success" :loading="busyTaskIds.has(record.task_id)">启用</a-button>
                  </a-popconfirm>
                  <a-tooltip :content="record.remove.reason" :disabled="!record.remove.disabled">
                    <span>
                      <a-button
                        size="mini"
                        type="text"
                        status="danger"
                        :disabled="record.remove.disabled"
                        @click="openDelete(record.info.factor_task)"
                      >
                        删除
                      </a-button>
                    </span>
                  </a-tooltip>
                </a-space>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>
    </div>

    <TaskCreateModal v-model:visible="createVisible" @created="onCreated" />

    <TaskDetailDrawer
      :info="detailInfo"
      :busy="busyTaskIds.has(detailInfo?.factor_task.task_id ?? '')"
      @close="closeDetail"
      @retry="retryActivation"
      @toggle-status="toggleStatus"
      @delete="openDelete"
    />

    <a-modal
      v-model:visible="deleteVisible"
      title="删除计算任务"
      :width="560"
      :ok-loading="busyTaskIds.has(target?.task_id ?? '')"
      :ok-button-props="{ status: 'danger', disabled: !deleteConfirmed }"
      :on-before-ok="confirmDelete"
    >
      <a-radio-group v-model="purge" direction="vertical">
        <a-radio :value="false">仅删除计算任务（保留结果数据集和已写入的数据）</a-radio>
        <a-radio :value="true">同时清理结果数据集（purge，不可恢复）</a-radio>
      </a-radio-group>
      <a-form-item v-if="purge" class="delete-confirm" :label="`请输入 ${target?.task_id} 以确认`">
        <a-input v-model="confirmText" allow-clear />
      </a-form-item>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import HistorySeedNotice from "@/components/history-seed-notice/index.vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { computed, onBeforeUnmount, reactive, ref } from "vue";
import { useRoute } from "vue-router";
import { Message } from "@arco-design/web-vue";
import { createFactorTask, deleteFactorTask, setFactorTaskStatus } from "@/api/factor";
import type { FactorTask, FactorTaskInfo } from "@/api/factor/types";
import { barLagText, formatPeriod } from "@/views/factor/shared/health";
import HealthTag from "@/views/factor/shared/health-tag.vue";
import InfoTip from "@/components/info-tip/index.vue";
import { taskStatusTag } from "@/views/factor/shared/status";
import { useFactorScope } from "@/views/factor/shared/use-factor-scope";
import {
  deleteState,
  ENABLE_ENGINE_HINT,
  filterTasks,
  memberCountText,
  taskActionKind,
  type TaskFilters
} from "./compute-tasks-model";
import TaskCreateModal from "./task-create-modal.vue";
import TaskDetailDrawer from "./task-detail-drawer.vue";
import EngineStatusStrip from "./engine-status-strip.vue";
import { hasInt64 } from "@/utils/int64";
import { formatBar } from "@/utils/frequency";

defineOptions({ name: "FactorComputeTasks" });

// 页面时间按当前空间登记的时区显示
const displayZone = useDisplayZone();
const route = useRoute();
// 顶部状态条的补算作业和计算任务、引擎状态同一轮刷新
const engineStatus = ref<InstanceType<typeof EngineStatusStrip>>();
const { store, spaceId, navigate, reload } = useFactorScope({ extraPoll: async () => engineStatus.value?.loadJobs() });

const statusOptions = [
  { value: "enabled", label: "运行中" },
  { value: "pending", label: "创建中" },
  { value: "disabled", label: "已停用" }
] as const;

const filters = reactive<TaskFilters>({ keyword: "", status: "" });
const createVisible = ref(false);
// 正在操作的计算任务：按行记录，操作一行时别的行的按钮不跟着转圈；连点两行时两行都保持转圈直到各自结束
const busyTaskIds = reactive(new Set<string>());

const filteredTasks = computed(() => filterTasks(store.tasks, filters, (set: FactorTask) => store.taskLabel(set)));
/** 空表的说法：读取失败、筛选无结果、确实没有，三种分开写。 */
const emptyText = computed(() => {
  if (store.tasks.length) return "没有符合筛选条件的计算任务";
  if (store.loadError) return "计算任务读取失败，见上方提示";
  return "当前空间没有计算任务";
});

const rows = computed(() =>
  filteredTasks.value.map((info: FactorTaskInfo) => ({
    task_id: info.factor_task.task_id,
    info,
    label: store.taskLabel(info.factor_task),
    sourceName: store.datasetNames[info.factor_task.source_dataset_id] || info.factor_task.source_dataset_id,
    freq: info.factor_task.frequency,
    boundInstance: info.factor_task.bound_instance_id || "",
    members: memberCountText(info),
    statusTag: taskStatusTag(info.factor_task.status),
    action: taskActionKind(info.factor_task),
    remove: deleteState(info),
    lastPeriod:
      info.last_run && hasInt64(info.last_run.last_period_time)
        ? formatPeriod(info.last_run.last_period_time, info.factor_task.frequency, displayZone.value)
        : "-",
    lag: barLagText(info.factor_task.frequency, info.last_run)
  }))
);

const detailId = computed(() => {
  const value = route.query.detail;
  return typeof value === "string" ? value : "";
});
const detailInfo = computed<FactorTaskInfo | undefined>(() =>
  store.tasks.find((item: FactorTaskInfo) => item.factor_task.task_id === detailId.value)
);

function openDetail(taskId: string) {
  void navigate({ detail: taskId });
}

function closeDetail() {
  void navigate({ detail: undefined });
}

let unmounted = false;
onBeforeUnmount(() => {
  unmounted = true;
});

async function onCreated(taskId: string) {
  await store.reload({ silent: false });
  // 刷新期间页面卸载（含切空间重建）：不再把旧空间任务 ID 写进详情路由
  if (unmounted) return;
  if (!store.tasks.some((item: FactorTaskInfo) => item.factor_task.task_id === taskId)) return;
  // 刷新期间用户又打开了新的创建弹窗：这时再打开详情抽屉会盖住正在填写的新草稿
  if (createVisible.value) return;
  openDetail(taskId);
}

async function run(taskId: string, action: () => Promise<unknown>, success: string, failure: string) {
  busyTaskIds.add(taskId);
  try {
    await action();
    Message.success(success);
    await store.reload();
    return true;
  } catch (error) {
    Message.error(error instanceof Error ? error.message : failure);
    return false;
  } finally {
    busyTaskIds.delete(taskId);
  }
}

function toggleStatus(set: FactorTask, next: "enabled" | "disabled") {
  return run(
    set.task_id,
    () => setFactorTaskStatus(set.task_id, next),
    next === "enabled" ? "计算任务已启用" : "计算任务已停用",
    "更新计算任务状态失败"
  );
}

function retryActivation(set: FactorTask) {
  return run(
    set.task_id,
    () =>
      createFactorTask({
        task_id: set.task_id,
        name: set.name,
        space_id: set.space_id,
        source_dataset_id: set.source_dataset_id,
        frequency: set.frequency,
        result_dataset_id: set.result_dataset_id
      }),
    "已重新提交激活",
    "重试激活失败"
  );
}

const target = ref<FactorTask | null>(null);
const deleteVisible = ref(false);
const purge = ref(false);
const confirmText = ref("");
const deleteConfirmed = computed(() => !purge.value || confirmText.value.trim() === target.value?.task_id);

function openDelete(set: FactorTask) {
  target.value = set;
  purge.value = false;
  confirmText.value = "";
  deleteVisible.value = true;
}

async function confirmDelete() {
  const current = target.value;
  if (!current || !deleteConfirmed.value) return false;
  const ok = await run(
    current.task_id,
    () => deleteFactorTask(current.task_id, purge.value),
    purge.value ? "计算任务已删除，结果数据集清理中" : "计算任务已删除",
    "删除计算任务失败"
  );
  if (ok && detailId.value === current.task_id) closeDetail();
  return ok;
}
</script>

<style scoped lang="scss">
@use "../shared/factor-page.scss";

.compute-tasks-page {
  min-width: 0;
}

.tasks-alert,
.dialog-tip {
  margin-bottom: var(--moox-space-3);
}

.tasks-search {
  width: 240px;
}

.tasks-status {
  width: 130px;
}

.cell-sub {
  color: var(--color-text-3);
  font-size: 12px;
}

.delete-confirm {
  margin-top: var(--moox-space-3);
}
</style>
