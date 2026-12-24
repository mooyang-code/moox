<template>
  <a-table :data="targets" :pagination="false" size="small" row-key="target_id" :scroll="{ y: 260 }">
    <template #columns>
      <a-table-column title="周期" :width="150"
        ><template #cell="{ record }">{{ formatInstant(record.bar_end_time, displayZone, "minute") }}</template></a-table-column
      >
      <a-table-column title="组合权益" :width="110"
        ><template #cell="{ record }">{{ record.equity || "—" }}</template></a-table-column
      >
      <a-table-column title="目标（权重与换算数量）"
        ><template #cell="{ record }">{{ shadowTargetSummary(record) }}</template></a-table-column
      >
    </template>
  </a-table>
</template>

<script setup lang="ts">
import type { ShadowTarget } from "@/api/trade/types";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatInstant } from "@/utils/time-zone";
import { shadowTargetSummary } from "./instance-confirm";

defineOptions({ name: "ShadowTargetTable" });

/** 试运行的影子目标，每期一行：只换算成数量，没有下单。 */
defineProps<{ targets: ShadowTarget[] }>();
const displayZone = useDisplayZone();
</script>
