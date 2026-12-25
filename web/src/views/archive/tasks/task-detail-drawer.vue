<template>
  <a-drawer :visible="Boolean(task)" :width="'min(960px, 100vw)'" :footer="false" unmount-on-close @cancel="emit('close')">
    <template #title>
      <div v-if="task" class="title">
        <span>{{ name || task.dataset_id }}</span>
        <span class="sub mono">{{ task.dataset_id }}</span>
      </div>
    </template>
    <template v-if="task">
      <div class="head">
        <div>
          <span :class="`tone-${healthTone(task.health)}`">{{ healthLabel(task.health) }}</span>
          <span v-if="task.health_reason && task.health !== 'ok'" class="reason">{{ task.health_reason }}</span>
        </div>
        <a-space :size="4" wrap>
          <a-button size="small" :loading="busy[task.dataset_id || '']" @click="emit('run', task)">整段重读</a-button>
          <a-button size="small" @click="emit('edit', task)">编辑</a-button>
          <a-button size="small" @click="emit('backfill', task)">补拉区间</a-button>
          <a-button size="small" @click="emit('toggle', task)">{{ task.status === "disabled" ? "启用" : "停用" }}</a-button>
          <a-button
            size="small"
            status="danger"
            :disabled="(task.partition_count || 0) > 0"
            :title="(task.partition_count || 0) > 0 ? '已有分区的任务不能删除，只能停用' : undefined"
            @click="emit('remove', task)"
            >删除</a-button
          >
        </a-space>
      </div>

      <a-descriptions :column="{ xs: 1, sm: 1, md: 2 }" size="small" bordered class="summary">
        <a-descriptions-item label="频率 / 分区"
          >{{ formatBar(task.frequency || "") || "—" }} / {{ partitionUnitText(task.partition_unit) }}</a-descriptions-item
        >
        <a-descriptions-item label="跟随方式">执行器每分钟本地跟随 Storage 变更日志</a-descriptions-item>
        <a-descriptions-item label="最近成功的跟随">{{ formatInstant(task.last_success_at, zone) }}</a-descriptions-item>
        <a-descriptions-item label="最近本地跟随">
          <div>{{ formatInstant(task.last_follow_at, zone) }}</div>
          <div v-if="rescanProgressText(task, zone)" class="sub tone-warn">{{ rescanProgressText(task, zone) }}</div>
          <div v-if="task.last_follow_error" class="sub tone-bad">{{ task.last_follow_error }}</div>
          <div v-else-if="task.last_follow_message" class="sub">{{ task.last_follow_message }}</div>
        </a-descriptions-item>
        <a-descriptions-item label="定稿至">{{ formatInstant(task.final_until, zone) }}</a-descriptions-item>
        <a-descriptions-item label="回补起点">{{ formatInstant(task.backfill_from, zone) }}</a-descriptions-item>
        <a-descriptions-item label="线上保留">{{ formatRetention(task.retention) }}</a-descriptions-item>
        <a-descriptions-item label="归档目录">
          <span class="mono">{{ taskDir(task) }}</span>
        </a-descriptions-item>
        <a-descriptions-item label="创建时间">{{ formatInstant(task.created_at, zone) }}</a-descriptions-item>
      </a-descriptions>

      <div v-if="task.blocked_reason" class="blocked">
        <div class="blocked-title">分区登记被拒</div>
        <div class="pre">{{ task.blocked_reason }}</div>
        <div class="sub">
          这通常是暂存库丢失后用残缺数据重新导出。需要在因子机上核对原文件，再删掉 mgr 里对应的分区登记后重跑，见模块文档第 9 节。
        </div>
      </div>

      <div v-if="task.unrecoverable?.length" class="unrecoverable">
        <div class="unrecoverable-head">
          <span>无法补齐的区间（超出线上保留期）</span>
          <a-button size="mini" status="danger" @click="confirmClearUnrecoverable">清除这些记录</a-button>
        </div>
        <a-table :data="task.unrecoverable" :pagination="false" size="mini" :bordered="{ cell: true }">
          <template #columns>
            <a-table-column title="标的"
              ><template #cell="{ record }">{{ record.subject_id || "全部标的" }}</template></a-table-column
            >
            <a-table-column title="序列标签" data-index="series_tag" />
            <a-table-column title="起"
              ><template #cell="{ record }">{{ formatInstant(record.start_time, zone) }}</template></a-table-column
            >
            <a-table-column title="止"
              ><template #cell="{ record }">{{ formatInstant(record.end_time, zone) }}</template></a-table-column
            >
          </template>
        </a-table>
      </div>

      <PageTitleTabs
        :model-value="query.tab"
        :items="DETAIL_TABS"
        size="small"
        aria-label="归档任务详情"
        class="detail-tabs"
        @change="key => emit('update:query', { tab: tabOf(key) })"
      />
      <TaskRuns
        v-if="query.tab === 'runs'"
        :dataset-id="task.dataset_id || ''"
        :query="query"
        :zone="zone"
        :now-ms="nowMs"
        :task-running="task.last_run?.status === 'running'"
        :remote-enabled="remoteEnabled"
        :refresh-key="runsRefreshKey"
        @update:query="patch => emit('update:query', patch)"
        @changed="emit('changed')"
      />
      <TaskPartitions
        v-if="query.tab === 'partitions'"
        :task="task"
        :space-id="spaceId"
        :query="query"
        :zone="zone"
        :remote-enabled="remoteEnabled"
        @update:query="patch => emit('update:query', patch)"
      />
      <TaskRecent
        v-if="query.tab === 'recent'"
        :space-id="spaceId"
        :dataset-id="task.dataset_id || ''"
        :frequency="task.frequency"
        :subject="query.subject"
        :zone="zone"
        :last-success-at="task.last_success_at"
        @update:subject="subject => emit('update:query', { subject })"
      />
    </template>
  </a-drawer>
