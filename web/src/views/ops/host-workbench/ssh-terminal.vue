<template>
  <div class="ssh-terminal-page">
    <div class="toolbar">
      <div class="toolbar-right">
        <a-space>
          <a-tooltip content="重连">
            <a-button size="small" type="text" :disabled="!sessionId" @click="reconnect">
              <template #icon><icon-sync /></template>
              重连
            </a-button>
          </a-tooltip>
          <a-tooltip content="清屏">
            <a-button size="small" type="text" :disabled="!sessionId" @click="clearScreen">
              <template #icon><icon-eraser /></template>
              清屏
            </a-button>
          </a-tooltip>
          <a-tooltip content="断开">
            <a-button size="small" type="text" status="danger" :disabled="!connected" @click="disconnect">
              <template #icon><icon-poweroff /></template>
              断开
            </a-button>
          </a-tooltip>
          <a-tooltip content="文件管理">
            <a-button size="small" type="text" :disabled="!connected" @click="fileManagerVisible = true">
              <template #icon><icon-folder /></template>
              文件管理
            </a-button>
          </a-tooltip>
        </a-space>
      </div>
    </div>

    <div class="terminal-area">
      <div ref="terminalEl" class="terminal-wrapper" />
      <div v-if="!sessionId" class="terminal-placeholder">
        <div class="placeholder-content">
          <icon-desktop style="font-size: 48px; color: var(--color-text-4)" />
          <p>请从主机列表点击连接以建立 SSH 连接</p>
        </div>
      </div>
    </div>

    <!-- 文件管理弹窗：用终端当前的会话 -->
    <a-modal
      v-model:visible="fileManagerVisible"
      :title="`文件管理 · ${hostId}`"
      :width="960"
      :footer="false"
      :body-style="{ padding: 0, height: '70vh', overflowY: 'auto' }"
      unmount-on-close
    >
      <SshFileManager :session-id="sessionId" :host-label="hostId" />
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref } from "vue";
import { Message } from "@arco-design/web-vue";
import { Terminal } from "@xterm/xterm";
import { AttachAddon } from "@xterm/addon-attach";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { createSSHSession, disconnectSSHSession, resizeSSHTerminal, getSSHWebSocketUrl } from "@/api/modules/ssh";
import { createLatestRequestGuard, type LatestRequest } from "@/utils/latest-request";
import { loadTerminalAppearance } from "./terminal-appearance";
import SshFileManager from "./ssh-file-manager.vue";

// 一个终端只连一台主机、只有一个会话；卸载时断开会话（文件管理弹窗随终端一起卸载，不再用这个会话）。
const props = defineProps<{ hostId: string }>();

const terminalEl = ref<HTMLElement>();
const sessionId = ref("");
const connected = ref(false);
const fileManagerVisible = ref(false);
let terminal: Terminal | undefined;
let fitAddon: FitAddon | undefined;
let ws: WebSocket | undefined;
let resizeObserver: ResizeObserver | undefined;
// 每次建连开一个新请求：重连或卸载会作废进行中的建连，迟到的会话被断开，旧 WebSocket 的事件不再写终端
const connection = createLatestRequestGuard();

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

// The server rejects dimensions below 40x2.
const terminalDimensions = (term: Terminal) => ({
  width: Math.max(Number.isFinite(term.cols) ? term.cols : 80, 40),
  height: Math.max(Number.isFinite(term.rows) ? term.rows : 24, 2)
});

const errorText = (error: unknown) => (error instanceof Error && error.message ? error.message : "");

async function connect() {
  const attempt = connection.begin();
  let id = "";
  try {
    id = (await createSSHSession({ host_id: props.hostId })).session_id || "";
  } catch (error) {
    if (attempt.isLatest()) Message.error(`创建 SSH 会话失败：${errorText(error) || "未知错误"}`);
    return;
  }
  if (!attempt.isLatest()) {
    // 建连期间卸载了：这个会话没有人用，直接断开
    if (id) void disconnectSSHSession(id).catch(() => undefined);
    return;
  }
  if (!id) {
    Message.error("创建会话失败：无法获取 session_id");
    return;
  }
  sessionId.value = id;
  await openTerminal(id, attempt);
}

