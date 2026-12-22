import { describe, expect, it } from "vitest";
import { AccountEnvironment, type LogicalAccount, type PortfolioTag } from "@/api/trade/types";
import { buildManualCashflowReq, compatibleTagsForLogical, isStrictPositiveDecimal, isValidSendTime } from "./cashflows-model";

describe("cashflows-model", () => {
  it("enforces strict decimal syntax matching backend shared.ParseDecimal", () => {
    expect(isStrictPositiveDecimal("1000")).toBe(true);
    expect(isStrictPositiveDecimal("0.005")).toBe(true);
    expect(isStrictPositiveDecimal("0")).toBe(false);
    expect(isStrictPositiveDecimal("0.000")).toBe(false);
    expect(isStrictPositiveDecimal("1e3")).toBe(false);
    expect(isStrictPositiveDecimal("0100")).toBe(false);
    expect(isStrictPositiveDecimal(".5")).toBe(false);
    expect(isStrictPositiveDecimal("100.")).toBe(false);
    expect(isStrictPositiveDecimal("+100")).toBe(false);
    expect(isStrictPositiveDecimal("-100")).toBe(false);
    expect(isStrictPositiveDecimal("0x10")).toBe(false);
  });

  it("ignores residual amountInput when asset is settlement currency and validates non-settlement amount", () => {
    const inflow = buildManualCashflowReq("la1", "USDT", {
      direction: "in",
      valueInput: "1000.5",
      asset: "",
      // 即便隐藏的 amountInput 有残留，也不应污染结算币请求
      amountInput: "0.05",
      tradingAccountId: "",
      occurredAt: 1_700_000_000_000,
      note: "充值"
    });
    expect(inflow.error).toBeUndefined();
    expect(inflow.req).toEqual({
      logical_account_id: "la1",
      asset: "USDT",
      value: "1000.5",
      occurred_at: "1700000000000",
      note: "充值"
    });

    const outflowNonSettlement = buildManualCashflowReq("la1", "USDT", {
      direction: "out",
      valueInput: "5000",
      asset: "btc",
      amountInput: "0.08",
      tradingAccountId: "ta1",
      occurredAt: 1_700_000_000_000,
      note: ""
    });
    expect(outflowNonSettlement.req).toEqual({
      logical_account_id: "la1",
      trading_account_id: "ta1",
      asset: "BTC",
      amount: "-0.08",
      value: "-5000",
      occurred_at: "1700000000000"
    });

    const missingAmount = buildManualCashflowReq("la1", "USDT", {
      direction: "in",
      valueInput: "5000",
      asset: "BTC",
      amountInput: "",
      tradingAccountId: "",
      occurredAt: null,
      note: ""
    });
    expect(missingAmount.error).toContain("原始数量");

    const sciNotation = buildManualCashflowReq("la1", "USDT", {
      direction: "in",
      valueInput: "1e3",
      asset: "",
      amountInput: "",
      tradingAccountId: "",
      occurredAt: null,
      note: ""
    });
    expect(sciNotation.error).toContain("规范十进制");
  });

  it("requires the occurred time and rejects future times", () => {
    const draft = {
      direction: "in" as const,
      valueInput: "100",
      asset: "",
      amountInput: "",
      tradingAccountId: "",
      note: ""
    };
    expect(buildManualCashflowReq("la1", "USDT", { ...draft, occurredAt: null }).error).toContain("发生时间");
    expect(buildManualCashflowReq("la1", "USDT", { ...draft, occurredAt: 2_000_000 }, 1_000_000).error).toContain("不能晚于");
    expect(buildManualCashflowReq("la1", "USDT", { ...draft, occurredAt: 1_030_000 }, 1_000_000).req?.occurred_at).toBe(
      "1030000"
    );
  });

  it("filters compatible tags for a logical account and validates HH:MM send_time", () => {
    const logical = {
      logical_account_id: "la1",
      environment: AccountEnvironment.PAPER,
      settlement_asset: "USDT"
    } as LogicalAccount;
    const tags: PortfolioTag[] = [
      {
        tag_id: "t_match",
        space_id: "crypto",
        name: "匹配",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["la2"]
      },
      {
        tag_id: "t_empty",
        space_id: "crypto",
        name: "空标签",
        environment: AccountEnvironment.UNSPECIFIED,
        logical_account_ids: []
      },
      {
        tag_id: "t_other_env",
        space_id: "crypto",
        name: "实盘",
        environment: AccountEnvironment.PRODUCTION,
        settlement_asset: "USDT",
        logical_account_ids: ["la3"]
      },
      {
        tag_id: "t_other_coin",
        space_id: "crypto",
        name: "USDC",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDC",
        logical_account_ids: ["la4"]
      }
    ];
    expect(compatibleTagsForLogical(tags, logical).map(t => t.tag_id)).toEqual(["t_match", "t_empty"]);

    expect(isValidSendTime("08:00")).toBe(true);
    expect(isValidSendTime("23:59")).toBe(true);
    expect(isValidSendTime("24:00")).toBe(false);
    expect(isValidSendTime("8:00")).toBe(false);
  });
});
