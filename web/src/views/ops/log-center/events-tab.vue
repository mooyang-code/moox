<template>
  <div>
    <a-radio-group v-model="scope" type="button" class="events-scope">
      <a-radio value="space">当前空间</a-radio>
      <a-radio value="global">系统事件</a-radio>
    </a-radio-group>
    <a-alert v-if="scope === 'space' && !selectedSpaceId" type="warning">请先在顶部选择空间。</a-alert>
    <KeyEvents
      v-else
      :space-id="selectedSpaceId"
      :global="scope === 'global'"
      :zone="scope === 'global' ? 'UTC' : spaceZone"
      :page-size="20"
      show-filters
    />
  </div>
</template>

<script setup lang="ts">
import { storeToRefs } from "pinia";
import { ref } from "vue";
import KeyEvents from "@/components/key-events/index.vue";
import { useSpaceStore } from "@/store/modules/space";
import { useDisplayZone } from "@/hooks/useDisplayZone";

const { selectedSpaceId } = storeToRefs(useSpaceStore());
const scope = ref<"space" | "global">("space");
// 空间的事件按空间时区显示，系统事件按 UTC
const spaceZone = useDisplayZone();
</script>

<style scoped>
.events-scope {
  margin-bottom: var(--moox-space-2);
}
</style>