async function openTerminal(id: string, attempt: LatestRequest) {
  const container = terminalEl.value;
  if (!container) return;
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
  const fit = new FitAddon();
  term.loadAddon(fit);
  term.open(container);
  terminal = term;
  fitAddon = fit;
  // 行列真的变了才调整服务端的 PTY；连接建立前的变化不发，初始尺寸由连接地址带上
  term.onResize(() => {
    if (ws?.readyState !== WebSocket.OPEN) return;
    const { width, height } = terminalDimensions(term);
    void resizeSSHTerminal(id, width, height);
  });

  const hasLayout = await waitForTerminalLayout(container);
  // 等布局期间重连或卸载了：终端与会话已由它们关掉
  if (!attempt.isLatest()) return;
  try {
    fit.fit();
  } catch {
    // ignore initial fit error
  }
  // 弹窗过渡太慢时先用兜底尺寸连上，布局好了由 ResizeObserver 再 fit、调整 PTY
  const { width, height } = terminalDimensions(term);
  if (!hasLayout) {
    term.writeln("\r\n\x1b[33m正在等待终端布局完成...\x1b[0m");
  }

  // 建立 WebSocket（与页面同源，浏览器自动带上会话 Cookie）；创建本身也可能在连上之前失败。
  let socket: WebSocket;
  try {
    socket = new WebSocket(getSSHWebSocketUrl(id, width, height));
  } catch (error) {
    term.writeln(`\r\n\x1b[31m[连接失败] ${errorText(error) || "无法建立终端连接"}\x1b[0m`);
    Message.error(`SSH 终端连接失败：${errorText(error) || "请稍后重试"}`);
    await disconnectSSHSession(id).catch(() => undefined);
    return;
  }
  ws = socket;

  let connectionErrorShown = false;
  socket.onopen = () => {
    if (!attempt.isLatest()) return;
    connected.value = true;
    term.loadAddon(new AttachAddon(socket));
    term.focus();
  };
  socket.onclose = () => {
    if (!attempt.isLatest()) return;
    connected.value = false;
    if (!connectionErrorShown) term.writeln("\r\n\x1b[31m[连接已断开]\x1b[0m");
  };
  socket.onerror = () => {
    if (!attempt.isLatest()) return;
    connected.value = false;
    connectionErrorShown = true;
    term.writeln("\r\n\x1b[31m[连接发生错误，请点击“重连”再试]\x1b[0m");
  };
}

/** 关掉当前会话：作废进行中的建连，关 WebSocket、销毁终端，再通知服务端断开。 */
async function closeSession() {
  connection.invalidate();
  const id = sessionId.value;
  ws?.close();
  ws = undefined;
  terminal?.dispose();
  terminal = undefined;
  fitAddon = undefined;
  sessionId.value = "";
  connected.value = false;
  if (id) await disconnectSSHSession(id).catch(() => undefined);
}

async function reconnect() {
  await closeSession();
  await connect();
}

function clearScreen() {
  terminal?.clear();
}

async function disconnect() {
  const id = sessionId.value;
  const term = terminal;
  ws?.close();
  await disconnectSSHSession(id).catch(() => undefined);
  // 断开期间重连或卸载了：不动新的会话
  if (terminal !== term) return;
  connected.value = false;
  term?.writeln("\r\n\x1b[33m[已手动断开连接]\x1b[0m");
}

onMounted(() => {
  const el = terminalEl.value;
  if (el) {
    // 容器尺寸变化（含窗口缩放）时重新 fit；行列变了由上面的 onResize 通知服务端
    resizeObserver = new ResizeObserver(() => {
      const rect = el.getBoundingClientRect();
      if (!fitAddon || rect.width <= 0 || rect.height <= 0) return;
      try {
        fitAddon.fit();
      } catch {
        // ignore fit errors during transition
      }
    });
    resizeObserver.observe(el);
  }
  void connect();
});

onUnmounted(() => {
  resizeObserver?.disconnect();
  void closeSession();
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
