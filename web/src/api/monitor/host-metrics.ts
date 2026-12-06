import { call } from "@/api/http";
import { monitorApi, type HealthHost } from "@/api/monitor";

export interface CPUMetrics {
  usage: number;
  usage_available: boolean;
  cores: number;
}

export interface MemoryMetrics {
  total: number;
  used: number;
  available: number;
  percent: number;
  percent_available: boolean;
}

export interface FilesystemMetrics {
  device: string;
  mountpoint: string;
  fs_type: string;
  total: number;
  used: number;
  available: number;
  percent: number;
  percent_available: boolean;
  read_only: boolean;
}

export interface DiskMetrics {
  device: string;
  read_bytes_per_second: number;
  write_bytes_per_second: number;
  read_iops: number;
  write_iops: number;
  utilization_percent: number;
  rate_available: boolean;
}

export interface NetworkSpeed {
  device: string;
  operstate: string;
  rx_speed: number;
  tx_speed: number;
  receive_errors_total: number;
  transmit_errors_total: number;
  rate_available: boolean;
}

/** 占用最高的进程之一：CPU 是占单核的百分比（340 即 3.4 个核），内存是常驻内存字节数。 */
export interface ProcessUsage {
  pid: number;
  name: string;
  cpu_percent: number;
  /** 进程在上一次采样时还不存在时没有 CPU 值。 */
  cpu_available: boolean;
  rss: number;
}

export interface HostMetrics {
  /** 上报的主机 ID（t_hosts.c_host_id），每台主机一行 */
  host_id: string;
  hostname: string;
  status: "online" | "offline" | "error";
  /** 最近一次上报的时刻（毫秒，数字字符串）。 */
  timestamp: string;
  cpu: CPUMetrics;
  memory: MemoryMetrics;
  filesystems: FilesystemMetrics[];
  disks: DiskMetrics[];
  networks: NetworkSpeed[];
  /** 最新一次采样里 CPU 与内存占用最高的进程；历史点没有这一项。 */
  processes: ProcessUsage[];
}

export interface HistoryPoint {
  /** 采样时刻（毫秒，数字字符串）。 */
  timestamp: string;
  cpu_usage: number;
  cpu_available: boolean;
  memory_percent: number;
  memory_available: boolean;
  disk_percent: number;
  disk_available: boolean;
  network_rx_speed: number;
  network_tx_speed: number;
  network_available: boolean;
}

interface HostSnapshot {
  cpu?: { logical_cores?: number; usage_percent?: number; usage_available?: boolean };
  memory?: { total_bytes?: string; used_bytes?: string; available_bytes?: string; usage_percent?: number };
  filesystems?: Array<{
    device?: string;
    mountpoint?: string;
    fs_type?: string;
    total_bytes?: string;
    used_bytes?: string;
    available_bytes?: string;
    usage_percent?: number;
    read_only?: boolean;
  }>;
  disks?: Array<{
    device?: string;
    /** 累计值：uint64 的数字字符串 */
    read_bytes_total?: string;
    write_bytes_total?: string;
    read_ops_total?: string;
    write_ops_total?: string;
    io_time_ms_total?: string;
    read_bytes_per_second?: number;
    write_bytes_per_second?: number;
    read_iops?: number;
    write_iops?: number;
    utilization_percent?: number;
    rate_available?: boolean;
  }>;
  networks?: Array<{
    device?: string;
    operstate?: string;
    /** 累计值：uint64 的数字字符串 */
    receive_bytes_total?: string;
    transmit_bytes_total?: string;
    receive_errors_total?: string;
    transmit_errors_total?: string;
    receive_dropped_total?: string;
    transmit_dropped_total?: string;
    receive_bytes_per_second?: number;
    transmit_bytes_per_second?: number;
    rate_available?: boolean;
    receive_errors_per_second?: number;
    transmit_errors_per_second?: number;
    error_rate_available?: boolean;
  }>;
  /** 各采集项这次是否成功 */
  collectors?: Array<{ collector?: string; success?: boolean; error?: string }>;
  top_processes?: Array<{
    pid?: number;
    name?: string;
    cpu_percent?: number;
    cpu_available?: boolean;
    rss_bytes?: string;
  }>;
}

interface HostAgent {
  host_id?: string;
  hostname?: string;
  boot_id?: string;
  /** 毫秒，数字字符串。 */
  last_seen_at?: string;
  snapshot?: HostSnapshot;
  reachable?: boolean;
  /** 距最近一次上报的秒数：int64 的数字字符串 */
  stale_seconds?: string;
}

interface ListHostAgentsResponse {
  agents?: HostAgent[];
}

interface HostHistoryPoint {
  host_id?: string;
  /** 毫秒，数字字符串。 */
  observed_at?: string;
  snapshot?: HostSnapshot;
}

/** 各主机最近一次上报的资源明细（主机状态与告警阈值不在这里，见 getHostHealth）。 */
export const getCurrentMetrics = () =>
  call<Record<string, never>, ListHostAgentsResponse>("monitor", "ListHostAgents", {}).then(response =>
    (response.agents ?? []).map(agent => toHostMetrics(agent))
  );

/** 主机状态、原因与告警阈值：取 Monitor 健康概览的 hosts，与首页、监控页同一份结论。 */
export const getHostHealth = (): Promise<HealthHost[]> =>
  monitorApi.getOverview({}).then(response => response.overview?.hosts ?? []);

/** 历史曲线最多取的点数：1 小时是原始的每分钟一点，更长的范围由服务端等间隔抽取。 */
const HISTORY_POINT_LIMIT = 500;

