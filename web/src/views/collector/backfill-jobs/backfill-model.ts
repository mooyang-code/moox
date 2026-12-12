import type { KlineBackfillChunk, KlineBackfillJob } from "@/api/collector/runtime-status";

const jobStatuses: Record<string, { text: string; color: string }> = {
  queued: { text: "等待中", color: "gray" },
  running: { text: "补采中", color: "arcoblue" },
  succeeded: { text: "已完成", color: "green" },
  failed: { text: "有失败", color: "red" },
  cancelled: { text: "已取消", color: "gray" }
};

export function jobStatusInfo(status?: string) {
  return jobStatuses[status || ""] || { text: status || "未知", color: "gray" };
}

const jobKinds: Record<string, string> = { gap: "按缺口", force: "整段重拉" };

export function jobKindText(kind?: string) {
  return jobKinds[kind || ""] || kind || "-";
}

const jobSources: Record<string, { text: string; color: string }> = {
  manual: { text: "手动", color: "gray" },
  auto: { text: "自动", color: "arcoblue" },
  seed: { text: "历史补齐", color: "purple" },
  close_refetch: { text: "收市重取", color: "orange" },
  catchup: { text: "恢复追赶", color: "cyan" },
  funding_fix: { text: "资金费更正", color: "gold" }
};

export function jobSourceInfo(source?: string) {
  return jobSources[source || ""] || { text: source || "手动", color: "gray" };
}

export function jobSourceText(source?: string) {
  return jobSourceInfo(source).text;
}

/** 补采作业的筛选分段：需关注（未结束或有失败）、全部，以及六种正交作业来源。 */
export const JOB_SEGMENTS = [
  { key: "attention", label: "需关注" },
  { key: "all", label: "全部" },
  { key: "manual", label: "手动" },
  { key: "auto", label: "自动" },
  { key: "seed", label: "历史补齐" },
  { key: "close_refetch", label: "收市重取" },
  { key: "catchup", label: "恢复追赶" },
  { key: "funding_fix", label: "资金费更正" }
] as const;

export type JobSegment = (typeof JOB_SEGMENTS)[number]["key"];

export function normalizeSegment(value: unknown): JobSegment {
  return JOB_SEGMENTS.some(item => item.key === value) ? (value as JobSegment) : "attention";
}

/** 作业还在进行：没有结束。 */
export function jobActive(job: KlineBackfillJob) {
  return job.status === "queued" || job.status === "running";
}

/** 作业可以重试：已结束且有失败分块。 */
export function jobRetryable(job: KlineBackfillJob) {
  return job.status === "failed" && (job.failed || 0) > 0;
}

/** 分段进度：成功、失败、执行中各占的百分比（保留一位小数）与已结束的分块数。 */
export function jobSegments(job: KlineBackfillJob) {
  const succeeded = job.succeeded || 0;
  const failed = job.failed || 0;
  const running = job.running || 0;
  const rest = (job.queued || 0) + (job.cancelled || 0);
  const total = succeeded + failed + running + rest;
  const percent = (value: number) => (total === 0 ? 0 : Math.round((value / total) * 1000) / 10);
  return {
    total,
    done: succeeded + failed + (job.cancelled || 0),
    succeeded: percent(succeeded),
    failed: percent(failed),
    running: percent(running)
  };
}

/** 作业的数据集展示：优先用展示名，其次数据集 ID；不限数据集时为“全部数据集”。 */
export function jobDatasetText(job: KlineBackfillJob) {
  if (!job.dataset_id) return "全部数据集";
  return job.dataset_name || job.dataset_id;
}

/**
 * 补采作业详情的“标的”展示：
 * - 作业本身记录了 subject_id 时直接展示；
 * - 非 funding_fix 作业无 subject_id 时表示全量标的（“全部”）；
 * - funding_fix 作业无 subject_id 时仅针对更正合约，不可显示“全部”：
 *   当传入的分块覆盖作业全部已知分块（GetKlineBackfill 仅下发至多 50 个 failed_chunks，
 *   存在已成功/执行中分块或被截断时不能用局部失败分块冒充全量范围）时去重列出标的
 *   （<= 3 个直接列出，更多显示“<首个> 等 N 个合约”）；否则兜底“按更正合约”。
 */
export function jobSubjectText(job: KlineBackfillJob, chunks?: readonly KlineBackfillChunk[]): string {
  const direct = (job.subject_id || "").trim();
  if (direct) return direct;
  if (job.source !== "funding_fix") return "全部";
  const list = chunks ?? [];
  const { total } = jobSegments(job);
  if (!list.length || (total > 0 && list.length < total)) return "按更正合约";
  const subjects: string[] = [];
  const seen = new Set<string>();
  for (const chunk of list) {
    const subject = (chunk.subject_id || "").trim();
    if (!subject || seen.has(subject)) continue;
    seen.add(subject);
    subjects.push(subject);
  }
  if (!subjects.length) return "按更正合约";
  if (subjects.length <= 3) return subjects.join("、");
  return `${subjects[0]} 等 ${subjects.length} 个合约`;
}

/** 快捷范围：最近 hours 小时，结束时间取整到分钟；返回 [起, 止) 两个毫秒时刻，和显示时区无关。 */
export function quickRange(hours: number, now = Date.now()): [number, number] {
  const end = Math.floor(now / 60000) * 60000;
  return [end - hours * 3600 * 1000, end];
}
