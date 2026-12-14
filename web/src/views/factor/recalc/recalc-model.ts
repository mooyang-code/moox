import type { RecalcJob, RecalcJobStatus } from "@/api/factor/types";
import { jobProgress, jobStatusTag, splitJobNote } from "@/views/factor/shared/status";

export type StatusSegment = "all" | "running" | "succeeded" | "failed";

export const STATUS_SEGMENTS: ReadonlyArray<{ key: StatusSegment; label: string }> = [
  { key: "all", label: "全部" },
  { key: "running", label: "进行中" },
  { key: "succeeded", label: "已完成" },
  { key: "failed", label: "失败 / 取消" }
];

/** 状态分段对应的服务端 statuses 过滤；全部时不传。 */
export function segmentStatuses(segment: StatusSegment): RecalcJobStatus[] | undefined {
  return {
    all: undefined,
    running: ["queued", "running"] as RecalcJobStatus[],
    succeeded: ["succeeded"] as RecalcJobStatus[],
    failed: ["failed", "cancelled"] as RecalcJobStatus[]
  }[segment];
}

/** 成功任务 error 里以 `degraded:` 开头的是降级说明，展示为「部分降级」而不是错误。 */
export function jobDisplay(job: Pick<RecalcJob, "status" | "error">) {
  const note = splitJobNote(job);
  return {
    statusLabel: jobStatusTag(job.status).label,
    statusColor: jobStatusTag(job.status).color,
    degraded: Boolean(note.degraded),
    degradedText: note.degraded,
    errorText: note.error
  };
}

export const progressPercent = jobProgress;
