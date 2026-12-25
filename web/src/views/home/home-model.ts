import type { LogRow } from "@/api/logcenter";
import { keyEventLabel } from "@/components/key-events/key-events";
import type { FactorTaskInfo } from "@/api/factor/types";
import type { HealthAlert, HealthHost, HealthOverview, LifecycleColor } from "@/api/monitor";
import type { StrategyInstance, StrategyTargetSnapshot } from "@/api/strategy/types";
import { runBarLag, taskHealth } from "@/views/factor/shared/health";
import { collectorTasksPath, factorTasksPath, opsHostsPath, opsMonitorPath } from "@/router/links";
import { detailLink, instancesLink, type StrategyLink } from "@/views/strategy/links";
import { percent, rankTargets, targetStateTag } from "@/views/strategy/model";
import { pendingItems, sortInstancesByPriority, stateOf } from "@/views/strategy/attention-model";
import { isTrialInstance } from "@/views/strategy/running/running-model";
import { formatInstant, fullTime, marketTime, relativeMs, relativeTime, toInstantMs } from "@/utils/time-zone";
import { durationText, toSeconds } from "@/utils/duration";
import { classify, statusLabel, type Tone } from "@/views/ops/monitor/health-display";
import { severityTone } from "@/views/ops/monitor/monitor-model";
import { formatBar } from "@/utils/frequency";
import { shortBarKey } from "@/utils/bar-time";
import { hasInt64 } from "@/utils/int64";

export type HomeTarget = string | StrategyLink;

const STAGE_LABELS: Record<string, string> = {
  collector: "采集",
  storage: "入库",
  storage_view: "视图",
  factor: "因子",
  strategy: "策略"
};

export interface FreshnessRow {
  key: string;
  spaceId: string;
  producer: string;
  datasetId: string;
  stage: string;
  name: string;
  freq: string;
  lag: string;
  tone: Tone;
  /** 需要关注（异常、需关注、未知），按 classify 判断 */
  attention: boolean;
  /** 已停用、不检查：不计入分母 */
  inactive: boolean;
  status: string;
  reason: string;
  path: string;
  /** 延迟秒数；没有观测为 null。 */
  seconds: number | null;
  /** 数据已写到的最近一根 K 线的收盘时刻（毫秒）；没有观测为 null。 */
  closeMs: number | null;
}

const TONE_RANK: Record<Tone, number> = { bad: 0, warn: 1, idle: 2, ok: 3 };
/** 数据新鲜度的排序：没有观测的放最后，不挡在正常项前面。 */
const FRESHNESS_RANK: Record<Tone, number> = { bad: 0, warn: 1, ok: 2, idle: 3 };

/**
 * 数据新鲜度：每个数据集在各环节是否追平，异常的排前面，其次等得久的。
 * 后端按市场交易日历算出此刻应已收线的最新一根：已经到了就是“已追平”；还没到的显示从它收线起已等待多久。
 * 不用“当前时间 − 最新 K 线时间”，休市、午休、节假日不会被当作落后。
 */
export function freshnessRows(overview: HealthOverview | undefined, nowMs: number = Date.now()): FreshnessRow[] {
  const clockMs = toInstantMs(overview?.generated_at) ?? nowMs;
  const entries = (overview?.pipeline || []).flatMap(stage =>
    (stage.datasets || []).map(item => {
      const id = item.dataset_id || "";
      const producer = item.producer || "";
      const { tone, attention, inactive } = classify(item.status);
      const waiting = Number(item.waiting_bars) || 0;
      const since = toInstantMs(item.waiting_since);
      // 状态未知时不下“已追平”的结论；有还没到的根时写已等待多久（按服务端时钟），否则已追平。
      const behind =
        tone === "idle"
          ? null
          : waiting > 0
            ? since === null
              ? toSeconds(item.overdue_seconds) || 0
              : Math.max(0, Math.floor((clockMs - since) / 1000))
            : 0;
      // 数据已写到的最近一根的收线时刻，由后端按交易日历算出。
      const closeMs = tone === "idle" ? null : toInstantMs(item.latest_bar_close_at);
      const spaceId = item.space_id || "";
      const row: FreshnessRow = {
        key: `${producer}/${spaceId}/${id}/${item.frequency}`,
        spaceId,
        producer,
        datasetId: id,
        stage: STAGE_LABELS[producer] || stage.name || producer,
        name: item.display_name || id,
        freq: formatBar(item.frequency || ""),
        lag: behind === null ? "—" : waiting > 0 ? `等待 ${durationText(behind)}` : "已追平",
        tone,
        attention,
        inactive,
        status: statusLabel(item.status),
        reason: item.reason || "",
        path: producer === "factor" ? factorTasksPath({ tab: "results" }) : collectorTasksPath({ tab: "results" }),
        seconds: behind,
        closeMs
      };
      return { row, seconds: behind ?? -1 };
    })
  );
  // 同为已追平时不再比较，保持管线顺序（入库 → 视图 → 因子），Array.sort 是稳定排序。
  return entries
    .sort((a, b) => FRESHNESS_RANK[a.row.tone] - FRESHNESS_RANK[b.row.tone] || b.seconds - a.seconds)
    .map(entry => entry.row);
}

