import { describe, expect, it } from "vitest";
import type { HealthOverview } from "@/api/monitor";
import { freshnessRows, hostRows, kpiCards } from "@/views/home/home-model";
import { buildHostMonitorRows } from "@/views/ops/host-workbench/host-monitor-mapping";
import { classify, toneOf } from "./health-display";
import { layerSummaries } from "./monitor-model";

const NOW = Date.parse("2026-10-16T10:00:00Z");
const STATUSES = ["healthy", "degraded", "down", "unknown", "", "disabled", "unchecked"];

// 同一组状态（含未知、已停用、不检查）：监控页、首页、主机工作台的“需关注”与分母必须一致，都按 classify 算。
const overview: HealthOverview = {
  pipeline: [
    {
      name: "存储",
      datasets: STATUSES.map((status, index) => ({
        producer: "storage",
        space_id: "crypto",
        dataset_id: `d${index}`,
        frequency: "1m",
        status
      }))
    }
  ],
  hosts: STATUSES.map((status, index) => ({ host_id: `h${index}`, status }))
};

describe("health classification is the same everywhere", () => {
  it("counts unknown as attention and leaves disabled and unchecked out", () => {
    expect(STATUSES.map(status => classify(status).attention)).toEqual([false, true, true, true, true, false, false]);
    expect(STATUSES.map(status => classify(status).inactive)).toEqual([false, false, false, false, false, true, true]);
    expect(STATUSES.map(toneOf)).toEqual(STATUSES.map(status => classify(status).tone));
  });

  it("gives the same attention count and denominator on the monitor page, the home page and the host workbench", () => {
    const layers = layerSummaries(overview);
    const pipeline = layers.find(layer => layer.key === "pipeline")!;
    const hostsLayer = layers.find(layer => layer.key === "hosts")!;
    expect(pipeline.attention).toBe(4);
    expect(pipeline.total - pipeline.inactive).toBe(5);

    // 首页：数据新鲜度卡的分母与需关注数，以及折叠磁贴只列需关注的行
    const freshness = freshnessRows(overview, NOW);
    const card = kpiCards({
      strategies: [],
      strategyLoaded: true,
      factors: [],
      factorLoaded: true,
      freshness,
      alertCount: 0,
      monitorError: "",
      nowMs: NOW,
      zone: "UTC"
    }).find(item => item.key === "freshness")!;
    expect(card.unit).toBe(` / ${pipeline.total - pipeline.inactive} 正常`);
    expect(card.note).toContain(`${pipeline.attention} 条需关注`);
    expect(freshness.filter(row => row.attention)).toHaveLength(pipeline.attention);
    expect(hostRows(overview.hosts || []).filter(row => row.attention)).toHaveLength(hostsLayer.attention);

    // 主机工作台：按登记主机一行，状态取同一份 HealthHost
    const registered = (overview.hosts || []).map(host => ({ host_id: host.host_id || "" }) as never);
    const workbench = buildHostMonitorRows(registered, [], overview.hosts);
    expect(workbench.filter(row => row.attention)).toHaveLength(hostsLayer.attention);
  });
});
