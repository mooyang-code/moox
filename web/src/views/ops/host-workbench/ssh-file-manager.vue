<template>
  <div class="ssh-file-manager-page">
    <!-- 路径输入框 -->
    <div class="path-input-bar">
      <a-input v-model="pathInput" placeholder="输入路径后按回车导航" allow-clear @press-enter="onPathInputEnter">
        <template #prefix>
          <icon-folder />
        </template>
      </a-input>
    </div>

    <!-- 工具栏 -->
    <div class="toolbar">
      <a-space>
        <a-button @click="goParent">
          <template #icon><icon-left /></template>
          返回上级
        </a-button>
        <a-button type="primary" status="success" @click="onMkdirClick">
          <template #icon><icon-folder-add /></template>
          新建目录
        </a-button>
        <a-upload
          action="/"
          :custom-request="uploadFile"
          :show-file-list="false"
          :data="uploadFormData"
          name="file"
          @success="onUploadSuccess"
          @error="onUploadError"
        >
          <template #upload-button>
            <a-button type="primary" status="success">
              <template #icon><icon-upload /></template>
              上传文件
            </a-button>
          </template>
        </a-upload>
        <a-button v-if="uploadingCount > 0" status="warning" @click="cancelUploads">取消上传</a-button>
        <a-button @click="refresh">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
      </a-space>
    </div>

    <!-- 文件列表表格 -->
    <a-table
      row-key="path"
      :loading="loading"
      :data="fileList"
      :pagination="false"
      :bordered="false"
      @row-dblclick="onRowDblClick"
    >
      <template #columns>
        <a-table-column title="名称" data-index="name" :width="240">
          <template #cell="{ record }">
            <a-space
              class="file-entry"
              :class="{ 'file-entry-directory': record.type === 'd' }"
              :role="record.type === 'd' ? 'button' : undefined"
              :tabindex="record.type === 'd' ? 0 : undefined"
              @click.stop="record.type === 'd' && openDirectory(record)"
              @keydown.enter.stop.prevent="record.type === 'd' && openDirectory(record)"
              @keydown.space.stop.prevent="record.type === 'd' && openDirectory(record)"
            >
              <icon-folder v-if="record.type === 'd'" class="file-entry-icon file-entry-icon-folder" />
              <icon-file v-else class="file-entry-icon file-entry-icon-file" />
              <span class="file-name">{{ record.name }}</span>
            </a-space>
          </template>
        </a-table-column>
        <a-table-column title="类型" data-index="type" :width="70">
          <template #cell="{ record }">
            <a-tag size="small" :color="record.type === 'd' ? 'orangered' : 'blue'">
              {{ record.type === "d" ? "目录" : "文件" }}
            </a-tag>
          </template>
        </a-table-column>
        <a-table-column title="大小" data-index="size" :width="70">
          <template #cell="{ record }">
            {{ record.type === "d" ? "-" : formatFileSize(Number(record.size)) }}
          </template>
        </a-table-column>
        <a-table-column title="权限" data-index="mode" :width="130">
          <template #cell="{ record }">
            <a-tag size="small">{{ record.mode }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="修改时间" data-index="modified_at" :width="180">
          <template #cell="{ record }">
            {{ formatInstant(record.modified_at, "UTC") }}
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="160">
          <template #cell="{ record }">
            <a-space :size="4">
              <a-button
                v-if="record.type === 'f'"
                type="text"
                size="small"
                :title="isDownloading(record) ? '点击取消下载' : undefined"
                @click.stop="isDownloading(record) ? cancelDownload(record) : downloadFile(record)"
              >
                <template v-if="!isDownloading(record)" #icon><icon-download /></template>
                {{ downloadLabel(record) }}
              </a-button>
              <a-popconfirm
                :content="deleteConfirmText(record, hostLabel)"
                ok-text="删除"
                :ok-button-props="{ status: 'danger' }"
                cancel-text="取消"
                @ok="() => deleteItem(record)"
                position="tr"
              >
                <a-button type="text" size="small" status="danger" @click.stop>
                  <template #icon><icon-delete /></template>
                  删除
                </a-button>
              </a-popconfirm>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <!-- 新建目录弹窗 -->
    <a-modal
      v-model:visible="mkdirModalVisible"
      :title="mkdirTitle(currentDir, hostLabel)"
      @ok="onMkdirConfirm"
      @cancel="mkdirModalVisible = false"
      :ok-loading="mkdirLoading"
    >
      <a-form :model="{ dirName: newDirName }" layout="vertical">
        <a-form-item label="目录名称">
          <a-input v-model="newDirName" placeholder="请输入目录名称" allow-clear @press-enter="onMkdirConfirm" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onBeforeUnmount, watch } from "vue";
