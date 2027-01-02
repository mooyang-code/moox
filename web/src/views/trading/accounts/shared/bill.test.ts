import { describe, expect, it } from "vitest";
import { amountClass, defaultBillRange, billRangeError, billTypeLabel } from "./bill";

describe("account bill helpers", () => {
  it("labels bill types and falls back to the raw value", () => {
    expect(billTypeLabel("FUNDING_FEE")).toBe("资金费");
    expect(billTypeLabel("NEW_TYPE")).toBe("NEW_TYPE");
  });

  it("defaults to the last seven whole days in the display zone, today included", () => {
    const now = Date.parse("2026-11-07T20:00:00Z");
    // UTC：11-01 零点到 11-08 零点
    expect(defaultBillRange("UTC", now)).toEqual([Date.parse("2026-11-01T00:00:00Z"), Date.parse("2026-11-08T00:00:00Z")]);
    // 北京时间已经是 11-08：11-02 零点到 11-09 零点
    expect(defaultBillRange("Asia/Shanghai", now)).toEqual([
      Date.parse("2026-11-01T16:00:00Z"),
      Date.parse("2026-11-08T16:00:00Z")
    ]);
  });

  it("rejects ranges longer than 90 days", () => {
    expect(billRangeError([0, 91 * 86_400_000])).toContain("90");
    expect(billRangeError([0, 7 * 86_400_000])).toBe("");
    expect(billRangeError([10, 5])).not.toBe("");
    expect(billRangeError(null)).not.toBe("");
  });

  it("colors amounts by sign", () => {
    expect(amountClass("1.5")).toBe("tx-pos");
    expect(amountClass("-0.01")).toBe("tx-neg");
    expect(amountClass("0")).toBe("");
  });
});

describe("default bill market", () => {
  it("多市场账户默认查永续，只开通现货时用现货", async () => {
    const { defaultBillMarket } = await import("./bill");
    expect(defaultBillMarket(["spot", "swap"])).toBe("swap");
    expect(defaultBillMarket(["spot"])).toBe("spot");
    expect(defaultBillMarket([])).toBe("spot");
  });
});
