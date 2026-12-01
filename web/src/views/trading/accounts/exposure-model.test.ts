import { describe, expect, it } from "vitest";
import { AccountEnvironment, type LogicalAccount, type QueryCrossAccountExposureRsp } from "@/api/trade/types";
import { buildExposureBarSpec, isCryptoSpace, settlementOptionsForEnv, toExposureBarData } from "./exposure-model";

describe("exposure-model", () => {
  it("recognizes crypto space case-insensitively and extracts unique settlement assets per environment", () => {
    expect(isCryptoSpace("crypto")).toBe(true);
    expect(isCryptoSpace("CRYPTO")).toBe(true);
    expect(isCryptoSpace("stockcn")).toBe(false);
    expect(isCryptoSpace(undefined)).toBe(false);

    const logicals = [
      { logical_account_id: "1", environment: AccountEnvironment.PAPER, settlement_asset: "USDC" },
      { logical_account_id: "2", environment: AccountEnvironment.PAPER, settlement_asset: "USDT" },
      { logical_account_id: "3", environment: AccountEnvironment.PAPER, settlement_asset: "USDT" },
      { logical_account_id: "4", environment: AccountEnvironment.PRODUCTION, settlement_asset: "BTC" }
    ] as LogicalAccount[];
    expect(settlementOptionsForEnv(logicals, "paper")).toEqual(["USDC", "USDT"]);
    expect(settlementOptionsForEnv(logicals, "prod")).toEqual(["BTC"]);
  });

  it("attaches direction-appropriate threshold markLines with autoRange/clip and omits opposite side on one-sided portfolios", () => {
    const rsp: QueryCrossAccountExposureRsp = {
      ret_info: { code: 0, msg: "ok" },
      settlement_asset: "USDT",
      total_equity: "10000",
      total_equity_incomplete: false,
      concentration_threshold: "0.30",
      items: [
        {
          asset: "ETH",
          signed_quantity: "-2",
          net_notional: "-6000",
          gross_notional: "6000",
          long_notional: "0",
          short_notional: "6000",
          logical_account_count: 1,
          equity_ratio: "-0.6",
          exceeds_threshold: true
        },
        {
          asset: "BTC",
          signed_quantity: "0.05",
          net_notional: "3000",
          gross_notional: "3000",
          long_notional: "3000",
          short_notional: "0",
          logical_account_count: 2,
          equity_ratio: "0.3",
          exceeds_threshold: false
        }
      ]
    };

    const data = toExposureBarData(rsp.items);
    expect(data.map(d => d.asset)).toEqual(["ETH", "BTC"]);

    const bothSpec = buildExposureBarSpec(rsp) as Record<string, any>;
    expect(bothSpec.type).toBe("bar");
    expect(bothSpec.markLine).toHaveLength(2);
    expect(bothSpec.markLine[0]).toMatchObject({ x: 3000, clip: true });
    expect(bothSpec.markLine[1]).toMatchObject({ x: -3000, clip: true });
    expect(bothSpec.axes[1]).toMatchObject({ softMin: -3000, softMax: 3000 });

    // 纯多头组合不应画负侧阈值线（避免越界绘制到 Y 轴左侧）
    const longOnlySpec = buildExposureBarSpec({ ...rsp, items: [rsp.items![1]] }) as Record<string, any>;
    expect(longOnlySpec.markLine).toHaveLength(1);
    expect(longOnlySpec.markLine[0].x).toBe(3000);
    expect(longOnlySpec.axes[1].softMax).toBe(3000);
    expect(longOnlySpec.axes[1].softMin).toBeUndefined();

    const incompleteSpec = buildExposureBarSpec({ ...rsp, total_equity_incomplete: true });
    expect(incompleteSpec?.markLine).toBeUndefined();
  });
});
