import { marketTime, toInstantMs } from "@/utils/time-zone";
import { barSeconds, parseBar } from "@/utils/frequency";
import type { CollectorTask } from "@/api/collector";

export type TaskResultState = "ready" | "preparing" | "stale" | "error";

export interface TaskResultTab {
  task: CollectorTask;
  taskId: string;
  title: string;
  resample: boolean;
  datasetIds: string[];
  state: TaskResultState;
}

export function sortTasksByCreatedAt(tasks: CollectorTask[]): CollectorTask[] {
  return [...tasks].sort((left, right) => {
    const timeDifference = (toInstantMs(right.created_at) ?? 0) - (toInstantMs(left.created_at) ?? 0);
    if (timeDifference !== 0) return timeDifference;
    return String(left.task_id).localeCompare(String(right.task_id));
  });
}

export function buildTaskResultTabs(tasks: CollectorTask[]): TaskResultTab[] {
  return sortTasksByCreatedAt(tasks).map(task => ({
    task,
    taskId: task.task_id,
    title: (task.task_name?.trim() || task.task_id) + (isResampleTask(task) ? " · 合成" : ""),
    resample: isResampleTask(task),
    datasetIds: getTaskResultDatasetIds(task),
    state: getTaskResultState(task)
  }));
}

export function isResampleTask(task: CollectorTask): boolean {
  return task.data_type === "kline_resample";
}

/** 合成任务的目标频率（collect_params.target_frequency）。 */
export function resampleTargetFrequency(task: CollectorTask): string {
  const value = task.collect_params?.target_frequency;
  return typeof value === "string" ? value.trim() : "";
}

/** 合成任务的源任务 ID；老任务没有 source_task_id 时为空。 */
export function resampleSourceTaskId(task: CollectorTask): string {
  const value = task.collect_params?.source_task_id;
  return typeof value === "string" ? value.trim() : "";
}

/**
 * 合成结果还没有数据时的空状态说明：任务还在准备时说明在准备数据集；已就绪则说明在等第一个目标桶收盘。
 * 预计时间按 UTC 固定网格（含分钟偏移）给出（交易时段市场遇到休市会顺延），1d 等长周期的第一个桶可能要等很久，说清楚避免被当成故障。
 */
export function resampleEmptyDescription(
  task: CollectorTask,
  frequency: string | number,
  zone: string,
  now = Date.now()
): string {
  const prepareState = String(task.prepare_state || "").toLowerCase();
  if (prepareState && prepareState !== "ready") return "正在准备结果数据集，请稍后刷新";
  let sizeMs = 0;
  let offsetMs = 0;
  if (typeof frequency === "number") {
    if (frequency > 0) sizeMs = frequency * 60 * 1000;
  } else {
    const parsed = parseBar(frequency);
    const seconds = parsed ? barSeconds(parsed.canonical) : 0;
    if (parsed && seconds >= 60 && seconds <= 24 * 60 * 60 && seconds % 60 === 0) {
      sizeMs = seconds * 1000;
      offsetMs = parsed.offsetMinutes * 60 * 1000;
    }
  }
  if (sizeMs <= 0) return "等待第一个目标桶收盘";
  const next = offsetMs + (Math.floor((now - offsetMs) / sizeMs) + 1) * sizeMs;
  // 桶按 UTC 固定网格（加偏移）算，显示按空间时区带后缀
  return `等待第一个目标桶收盘（预计 ${marketTime(next, zone, now)}，交易时段市场遇休市会顺延）`;
}

/** 任务的结果数据集；每个数据集恰好有一个查询索引，按数据集浏览。 */
export function getTaskResultDatasetIds(task: CollectorTask): string[] {
  const id = task.result?.dataset_id?.trim() || "";
  return id ? [id] : [];
}

export function getTaskResultState(task: CollectorTask): TaskResultState {
  const resultStatus = String(task.result?.status || "").toLowerCase();
  const prepareState = String(task.prepare_state || "").toLowerCase();
  if (["error", "failed", "invalid"].includes(resultStatus) || prepareState === "error" || Boolean(task.last_error)) {
    return "error";
  }
  if (["stale", "unknown"].includes(resultStatus)) return "stale";
  if (getTaskResultDatasetIds(task).length > 0 && !["pending", "preparing", "waiting_view"].includes(resultStatus)) {
    return "ready";
  }
  return "preparing";
}

export function selectTaskIdFromQuery(tasks: CollectorTask[], requestedTaskId: unknown): string {
  const requested = queryString(requestedTaskId);
  const sortedTasks = sortTasksByCreatedAt(tasks);
  return sortedTasks.some(task => task.task_id === requested) ? requested : sortedTasks[0]?.task_id || "";
}

export function resolveActiveTask(
  tasks: CollectorTask[],
  details: Record<string, CollectorTask>,
  selectedTaskId: string
): CollectorTask | undefined {
  if (selectedTaskId) {
    return details[selectedTaskId] || tasks.find(task => task.task_id === selectedTaskId);
  }
  return sortTasksByCreatedAt(tasks)[0];
}

export function buildResultsQuery(taskId: string): { tab: "results"; resultTask?: string } {
  const normalized = taskId.trim();
  return normalized ? { tab: "results", resultTask: normalized } : { tab: "results" };
}

function queryString(value: unknown) {
  return Array.isArray(value) ? String(value[0] || "") : String(value || "");
}

/**
 * 按结果数据集（和周期）找任务：告警等处带 ?dataset=&freq= 跳进来时自动选中。
 * 同一个数据集有多个任务时按周期挑；找不到时返回空串。
 */
export function taskIdForDataset(tasks: CollectorTask[], datasetId: unknown, freq: unknown): string {
  const dataset = queryString(datasetId);
  if (!dataset) return "";
  const matched = sortTasksByCreatedAt(tasks).filter(task => task.result?.dataset_id === dataset);
  const wanted = queryString(freq);
  const canonicalWanted = wanted ? (parseBar(wanted)?.canonical ?? wanted) : "";
  const byFreq = canonicalWanted
    ? matched.find(task => {
        const raw = taskFreq(task);
        return (parseBar(raw)?.canonical ?? raw) === canonicalWanted;
      })
    : undefined;
  return (byFreq ?? matched[0])?.task_id ?? "";
}

function taskFreq(task: CollectorTask): string {
  const params = task.collect_params ?? {};
  const value = task.data_type === "kline_resample" ? params.target_frequency : params.frequency;
  return typeof value === "string" ? value : "";
}
