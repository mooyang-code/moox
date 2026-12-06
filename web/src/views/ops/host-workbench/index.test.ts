import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  listAllDeploymentHosts: vi.fn(),
  getHostHealth: vi.fn(),
  createSSHSession: vi.fn(),
  disconnectSSHSession: vi.fn(),
  query: {} as Record<string, unknown>,
  replace: vi.fn()
}));

vi.mock("vue-router", () => ({
  useRoute: () => ({ query: mocks.query }),
  useRouter: () => ({ replace: mocks.replace })
}));
vi.mock("@/api/admin/sysdeploy", () => ({ listAllDeploymentHosts: mocks.listAllDeploymentHosts }));
vi.mock("@/api/monitor/host-metrics", () => ({ getHostHealth: mocks.getHostHealth }));
vi.mock("@/api/ssh", () => ({
  createSSHSession: mocks.createSSHSession,
  disconnectSSHSession: mocks.disconnectSSHSession
}));

vi.mock("@/components/page-title-tabs/index.vue", () => ({ default: { template: "<div />" } }));
vi.mock("./ssh-hosts.vue", () => ({ default: { template: "<div />" } }));
vi.mock("./ssh-file-manager.vue", () => ({ default: { template: "<div />" } }));
vi.mock("./host-monitor.vue", () => ({ default: { template: "<div />" } }));
vi.mock("./ssh-terminal.vue", () => ({
  default: { props: { hostId: String }, template: '<div class="terminal-stub">{{ hostId }}</div>' }
}));

import HostWorkbench from "./index.vue";

const hosts = [
  { host_id: "control", label: "控制机", address: "203.0.113.10", status: "enabled", ssh_port: 22, ssh_user: "ubuntu" },
  { host_id: "factor", label: "因子机", address: "192.0.2.30", status: "enabled", ssh_port: 0, reachability: "outbound" }
];

// 终端在 a-modal 里，会被传送到 body。
const terminal = () => document.body.querySelector(".terminal-stub");

function mountWorkbench() {
  return mount(HostWorkbench, { global: { plugins: [ArcoVue] } });
}

describe("host workbench deep links", () => {
  beforeEach(() => {
    mocks.query = {};
    mocks.listAllDeploymentHosts.mockReset().mockResolvedValue(hosts);
    mocks.getHostHealth.mockReset().mockResolvedValue([{ host_id: "control", status: "healthy", cpu_threshold: 80 }]);
  });

  it("URL 带 host_id 挂载时不建立 SSH 连接，终端只在点击时打开（刷新也不会自动连上）", async () => {
    mocks.query = { host_id: "control" };
    const wrapper = mountWorkbench();
    await flushPromises();
    expect(terminal()).toBeNull();
    expect(mocks.createSSHSession).not.toHaveBeenCalled();
    wrapper.unmount();
  });

  it("does not open a terminal when a monitor link only locates the host", async () => {
    mocks.query = { tab: "monitor", host_id: "control" };
    const wrapper = mountWorkbench();
    await flushPromises();
    expect(terminal()).toBeNull();
    wrapper.unmount();
  });

  it("does not open a terminal for a host without registered SSH", async () => {
    mocks.query = { host_id: "factor" };
    const wrapper = mountWorkbench();
    await flushPromises();
    expect(terminal()).toBeNull();
    wrapper.unmount();
  });

  it("reads only the registered hosts and the host health, and keeps either one when the other fails", async () => {
    mocks.getHostHealth.mockRejectedValueOnce(new Error("监控不可用"));
    const wrapper = mountWorkbench();
    await flushPromises();
    expect(mocks.listAllDeploymentHosts).toHaveBeenCalledTimes(1);
    expect(wrapper.text()).toContain("主机状态暂不可用");
    expect((wrapper.vm as unknown as { hosts: unknown[] }).hosts).toHaveLength(2);
    wrapper.unmount();
  });
});
