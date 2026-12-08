import type {
  CollectorDatasetStatus,
  CollectorFunctionStatus,
  GetCollectorStatusResponse,
  HealthLevel,
  HistorySeed
} from "@/api/collector/runtime-status";

import { marketTime, toInstantMs } from "@/utils/time-zone";
import { durationText } from "@/utils/duration";

const levels: Record<HealthLevel, { text: string; color: string; icon: string }> = {
  ok: { text: "正常", color: "green", icon: "icon-check-circle" },
  warn: { text: "需关注", color: "orangered", icon: "icon-exclamation-circle" },
  error: { text: "异常", color: "red", icon: "icon-close-circle" }
};

export function levelInfo(level?: string) {
  return levels[(level as HealthLevel) || "ok"] || levels.ok;
}

export interface OverallStatus {
  /** 状态卡的配色：unknown 是还没读到 */
  level: HealthLevel | "unknown";
  info: { text: string; color: string; icon: string };
  reasons: string[];
  /** 读到了并且一切正常：只有这时才写“各数据集的自动检查都跟得上” */
  healthy: boolean;
}

/** 顶部结论：没读到时不能说正常；读取失败但有上次结果时照旧显示上次结果，由页面另写失败提示。 */
export function overallStatus(input: { status: GetCollectorStatusResponse; loaded: boolean; error: string }): OverallStatus {
  if (!input.loaded) {
    return input.error
      ? {
          level: "error",
          info: { text: "无法读取运行状态", color: "red", icon: "icon-close-circle" },
          reasons: [input.error],
          healthy: false
        }
      : { level: "unknown", info: { text: "读取中", color: "gray", icon: "icon-clock-circle" }, reasons: [], healthy: false };
  }
  const level = input.status.level || "ok";
  const reasons = input.status.reasons || [];
  return { level, info: levelInfo(level), reasons, healthy: level === "ok" && !reasons.length };
}

export function levelRank(level?: string) {
  return level === "error" ? 2 : level === "warn" ? 1 : 0;
}

const functionStates: Record<string, { text: string; color: string }> = {
  applied: { text: "已生效", color: "green" },
  pending: { text: "下发中", color: "orangered" },
  retiring: { text: "退役中", color: "gray" }
};

export function functionStateInfo(state?: string) {
  return functionStates[state || ""] || { text: state || "未知", color: "gray" };
}

/** 数据集与频率的组合键，与后端的“数据集|频率”一致。 */
export function datasetKey(item: { dataset_id?: string; frequency?: string }) {
  return `${item.dataset_id || ""}|${item.frequency || ""}`;
}

/**
 * 自动巡检列的展示：正常时只说“查到哪里了”，不出现时长，避免被误读为数据延迟；
 * 只有超出预期（与后端阈值一致：超过 15 分钟落后、超过 1 小时已停）时才带上时长。
 */
export function inspectionInfo(
  record: { inspected_until?: string; inspect_lag_seconds?: string },
  zone: string,
  nowMs = Date.now()
) {
  const lag = Number(record.inspect_lag_seconds || 0);
  // 按空间时区：当天只写时分，否则写月-日 时分，都带后缀
  const base = record.inspected_until ? `已查至 ${marketTime(record.inspected_until, zone, nowMs)}` : "尚未巡检";
  if (lag > 3600) return { text: `${base} · 已停 ${durationText(lag)}`, color: "rgb(var(--danger-6))" };
  if (lag > 900) return { text: `${base} · 落后 ${durationText(lag)}`, color: "rgb(var(--warning-6))" };
  return { text: base, color: "var(--color-text-3)" };
}

/** 自动巡检列的说明。 */
export const INSPECTION_TIP =
  "自动巡检每 5 分钟检查一次已收盘的 K 线，发现缺口会自动补采。落后时，这段时间的缺口暂时不会被发现和补上，不代表数据缺失；数据是否齐全看“24h 实时缺口”，更早的区间用“检查缺口”。";

export interface StatusSummary {
  functions: number;
  pendingFunctions: number;
  retiringFunctions: number;
  datasets: number;
  subjects: number;
  gapBars: number;
  gapSubjects: number;
}

export function statusSummary(status: GetCollectorStatusResponse): StatusSummary {
  const functions = status.functions || [];
  const datasets = status.datasets || [];
  return {
    functions: functions.length,
    pendingFunctions: functions.filter(item => item.state === "pending").length,
    retiringFunctions: functions.filter(item => item.state === "retiring").length,
    datasets: datasets.length,
    subjects: datasets.reduce((sum, item) => sum + (item.subject_count || 0), 0),
    gapBars: datasets.reduce((sum, item) => sum + (item.gap_bars_24h || 0), 0),
    gapSubjects: datasets.reduce((sum, item) => sum + (item.gap_subjects_24h || 0), 0)
  };
}

