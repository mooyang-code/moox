import { describe, expect, it } from "vitest";
import { AccountEnvironment, type LogicalAccount } from "@/api/trade/types";
import { exposureBarGeometry, exposureBarScale, isCryptoSpace, settlementOptionsForEnv } from "./exposure-model";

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

  it("scales inline bars so the threshold line always fits and draws long right, short left", () => {
    const items = [
      { asset: "BTC", equity_ratio: "0.4" },
      { asset: "DOGE", equity_ratio: "-0.05" }
    ] as never;
    expect(exposureBarScale(items, 0.3)).toBeCloseTo(0.4);
    expect(exposureBarScale([], 0.3)).toBeCloseTo(0.375);
    expect(exposureBarScale(undefined, null)).toBeCloseTo(0.1);

    expect(exposureBarGeometry(0.2, 0.4, 100)).toEqual({ x: 100, width: 50, long: true });
    expect(exposureBarGeometry(-0.1, 0.4, 100)).toEqual({ x: 75, width: 25, long: false });
    expect(exposureBarGeometry(0.8, 0.4, 100)).toEqual({ x: 100, width: 100, long: true });
    expect(exposureBarGeometry(null, 0.4, 100)).toBeNull();
  });
});
