import { describe, expect, it, vi } from "vitest";
import { call } from "@/api/http";
import { formatBytes } from "@/utils/bytes";
import {
  aggregateNetworkRate,
  getCurrentMetrics,
  getHostHealth,
  maxAvailableFilesystemUsage,
  memoryUsageAvailable,
  toHostMetrics
} from "./host-metrics";

vi.mock("@/api/http", () => ({
  call: vi.fn()
}));

describe("host monitor wire conversion", () => {
  it("converts protobuf JSON uint64 strings into numeric metrics", () => {
    const metrics = toHostMetrics({
      host_id: "control",
      last_seen_at: String(Date.now()),
      reachable: true,
      snapshot: {
        memory: {
          total_bytes: "8589934592",
          used_bytes: "4294967296",
          available_bytes: "4294967296",
          usage_percent: 50
        },
        filesystems: [
          {
            device: "/dev/vda2",
            mountpoint: "/",
            fs_type: "ext4",
            total_bytes: "107374182400",
            used_bytes: "53687091200",
            available_bytes: "53687091200",
            usage_percent: 50
          }
        ],
        networks: [
          {
            device: "eth0",
            receive_errors_total: "2",
            transmit_errors_total: "3"
          }
        ],
        top_processes: [
          { pid: 11, name: "moox-storage-primary", cpu_percent: 340.4, cpu_available: true, rss_bytes: "5368709120" },
          { pid: 12, name: "fresh", rss_bytes: "1048576" }
        ]
      }
    } as any);

    expect(metrics.processes).toEqual([
      { pid: 11, name: "moox-storage-primary", cpu_percent: 340.4, cpu_available: true, rss: 5368709120 },
      { pid: 12, name: "fresh", cpu_percent: 0, cpu_available: false, rss: 1048576 }
    ]);

    expect(metrics.memory.total).toBe(8589934592);
    expect(metrics.memory.percent_available).toBe(true);
    expect(metrics.filesystems[0].total).toBe(107374182400);
    expect(metrics.filesystems[0].percent_available).toBe(true);
    expect(metrics.networks[0].receive_errors_total + metrics.networks[0].transmit_errors_total).toBe(5);
    expect(formatBytes(metrics.memory.total)).toBe("8 GB");
  });
});

describe("host monitor identity mapping", () => {
  it("keeps the registered host id and never fakes an address", () => {
    const metrics = toHostMetrics({ host_id: "control", hostname: "VM-0-1" });
    expect(metrics).toMatchObject({ host_id: "control", hostname: "VM-0-1", status: "offline" });
    expect(metrics).not.toHaveProperty("address");
  });

  it("uses backend reachable flag instead of browser clock for online status", () => {
    // 上报时间已超过 60 秒但后端判 reachable 为真时，应显示在线。
    const staleByOldClock = String(Date.now() - 120_000);
    expect(toHostMetrics({ host_id: "control", last_seen_at: staleByOldClock, reachable: true }).status).toBe("online");
    // 上报时间是刚刚但后端判 reachable 为假时，应显示离线。
    expect(toHostMetrics({ host_id: "control", last_seen_at: String(Date.now()), reachable: false }).status).toBe("offline");
  });

  it("reads metrics from ListHostAgents and host status from the health overview", async () => {
    vi.mocked(call).mockResolvedValueOnce({ agents: [{ host_id: "control", hostname: "VM-0-1", reachable: true }] });
    const metrics = await getCurrentMetrics();
    expect(metrics).toHaveLength(1);
    expect(metrics[0].status).toBe("online");
    vi.mocked(call).mockResolvedValueOnce({
      overview: { hosts: [{ host_id: "control", status: "degraded", cpu_threshold: 80 }] }
    });
    expect(await getHostHealth()).toEqual([{ host_id: "control", status: "degraded", cpu_threshold: 80 }]);
    expect(vi.mocked(call)).toHaveBeenLastCalledWith("monitor", "GetHealthOverview", {});
  });
});

describe("host monitor metric mapping", () => {
  it("keeps 0% filesystem and memory usage available when total is valid", () => {
    expect(maxAvailableFilesystemUsage([{ percent: 0, percent_available: true }])).toBe(0);
    expect(memoryUsageAvailable(1024, true)).toBe(true);
    expect(memoryUsageAvailable(0, true)).toBe(false);
    expect(memoryUsageAvailable(1024, false)).toBe(false);
  });

  it("aggregates network rates across available interfaces only", () => {
    expect(
      aggregateNetworkRate([
        { rx_speed: 10, tx_speed: 5, rate_available: true },
        { rx_speed: 7, tx_speed: 3, rate_available: true },
        { rx_speed: 99, tx_speed: 99, rate_available: false }
      ])
    ).toEqual({ rx: 17, tx: 8 });
    expect(aggregateNetworkRate([{ rx_speed: 1, tx_speed: 2, rate_available: false }])).toBeNull();
  });
});
