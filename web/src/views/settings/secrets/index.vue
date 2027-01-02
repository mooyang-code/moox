<template>
  <div class="moox-page">
    <div class="moox-inner">
      <div class="page-head">
        <h2>密钥管理</h2>
        <a-space wrap>
          <a-input-search
            v-model="filters.keyword"
            placeholder="搜索名称或描述"
            style="width: 240px"
            allow-clear
            @search="onSearch"
            @clear="onSearch"
          />
          <a-select v-model="filters.category" placeholder="分类" style="width: 140px" allow-clear @change="onSearch">
            <a-option v-for="item in categoryOptions" :key="item.value" :value="item.value">{{ item.label }}</a-option>
          </a-select>
          <a-select v-model="filters.status" placeholder="状态" style="width: 120px" allow-clear @change="onSearch">
            <a-option value="active">启用</a-option>
            <a-option value="inactive">禁用</a-option>
          </a-select>
          <a-button type="primary" status="success" @click="openCreate">
            <template #icon><icon-plus /></template>
            新建密钥
          </a-button>
          <a-button @click="rootCaVisible = true">
            <template #icon><icon-safe /></template>
            HTTPS 根证书
          </a-button>
          <a-button @click="openExport">
            <template #icon><icon-download /></template>
            导出全部
          </a-button>
          <a-button @click="openImport">
            <template #icon><icon-upload /></template>
            导入
          </a-button>
        </a-space>
      </div>

      <a-table
        row-key="secret_id"
        size="small"
        :bordered="{ cell: true }"
        :loading="loading"
        :data="rows"
        :pagination="pagination"
        :scroll="{ x: 'max-content' }"
        @page-change="onPageChange"
        @page-size-change="onPageSizeChange"
      >
        <template #columns>
          <a-table-column title="名称" data-index="name" :width="180" />
          <a-table-column title="分类" :width="100">
            <template #cell="{ record }">
              <a-tag size="small" :color="categoryColor(record.category)">{{ categoryLabel(record.category) }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="提供方" :width="200">
            <template #cell="{ record }">
              <a-space size="mini" wrap>
                <span>{{ record.provider || "-" }}</span>
                <template v-if="record.category === 'exchange'">
                  <a-tag size="small" :color="exchangeEnvironmentDisplay(record.extra_config).color">
                    {{ exchangeEnvironmentDisplay(record.extra_config).label }}
                  </a-tag>
                  <a-tag v-if="isReadonlySecret(record.extra_config)" size="small" color="gold">只读</a-tag>
                </template>
              </a-space>
            </template>
          </a-table-column>
          <a-table-column title="类型" data-index="secret_type" :width="110" />
          <a-table-column title="标识 (Key ID)" data-index="key_id" :width="200" :ellipsis="true" :tooltip="true" />
          <a-table-column title="密钥值" :width="140">
            <template #cell>
              <a-space>
                <span>******</span>
                <a-tooltip content="密钥已加密存储，列表不展示明文">
                  <icon-info-circle />
                </a-tooltip>
              </a-space>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="90">
            <template #cell="{ record }">
              <StatusMark :tone="record.status === 'active' ? 'ok' : ''">
                {{ record.status === "active" ? "启用" : "禁用" }}
              </StatusMark>
            </template>
          </a-table-column>
          <a-table-column title="创建人" data-index="creator" :width="100" />
          <a-table-column title="更新时间" :width="180">
            <template #cell="{ record }">{{ formatInstant(record.updated_at, "UTC") }}</template>
          </a-table-column>
          <a-table-column title="操作" :width="260" align="center" :fixed="'right'">
            <template #cell="{ record }">
              <a-space>
                <a-button v-if="canTestConnection(record)" size="mini" type="text" @click="openTestConnection(record)">
                  测试连接
                </a-button>
                <a-popconfirm :content="secretToggleText(record)" @ok="toggleStatus(record)">
                  <a-button size="mini" type="text">
                    {{ record.status === "active" ? "禁用" : "启用" }}
                  </a-button>
                </a-popconfirm>
                <a-button size="mini" type="text" @click="openEdit(record)">编辑</a-button>
                <a-popconfirm :content="secretDeleteText(record)" :ok-button-props="{ status: 'danger' }" @ok="remove(record)">
                  <a-button size="mini" type="text" status="danger">删除</a-button>
                </a-popconfirm>
              </a-space>
            </template>
          </a-table-column>
        </template>
      </a-table>

      <!-- 新增/编辑弹窗 -->
      <a-modal
        v-model:visible="visible"
        width="min(720px, 100vw)"
        :title="modalTitle"
        @before-ok="submit"
        @cancel="visible = false"
      >
        <a-form :model="form" auto-label-width>
          <a-form-item field="name" label="名称" required>
            <a-input v-model="form.name" placeholder="例如：交易所-生产环境" />
          </a-form-item>
          <a-form-item field="category" label="分类" required>
            <a-select v-model="form.category" :disabled="editingHyperliquid" placeholder="选择分类" @change="onCategoryChange">
              <a-option v-for="item in categoryOptions" :key="item.value" :value="item.value">{{ item.label }}</a-option>
            </a-select>
          </a-form-item>
          <a-form-item field="provider" :label="isExchangeCategory ? '交易所' : '提供方'" :required="isExchangeCategory">
            <a-select
              v-if="isExchangeCategory"
              v-model="form.provider"
              :disabled="editingHyperliquid"
              allow-create
              placeholder="选择交易所"
            >
              <a-option value="binance">币安 (binance)</a-option>
              <a-option value="okx">OKX (okx)</a-option>
              <a-option value="hyperliquid">Hyperliquid (hyperliquid)</a-option>
            </a-select>
            <a-input v-else v-model="form.provider" :disabled="editingHyperliquid" placeholder="例如：tencent / s3 / mysql" />
          </a-form-item>
          <a-form-item v-if="isExchangeCategory" field="environment" label="环境" required>
            <a-radio-group v-model="exchangeExtra.environment">
              <a-radio value="production">生产环境</a-radio>
              <a-radio value="testnet">测试网</a-radio>
            </a-radio-group>
            <template v-if="editing && !exchangeExtra.environment" #extra>
              该旧密钥未标注环境（历史默认按生产处理），保存前请明确选择生产环境或测试网
            </template>
          </a-form-item>
          <a-form-item v-if="isExchangeCategory" field="readonly" label="用途">
            <a-checkbox v-model="exchangeExtra.readonly"> 只读密钥（仅用于行情与下架检测，不能建交易账户） </a-checkbox>
          </a-form-item>
          <a-form-item v-if="!isExchangeCategory" field="secret_type" label="类型">
            <a-select v-model="form.secret_type" placeholder="选择类型">
              <a-option value="api_key">API 密钥对</a-option>
              <a-option value="password">密码</a-option>
              <a-option value="token">访问令牌</a-option>
              <a-option value="certificate">证书</a-option>
              <a-option value="ssh_key">SSH 密钥</a-option>
              <a-option value="other">其他</a-option>
            </a-select>
          </a-form-item>
          <a-form-item
            field="key_id"
            :label="isHyperliquidProvider ? 'Agent Wallet 地址（可选）' : isExchangeCategory ? 'API Key' : '标识 (Key ID)'"
            :required="isExchangeCategory && !isHyperliquidProvider"
            :help="editing ? '密钥材料创建后不可修改。要更换：新建一条，把用它的地方改过去，再删掉旧的' : undefined"
          >
            <a-input
              v-model="form.key_id"
              :disabled="editing"
              :placeholder="
                isHyperliquidProvider
                  ? '可选：Agent Wallet 公钥地址（0x...）'
                  : isExchangeCategory
                    ? '输入交易所 API Key'
                    : '公开标识，如 SecretId / 用户名 / API Key'
              "
            />
          </a-form-item>
          <a-form-item
            field="secret_value"
            :label="isHyperliquidProvider ? 'Agent Wallet 私钥' : isExchangeCategory ? 'Secret Key' : '密钥值'"
            :required="!editing"
          >
            <a-input-password
              v-model="form.secret_value"
              :disabled="editing"
              :placeholder="
                editing
                  ? '创建后不可修改'
                  : isHyperliquidProvider
                    ? '输入 Hyperliquid Agent Wallet 私钥（加密存储，不回显）'
                    : isExchangeCategory
                      ? '输入交易所 Secret Key'
                      : '输入密钥值'
              "
              allow-clear
            />
          </a-form-item>
          <a-form-item
            v-if="isExchangeCategory && isHyperliquidProvider"
            field="main_wallet_address"
            label="主钱包地址"
            required
            :help="
              editing
                ? '主钱包地址创建后不可修改'
                : '必填 0x 开头的 42 位 EVM 主钱包地址；同一环境下有效交易账户（主账户/Vault 地址）与 Agent Wallet 私钥均不可重复绑定'
            "
          >
            <a-input v-model="exchangeExtra.mainWalletAddress" :disabled="editing" placeholder="输入 0x 开头的 42 位主钱包地址" />
          </a-form-item>
          <a-form-item
            v-if="isExchangeCategory && isHyperliquidProvider"
            field="vault_address"
            label="Vault 地址（可选）"
            :help="
              editing
                ? 'Vault 地址创建后不可修改'
                : '可选 0x 开头的 42 位 EVM Vault 地址（不能与主钱包地址相同）；主账户与 Vault 独立共存时须分别使用不同的 Agent Wallet 私钥'
            "
          >
            <a-input
              v-model="exchangeExtra.vaultAddress"
              :disabled="editing"
              placeholder="可选：输入 0x 开头的 42 位 Vault 地址"
            />
          </a-form-item>
          <a-form-item v-if="isExchangeCategory && isOkxProvider" field="passphrase" label="Passphrase" :required="!editing">
            <a-input-password
              v-model="exchangeExtra.passphrase"
              :disabled="editing"
              :placeholder="editing ? '创建后不可修改' : '输入 OKX 创建 API 时设置的口令'"
              allow-clear
            />
          </a-form-item>
          <a-form-item
            v-if="!isExchangeCategory"
            field="extra_config"
            label="额外配置"
            :help="editing ? '其中 passphrase/password/secret/token/private 等敏感字段创建后不可修改，其余字段可以改' : undefined"
          >
            <a-textarea
              v-model="form.extra_config"
              :auto-size="{ minRows: 2, maxRows: 5 }"
              placeholder="JSON 格式，用于存储额外参数"
            />
          </a-form-item>
          <a-form-item field="description" label="描述">
            <a-textarea v-model="form.description" :auto-size="{ minRows: 2, maxRows: 4 }"></a-textarea>
          </a-form-item>
        </a-form>
      </a-modal>

      <!-- 交易所密钥的测试连接：只读检测账户类型和权限，不下单、不落库 -->
      <inspection-test-dialog
        v-model:visible="testVisible"
        :secret-id="testSecret.secretId"
        :secret-name="testSecret.name"
        :provider="testSecret.provider"
        :extra-config="testSecret.extraConfig"
      />

      <!-- 换了主机登录时用来安装 HTTPS 信任：下载根证书、核对指纹、各系统的安装命令 -->
      <root-ca-dialog v-model:visible="rootCaVisible" />

      <!-- 导出：全部密钥连同明文用口令加密成迁移包，在服务端完成，浏览器只拿到密文 -->
      <a-modal
        v-model:visible="exportVisible"
        width="min(560px, 100vw)"
        title="导出全部密钥"
        ok-text="导出"
        :ok-loading="exporting"
        @before-ok="submitExport"
        @close="resetExport"
      >
        <a-alert type="warning" class="transfer-alert">
          迁移包包含全部密钥的明文，用下面的口令加密；在新环境“导入”时需要同一口令。 口令丢失无法找回，迁移包和口令请分开保管。
        </a-alert>
        <a-form :model="exportForm" auto-label-width>
          <a-form-item field="passphrase" label="导出口令" required :help="`至少 ${MIN_PASSPHRASE_LENGTH} 个字符`">
            <a-input-password v-model="exportForm.passphrase" autocomplete="new-password" allow-clear />
          </a-form-item>
          <a-form-item field="confirm" label="确认口令" required>
            <a-input-password v-model="exportForm.confirm" autocomplete="new-password" allow-clear />
          </a-form-item>
        </a-form>
      </a-modal>

      <!-- 导入：按 secret_id 导入迁移包，引用这些密钥的配置迁移后仍然有效 -->
      <a-modal
        v-model:visible="importVisible"
        width="min(600px, 100vw)"
        title="导入密钥"
        :ok-text="importResult ? '完成' : '导入'"
        :ok-loading="importing"
        :hide-cancel="!!importResult"
        @before-ok="submitImport"
        @close="resetImport"
      >
        <template v-if="importResult">
          <a-result status="success" :title="importSummary(importResult)" class="transfer-result" />
          <div v-if="importResult.skipped?.length" class="transfer-list">
            <strong>已存在、未覆盖：</strong>{{ importResult.skipped.join("、") }}
          </div>
          <div v-if="importResult.failed?.length" class="transfer-list is-failed">
            <strong>导入失败：</strong>
            <div v-for="item in importResult.failed" :key="item">{{ item }}</div>
          </div>
        </template>
        <a-form v-else :model="importForm" auto-label-width>
          <a-form-item label="迁移包" required>
            <a-space>
              <a-button @click="pickFile">选择文件</a-button>
              <span class="transfer-file">{{ importForm.fileName || "从密钥管理“导出全部”得到的 .json 文件" }}</span>
            </a-space>
            <input ref="fileInput" type="file" accept=".json,application/json" hidden @change="onFileChange" />
          </a-form-item>
          <a-form-item field="passphrase" label="导出口令" required>
            <a-input-password v-model="importForm.passphrase" autocomplete="off" allow-clear />
          </a-form-item>
          <a-form-item field="overwrite" label="已存在时">
            <a-radio-group v-model="importForm.overwrite">
              <a-radio :value="false">跳过</a-radio>
              <a-radio :value="true">用迁移包覆盖</a-radio>
            </a-radio-group>
          </a-form-item>
        </a-form>
      </a-modal>
    </div>
  </div>
</template>

<script setup lang="ts">
import StatusMark from "@/views/trading/accounts/shared/status-mark.vue";
import { computed, onMounted, reactive, ref } from "vue";
import { Message } from "@arco-design/web-vue";
import {
  listSecrets,
  createSecret,
  updateSecret,
  deleteSecret,
  toggleSecretStatus,
  exportSecrets,
  importSecrets,
  type ImportSecretsRsp,
  type Secret
} from "@/api/admin/secret";
import { reportError } from "@/api/http";
import RootCaDialog from "@/components/root-ca/root-ca-dialog.vue";
import InspectionTestDialog from "@/components/trade-inspection/inspection-test-dialog.vue";
import { canTestConnection, isReadonlySecret } from "@/components/trade-inspection/inspection-request";
import { defaultPagination } from "@/views/data/shared/metadata-utils";
import { formatInstant } from "@/utils/time-zone";
import {
  buildExchangeExtra,
  exchangeEnvironmentDisplay,
  normalizeEvmAddress,
  normalizeHexPrivateKey,
  parseExchangeExtra,
  type ExchangeExtraState
} from "./exchange-extra";
import { extraConfigError } from "./extra-config";
import { secretDeleteText, secretToggleText } from "./secret-actions";
import { MIN_PASSPHRASE_LENGTH, exportFileName, importSummary, passphraseError, saveTextFile } from "./secret-transfer";

defineOptions({ name: "SettingsSecrets" });

const rows = ref<Secret[]>([]);
const loading = ref(false);
const visible = ref(false);
const editing = ref(false);
const editingHyperliquid = ref(false);
const pagination = reactive(defaultPagination());

const filters = reactive({
  keyword: "",
  category: "",
  status: ""
});

// 这里只有用户录入的密钥；主机 SSH 凭据随主机登记保存，EventBus 令牌由部署工具管理，都不在本页。
const categoryOptions = [
  { label: "交易所", value: "exchange" },
  { label: "云账号", value: "cloud" },
  { label: "其他", value: "other" }
];

function categoryLabel(value: string) {
  return categoryOptions.find(o => o.value === value)?.label || value;
}

function categoryColor(value: string) {
  const map: Record<string, string> = {
    exchange: "orange",
    cloud: "blue",
    other: "gray"
  };
  return map[value] || "gray";
}

const form = reactive({
  secret_id: "",
  name: "",
  description: "",
  category: "exchange",
  provider: "binance",
  secret_type: "api_key",
  key_id: "",
  secret_value: "",
  extra_config: "{}"
});

const exchangeExtra = reactive<ExchangeExtraState>({
  environment: "",
  readonly: false,
  passphrase: "",
  hasPassphrase: false,
  mainWalletAddress: "",
  vaultAddress: "",
  other: {}
});

const isExchangeCategory = computed(() => form.category === "exchange");
const isOkxProvider = computed(() => isExchangeCategory.value && form.provider.trim().toLowerCase() === "okx");
const isHyperliquidProvider = computed(() => isExchangeCategory.value && form.provider.trim().toLowerCase() === "hyperliquid");

const testVisible = ref(false);
const testSecret = reactive({ secretId: "", name: "", provider: "", extraConfig: "" });

function openTestConnection(record: Secret) {
  Object.assign(testSecret, {
    secretId: record.secret_id ?? "",
    name: record.name,
    provider: record.provider ?? "",
    extraConfig: record.extra_config ?? ""
  });
  testVisible.value = true;
}

const modalTitle = computed(() => (editing.value ? "编辑密钥" : "新建密钥"));

async function load() {
  loading.value = true;
  try {
    const rsp = await listSecrets({
      keyword: filters.keyword || undefined,
      category: filters.category || undefined,
      status: filters.status || undefined,
      page: { page: pagination.current, size: pagination.pageSize }
    });
    rows.value = rsp.secrets || [];
    pagination.total = Number(rsp.page_result?.total ?? 0);
  } finally {
    loading.value = false;
  }
}

function onSearch() {
  pagination.current = 1;
  load();
}

function resetForm() {
  Object.assign(form, {
    secret_id: "",
    name: "",
    description: "",
    category: "exchange",
    provider: "binance",
    secret_type: "api_key",
    key_id: "",
    secret_value: "",
    extra_config: "{}"
  });
  Object.assign(exchangeExtra, parseExchangeExtra(undefined));
}

function onCategoryChange() {
  if (form.category === "exchange") {
    form.secret_type = "api_key";
    if (!form.provider.trim()) form.provider = "binance";
    Object.assign(exchangeExtra, parseExchangeExtra(form.extra_config));
  }
}

function openCreate() {
  editing.value = false;
  editingHyperliquid.value = false;
  resetForm();
  visible.value = true;
}

function openEdit(record: Secret) {
  editing.value = true;
  editingHyperliquid.value = record.category === "exchange" && (record.provider || "").trim().toLowerCase() === "hyperliquid";
  Object.assign(form, {
    secret_id: record.secret_id || "",
    name: record.name || "",
    description: record.description || "",
    category: record.category || "exchange",
    provider: record.provider || "",
    secret_type: record.secret_type || "api_key",
    key_id: record.key_id || "",
    secret_value: "",
    extra_config: record.extra_config || "{}"
  });
  Object.assign(exchangeExtra, parseExchangeExtra(record.extra_config));
  visible.value = true;
}

async function submit(): Promise<boolean> {
  if (!form.name) {
    Message.warning("请填写密钥名称");
    return false;
  }
  if (!form.category) {
    Message.warning("请选择分类");
    return false;
  }
  if (!editing.value && !form.secret_value) {
    Message.warning("请输入密钥值");
    return false;
  }
  let provider = form.provider.trim();
  let secretType = form.secret_type;
  let extraConfig = form.extra_config;
  let keyId = form.key_id.trim();
  let secretValue = form.secret_value;
  if (isExchangeCategory.value) {
    provider = provider.toLowerCase();
    if (!provider) {
      Message.warning("请选择交易所");
      return false;
    }
    if (!exchangeExtra.environment) {
      Message.warning("请选择交易所密钥所属环境（生产环境或测试网）");
      return false;
    }
    if (provider === "hyperliquid") {
      if (keyId) {
        const normalizedKeyId = normalizeEvmAddress(keyId);
        if (!normalizedKeyId) {
          Message.warning(
            "Hyperliquid Agent Wallet 地址（key_id）格式无效，须留空或填写 0x 开头的 42 位 EVM 地址，切勿将私钥填入此项"
          );
          return false;
        }
        const normalizedMain = normalizeEvmAddress(exchangeExtra.mainWalletAddress);
        if (normalizedMain && normalizedKeyId === normalizedMain) {
          Message.warning("Hyperliquid Agent Wallet 地址（key_id）不能与主钱包地址相同，请使用独立的 API Agent Wallet");
          return false;
        }
        const normalizedVault = exchangeExtra.vaultAddress.trim() ? normalizeEvmAddress(exchangeExtra.vaultAddress) : null;
        if (normalizedVault && normalizedKeyId === normalizedVault) {
          Message.warning("Hyperliquid Agent Wallet 地址（key_id）不能与 Vault 地址相同，请使用独立的 API Agent Wallet");
          return false;
        }
        keyId = normalizedKeyId;
      }
      if (!editing.value) {
        if (!normalizeHexPrivateKey(secretValue)) {
          Message.warning("Hyperliquid Agent Wallet 私钥格式无效，须为 32 字节非全零十六进制私钥（64 位 hex，可选 0x 前缀）");
          return false;
        }
        secretValue = secretValue.trim();
      }
    } else if (!keyId) {
      Message.warning("请输入 API Key");
      return false;
    }
    // 编辑时 Passphrase 输入框被禁用（密钥材料创建后不可修改），不再要求重新填写；
    // 旧记录缺 passphrase 的话，这类历史数据只能删除后重新创建来补上。
    if (provider === "okx" && !editing.value && !exchangeExtra.passphrase.trim()) {
      Message.warning("OKX 交易所密钥请填写 Passphrase");
      return false;
    }
    secretType = "api_key";
    try {
      extraConfig = buildExchangeExtra({
        provider,
        environment: exchangeExtra.environment,
        readonly: exchangeExtra.readonly,
        passphrase: exchangeExtra.passphrase,
        hasPassphrase: exchangeExtra.hasPassphrase,
        mainWalletAddress: exchangeExtra.mainWalletAddress,
        vaultAddress: exchangeExtra.vaultAddress,
        other: exchangeExtra.other
      });
    } catch (error) {
      Message.warning(error instanceof Error ? error.message : "交易所额外配置无效");
      return false;
    }
  } else {
    // 非交易所类别：额外配置留空或是 JSON 对象
    const problem = extraConfigError(extraConfig);
    if (problem) {
      Message.warning(problem);
      return false;
    }
  }
  try {
    if (editing.value) {
      // 整体更新：除密钥值外各字段都按表单写入，描述、标识清空即清空；密钥值留空表示不修改。
      await updateSecret({
        secret_id: form.secret_id,
        name: form.name,
        description: form.description,
        key_id: keyId,
        secret_value: secretValue || undefined,
        extra_config: extraConfig,
        category: form.category,
        provider,
        secret_type: secretType
      });
      Message.success("密钥已更新");
    } else {
      await createSecret({
        name: form.name,
        description: form.description,
        category: form.category,
        provider,
        secret_type: secretType,
        key_id: keyId,
        secret_value: secretValue,
        extra_config: extraConfig
      });
      Message.success("密钥已创建");
    }
    await load();
    return true;
  } catch (error) {
    // 失败原因在这里提示一次。
    reportError(error);
    return false;
  }
}

async function remove(record: Secret) {
  if (!record.secret_id) {
    Message.warning("密钥标识缺失，无法删除");
    return;
  }
  await deleteSecret(record.secret_id);
  Message.success("密钥已删除");
  await load();
}

async function toggleStatus(record: Secret) {
  if (!record.secret_id) {
    Message.warning("密钥标识缺失，无法操作");
    return;
  }
  const newStatus = record.status === "active" ? "inactive" : "active";
  await toggleSecretStatus(record.secret_id, newStatus);
  Message.success(newStatus === "active" ? "已启用" : "已禁用");
  await load();
}

function onPageChange(page: number) {
  pagination.current = page;
  load();
}

function onPageSizeChange(pageSize: number) {
  pagination.current = 1;
  pagination.pageSize = pageSize;
  load();
}

const rootCaVisible = ref(false);

const exportVisible = ref(false);
const exporting = ref(false);
const exportForm = reactive({ passphrase: "", confirm: "" });

function openExport() {
  resetExport();
  exportVisible.value = true;
}

function resetExport() {
  Object.assign(exportForm, { passphrase: "", confirm: "" });
}

async function submitExport(): Promise<boolean> {
  const error = passphraseError(exportForm.passphrase, exportForm.confirm);
  if (error) {
    Message.warning(error);
    return false;
  }
  exporting.value = true;
  try {
    const rsp = await exportSecrets(exportForm.passphrase);
    saveTextFile(exportFileName(new Date()), rsp.bundle);
    Message.success(`已导出 ${rsp.count || 0} 个密钥`);
    resetExport();
    return true;
  } catch (error) {
    reportError(error);
    return false;
  } finally {
    exporting.value = false;
  }
}

const importVisible = ref(false);
const importing = ref(false);
const importResult = ref<ImportSecretsRsp | null>(null);
const fileInput = ref<HTMLInputElement>();
const importForm = reactive({ fileName: "", bundle: "", passphrase: "", overwrite: false });

function openImport() {
  resetImport();
  importVisible.value = true;
}

function resetImport() {
  importResult.value = null;
  Object.assign(importForm, { fileName: "", bundle: "", passphrase: "", overwrite: false });
  if (fileInput.value) fileInput.value.value = "";
}

function pickFile() {
  fileInput.value?.click();
}

async function onFileChange(event: Event) {
  const file = (event.target as HTMLInputElement).files?.[0];
  if (!file) return;
  importForm.fileName = file.name;
  importForm.bundle = await file.text();
}

async function submitImport(): Promise<boolean> {
  if (importResult.value) return true;
  if (!importForm.bundle) {
    Message.warning("请选择迁移包文件");
    return false;
  }
  if (!importForm.passphrase) {
    Message.warning("请输入导出时设置的口令");
    return false;
  }
  importing.value = true;
  try {
    importResult.value = await importSecrets({
      bundle: importForm.bundle,
      passphrase: importForm.passphrase,
      overwrite: importForm.overwrite
    });
    importForm.passphrase = "";
    await load();
  } catch (error) {
    // 口令错误、文件不对等在这里提示；弹窗保持打开以便重试。
    reportError(error);
  } finally {
    importing.value = false;
  }
  return false;
}

onMounted(load);
</script>

<style scoped>
.page-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: var(--moox-space-toolbar-table);
}

.page-head h2 {
  margin: 0;
  font-size: 20px;
  font-weight: 600;
}

.transfer-alert {
  margin-bottom: 16px;
}

.transfer-file {
  color: var(--color-text-3);
}

.transfer-result {
  padding: 8px 0 16px;
}

.transfer-list {
  margin-top: 8px;
  color: var(--color-text-2);
  line-height: 1.8;
}

.transfer-list.is-failed {
  color: rgb(var(--red-6));
}

@media (max-width: 900px) {
  .page-head {
    align-items: stretch;
    flex-direction: column;
  }
  .page-head :deep(.arco-space) {
    justify-content: flex-end;
  }
}
</style>
