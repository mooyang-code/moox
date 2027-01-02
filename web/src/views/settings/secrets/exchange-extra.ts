export type ExchangeEnvironment = "production" | "testnet";
export type ExchangeEnvironmentValue = ExchangeEnvironment | "";

export interface ExchangeExtraState {
  /** 空串表示旧密钥未标注环境，编辑保存前需由用户明确选择。 */
  environment: ExchangeEnvironmentValue;
  readonly: boolean;
  passphrase: string;
  hasPassphrase: boolean;
  /** Hyperliquid 主钱包地址（42 位 0x 十六进制 EVM 地址） */
  mainWalletAddress: string;
  /** Hyperliquid 可选 Vault 地址（42 位 0x 十六进制 EVM 地址） */
  vaultAddress: string;
  other: Record<string, string>;
}

const MASKED_EXTRA_VALUE = "******";
const EVM_ADDRESS_PATTERN = /^0[xX][0-9a-fA-F]{40}$/;
const HEX_PRIVATE_KEY_PATTERN = /^(?:0[xX])?([0-9a-fA-F]{64})$/;
const ALL_ZERO_PRIVATE_KEY = /^0{64}$/;

/** 校验并规范化 EVM 钱包地址（0x + 40 位十六进制，统一小写）。 */
export function normalizeEvmAddress(raw: string): string | null {
  const trimmed = raw.trim();
  if (!EVM_ADDRESS_PATTERN.test(trimmed)) return null;
  return `0x${trimmed.slice(2).toLowerCase()}`;
}

/** 校验并规范化 32 字节非全零十六进制私钥（可选 0x 前缀 + 64 位 hex），返回小写 64 位 hex。 */
export function normalizeHexPrivateKey(raw: string): string | null {
  const trimmed = raw.trim();
  const match = HEX_PRIVATE_KEY_PATTERN.exec(trimmed);
  if (!match) return null;
  const body = match[1].toLowerCase();
  if (ALL_ZERO_PRIVATE_KEY.test(body)) return null;
  return body;
}

/** 列表展示交易所密钥的环境标签：缺省环境显式标注“未标注（按生产处理）”。 */
export function exchangeEnvironmentDisplay(extraConfig: string | undefined): { label: string; color: string } {
  const env = parseExchangeExtra(extraConfig).environment;
  if (env === "testnet") return { label: "测试网", color: "arcoblue" };
  if (env === "production") return { label: "生产", color: "green" };
  return { label: "未标注（按生产处理）", color: "orange" };
}

/**
 * 解析交易所密钥的 extra_config（列表接口返回的敏感项 passphrase 已被后端脱敏为 "******"）。
 * 未写明 environment 或值无法识别时保持空串，不静默填成 production。
 */
export function parseExchangeExtra(extraConfig: string | undefined): ExchangeExtraState {
  const state: ExchangeExtraState = {
    environment: "",
    readonly: false,
    passphrase: "",
    hasPassphrase: false,
    mainWalletAddress: "",
    vaultAddress: "",
    other: {}
  };
  if (!extraConfig) return state;
  try {
    const parsed = JSON.parse(extraConfig) as Record<string, unknown>;
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return state;
    for (const [key, raw] of Object.entries(parsed)) {
      if (raw == null) continue;
      const value = String(raw);
      if (key === "environment") {
        const normalized = value.trim().toLowerCase();
        if (normalized === "testnet") {
          state.environment = "testnet";
        } else if (normalized === "production") {
          state.environment = "production";
        }
      } else if (key === "readonly") {
        state.readonly = value.trim().toLowerCase() === "true";
      } else if (key === "passphrase") {
        state.hasPassphrase = value.length > 0;
      } else if (key === "main_wallet_address") {
        state.mainWalletAddress = value.trim();
      } else if (key === "vault_address") {
        state.vaultAddress = value.trim();
      } else {
        state.other[key] = value;
      }
    }
  } catch {
    // 非法 JSON 时保持未标注环境
  }
  return state;
}

/**
 * 序列化交易所密钥的 extra_config。
 * 后端 Trade 将 extra_config 解码为 map[string]string，这里所有值一律写成字符串；
 * environment 必须明确为 production 或 testnet，拒绝静默回退。
 * 编辑 OKX 密钥时 passphrase 留空且原记录已有 passphrase，回传 "******" 让服务端保留原值。
 * Hyperliquid 密钥校验并规范化 main_wallet_address（必填）与 vault_address（可选）为小写 EVM 地址。
 */
export function buildExchangeExtra(input: {
  provider: string;
  environment: ExchangeEnvironmentValue;
  readonly: boolean;
  passphrase: string;
  hasPassphrase: boolean;
  mainWalletAddress?: string;
  vaultAddress?: string;
  other?: Record<string, string>;
}): string {
  if (input.environment !== "production" && input.environment !== "testnet") {
    throw new Error("请明确选择交易所密钥所属环境（生产环境或测试网）");
  }
  const provider = input.provider.trim().toLowerCase();
  const out: Record<string, string> = { ...(input.other ?? {}) };
  out.environment = input.environment;
  if (input.readonly) {
    out.readonly = "true";
  } else {
    delete out.readonly;
  }
  if (provider === "okx") {
    const trimmed = input.passphrase.trim();
    if (trimmed) {
      out.passphrase = trimmed;
    } else if (input.hasPassphrase) {
      out.passphrase = MASKED_EXTRA_VALUE;
    } else {
      delete out.passphrase;
    }
  } else {
    delete out.passphrase;
  }
  if (provider === "hyperliquid") {
    const mainRaw = (input.mainWalletAddress ?? "").trim();
    if (!mainRaw) {
      throw new Error("请输入 Hyperliquid 主钱包地址");
    }
    const normalizedMain = normalizeEvmAddress(mainRaw);
    if (!normalizedMain) {
      throw new Error("Hyperliquid 主钱包地址格式无效，须为 0x 开头的 42 位十六进制 EVM 地址");
    }
    out.main_wallet_address = normalizedMain;
    const vaultRaw = (input.vaultAddress ?? "").trim();
    if (vaultRaw) {
      const normalizedVault = normalizeEvmAddress(vaultRaw);
      if (!normalizedVault) {
        throw new Error("Hyperliquid Vault 地址格式无效，须为 0x 开头的 42 位十六进制 EVM 地址");
      }
      if (normalizedVault === normalizedMain) {
        throw new Error("Hyperliquid Vault 地址不能与主钱包地址相同");
      }
      out.vault_address = normalizedVault;
    } else {
      delete out.vault_address;
    }
  } else {
    delete out.main_wallet_address;
    delete out.vault_address;
  }
  return JSON.stringify(out);
}
