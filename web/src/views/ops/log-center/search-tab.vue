<template>
  <div class="logs-page">
    <form class="logs-form" aria-label="程序日志条件" @submit.prevent="search">
      <div class="logs-toolbar">
        <div class="logs-range">
          <a-select v-model="range" aria-label="时间范围" @change="onRangeChange">
            <a-option v-for="item in RANGE_OPTIONS" :key="item.value" :value="item.value">{{ item.label }}</a-option>
            <a-option value="custom">自定义</a-option>
          </a-select>
        </div>
        <div v-if="range === 'custom'" class="logs-custom">
          <ZonedRangePicker
            :model-value="customWindow"
            :zone="displayZone"
            aria-label="自定义时间范围"
            @update:model-value="onCustomChange"
          />
        </div>
        <div class="logs-order">
          <a-select v-model="order" aria-label="排序" @change="search">
            <a-option value="desc">新的在前</a-option>
            <a-option value="asc">旧的在前</a-option>
          </a-select>
        </div>
        <label v-if="mode === 'form'" class="logs-switch">
          <a-switch v-model="form.important" size="small" @change="search" />
          只看错误与关键事件
        </label>
        <label class="logs-switch" :class="{ 'is-disabled': !liveAvailable }" :title="liveAvailable ? '' : liveHint">
          <a-switch v-model="live" size="small" :disabled="!liveAvailable" @change="onLiveChange" />
          实时
        </label>
        <span class="logs-toolbar__spacer" />
        <a-button @click="reset">重置</a-button>
        <a-button type="primary" html-type="submit" :loading="loading">查询</a-button>
      </div>
      <div v-if="mode === 'form'" class="logs-conditions">
        <a-select
          v-model="form.components"
          multiple
          allow-search
          allow-create
          allow-clear
          :max-tag-count="2"
          placeholder="组件"
          aria-label="组件"
        >
          <a-option v-for="item in componentOptions" :key="item" :value="item">{{ item }}</a-option>
        </a-select>
        <a-select
          v-model="form.hosts"
          multiple
          allow-search
          allow-create
          allow-clear
          :max-tag-count="2"
          placeholder="主机"
          aria-label="主机"
        >
          <a-option v-for="item in hostOptions" :key="item" :value="item">{{ item }}</a-option>
        </a-select>
        <a-select v-model="form.levels" multiple allow-clear :max-tag-count="2" placeholder="级别" aria-label="级别">
          <a-option v-for="item in LEVEL_OPTIONS" :key="item.value" :value="item.value">{{ item.label }}</a-option>
        </a-select>
        <a-input v-model="form.keyword" aria-label="关键词" placeholder="消息里的关键词（区分大小写）" allow-clear />
        <a-input v-model="form.caller" aria-label="调用位置" placeholder="调用位置，如 view/follow_apply.go" allow-clear />
        <a-input v-model="form.event" aria-label="事件名" placeholder="事件名（完整）" allow-clear />
        <a-input v-model="form.traceId" aria-label="链路号" placeholder="链路号" allow-clear />
        <a-input v-model="form.fields" aria-label="字段等于" placeholder="字段等于：键=值，多个用空格分开" allow-clear />
      </div>
      <!-- 回车查询，Shift+回车换行 -->
      <div v-else class="logs-editor" @keydown.enter.exact.prevent="search">
        <a-textarea
          v-model="logsqlText"
          aria-label="LogsQL"
          :auto-size="{ minRows: 2, maxRows: 8 }"
          placeholder="例如 level:error -component:=storage-view，或 * | stats by (component, level) count() as n | sort by (n desc) limit 20"
        />
        <p class="logs-note">
          {{ editorNote }}
        </p>
      </div>
    </form>

    <p v-if="mode === 'form' && formLogsql" class="logs-logsql">
      <span class="muted">等价 LogsQL</span>
      <button type="button" class="logs-logsql__text" title="点一下切到 LogsQL 模式继续改" @click="switchToLogsql">
        {{ formLogsql }}
      </button>
    </p>
    <a-alert v-if="error" type="error" class="logs-error">{{ error }}</a-alert>

    <div class="logs-body">
      <FacetsPanel
        class="logs-side"
        :groups="facets"
        :loading="facetsLoading"
        :error="facetsError"
        @add="addFacet"
        @exclude="excludeFacet"
      />
      <div class="logs-main">
        <section v-if="bars.length" class="logs-chart" aria-label="按时间的分布">
          <!-- 图例单独占一行放在柱子上方，坐标轴只放首尾时刻：主栏多窄都不会互相压住 -->
          <p class="logs-chart__legend">
            共 {{ hitsTotal }} 条：<i class="is-error" />错误 {{ totals.error }} <i class="is-warn" />警告 {{ totals.warn }}
            <i class="is-info" />信息 {{ totals.info }}<span class="muted">；点一根柱子只看那段时间</span>
          </p>
          <div class="logs-chart__bars">
            <button
              v-for="bar in bars"
              :key="bar.startMs"
              type="button"
              class="logs-bar"
              :disabled="!barTotal(bar)"
              :title="barTitle(bar)"
              :aria-label="barTitle(bar)"
              @click="pickBar(bar)"
            >
              <span class="logs-bar__info" :style="{ height: barHeight(bar.info) }" />
              <span class="logs-bar__warn" :style="{ height: barHeight(bar.warn) }" />
              <span class="logs-bar__error" :style="{ height: barHeight(bar.error) }" />
            </button>
          </div>
          <div class="logs-chart__axis">
            <span>{{ formatMs(bars[0].startMs) }}</span>
            <span>{{ formatMs(bars[bars.length - 1].endMs) }}</span>
          </div>
        </section>

        <p v-if="live" class="logs-note">
          实时：每 2 秒把新日志追加到顶部（只取 5 秒以前的，给各组件上报留出时间）；柱状图不随之更新。
        </p>
        <p v-if="shown && !shown.paged" class="logs-note">
          {{ pipedNote }}
        </p>

        <div v-if="stats.columns.length" class="logs-table-wrap">
          <table class="logs-table logs-stats" aria-label="统计结果">
            <thead>
              <tr>
                <th v-for="(column, index) in stats.columns" :key="index">{{ column }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="(values, index) in stats.rows" :key="index">
                <td v-for="(value, col) in values" :key="col">{{ value }}</td>
              </tr>
              <tr v-if="!stats.rows.length">
                <td :colspan="stats.columns.length" class="logs-empty">没有结果</td>
              </tr>
            </tbody>
          </table>
        </div>
        <div v-else class="logs-table-wrap">
          <table class="logs-table" aria-label="日志">
            <colgroup>
              <col style="width: 190px" />
              <col style="width: 56px" />
              <col style="width: 200px" />
              <col />
              <col style="width: 220px" />
            </colgroup>
            <thead>
              <tr>
                <th>{{ zoneTitle("时间", displayZone) }}</th>
                <th>级别</th>
                <th>组件@主机</th>
                <th>消息</th>
                <th>调用位置</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="(row, index) in rows"
                :key="row.cursor || index"
                class="logs-row"
                :class="{ 'is-focus': !!focusCursor && row.cursor === focusCursor }"
                tabindex="0"
                @click="open(row)"
                @keydown.enter="open(row)"
              >
                <td>{{ cellTime(row.logged_at, displayZone) }}</td>
                <td>
                  <span class="logs-level" :class="`is-${levelTone(row.level)}`">{{ levelLabel(row.level) }}</span>
                </td>
                <td class="logs-ellipsis">{{ streamLabel(row) }}</td>
                <td class="logs-ellipsis">
                  <span v-if="row.event" class="logs-event">{{ row.event }}</span>
                  {{ rowSummary(row) }}
                </td>
                <td class="logs-ellipsis logs-mono">{{ row.caller || "--" }}</td>
              </tr>
              <tr v-if="!rows.length">
                <td colspan="5" class="logs-empty">{{ loading ? "加载中…" : "没有符合条件的日志" }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <div v-if="hasMore" class="logs-more">
          <a-button :loading="loadingMore" @click="loadMore">{{
            shown?.order === "asc" ? "加载更晚的日志" : "加载更早的日志"
          }}</a-button>
        </div>
      </div>
    </div>

    <a-drawer v-model:visible="detailVisible" title="日志详情" width="min(760px, 100vw)" :footer="false">
      <dl v-if="selected" class="logs-detail">
        <dt>时间</dt>
        <dd>
          {{ formatInstant(selected.logged_at, displayZone) }}
          <span class="muted">（毫秒时间戳 {{ selected.logged_at || "--" }}）</span>
        </dd>
        <dt>级别</dt>
        <dd>
          <span class="logs-level" :class="`is-${levelTone(selected.level)}`">{{ levelLabel(selected.level) }}</span>
        </dd>
        <dt>组件@主机</dt>
        <dd>{{ streamLabel(selected) }}</dd>
        <dt>启动号 / 序号</dt>
        <dd class="logs-mono">{{ selected.boot || "--" }} / {{ selected.seq || "0" }}</dd>
        <dt>链路号</dt>
        <dd>
          <template v-if="selected.trace_id">
            <button
              type="button"
              class="logs-link logs-mono"
              @click="showTrace(selected.trace_id, selected.logged_at, selected.cursor)"
            >
              {{ selected.trace_id }}
            </button>
            <span class="muted logs-hint">点一下按它查这条前后各 1 小时的日志</span>
          </template>
          <template v-else>--</template>
        </dd>
        <dt>调用位置</dt>
        <dd class="logs-mono">{{ selected.caller || "--" }}</dd>
        <template v-if="selected.event">
          <dt>事件名</dt>
          <dd class="logs-mono">{{ selected.event }}</dd>
        </template>
        <dt>消息</dt>
        <dd>
          <pre class="logs-pre">{{ selected.message }}</pre>
        </dd>
        <template v-if="fieldEntries(selected).length">
          <dt>字段</dt>
          <dd>
            <table class="logs-fields">
              <tbody>
                <tr v-for="[key, value] in fieldEntries(selected)" :key="key">
                  <th>{{ key }}</th>
                  <td>{{ value }}</td>
                </tr>
              </tbody>
            </table>
          </dd>
        </template>
        <dt>前后日志</dt>
        <dd>
          <button type="button" class="logs-link" @click="showContext(selected)">
            看 {{ streamLabel(selected) }} 在这条前后各 1 分钟的日志
          </button>
        </dd>
      </dl>
    </a-drawer>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref, shallowRef, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { listAllDeployments } from "@/api/admin/sysdeploy";
import { errorMessage, serverNow } from "@/api/http";
import { logCenterApi, type LogCondition, type LogFacetsReq, type LogOrder, type LogRow } from "@/api/logcenter";
import ZonedRangePicker from "@/components/zoned-date-picker/zoned-range-picker.vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { usePolling } from "@/hooks/usePolling";
import { cellTime, formatInstant, zoneTitle } from "@/utils/time-zone";
import FacetsPanel from "./facets-panel.vue";
import {
  CONTEXT_MINUTES,
  LEVEL_OPTIONS,
  LIVE_LAG_MS,
  RANGE_OPTIONS,
  TRACE_MINUTES,
  advanceLiveCursor,
  aroundWindow,
  appendAfter,
  appendClause,
  applyFacetToForm,
  barTotal,
  barsPeak,
  blankForm,
  defaultForm,
  extendWindow,
  facetClause,
  facetGroups,
  fieldEntries,
  hitBars,
  isPagedLogsQL,
  levelLabel,
  levelTone,
  liveRange,
  prependLive,
  rangeWindow,
  rowSummary,
  searchCondition,
  searchRequests,
  spanOf,
  statsTable,
  streamLabel,
  stripTimeRange,
  type FacetField,
  type FacetGroup,
  type LiveCursor,
  type LogBar,
  type LogForm,
  type LogMode,
  type LogRange,
  type LogWindow
} from "./logs-model";

const PAGE_SIZE = 100;
const LIVE_PAGE_SIZE = 1000;
const LIVE_INTERVAL_MS = 2000;

// 和运维下的其他页面一样按 UTC 显示并带时区后缀。
const displayZone = useDisplayZone("global");
const route = useRoute();
const router = useRouter();

/** 列表当前对应的条件（上一次成功的查询）：“加载更多”和实时追加都沿用它，表单里改了但还没查询的内容不参与。 */
interface Shown {
  /** 结构化条件或 LogsQL，二选一。 */
  condition: LogCondition;
  window: LogWindow;
  /** 实时模式下的扫描水位：首屏倒序查完 [window.startMs, window.endMs) 后从 window.endMs 起按正序续扫。 */
  live: LiveCursor;
  order: LogOrder;
  custom: boolean;
  /** 按游标翻页（纯过滤）；带管道的查询一次返回全部结果，不能“加载更多”和实时追加。 */
  paged: boolean;
}

const mode = ref<LogMode>("form");
const logsqlText = ref("");
const form = reactive<LogForm>(defaultForm());
const range = ref<LogRange | "custom">("1h");
const customWindow = ref<[number, number] | null>(null);
const order = ref<LogOrder>("desc");
const live = ref(false);

const shown = shallowRef<Shown | null>(null);
const rows = ref<LogRow[]>([]);
const stats = shallowRef<{ columns: string[]; rows: string[][] }>({ columns: [], rows: [] });
const hasMore = ref(false);
const bars = ref<LogBar[]>([]);
const hitsTotal = ref(0);
// 条件模式下列表对应的 LogsQL（去掉时间范围）：点一下带着它切到 LogsQL 模式。
const formLogsql = ref("");
const facets = shallowRef<FacetGroup[]>([]);
const facetsLoading = ref(false);
const facetsError = ref("");
const loading = ref(false);
const loadingMore = ref(false);
const error = ref("");
const focusCursor = ref("");
const detailVisible = ref(false);
const selected = ref<LogRow | null>(null);
const componentOptions = ref<string[]>([]);
const hostOptions = ref<string[]>([]);
// 每次查询递增：较早发出的请求晚到时不覆盖新的结果。
let generation = 0;

// 说明文字放在脚本里：写在模板里换行会在中文中间多出空格。
const editorNote =
  "时间范围用上面的选择，LogsQL 里的 _time 只能再收窄；带 fields 以外的管道时一次返回全部结果、不翻页，" +
  "柱状图与左侧字段只按过滤部分统计。回到条件表单点“重置”。";
const pipedNote = computed(() => {
  const size = stats.value.columns.length ? `${stats.value.rows.length} 组` : `${rows.value.length} 行`;
  return `带管道的查询一次返回全部结果（${size}），不翻页；柱状图与左侧字段按过滤部分统计。`;
});
const liveHint = "实时模式只用于预设时间范围、新的在前、不带管道（fields 除外）的查询";
const liveAvailable = computed(
  () => range.value !== "custom" && order.value === "desc" && (mode.value === "form" || isPagedLogsQL(logsqlText.value))
);
const peak = computed(() => barsPeak(bars.value));
const totals = computed(() =>
  bars.value.reduce((sum, bar) => ({ error: sum.error + bar.error, warn: sum.warn + bar.warn, info: sum.info + bar.info }), {
    error: 0,
    warn: 0,
    info: 0
  })
);

watch(liveAvailable, available => {
  if (!available) live.value = false;
});

/** 服务端的现在：浏览器时钟可能不准，按最近一次响应的 Date 头换算。 */
function nowMs() {
  return serverNow() ?? Date.now();
}

async function search() {
  const built = searchCondition(mode.value, form, logsqlText.value);
  if (built.error) {
    error.value = built.error;
    return;
  }
  let window: LogWindow;
  if (range.value === "custom") {
    if (!customWindow.value) {
      error.value = "请选择时间范围";
      return;
    }
    window = { startMs: customWindow.value[0], endMs: customWindow.value[1] };
  } else {
    // 实时模式下预设范围也只到 LIVE_LAG_MS 之前，和之后按游标追加的范围接得上。
    window = rangeWindow(range.value, nowMs() - (live.value ? LIVE_LAG_MS : 0));
  }
  const next: Shown = {
    condition: built.condition,
    window,
    live: { fromMs: window.endMs },
    order: order.value,
    custom: range.value === "custom",
    paged: built.paged
  };
  const current = ++generation;
  loading.value = true;
  try {
    const requests = searchRequests(next.condition, window, next.order, PAGE_SIZE);
    // 字段侧栏单独取：它失败或慢不影响列表。
    void loadFacets(current, requests.facets);
    const [page, hits] = await Promise.all([logCenterApi.query(requests.query), logCenterApi.hits(requests.hits)]);
    if (current !== generation) return;
    // 查询成功才换条件：失败时列表还是旧的，“加载更多”要继续用旧条件。
    shown.value = next;
    rows.value = page.rows ?? [];
    stats.value = statsTable(page);
    hasMore.value = next.paged && page.has_more === true;
    formLogsql.value = next.condition.filter ? stripTimeRange(page.logsql ?? "") : "";
    bars.value = hitBars(hits, window);
    hitsTotal.value = Number(hits.total ?? 0) || 0;
    error.value = "";
  } catch (err) {
    if (current === generation) error.value = errorMessage(err, "程序日志查询失败");
  } finally {
    if (current === generation) loading.value = false;
  }
}

/** 字段侧栏：只认最新一次查询的结果；失败时侧栏显示原因，列表照常。 */
async function loadFacets(current: number, req: LogFacetsReq) {
  facetsLoading.value = true;
  try {
    const rsp = await logCenterApi.facets(req);
    if (current !== generation) return;
    facets.value = facetGroups(rsp);
    facetsError.value = "";
  } catch (err) {
    if (current !== generation) return;
    facets.value = [];
    facetsError.value = errorMessage(err, "字段取值统计失败");
  } finally {
    if (current === generation) facetsLoading.value = false;
  }
}

/**
 * 列表底部接着取：游标用最后一行的。窗口终点随实时请求往后推（extendWindow），实时模式丢过底部的行之后也接得上；
 * 等结果期间实时模式又丢了底部的行时这页作废（appendAfter），再点一次按新的底部取。
 */
async function loadMore() {
  const view = shown.value;
  const last = rows.value[rows.value.length - 1];
  if (!view?.paged || !last?.cursor || loading.value || loadingMore.value) return;
  const current = generation;
  loadingMore.value = true;
  try {
    const page = await logCenterApi.query({
      ...spanOf(view.window),
      ...view.condition,
      limit: PAGE_SIZE,
      order: view.order,
      cursor: last.cursor
    });
    if (current !== generation) return;
    const merged = appendAfter(rows.value, last.cursor, page.rows);
    if (!merged) return;
    rows.value = merged;
    hasMore.value = page.has_more === true;
    error.value = "";
  } catch (err) {
    if (current === generation) error.value = errorMessage(err, "程序日志查询失败");
  } finally {
    loadingMore.value = false;
  }
}

/** 实时模式：按扫描水位正序取更新的日志，倒过来插到顶部。 */
async function pollLive() {
  const view = shown.value;
  if (!view?.paged) return;
  const span = liveRange(view.live.fromMs, nowMs());
  if (!span) return;
  const current = generation;
  try {
    const page = await logCenterApi.query({
      ...spanOf(span),
      ...view.condition,
      limit: LIVE_PAGE_SIZE,
      order: "asc",
      ...(view.live.cursor ? { cursor: view.live.cursor } : {})
    });
    if (current !== generation || !live.value) return;
    const merged = prependLive(rows.value, page.rows);
    rows.value = merged.rows;
    const nextLive = advanceLiveCursor(view.live, span, page);
    // 列表的行都在本次已取完的终点之前：窗口终点跟着推过去，“加载更早”才不会被截在旧终点上。
    shown.value = {
      ...view,
      window: extendWindow(view.window, nextLive.windowEndMs),
      live: nextLive.cursor
    };
    if (merged.trimmed) hasMore.value = true;
    error.value = "";
  } catch (err) {
    if (current === generation) error.value = errorMessage(err, "实时取日志失败");
  }
}

usePolling(
  pollLive,
  LIVE_INTERVAL_MS,
  () => live.value && liveAvailable.value && shown.value?.order === "desc" && shown.value.paged && !loading.value
);

/** 带着列表对应的条件切到 LogsQL 模式继续改：文本与列表等价，不用重新查询。 */
function switchToLogsql() {
  logsqlText.value = formLogsql.value;
  mode.value = "logsql";
}

/** 侧栏“加为条件”：条件模式填进对应的表单项，LogsQL 模式追加 字段:="值"；随即查询。 */
function addFacet(field: FacetField, value: string) {
  if (mode.value === "form") Object.assign(form, applyFacetToForm(form, field, value));
  else logsqlText.value = appendClause(logsqlText.value, facetClause(field, value, false));
  void search();
}

/** 侧栏“排除”：结构化条件没有否定，条件模式先带着列表对应的文本切到 LogsQL 模式，再追加 -字段:="值"；随即查询。 */
function excludeFacet(field: FacetField, value: string) {
  if (mode.value === "form") switchToLogsql();
  logsqlText.value = appendClause(logsqlText.value, facetClause(field, value, true));
  void search();
}

function onRangeChange() {
  if (range.value !== "custom") {
    void search();
    return;
  }
  // 换成自定义时先沿用列表当前的时间段，再由用户调整。
  const window = shown.value?.window;
  if (!customWindow.value && window) customWindow.value = [window.startMs, window.endMs];
}

function onCustomChange(value: [number, number] | null) {
  customWindow.value = value;
  if (value) void search();
}

/** 打开实时：重新查一次，让第一页也只到 LIVE_LAG_MS 之前。 */
function onLiveChange() {
  if (live.value) void search();
}

/** 点一根柱子：只看那段时间，其余条件不变。 */
function pickBar(bar: LogBar) {
  range.value = "custom";
  customWindow.value = [bar.startMs, bar.endMs];
  void search();
}

/** 换成只看某个窗口、按时间正序；用于“前后日志”和按链路号查。条件写在表单里，所以回到条件模式。 */
function focusWindow(next: Partial<LogForm>, window: LogWindow, focus = "") {
  mode.value = "form";
  Object.assign(form, blankForm(), next);
  range.value = "custom";
  customWindow.value = [window.startMs, window.endMs];
  order.value = "asc";
  live.value = false;
  focusCursor.value = focus;
  detailVisible.value = false;
  void search();
}

/** 前后日志：同一条流前后各 1 分钟，去掉其余条件，免得把前后的日志筛掉。 */
function showContext(row: LogRow) {
  const window = aroundWindow(row.logged_at, CONTEXT_MINUTES);
  if (!window) return;
  focusWindow({ components: row.component ? [row.component] : [], hosts: row.host ? [row.host] : [] }, window, row.cursor);
}

/** 按链路号查：这一刻前后各 1 小时（可再改时间范围放宽），所有组件里带这个号的日志按时间正序列出。 */
function showTrace(traceId: string, at: string | number | undefined, focus = "") {
  const window = aroundWindow(at, TRACE_MINUTES) ?? aroundWindow(nowMs(), TRACE_MINUTES)!;
  focusWindow({ traceId }, window, focus);
}

/** 回到条件模式的默认条件。 */
function reset() {
  mode.value = "form";
  logsqlText.value = "";
  Object.assign(form, defaultForm());
  range.value = "1h";
  customWindow.value = null;
  order.value = "desc";
  focusCursor.value = "";
  void search();
}

/** 报错提示里的链路号链接（?trace=&at=）：按号查，之后把这两个参数从地址里去掉，同一个号再点一次也能触发。 */
function applyRouteTrace(): boolean {
  if (route.path !== "/ops/logs") return false;
  const raw = route.query.trace;
  const trace = (Array.isArray(raw) ? raw[0] : raw)?.trim() ?? "";
  if (!trace) return false;
  const at = route.query.at;
  showTrace(trace, (Array.isArray(at) ? at[0] : at) ?? undefined);
  void router.replace({ path: route.path, query: { tab: "search" } });
  return true;
}

watch(() => route.query.trace, applyRouteTrace);

function open(row: LogRow) {
  selected.value = row;
  detailVisible.value = true;
}

function formatMs(ms: number) {
  return formatInstant(ms, displayZone.value);
}

function barTitle(bar: LogBar) {
  return `${formatMs(bar.startMs)} 起：错误 ${bar.error}，警告 ${bar.warn}，信息 ${bar.info}`;
}

function barHeight(value: number) {
  // 有日志的至少 2 像素高，免得 1 条在几百条旁边看不见。
  return value ? `max(2px, ${(value / peak.value) * 100}%)` : "0";
}

/** 组件、主机的可选项取自部署清单；取不到时仍可直接输入。 */
async function loadOptions() {
  try {
    const deployments = await listAllDeployments();
    componentOptions.value = [...new Set(deployments.map(item => item.component_id))].sort();
    hostOptions.value = [...new Set(deployments.map(item => item.host_id))].sort();
  } catch {
    componentOptions.value = [];
    hostOptions.value = [];
  }
}

onMounted(() => {
  void loadOptions();
  if (!applyRouteTrace()) void search();
});
</script>

<style scoped lang="scss">
.muted {
  color: var(--color-text-3);
}
.logs-form {
  display: grid;
  gap: 8px;
  margin-bottom: 8px;
}
.logs-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
}
.logs-range {
  width: 150px;
}
.logs-custom {
  width: 360px;
  max-width: 100%;
}
.logs-order {
  width: 110px;
}
.logs-switch {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--color-text-2);
  cursor: pointer;
}
.logs-switch.is-disabled {
  color: var(--color-text-4);
  cursor: not-allowed;
}
.logs-toolbar__spacer {
  flex: 1 1 auto;
}
.logs-conditions {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 8px;
}
@media (max-width: 1100px) {
  .logs-conditions {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
@media (max-width: 640px) {
  .logs-conditions {
    grid-template-columns: minmax(0, 1fr);
  }
}
.logs-logsql {
  display: flex;
  align-items: baseline;
  gap: 8px;
  margin: 0 0 12px;
  font-size: 12px;
}
.logs-logsql .muted {
  flex: 0 0 auto;
}
.logs-logsql__text {
  min-width: 0;
  padding: 0;
  border: 0;
  background: none;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12px;
  color: var(--color-text-2);
  text-align: left;
  word-break: break-all;
  cursor: pointer;
}
.logs-logsql__text:hover,
.logs-logsql__text:focus-visible {
  color: rgb(var(--primary-6));
  text-decoration: underline;
  outline: none;
}
.logs-editor :deep(textarea) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 13px;
}
.logs-editor .logs-note {
  margin: 6px 0 0;
}
.logs-error {
  margin-bottom: 12px;
}
.logs-body {
  display: grid;
  grid-template-columns: 240px minmax(0, 1fr);
  gap: 16px;
  align-items: start;
}
.logs-main {
  min-width: 0;
}
/* 侧栏占掉的宽度会让列表（最小 900 像素）出现横向滚动：窗口 1400 像素以下侧栏挪到列表上方，几个字段横排，限高滚动 */
@media (max-width: 1400px) {
  .logs-body {
    grid-template-columns: minmax(0, 1fr);
  }
  .logs-body .logs-side {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(200px, 1fr));
    gap: 12px 20px;
    max-height: 240px;
    overflow-y: auto;
    padding-bottom: 12px;
    border-bottom: 1px solid var(--color-border-2);
  }
}
.logs-note {
  margin: 0 0 8px;
  font-size: 12px;
  color: var(--color-text-3);
}
.logs-link {
  padding: 0;
  border: 0;
  background: none;
  color: rgb(var(--primary-6));
  font-size: 13px;
  cursor: pointer;
}
.logs-link:hover {
  text-decoration: underline;
}
.logs-hint {
  margin-left: 8px;
}
.logs-chart {
  margin-bottom: 12px;
  padding: 10px 12px 8px;
  border: 1px solid var(--color-border-2);
  border-radius: 6px;
}
.logs-chart__bars {
  display: flex;
  align-items: stretch;
  gap: 2px;
  height: 64px;
}
.logs-bar {
  display: flex;
  flex: 1 1 0;
  flex-direction: column;
  justify-content: flex-end;
  min-width: 0;
  padding: 0;
  border: 0;
  border-bottom: 1px solid var(--color-border-2);
  background: none;
  cursor: pointer;
}
.logs-bar:disabled {
  cursor: default;
}
.logs-bar:not(:disabled):hover,
.logs-bar:focus-visible {
  background: var(--color-fill-2);
  outline: none;
}
.logs-bar__info {
  background: rgb(var(--primary-3));
}
.logs-bar__warn {
  background: rgb(var(--warning-5));
}
.logs-bar__error {
  background: rgb(var(--danger-6));
}
.logs-chart__axis {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  margin-top: 6px;
  font-size: 12px;
  color: var(--color-text-3);
}
.logs-chart__legend {
  margin: 0 0 8px;
  font-size: 12px;
  color: var(--color-text-2);
}
.logs-chart__legend i {
  display: inline-block;
  width: 8px;
  height: 8px;
  margin: 0 4px 0 8px;
}
.logs-chart__legend i.is-error {
  background: rgb(var(--danger-6));
}
.logs-chart__legend i.is-warn {
  background: rgb(var(--warning-5));
}
.logs-chart__legend i.is-info {
  background: rgb(var(--primary-3));
}
.logs-table-wrap {
  overflow-x: auto;
  border: 1px solid var(--color-border-2);
  border-radius: 6px;
}
.logs-table {
  width: 100%;
  min-width: 900px;
  border-collapse: collapse;
  table-layout: fixed;
  font-size: 13px;
}
.logs-table th,
.logs-table td {
  padding: 7px 10px;
  border-bottom: 1px solid var(--color-border-1);
  text-align: left;
  vertical-align: top;
}
.logs-table th {
  color: var(--color-text-2);
  font-weight: 500;
  background: var(--color-fill-1);
}
.logs-stats {
  min-width: 0;
  table-layout: auto;
  font-variant-numeric: tabular-nums;
}
.logs-stats td {
  word-break: break-all;
}
.logs-row {
  cursor: pointer;
}
.logs-row:hover,
.logs-row:focus-visible {
  background: var(--color-fill-1);
  outline: none;
}
.logs-row.is-focus {
  background: var(--color-fill-2);
}
.logs-ellipsis {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.logs-event {
  margin-right: 6px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  color: var(--color-text-2);
}
.logs-level.is-error {
  color: rgb(var(--danger-6));
}
.logs-level.is-warn {
  color: rgb(var(--warning-6));
}
.logs-level.is-info {
  color: var(--color-text-2);
}
.logs-empty {
  color: var(--color-text-3);
  text-align: center;
}
.logs-more {
  margin-top: 12px;
  text-align: center;
}
.logs-detail {
  display: grid;
  grid-template-columns: 96px minmax(0, 1fr);
  gap: 10px 12px;
  margin: 0;
  font-size: 13px;
}
.logs-detail dt {
  color: var(--color-text-3);
}
.logs-detail dd {
  margin: 0;
  min-width: 0;
  word-break: break-all;
}
.logs-mono,
.logs-pre {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
}
.logs-pre {
  margin: 0;
  padding: 10px;
  max-height: 50vh;
  overflow: auto;
  border-radius: 6px;
  background: var(--color-fill-1);
  white-space: pre-wrap;
  word-break: break-all;
}
.logs-fields {
  width: 100%;
  border-collapse: collapse;
}
.logs-fields th,
.logs-fields td {
  padding: 4px 8px 4px 0;
  text-align: left;
  vertical-align: top;
  word-break: break-all;
}
.logs-fields th {
  width: 160px;
  color: var(--color-text-2);
  font-weight: 400;
}
</style>