export interface FactorRow {
  taskId: string;
  label: string;
  factors: number;
  health: { key: string; label: string; color: string };
  tone: Tone;
  lastPeriod: string;
  lag: string;
  /** 落后的已收盘 K 线时长（秒）；没有周期为 null，0 表示已追平。 */
  behindSeconds: number | null;
  /** 最近一个已计算周期的收盘时刻（毫秒）；没有周期为 null。 */
  periodEndMs: number | null;
  path: string;
}

const FACTOR_TONE: Record<string, Tone> = { ok: "ok", lagging: "warn", degraded: "warn", failed: "bad" };

/** 因子计算任务：任务名（没有时用数据集名称）· 频率、启用因子数、最近周期与滞后。 */
/** zone 是当前空间的时区，最近周期按它显示。 */
export function factorRows(sets: FactorTaskInfo[], spaceId: string, nowMs: number, zone: string): FactorRow[] {
  return sets
    .filter(info => info.factor_task.space_id === spaceId)
    .map(info => {
      const set = info.factor_task;
      const health = taskHealth(set, info.last_run);
      const behindSeconds = hasInt64(info.last_run?.last_period_time) ? runBarLag(set.frequency, info.last_run).seconds : null;
      // last_period_time 是 K 线行键的 Unix 秒；收盘时刻由引擎按交易日历给出
      const periodOpenSeconds = toSeconds(info.last_run?.last_period_time);
      const periodOpenMs = periodOpenSeconds ? periodOpenSeconds * 1000 : null;
      const periodEndMs = toInstantMs(info.last_run?.last_period_close);
      return {
        taskId: set.task_id,
        label: `${set.name || set.source_dataset_id} · ${formatBar(set.frequency)}`,
        factors: (info.members || []).filter(member => member.status === "enabled").length,
        health,
        tone: FACTOR_TONE[health.key] || "idle",
        lastPeriod: shortBarKey(periodOpenMs, set.frequency, zone, nowMs),
        lag: behindSeconds === null ? "—" : behindText(behindSeconds),
        behindSeconds,
        periodEndMs,
        path: factorTasksPath({ tab: "results", task: set.task_id })
      };
    })
    .sort((a, b) => TONE_RANK[a.tone] - TONE_RANK[b.tone] || a.label.localeCompare(b.label));
}

export interface StrategyRow {
  instanceId: string;
  name: string;
  enabled: boolean;
  health: string;
  state: { label: string; color: string };
  tone: Tone;
  /** 按权重绝对值从大到小；ratio 是权重条长度（0~1，相对本实例最大的一条，含现金）。 */
  holdings: { id: string; weight: string; short: boolean; ratio: number }[];
  more: number;
  holdingCount: number;
  /** 这个实例的目标明细读到了没有；没读到时 holdings 是空的，不代表没有目标。 */
  holdingsLoaded: boolean;
  /** 持仓合计（权重绝对值之和）与现金，0~1；没有目标快照为 null。 */
  gross: number | null;
  cash: { text: string; ratio: number } | null;
  lastBar: string;
  /** lastBar 的完整时间（悬停用） */
  lastBarTitle: string;
  link: StrategyLink;
}

const HOLDING_LIMIT = 4;