export interface FunctionFilters {
  keyword: string;
  region: string;
  market: string;
  abnormalOnly: boolean;
}

/** 数据集展示名：按“数据集|频率”或数据集 ID 查展示名，查不到时回退为原值。 */
export function datasetNameMap(datasets: CollectorDatasetStatus[]) {
  const names = new Map<string, string>();
  for (const item of datasets) {
    if (!item.dataset_name) continue;
    names.set(datasetKey(item), item.dataset_name);
    names.set(item.dataset_id || "", item.dataset_name);
  }
  return names;
}

export function datasetLabel(names: Map<string, string>, key: string) {
  return names.get(key) || key;
}

/** 函数筛选：关键字匹配函数名、服务的数据集或其展示名；“只看异常”只保留下发中与退役中的函数。 */
export function filterFunctions(
  functions: CollectorFunctionStatus[],
  filters: FunctionFilters,
  names = new Map<string, string>()
) {
  const keyword = filters.keyword.trim().toLowerCase();
  return functions.filter(item => {
    if (filters.region && item.region !== filters.region) return false;
    if (filters.market && item.market !== filters.market) return false;
    if (filters.abnormalOnly && (item.state || "applied") === "applied") return false;
    if (!keyword) return true;
    return (
      (item.name || "").toLowerCase().includes(keyword) ||
      (item.datasets || []).some(dataset => `${dataset} ${names.get(dataset) || ""}`.toLowerCase().includes(keyword))
    );
  });
}

/** 取函数的某个字段的去重取值，作为筛选下拉选项。 */
export function functionOptions(functions: CollectorFunctionStatus[], field: "region" | "market") {
  return [...new Set(functions.map(item => item[field] || "").filter(Boolean))].sort();
}

/** 数据集展开行里的函数：服务该数据集的函数名。 */
export function datasetFunctions(functions: CollectorFunctionStatus[], dataset: CollectorDatasetStatus) {
  const key = datasetKey(dataset);
  return functions.filter(item => (item.datasets || []).includes(key)).map(item => item.name || "");
}

const WEEKDAY_NAMES: Record<string, string> = {
  "0": "日",
  "1": "一",
  "2": "二",
  "3": "三",
  "4": "四",
  "5": "五",
  "6": "六",
  "7": "日",
  SUN: "日",
  MON: "一",
  TUE: "二",
  WED: "三",
  THU: "四",
  FRI: "五",
  SAT: "六"
};

const isNumber = (value: string) => /^\d+$/.test(value);
const isAny = (value: string) => value === "*" || value === "?";
const stepOf = (value: string) => /^\*\/(\d+)$/.exec(value)?.[1];
const pad2 = (value: string) => value.padStart(2, "0");

/** 日期部分：每天 / 工作日 / 每周一、三 / 每月 1 日；无法表达时返回 undefined。 */
function cronDayText(dom: string, dow: string) {
  if (isAny(dom) && isAny(dow)) return "每天";
  if (isAny(dom)) {
    const upper = dow.toUpperCase();
    if (upper === "1-5" || upper === "MON-FRI") return "工作日";
    if (upper === "0,6" || upper === "6,0" || upper === "SAT,SUN" || upper === "SUN,SAT") return "周末";
    const days = upper.split(",").map(day => WEEKDAY_NAMES[day]);
    if (days.every(Boolean)) return `每周${days.join("、")}`;
    return undefined;
  }
  if (isAny(dow) && /^\d+(,\d+)*$/.test(dom)) return `每月 ${dom.split(",").join("、")} 日`;
  return undefined;
}

/**
 * 把 cron 表达式翻译成中文，翻译不了时原样返回。
 * 支持 5 段（分 时 日 月 周）、6 段（秒 分 时 日 月 周）与腾讯云 SCF 的 7 段（秒 分 时 日 月 周 年）。
 */