import { useRoute } from "vue-router";
import { Message } from "@arco-design/web-vue";
import { AuthSessionExpiredError } from "@/api/admin/auth-errors";
import { sftpList, sftpMkdir, sftpDelete, sftpDownload, sftpUpload, type SftpFileItem } from "@/api/modules/ssh";
import { saveBlob } from "@/utils/download";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { deleteConfirmText, mkdirTitle } from "./file-actions";
// 主机文件和空间无关，修改时间按 UTC 显示（后端返回 RFC3339）
import { formatInstant } from "@/utils/time-zone";

const props = withDefaults(
  defineProps<{
    sessionId?: string;
    /** 当前连接的主机，写进删除确认里 */
    hostLabel?: string;
  }>(),
  { sessionId: "", hostLabel: "" }
);

const route = useRoute();
const DEFAULT_SFTP_DIR = "/home";

// ---------- 状态 ----------
const resolvedSessionId = computed(() => props.sessionId || (route.query.sessionId as string) || "");
const loading = ref(false);
const fileList = ref<SftpFileItem[]>([]);
const breadcrumbs = ref<{ name: string; dir: string }[]>([]);
const currentDir = ref(DEFAULT_SFTP_DIR);
const pathInput = ref(DEFAULT_SFTP_DIR);

// 新建目录相关
const mkdirModalVisible = ref(false);
const mkdirLoading = ref(false);
const newDirName = ref("");

// ---------- 上传相关 ----------
// 会话 ID 只放在地址栏参数里（控制台按它核对会话还在），表单里只有目标目录。
const uploadFormData = computed(() => ({
  path: currentDir.value
}));

