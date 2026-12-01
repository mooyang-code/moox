/**
 * Monitor 接口的类型。墙钟时刻（*_at、*_since、since 等）都是 int64 毫秒，网关 JSON 里是十进制数字字符串，
 * 页面只经 formatInstant / marketTime 显示、经 toInstantMs 取数；0 表示没有。
 * 例外：HealthDataset 的 input_watermark_at、output_watermark_at、expected_bar_at 是 K 线 data_time（开盘时间）的 RFC3339 文本。
 */
export type HealthStatus = "healthy" | "degraded" | "down" | "unknown" | "disabled" | "unchecked";
export interface HealthSignal {
  status?: HealthStatus;
  reason?: string;
  raw_error?: string;
  checked_at?: string;
}
export interface HealthReporter {
  instance_id?: string;
  boot_id?: string;
  version?: string;
  status?: HealthStatus;
  last_reported_at?: string;
}
export interface HealthComponent {
  host_id?: string;
  component_id?: string;
  name?: string;
  status?: HealthStatus;
  reason?: string;
  /** 组件健康只看上报：上报是否新鲜。 */
  reporter?: HealthSignal;
  instances?: HealthReporter[];
  status_since?: string;
  /** 模块自己的生命周期状态；模块没有生命周期接口或已停止上报时没有这一项。 */
  lifecycle?: HealthLifecycle;
  /** 最近一次上报的就绪判断：ready、not_ready，空表示上报里没有；not_ready_reason 是未就绪的原因。 */
  readiness?: "" | "ready" | "not_ready";
  not_ready_reason?: string;
}
/** 模块的生命周期状态：运行、暂停、恢复追赶。 */
export type LifecycleStage = "running" | "paused" | "resuming";
/** 首页圆点的颜色。 */
export type LifecycleColor = "gray" | "red" | "yellow" | "green" | "orange" | "cyan";
/** 暂停类型：手动（只有用户恢复）、系统（系统级暂停带下来的）。 */
export type PauseKind = "manual" | "system";
/** 暂停详情。 */
export interface HealthPause {
  kind?: PauseKind;
  reason?: string;
  by?: string;
  since?: string;
}
/** 恢复追赶进度：暂停期间缺失的数据补采、增量进入，追平后才放行。 */
export interface HealthCatchup {
  since?: string;
  done?: number | string;
  total?: number | string;
  caught_up?: boolean;
  /** 被谁阻塞（例如某个任务、上游模块尚未追平）。 */
  blocked_by?: string;
  /** 暂停区间里确认无法补采的周期数。 */
  unfillable?: number;
  message?: string;
}
/** 模块上报的模块级生命周期状态。 */
export interface HealthLifecycle {
  stage?: LifecycleStage;
  reason?: string;
  /** 暂停详情（暂停或恢复追赶中）与恢复追赶进度。 */
  pause?: HealthPause;
  catchup?: HealthCatchup;
}
/** 系统状态：健康面（有生命周期的模块是否都在上报、都已就绪）与运行阶段（只由用户命令推进）。 */
export interface HealthSystem {
  health?: "healthy" | "attention";
  phase?: "unknown" | "running" | "paused" | "partially_paused" | "resuming";
  color?: LifecycleColor;
  /** 受影响的模块与原因，形如「策略：系统暂停：切换行情源」。 */
  issues?: string[];
  module_count?: number;
  /** 暂停的模块按类型计数，最早的暂停时刻（毫秒）。 */
  pause_kinds?: Partial<Record<PauseKind, number>>;
  paused_since?: string;
  /** 恢复追赶中的模块数与其中已追平（待放行）的模块数，以及各模块的进度文字。 */
  resuming_modules?: number;
  caught_up_modules?: number;
  catchup_notes?: string[];
  /** 带生命周期的模块里上报了未就绪的个数、停止上报（或从未上报）的个数。 */
  not_ready_modules?: number;
  silent_modules?: number;
}
export interface HealthObject {
  type?: "component" | "dataset" | "host" | "business";
  host_id?: string;
  component_id?: string;
  dataset_id?: string;
  frequency?: string;
  kind?: string;
  space_id?: string;
  producer?: string;
  /** 关注项检查（kind 为 attention，检查 ID 形如 attention:<服务名>:<种类>）的种类，例如 delist_readonly_key_missing；服务名在 component_id。 */
  attention_kind?: string;
}
/** critical：服务不可用、数据中断、主机失联或网关异常；warning：资源超阈值、指标上报中断等风险。 */
export type AlertSeverity = "critical" | "warning";
export interface HealthAlert {
  id?: string;
  severity?: AlertSeverity;
  object?: HealthObject;
  title?: string;
  reason?: string;
  raw_error?: string;
  triggered_at?: string;
  last_checked_at?: string;
  /** 最近一次检查已通过，正在等待连续成功确认恢复。 */
  recovering?: boolean;
  /** 数据集告警对应的数据集事实。 */
  dataset?: HealthDataset;
  /** 主机 CPU、内存告警最近一次触发或提醒时占用最高的进程；其他告警没有。 */
  processes?: AlertProcess[];
}
/** 告警事件里记下的一个进程：进程事后退出或被杀掉，仍能查到当时是谁占的。 */
export interface AlertProcess {
  pid?: number;
  name?: string;
  /** 按单核计（两个核跑满是 200）；cpu_available 不为 true 表示当时没有取到。 */
  cpu_percent?: number;
  cpu_available?: boolean;
  /** uint64，JSON 里可能是字符串。 */
  rss_bytes?: number | string;
}
/** 一次告警经过：触发到恢复为一条。 */
export interface AlertIncident {
  id?: string;
  severity?: AlertSeverity;
  object?: HealthObject;
  title?: string;
  reason?: string;
  /** 触发早于窗口且找不到触发记录时为空。 */
  triggered_at?: string;
  /** 为空表示没有恢复记录。 */
  resolved_at?: string;
  /** 仍在告警；没有恢复记录且不在告警说明告警已撤销（检查停用或删除）。 */
  active?: boolean;
  reminder_count?: number;
  notify_failed?: boolean;
  /** 主机 CPU、内存告警触发时占用最高的进程；其他告警、或找不到触发记录时没有。 */
  processes?: AlertProcess[];
}
export interface HealthDataset {
  producer?: string;
  space_id?: string;
  dataset_id?: string;
  frequency?: string;
  status?: HealthStatus;
  reason?: string;
  raw_error?: string;
  /** 输入、输出水位：data_time（开盘时间）的 RFC3339 文本，不是毫秒。 */
  input_watermark_at?: string;
  output_watermark_at?: string;
  /** 最近成功、最近运行、最近上报的时刻（毫秒）。 */
  last_success_at?: string;
  last_run_at?: string;
  last_reported_at?: string;
  /** 生产者上报的展示名称（例如策略实例名）；为空时按 Storage 名称或数据集 ID 展示。 */
  display_name?: string;
  /** 最新一根 K 线（output_watermark_at 是它的开盘时间）按交易日历的收线时刻与生产者写完它的时刻（都是毫秒）。 */
  latest_bar_close_at?: string;
  arrived_at?: string;
  /** 到达 − 收线，在到达那一刻定值；delay_known 为 false 表示生产者没上报到达时间。 */
  delay_seconds?: number | string;
  delay_known?: boolean;
  /** 此刻应已收线却还没到的根数，其中最早一根的收线时刻（应到时间，毫秒），以及它已晚多久（当前时间 − 应到时间）。 */
  waiting_bars?: number;
  waiting_since?: string;
  overdue_seconds?: number | string;
  /** 应到的那根已由生产者的上报确认迟到（上报那一刻已晚超过允许迟到仍没有），数据集据此判为过期。 */
  late_confirmed?: boolean;
  /** 允许迟到的秒数：生产者的上报确认超过它仍未到时判为过期；已到的根延迟超过它只标为迟到。 */
  lateness_limit_seconds?: number | string;
  /** 无法按交易日历判断的原因，例如“日历未覆盖”“周期对齐未确认”。 */
  clock_issue?: string;
  /** 预期 K 线：此刻应已收线的最新一根的开盘时间（data_time 文本，与 output_watermark_at 同一口径，相同即已到）与收线时刻（毫秒）。 */
  expected_bar_at?: string;
  expected_bar_close_at?: string;
  /** 市场时区（IANA 名称）：加密货币 UTC，A 股 Asia/Shanghai；K 线时间按它显示并标注时区。 */
  timezone?: string;
}
export interface HealthPipelineStage {
  id?: string;
  name?: string;
  status?: HealthStatus;
  datasets?: HealthDataset[];
}
export interface HealthBusinessCheck {
  check_id?: string;
  /** 检查名称，与推送标题一致；由指标推导的检查没有名称。 */
  name?: string;
  kind?: string;
  module?: string;
  space_id?: string;
  status?: HealthStatus;
  reason?: string;
  raw_error?: string;
  checked_at?: string;
}
export interface HealthHost {
  host_id?: string;
  hostname?: string;
  address?: string;
  status?: HealthStatus;
  reason?: string;
  cpu_percent?: number;
  memory_percent?: number;
  disk_percent?: number;
  metrics_available?: boolean;
  memory_available?: boolean;
  disk_available?: boolean;
  cpu_available?: boolean;
  last_reported_at?: string;
  /** 告警阈值（百分比）；0 或缺省表示没有对应规则。 */
  cpu_threshold?: number;
  memory_threshold?: number;
  disk_threshold?: number;
  /** 资源总量；字节数是 uint64，JSON 里可能是字符串。磁盘取使用率最高的文件系统。 */
  cpu_cores?: number;
  memory_total_bytes?: number | string;
  memory_used_bytes?: number | string;
  disk_total_bytes?: number | string;
  disk_used_bytes?: number | string;
  disk_mountpoint?: string;
}
export interface HealthCounts {
  healthy_count?: number;
  attention_count?: number;
  unknown_count?: number;
  disabled_count?: number;
  unchecked_count?: number;
}
export interface HealthSummary {
  alert_count?: number;
  healthy_count?: number;
  attention_count?: number;
  unknown_count?: number;
  unregistered_count?: number;
  components?: HealthCounts;
}
export interface HealthOverview {
  generated_at?: string;
  topology_known?: boolean;
  summary?: HealthSummary;
  alerts?: HealthAlert[];
  components?: HealthComponent[];
  pipeline?: HealthPipelineStage[];
  business_checks?: HealthBusinessCheck[];
  hosts?: HealthHost[];
  unregistered?: HealthComponent[];
  /** 概览对所有登录用户可见，只带渠道数量和平台。 */
  notification?: NotificationSummary;
  /** 最近 incident_window_hours 小时的告警经过，按触发时间倒序。 */
  incidents?: AlertIncident[];
  incident_window_hours?: number;
  /** 系统状态：由各模块上报的生命周期状态汇总；没有模块上报时没有这一项。 */
  system?: HealthSystem;
}
export interface NotificationSummary {
  channel_count?: number;
  /** 各渠道的平台（wecom / feishu），按添加顺序，可重复。 */
  channel_types?: string[];
}
/** 通知渠道用途：alert 仅故障告警、digest 仅资产日报、all 两者都收。 */
export type NotificationPurpose = "alert" | "digest" | "all";

