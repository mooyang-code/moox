import { describe, expect, it } from "vitest";
import type { GetPortfolioPerformanceRsp, LogicalAccount } from "@/api/trade";
import { equityCard, equityScope } from "./equity-model";

const combo = (total_equity: string, settlement_asset = "USDT") =>
  ({ environment: 3, settlement_asset, total_equity, members: [{}] }) as unknown as LogicalAccount;
const performance = {
  period_returns: [{ period: "1d", return_rate: "0.01", net_pnl: "10" }]
} as unknown as GetPortfolioPerformanceRsp;

describe("首页组合权益", () => {
  it("结算币不同和还没有权益的组合不算进合计，并写明个数", () => {
    const scope = equityScope([combo("1000"), combo(""), combo("500", "USDC")]);
    expect(scope).toMatchObject({ equity: 1000, asset: "USDT", excluded: 2 });
    expect(equityCard({ loaded: true, error: "", scope, performance }).note).toContain("另有 2 个组合没算进来");
  });

  it("只有收益没读到时不说权益是旧的", () => {
    const scope = equityScope([combo("1000")]);
    expect(equityCard({ loaded: true, error: "超时", scope, performance: null }).note).toBe("近 1 天收益读取失败");
    expect(equityCard({ loaded: true, error: "超时", scope, performance }).note).toBe("读取失败，显示的是上一次的数");
  });
});