export const getHistoryMetrics = (hostID: string, duration = "1h") => {
  const end = Date.now();
  const start = end - durationMilliseconds(duration);
  return call<
    { host_id: string; start_at: string; end_at: string; limit: number },
    { points?: HostHistoryPoint[]; data_gap?: boolean }
  >("monitor", "QueryHostMetricHistory", {
    host_id: hostID,
    start_at: String(start),
    end_at: String(end),
    // 服务端在所选范围内等间隔抽取最多这么多点，曲线总是覆盖整段时间。
    limit: HISTORY_POINT_LIMIT
  }).then(response => ({
    history: (response.points ?? []).map(toHistoryPoint),
    data_gap: response.data_gap === true
  }));
};

export const toHostMetrics = (agent: HostAgent): HostMetrics => {
  const snapshot = agent.snapshot ?? {};
  const cpu = snapshot.cpu ?? {};
  const memory = snapshot.memory ?? {};
  return {
    host_id: agent.host_id ?? "",
    hostname: agent.hostname ?? "",
    // 在线状态直接取后端按停报时限（3 分钟）判出的 reachable，不用浏览器时钟重算。
    status: agent.reachable === true ? "online" : "offline",
    timestamp: agent.last_seen_at ?? "",
    cpu: {
      usage: cpu.usage_percent ?? 0,
      usage_available: cpu.usage_available === true,
      cores: cpu.logical_cores ?? 0
    },
    memory: {
      total: toNumber(memory.total_bytes),
      used: toNumber(memory.used_bytes),
      available: toNumber(memory.available_bytes),
      percent: memory.usage_percent ?? 0,
      percent_available: memoryUsageAvailable(toNumber(memory.total_bytes), snapshot.memory !== undefined)
    },
    filesystems: (snapshot.filesystems ?? []).map(item => ({
      device: item.device ?? "",
      mountpoint: item.mountpoint ?? "",
      fs_type: item.fs_type ?? "",
      total: toNumber(item.total_bytes),
      used: toNumber(item.used_bytes),
      available: toNumber(item.available_bytes),
      percent: item.usage_percent ?? 0,
      percent_available: filesystemUsageAvailable(item.device, item.mountpoint, toNumber(item.total_bytes)),
      read_only: item.read_only === true
    })),
    disks: (snapshot.disks ?? []).map(item => ({
      device: item.device ?? "",
      read_bytes_per_second: item.read_bytes_per_second ?? 0,
      write_bytes_per_second: item.write_bytes_per_second ?? 0,
      read_iops: item.read_iops ?? 0,
      write_iops: item.write_iops ?? 0,
      utilization_percent: item.utilization_percent ?? 0,
      rate_available: item.rate_available === true
    })),
    networks: (snapshot.networks ?? []).map(item => ({
      device: item.device ?? "",
      operstate: item.operstate ?? "unknown",
      rx_speed: item.receive_bytes_per_second ?? 0,
      tx_speed: item.transmit_bytes_per_second ?? 0,
      receive_errors_total: toNumber(item.receive_errors_total),
      transmit_errors_total: toNumber(item.transmit_errors_total),
      rate_available: item.rate_available === true
    })),
    processes: (snapshot.top_processes ?? []).map(item => ({
      pid: item.pid ?? 0,
      name: item.name ?? "",
      cpu_percent: item.cpu_percent ?? 0,
      cpu_available: item.cpu_available === true,
      rss: toNumber(item.rss_bytes)
    }))
  };
};

const toHistoryPoint = (point: HostHistoryPoint): HistoryPoint => {
  const metric = toHostMetrics({ host_id: point.host_id, snapshot: point.snapshot, last_seen_at: point.observed_at });
  const filesystemUsage = maxAvailableFilesystemUsage(metric.filesystems);
  const networkRate = aggregateNetworkRate(metric.networks);
  return {
    timestamp: point.observed_at ?? "",
    cpu_usage: metric.cpu.usage,
    cpu_available: metric.cpu.usage_available,
    memory_percent: metric.memory.percent,
    memory_available: metric.memory.percent_available,
    disk_percent: filesystemUsage ?? 0,
    disk_available: filesystemUsage !== null,
    network_rx_speed: networkRate?.rx ?? 0,
    network_tx_speed: networkRate?.tx ?? 0,
    network_available: networkRate !== null
  };
};

export const maxAvailableFilesystemUsage = (items: Array<{ percent: number; percent_available: boolean }>): number | null => {
  const values = items.filter(item => item.percent_available).map(item => item.percent);
  return values.length ? Math.max(...values) : null;
};

export const aggregateNetworkRate = (
  items: Array<{ rx_speed: number; tx_speed: number; rate_available: boolean }>
): { rx: number; tx: number } | null => {
  const available = items.filter(item => item.rate_available);
  if (!available.length) return null;
  return available.reduce((sum, item) => ({ rx: sum.rx + item.rx_speed, tx: sum.tx + item.tx_speed }), { rx: 0, tx: 0 });
};

/** 内存总量为 0 的快照没有可用的使用率。 */
export const memoryUsageAvailable = (totalBytes: number | undefined, metricPresent: boolean): boolean =>
  metricPresent && (totalBytes ?? 0) > 0;

const filesystemUsageAvailable = (device: string | undefined, mountpoint: string | undefined, totalBytes: number | undefined) =>
  Boolean(device || mountpoint || (totalBytes ?? 0) > 0);

const toNumber = (value?: string) => {
  const number = Number(value ?? 0);
  return Number.isFinite(number) ? number : 0;
};

const durationMilliseconds = (value: string) => {
  const match = /^(\d+)([hdm])$/.exec(value);
  if (!match) return 60 * 60 * 1000;
  return Number(match[1]) * ({ m: 60_000, h: 3_600_000, d: 86_400_000 } as Record<string, number>)[match[2]];
};