/** 策略实例：目标是否有效、最近一期是多久前取自实例本身；targets 只有当前显示的那个实例，用来列出要持有什么（按权重排前几个）。 */
export function strategyRows(
  instances: StrategyInstance[],
  targets: Record<string, StrategyTargetSnapshot>,
  nowMs: number,
  zone = "UTC"
): StrategyRow[] {
  return sortInstancesByPriority(instances).map(instance => {
    const state = stateOf(instance, nowMs);
    // 还没算出过目标的实例，快照里有效期是 0：按没有目标处理，不写成 0% 仓位
    const loaded = targets[instance.instance_id];
    const snapshot = loaded && toInstantMs(loaded.valid_until) !== null ? loaded : undefined;
    const ranked = snapshot ? rankTargets(snapshot.targets) : [];
    const gross = snapshot ? ranked.reduce((total, row) => total + Math.abs(row.weight), 0) : null;
    const net = snapshot ? ranked.reduce((total, row) => total + row.weight, 0) : 0;
    const cashRatio = snapshot ? Math.max(0, 1 - net) : 0;
    const barMax = Math.max(...ranked.map(row => Math.abs(row.weight)), cashRatio, 0);
    const tone: Tone =
      instance.health === "degraded"
        ? "warn"
        : !instance.enabled
          ? "idle"
          : state === "valid" || state === "zero"
            ? "ok"
            : state === "expired"
              ? "warn"
              : "idle";
    return {
      instanceId: instance.instance_id,
      name: instance.strategy_name || instance.strategy_id,
      enabled: instance.enabled,
      health: instance.health,
      state: instance.enabled ? targetStateTag(state) : { label: "已停用", color: "gray" },
      tone,
      holdings: ranked.slice(0, HOLDING_LIMIT).map(row => ({
        id: row.target.instrument_id,
        weight: percent(row.target.target_weight, 1),
        short: row.weight < 0,
        ratio: barMax > 0 ? Math.abs(row.weight) / barMax : 0
      })),
      more: Math.max(0, ranked.length - HOLDING_LIMIT),
      holdingCount: instance.target_count ?? 0,
      holdingsLoaded: Boolean(snapshot),
      gross,
      cash: snapshot && instance.enabled ? { text: percent(cashRatio, 1), ratio: barMax > 0 ? cashRatio / barMax : 0 } : null,
      lastBar: relativeMs(toInstantMs(instance.last_bar_end_time), nowMs, zone),
      lastBarTitle: toInstantMs(instance.last_bar_end_time) === null ? "" : formatInstant(instance.last_bar_end_time, zone),
      link: detailLink(instance.instance_id)
    };
  });
}

export interface AttentionItem {
  key: string;
  tone: "warn" | "bad";
  source: string;
  title: string;
  detail: string;
  when: string;
  /** when 的完整时间（悬停用） */
  whenTitle?: string;
  target: HomeTarget;
  /** 告警对象所在的空间：和当前空间不同时，点开前先切过去（例如别的空间的数据集告警）。 */
  spaceId?: string;
}

/**
 * 待处理：只由 Monitor 的当前告警与策略待办组成，严重的在前。
 * 数据落后、因子滞后、主机占用高等由 Monitor 判断并出告警，首页不另立口径。
 */
export function attentionItems(input: {
  alerts: HealthAlert[];
  strategy: { instances: StrategyInstance[] };
  nowMs: number;
  alertTarget: (alert: HealthAlert) => string;
  /** 告警所属空间的显示名；属于当前空间或不属于任何空间时返回空串，不加前缀。 */
  spaceLabel?: (spaceId: string) => string;
}): AttentionItem[] {
  const items: AttentionItem[] = input.alerts.map(alert => {
    const space = alert.object?.space_id ? input.spaceLabel?.(alert.object.space_id) || "" : "";
    const title = alert.title || alert.id || "告警";
    return {
      key: `alert-${alert.id || alert.title}`,
      tone: severityTone(alert.severity) === "warn" ? "warn" : "bad",
      source: "监控",
      title: space ? `${space} · ${title}` : title,
      detail: alert.reason || "",
      when: relativeTime(alert.triggered_at, input.nowMs),
      whenTitle: fullTime(alert.triggered_at),
      target: input.alertTarget(alert),
      ...(alert.object?.space_id ? { spaceId: alert.object.space_id } : {})
    };
  });
  for (const item of pendingItems({ ...input.strategy, nowMs: input.nowMs })) {
    items.push({
      key: `strategy-${item.kind}-${item.instanceId}`,
      tone: item.kind === "degraded" ? "bad" : "warn",
      source: "策略",
      title: item.title,
      detail: item.text,
      when: "",
      target: item.target
    });
  }
  return items.sort((a, b) => (a.tone === b.tone ? 0 : a.tone === "bad" ? -1 : 1));
}

