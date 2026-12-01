<template>
  <div class="result-toolbar">
    <a-radio-group :model-value="scope" type="button" @change="changeScope"
      ><a-radio value="session">本次启用</a-radio><a-radio value="all">全部历史</a-radio></a-radio-group
    >
    <span class="muted">投递状态不代表成交状态</span>
  </div>
  <a-alert v-if="error" type="error" show-icon class="result-alert"
    >{{ error }}<template v-if="results.length">（下方是上一次读取的结果）</template
    ><template #action><a-button size="small" @click="emit('retry')">重试</a-button></template></a-alert
  >
  <ResultOverview :results="results" />
  <a-table
    row-key="result_id"
    size="small"
    :data="results"
    :loading="loading"
    :pagination="pagination"
    :scroll="{ x: 1440 }"
    @page-change="changePage"
  >
    <template #columns>
      <a-table-column title="K 线结束" :width="180"
        ><template #cell="{ record }">{{ formatInstant(record.bar_end_time, displayZone) }}</template></a-table-column
      >
      <a-table-column title="状态" :width="80"
        ><template #cell="{ record }"
          ><a-tag size="small" :color="record.status === 'ok' ? 'green' : 'orange'">{{
            record.status === "ok" ? "成功" : "跳过"
          }}</a-tag></template
        ></a-table-column
      >
      <a-table-column title="目标数" :width="80" align="center"
        ><template #cell="{ record }">{{ record.status === "ok" ? record.targets.length : "-" }}</template></a-table-column
      >
      <a-table-column title="目标成员变化" :width="260" :ellipsis="true" :tooltip="true"
        ><template #cell="{ record }">{{ changeText(record) }}</template></a-table-column
      >
      <a-table-column title="换手" :width="92"
        ><template #cell="{ record }">{{
          record.status === "ok" ? percent(parseSummary(record.summary_json).turnover) : "-"
        }}</template></a-table-column
      >
      <a-table-column title="gross" :width="92"
        ><template #cell="{ record }">{{
          record.status === "ok" ? percent(parseSummary(record.summary_json).gross) : "-"
        }}</template></a-table-column
      >
      <a-table-column title="现金 / 分市场净敞口" :width="180"
        ><template #cell="{ record }">{{
          record.status === "ok" ? cashOrNetText(parseSummary(record.summary_json)) : "-"
        }}</template></a-table-column
      >
      <a-table-column title="产出延迟" :width="92"
        ><template #cell="{ record }">{{
          record.status === "ok" ? formatDelay(insights[record.result_id]?.delayMs) : "-"
        }}</template></a-table-column
      >
      <a-table-column title="投递状态" :width="100"
        ><template #cell="{ record }"
          ><a-tag size="small" :color="publishColor(record.publish_status)">{{
            publishLabel(record.publish_status)
          }}</a-tag></template
        ></a-table-column
      >
      <a-table-column title="跳过原因" :width="180" :ellipsis="true" :tooltip="true"
        ><template #cell="{ record }">{{
          record.status === "skipped" ? skipReasonLabel(record.skip_reason) : "-"
        }}</template></a-table-column
      >
      <a-table-column title="操作" :width="90" fixed="right"
        ><template #cell="{ record }"
          ><a-button type="text" size="small" @click="explain(record)">解释</a-button></template
        ></a-table-column
      >
    </template>
  </a-table>
  <a-empty v-if="!results.length && !loading && !error" description="暂无策略结果" />
  <a-drawer v-model:visible="explainVisible" :width="'min(980px, 100vw)'" :footer="false" unmount-on-close :title="explainTitle">
    <a-spin :loading="explainLoading" class="explain-body">
      <a-alert v-if="explainError" type="error" show-icon
        >{{ explainError }}<template #action><a-button size="small" @click="retryExplain">重试</a-button></template></a-alert
      >
      <template v-else-if="detail">
        <PageTitleTabs v-model="explainTab" :items="EXPLAIN_TABS" size="small" aria-label="结果解释" class="explain-tabs" />
        <ResultItems v-if="explainTab === 'items'" :result="detail.result" :items="detail.items" />
        <TargetList v-else-if="explainTab === 'targets'" :targets="detail.result.targets" />
        <ResolvedTable v-else-if="explainTab === 'binding'" :resolved-json="detail.resolved_json" empty-text="会话快照缺失" />
        <pre v-else class="code-block">{{ detail.dsl_yaml || "DSL 版本缺失" }}</pre>
      </template>
    </a-spin>
  </a-drawer>
</template>

<script setup lang="ts">
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import { computed, defineComponent, h, ref } from "vue";
import type { InstrumentWeight, StrategyResult, StrategyResultDetail } from "@/api/strategy-types";
import { getStrategyResult } from "@/api/strategy";
import ResolvedTable from "@/views/strategy/components/strategy-resolved-table.vue";
import ResultItems from "@/views/strategy/components/strategy-result-items.vue";
import ResultOverview from "@/views/strategy/components/strategy-result-overview.vue";
import { marketLabel } from "@/views/strategy/market-mode";
import { buildResultInsights, cashOrNetText, formatDelay, parseSummary, percent, skipReasonLabel } from "@/views/strategy/model";
import { formatInstant } from "@/utils/time-zone";
import { useDisplayZone } from "@/hooks/useDisplayZone";

