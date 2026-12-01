import { describe, expect, it } from "vitest";
import { AccountEnvironment, type GetPortfolioPerformanceRsp, type LogicalAccount, type PortfolioTag } from "@/api/trade/types";
import { buildCompareMetricsRow, buildCompareTargetOptions, checkTagMemberHomogeneity } from "./tag-compare-model";

const logical = (id: string, env: AccountEnvironment, settlement: string): LogicalAccount =>
  ({
    logical_account_id: id,
    name: `组合-${id}`,
    environment: env,
    settlement_asset: settlement
  }) as LogicalAccount;

describe("tag-compare-model", () => {
  it("lists non-empty tags and logical accounts matching the current environment", () => {
    const tags: PortfolioTag[] = [
      {
        tag_id: "t1",
        space_id: "crypto",
        name: "中性策略",
        environment: AccountEnvironment.PAPER,
        settlement_asset: "USDT",
        logical_account_ids: ["l1"]
      },
      {
        tag_id: "t_empty",
        space_id: "crypto",
        name: "空标签",
        environment: AccountEnvironment.UNSPECIFIED,
        logical_account_ids: []
      },
      {
        tag_id: "t_prod",
        space_id: "crypto",
        name: "生产组",
        environment: AccountEnvironment.PRODUCTION,
        settlement_asset: "USDT",
        logical_account_ids: ["l2"]
      }
    ];
    const logicals = [logical("l1", AccountEnvironment.PAPER, "USDT"), logical("l2", AccountEnvironment.PRODUCTION, "USDT")];
    const options = buildCompareTargetOptions(tags, logicals, "paper");
    expect(options.map(item => item.key)).toEqual(["tag:t1", "logical:l1"]);
  });

  it("detects mixed environment or settlement assets among tag members", () => {
    const logicals = [
      logical("l1", AccountEnvironment.PAPER, "USDT"),
      logical("l2", AccountEnvironment.PAPER, "USDC"),
      logical("l3", AccountEnvironment.PRODUCTION, "USDT")
    ];
    expect(checkTagMemberHomogeneity(["l1"], logicals)).toBeNull();
    expect(checkTagMemberHomogeneity(["l1", "l2"], logicals)).toContain("相同结算币");
    expect(checkTagMemberHomogeneity(["l1", "l3"], logicals)).toContain("相同环境");
  });

  it("extracts comparison table metrics row cleanly", () => {
    const perf: GetPortfolioPerformanceRsp = {
      ret_info: { code: 0, msg: "ok" },
      settlement_asset: "USDT",
      current_nav: "1.25",
      drawdown_exceeds_threshold: true,
      period_returns: [
        { period: "1d", return_rate: "0.01" },
        { period: "7d", return_rate: "0.05" },
        { period: "all", return_rate: "0.25" }
      ],
      metrics: {
        current_drawdown: "0.18",
        max_drawdown: "0.20",
        sharpe_ratio: "1.85",
        trading_days: 45
      }
    };
    const row = buildCompareMetricsRow({ key: "tag:t1", label: "[标签] 中性", kind: "tag" }, perf);
    expect(row).toMatchObject({
      currentNav: 1.25,
      return1d: 0.01,
      return7d: 0.05,
      return30d: null,
      returnAll: 0.25,
      currentDrawdown: 0.18,
      drawdownExceeded: true,
      maxDrawdown: 0.2,
      sharpeRatio: 1.85,
      tradingDays: 45
    });
  });
});
