<template>
  <div class="header_crumb">
    <ButtonCollapsed />
    <div class="space-selector">
      <a-select
        :model-value="selectedSpaceId"
        :options="spaceOptions"
        @change="onSpaceChange"
        placeholder="请选择空间"
        :style="{ width: isMobile ? '150px' : '220px', marginLeft: 'var(--moox-space-4)' }"
        allow-search
        :loading="loading"
      >
        <template #empty>
          <div style="text-align: center; padding: var(--moox-space-3)">
            <div>暂无空间</div>
            <router-link :to="settingsSpacesPath()">去系统设置新建</router-link>
          </div>
        </template>
      </a-select>
    </div>
  </div>
</template>

<script setup lang="ts">
import { useDevicesSize } from "@/hooks/useDevicesSize";
import { onMounted, computed } from "vue";
import { confirmDiscardUnsaved } from "@/hooks/useUnsavedGuard";
import { settingsSpacesPath } from "@/router/links";
import ButtonCollapsed from "@/layout/components/Header/components/button-collapsed/index.vue";
import { useSpaceStore } from "@/store/modules/space";
import { storeToRefs } from "pinia";
import { useRoute } from "vue-router";
import type { Space } from "@/api/storage/spaces";

const spaceStore = useSpaceStore();
const route = useRoute();
// 窄屏缩短空间选择框，右侧只留用户菜单，两者不重叠
const { isMobile } = useDevicesSize();
const { spaces, selectedSpaceId, loading } = storeToRefs(spaceStore);

const spaceOptions = computed(() => {
  return spaces.value.map((space: Space) => ({
    label: space.name || space.space_id,
    value: space.space_id,
    disabled: false
  }));
});

const onSpaceChange = (spaceId: string | number | boolean | Record<string, unknown> | undefined) => {
  // 切空间会重建空间内的页面，没保存的内容会丢；策略、因子编辑这类全局页面不受影响
  if (route.meta.scope === "space" && !confirmDiscardUnsaved()) return;
  spaceStore.setSelectedSpace(typeof spaceId === "string" ? spaceId : "");
};

onMounted(async () => {
  await spaceStore.loadSpaces();
});
</script>

<style lang="scss" scoped>
.header_crumb {
  display: flex;
  align-items: center;
  width: 100%;
}

.space-selector {
  display: flex;
  align-items: center;
}
</style>
