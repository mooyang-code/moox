import { describe, expect, it } from "vitest";
import type { FundSettings } from "@/api/trade/settings";
import {
  bnbReserveHints,
  buildFundSettingsRequest,
  fundSettingsToModel,
  parseAssetList,
  showsLiveOnlyFields,
  validateFundSettingsModel
} from "./fund-settings-form";

// Trade 返回的是补齐了默认值的有效设置，这里照它写一份夹具
const served: FundSettings = {
  reserve_ratio: "0",
  bnb_discount: false,
  bnb_reserve_amount: "0",
  dust_convert_enabled: false,
  dust_convert_interval_days: 15
};

describe("fund settings form", () => {
  it("shows what the server returns and keeps no defaults of its own", () => {
    expect(fundSettingsToModel(served)).toMatchObject({ dust_convert_interval_days: 15 });
    // 没有设置（读取出错，此时禁止保存）时各项留空，不拿前端副本冒充默认值
    expect(fundSettingsToModel()).toMatchObject({
      reserve_ratio: "",
      bnb_reserve_amount: "",
      dust_convert_interval_days: 0
    });
  });

  it("only rejects duplicate asset keys; ranges and sums are left to the server", () => {
    const base = fundSettingsToModel(served);
    expect(validateFundSettingsModel(base)).toBe("");
    expect(validateFundSettingsModel({ ...base, reserve_ratio: "1", bnb_reserve_amount: "10" })).toBe("");
    expect(validateFundSettingsModel({ ...base, stablecoin_margin: [{ asset: "USDT", value: "0.5" }] })).toBe("");
    expect(
      validateFundSettingsModel({
        ...base,
        margin_coins: [
          { asset: "eth", value: "10" },
          { asset: " ETH ", value: "20" }
        ]
      })
    ).toBe("保证金币里的资产 ETH 重复");
    const stable = [
      { asset: "usdt", value: "0.5" },
      { asset: "USDT", value: "0.5" }
    ];
    expect(validateFundSettingsModel({ ...base, stablecoin_margin: stable })).toBe("稳定币保证金里的资产 USDT 重复");
    // 稳定币保证金不显示时不提交，也不检查
    expect(validateFundSettingsModel({ ...base, stablecoin_margin: stable }, { paper: true })).toBe("");
  });

  it("builds an upper-cased request and omits empty groups", () => {
    const model = {
      ...fundSettingsToModel(served),
      stablecoin_margin: [
        { asset: "usdt", value: "0.6" },
        { asset: "usdc", value: "0.4" }
      ],
      arbitrage_base_assets: "btc, eth  sol"
    };
    const request = buildFundSettingsRequest(model);
    expect(request.stablecoin_margin).toEqual({ USDT: "0.6", USDC: "0.4" });
    expect(request.arbitrage_base_assets).toEqual(["BTC", "ETH", "SOL"]);
    expect(request.margin_coins).toBeUndefined();
    expect(parseAssetList("")).toEqual([]);
  });

  it("hides and drops live-only fields for paper and non-Binance combos", () => {
    const stale = fundSettingsToModel({
      ...served,
      reserve_ratio: "0.05",
      bnb_discount: true,
      bnb_reserve_amount: "100",
      dust_convert_enabled: true,
      stablecoin_margin: { USDT: "0.5", USDC: "0.4" }
    });
    for (const scope of [{ paper: true }, { nonBinance: true }]) {
      expect(showsLiveOnlyFields(scope)).toBe(false);
      const request = buildFundSettingsRequest(stale, scope);
      expect(request).toMatchObject({
        reserve_ratio: "0.05",
        bnb_discount: false,
        bnb_reserve_amount: "",
        dust_convert_enabled: false,
        dust_convert_interval_days: 0
      });
      expect(request.stablecoin_margin).toBeUndefined();
    }
    expect(showsLiveOnlyFields()).toBe(true);
  });
});

describe("BNB 保留金额说明", () => {
  it("组合里没有普通账户时只说统一账户的规则", () => {
    for (const scope of [
      {},
      { standardAccount: false },
      { standardAccount: true, paper: true },
      { standardAccount: true, nonBinance: true }
    ]) {
      const hints = bnbReserveHints(scope);
      expect(hints).toHaveLength(1);
      expect(hints[0]).toContain("低于这个金额减 10");
      expect(hints[0]).not.toContain("普通账户");
    }
  });

  it("有普通账户时按账户类型区分：统一账户减 10，普通账户只补现货钱包、一半减 5", () => {
    const hints = bnbReserveHints({ standardAccount: true });
    expect(hints).toHaveLength(2);
    expect(hints[0]).toMatch(/^统一账户：.*低于这个金额减 10/);
    expect(hints[1]).toMatch(/^普通账户：只补现货钱包.*一半减 5/);
  });
});
