import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { beforeEach, describe, expect, it, vi } from "vitest";

type ResizeListener = (size: { cols: number; rows: number }) => void;

const mocks = vi.hoisted(() => ({
  createSSHSession: vi.fn(),
  disconnectSSHSession: vi.fn(),
  resizeSSHTerminal: vi.fn(),
  getSSHWebSocketUrl: vi.fn(),
  terminals: [] as Array<{ resize(cols: number, rows: number): void; disposed: boolean }>
}));

vi.mock("@/api/modules/ssh", () => ({
  createSSHSession: mocks.createSSHSession,
  disconnectSSHSession: mocks.disconnectSSHSession,
  resizeSSHTerminal: mocks.resizeSSHTerminal,
  getSSHWebSocketUrl: mocks.getSSHWebSocketUrl
}));
vi.mock("@xterm/xterm", () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    disposed = false;
    options: unknown;
    resizeListeners: ResizeListener[] = [];
    constructor(options: unknown) {
      this.options = options;
      mocks.terminals.push(this);
    }
    loadAddon() {
      /* 测试桩 */
    }
    open() {
      /* 测试桩 */
    }
    writeln() {
      /* 测试桩 */
    }
    clear() {
      /* 测试桩 */
    }
    focus() {
      /* 测试桩 */
    }
    dispose() {
      this.disposed = true;
    }
    onResize(listener: ResizeListener) {
      this.resizeListeners.push(listener);
      return {
        dispose() {
          /* 测试桩 */
        }
      };
    }
    // xterm 只在行列真的变化时触发 onResize
    resize(cols: number, rows: number) {
      this.cols = cols;
      this.rows = rows;
      this.resizeListeners.forEach(listener => listener({ cols, rows }));
    }
  }
}));
vi.mock("@xterm/addon-attach", () => ({ AttachAddon: class {} }));
vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class {
    fit() {
      /* 测试桩 */
    }
  }
}));
vi.mock("@xterm/xterm/css/xterm.css", () => ({}));
vi.mock("./ssh-file-manager.vue", () => ({ default: { template: "<div />" } }));

class FakeWebSocket {
  static OPEN = 1;
  readyState = 1;
  onopen: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(public url: string) {}
  close() {
    /* 测试桩 */
  }
}

import SshTerminal from "./ssh-terminal.vue";

function mountTerminal(hostId: string) {
  return mount(SshTerminal, {
    props: { hostId },
    global: {
      plugins: [ArcoVue],
      stubs: { "icon-sync": true, "icon-eraser": true, "icon-poweroff": true, "icon-folder": true, "icon-desktop": true }
    }
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => (resolve = done));
  return { promise, resolve };
}

describe("ssh terminal by registered host id", () => {
  let sessions = 0;
  beforeEach(() => {
    sessions = 0;
    mocks.terminals.length = 0;
    mocks.createSSHSession.mockReset().mockImplementation(async () => ({ session_id: `session-${++sessions}` }));
    mocks.disconnectSSHSession.mockReset().mockResolvedValue({});
    mocks.resizeSSHTerminal.mockReset().mockResolvedValue({});
    mocks.getSSHWebSocketUrl.mockReset().mockReturnValue("ws://gateway/ws");
    vi.stubGlobal("WebSocket", FakeWebSocket);
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {
          /* 测试桩 */
        }
        disconnect() {
          /* 测试桩 */
        }
      }
    );
  });

  it("creates the session with the string host id and never fetches a host detail", async () => {
    const wrapper = mountTerminal("control");
    await flushPromises();
    expect(mocks.createSSHSession).toHaveBeenCalledTimes(1);
    expect(mocks.createSSHSession).toHaveBeenCalledWith({ host_id: "control" });
    wrapper.unmount();
  });

  it("reconnects to the same host id and drops the old session", async () => {
    const wrapper = mountTerminal("trading");
    await flushPromises();
    await vi.waitFor(() => expect(mocks.getSSHWebSocketUrl).toHaveBeenCalled());
    const reconnect = wrapper.findAll("button").find(button => button.text().includes("重连"))!;
    await reconnect.trigger("click");
    await flushPromises();
    expect(mocks.disconnectSSHSession).toHaveBeenCalledWith("session-1");
    expect(mocks.createSSHSession).toHaveBeenCalledTimes(2);
    expect(mocks.createSSHSession).toHaveBeenLastCalledWith({ host_id: "trading" });
    expect(mocks.terminals[0].disposed).toBe(true);
    wrapper.unmount();
  });

  it("行列变化时才通知服务端调整尺寸，不再监听窗口缩放", async () => {
    const wrapper = mountTerminal("control");
    await vi.waitFor(() => expect(mocks.getSSHWebSocketUrl).toHaveBeenCalled());
    window.dispatchEvent(new Event("resize"));
    expect(mocks.resizeSSHTerminal).not.toHaveBeenCalled();
    mocks.terminals[0].resize(120, 40);
    expect(mocks.resizeSSHTerminal).toHaveBeenCalledTimes(1);
    expect(mocks.resizeSSHTerminal).toHaveBeenCalledWith("session-1", 120, 40);
    // 服务端拒绝小于 40×2 的尺寸：按下限发
    mocks.terminals[0].resize(20, 1);
    expect(mocks.resizeSSHTerminal).toHaveBeenLastCalledWith("session-1", 40, 2);
    wrapper.unmount();
  });

  it("卸载时断开会话；建连途中卸载也只断开一次", async () => {
    const connected = mountTerminal("control");
    await vi.waitFor(() => expect(mocks.getSSHWebSocketUrl).toHaveBeenCalled());
    connected.unmount();
    await flushPromises();
    expect(mocks.disconnectSSHSession).toHaveBeenCalledTimes(1);
    expect(mocks.disconnectSSHSession).toHaveBeenCalledWith("session-1");
    expect(mocks.terminals[0].disposed).toBe(true);

    // 会话还没建好就卸载：建好后立即断开这个没人用的会话，不再打开终端
    mocks.disconnectSSHSession.mockClear();
    const pending = deferred<{ session_id: string }>();
    mocks.createSSHSession.mockReturnValueOnce(pending.promise);
    const early = mountTerminal("storage");
    await flushPromises();
    early.unmount();
    pending.resolve({ session_id: "session-late" });
    await flushPromises();
    expect(mocks.disconnectSSHSession).toHaveBeenCalledTimes(1);
    expect(mocks.disconnectSSHSession).toHaveBeenCalledWith("session-late");
    expect(mocks.terminals).toHaveLength(1);

    // 会话建好、还在等弹窗布局时卸载：断开一次，等完布局也不再建 WebSocket
    mocks.disconnectSSHSession.mockClear();
    mocks.getSSHWebSocketUrl.mockClear();
    const waiting = mountTerminal("factor");
    await flushPromises();
    expect(mocks.terminals).toHaveLength(2);
    waiting.unmount();
    await new Promise(resolve => setTimeout(resolve, 700));
    expect(mocks.disconnectSSHSession).toHaveBeenCalledTimes(1);
    expect(mocks.disconnectSSHSession).toHaveBeenCalledWith(expect.stringMatching(/^session-/));
    expect(mocks.getSSHWebSocketUrl).not.toHaveBeenCalled();
    expect(mocks.terminals[1].disposed).toBe(true);
  });
});