</template>

<script setup lang="ts">
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import { reportError } from "@/api/http";
import { Message, Modal } from "@arco-design/web-vue";
import { clearArchiveUnrecoverable, type ArchiveTask } from "@/api/archive";
import { formatBar } from "@/utils/frequency";
import { formatInstant } from "@/utils/time-zone";
import { formatRetention } from "@/utils/retention";
import {
  healthLabel,
  healthTone,
  partitionUnitText,
  rescanProgressText,
  type ArchiveQuery,
  type DetailTab
} from "../shared/archive-model";
import TaskPartitions from "./task-partitions.vue";
import TaskRecent from "./task-recent.vue";
import TaskRuns from "./task-runs.vue";

/** 任务详情（?task=）：数据来自任务表那一行，轮询刷新任务表时一并更新；页签、筛选、页码都在 URL 里。 */
const props = defineProps<{
  task: ArchiveTask | undefined;
  name: string;
  spaceId: string;
  query: ArchiveQuery;
  zone: string;
  nowMs: number;
  busy: Record<string, boolean>;
  remoteEnabled?: boolean;
  /** 整段重读、补拉成功后变化：运行记录重读 */
  runsRefreshKey?: number;
}>();
const emit = defineEmits<{
  "update:query": [patch: Partial<ArchiveQuery>];
  close: [];
  run: [task: ArchiveTask];
  edit: [task: ArchiveTask];
  backfill: [task: ArchiveTask];
  toggle: [task: ArchiveTask];
  remove: [task: ArchiveTask];
  changed: [];
}>();

const DETAIL_TABS = [
  { key: "runs", label: "运行记录" },
  { key: "partitions", label: "分区" },
  { key: "recent", label: "最新数据" }
] as const;

const tabOf = (key: string): DetailTab =>
  String(key) === "partitions" ? "partitions" : String(key) === "recent" ? "recent" : "runs";

/** 任务目录（相对归档根目录）：<空间>/<用途>/<目录名> */
const taskDir = (task: ArchiveTask) =>
  task.dir_name ? [task.space_id || props.spaceId, task.purpose, task.dir_name].filter(Boolean).join("/") : "—";

function confirmClearUnrecoverable() {
  const id = props.task?.dataset_id || "";
  Modal.confirm({
    title: "清除无法补齐的记录？",
    content: "清除后健康等级不再因此显示异常。这些区间的数据已经超出线上保留期，清除不会找回数据。",
    okText: "清除",
    okButtonProps: { status: "danger" },
    cancelText: "取消",
    onBeforeOk: async () => {
      try {
        await clearArchiveUnrecoverable({ dataset_id: id });
      } catch (error) {
        reportError(error);
        return false;
      }
      Message.success("已清除");
      emit("changed");
      return true;
    }
  });
}
</script>

<style scoped>
.title {
  display: flex;
  align-items: baseline;
  gap: 8px;
}

.head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: var(--moox-space-3);
}

.reason {
  margin-left: 8px;
  color: var(--color-text-2);
}

.summary {
  margin-bottom: var(--moox-space-3);
}

.blocked {
  margin-bottom: var(--moox-space-3);
  padding: 8px 12px;
  border-left: 3px solid rgb(var(--red-6));
  background: var(--color-fill-1);
}

.blocked-title {
  color: rgb(var(--red-6));
  font-weight: 600;
}

.pre {
  white-space: pre-wrap;
  word-break: break-all;
}

.unrecoverable {
  margin-bottom: var(--moox-space-3);
}

.unrecoverable-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 6px;
}

.sub {
  color: var(--color-text-3);
  font-size: 12px;
}

.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.tone-ok {
  color: rgb(var(--green-6));
}

.tone-warn {
  color: rgb(var(--orange-6));
}

.tone-bad {
  color: rgb(var(--red-6));
}

.tone-muted {
  color: var(--color-text-3);
}

.detail-tabs {
  margin: var(--moox-space-3) 0 var(--moox-space-2);
}
</style>
