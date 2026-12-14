<template>
  <aside class="facets" aria-label="字段取值">
    <p v-if="error" class="facets__error">{{ error }}</p>
    <p v-else-if="loading && !groups.length" class="facets__empty">统计中…</p>
    <section v-for="group in groups" :key="group.field" class="facets__group" :aria-label="group.label">
      <h3>{{ group.label }}</h3>
      <p v-if="!group.values.length" class="facets__empty">没有取值</p>
      <ul v-else>
        <li v-for="item in group.values" :key="item.value" class="facets__item">
          <span class="facets__value" :title="item.value">{{ valueText(group.field, item.value) }}</span>
          <span class="facets__hits">{{ item.hits }}</span>
          <span class="facets__actions">
            <button
              type="button"
              class="facets__action"
              :aria-label="`${group.label} ${item.value} 加为条件`"
              @click="$emit('add', group.field, item.value)"
            >
              加为条件
            </button>
            <button
              type="button"
              class="facets__action"
              :aria-label="`排除${group.label} ${item.value}`"
              @click="$emit('exclude', group.field, item.value)"
            >
              排除
            </button>
          </span>
        </li>
      </ul>
    </section>
  </aside>
</template>

<script setup lang="ts">
import { levelLabel, type FacetField, type FacetGroup } from "./logs-model";

// 程序日志左侧的字段侧栏：当前条件下组件、主机、级别、调用位置、事件名各自最常见的 10 个取值与条数（LogCenter.Facets）。
defineProps<{ groups: FacetGroup[]; loading: boolean; error: string }>();
defineEmits<{ add: [field: FacetField, value: string]; exclude: [field: FacetField, value: string] }>();

/** 级别显示中文，其余原样。 */
function valueText(field: FacetField, value: string) {
  return field === "level" ? levelLabel(value) : value;
}
</script>

<style scoped lang="scss">
.facets {
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-width: 0;
  font-size: 12px;
}
.facets__group h3 {
  margin: 0 0 4px;
  color: var(--color-text-2);
  font-size: 12px;
  font-weight: 500;
}
.facets__group ul {
  margin: 0;
  padding: 0;
  list-style: none;
}
.facets__item {
  position: relative;
  display: flex;
  align-items: baseline;
  gap: 8px;
  padding: 3px 4px;
  border-radius: 4px;
}
.facets__item:hover,
.facets__item:focus-within {
  background: var(--color-fill-1);
}
.facets__value {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  color: var(--color-text-1);
  text-overflow: ellipsis;
  white-space: nowrap;
}
.facets__hits {
  flex: 0 0 auto;
  color: var(--color-text-3);
  font-variant-numeric: tabular-nums;
}
/* 两个操作平时隐藏，悬停或键盘聚焦到这一行时盖在条数上 */
.facets__actions {
  position: absolute;
  top: 0;
  right: 0;
  bottom: 0;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 4px 0 8px;
  background: var(--color-fill-1);
  opacity: 0;
  pointer-events: none;
}
.facets__item:hover .facets__actions,
.facets__item:focus-within .facets__actions {
  opacity: 1;
  pointer-events: auto;
}
.facets__action {
  padding: 0;
  border: 0;
  background: none;
  color: rgb(var(--primary-6));
  font-size: 12px;
  cursor: pointer;
}
.facets__action:hover,
.facets__action:focus-visible {
  text-decoration: underline;
  outline: none;
}
.facets__empty {
  margin: 0;
  color: var(--color-text-3);
}
.facets__error {
  margin: 0;
  color: rgb(var(--danger-6));
}
</style>