/** 一个通知推送渠道。channel_type：wecom、feishu、dingtalk、webhook。 */
export interface NotificationChannel {
  channel_id?: string;
  channel_type?: string;
  webhook_url?: string;
  created_at?: string;
  /** 是否设置了密钥（飞书签名校验、钉钉加签或通用 Webhook 签名）；密钥本身不返回。 */
  has_secret?: boolean;
  /** 渠道用途：alert / digest / all，默认 all。 */
  purpose?: NotificationPurpose;
}

/** 一条重要日志：某个服务的 Error 及以上级别日志，或它显式标出的关键事件。 */
export interface LogRecord {
  /** 随写入递增；int64，JSON 里可能是字符串。 */
  id?: number | string;
  host_id?: string;
  component?: string;
  instance_id?: string;
  /** info（关键事件）、error、fatal 等。 */
  level?: string;
  /** 关键事件的名称；普通的错误日志为空。 */
  event?: string;
  message?: string;
  /** 打日志的代码位置（包/文件:行号）。 */
  caller?: string;
  fields?: Record<string, string>;
  /** 大于 0 表示在这条之前，同一代码位置另有这么多条日志因为太密被合并掉了。 */
  merged_count?: number | string;
  /** 日志时刻（毫秒）。 */
  logged_at?: string;
}