// ---------- 工具函数 ----------
const formatFileSize = (bytes: number): string => {
  if (bytes === 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  const k = 1024;
  const i = Math.floor(Math.log(bytes) / Math.log(k));
  const size = parseFloat((bytes / Math.pow(k, i)).toFixed(2));
  return `${size} ${units[i]}`;
};

// ---------- 数据加载 ----------
const dirRequests = createLatestRequestGuard();

const loadDir = async (path: string) => {
  if (!resolvedSessionId.value) {
    Message.warning("缺少 sessionId 参数");
    return;
  }
  const request = dirRequests.begin();
  loading.value = true;
  try {
    const res = await sftpList(resolvedSessionId.value, path);
    if (!request.isLatest()) return;
    fileList.value = res.files || [];
    breadcrumbs.value = res.paths || [];
    currentDir.value = res.current_dir || "/";
    pathInput.value = res.current_dir || "/";
  } catch (error) {
    if (!request.isLatest() || error instanceof AuthSessionExpiredError) return;
    console.error("加载目录失败:", error);
    Message.error("加载目录失败");
  } finally {
    if (request.isLatest()) loading.value = false;
  }
};

const refresh = () => {
  loadDir(currentDir.value);
};

// ---------- 导航 ----------
const goParent = () => {
  if (currentDir.value === "/") return;
  const parts = currentDir.value.replace(/\/+$/, "").split("/");
  parts.pop();
  const parentDir = parts.length <= 1 ? "/" : parts.join("/");
  loadDir(parentDir);
};

const onPathInputEnter = () => {
  const target = pathInput.value.trim();
  if (!target) return;
  loadDir(target);
};

const openDirectory = (record: SftpFileItem) => {
  if (record.type === "d") {
    loadDir(record.path);
  }
};

const onRowDblClick = (record: SftpFileItem) => {
  openDirectory(record);
};

// ---------- 新建目录 ----------
// 新建目录的打开序号：@ok 会立刻关闭弹窗，进行中的提交只能收尾它自己那一次打开
let mkdirToken = 0;
const onMkdirClick = () => {
  mkdirToken += 1;
  mkdirLoading.value = false;
  newDirName.value = "";
  mkdirModalVisible.value = true;
};

const onMkdirConfirm = async () => {
  const name = newDirName.value.trim();
  if (!name) {
    Message.warning("请输入目录名称");
    return;
  }
  const token = mkdirToken;
  const sessionId = resolvedSessionId.value;
  const parentDir = currentDir.value;
  mkdirLoading.value = true;
  try {
    const targetPath = parentDir === "/" ? `/${name}` : `${parentDir}/${name}`;
    await sftpMkdir(sessionId, targetPath);
    Message.success("目录创建成功");
    // 弹窗已被重新打开：不能关闭用户正在填写的新弹窗；目录已创建，仍然刷新当前会话的列表
    if (token === mkdirToken) mkdirModalVisible.value = false;
    if (sessionId === resolvedSessionId.value) refresh();
  } catch (error) {
    if (token !== mkdirToken || error instanceof AuthSessionExpiredError) return;
    console.error("创建目录失败:", error);
    Message.error("创建目录失败");
  } finally {
    if (token === mkdirToken) mkdirLoading.value = false;
  }
};

// ---------- 上传回调与取消 ----------
const uploadControllers = new Set<AbortController>();
const uploadingCount = ref(0);

const cancelUploads = () => {
  for (const controller of [...uploadControllers]) controller.abort();
  uploadControllers.clear();
  uploadingCount.value = 0;
};

const onUploadSuccess = () => {
  Message.success("文件上传成功");
  refresh();
};

const onUploadError = (fileItem?: { response?: unknown }) => {
  const detail = fileItem?.response instanceof Error ? fileItem.response.message : "";
  Message.error(detail ? `文件上传失败：${detail}` : "文件上传失败");
};

// Arco customRequest 必须同步返回 { abort } 句柄，不能是 async 函数
const uploadFile = (option: {
  fileItem: { file?: File };
  onSuccess: (response?: unknown) => void;
  onError: (response?: unknown) => void;
}) => {
  // 上传开始时固定会话与目标目录：上传期间用户可能进入了别的目录，不能改传到后来浏览的目录
  const sessionId = resolvedSessionId.value;
  const targetPath = uploadFormData.value.path;
  const file = option.fileItem.file;
  const controller = new AbortController();
  if (!file) {
    option.onError(new Error("未选择上传文件"));
    return { abort: () => controller.abort() };
  }
  uploadControllers.add(controller);
  uploadingCount.value = uploadControllers.size;

  void (async () => {
    try {
      const result = await sftpUpload(sessionId, targetPath, file, controller.signal);
      if (controller.signal.aborted) return;
      option.onSuccess(result);
    } catch (error) {
      if (controller.signal.aborted || error instanceof AuthSessionExpiredError) return;
      option.onError(error instanceof Error ? error : new Error("文件上传失败"));
    } finally {
      uploadControllers.delete(controller);
      uploadingCount.value = uploadControllers.size;
    }
  })();

  return { abort: () => controller.abort() };
};

// ---------- 下载与取消 ----------
const downloading = ref<Record<string, number>>({});
const downloadControllers = new Map<string, AbortController>();

const isDownloading = (record: SftpFileItem) => record.path in downloading.value;

const downloadLabel = (record: SftpFileItem) => {
  const progress = downloading.value[record.path];
  if (progress === undefined) return "下载";
  return progress >= 0 ? `${progress}% · 取消` : "下载中 · 取消";
};

const cancelDownload = (record: SftpFileItem) => {
  downloadControllers.get(record.path)?.abort();
};

const downloadFile = async (record: SftpFileItem) => {
  const key = record.path;
  if (!key || isDownloading(record)) return;
  const sessionId = resolvedSessionId.value;
  const controller = new AbortController();
  downloadControllers.set(key, controller);
  downloading.value = { ...downloading.value, [key]: -1 };
  try {
    const { blob, fileName } = await sftpDownload(
      sessionId,
      key,
      record.name,
      (received, total) => {
        if (total > 0 && downloadControllers.get(key) === controller) {
          downloading.value = { ...downloading.value, [key]: Math.floor((received / total) * 100) };
        }
      },
      controller.signal
    );
    if (controller.signal.aborted) return;
    saveBlob(blob, fileName);
  } catch (error) {
    if (controller.signal.aborted || error instanceof AuthSessionExpiredError) return;
    Message.error(`下载 ${record.name} 失败：${error instanceof Error && error.message ? error.message : "请稍后重试"}`);
  } finally {
    if (downloadControllers.get(key) === controller) {
      downloadControllers.delete(key);
      downloading.value = Object.fromEntries(Object.entries(downloading.value).filter(([item]) => item !== key));
    }
  }
};

const abortAllTransfers = () => {
  cancelUploads();
  for (const controller of downloadControllers.values()) controller.abort();
  downloadControllers.clear();
  downloading.value = {};
};

onBeforeUnmount(() => {
  dirRequests.invalidate();
  abortAllTransfers();
});

// ---------- 删除 ----------
const deleteItem = async (record: SftpFileItem) => {
  try {
    await sftpDelete(resolvedSessionId.value, record.path);
    Message.success("删除成功");
    refresh();
  } catch (error) {
    if (error instanceof AuthSessionExpiredError) return;
    Message.error(`删除失败：${error instanceof Error && error.message ? error.message : "未知原因"}`);
  }
};

// ---------- 初始化 & 监听 ----------
// 当 sessionId 变化时（包括首次传入），中止旧会话传输并重新加载默认目录
watch(
  resolvedSessionId,
  id => {
    dirRequests.invalidate();
    abortAllTransfers();
    if (id) {
      currentDir.value = DEFAULT_SFTP_DIR;
      pathInput.value = DEFAULT_SFTP_DIR;
      loadDir(DEFAULT_SFTP_DIR);
    }
  },
  { immediate: true }
);

defineExpose({ uploadFile, cancelUploads, cancelDownload, downloadFile });
</script>

<style lang="scss" scoped>
.ssh-file-manager-page {
  box-sizing: border-box;
  flex: 1;
  padding: var(--moox-space-5);
  overflow-y: auto;
  background: var(--color-bg-2);

  .path-input-bar {
    margin-bottom: var(--moox-space-3);
  }

  .toolbar {
    margin-bottom: var(--moox-space-4);
  }

  :deep(.arco-table-tbody .arco-table-tr) {
    &:hover {
      background-color: var(--color-fill-1);
    }
  }

  .file-entry {
    display: inline-flex;
    align-items: center;
    max-width: 100%;
    padding: var(--moox-space-1) var(--moox-space-2);
    margin-left: calc(-1 * var(--moox-space-2));
    color: var(--color-text-1);
    border-radius: 4px;
    outline: none;
    transition:
      color 0.15s ease,
      background-color 0.15s ease;
  }

  .file-entry-icon {
    flex: 0 0 auto;
    font-size: 18px;
    transition: color 0.15s ease;
  }

  .file-entry-icon-folder {
    color: #ffb84d;
  }

  .file-entry-icon-file {
    color: #4080ff;
  }

  .file-name {
    overflow: hidden;
    text-overflow: ellipsis;
    transition: color 0.15s ease;
  }

  .file-entry-directory {
    cursor: pointer;
  }

  .file-entry-directory:hover,
  .file-entry-directory:focus-visible {
    color: rgb(var(--primary-6));
    background: rgba(var(--primary-6), 0.08);
  }

  .file-entry-directory:hover .file-name,
  .file-entry-directory:focus-visible .file-name {
    color: rgb(var(--primary-6));
  }

  .file-entry-directory:hover .file-entry-icon-folder,
  .file-entry-directory:focus-visible .file-entry-icon-folder {
    color: rgb(var(--primary-6));
  }

  .file-entry-directory:focus-visible {
    box-shadow: 0 0 0 2px rgba(var(--primary-6), 0.18);
  }
}
</style>
