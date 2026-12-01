<template>
  <div class="ssh-terminal-page">
    <!-- Toolbar -->
    <div class="toolbar">
      <div class="toolbar-right">
        <a-space>
          <a-tooltip content="重连">
            <a-button size="small" type="text" :disabled="!activeTab" @click="reconnect">
              <template #icon><icon-sync /></template>
              重连
            </a-button>
          </a-tooltip>
          <a-tooltip content="清屏">
            <a-button size="small" type="text" :disabled="!activeTab" @click="clearScreen">
              <template #icon><icon-eraser /></template>
              清屏
            </a-button>
          </a-tooltip>
          <a-tooltip content="断开">
            <a-button
              size="small"
              type="text"
              status="danger"
              :disabled="!activeTab || !activeTab.connected"
              @click="disconnectCurrent"
            >
              <template #icon><icon-poweroff /></template>
              断开
            </a-button>
          </a-tooltip>
          <a-tooltip content="文件管理">
            <a-button size="small" type="text" :disabled="!activeTab || !activeTab.connected" @click="openFileManager">
              <template #icon><icon-folder /></template>
              文件管理
            </a-button>
          </a-tooltip>
        </a-space>
      </div>
    </div>

    <!-- Terminal container -->
    <div class="terminal-area">
      <div
        v-for="tab in tabs"
        :key="tab.id"
        :ref="(el: any) => setTerminalRef(tab.id, el)"
        class="terminal-wrapper"
        :class="{ hidden: tab.id !== activeTabId }"
      />
      <div v-if="tabs.length === 0" class="terminal-placeholder">
        <div class="placeholder-content">
          <icon-desktop style="font-size: 48px; color: var(--color-text-4)" />
          <p>请从主机列表点击连接以建立 SSH 连接</p>
        </div>
      </div>
    </div>

    <!-- 文件管理弹窗 -->
    <a-modal
      v-model:visible="fileManagerVisible"
      :title="fileManagerHost ? `文件管理 · ${fileManagerHost}` : '文件管理'"
      :width="960"
      :footer="false"
      :body-style="{ padding: 0, height: '70vh', overflowY: 'auto' }"
      unmount-on-close
    >
      <SshFileManager :session-id="fileManagerSessionId" :host-label="fileManagerHost" />
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, nextTick } from "vue";
import { useRoute } from "vue-router";
import { Message } from "@arco-design/web-vue";
import { Terminal } from "@xterm/xterm";
import { AttachAddon } from "@xterm/addon-attach";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { createSSHSession, disconnectSSHSession, resizeSSHTerminal, getSSHWebSocketUrl } from "@/api/modules/ssh";
import { loadTerminalAppearance } from "./terminal-appearance";
import SshFileManager from "./ssh-file-manager.vue";

const route = useRoute();
const props = defineProps<{ initialHostId?: string; disconnectOnUnmount?: boolean }>();

// ---------- Tab management ----------

interface TerminalTab {
  id: string;
  hostId: string;
  connected: boolean;
  terminal?: Terminal;
  fitAddon?: FitAddon;
  ws?: WebSocket;
}

const tabs = ref<TerminalTab[]>([]);
const activeTabId = ref<string>("");

const activeTab = computed<TerminalTab | undefined>(() => tabs.value.find(t => t.id === activeTabId.value));

// Track terminal container DOM refs keyed by tab id
const terminalRefs: Record<string, HTMLElement | null> = {};

const setTerminalRef = (tabId: string, el: HTMLElement | null) => {
  if (el) {
    terminalRefs[tabId] = el;
  }
};

// The terminal is mounted inside an Arco modal. During the modal transition
// the wrapper can briefly report a zero-sized layout, which makes xterm's
// first fit produce invalid PTY dimensions for the WebSocket handshake.
const waitForTerminalLayout = async (el: HTMLElement) => {
  for (let attempt = 0; attempt < 30; attempt += 1) {
    const rect = el.getBoundingClientRect();
    if (rect.width > 0 && rect.height > 0) return true;

    await new Promise<void>(resolve => {
      if (typeof window !== "undefined" && typeof window.requestAnimationFrame === "function") {
        window.requestAnimationFrame(() => resolve());
      } else {
        setTimeout(resolve, 16);
      }
    });
  }
  return false;
};

const terminalDimensions = (term: Terminal) => ({
  width: Math.max(Number.isFinite(term.cols) ? term.cols : 80, 40),
  height: Math.max(Number.isFinite(term.rows) ? term.rows : 24, 2)
});

// ---------- ResizeObserver ----------

let resizeObserver: ResizeObserver | null = null;