export function cronText(expr?: string) {
  const raw = (expr || "").trim();
  if (!raw) return "-";
  const parts = raw.split(/\s+/);
  if (parts.length < 5 || parts.length > 7) return raw;
  const [sec, min, hour, dom, mon, dow, year = "*"] = parts.length === 5 ? ["0", ...parts] : parts;
  if (!isAny(mon) || !isAny(year)) return raw;
  const day = cronDayText(dom, dow);
  if (!day) return raw;
  // 一天内多次触发时，“每天”可以省略，其余日期限定作为前缀
  const prefix = day === "每天" ? "" : `${day} `;
  const secondSuffix = isNumber(sec) && Number(sec) !== 0 ? `（第 ${Number(sec)} 秒）` : "";
  const hourRange = /^(\d+)-(\d+)$/.exec(hour);
  const hourScope = hourRange ? `${Number(hourRange[1])}–${Number(hourRange[2])} 点` : "";

  if (min === "*" && (isAny(hour) || hourRange)) {
    if (sec === "*") return `${prefix}${hourScope}每秒`;
    if (stepOf(sec)) return `${prefix}${hourScope}每 ${stepOf(sec)} 秒`;
    if (isNumber(sec)) return `${prefix}${hourScope}每分钟${secondSuffix}`;
    return raw;
  }
  if (!isNumber(sec)) return raw;
  if (stepOf(min) && (isAny(hour) || hourRange)) return `${prefix}${hourScope}每 ${stepOf(min)} 分钟${secondSuffix}`;
  if (!isNumber(min)) return raw;
  const minuteOfHour =
    Number(min) === 0 && Number(sec) === 0 ? "整点" : `第 ${Number(min)} 分${Number(sec) ? ` ${Number(sec)} 秒` : ""}`;
  if (isAny(hour)) return `${prefix}每小时${minuteOfHour}`;
  if (stepOf(hour)) return `${prefix}每 ${stepOf(hour)} 小时${minuteOfHour}`;
  if (/^\d+(,\d+)*$/.test(hour)) {
    const time = (h: string) => `${pad2(h)}:${pad2(min)}${Number(sec) ? `:${pad2(sec)}` : ""}`;
    return `${day} ${hour.split(",").map(time).join("、")}`;
  }
  return raw;
}

/** 执行端的展示名：SCF 函数显示地域，推送与本地执行端显示类型。 */
export function executorText(fn: { executor?: string; region?: string }) {
  switch (fn.executor) {
    case "stream":
      return "WS 推送";
    case "local":
      return "本地执行端";
    default:
      return fn.region || "-";
  }
}

export interface CloudStateInfo {
  text: string;
  /** muted 不适用或还没读回，ok 一致，warn 有差异 */
  tone: "muted" | "ok" | "warn";
}

/**
 * “云上状态”列：只对 scf 函数；推送与本地执行端写“—”。
 * 还没读回写“未读回”；云上没有写“不存在”；定时器、代码包不一致分别写出（两项都不一致时用顿号连起来）；都一致写“一致”。
 */
export function cloudStateInfo(
  fn: Pick<
    CollectorFunctionStatus,
    "executor" | "cloud_exists" | "cloud_timer_matches" | "cloud_package_latest" | "cloud_read_at"
  >
): CloudStateInfo {
  if ((fn.executor || "scf") !== "scf") return { text: "—", tone: "muted" };
  if (toInstantMs(fn.cloud_read_at) === null) return { text: "未读回", tone: "muted" };
  if (!fn.cloud_exists) return { text: "不存在", tone: "warn" };
  const problems = [...(fn.cloud_timer_matches ? [] : ["定时器不一致"]), ...(fn.cloud_package_latest ? [] : ["代码包落后"])];
  return problems.length ? { text: problems.join("、"), tone: "warn" } : { text: "一致", tone: "ok" };
}

/** “云上状态”列的说明。 */
export const CLOUD_STATE_TIP =
  "对账器定期读回云上的函数，比对定时器和代码包，不一致时自动修复。Collector 重启后，到下一次读回（最长 1 小时）之前显示“未读回”。";

/**
 * 计划外函数的删除命令：可以直接复制到命令行执行。一定带上命名空间与地域：命名空间改过之后，
 * 旧命名空间里的副本与在用的函数同名，只按名字删会把在用的也删掉。
 */
export function unplannedDeleteCommand(spaceId: string, fn: { name?: string; namespace?: string; region?: string }) {
  return `moox-cli collector function delete --space-id ${spaceId} --name ${fn.name || ""} --namespace ${fn.namespace || ""} --region ${fn.region || ""}`;
}

/** 推送周期一行的展示：到达/期望、缺失（含疑似下架）、写入完成相对收盘。 */
export function streamPeriodText(stat: {
  arrived?: number;
  expected?: number;
  missing?: number;
  suspected?: number;
  commit_done_ms?: string;
  committed?: boolean;
}) {
  const arrived = `${stat.arrived || 0}/${stat.expected || 0}`;
  const missing = stat.missing ? `缺 ${stat.missing}${stat.suspected ? `（疑似下架 ${stat.suspected}）` : ""}` : "齐";
  const done = stat.committed ? `${(Number(stat.commit_done_ms || 0) / 1000).toFixed(2)} 秒` : stat.arrived ? "未写入" : "零到达";
  return { arrived, missing, done };
}

const seedStatuses: Record<string, string> = {
  running: "补齐中",
  done: "已完成",
  skipped: "已手动放行",
  failed: "补齐失败，已放行"
};

