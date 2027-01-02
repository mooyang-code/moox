import { describe, expect, it } from "vitest";
import {
  buildExchangeExtra,
  exchangeEnvironmentDisplay,
  normalizeEvmAddress,
  normalizeHexPrivateKey,
  parseExchangeExtra
} from "./exchange-extra";

describe("交易所密钥 extra_config 结构化读写", () => {
  it("解析生产/测试网、只读、脱敏 passphrase 与其他扩展键；缺失或非法环境保持未标注", () => {
    expect(parseExchangeExtra('{"environment":"testnet","readonly":"true","passphrase":"******","note":"x"}')).toEqual({
      environment: "testnet",
      readonly: true,
      passphrase: "",
      hasPassphrase: true,
      mainWalletAddress: "",
      vaultAddress: "",
      other: { note: "x" }
    });
    expect(parseExchangeExtra('{"environment":"PRODUCTION"}').environment).toBe("production");
    expect(parseExchangeExtra('{"readonly":true}')).toEqual({
      environment: "",
      readonly: true,
      passphrase: "",
      hasPassphrase: false,
      mainWalletAddress: "",
      vaultAddress: "",
      other: {}
    });
    expect(parseExchangeExtra('{"environment":"unknown"}').environment).toBe("");
    expect(parseExchangeExtra(undefined).environment).toBe("");
  });

  it("列表展示环境标签：旧密钥缺省环境显示未标注（按生产处理）", () => {
    expect(exchangeEnvironmentDisplay('{"environment":"production"}')).toEqual({ label: "生产", color: "green" });
    expect(exchangeEnvironmentDisplay('{"environment":"testnet"}')).toEqual({ label: "测试网", color: "arcoblue" });
    expect(exchangeEnvironmentDisplay('{"readonly":"true"}')).toEqual({ label: "未标注（按生产处理）", color: "orange" });
    expect(exchangeEnvironmentDisplay(undefined)).toEqual({ label: "未标注（按生产处理）", color: "orange" });
  });

  it("生成全字符串值的 JSON（兼容后端 map[string]string），未选择环境时拒绝静默写成 production", () => {
    expect(() =>
      buildExchangeExtra({
        provider: "binance",
        environment: "",
        readonly: false,
        passphrase: "",
        hasPassphrase: false
      })
    ).toThrow("请明确选择交易所密钥所属环境");

    const binanceReadonly = JSON.parse(
      buildExchangeExtra({
        provider: "binance",
        environment: "production",
        readonly: true,
        passphrase: "ignored-for-binance",
        hasPassphrase: false
      })
    );
    expect(binanceReadonly).toEqual({ environment: "production", readonly: "true" });
    expect(typeof binanceReadonly.readonly).toBe("string");

    const okxKeep = JSON.parse(
      buildExchangeExtra({
        provider: "okx",
        environment: "testnet",
        readonly: false,
        passphrase: "",
        hasPassphrase: true,
        other: { tag: "demo" }
      })
    );
    expect(okxKeep).toEqual({ tag: "demo", environment: "testnet", passphrase: "******" });

    const okxUpdate = JSON.parse(
      buildExchangeExtra({
        provider: "okx",
        environment: "production",
        readonly: false,
        passphrase: "new-pass",
        hasPassphrase: true
      })
    );
    expect(okxUpdate).toEqual({ environment: "production", passphrase: "new-pass" });
  });

  it("支持 Hyperliquid 主钱包地址与可选 Vault 地址的解析、校验与小写规范化", () => {
    const mixedMain = "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01";
    const mixedVault = "0x1234567890AbCdEf1234567890aBcDeF12345678";
    expect(normalizeEvmAddress(mixedMain)).toBe(mixedMain.toLowerCase());
    expect(normalizeEvmAddress("0x1234")).toBeNull();

    const parsed = parseExchangeExtra(
      `{"environment":"production","main_wallet_address":"${mixedMain}","vault_address":"${mixedVault}"}`
    );
    expect(parsed.mainWalletAddress).toBe(mixedMain);
    expect(parsed.vaultAddress).toBe(mixedVault);
    expect(parsed.other).toEqual({});

    const built = JSON.parse(
      buildExchangeExtra({
        provider: "hyperliquid",
        environment: "production",
        readonly: false,
        passphrase: "",
        hasPassphrase: false,
        mainWalletAddress: `  ${mixedMain}  `,
        vaultAddress: ` ${mixedVault} `
      })
    );
    expect(built).toEqual({
      environment: "production",
      main_wallet_address: mixedMain.toLowerCase(),
      vault_address: mixedVault.toLowerCase()
    });

    const builtNoVault = JSON.parse(
      buildExchangeExtra({
        provider: "hyperliquid",
        environment: "testnet",
        readonly: false,
        passphrase: "",
        hasPassphrase: false,
        mainWalletAddress: mixedMain,
        vaultAddress: "   "
      })
    );
    expect(builtNoVault).toEqual({
      environment: "testnet",
      main_wallet_address: mixedMain.toLowerCase()
    });

    expect(() =>
      buildExchangeExtra({
        provider: "hyperliquid",
        environment: "production",
        readonly: false,
        passphrase: "",
        hasPassphrase: false,
        mainWalletAddress: ""
      })
    ).toThrow("主钱包地址");

    expect(() =>
      buildExchangeExtra({
        provider: "hyperliquid",
        environment: "production",
        readonly: false,
        passphrase: "",
        hasPassphrase: false,
        mainWalletAddress: "0xinvalid"
      })
    ).toThrow("格式无效");

    expect(() =>
      buildExchangeExtra({
        provider: "hyperliquid",
        environment: "production",
        readonly: false,
        passphrase: "",
        hasPassphrase: false,
        mainWalletAddress: mixedMain,
        vaultAddress: "0xbad"
      })
    ).toThrow("Vault 地址格式无效");

    expect(() =>
      buildExchangeExtra({
        provider: "hyperliquid",
        environment: "production",
        readonly: false,
        passphrase: "",
        hasPassphrase: false,
        mainWalletAddress: mixedMain,
        vaultAddress: mixedMain.toUpperCase()
      })
    ).toThrow("不能与主钱包地址相同");
  });

  it("校验 Hyperliquid 32 字节非全零十六进制私钥", () => {
    const body = "a1b2c3d4".repeat(8);
    expect(normalizeHexPrivateKey(`  0x${body.toUpperCase()}  `)).toBe(body);
    expect(normalizeHexPrivateKey(body)).toBe(body);
    expect(normalizeHexPrivateKey("0x" + "0".repeat(64))).toBeNull();
    expect(normalizeHexPrivateKey("0".repeat(64))).toBeNull();
    expect(normalizeHexPrivateKey("0x1234")).toBeNull();
    expect(normalizeHexPrivateKey("0x" + "g".repeat(64))).toBeNull();
  });
});
