<template>
  <svg
    v-if="points.length >= 2"
    :viewBox="`0 0 ${width} ${height}`"
    :width="width"
    :height="height"
    role="img"
    :aria-label="`最近 ${points.length} 个交易日净值走势`"
    class="spark"
  >
    <path :d="path" fill="none" :stroke="color" stroke-width="1.5" />
    <circle :cx="lastX" :cy="lastY" r="2.2" :fill="color" />
  </svg>
  <span v-else class="tx-muted spark-empty">—</span>
</template>

<script setup lang="ts">
// 列表里的净值走势小图：只有一条线和终点，不画坐标轴；结束值不低于起点用涨的颜色，否则用跌的颜色（跟市场走）。
import { computed } from "vue";

const props = withDefaults(defineProps<{ values?: readonly (string | number)[]; width?: number; height?: number }>(), {
  values: () => [],
  width: 96,
  height: 28
});

const points = computed(() => props.values.map(Number).filter(Number.isFinite));
const bounds = computed(() => {
  const lo = Math.min(...points.value);
  const hi = Math.max(...points.value);
  return { lo, span: hi - lo || 1 };
});
const x = (i: number) => 1 + (i / Math.max(points.value.length - 1, 1)) * (props.width - 4);
const y = (v: number) => props.height - 3 - ((v - bounds.value.lo) / bounds.value.span) * (props.height - 6);
const path = computed(() => points.value.map((v, i) => `${i ? "L" : "M"}${x(i).toFixed(1)} ${y(v).toFixed(1)}`).join(""));
const lastX = computed(() => x(points.value.length - 1));
const lastY = computed(() => y(points.value[points.value.length - 1]));
const color = computed(() =>
  points.value[points.value.length - 1] >= points.value[0] ? "rgb(var(--moox-up))" : "rgb(var(--moox-down))"
);
</script>

<style scoped>
.spark {
  display: block;
  flex: none;
}

.spark-empty {
  display: inline-block;
  width: 96px;
}
</style>