const setupResizeObserver = (tabId: string) => {
  const el = terminalRefs[tabId];
  if (!el) return;

  // Clean up previous observer
  if (resizeObserver) {
    resizeObserver.disconnect();
  }

  resizeObserver = new ResizeObserver(() => {
    const tab = tabs.value.find(t => t.id === tabId);
    if (tab?.fitAddon && tab.terminal) {
      try {
        const rect = el.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) return;
        tab.fitAddon.fit();
        if (tab.connected && tab.ws?.readyState === WebSocket.OPEN) {
          const { width, height } = terminalDimensions(tab.terminal);
          resizeSSHTerminal(tab.id, width, height);
        }
      } catch {
        // ignore fit errors during transition
      }
    }
  });

  resizeObserver.observe(el);
};

// ---------- Window resize handler ----------

const handleWindowResize = () => {
  const tab = activeTab.value;
  if (!tab?.fitAddon || !tab.terminal) return;
  try {
    tab.fitAddon.fit();
    if (tab.connected && tab.ws?.readyState === WebSocket.OPEN) {
      const { width, height } = terminalDimensions(tab.terminal);
      resizeSSHTerminal(tab.id, width, height);
    }
  } catch {
    // ignore
  }
};

// ---------- Connection flow ----------

let unmounted = false;

const connectToHost = async (hostId: string) => {
  // Create session
  let sessionId: string;
  try {
    const sessionRes = await createSSHSession({ host_id: hostId });
    sessionId = sessionRes.session_id || "";
    if (unmounted) {
      if (sessionId) void disconnectSSHSession(sessionId).catch(() => undefined);
      return;
    }
    if (!sessionId) {
      Message.error("创建会话失败：无法获取 session_id");
      return;
    }
  } catch (err: any) {
    if (!unmounted) Message.error("创建 SSH 会话失败：" + (err?.message || "未知错误"));
    return;
  }

  // Create tab
  const tab: TerminalTab = {
    id: sessionId,
    hostId: hostId,
    connected: false
  };

  tabs.value.push(tab);
  activeTabId.value = sessionId;

  // Wait for DOM to render
  await nextTick();
  if (unmounted) {
    if (!props.disconnectOnUnmount) void disconnectSSHSession(sessionId).catch(() => undefined);
    return;
  }

  // Initialize terminal
  initTerminal(tab);
};

const initTerminal = async (tab: TerminalTab) => {
  const container = terminalRefs[tab.id];
  if (!container) {
    Message.error("终端容器未就绪");
    return;
  }

  const appearance = loadTerminalAppearance();

  const term = new Terminal({
    fontSize: appearance.fontSize,
    fontFamily: appearance.fontFamily,
    cursorStyle: appearance.cursorStyle,
    cursorBlink: true,
    theme: {
      background: appearance.background,
      foreground: appearance.foreground,
      cursor: appearance.cursorColor
    },
    allowProposedApi: true,
    scrollback: 5000
  });

  const fitAddon = new FitAddon();
  term.loadAddon(fitAddon);
  term.open(container);

  const hasLayout = await waitForTerminalLayout(container);
  if (unmounted) {
    term.dispose();
    if (!props.disconnectOnUnmount) void disconnectSSHSession(tab.id).catch(() => undefined);
    return;
  }
  try {
    fitAddon.fit();
  } catch {
    // ignore initial fit error
  }

  tab.terminal = term;
  tab.fitAddon = fitAddon;

  // The server rejects dimensions below 40x2. Keep a valid fallback for a
  // slow modal transition; the observer below will resize the PTY afterwards.
  const { width, height } = terminalDimensions(term);
  if (!hasLayout) {
    term.writeln("\r\n\x1b[33m正在等待终端布局完成...\x1b[0m");
  }

  // 建立 WebSocket（与页面同源，浏览器自动带上会话 Cookie）；创建本身也可能在连上之前失败。
  let ws: WebSocket;
  try {
    ws = new WebSocket(getSSHWebSocketUrl(tab.id, width, height));
  } catch (error: any) {
    tab.connected = false;
    term.writeln(`\r\n\x1b[31m[连接失败] ${error?.message || "无法建立终端连接"}\x1b[0m`);
    Message.error(`SSH 终端连接失败：${error?.message || "请稍后重试"}`);
    try {
      await disconnectSSHSession(tab.id);
    } catch {
      // ignore cleanup errors
    }
    return;
  }

  let connectionErrorShown = false;

  ws.onopen = () => {
    tab.connected = true;
    const attachAddon = new AttachAddon(ws);
    term.loadAddon(attachAddon);
    term.focus();
  };

  ws.onclose = () => {
    tab.connected = false;
    if (!connectionErrorShown) {
      term.writeln("\r\n\x1b[31m[连接已断开]\x1b[0m");
    }
  };

  ws.onerror = () => {
    tab.connected = false;
    connectionErrorShown = true;
    term.writeln("\r\n\x1b[31m[连接发生错误，请点击“重连”再试]\x1b[0m");
  };

  tab.ws = ws;

  // Setup resize observer for this tab
  setupResizeObserver(tab.id);
};

