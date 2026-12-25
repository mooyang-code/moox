<template>
  <div class="key-events">
    <a-space v-if="showFilters" wrap class="key-events-filters">
      <a-select
        v-model="filters.event"
        placeholder="全部事件"
        allow-clear
        allow-search
        allow-create
        style="width: 200px"
        @change="search"
      >
        <a-option v-for="(label, value) in KEY_EVENT_LABELS" :key="value" :value="value">{{ label }}</a-option>
      </a-select>
      <ZonedRangePicker v-model="filters.range" :zone="zone" style="width: 400px" @update:model-value="search" />
    </a-space>
    <a-alert v-if="loadError" type="error" class="key-events-error">
      关键事件读取失败：{{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-table row-key="cursor" size="small" :data="rows" :loading="loading" :bordered="{ cell: true }" :pagination="false">
      <template #columns>
        <a-table-column :title="zoneTitle('时间', zone)" :width="180">
          <template #cell="{ record }">{{ cellTime(record.logged_at, zone) }}</template>
        </a-table-column>
        <a-table-column v-if="showSpace" title="空间" :width="110">
          <template #cell="{ record }">{{ eventSpaceId(record) || "系统事件" }}</template>
        </a-table-column>
        <a-table-column title="事件" :width="160">
          <template #cell="{ record }"
            ><span :title="record.event">{{ keyEventLabel(record.event) }}</span></template
          >
        </a-table-column>
        <a-table-column title="内容" data-index="message" />
        <a-table-column title="详情" :width="80" align="center">
          <template #cell="{ record }">
            <a-button type="text" size="mini" @click="selected = record">查看</a-button>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <div v-if="!loading && !rows.length" class="key-events-empty">这段时间里没有这类事件（关键事件保存 7 天）</div>
    <div v-if="hasMore" class="key-events-more">
      <a-button size="small" :loading="loadingMore" @click="loadMore">加载更早的事件</a-button>
    </div>
    <a-modal :visible="!!selected" :footer="false" width="720px" title="事件详情" @cancel="selected = null">
      <dl v-if="selected" class="key-events-detail">
        <dt>时间</dt>
        <dd>{{ formatInstant(selected.logged_at, zone) }}</dd>
        <dt>事件名</dt>
        <dd class="key-events-mono">{{ selected.event || "-" }}</dd>
        <dt>组件@主机</dt>
        <dd>{{ selected.component || "--" }}@{{ selected.host || "--" }}</dd>
        <dt>内容</dt>
        <dd>{{ selected.message }}</dd>
        <template v-for="[key, value] of eventFields(selected)" :key="key">
          <dt class="key-events-mono">{{ key }}</dt>
          <dd class="key-events-mono">{{ value }}</dd>
        </template>
        <dt>链路号</dt>
        <dd>
          <a v-if="selected.trace_id" @click="openTrace(selected)">{{ selected.trace_id }}</a>
          <template v-else>--</template>
        </dd>
      </dl>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { serverNow } from "@/api/http";
import { logCenterApi, type LogRow } from "@/api/logcenter";
import { opsLogTracePath } from "@/router/links";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { cellTime, formatInstant, toInstantMs, zoneTitle } from "@/utils/time-zone";
import ZonedRangePicker from "@/components/zoned-date-picker/zoned-range-picker.vue";
import { KEY_EVENT_LABELS, eventFields, eventSpaceId, keyEventLabel, keyEventsLogsQL, type EventScope } from "./key-events";

/**
 * 关键事件列表：查日志中心里带事件名的日志（LogCenter.Query，纯过滤按游标翻页）。
 * 关键事件只保存 7 天，不给时间范围时就查最近 7 天。
 */
const props = withDefaults(
  defineProps<{
    /** 只看这些事件名；为空表示全部带事件名的日志 */
    events?: string[];
    spaceId?: string;
    /** 只看不属于任何空间的事件（登录、组件启动等），与 spaceId 二选一 */
    global?: boolean;
    /** 时间的显示时区：空间的事件用空间时区，系统事件用 UTC。组件不自己读空间，由调用方传入 */
    zone?: string;
    pageSize?: number;
    showFilters?: boolean;
    showSpace?: boolean;
  }>(),
  { events: () => [], spaceId: "", global: false, zone: "UTC", pageSize: 20, showFilters: false, showSpace: false }
);

/** 关键事件的保留期（日志中心 retention_days），不给时间范围时查这么久。 */
const RETENTION_MS = 7 * 24 * 60 * 60 * 1000;

const router = useRouter();
const guard = createLatestRequestGuard();
const loading = ref(false);
const loadingMore = ref(false);
// 读取失败时显示原因和重试，不能只留一张空表让人以为没有事件。
const loadError = ref("");
const rows = ref<LogRow[]>([]);
const hasMore = ref(false);
const cursor = ref("");
const selected = ref<LogRow | null>(null);
// range 是 [起, 止) 毫秒时刻，按调用方给的时区选择
const filters = ref({ event: "", range: null as [number, number] | null });

const scope = computed<EventScope>(() => (props.global ? { global: true } : props.spaceId ? { spaceId: props.spaceId } : {}));
// shown 是当次查询用的条件与时间范围：翻页要接着用同一份，不能重新算（算出来的区间会往后挪，接不上游标）。
const shown = ref({ start_at: "", end_at: "", logsql: "" });

/** 服务端的现在：浏览器时钟可能不准，按最近一次响应的 Date 头换算。 */
function nowMs() {
  return serverNow() ?? Date.now();
}

/**
 * 每次查询现算条件与时间范围。时间范围不能用 computed：没选范围时终点是“现在”，
 * 而“现在”不是响应式依赖，computed 求值一次就再也不失效（本页签被 keep-alive 缓存着不销毁），
 * 之后新产生的事件就全查不到了。
 */
function buildQuery() {
  const range = filters.value.range;
  const end = range ? range[1] : nowMs();
  return {
    start_at: String(range ? range[0] : end - RETENTION_MS),
    end_at: String(end),
    logsql: keyEventsLogsQL(filters.value.event ? [filters.value.event] : props.events, scope.value)
  };
}

async function load() {
  const request = guard.begin();
  const query = buildQuery();
  loading.value = true;
  // 上一次翻页还在途时它的 isLatest() 已经为假，不会自己收尾，这里一并复位免得按钮一直转圈。
  loadingMore.value = false;
  try {
    const data = await logCenterApi.query({ ...query, limit: props.pageSize, order: "desc" });
    if (!request.isLatest()) return;
    // 翻页只沿用查成功的那次条件：查失败时这里不动，列表与游标在下面的 catch 里清空。
    shown.value = query;
    rows.value = data.rows ?? [];
    hasMore.value = !!data.has_more;
    cursor.value = data.next_cursor ?? "";
    loadError.value = "";
  } catch (error) {
    if (!request.isLatest()) return;
    rows.value = [];
    hasMore.value = false;
    loadError.value = error instanceof Error && error.message ? error.message : "请稍后重试";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

async function loadMore() {
  if (!cursor.value || loading.value || loadingMore.value) return;
  const request = guard.begin();
  loadingMore.value = true;
  try {
    const data = await logCenterApi.query({ ...shown.value, limit: props.pageSize, order: "desc", cursor: cursor.value });
    if (!request.isLatest()) return;
    rows.value = [...rows.value, ...(data.rows ?? [])];
    hasMore.value = !!data.has_more;
    cursor.value = data.next_cursor ?? "";
    loadError.value = "";
  } catch (error) {
    if (request.isLatest()) loadError.value = error instanceof Error && error.message ? error.message : "请稍后重试";
  } finally {
    loadingMore.value = false;
  }
}

function search() {
  void load();
}

/** 按链路号查这条事件前后的程序日志。 */
function openTrace(row: LogRow) {
  selected.value = null;
  void router.push(opsLogTracePath(row.trace_id ?? "", toInstantMs(row.logged_at) ?? nowMs()));
}

watch(
  () => [props.spaceId, props.global, props.events.join(",")],
  () => {
    guard.invalidate();
    rows.value = [];
    hasMore.value = false;
    selected.value = null;
    search();
  }
);
onMounted(() => void load());
defineExpose({ reload: load });
</script>

<style scoped>
.key-events-filters {
  margin-bottom: var(--moox-space-2);
}
.key-events-error {
  margin-bottom: var(--moox-space-2);
}
.key-events-empty,
.key-events-more {
  margin-top: var(--moox-space-2);
  color: var(--color-text-3);
  font-size: 12px;
}
.key-events-more {
  text-align: center;
}
.key-events-detail {
  display: grid;
  grid-template-columns: 160px 1fr;
  gap: var(--moox-space-1) var(--moox-space-3);
  margin: 0;
}
.key-events-detail dt {
  color: var(--color-text-3);
}
.key-events-detail dd {
  margin: 0;
  word-break: break-all;
}
.key-events-mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12px;
}
</style>
