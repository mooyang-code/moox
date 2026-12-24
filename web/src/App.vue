<template>
  <div>
    <router-view />
  </div>
</template>

<script setup lang="ts">
import { watch } from "vue";
import { useThemeMethods } from "@/hooks/useThemeMethods";
import { useSpaceStore } from "@/store/modules/space";
import { applyMarketColors } from "@/utils/market-colors";

// 按保存的偏好应用明暗主题
useThemeMethods().setDarkMode();

// 涨跌颜色跟着当前空间的市场走；在页面按新空间重建之前换好
const spaceStore = useSpaceStore();
watch(() => spaceStore.selectedSpace?.market, applyMarketColors, { immediate: true, flush: "sync" });
</script>