// ---------- Toolbar actions ----------

const reconnect = async () => {
  const tab = activeTab.value;
  if (!tab) return;

  const hostId = tab.hostId;
  const tabId = tab.id;

  // Disconnect current
  if (tab.ws && tab.ws.readyState === WebSocket.OPEN) {
    tab.ws.close();
  }
  try {
    await disconnectSSHSession(tab.id);
  } catch {
    // ignore
  }
  if (tab.terminal) {
    tab.terminal.dispose();
  }
  delete terminalRefs[tabId];

  // Remove old tab
  const idx = tabs.value.findIndex(t => t.id === tabId);
  if (idx !== -1) {
    tabs.value.splice(idx, 1);
  }

  // Connect fresh
  await connectToHost(hostId);
};

const clearScreen = () => {
  const tab = activeTab.value;
  if (tab?.terminal) {
    tab.terminal.clear();
  }
};

const disconnectCurrent = async () => {
  const tab = activeTab.value;
  if (!tab) return;

  if (tab.ws && tab.ws.readyState === WebSocket.OPEN) {
    tab.ws.close();
  }
  try {
    await disconnectSSHSession(tab.id);
  } catch {
    // ignore
  }
  tab.connected = false;
  tab.terminal?.writeln("\r\n\x1b[33m[已手动断开连接]\x1b[0m");
};

// ---------- 文件管理弹窗 ----------

const fileManagerVisible = ref(false);
const fileManagerSessionId = ref("");
const fileManagerHost = ref("");

const openFileManager = () => {
  const tab = activeTab.value;
  if (!tab) return;
  fileManagerSessionId.value = tab.id;
  fileManagerHost.value = tab.hostId;
  fileManagerVisible.value = true;
};

// ---------- Lifecycle ----------

onMounted(async () => {
  window.addEventListener("resize", handleWindowResize);

  // Priority 1: Auto-connect if hostId is provided in query
  const hostId = props.initialHostId || (typeof route.query.host_id === "string" ? route.query.host_id : "");
  if (hostId) await connectToHost(hostId);
});

onUnmounted(() => {
  unmounted = true;
  window.removeEventListener("resize", handleWindowResize);

  if (resizeObserver) {
    resizeObserver.disconnect();
    resizeObserver = null;
  }

  // Clean up all tabs (only close WebSocket and dispose terminal UI,
  // don't disconnect server sessions — they may be used by file manager)
  for (const tab of tabs.value) {
    if (tab.ws && (tab.ws.readyState === WebSocket.OPEN || tab.ws.readyState === WebSocket.CONNECTING)) {
      tab.ws.close();
    }
    if (tab.terminal) {
      tab.terminal.dispose();
    }
    if (props.disconnectOnUnmount) {
      void disconnectSSHSession(tab.id).catch(() => undefined);
    }
  }
  tabs.value = [];
});
</script>

<style lang="scss" scoped>
.ssh-terminal-page {
  display: flex;
  flex-direction: column;
  height: 100vh;
  background: #1a1a2e;
  overflow: hidden;
}

/* ---------- Toolbar ---------- */

.toolbar {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  height: 44px;
  min-height: 44px;
  padding: 0 var(--moox-space-3);
  background: #1e1e2e;
  border-bottom: 1px solid #2a2a3e;

  :deep(.arco-select-view-single) {
    background: #2a2a3e;
    border-color: #3a3a4e;
    color: #d4d4d8;

    .arco-select-view-suffix,
    .arco-select-view-value {
      color: #d4d4d8;
    }

    &:hover {
      border-color: #4a4a5e;
    }
  }

  :deep(.arco-btn-text) {
    color: #a0a0b8;

    &:hover {
      color: #d4d4d8;
      background: rgba(255, 255, 255, 0.06);
    }

    &:disabled {
      color: #555;
    }
  }
}

.toolbar-left,
.toolbar-right {
  display: flex;
  align-items: center;
}

/* ---------- Terminal area ---------- */

.terminal-area {
  flex: 1;
  position: relative;
  overflow: hidden;
  background: #1e1e1e;
}

.terminal-wrapper {
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  bottom: 0;
  padding: var(--moox-space-1);

  &.hidden {
    visibility: hidden;
    pointer-events: none;
    z-index: -1;
  }

  :deep(.xterm) {
    height: 100%;
    padding: var(--moox-space-1);
  }

  :deep(.xterm-viewport) {
    &::-webkit-scrollbar {
      width: 8px;
    }

    &::-webkit-scrollbar-thumb {
      background: #3a3a4e;
      border-radius: 4px;
    }

    &::-webkit-scrollbar-track {
      background: transparent;
    }
  }
}

.terminal-placeholder {
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  bottom: 0;
  display: flex;
  align-items: center;
  justify-content: center;
}

.placeholder-content {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: var(--moox-space-4);
  color: #555;
  font-size: 14px;
}
</style>
