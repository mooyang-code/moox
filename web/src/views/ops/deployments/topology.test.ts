import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";
import type { ComponentCatalog, ComponentDeployment, DeploymentHost } from "@/api/admin/types";
import { deploymentKey, deploymentRows } from "./model";
import {
  DATA_FLOW,
  NODE_H,
  NODE_W,
  buildDataFlow,
  buildTopology,
  edgeGeometry,
  layerOf,
  neighborhood,
  type TopologyEdge
} from "./topology";

interface RawCatalogYAML {
  version: number;
  identities?: { id: string }[];
  components?: Array<{
    id: string;
    name: string;
    binary: string;
    scope: "host" | "control" | "any";
    external_program?: boolean;
    ports?: number[];
    health?: { port?: number };
    services?: Array<{
      path: string;
      port: number;
      console_name?: string;
      methods?: Array<{
        name: string;
        read_only?: boolean;
        idempotent?: boolean;
        callers?: string[];
        operators?: string[];
      }>;
    }>;
  }>;
}

const rawCatalog = parse(
  readFileSync(path.resolve(__dirname, "../../../../../packages/servicecatalog/catalog.yaml"), "utf8")
) as RawCatalogYAML;
const catalog: ComponentCatalog = {
  version: rawCatalog.version,
  identities: rawCatalog.identities || [],
  components: (rawCatalog.components || []).map(item => ({
    id: item.id,
    name: item.name,
    binary: item.binary,
    scope: item.scope,
    external_program: item.external_program,
    ports: item.ports,
    health_port: item.health?.port,
    services: (item.services || []).map(svc => ({
      path: svc.path,
      port: svc.port,
      console_name: svc.console_name,
      methods: (svc.methods || []).map(m => ({
        name: m.name,
        read_only: m.read_only,
        idempotent: m.idempotent,
        callers: [...new Set([...(m.operators ?? ["console", "moox-cli"]), ...(m.callers || [])])].sort()
      }))
    }))
  }))
};
const hosts: DeploymentHost[] = [
  { host_id: "storage", address: "203.0.113.11", region: "ap-nanjing", status: "enabled" },
  { host_id: "control", address: "203.0.113.10", region: "ap-guangzhou", status: "enabled" },
  { host_id: "trading", address: "203.0.113.12", region: "ap-hongkong", status: "enabled", reachability: "outbound" },
  { host_id: "factor", address: "198.51.100.20", region: "lan", status: "enabled", reachability: "outbound" }
];
const layout: Record<string, string[]> = {
  control: ["admin", "eventbus", "monitor", "logcenter", "collector", "factor-mgr", "strategy"],
  storage: ["storage-primary", "storage-view", "archive-worker"],
  trading: ["trade", "egress-proxy", "collector-stream"],
  factor: ["factor-engine"]
};
const deployments: ComponentDeployment[] = hosts.flatMap(host =>
  [...layout[host.host_id], "host-gateway", "host-agent"].map(component_id => ({
    host_id: host.host_id,
    component_id,
    status: "enabled" as const
  }))
);
function build(items = deployments, showDisabled = false) {
  const groups = hosts.map(host => ({ host, rows: deploymentRows(host, items, catalog.components || []) }));
  return buildTopology({ catalog, groups, controlHostId: "control", showDisabled });
}
const key = deploymentKey;
function edge(edges: TopologyEdge[], from: string, to: string) {
  return edges.find(item => item.from === from && item.to === to);
}