// 页面时间按当前空间登记的时区显示
const displayZone = useDisplayZone();

const props = defineProps<{
  results: StrategyResult[];
  total: number;
  page: number;
  pageSize: number;
  scope: "session" | "all";
  /** 结果表正在加载（翻页、切换范围）；翻页期间旧数据不应被当作新页展示。 */
  loading?: boolean;
  /** 结果读取失败的说明；表格保留上一次成功读取的数据。 */
  error?: string;
}>();
const emit = defineEmits<{ page: [number, "session" | "all"]; retry: [] }>();
// 解释明细按结果 ID 缓存：同一结果只请求一次
const detailCache = new Map<string, StrategyResultDetail>();
const explainVisible = ref(false);
const explainLoading = ref(false);
const explainError = ref("");
const detail = ref<StrategyResultDetail | null>(null);
const EXPLAIN_TABS = [
  { key: "items", label: "逐标的解释" },
  { key: "targets", label: "目标权重" },
  { key: "binding", label: "当时的绑定" },
  { key: "dsl", label: "当时的 DSL" }
] as const;
// 每次打开解释都从“逐标的解释”开始
const explainTab = ref<string>("items");
const explainTitle = ref("结果解释");
let explainRequest = 0;
let explainTarget: StrategyResult | null = null;
const pagination = computed(() => ({ current: props.page, pageSize: props.pageSize, total: props.total }));
const scope = computed(() => props.scope);
const insights = computed(() => buildResultInsights(props.results));

function changeText(record: StrategyResult): string {
  if (record.status !== "ok") return "-";
  const insight = insights.value[record.result_id];
  if (!insight?.comparable) return "会话首期或本页最早一期，无上期可比";
  if (!insight.added.length && !insight.removed.length) return "无变化";
  const parts: string[] = [];
  if (insight.added.length) parts.push(`+${insight.added.join(" +")}`);
  if (insight.removed.length) parts.push(`-${insight.removed.join(" -")}`);
  return parts.join("  ");
}

const TargetList = defineComponent({
  props: { targets: { type: Array as () => InstrumentWeight[], required: true } },
  setup(listProps) {
    return () =>
      listProps.targets.length
        ? h(
            "div",
            { class: "target-list" },
            listProps.targets.map(target =>
              h("div", { class: "target-row" }, [
                h("span", target.market ? `${target.instrument_id}（${marketLabel(target.market)}）` : target.instrument_id),
                h("strong", percent(target.target_weight))
              ])
            )
          )
        : h("div", { class: "muted" }, "无目标（转为现金或本期跳过）");
  }
});

function changePage(page: number) {
  emit("page", page, props.scope);
}
function changeScope(value: string | number | boolean) {
  emit("page", 1, value === "all" ? "all" : "session");
}
function retryExplain() {
  if (explainTarget) void explain(explainTarget);
}
async function explain(record: StrategyResult) {
  explainTab.value = "items";
  explainTarget = record;
  const requestId = ++explainRequest;
  explainTitle.value = `结果解释 · ${formatInstant(record.bar_end_time, displayZone.value)}`;
  explainVisible.value = true;
  explainLoading.value = true;
  explainError.value = "";
  detail.value = null;
  try {
    const loaded = detailCache.get(record.result_id) ?? (await getStrategyResult(record.result_id));
    detailCache.set(record.result_id, loaded);
    if (requestId === explainRequest) detail.value = loaded;
  } catch (err) {
    if (requestId === explainRequest) explainError.value = err instanceof Error ? err.message : "解释明细加载失败";
  } finally {
    if (requestId === explainRequest) explainLoading.value = false;
  }
}
function publishLabel(value?: string) {
  return (
    ({ none: "无需投递", pending: "待投递", sent: "已发送", cancelled: "已取消投递" } as Record<string, string>)[value || ""] ||
    "未知"
  );
}
function publishColor(value?: string) {
  return ({ pending: "orange", sent: "green", cancelled: "gray" } as Record<string, string>)[value || ""] || "blue";
}
</script>

<style scoped>
.result-alert {
  margin-bottom: 12px;
}
.result-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 12px;
}
.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
.explain-body {
  display: block;
  width: 100%;
  min-height: 200px;
}
.code-block {
  max-height: 560px;
  overflow: auto;
  margin: 0;
  padding: 12px;
  background: var(--color-fill-2);
  white-space: pre-wrap;
  font:
    12px/1.6 ui-monospace,
    SFMono-Regular,
    Menlo,
    monospace;
}
:deep(.target-list) {
  display: grid;
  gap: 6px;
}
:deep(.target-row) {
  display: flex;
  justify-content: space-between;
  max-width: 360px;
  padding: 6px 10px;
  background: var(--color-fill-2);
}
@media (max-width: 640px) {
  .result-toolbar {
    align-items: flex-start;
    flex-direction: column;
  }
}

.explain-tabs {
  margin-bottom: var(--moox-space-3);
}
</style>