export interface HostRow {
  key: string;
  name: string;
  tone: Tone;
  /** 需要关注（异常、需关注、未知），按 classify 判断 */
  attention: boolean;
  cpu: string;
  memory: string;
  disk: string;
  path: string;
}

function percentText(value: number | undefined, available: boolean | undefined) {
  return available && typeof value === "number" && Number.isFinite(value) ? `${Math.round(value)}%` : "—";
}

/** 主机：状态只取 Monitor 的 status；资源超限由主机类告警报出、进“待处理”，这里不另标色。 */
export function hostRows(hosts: HealthHost[]): HostRow[] {
  return hosts.map(host => ({
    key: host.host_id || "",
    name: host.hostname || host.host_id || "",
    tone: classify(host.status).tone,
    attention: classify(host.status).attention,
    cpu: percentText(host.cpu_percent, host.cpu_available),
    memory: percentText(host.memory_percent, host.memory_available),
    disk: percentText(host.disk_percent, host.disk_available),
    path: opsHostsPath({ tab: "monitor", hostId: host.host_id || undefined })
  }));
}

export interface ActivityRow {
  key: string;
  when: string;
  /** when 的完整时间（悬停用） */
  whenTitle: string;
  category: string;
  title: string;
  tone: Tone;
}

/** 标的变更里“新增 0 个、移除 0 个”的事件没有信息量，首页不展示。 */
function isNoChange(row: LogRow): boolean {
  return row.event === "collector_subject_change" && /新增 0 个、移除 0 个/.test(row.message || "");
}

/** 事件内容压短：生效时间去掉年份，“，将于 2026-10-13 09:00 生效”写成“，10-13 09:00 生效”。 */
function compactTitle(title: string): string {
  return title.replace(/，将于 \d{4}-(\d{2}-\d{2} \d{2}:\d{2}) 生效/, "，$1 生效");
}

/** 把日志中心的关键事件排成首页“最近动态”的行。zone 是当前空间的时区。 */
export function activityRows(rows: LogRow[], nowMs: number, zone: string): ActivityRow[] {
  return rows
    .filter(row => !isNoChange(row))
    .map((row, index) => ({
      key: row.cursor || String(index),
      when: marketTime(toInstantMs(row.logged_at), zone, nowMs),
      whenTitle: formatInstant(row.logged_at, zone),
      category: keyEventLabel(row.event),
      title: compactTitle(row.message || ""),
      tone: row.level === "error" || row.level === "fatal" ? "bad" : row.level === "warn" ? "warn" : "idle"
    }));
}

/**
 * 只保留属于某个空间的数据链路：首页的数据新鲜度按当前空间看，告警和主机看全部空间。
 * 不属于任何空间的条目照旧保留（以前按空间读概览时，后端也会一并返回它们）。
 */
export function scopeOverviewToSpace(overview: HealthOverview | undefined, spaceId: string): HealthOverview | undefined {
  if (!overview) return overview;
  return {
    ...overview,
    pipeline: (overview.pipeline || []).map(stage => ({
      ...stage,
      datasets: (stage.datasets || []).filter(item => !item.space_id || item.space_id === spaceId)
    }))
  };
}

/** 运行阶段的中文名。 */
const PHASE_LABELS: Record<string, string> = {
  unknown: "状态未知",
  running: "运行中",
  paused: "已暂停",
  partially_paused: "部分暂停",
  resuming: "恢复中"
};

export interface SystemStage {
  /** 圆点颜色：红（有模块未就绪或停止上报）、青（恢复追赶）、橙（暂停）、黄（有实例试运行）、绿（运行）、灰。 */
  color: LifecycleColor;
  /** 形如「运行中」「运行中 · 2 个实例试运行」「已暂停」。 */
  label: string;
  /** 受影响的模块与原因，最多显示 3 条，其余折叠为一条“另有 N 项”。 */
  issues: string[];
}

