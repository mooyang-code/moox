import { aggregateNetworkRate, maxAvailableFilesystemUsage, type HostMetrics } from "@/api/monitor/host-metrics";
import type { DeploymentHost } from "@/api/admin/types";
import type { HealthHost } from "@/api/monitor";
import { overThreshold, statusLabel, toneOf, type Tone } from "@/views/ops/monitor/health-display";

export type MonitorViewMode = "cards" | "master";

export interface HostMonitorRow {
  /** 登记主机 ID，也是行的唯一键 */
  key: string;
  hostId: string;
  host: DeploymentHost;
  /** 该主机最近一次上报（明细与历史曲线用）；没有上报时为空 */
  monitor?: HostMetrics;
  /** 中文名，没有登记中文名时回退为主机 ID */
  displayName: string;
  displayAddress: string;
  /** 主机状态只取 Monitor 概览的 HealthHost.status/reason（与首页、监控页同一个结论）；概览里没有这台主机时为未知。 */
  tone: Tone;
  statusText: string;
  reason: string;
  cpuUsage: number | null;
  memoryUsage: number | null;
  filesystemUsage: number | null;
  /** 占用到了 Monitor 返回的告警阈值：只给数字标色，不改变主机状态。 */
  cpuExceeded: boolean;
  memoryExceeded: boolean;
  filesystemExceeded: boolean;
  networkRate: { rx: number; tx: number } | null;
  attention: boolean;
}

/** 采集代理停报后，最后一次上报的数值不再代表当前，不显示。 */
export const metricValueAvailable = (status: string, available: boolean): boolean => status === "online" && available;

export const historyHasRenderableData = (
  points: Array<{ cpu_available: boolean; memory_available: boolean; disk_available: boolean }>
): boolean => points.some(point => point.cpu_available || point.memory_available || point.disk_available);

function metrics(monitor: HostMetrics | undefined, health: HealthHost | undefined) {
  if (!monitor) {
    return {
      cpuUsage: null,
      memoryUsage: null,
      filesystemUsage: null,
      cpuExceeded: false,
      memoryExceeded: false,
      filesystemExceeded: false,
      networkRate: null
    };
  }
  const filesystemUsage = maxAvailableFilesystemUsage(monitor.filesystems);
  const networkRate = aggregateNetworkRate(monitor.networks);
  const cpuRaw = metricValueAvailable(monitor.status, monitor.cpu.usage_available) ? monitor.cpu.usage : null;
  const memoryRaw = metricValueAvailable(monitor.status, monitor.memory.percent_available) ? monitor.memory.percent : null;
  const filesystemRaw = metricValueAvailable(monitor.status, filesystemUsage !== null) ? filesystemUsage : null;
  return {
    cpuUsage: cpuRaw !== null ? Math.round(cpuRaw) : null,
    memoryUsage: memoryRaw !== null ? Math.round(memoryRaw) : null,
    filesystemUsage: filesystemRaw !== null ? Math.round(filesystemRaw) : null,
    cpuExceeded: overThreshold(cpuRaw, health?.cpu_threshold),
    memoryExceeded: overThreshold(memoryRaw, health?.memory_threshold),
    filesystemExceeded: overThreshold(filesystemRaw, health?.disk_threshold),
    networkRate: metricValueAvailable(monitor.status, networkRate !== null) ? networkRate : null
  };
}

// 每台登记主机一行：Monitor 按主机 ID 记录上报与状态，直接按 host_id 对上。
export function buildHostMonitorRows(
  hosts: DeploymentHost[],
  monitors: HostMetrics[],
  healthHosts: HealthHost[] = []
): HostMonitorRow[] {
  const byHost = new Map(monitors.map(monitor => [monitor.host_id, monitor]));
  const healthByHost = new Map(healthHosts.map(item => [item.host_id || "", item]));
  return hosts.map(host => {
    const monitor = byHost.get(host.host_id);
    const health = healthByHost.get(host.host_id);
    const tone = toneOf(health?.status);
    return {
      key: host.host_id,
      hostId: host.host_id,
      host,
      monitor,
      displayName: host.label || host.host_id,
      displayAddress: host.address || "--",
      tone,
      statusText: statusLabel(health?.status),
      reason: health?.reason || "",
      attention: tone === "warn" || tone === "bad",
      ...metrics(monitor, health)
    };
  });
}

export function normalizeMonitorViewMode(value: string | null): MonitorViewMode {
  return value === "master" ? "master" : "cards";
}
