<template>
  <div class="section-title list-title">
    回放记录
    <a-button v-if="comparing.length" size="mini" type="primary" :disabled="comparing.length < 2" @click="emit('compare')"
      >对比 {{ comparing.length }} 个</a-button
    >
  </div>
  <a-empty v-if="!loading && !replays.length" description="还没有回放">
    <a-button type="primary" size="small" @click="emit('create')">发起回放</a-button>
  </a-empty>
  <a-list v-else :data="replays" :loading="loading" :bordered="false" size="small">
    <template #item="{ item }">
      <a-list-item class="replay-item" :class="{ active: item.replay_id === selectedId }">
        <a-checkbox
          class="replay-check"
          :model-value="comparing.includes(item.replay_id)"
          :disabled="!parseMetrics(item.metrics_json) || (comparing.length >= MAX_COMPARE && !comparing.includes(item.replay_id))"
          :aria-label="`对比 ${item.replay_id}`"
          :title="parseMetrics(item.metrics_json) ? `勾选 2～${MAX_COMPARE} 个对比` : '跑完才能对比'"
          @change="emit('toggleCompare', item)"
        />
        <button
          type="button"
          class="replay-row"
          :aria-current="item.replay_id === selectedId ? 'true' : undefined"
          @click="emit('select', item.replay_id)"
        >
          <span class="replay-line">
            <a-tag size="small" :color="replayStatusColor(item.status)">{{ replayStatusLabel(item.status) }}</a-tag>
            <a-tag v-if="item.pinned" size="small" color="gold" class="pinned-tag">已固定</a-tag>
            <span class="replay-source">{{ replaySourceLabel(item, strategies) }}</span>
          </span>
          <span class="replay-line muted mono">{{ replayTasksText(item) }}</span>
          <span class="replay-line muted">{{ replayRangeLabel(item, displayZone) }}</span>
          <span v-if="maskedReplayId && item.replay_id === maskedReplayId" class="replay-line muted">已遮盖 OOS</span>
          <span v-else-if="replayMetricsLine(item.metrics_json)" class="replay-line">{{
            replayMetricsLine(item.metrics_json)
          }}</span>
          <span v-if="item.status === 'running' && toInstantMs(item.progress_time) !== null" class="replay-line muted">
            进度 {{ formatInstant(item.progress_time, displayZone) }}
          </span>
        </button>
      </a-list-item>
    </template>
  </a-list>
  <a-pagination
    v-if="total > pageSize"
    class="replay-pager"
    size="small"
    simple
    :current="page"
    :page-size="pageSize"
    :total="total"
    @change="emit('pageChange', $event)"
  />
</template>

<script setup lang="ts">
import type { Replay, Strategy } from "@/api/strategy/types";
import {
  parseMetrics,
  replayMetricsLine,
  replayRangeLabel,
  replaySourceLabel,
  replayStatusColor,
  replayTasksText,
  replayStatusLabel
} from "@/views/strategy/replay/model";
import { formatInstant, toInstantMs } from "@/utils/time-zone";
import { MAX_COMPARE } from "@/views/strategy/replay/compare-model";
import { useDisplayZone } from "@/hooks/useDisplayZone";

// 页面时间按当前空间登记的时区显示
const displayZone = useDisplayZone();

defineProps<{
  replays: Replay[];
  strategies: Strategy[];
  selectedId: string;
  loading: boolean;
  page: number;
  pageSize: number;
  total: number;
  /** 勾选了要对比的回放编号 */
  comparing: string[];
  /** 当前处于 OOS 遮盖状态的回放编号：列表行隐藏全样本收益与回撤避免泄露 */
  maskedReplayId?: string;
}>();
const emit = defineEmits<{ select: [string]; pageChange: [number]; create: []; toggleCompare: [Replay]; compare: [] }>();
</script>

<style scoped>
.section-title {
  margin-bottom: 8px;
  font-weight: 600;
}
.list-title {
  margin-top: 0;
}
.list-title {
  display: flex;
  align-items: center;
  justify-content: space-between;
  min-height: 24px;
}
.replay-item :deep(.arco-list-item-content) {
  display: flex;
  align-items: flex-start;
  gap: 8px;
}
.replay-check {
  flex: none;
  padding-left: 0;
}
.replay-row {
  display: grid;
  gap: 2px;
  width: 100%;
  padding: 0;
  border: none;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.replay-row:focus-visible {
  outline: 2px solid rgb(var(--arcoblue-6));
  outline-offset: 2px;
}
.replay-line {
  display: block;
  overflow-wrap: anywhere;
}
.replay-pager {
  margin-top: 8px;
}
/* 整条可点：悬停加浅底色；选中的一条用浅主色底，来源名加粗，和右侧详情对应 */
.replay-item {
  border-radius: 4px;
  transition: background-color 0.1s;
}
.replay-item:hover {
  background: var(--color-fill-1);
}
.replay-item.active {
  background: var(--color-primary-light-1);
}
.replay-item.active .replay-source {
  font-weight: 600;
}
.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
</style>
