import { describe, expect, it } from "vitest";
import type { LogicalAccountTarget, OperatorAction, Position, TradingAccount } from "@/api/trade";
import {
  equityChangeOf,
  flattenPreview,
  isFlattenRunning,
  logicalDayChange,
  logicalEquity,
  memberTotals,
  orderStateTone,
  paperInitialBalance,
  runningAction,
  tabFromQuery,
  targetExpired
} from "./detail-model";

const account = (equity: string, extra: Partial<TradingAccount["snapshot"]> = {}) =>
  ({ snapshot: { equity, available_funds: "10", used_margin: "2", unrealized_pnl: "-1", ...extra } }) as TradingAccount;

describe("详情页模型", () => {
  it("页签取自查询参数，未知值回到概览", () => {
    expect(tabFromQuery("positions")).toBe("positions");
    expect(tabFromQuery("cashflows")).toBe("cashflows");
    expect(tabFromQuery("settings")).toBe("settings");
    expect(tabFromQuery("nope")).toBe("overview");
    expect(tabFromQuery(undefined)).toBe("overview");
  });

  it("组合总权益与近 24 小时变化直接读后端汇总，区分未同步与零值", () => {
    expect(logicalEquity(null)).toBeNull();
    expect(logicalEquity({ total_equity: undefined })).toBeNull();
    expect(logicalEquity({ total_equity: "" })).toBeNull();
    expect(logicalEquity({ total_equity: "0" })).toBe(0);
    expect(logicalEquity({ total_equity: "150.5" })).toBe(150.5);

    expect(logicalDayChange(null)).toBeNull();
    expect(logicalDayChange({ equity_change_24h: undefined })).toBeNull();
    expect(logicalDayChange({ equity_change_24h: "-10", equity_change_pct_24h: "-0.1" })).toEqual({ amount: -10, ratio: -0.1 });
    expect(logicalDayChange({ equity_change_24h: "5", equity_change_pct_24h: "" })).toEqual({ amount: 5, ratio: null });
  });

  it("成员可用资金与保证金合计；没有快照时可用资金为空", () => {
    expect(memberTotals([account("100"), account("50")])).toEqual({
      available: 20,
      margin: 4,
      unrealizedPnl: -2
    });
    expect(memberTotals([{} as TradingAccount]).available).toBeNull();
    expect(memberTotals([account("", { available_funds: "" })]).available).toBeNull();
    expect(memberTotals([account("0", { available_funds: "0" })]).available).toBe(0);
    expect(paperInitialBalance([{ paper: { initial_balance: "1000" } } as TradingAccount])).toBe(1000);
    expect(paperInitialBalance([{} as TradingAccount])).toBeNull();
  });

  it("清仓预览按执行账户限定范围，永续取标记价、现货取估值", () => {
    const snapshot = {
      swapPositions: [
        { trading_account_id: "a", signed_quantity: "-2", mark_price: "10" },
        { trading_account_id: "b", signed_quantity: "1", mark_price: "5" }
      ] as Position[],
      spotHoldings: [
        { trading_account_id: "a", instrument_id: "BTC-USDT-SPOT", signed_quantity: "1", market_value: "30" },
        { trading_account_id: "a", instrument_id: "", signed_quantity: "100", market_value: "100" }
      ] as Position[]
    };
    expect(flattenPreview(snapshot)).toEqual({ positions: 3, value: 55 });
    expect(flattenPreview(snapshot, "a")).toEqual({ positions: 2, value: 50 });
  });

  it("目标过期：状态为过期或有效期已过", () => {
    const target = (extra: Partial<LogicalAccountTarget>) => ({ status: "CONVERGING", ...extra }) as LogicalAccountTarget;
    expect(targetExpired(null)).toBe(false);
    expect(targetExpired(target({ status: "EXPIRED" }))).toBe(true);
    expect(targetExpired(target({ valid_until: 1000 }), 2000)).toBe(true);
    expect(targetExpired(target({ valid_until: 3000 }), 2000)).toBe(false);
  });

  it("只有进行中的清仓动作算清仓进行中", () => {
    const action = (action_type: string, status: string) => ({ action_type, status }) as OperatorAction;
    expect(isFlattenRunning(action("FLATTEN", "RUNNING"))).toBe(true);
    expect(isFlattenRunning(action("FLATTEN", "COMPLETED"))).toBe(false);
    expect(isFlattenRunning(action("MANUAL_ORDER", "RUNNING"))).toBe(false);
    expect(isFlattenRunning(null)).toBe(false);
  });
});

describe("较初始资金的变化", () => {
  it("还没读到权益时为空，不算成 −100%", () => {
    expect(equityChangeOf(null, 1000)).toBeNull();
    expect(equityChangeOf(1100, 1000)).toBe(100);
    expect(equityChangeOf(1100, null)).toBeNull();
  });
});

describe("刷新后接回操作与订单配色", () => {
  it("取最近一个进行中的操作，没有时为空", () => {
    const actions = [
      { action_id: "a2", status: "SUCCEEDED" },
      { action_id: "a1", status: "RUNNING" }
    ] as OperatorAction[];
    expect(runningAction(actions)?.action_id).toBe("a1");
    expect(runningAction([actions[0]])).toBeNull();
    expect(runningAction(undefined)).toBeNull();
  });

  it("订单状态配色", () => {
    expect(orderStateTone("FILLED")).toBe("ok");
    expect(orderStateTone("REJECTED")).toBe("bad");
    expect(orderStateTone("CANCEL_UNKNOWN")).toBe("warn");
    expect(orderStateTone("CANCELED")).toBe("");
    expect(orderStateTone("SUBMITTED")).toBe("run");
  });
});