/** 补齐状态的中文名，未知状态原样返回。 */
export function seedStatusText(status?: string) {
  return seedStatuses[status || ""] || status || "未知";
}

/** 预计剩余：先取整到分钟（不足 1 分钟按 1 分钟）再写“约 N 分钟 / 约 N 小时 M 分”；0 或缺失表示不能估计，写“估算中”。 */
export function seedEtaText(etaSeconds?: number | string) {
  const seconds = Number(etaSeconds || 0);
  if (!(seconds > 0)) return "估算中";
  return `约 ${durationText(Math.max(Math.round(seconds / 60), 1) * 60)}`;
}

/** 进度百分比，向下取整，分块总数为 0 时为 0。 */
export function seedPercent(seed: Pick<HistorySeed, "done_chunks" | "total_chunks">) {
  const total = Number(seed.total_chunks || 0);
  if (total <= 0) return 0;
  return Math.min(100, Math.floor((Number(seed.done_chunks || 0) * 100) / total));
}

export interface SeedSummary {
  /** waiting：有数据集的近期历史还没补完，下游不生效；backfilling：都已可用，只剩更早部分在后台补。 */
  stage: "waiting" | "backfilling";
  /** 处于该阶段的数据集个数。 */
  datasets: number;
  /** 各数据集进度百分比的平均（合成目标按桶、源数据集按分块计，单位不同，不直接相加）。 */
  percent: number;
  /** 各数据集里最长的预计剩余；都不能估计时为“估算中”。 */
  etaText: string;
}

export const SEED_STAGE_TITLES: Record<SeedSummary["stage"], string> = {
  waiting: "历史补齐中（不生效）",
  backfilling: "已可用，更早历史后台补齐中"
};

/**
 * 一个空间的历史补齐汇总，输入是 only_running 查询的结果；没有补齐中的数据集时返回 undefined（不显示）。
 * 补齐中不算异常，不参与任何红黄绿判断。
 */
export function seedSummary(seeds: HistorySeed[] | undefined): SeedSummary | undefined {
  const waiting = (seeds || []).filter(item => item.status === "running");
  const stage = waiting.length ? "waiting" : "backfilling";
  const items = waiting.length ? waiting : (seeds || []).filter(item => item.status === "backfilling");
  if (!items.length) return undefined;
  const percents = items.map(item =>
    stage === "waiting" && Number(item.release_total_chunks || 0) > 0
      ? seedPercent({ done_chunks: item.release_done_chunks, total_chunks: item.release_total_chunks })
      : seedPercent(item)
  );
  return {
    stage,
    datasets: items.length,
    percent: Math.floor(percents.reduce((sum, value) => sum + value, 0) / percents.length),
    etaText: seedEtaText(Math.max(...items.map(item => Number(item.eta_seconds || 0))))
  };
}

export function seedSummaryText(summary: SeedSummary): string {
  const eta = summary.etaText === "估算中" ? "预计剩余估算中" : `预计剩余${summary.etaText}`;
  const what = summary.stage === "waiting" ? "近期历史已完成" : "已完成";
  return `${summary.datasets} 个数据集 · ${what} ${summary.percent}% · ${eta}`;
}

/** 失败分块的处理提示。 */
export const SEED_FAILED_TIP = "可用 moox-cli collector kline check 查看缺口，再手动补采处理。";

export interface SeedRow {
  key: string;
  datasetId: string;
  name: string;
  frequency: string;
  running: boolean;
  statusText: string;
  progressText: string;
  percent: number;
  /** 只对补齐中的显示，其余为空。 */
  etaText: string;
  failedChunks: number;
  targetFrom: string;
  note: string;
}

/** 历史补齐表的行：保持后端顺序（补齐中的已排前）；数据集名沿用页面的展示名映射。 */
export function seedRows(seeds: HistorySeed[] | undefined, names: Map<string, string>): SeedRow[] {
  return (seeds || []).map(seed => {
    const running = seed.status === "running";
    return {
      key: datasetKey(seed),
      datasetId: seed.dataset_id || "",
      name:
        datasetLabel(names, datasetKey(seed)) !== datasetKey(seed)
          ? datasetLabel(names, datasetKey(seed))
          : datasetLabel(names, seed.dataset_id || ""),
      frequency: seed.frequency || "",
      running,
      statusText: seedStatusText(seed.status),
      progressText: `${seed.done_chunks || 0}/${seed.total_chunks || 0}（${seedPercent(seed)}%）`,
      percent: seedPercent(seed),
      etaText: running ? seedEtaText(seed.eta_seconds) : "",
      failedChunks: seed.failed_chunks || 0,
      targetFrom: seed.target_from || "",
      note: seed.note || ""
    };
  });
}
