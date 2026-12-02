<template>
  <div class="tag-compare">
    <!-- 标签管理区块 -->
    <SectionBlock title="组合标签" flush>
      <template #sub>同一标签内的组合必须处于相同环境并使用相同结算币，支持把多个策略组合聚合成同一条净值曲线</template>
      <template #extra>
        <a-button type="primary" status="success" size="small" @click="openCreateTag">新建标签</a-button>
      </template>
      <a-table
        :bordered="{ cell: true }"
        size="small"
        row-key="tag_id"
        :data="envTags"
        :loading="loading"
        :pagination="false"
        :scroll="{ x: 860 }"
      >
        <template #columns>
          <a-table-column title="标签" :width="180">
            <template #cell="{ record }">
              <span class="tag-cell">
                <i class="tag-dot" :style="{ background: record.color || '#165dff' }" />
                <strong>{{ record.name }}</strong>
              </span>
            </template>
          </a-table-column>
          <a-table-column title="结算币" :width="90">
            <template #cell="{ record }">{{ record.settlement_asset || "—" }}</template>
          </a-table-column>
          <a-table-column title="成员组合" :width="280">
            <template #cell="{ record }">
              <span v-if="record.logical_account_ids?.length">
                {{ memberNamesText(record.logical_account_ids) }}
                <span class="tx-muted">（{{ record.logical_account_ids.length }} 个）</span>
              </span>
              <span v-else class="tx-muted">暂未绑定成员</span>
            </template>
          </a-table-column>
          <a-table-column title="说明">
            <template #cell="{ record }">
              <span class="tx-muted">{{ record.description || "—" }}</span>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="180">
            <template #cell="{ record }">
              <a-space :size="0">
                <a-button size="mini" type="text" @click="openEditTag(record)">编辑</a-button>
                <a-button size="mini" type="text" @click="digestTag = record">日报</a-button>
                <a-button
                  size="mini"
                  type="text"
                  status="danger"
                  :loading="deletingTagIds.has(record.tag_id)"
                  @click="confirmDeleteTag(record)"
                >
                  删除
                </a-button>
              </a-space>
            </template>
          </a-table-column>
        </template>
        <template #empty>当前环境还没有组合标签，点右上角「新建标签」创建</template>
      </a-table>
    </SectionBlock>

    <!-- 多标签 / 多组合对比区块 -->
    <SectionBlock title="绩效对比">
      <template #sub>
        最多选 8
        个标签或组合，在同一坐标系下对比单位净值、累计收益率或水下回撤；累计收益率以各自在所选范围内的第一个点为起点，指标按成立以来计算
      </template>
      <div class="compare-toolbar">
        <a-select
          v-model="selectedKeys"
          multiple
          allow-clear
          :limit="8"
          :max-tag-count="4"
          placeholder="选择要对比的标签或组合（最多 8 个）"
          class="target-select"
          @change="loadComparison"
        >
          <a-option v-for="option in compareOptions" :key="option.key" :value="option.key" :label="option.label">
            <div class="option-row">
              <span>{{ option.label }}</span>
              <span class="tx-muted">{{ option.sub }}</span>
            </div>
          </a-option>
        </a-select>
        <a-radio-group v-model="view" type="button" size="small">
          <a-radio value="nav">单位净值</a-radio>
          <a-radio value="return">累计收益率</a-radio>
          <a-radio value="drawdown">水下回撤</a-radio>
        </a-radio-group>
        <a-radio-group v-model="range" type="button" size="small" @change="loadComparison">
          <a-radio v-for="item in PERF_RANGE_OPTIONS" :key="item.key" :value="item.key">{{ item.label }}</a-radio>
        </a-radio-group>
        <label v-if="isCrypto" class="btc-toggle">
          <a-switch v-model="btcDenominated" size="small" @change="loadComparison" />
          <span>BTC 本位</span>
        </label>
        <a-button size="small" :loading="comparing" @click="loadComparison">刷新对比</a-button>
      </div>

      <a-alert v-if="compareError" type="warning" class="alert" :show-icon="false">{{ compareError }}</a-alert>

      <div v-show="!comparing && hasChartData" ref="chartContainer" class="compare-chart" />
      <div v-if="comparing" class="compare-chart state"><a-spin /></div>
      <a-empty v-else-if="!selectedKeys.length" class="compare-chart state" description="请选择至少一个标签或组合进行对比" />
      <a-empty v-else-if="!hasChartData" class="compare-chart state" description="所选对象在当前时间范围内暂无净值数据" />

      <div v-if="metricRows.length" class="compare-table">
        <h4>多周期收益与指标对照</h4>
        <a-table
          :bordered="{ cell: true }"
          size="small"
          row-key="key"
          :data="metricRows"
          :pagination="false"
          :scroll="{ x: 1120 }"
        >
          <template #columns>
            <a-table-column title="对象" data-index="label" :width="180" fixed="left" />
            <a-table-column title="当前净值" :width="95" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtNav(record.currentNav) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="近 1 天" :width="90" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.return1d)">{{ fmtPercent(record.return1d) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="近 7 天" :width="90" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.return7d)">{{ fmtPercent(record.return7d) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="近 30 天" :width="90" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.return30d)">{{ fmtPercent(record.return30d) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="近 90 天" :width="90" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.return90d)">{{ fmtPercent(record.return90d) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="成立以来" :width="95" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.returnAll)">{{ fmtPercent(record.returnAll) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="当前回撤" :width="105" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="drawdownClass(record.currentDrawdown)">
                  {{ fmtDrawdown(record.currentDrawdown) }}
                </span>
                <span v-if="record.drawdownExceeded" class="warn-chip">超阈值</span>
              </template>
            </a-table-column>
            <a-table-column title="最大回撤" :width="95" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="drawdownClass(record.maxDrawdown)">
                  {{ fmtDrawdown(record.maxDrawdown) }}
                </span>
              </template>
            </a-table-column>
            <a-table-column title="年化收益" :width="95" align="right">
              <template #cell="{ record }">
                <span class="tx-num" :class="pnlClass(record.annualizedReturn)">{{ fmtPercent(record.annualizedReturn) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="夏普" :width="75" align="right">
              <template #cell="{ record }">
                <a-tooltip v-if="record.insufficientReason" :content="record.insufficientReason">
                  <span class="tx-num tx-muted">{{ fmtRatio(record.sharpeRatio) }}</span>
                </a-tooltip>
                <span v-else class="tx-num">{{ fmtRatio(record.sharpeRatio) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="索提诺" :width="75" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtRatio(record.sortinoRatio) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="卡玛" :width="75" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ fmtRatio(record.calmarRatio) }}</span>
              </template>
            </a-table-column>
            <a-table-column title="交易日" :width="75" align="right">
              <template #cell="{ record }">
                <span class="tx-num">{{ record.tradingDays }}</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </div>
    </SectionBlock>

    <!-- 新建 / 编辑标签弹窗 -->
    <a-modal
      v-model:visible="modalVisible"
      :title="editingTag ? '编辑标签' : '新建标签'"
      :ok-loading="savingTag"
      :ok-button-props="{ disabled: !tagForm.name.trim() || Boolean(duplicateNameWarning) || Boolean(homogeneityWarning) }"
      @before-ok="submitTag"
    >
      <a-form :model="tagForm" layout="vertical">
        <a-form-item
          label="标签名称"
          required
          :validate-status="duplicateNameWarning ? 'error' : undefined"
          :help="duplicateNameWarning || undefined"
        >
          <a-input v-model="tagForm.name" :max-length="64" placeholder="例如：中性多因子、趋势实盘" />
        </a-form-item>
        <a-form-item label="说明">
          <a-input v-model="tagForm.description" :max-length="200" placeholder="选填" />
        </a-form-item>
        <a-form-item label="颜色">
          <div class="color-picker">
            <button
              v-for="color in TAG_COLOR_PRESETS"
              :key="color"
              type="button"
              class="color-swatch"
              :class="{ 'is-active': tagForm.color === color }"
              :style="{ background: color }"
              :aria-label="`选择颜色 ${color}`"
              @click="tagForm.color = color"
            />
          </div>
        </a-form-item>
        <a-form-item label="成员组合" extra="所选组合需属于同一环境且使用同一结算币">
          <a-select v-model="tagForm.memberIds" multiple allow-clear placeholder="可先创建空标签，或直接绑定组合">
            <a-option
              v-for="logical in envLogicals"
              :key="logical.logical_account_id"
              :value="logical.logical_account_id"
              :label="`${logical.name}（${logical.settlement_asset}）`"
            />
          </a-select>
        </a-form-item>
        <a-alert v-if="homogeneityWarning" type="error" :show-icon="false">{{ homogeneityWarning }}</a-alert>
      </a-form>
    </a-modal>

    <!-- 标签的资产日报计划 -->
    <a-modal
      :visible="Boolean(digestTag)"
      :title="`标签「${digestTag?.name ?? ''}」的资产日报`"
      width="min(640px, 100vw)"
      :footer="false"
      unmount-on-close
      @cancel="digestTag = null"
    >
      <p class="tx-muted digest-hint">每天按时区推送该标签下各组合合计的净值、收益率、回撤与集中度摘要</p>
      <DigestSchedulePanel v-if="digestTag" scope-type="TAG" :scope-id="digestTag.tag_id" scope-label="该标签" />
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, reactive, ref, watch } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import { default as VChart } from "@visactor/vchart";
import {
  createPortfolioTag,
  deletePortfolioTag,
  getPortfolioPerformance,
  setPortfolioTagMembers,
  updatePortfolioTag,
  type GetPortfolioPerformanceRsp,
  type LogicalAccount,
  type PortfolioTag
} from "@/api/trade";
import { logicalInEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { useSpaceStore } from "@/store/modules/space";
import { createSubmitScope } from "@/utils/submit-scope";
import { tagsForEnvironment } from "./account-list";
import { isCryptoSpace } from "./exposure-model";
import { fmtPercent, pnlClass } from "./shared/format";
import {
  PERF_RANGE_OPTIONS,
  buildComparisonChartSpec,
  drawdownClass,
  fmtDrawdown,
  fmtNav,
  fmtRatio,
  perfRangeBounds,
  type CompareView,
  type ComparisonSeriesInput,
  type PerfRange
} from "./shared/performance-model";
import DigestSchedulePanel from "./shared/digest-schedule-panel.vue";
import SectionBlock from "./shared/section-block.vue";
import {
  TAG_COLOR_PRESETS,
  buildCompareMetricsRow,
  buildCompareTargetOptions,
  checkTagMemberHomogeneity,
  type CompareMetricsRow
} from "./tag-compare-model";

const props = defineProps<{
  env: Environment;
  tags: PortfolioTag[];
  logicals: LogicalAccount[];
  loading: boolean;
}>();

const emit = defineEmits<{ (event: "changed"): void }>();

const spaceStore = useSpaceStore();
const displayZone = useDisplayZone();
const isCrypto = computed(() => isCryptoSpace(spaceStore.selectedSpaceId));

const envLogicals = computed(() => props.logicals.filter(item => logicalInEnvironment(item, props.env)));
const envTags = computed(() => tagsForEnvironment(props.tags, props.env, true));
const logicalNameMap = computed(() => new Map(props.logicals.map(item => [item.logical_account_id, item.name])));
const compareOptions = computed(() => buildCompareTargetOptions(props.tags, props.logicals, props.env));

function memberNamesText(ids: readonly string[] | undefined): string {
  if (!ids?.length) return "—";
  return ids.map(id => logicalNameMap.value.get(id) || id).join("、");
}

// ---- 标签管理弹窗 ----
const modalVisible = ref(false);
const editingTag = ref<PortfolioTag | null>(null);
const savingTag = ref(false);
const deletingTagIds = ref<Set<string>>(new Set());
const tagSubmitScope = createSubmitScope();
let tabSession = 0;
let activeConfirmModal: { close: () => void } | null = null;
function closeConfirmModal() {
  activeConfirmModal?.close();
  activeConfirmModal = null;
}
function setTagDeleting(tagId: string, busy: boolean) {
  const next = new Set(deletingTagIds.value);
  if (busy) next.add(tagId);
  else next.delete(tagId);
  deletingTagIds.value = next;
}
// 正在设置资产日报的标签；为空时弹窗关闭。
const digestTag = ref<PortfolioTag | null>(null);
const tagForm = reactive({
  name: "",
  description: "",
  color: TAG_COLOR_PRESETS[0] as string,
  memberIds: [] as string[]
});

const duplicateNameWarning = computed(() => {
  const trimmed = tagForm.name.trim();
  if (!trimmed) return "";
  const dup = props.tags.find(
    tag => tag.tag_id !== editingTag.value?.tag_id && tag.name.trim().toLowerCase() === trimmed.toLowerCase()
  );
  return dup ? `当前空间已存在同名标签「${dup.name}」` : "";
});
const homogeneityWarning = computed(() => checkTagMemberHomogeneity(tagForm.memberIds, props.logicals));

watch(modalVisible, visible => {
  if (!visible) {
    tagSubmitScope.invalidate();
    savingTag.value = false;
  }
});

function openCreateTag() {
  editingTag.value = null;
  tagForm.name = "";
  tagForm.description = "";
  tagForm.color = TAG_COLOR_PRESETS[0];
  tagForm.memberIds = [];
  modalVisible.value = true;
}

function openEditTag(tag: PortfolioTag) {
  editingTag.value = tag;
  tagForm.name = tag.name;
  tagForm.description = tag.description || "";
  tagForm.color = tag.color || TAG_COLOR_PRESETS[0];
  tagForm.memberIds = [...(tag.logical_account_ids || [])];
  modalVisible.value = true;
}

async function submitTag(): Promise<boolean> {
  const name = tagForm.name.trim();
  if (!name || duplicateNameWarning.value || homogeneityWarning.value) return false;
  const submission = tagSubmitScope.begin();
  savingTag.value = true;
  let metadataUpdated = false;
  try {
    if (editingTag.value) {
      const updatedRsp = await updatePortfolioTag({
        tag_id: editingTag.value.tag_id,
        name,
        description: tagForm.description.trim(),
        color: tagForm.color
      });
      if (!submission.isCurrent()) return false;
      metadataUpdated = true;
      editingTag.value = updatedRsp.tag || {
        ...editingTag.value,
        name,
        description: tagForm.description.trim(),
        color: tagForm.color
      };
      const prevIds = [...(editingTag.value.logical_account_ids || [])].sort().join(",");
      const nextIds = [...tagForm.memberIds].sort().join(",");
      if (prevIds !== nextIds) {
        const membersRsp = await setPortfolioTagMembers({
          tag_id: editingTag.value.tag_id,
          logical_account_ids: [...tagForm.memberIds]
        });
        if (!submission.isCurrent()) return false;
        if (membersRsp.tag) editingTag.value = membersRsp.tag;
      }
      Message.success("标签已更新");
    } else {
      await createPortfolioTag({
        name,
        description: tagForm.description.trim(),
        color: tagForm.color,
        logical_account_ids: [...tagForm.memberIds]
      });
      if (!submission.isCurrent()) return false;
      Message.success("已创建标签");
    }
    emit("changed");
    return true;
  } catch (error) {
    // 若元数据更新已落库但成员更新失败，仍通知父组件刷新列表，避免界面与后端状态脱节。
    if (metadataUpdated) emit("changed");
    if (submission.isCurrent()) Message.error(error instanceof Error ? error.message : "保存标签失败");
    return false;
  } finally {
    if (submission.isCurrent()) savingTag.value = false;
  }
}

function confirmDeleteTag(tag: PortfolioTag) {
  if (deletingTagIds.value.has(tag.tag_id)) return;
  closeConfirmModal();
  const session = tabSession;
  let handle: { close: () => void } | null = null;
  handle = Modal.warning({
    title: `删除标签「${tag.name}」`,
    content: "删除标签不会影响成员组合本身及其历史数据；该标签的资产日报计划会一并删除。是否继续？",
    hideCancel: false,
    onClose: () => {
      if (activeConfirmModal === handle) activeConfirmModal = null;
    },
    onOk: () => {
      if (session !== tabSession) return;
      void handleDeleteTag(tag, session);
    }
  });
  activeConfirmModal = handle;
}

async function handleDeleteTag(tag: PortfolioTag, session = tabSession) {
  if (session !== tabSession || deletingTagIds.value.has(tag.tag_id)) return;
  setTagDeleting(tag.tag_id, true);
  try {
    await deletePortfolioTag(tag.tag_id);
    if (session !== tabSession) return;
    selectedKeys.value = selectedKeys.value.filter(key => key !== `tag:${tag.tag_id}`);
    Message.success("已删除标签");
    emit("changed");
  } catch (error) {
    if (session === tabSession) Message.error(error instanceof Error ? error.message : "删除标签失败");
  } finally {
    if (session === tabSession) setTagDeleting(tag.tag_id, false);
  }
}

// ---- 多标签 / 组合对比 ----
const selectedKeys = ref<string[]>([]);
const hasInitializedSelection = ref(false);
const view = ref<CompareView>("nav");
const range = ref<PerfRange>("30d");
const btcDenominated = ref(false);
const comparing = ref(false);
const compareError = ref("");
const loadedResults = ref<{ option: (typeof compareOptions.value)[number]; perf: GetPortfolioPerformanceRsp }[]>([]);
const chartContainer = ref<HTMLElement>();
let chart: VChart | null = null;
let compareSeq = 0;
let renderSeq = 0;

const metricRows = computed<CompareMetricsRow[]>(() =>
  loadedResults.value.map(({ option, perf }) => buildCompareMetricsRow(option, perf))
);

const chartSpec = computed(() => {
  const inputs: ComparisonSeriesInput[] = loadedResults.value.map(({ option, perf }) => ({
    id: option.key,
    label: option.label,
    color: option.color,
    perf
  }));
  return buildComparisonChartSpec(inputs, view.value, displayZone.value, range.value === "all");
});

const hasChartData = computed(() => chartSpec.value !== null);

function disposeChart() {
  renderSeq += 1;
  chart?.release();
  chart = null;
}

async function renderChart() {
  disposeChart();
  if (comparing.value || !chartSpec.value) return;
  const seq = renderSeq;
  await nextTick();
  if (seq !== renderSeq || !chartContainer.value || !chartSpec.value) return;
  chart = new VChart(chartSpec.value as never, { dom: chartContainer.value });
  chart.renderSync();
}

async function loadComparison() {
  const seq = ++compareSeq;
  const optionMap = new Map(compareOptions.value.map(item => [item.key, item]));
  const targets = selectedKeys.value
    .map(key => optionMap.get(key))
    .filter((item): item is NonNullable<typeof item> => Boolean(item));
  if (!targets.length) {
    comparing.value = false;
    loadedResults.value = [];
    compareError.value = "";
    disposeChart();
    return;
  }

  comparing.value = true;
  compareError.value = "";
  disposeChart();
  try {
    const bounds = perfRangeBounds(range.value, Date.now());
    const useBTC = isCrypto.value ? btcDenominated.value : false;
    const settled = await Promise.allSettled(
      targets.map(async option => {
        const perf = await getPortfolioPerformance({
          ...(option.kind === "tag" ? { tag_id: option.id } : { logical_account_id: option.id }),
          ...bounds,
          btc_denominated: useBTC
        });
        return { option, perf };
      })
    );
    if (seq !== compareSeq) return;
    const ok: typeof loadedResults.value = [];
    const failedNames: string[] = [];
    settled.forEach((result, idx) => {
      if (result.status === "fulfilled") ok.push(result.value);
      else failedNames.push(targets[idx].label);
    });
    loadedResults.value = ok;
    if (failedNames.length) {
      compareError.value = `以下对象绩效读取失败：${failedNames.join("、")}`;
    }
    comparing.value = false;
    await renderChart();
  } finally {
    if (seq === compareSeq) comparing.value = false;
  }
}

watch(isCrypto, value => {
  if (!value && btcDenominated.value) {
    btcDenominated.value = false;
    void loadComparison();
  }
});

watch(
  () => props.env,
  () => {
    tabSession += 1;
    digestTag.value = null;
    closeConfirmModal();
    deletingTagIds.value = new Set();
    hasInitializedSelection.value = false;
  }
);

watch(
  compareOptions,
  options => {
    const valid = new Set(options.map(item => item.key));
    const kept = selectedKeys.value.filter(key => valid.has(key));
    if (kept.length !== selectedKeys.value.length) {
      selectedKeys.value = kept;
    }
    // 仅在首次有可选项时默认选中前 3 个对象；用户主动清空后不再强行重新填满。
    if (!hasInitializedSelection.value && options.length > 0) {
      selectedKeys.value = options.slice(0, 3).map(item => item.key);
      hasInitializedSelection.value = true;
    }
    void loadComparison();
  },
  { immediate: true }
);

watch([view, displayZone], () => void renderChart());

onBeforeUnmount(() => {
  compareSeq += 1;
  tabSession += 1;
  closeConfirmModal();
  tagSubmitScope.invalidate();
  disposeChart();
});
</script>

<style src="./shared/accounts.css"></style>
<style scoped>
.tag-compare {
  display: grid;
  gap: var(--moox-space-3);
}

.tag-cell {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.tag-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex: none;
}

.compare-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  margin-bottom: 12px;
}

.target-select {
  min-width: 260px;
  flex: 1 1 280px;
}

.digest-hint {
  margin: 0 0 12px;
  font-size: 12px;
}

.option-row {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  width: 100%;
}

.btc-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--color-text-2);
  cursor: pointer;
}

.alert {
  margin-bottom: 10px;
}

.compare-chart {
  min-height: 300px;
  width: 100%;
}

.state {
  display: flex;
  align-items: center;
  justify-content: center;
}

.compare-table {
  margin-top: 14px;
}

.compare-table h4 {
  margin: 0 0 8px;
  font-size: 13px;
  font-weight: 600;
}

.warn-chip {
  margin-left: 4px;
  padding: 0 4px;
  border-radius: 3px;
  background: rgb(var(--orange-6));
  color: #ffffff;
  font-size: 11px;
}

.color-picker {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.color-swatch {
  width: 22px;
  height: 22px;
  border: 2px solid transparent;
  border-radius: 50%;
  cursor: pointer;
}

.color-swatch.is-active {
  border-color: var(--color-text-1);
  box-shadow: 0 0 0 2px var(--color-bg-2) inset;
}
</style>