/**
 * 首页的系统状态：健康面与运行阶段来自 Monitor 汇总的各模块状态；“试运行”只看策略实例的确认列与启用状态
 * （挂了账户、还没确认实盘的启用实例），不读任何阶段。没有模块上报生命周期状态时返回 undefined（不显示）。
 */
export function systemStage(
  overview?: HealthOverview,
  instances: Pick<StrategyInstance, "enabled" | "logical_account_id" | "confirmed_at">[] = []
): SystemStage | undefined {
  const system = overview?.system;
  if (!system || !system.phase) return undefined;
  let label = PHASE_LABELS[system.phase] || system.phase;
  let color: LifecycleColor = system.color || "gray";
  const trial = instances.filter(isTrialInstance).length;
  if (system.health === "attention") label = `${label} · ${attentionLabel(system)}`;
  else if (system.phase === "resuming") {
    // 恢复追赶：显示「追平几个、共几个」，全部追平后提示待放行。
    const total = system.resuming_modules || 0;
    const caught = system.caught_up_modules || 0;
    label += total > 0 && caught >= total ? " · 已追平，待放行" : ` · 追赶 ${caught}/${total} 个模块`;
  } else if (system.phase === "running" && trial > 0) {
    label += ` · ${trial} 个实例试运行`;
    color = "yellow";
  }
  const all = [...(system.issues || []), ...(system.phase === "resuming" ? system.catchup_notes || [] : [])];
  const issues = all.slice(0, 3);
  if (all.length > 3) issues.push(`另有 ${all.length - 3} 项`);
  return { color, label, issues };
}

/** 健康面需要处理时的说明：未就绪与停止上报都来自各模块的上报。 */
function attentionLabel(system: NonNullable<HealthOverview["system"]>): string {
  const notReady = system.not_ready_modules || 0;
  const silent = system.silent_modules || 0;
  if (notReady && silent) return "有模块未就绪或停止上报";
  return silent ? "有模块停止上报" : "有模块未就绪";
}

/** 磁贴里固定显示的条数，其余折叠为“另有 N 项”。 */
export const TILE_LIMITS = { attention: 5, freshness: 4, factors: 3, hosts: 3, activity: 6 } as const;

export function fold<T>(items: T[], limit: number): { shown: T[]; hidden: number } {
  return { shown: items.slice(0, limit), hidden: Math.max(0, items.length - limit) };
}

/** 落后量的写法：0 为“已追平”，否则“落后 X”。 */
function behindText(seconds: number): string {
  return seconds === 0 ? "已追平" : `落后 ${durationText(seconds)}`;
}

interface FactCandidate {
  tone: Tone;
  atMs: number;
  /** 落后的已收盘 K 线时长（秒），没有这个概念的写 0。 */
  behind: number;
}

/** 选出指标卡要展示的那一行：状态最差的优先，同样差时落后最多的优先；都正常则取时间最新的。 */
function pickFact(candidates: FactCandidate[]): FactCandidate | undefined {
  return [...candidates].sort(
    (a, b) => FRESHNESS_RANK[a.tone] - FRESHNESS_RANK[b.tone] || b.behind - a.behind || b.atMs - a.atMs
  )[0];
}

function factorFact(factors: FactorRow[]): FactCandidate | undefined {
  return pickFact(
    factors
      .filter(row => row.behindSeconds !== null && row.periodEndMs !== null)
      .map(row => ({ tone: row.tone, atMs: row.periodEndMs as number, behind: row.behindSeconds as number }))
  );
}

function dataFact(freshness: FreshnessRow[]): FactCandidate | undefined {
  return pickFact(
    freshness
      .filter(row => row.tone !== "idle" && row.closeMs !== null)
      .map(row => ({ tone: row.tone, atMs: row.closeMs as number, behind: row.seconds ?? 0 }))
  );
}

/** 指标卡里的时间：写最近一根已收盘 K 线的收盘时间，精确到秒；由人对照当前时间判断是否异常，异常的换色。 */
function closeClock(fact: FactCandidate | undefined, nowMs: number, zone: string): string {
  return fact ? marketTime(fact.atMs, zone, nowMs, { seconds: true }) : "—";
}

export interface KpiCard {
  key: string;
  label: string;
  icon: string;
  tone: Tone;
  value: string;
  unit: string;
  note: string;
  /** 鼠标悬停时说明说明文字里时间的口径。 */
  hint?: string;
  target: HomeTarget;
}

