<template>
  <a-alert v-if="summary" :type="summary.stage === 'waiting' ? 'warning' : 'info'" show-icon class="history-seed-notice">
    {{ SEED_STAGE_TITLES[summary.stage] }} · {{ seedSummaryText(summary) }}
  </a-alert>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref } from "vue";
import { listHistorySeeds, type HistorySeed } from "@/api/collector/runtime-status";
import { useSpaceStore } from "@/store/modules/space";
import { SEED_STAGE_TITLES, seedSummary, seedSummaryText } from "@/views/collector/runtime-status/runtime-status-model";

const spaceStore = useSpaceStore();
const REFRESH_MS = 30_000;
const seeds = ref<HistorySeed[]>([]);
const summary = computed(() => seedSummary(seeds.value.filter(item => item.space_id === spaceStore.selectedSpaceId)));
let timer: ReturnType<typeof setInterval>;

// 只是进度提示：读不到时保持原样，不打扰页面。
async function load() {
  try {
    const rsp = await listHistorySeeds({ only_running: true });
    seeds.value = rsp.seeds || [];
  } catch {
    /* 下一轮再读 */
  }
}

void load();
timer = setInterval(() => void load(), REFRESH_MS);
onBeforeUnmount(() => clearInterval(timer));
</script>

<style scoped lang="scss">
.history-seed-notice {
  margin-bottom: 12px;
}
</style>
