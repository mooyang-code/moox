<template>
  <a-modal
    :visible="visible"
    title="检查缺口"
    :width="result ? 860 : 520"
    ok-text="检查"
    :ok-loading="busy"
    :footer="!result"
    unmount-on-close
    @before-ok="onSubmit"
    @cancel="close"
  >
    <template v-if="!result">
      <a-form :model="form" layout="vertical">
        <a-form-item label="数据集">
          <a-select v-model="form.datasetId" placeholder="全部数据集" allow-clear allow-search>
            <a-option v-for="item in datasetOptions" :key="item.value" :value="item.value">{{ item.label }}</a-option>
          </a-select>
        </a-form-item>
        <a-form-item label="标的（留空表示全部）">
          <a-input v-model="form.subjectId" placeholder="BTCUSDT" allow-clear />
        </a-form-item>
        <a-form-item label="时间范围（起始含、结束不含）" :validate-status="rangeError ? 'error' : undefined" :help="rangeError">
          <!-- 按当前空间的时区选墙钟，提交时换成 UTC -->
          <ZonedRangePicker v-model="form.range" :zone="displayZone" style="width: 100%" @update:model-value="rangeError = ''" />
        </a-form-item>
        <a-space class="quick-ranges" wrap>
          <a-button v-for="item in quickRanges" :key="item.hours" size="mini" @click="applyQuick(item.hours)">{{
            item.label
          }}</a-button>
        </a-space>
        <a-form-item>
          <a-checkbox v-model="form.deep">深度检查（校验字段齐全）</a-checkbox>
        </a-form-item>
      </a-form>
    </template>

    <template v-else>
      <div class="gap-summary">
        <span
          >应有 {{ result.expected || 0 }} 根，缺失
          <b :class="{ danger: (result.missing || 0) > 0 }">{{ result.missing || 0 }}</b> 根</span
        >
        <span v-if="result.absent" class="muted">（另有 {{ result.absent }} 根已确认行情源没有，不计入）</span>
        <span v-if="result.truncated" class="muted">（结果过多，已截断）</span>
      </div>
      <a-table
        v-if="gapRows.length"
        row-key="key"
        size="small"
        :data="gapRows"
        :pagination="{ pageSize: 10, size: 'small' }"
        :bordered="{ cell: true }"
      >
        <template #columns>
          <a-table-column title="数据集" data-index="dataset_label" />
          <a-table-column title="频率" :width="110">
            <template #cell="{ record }">{{ formatBar(record.frequency || "") }}</template>
          </a-table-column>
          <a-table-column title="标的" data-index="subject_id" :width="130" />
          <a-table-column title="范围" :width="320">
            <template #cell="{ record }"
              ><TimeText :value="record.from" :zone="displayZone" precision="minute" /> ~
              <TimeText :value="record.to" :zone="displayZone" precision="minute"
            /></template>
          </a-table-column>
          <a-table-column title="缺失根数" data-index="missing" :width="90" align="right" />
        </template>
      </a-table>
      <div v-if="(result.missing || 0) > 0" class="muted skill-hint">
        补采请通过 moox skill 操作（会自动避开正在运行的策略的收线时刻）。
      </div>
      <div class="dialog-footer">
        <a-button @click="close">关闭</a-button>
      </div>
    </template>
  </a-modal>
</template>

<script setup lang="ts">
import TimeText from "@/components/time-text/index.vue";
import { computed, ref, watch } from "vue";
import { Message } from "@arco-design/web-vue";
import { checkKline, type CheckKlineResponse } from "@/api/collector/runtime-status";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatBar } from "@/utils/frequency";
import ZonedRangePicker from "@/components/zoned-date-picker/zoned-range-picker.vue";
import { quickRange } from "./backfill-model";

const props = defineProps<{
  visible: boolean;
  spaceId: string;
  datasetOptions: { value: string; label: string }[];
  datasetId?: string;
}>();

const emit = defineEmits<{
  (event: "update:visible", value: boolean): void;
}>();

const quickRanges = [
  { hours: 1, label: "最近 1 小时" },
  { hours: 24, label: "最近 1 天" },
  { hours: 24 * 7, label: "最近 7 天" }
];

// 按 K 线的时刻：显示和选择都按当前空间登记的时区，提交时换成 UTC
const displayZone = useDisplayZone();
const form = ref({ datasetId: "", subjectId: "", range: null as [number, number] | null, deep: false });
const rangeError = ref("");
const busy = ref(false);
const result = ref<CheckKlineResponse | null>(null);

const gapRows = computed(() =>
  (result.value?.gaps || []).map((item, index) => ({
    ...item,
    dataset_label: props.datasetOptions.find(option => option.value === item.dataset_id)?.label || item.dataset_id,
    key: `${item.dataset_id}|${item.subject_id}|${item.from}|${index}`
  }))
);

watch(
  () => props.visible,
  visible => {
    if (!visible) return;
    form.value = { datasetId: props.datasetId || "", subjectId: "", range: null, deep: false };
    rangeError.value = "";
    result.value = null;
  }
);

function applyQuick(hours: number) {
  form.value.range = quickRange(hours);
  rangeError.value = "";
}

function close() {
  emit("update:visible", false);
}

function rangeRequest() {
  const range = form.value.range;
  if (!range) {
    rangeError.value = "请选择起止时间";
    return null;
  }
  if (range[0] >= range[1]) {
    rangeError.value = "起始时间要早于结束时间";
    return null;
  }
  const [from, to] = range.map(ms => new Date(ms).toISOString());
  return { dataset_id: form.value.datasetId || undefined, subject_id: form.value.subjectId.trim() || undefined, from, to };
}

async function onSubmit(): Promise<boolean> {
  const request = rangeRequest();
  if (!request) return false;
  busy.value = true;
  try {
    result.value = await checkKline({ space_id: props.spaceId, ...request, deep: form.value.deep });
    // 留在弹窗里展示结果。
    return false;
  } catch (error) {
    console.error("检查缺口失败:", error);
    Message.error(error instanceof Error ? error.message : "检查缺口失败");
    return false;
  } finally {
    busy.value = false;
  }
}
</script>

<style scoped>
.quick-ranges {
  margin: calc(var(--moox-space-2) * -1) 0 var(--moox-space-3);
}
.gap-summary {
  display: flex;
  flex-wrap: wrap;
  gap: var(--moox-space-1);
  align-items: baseline;
  margin-bottom: var(--moox-space-3);
}
.gap-summary .danger {
  color: rgb(var(--danger-6));
}
.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
.skill-hint {
  margin-top: var(--moox-space-3);
}
.dialog-footer {
  display: flex;
  justify-content: flex-end;
  gap: var(--moox-space-2);
  margin-top: var(--moox-space-3);
}
</style>