/** 四张指标卡：策略目标、组合权益（调用方给）、数据、当前告警；每张卡一个数字、一句说明。 */
export function kpiCards(input: {
  strategies: StrategyRow[];
  strategyLoaded: boolean;
  equity: KpiCard;
  factors: FactorRow[];
  factorLoaded: boolean;
  freshness: FreshnessRow[];
  /** 当前告警；还没读到或监控不可用时为 undefined。 */
  alerts: HealthAlert[] | undefined;
  monitorError: string;
  nowMs: number;
  /** 当前空间的时区：收盘时间按它显示 */
  zone: string;
}): KpiCard[] {
  const enabled = input.strategies.filter(row => row.enabled);
  const valid = enabled.filter(row => row.tone === "ok").length;
  const holdings = enabled.reduce((total, row) => total + row.holdingCount, 0);
  const only = enabled.length === 1 ? enabled[0] : undefined;
  const alerts = input.monitorError ? undefined : input.alerts;
  return [
    {
      key: "strategy",
      label: "策略目标",
      icon: "icon-compass",
      tone: !input.strategyLoaded || !enabled.length ? "idle" : valid === enabled.length ? "ok" : "warn",
      value: input.strategyLoaded ? String(valid) : "—",
      unit: input.strategyLoaded ? ` / ${enabled.length} 有效` : "",
      note: !input.strategyLoaded
        ? "读取中"
        : !enabled.length
          ? "没有运行中的实例"
          : `${holdings} 个标的${only && only.gross !== null ? ` · ${Math.round(only.gross * 100)}% 仓位` : ""}`,
      target: instancesLink()
    },
    input.equity,
    dataCard(input),
    {
      key: "alerts",
      label: "当前告警",
      icon: "icon-notification",
      // 和页面顶部的结论一样按最高级别取色：只有警告时是橙色
      tone: !alerts?.length ? "idle" : alerts.some(alert => severityTone(alert.severity) === "bad") ? "bad" : "warn",
      value: alerts ? String(alerts.length) : "—",
      unit: "",
      note: input.monitorError ? "监控数据暂不可用" : "组件、数据与主机",
      target: opsMonitorPath()
    }
  ];
}

/** 数据卡：数据链路有几条正常，连同因子计算任务一起说有没有要关注的；明细在下面两个磁贴。 */
function dataCard(input: {
  factors: FactorRow[];
  factorLoaded: boolean;
  freshness: FreshnessRow[];
  monitorError: string;
  nowMs: number;
  zone: string;
}): KpiCard {
  // 分母和监控页一样只去掉已停用、不检查的；未知计入分母并算需关注
  const observed = input.freshness.filter(row => !row.inactive);
  const stale = observed.filter(row => row.attention).length;
  const factorBad = input.factors.filter(row => row.tone === "warn" || row.tone === "bad").length;
  const monitorDown = Boolean(input.monitorError);
  const known = !monitorDown && observed.length > 0;
  const issues = [stale ? `${stale} 条链路` : "", factorBad ? `${factorBad} 个计算任务` : ""].filter(Boolean);
  // 有问题时写最重的那一项的收盘时间，数据链路优先
  const fact = (stale || !factorBad ? dataFact(input.freshness) : undefined) ?? factorFact(input.factors);
  const closed = `收盘 ${closeClock(fact, input.nowMs, input.zone)}`;
  return {
    key: "data",
    label: "数据",
    icon: "icon-storage",
    tone: issues.length ? "warn" : known ? "ok" : "idle",
    value: known ? String(observed.filter(row => row.tone === "ok").length) : "—",
    unit: known ? ` / ${observed.length} 正常` : "",
    note: issues.length
      ? `${issues.join("、")}需关注 · ${closed}`
      : monitorDown
        ? "监控数据暂不可用"
        : !known
          ? "暂无数据链路观测"
          : `${input.factorLoaded ? `${input.factors.length} 个计算任务 · ` : ""}${closed}`,
    hint: "收盘是数据已写到的最近一根 K 线的收盘时间；有落后的时是落后最多的那一个",
    target: !stale && factorBad ? factorTasksPath({ tab: "results" }) : collectorTasksPath({ tab: "results" })
  };
}