describe("service topology", () => {
  it("puts the control host first and aligns every layer across host columns", () => {
    const topology = build();
    expect(topology.hosts.map(item => item.host.host_id)).toEqual(["control", "storage", "trading", "factor"]);
    expect(topology.bands.map(item => item.layer)).toEqual(["control", "business", "storage", "infra"]);
    const infra = topology.bands.find(item => item.layer === "infra")!;
    const gateways = topology.nodes.filter(node => node.componentId === "host-gateway");
    expect(gateways).toHaveLength(4);
    expect(new Set(gateways.map(node => node.y)).size).toBe(1);
    expect(gateways[0].y).toBeGreaterThanOrEqual(infra.y);
    // 节点不重叠，且都落在画布内。
    const boxes = topology.nodes.map(node => `${node.x},${node.y}`);
    expect(new Set(boxes).size).toBe(boxes.length);
    for (const node of topology.nodes) {
      expect(node.x + NODE_W).toBeLessThanOrEqual(topology.width);
      expect(node.y + NODE_H).toBeLessThanOrEqual(topology.height);
    }
    expect(layerOf("future-component")).toBe("other");
  });

  it("derives component calls from method callers and marks cross-host and relayed routes", () => {
    const { edges } = build();
    const collectorToPrimary = edge(edges, key("control", "collector"), key("storage", "storage-primary"));
    expect(collectorToPrimary).toMatchObject({ category: "business", route: "cross" });
    expect(collectorToPrimary?.services).toEqual(["trpc.moox.storage.Metadata", "trpc.moox.storage.PrimaryStore"]);
    expect(edge(edges, key("control", "strategy"), key("trading", "trade"))).toMatchObject({ route: "relay" });
    expect(edge(edges, key("control", "collector"), key("control", "admin"))).toMatchObject({ route: "local" });
    expect(edge(edges, key("control", "monitor"), key("control", "admin"))).toMatchObject({ category: "monitor" });
    // 每台主机网关以 host-gateway 的身份（用本机的主机密钥签名）拉取 Admin 快照。
    for (const host of hosts)
      expect(edge(edges, key(host.host_id, "host-gateway"), key("control", "admin"))).toMatchObject({ category: "ops" });
    expect(edges.some(item => item.from === item.to)).toBe(false);
  });

  it("files every component's log shipping to the log center under monitoring, not business calls", () => {
    const { edges } = build();
    const logCenter = key("control", "logcenter");
    const into = edges.filter(item => item.to === logCenter);
    // 上报方遍布各台主机（含各主机的网关），都是监控巡检
    expect(edge(edges, key("storage", "storage-primary"), logCenter)).toMatchObject({ category: "monitor", route: "cross" });
    expect(edge(edges, key("trading", "host-gateway"), logCenter)).toMatchObject({ category: "monitor", route: "cross" });
    expect(edge(edges, key("control", "collector"), logCenter)).toMatchObject({ category: "monitor", route: "local" });
    expect(into.filter(item => item.category === "business")).toEqual([]);
    // 管理台与命令行的检索仍是运维管控
    expect(edges.find(item => item.from === "ext:console" && item.to === logCenter)).toMatchObject({
      category: "ops",
      services: ["trpc.moox.logcenter.LogCenter"]
    });
    expect(edges.find(item => item.from === "ext:moox-cli" && item.to === logCenter)?.category).toBe("ops");
    // 别的服务仍按调用方判定
    expect(edge(edges, key("control", "collector"), key("storage", "storage-primary"))?.category).toBe("business");
  });

  it("files every component's metric reporting to Monitor under monitoring, not business calls", () => {
    const { edges } = build();
    const monitor = key("control", "monitor");
    expect(edge(edges, key("storage", "storage-view"), monitor)).toMatchObject({ category: "monitor", route: "cross" });
    expect(edge(edges, key("trading", "host-gateway"), monitor)).toMatchObject({ category: "monitor", route: "cross" });
    // 业务调用只剩 Trade 发资产日报与各主机采集器同步主机快照
    const allowed = new Set([key("trading", "trade"), ...hosts.map(host => key(host.host_id, "host-agent"))]);
    const business = edges.filter(item => item.to === monitor && item.category === "business");
    expect(business.filter(item => !allowed.has(item.from))).toEqual([]);
  });

  it("links external identities and console callers as external sources", () => {
    const topology = build();
    const ids = topology.nodes.filter(node => node.kind === "external").map(node => node.id);
    // 数据流向经过的外部节点排在最前，彼此相邻。
    expect(ids.slice(0, 4)).toEqual(["ext:market", "ext:scf-collector", "ext:console", "ext:moox-cli"]);
    // 因子引擎、归档 Worker 是登记在主机上的外部程序组件，不再作为外部节点。
    expect(ids).not.toContain("ext:factor-engine");
    expect(ids).not.toContain("ext:archive-worker");
    // FactorEngine 的方法只有 factor-engine 能调：因子机上的因子引擎用主机密钥直连控制机网关到因子管理，不经外部入口。
    expect(edge(topology.edges, key("factor", "factor-engine"), key("control", "factor-mgr"))).toMatchObject({
      category: "business",
      services: ["trpc.moox.factor.FactorEngine"]
    });
    expect(edge(topology.edges, "ext:scf-collector", key("storage", "storage-primary"))?.via).toContain("外部入口 :11004");
    // 浏览器直接连 Admin 的 9527，没有单独的代理与静态页面进程。
    const entry = topology.edges.find(
      item => item.from === "ext:console" && item.to === key("control", "admin") && item.category === "entry"
    );
    expect(entry?.services).toEqual(["HTTPS :9527"]);
    expect(edge(topology.edges, "ext:console", key("control", "strategy"))).toMatchObject({ category: "ops" });
    expect(topology.unplaced).toEqual(["数据归档管理服务"]);
  });

  it("hides disabled deployments unless asked and keeps neighborhoods to direct links", () => {
    const disabled = deployments.map(item =>
      item.host_id === "control" && item.component_id === "strategy" ? { ...item, status: "disabled" as const } : item
    );
    expect(build(disabled).nodes.some(node => node.id === key("control", "strategy"))).toBe(false);
    const shown = build(disabled, true);
    expect(shown.nodes.find(node => node.id === key("control", "strategy"))?.status).toBe("disabled");
    const near = neighborhood(build().edges, key("trading", "trade"));
    expect(near.nodes.has(key("control", "strategy"))).toBe(true);
    expect(near.nodes.has(key("storage", "storage-view"))).toBe(false);
  });

  it("lays the collection data flow onto placed nodes and skips steps whose components are not deployed", () => {
    const topology = build();
    const flow = buildDataFlow(topology);
    expect(flow.map(item => item.step)).toEqual(flow.map((_, index) => index + 1));
    expect(flow.map(item => [item.from, item.to])).toEqual([
      [key("control", "collector"), "ext:scf-collector"],
      ["ext:market", "ext:scf-collector"],
      // 每台主机都有 host-gateway，取与存储主服务同主机的那一台（它开外部入口）。
      ["ext:scf-collector", key("storage", "host-gateway")],
      [key("storage", "host-gateway"), key("storage", "storage-primary")],
      ["ext:market", key("trading", "collector-stream")],
      [key("trading", "collector-stream"), key("storage", "storage-primary")],
      [key("storage", "storage-primary"), key("storage", "storage-view")],
      [key("storage", "storage-primary"), key("factor", "factor-engine")],
      [key("factor", "factor-engine"), key("storage", "storage-primary")],
      [key("storage", "storage-view"), key("control", "strategy")],
      [key("control", "strategy"), key("trading", "trade")]
    ]);
    const withoutStream = build(deployments.filter(item => item.component_id !== "collector-stream"));
    const steps = buildDataFlow(withoutStream);
    expect(steps).toHaveLength(9);
    expect(steps.map(item => item.step)).toEqual(steps.map((_, index) => index + 1));
  });

  it("only references components and external callers that the catalog still declares", () => {
    const externals = new Set(
      build()
        .nodes.filter(node => node.kind === "external")
        .map(node => node.id)
    );
    const components = new Set((catalog.components || []).map(item => item.id));
    for (const step of DATA_FLOW)
      for (const ref of [step.from, step.to, step.near].filter(Boolean) as string[])
        expect(ref.startsWith("ext:") ? externals.has(ref) : components.has(ref), ref).toBe(true);
  });

  it("draws vertical curves across rows and horizontal curves within a row with a midpoint for step badges", () => {
    const a = { id: "a", kind: "component" as const, name: "a", sub: "a", x: 0, y: 0 };
    const b = { ...a, id: "b", y: 200 };
    const vertical = edgeGeometry(a, b);
    expect(vertical.d).toMatch(new RegExp(`^M ${NODE_W / 2} ${NODE_H} C`));
    expect(vertical.mid).toEqual({ x: NODE_W / 2, y: (NODE_H + 200) / 2 });
    const horizontal = edgeGeometry(a, { ...a, id: "c", x: 300 });
    expect(horizontal.d).toMatch(new RegExp(`^M ${NODE_W} ${NODE_H / 2} C`));
    expect(horizontal.mid).toEqual({ x: (NODE_W + 300) / 2, y: NODE_H / 2 });
    // 中点压在其他节点上时，编号沿曲线挪到空白处。
    const blocker = { ...a, id: "blocker", y: (NODE_H + 200) / 2 - NODE_H / 2 };
    const moved = edgeGeometry(a, b, [a, b, blocker]).mid;
    expect(moved.y < blocker.y - 10 || moved.y > blocker.y + NODE_H + 10).toBe(true);
  });
});
