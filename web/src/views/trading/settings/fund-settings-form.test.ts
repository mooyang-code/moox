import { describe, expect, it } from "vitest";
import type { FundSettings } from "@/api/trade/settings";
import {
  bnbReserveHints,
  buildFundSettingsRequest,
  fundSettingsToModel,
  marginMonitorHiddenNote,
  parseAssetList,
  showsLiveOnlyFields,
  showsMarginMonitor,
  turnsOffMarginMonitor,
  validateFundSettingsModel,
  withStoredMarginMonitor,
  type FundFormScope,
  type FundSettingsModel
} from "./fund-settings-form";

// Trade 返回的是补齐了默认值的有效设置，这里照它写一份夹具
const served: FundSettings = {
  reserve_ratio: "0",
  bnb_discount: false,
  bnb_reserve_amount: "0",
  dust_convert_enabled: false,
  dust_convert_interval_days: 15,
  margin_ratio_threshold: "0.5",
  unified_mmr_threshold: "1.5",
  margin_reduce_ratio: "0.1",
  margin_monitor_disabled: false
};

describe("fund settings form", () => {
  it("shows what the server returns and keeps no defaults of its own", () => {
    expect(fundSettingsToModel(served)).toMatchObject({
      dust_convert_interval_days: 15,
      margin_ratio_threshold: "0.5",
      unified_mmr_threshold: "1.5",
      margin_reduce_ratio: "0.1"
    });
    // 没有设置（读取出错，此时禁止保存）时各项留空，不拿前端副本冒充默认值
    expect(fundSettingsToModel()).toMatchObject({
      reserve_ratio: "",
      bnb_reserve_amount: "",
      dust_convert_interval_days: 0,
      margin_ratio_threshold: "",
      margin_monitor_disabled: false
    });
  });

  it("only rejects duplicate asset keys; ranges and sums are left to the server", () => {
    const base = fundSettingsToModel(served);
    expect(validateFundSettingsModel(base)).toBe("");
    expect(validateFundSettingsModel({ ...base, reserve_ratio: "1", bnb_reserve_amount: "10", margin_reduce_ratio: "1" })).toBe(
      ""
    );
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

  describe("保证金率监控", () => {
    /** Trade 判定这个组合在保证金率监控范围内 */
    const shown: FundFormScope = { marginMonitorApplicable: true };

    it("显示条件只看 Trade 给出的 margin_monitor_applicable：明确为 true 才显示", () => {
      expect(showsMarginMonitor(shown)).toBe(true);
      // 纯 OKX 或混合生产实盘永续组合：隐藏币安专属项，但显示保证金率监控
      expect(showsMarginMonitor({ nonBinance: true, marginMonitorApplicable: true })).toBe(true);
      expect(showsLiveOnlyFields({ nonBinance: true, marginMonitorApplicable: true })).toBe(false);
      expect(showsMarginMonitor()).toBe(false);
      expect(showsMarginMonitor({ marginMonitorApplicable: false })).toBe(false);
    });

    it("隐藏时只说不在监控范围内，不复述适用规则；模拟盘由整体说明负责", () => {
      expect(marginMonitorHiddenNote(shown)).toBe("");
      expect(marginMonitorHiddenNote({ paper: true })).toBe("");
      expect(marginMonitorHiddenNote({ nonBinance: true, marginMonitorApplicable: false })).toBe(
        "这个组合不在保证金率监控的范围内"
      );
      expect(marginMonitorHiddenNote()).toBe("这个组合不在保证金率监控的范围内");
    });

    it("提交时去掉空白，空值不带字段；开关按所填提交", () => {
      const request = buildFundSettingsRequest({
        ...fundSettingsToModel(served),
        margin_ratio_threshold: " 0.4 ",
        unified_mmr_threshold: "",
        margin_reduce_ratio: "0.2",
        margin_monitor_disabled: true
      });
      expect(request).toMatchObject({
        margin_ratio_threshold: "0.4",
        margin_reduce_ratio: "0.2",
        margin_monitor_disabled: true
      });
      expect(request.unified_mmr_threshold).toBeUndefined();
    });

    const stored: FundSettings = {
      ...served,
      margin_ratio_threshold: "0.2",
      unified_mmr_threshold: "1.3",
      margin_reduce_ratio: "0.3",
      margin_monitor_disabled: true
    };
    const submitWith = (scope: FundFormScope, edited?: FundSettingsModel) =>
      buildFundSettingsRequest(withStoredMarginMonitor(edited ?? fundSettingsToModel(stored), stored, scope), scope);

    it("隐藏时提交库里已存的值，不重置", () => {
      const scopes: FundFormScope[] = [{ paper: true }, {}, { nonBinance: true, marginMonitorApplicable: false }];
      for (const scope of scopes) {
        expect(submitWith(scope)).toMatchObject({
          margin_ratio_threshold: "0.2",
          unified_mmr_threshold: "1.3",
          margin_reduce_ratio: "0.3",
          margin_monitor_disabled: true
        });
      }
    });

    it("隐藏时即使表单里的值被改过（显示状态切到隐藏），也只提交库里已存的值", () => {
      const edited = { ...fundSettingsToModel(stored), margin_ratio_threshold: "9", margin_monitor_disabled: false };
      const request = submitWith({ marginMonitorApplicable: false }, edited);
      expect(request.margin_ratio_threshold).toBe("0.2");
      expect(request.margin_monitor_disabled).toBe(true);
    });

    it("纯 OKX 与混合组合保存不重置阈值：已存 0.2 且关闭监控，改别的项保存后原样提交", () => {
      const scope: FundFormScope = { nonBinance: true, marginMonitorApplicable: true };
      const model = { ...fundSettingsToModel(stored), reserve_ratio: "0.1" };
      expect(validateFundSettingsModel(model, scope)).toBe("");
      expect(submitWith(scope, model)).toMatchObject({
        reserve_ratio: "0.1",
        margin_ratio_threshold: "0.2",
        unified_mmr_threshold: "1.3",
        margin_reduce_ratio: "0.3",
        margin_monitor_disabled: true
      });
    });
  });

  it("只有把监控从开着改成关闭才需要确认；模拟盘、已经关闭、保持开着都不需要", () => {
    const on = { ...served, margin_monitor_disabled: false };
    const off = { ...served, margin_monitor_disabled: true };
    expect(turnsOffMarginMonitor(on, off, false)).toBe(true);
    expect(turnsOffMarginMonitor(undefined, off, false)).toBe(true);
    expect(turnsOffMarginMonitor(off, off, false)).toBe(false);
    expect(turnsOffMarginMonitor(off, on, false)).toBe(false);
    expect(turnsOffMarginMonitor(on, on, false)).toBe(false);
    expect(turnsOffMarginMonitor(on, off, true)).toBe(false);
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