/** 一个小时里的重要日志条数。 */
export interface LogBucket {
  /** 这个小时的起点（毫秒）。 */
  start_at?: string;
  /** Error 及以上的条数。 */
  errors?: number;
  /** 其余的（关键事件）。 */
  events?: number;
}

/** 数据链路逐根到达历史的一个点：收线时刻（毫秒）、到达延迟、与上一条记录之间跳过的根数。 */
export interface ArrivalHistoryPoint {
  close_at?: string;
  delay_seconds?: number | string;
  skipped_bars?: number;
}
/** 链路上一个环节的一个数据集一天的到达曲线；stage 为 storage、view、factor、factor_view、strategy。 */
export interface ArrivalHistorySeries {
  stage?: string;
  producer?: string;
  dataset_id?: string;
  primary_dataset_id?: string;
  lateness_limit_seconds?: number | string;
  points?: ArrivalHistoryPoint[];
}
/** 源数据集上的一个计算任务：task_id 由结果数据集 ID 反解，name 就是结果数据集的名称。 */
export interface ArrivalTask {
  task_id?: string;
  name?: string;
  result_dataset_id?: string;
}
export interface ArrivalHistory {
  /** 市场时区（IANA 名称），day 按它切分。 */
  timezone?: string;
  day?: string;
  /** 这一天的起止时刻（毫秒，左闭右开）。 */
  start_at?: string;
  end_at?: string;
  series?: ArrivalHistorySeries[];
  /** 这个源数据集 + 周期上的全部计算任务；有多个又没选定任务时，曲线里没有因子环节，由页面选择后再查。 */
  tasks?: ArrivalTask[];
  /** 这一天早于 7 天的保留期，曲线可能不完整。 */
  retention_truncated?: boolean;
  /** 记录超过一次查询的上限，曲线只含这一天前面的部分。 */
  truncated?: boolean;
}
