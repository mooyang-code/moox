<template>
  <a-table
    row-key="factor_id"
    size="small"
    class="definition-table"
    :bordered="{ cell: true }"
    :loading="loading"
    :data="rows"
    :pagination="pagination"
    :scroll="{ x: 1098, y: 'calc(100vh - 320px)' }"
    :row-selection="{ type: 'checkbox', showCheckedAll: true }"
    :selected-keys="selectedKeys"
    @select="$emit('select', $event.map(String))"
    @select-all="selectAll"
    @row-click="onRowClick"
    @page-change="$emit('pageChange', $event)"
    @page-size-change="$emit('pageSizeChange', $event)"
  >
    <template #columns>
      <a-table-column title="因子" data-index="factor_id" :width="180" :sortable="{ sortDirections: ['ascend', 'descend'] }">
        <template #cell="{ record }">
          <div class="factor-name">
            <strong>{{ record.factor.name || record.factor_id }}</strong>
            <span v-if="record.factor.name && record.factor.name !== record.factor_id">{{ record.factor_id }}</span>
          </div>
        </template>
      </a-table-column>
      <a-table-column title="类型" :width="84">
        <template #cell="{ record }">{{ factorTypeLabel(record.factor.factor_type) }}</template>
      </a-table-column>
      <a-table-column title="分类" :width="100">
        <template #cell="{ record }">{{ record.category }}</template>
      </a-table-column>
      <a-table-column title="可调参数" :width="110" :ellipsis="true" :tooltip="true">
        <template #cell="{ record }">{{ record.paramNames }}</template>
      </a-table-column>
      <a-table-column title="输出列" :width="120" :ellipsis="true" :tooltip="true">
        <template #cell="{ record }">{{ record.factor.outputs.join(", ") || "-" }}</template>
      </a-table-column>
      <a-table-column title="最大回看周期" :width="104" align="right">
        <template #cell="{ record }">{{ record.factor.lookback_periods }}</template>
      </a-table-column>
      <a-table-column title="使用情况" :width="160">
        <template #cell="{ record }">
          <span v-if="!record.chips.length" class="usage-empty">未被使用</span>
          <div v-else class="usage-chips">
            <template v-for="chip in record.chips" :key="chip.key">
              <!-- 其他空间的引用只标出空间名，不跳转：当前空间里没有这个任务 -->
              <span
                v-if="chip.otherSpace"
                class="usage-chip usage-chip--other"
                :title="`${chip.label}${chip.memberKey ? ` · ${chip.memberKey}` : ''}（${chip.statusLabel}，切到该空间后可查看）`"
              >
                <span class="usage-dot" :class="`usage-dot--${chip.status}`"></span>
                {{ chip.label }}
              </span>
              <button
                v-else
                type="button"
                class="usage-chip"
                :title="`${chip.label}${chip.memberKey ? ` · ${chip.memberKey}` : ''}（${chip.statusLabel}）`"
                @click.stop="$emit('openTask', chip.taskId)"
              >
                <span class="usage-dot" :class="`usage-dot--${chip.status}`"></span>
                {{ chip.label }}
              </button>
            </template>
          </div>
        </template>
      </a-table-column>
      <a-table-column
        :title="zoneTitle('更新时间', displayZone)"
        data-index="updated_at"
        :width="160"
        :sortable="updatedSortable"
      >
        <template #cell="{ record }">{{ cellTime(record.updated_at, displayZone) }}</template>
      </a-table-column>
      <a-table-column title="操作" :width="80" align="center" fixed="right">
        <template #cell="{ record }">
          <div class="row-actions">
            <a-tooltip :content="record.edit.disabled ? record.edit.reason : '编辑定义'">
              <span
                ><a-button
                  size="mini"
                  type="text"
                  :disabled="record.edit.disabled"
                  aria-label="编辑定义"
                  @click.stop="$emit('edit', record.factor_id)"
                  ><icon-edit /></a-button
              ></span>
            </a-tooltip>
            <a-tooltip :content="record.remove.disabled ? record.remove.reason : '删除定义'">
              <span @click.stop>
                <a-popconfirm content="删除后不可恢复，确认继续？" @ok="$emit('remove', record.factor_id)">
                  <a-button size="mini" type="text" status="danger" :disabled="record.remove.disabled" aria-label="删除定义"
                    ><icon-delete
                  /></a-button>
                </a-popconfirm>
              </span>
            </a-tooltip>
          </div>
        </template>
      </a-table-column>
    </template>
    <template #empty>
      <a-empty :description="emptyText" />
    </template>
  </a-table>
</template>

<script setup lang="ts">
import { cellTime, toInstantMs, zoneTitle } from "@/utils/time-zone";
import { factorTypeLabel } from "@/views/factor/shared/status";
import type { DefinitionRow } from "./definitions-model";
import { useDisplayZone } from "@/hooks/useDisplayZone";

// 页面时间按当前空间登记的时区显示
const displayZone = useDisplayZone();
const props = defineProps<{
  rows: DefinitionRow[];
  loading: boolean;
  pagination: Record<string, unknown>;
  selectedKeys: string[];
  emptyText: string;
}>();

const emit = defineEmits<{
  select: [keys: string[]];
  detail: [factorId: string];
  edit: [factorId: string];
  remove: [factorId: string];
  openTask: [taskId: string];
  pageChange: [page: number];
  pageSizeChange: [pageSize: number];
}>();

// 更新时间是毫秒数字字符串，按数值排序。
const updatedSortable = {
  sortDirections: ["ascend", "descend"] as ("ascend" | "descend")[],
  sorter: (a: DefinitionRow, b: DefinitionRow, extra: { direction: string }) => {
    const diff = (toInstantMs(a.updated_at) ?? 0) - (toInstantMs(b.updated_at) ?? 0);
    return extra.direction === "descend" ? -diff : diff;
  }
};

function selectAll(checked: boolean) {
  emit("select", checked ? props.rows.map(item => item.factor_id) : []);
}

/** 与字段页一致：点行打开详情，点按钮、链接、勾选框不触发。 */
function onRowClick(record: DefinitionRow, event?: MouseEvent) {
  const target = event?.target as HTMLElement | null;
  if (target?.closest("button, a, input, .arco-checkbox, .arco-table-checkbox")) return;
  emit("detail", record.factor_id);
}
</script>

<style scoped>
.factor-name {
  display: flex;
  min-width: 0;
  align-items: baseline;
  gap: var(--moox-space-1);
  line-height: 1.35;
  white-space: nowrap;
}
.factor-name strong,
.factor-name span {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.factor-name strong {
  min-width: 0;
  color: var(--color-text-1);
}
.factor-name span {
  min-width: 0;
  color: var(--color-text-3);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
.usage-empty {
  color: var(--color-text-3);
}
.usage-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}
.usage-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 1px 8px;
  color: var(--color-text-2);
  font-size: 12px;
  background: var(--color-fill-2);
  border: 1px solid var(--color-border-2);
  border-radius: 10px;
  cursor: pointer;
}
.usage-chip:hover {
  border-color: rgb(var(--primary-6));
}
.usage-chip--other,
.usage-chip--other:hover {
  border-style: dashed;
  border-color: var(--color-border-2);
  cursor: default;
}
.usage-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--color-neutral-5);
}
.usage-dot--enabled {
  background: rgb(var(--success-6));
}
.row-actions {
  display: inline-flex;
  gap: 2px;
}
:deep(.arco-table-tr) {
  cursor: pointer;
}
</style>
