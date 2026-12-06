<template>
  <div class="moox-page">
    <div class="moox-inner">
      <PageTitleTabs :model-value="activeTab" :items="tabs" aria-label="日志中心" @change="onTabChange" />
      <section class="logs-center-content">
        <keep-alive>
          <component :is="activeTab === 'events' ? EventsTab : SearchTab" />
        </keep-alive>
      </section>
    </div>
  </div>
</template>

<script setup lang="ts">
import PageTitleTabs from "@/components/page-title-tabs/index.vue";
import { useQueryTab } from "@/hooks/useQueryTab";
import EventsTab from "./events-tab.vue";
import SearchTab from "./search-tab.vue";

defineOptions({ name: "OpsLogs" });

// 先看平台上发生了什么（关键事件），再按条件检索各组件上报到日志中心的程序日志。
const tabs = [
  { key: "events", label: "关键事件" },
  { key: "search", label: "程序日志" }
] as const;

// 只认 search，其余一律落到默认的关键事件
const { activeTab, setTab: onTabChange } = useQueryTab<"events" | "search">({
  tabs: ["events", "search"],
  target: { path: "/ops/logs" }
});
</script>

<style scoped>
.logs-center-content {
  min-width: 0;
  margin-top: var(--moox-space-3);
}
</style>
