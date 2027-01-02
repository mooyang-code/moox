import { beforeEach, describe, expect, it, vi } from "vitest";

const { call } = vi.hoisted(() => ({ call: vi.fn() }));
vi.mock("@/api/http", async importOriginal => ({
  ...(await importOriginal<typeof import("@/api/http")>()),
  call
}));

import * as trade from "./index";

describe("Trade public API", () => {
  beforeEach(() => call.mockReset().mockResolvedValue({ ret_info: { code: 0, msg: "ok" } }));

  it("constructs 组合账户生命周期请求", async () => {
    await trade.createLogicalAccount({ name: "paper", environment: 3, settlement_asset: "USDT" });
    await trade.pauseLogicalAccount("logical-1", "manual intervention");
    await trade.resumeLogicalAccount("logical-1");
    await trade.flattenLogicalAccount("action-1", "logical-1", "risk cleanup");
    expect(call).toHaveBeenNthCalledWith(1, "trade", "CreateLogicalAccount", expect.any(Object));
    expect(call).toHaveBeenNthCalledWith(2, "trade", "PauseLogicalAccount", {
      logical_account_id: "logical-1",
      reason: "manual intervention"
    });
    expect(call).toHaveBeenNthCalledWith(3, "trade", "ResumeLogicalAccount", { logical_account_id: "logical-1" });
    expect(call).toHaveBeenNthCalledWith(4, "trade", "FlattenLogicalAccount", {
      action_id: "action-1",
      logical_account_id: "logical-1",
      reason: "risk cleanup"
    });
  });

  it("reads every page of logical and trading accounts until has_more is false", async () => {
    call
      .mockResolvedValueOnce({ logical_accounts: [{ logical_account_id: "a" }], page_result: { has_more: true } })
      .mockResolvedValueOnce({ logical_accounts: [{ logical_account_id: "b" }], page_result: { has_more: false } });
    const logicals = await trade.listAllLogicalAccounts();
    expect(logicals.map(item => item.logical_account_id)).toEqual(["a", "b"]);
    expect(call).toHaveBeenNthCalledWith(1, "trade", "ListLogicalAccounts", { page: { page: 1, size: 200 } });
    expect(call).toHaveBeenNthCalledWith(2, "trade", "ListLogicalAccounts", { page: { page: 2, size: 200 } });

    call.mockReset();
    call
      .mockResolvedValueOnce({ accounts: [{ trading_account_id: "x" }], page_result: { has_more: true } })
      .mockResolvedValueOnce({ accounts: [{ trading_account_id: "y" }], page_result: {} });
    const accounts = await trade.listAllTradingAccounts();
    expect(accounts.map(item => item.trading_account_id)).toEqual(["x", "y"]);
    expect(call).toHaveBeenCalledTimes(2);
    expect(call).toHaveBeenLastCalledWith("trade", "ListTradingAccounts", { page: { page: 2, size: 200 } });
  });

  it("uses canonical unified account RPC names", async () => {
    await trade.listTradingAccounts({ page: { page: 1, size: 20 } });
    expect(call).toHaveBeenLastCalledWith("trade", "ListTradingAccounts", { page: { page: 1, size: 20 } });

    await trade.syncTradingAccount("account-1");
    expect(call).toHaveBeenLastCalledWith("trade", "SyncTradingAccount", {
      trading_account_id: "account-1"
    });
  });

  it("preserves explicit account control mode in creation requests", async () => {
    const logical = {
      name: "manual",
      environment: 3 as const,
      settlement_asset: "USDT",
      control_mode: 2 as const
    };
    await trade.createLogicalAccount(logical);
    expect(call).toHaveBeenLastCalledWith("trade", "CreateLogicalAccount", logical);
    const paper = {
      name: "paper",
      exchange: "binance" as const,
      markets: ["spot", "swap"] as ("spot" | "swap")[],
      settlement_asset: "USDT",
      paper: {
        initial_balance: "1000",
        maker_fee_rate: "0",
        taker_fee_rate: "0",
        slippage_bps: "0"
      }
    };
    await trade.createTradingAccount(paper);
    expect(call).toHaveBeenLastCalledWith("trade", "CreateTradingAccount", paper);

    await trade.updateTradingAccount({ trading_account_id: "ta-paper-1", status: "DISABLED" });
    expect(call).toHaveBeenLastCalledWith("trade", "UpdateTradingAccount", {
      trading_account_id: "ta-paper-1",
      status: "DISABLED"
    });
    expect(trade).not.toHaveProperty("createPaperSimulation");
    expect(trade).not.toHaveProperty("closePaperSimulation");
    expect(trade).not.toHaveProperty("listHoldings");
  });

  it("文案键与后端状态一一对应", () => {
    // 后端常量：target/executor.go 的 Status*，operator 的 Action 状态。
    expect(Object.keys(trade.targetStateLabels).sort()).toEqual(["BLOCKED", "CONVERGED", "CONVERGING", "EXPIRED", "PENDING"]);
    expect(Object.keys(trade.actionStateLabels).sort()).toEqual(["COMPLETED", "FAILED", "PARTIAL", "RUNNING"]);
    expect(Object.keys(trade.orderOwnerLabels).sort()).toEqual(["EXTERNAL", "OPERATOR", "SYSTEM", "TARGET"]);
    expect(Object.keys(trade.operatorActionTypeLabels).sort()).toEqual([
      "CANCEL_ORDER",
      "DELIST_FLATTEN",
      "FLATTEN",
      "MANUAL_ORDER",
      "REDUCE"
    ]);
  });

  it("撤单中和撤单状态未知可以重试确认", () => {
    expect(trade.canCancelOrderState("CANCELING")).toBe(true);
    expect(trade.canCancelOrderState("CANCEL_UNKNOWN")).toBe(true);
    expect(trade.canCancelOrderState("FILLED")).toBe(false);
    // 未完成订单比可撤单多“等待提交”“提交中”：订单页签据此决定是否后台刷新
    expect(trade.isActiveOrderState("PENDING")).toBe(true);
    expect(trade.isActiveOrderState("SUBMITTING")).toBe(true);
    expect(trade.canCancelOrderState("PENDING")).toBe(false);
    expect(trade.isActiveOrderState("FILLED")).toBe(false);
  });

  it("exposes canonical Chinese order state labels", () => {
    expect(trade.orderStateLabels).toEqual({
      PENDING: "等待提交",
      SUBMITTING: "提交中",
      SUBMIT_UNKNOWN: "提交状态未知",
      OPEN: "挂单中",
      PARTIALLY_FILLED: "部分成交",
      CANCELING: "撤单中",
      CANCEL_UNKNOWN: "撤单状态未知",
      FILLED: "已成交",
      CANCELED: "已撤销",
      PARTIALLY_CANCELED: "部分撤销",
      REJECTED: "已拒绝",
      EXPIRED: "已过期"
    });
  });

  it("人工下单只有 SubmitOrder 一个接口，归属字段由服务端决定", async () => {
    const request = {
      action_id: "ordinary-1",
      logical_account_id: "manual-1",
      trading_account_id: "paper-1",
      client_order_id: "client-1",
      instrument_id: "BTCUSDT",
      order_type: 1 as const,
      fill_policy: 0 as const,
      side: 1 as const,
      quantity: "0.01",
      reason: "ordinary",
      deadline_at: "2000000000000"
    };
    await trade.submitOrder(request);
    expect(call).toHaveBeenCalledTimes(1);
    expect(call).toHaveBeenCalledWith("trade", "SubmitOrder", request);
    const sent = call.mock.calls[0][2];
    expect(sent).not.toHaveProperty("source");
    expect(sent).not.toHaveProperty("owner_id");
    expect(sent).not.toHaveProperty("reduce_position_only");
    expect(sent).not.toHaveProperty("position_side");
    expect(trade).not.toHaveProperty("placeManualOrder");
  });

  it("reads current quantity targets and exposes no legacy result_json parser", async () => {
    await trade.getLogicalAccountTarget("logical-1");
    expect(call).toHaveBeenCalledWith("trade", "GetLogicalAccountTarget", { logical_account_id: "logical-1" });
    await trade.listShadowTargets("instance-1", 10);
    expect(call).toHaveBeenLastCalledWith("trade", "ListShadowTargets", { instance_id: "instance-1", limit: 10 });
    expect(trade).not.toHaveProperty("parseFlattenResult");
  });

  it("管理台不暴露已删除的写名单和下架清仓接口", () => {
    expect(trade).not.toHaveProperty("blockInstrument");
    expect(trade).not.toHaveProperty("flattenInstrument");
  });

  it("下架名单只暴露读取和解除：读取不带参数，解除按（交易所、市场、代码）定位", async () => {
    await trade.listBlockedInstruments();
    expect(call).toHaveBeenLastCalledWith("trade", "ListBlockedInstruments", {});
    const req = { exchange: "binance" as const, market_type: "spot" as const, exchange_symbol: "LUNAUSDT" };
    await trade.unblockInstrument(req);
    expect(call).toHaveBeenLastCalledWith("trade", "UnblockInstrument", req);
  });

  it("收益拆解、操作记录和按来源筛选订单的请求原样透传", async () => {
    const pnl = { logical_account_id: "logical-1", start_time: "1000", end_time: "2000" };
    await trade.summarizeAccountPnl(pnl);
    expect(call).toHaveBeenLastCalledWith("trade", "SummarizeAccountPnl", pnl);

    const actions = {
      logical_account_id: "logical-1",
      action_type: "REDUCE" as const,
      page: { page: 2, size: 10 }
    };
    await trade.listOperatorActions(actions);
    expect(call).toHaveBeenLastCalledWith("trade", "ListOperatorActions", actions);

    await trade.listOrders({ logical_account_id: "logical-1", owner_type: "SYSTEM" });
    expect(call).toHaveBeenLastCalledWith("trade", "ListOrders", {
      logical_account_id: "logical-1",
      owner_type: "SYSTEM"
    });
  });

  it("覆盖绩效、现金流、标签、敞口、复盘与资产日报全部 16 个 RPC 封装及标签字典", async () => {
    await trade.getPortfolioPerformance({ logical_account_id: "la-1", btc_denominated: true });
    expect(call).toHaveBeenLastCalledWith("trade", "GetPortfolioPerformance", {
      logical_account_id: "la-1",
      btc_denominated: true
    });

    await trade.listCashflows({ logical_account_id: "la-1", status: "CONFIRMED", limit: 50 });
    expect(call).toHaveBeenLastCalledWith("trade", "ListCashflows", {
      logical_account_id: "la-1",
      status: "CONFIRMED",
      limit: 50
    });

    await trade.createManualCashflow({ logical_account_id: "la-1", value: "1000", note: "入金", occurred_at: "1790000000000" });
    expect(call).toHaveBeenLastCalledWith("trade", "CreateManualCashflow", {
      logical_account_id: "la-1",
      value: "1000",
      note: "入金",
      occurred_at: "1790000000000"
    });

    await trade.updateCashflow({ cashflow_id: "cf-1", status: "IGNORED" });
    expect(call).toHaveBeenLastCalledWith("trade", "UpdateCashflow", { cashflow_id: "cf-1", status: "IGNORED" });

    await trade.listPortfolioTags();
    expect(call).toHaveBeenLastCalledWith("trade", "ListPortfolioTags", {});

    await trade.createPortfolioTag({ name: "趋势组", color: "#165dff", logical_account_ids: ["la-1"] });
    expect(call).toHaveBeenLastCalledWith("trade", "CreatePortfolioTag", {
      name: "趋势组",
      color: "#165dff",
      logical_account_ids: ["la-1"]
    });

    await trade.updatePortfolioTag({ tag_id: "tag-1", name: "新名" });
    expect(call).toHaveBeenLastCalledWith("trade", "UpdatePortfolioTag", { tag_id: "tag-1", name: "新名" });

    await trade.deletePortfolioTag("tag-1");
    expect(call).toHaveBeenLastCalledWith("trade", "DeletePortfolioTag", { tag_id: "tag-1" });

    await trade.setPortfolioTagMembers({ tag_id: "tag-1", logical_account_ids: ["la-1", "la-2"] });
    expect(call).toHaveBeenLastCalledWith("trade", "SetPortfolioTagMembers", {
      tag_id: "tag-1",
      logical_account_ids: ["la-1", "la-2"]
    });

    await trade.queryCrossAccountExposure({ tag_id: "tag-1" });
    expect(call).toHaveBeenLastCalledWith("trade", "QueryCrossAccountExposure", { tag_id: "tag-1" });

    await trade.queryPositionPnlLeaders({ tag_id: "tag-1", window_hours: 24 });
    expect(call).toHaveBeenLastCalledWith("trade", "QueryPositionPnlLeaders", { tag_id: "tag-1", window_hours: 24 });

    await trade.getPositionAssetDetail({ asset: "BTC", logical_account_id: "la-1", days: 7 });
    expect(call).toHaveBeenLastCalledWith("trade", "GetPositionAssetDetail", {
      asset: "BTC",
      logical_account_id: "la-1",
      days: 7
    });

    await trade.listDigestSchedules();
    expect(call).toHaveBeenLastCalledWith("trade", "ListDigestSchedules", {});

    await trade.upsertDigestSchedule({
      scope_type: "LOGICAL_ACCOUNT",
      scope_id: "la-1",
      enabled: true,
      timezone: "Asia/Shanghai",
      send_time: "08:00",
      redact_amount: true
    });
    expect(call).toHaveBeenLastCalledWith("trade", "UpsertDigestSchedule", {
      scope_type: "LOGICAL_ACCOUNT",
      scope_id: "la-1",
      enabled: true,
      timezone: "Asia/Shanghai",
      send_time: "08:00",
      redact_amount: true
    });

    await trade.deleteDigestSchedule("sch-1");
    expect(call).toHaveBeenLastCalledWith("trade", "DeleteDigestSchedule", { schedule_id: "sch-1" });

    await trade.triggerDigestNow("sch-1");
    expect(call).toHaveBeenLastCalledWith("trade", "TriggerDigestNow", { schedule_id: "sch-1" });

    expect(Object.keys(trade.cashflowStatusLabels).sort()).toEqual(["CONFIRMED", "IGNORED", "PENDING_REVIEW"]);
    expect(Object.keys(trade.cashflowSourceLabels).sort()).toEqual([
      "EXCHANGE_DEPOSIT",
      "EXCHANGE_TRANSFER",
      "EXCHANGE_WITHDRAW",
      "JUMP_SUSPECT",
      "MANUAL",
      "MEMBER_DISABLE",
      "MEMBER_ENABLE",
      "MEMBER_JOIN",
      "MEMBER_LEAVE",
      "SETTINGS_ADJUST"
    ]);
    expect(Object.keys(trade.valuationSourceLabels).sort()).toEqual([
      "CURRENT_FALLBACK",
      "EXCHANGE_KLINE",
      "MANUAL_INPUT",
      "SETTLEMENT_PARITY",
      "SNAPSHOT"
    ]);
  });
});

describe("交易所中文名", () => {
  it("按小写键取值，未知值得到 -", () => {
    expect(trade.exchangeLabel("binance")).toBe("币安");
    expect(trade.exchangeLabel("okx")).toBe("OKX");
    expect(trade.exchangeLabel("hyperliquid")).toBe("Hyperliquid");
    expect(trade.exchangeLabel("ashare")).toBe("A 股");
    expect(trade.exchangeLabel("hkex")).toBe("港股");
    expect(trade.exchangeLabel("usstock")).toBe("美股");
    expect(trade.exchangeLabel("BINANCE")).toBe("-");
    expect(trade.exchangeLabel("1")).toBe("-");
    expect(trade.exchangeLabel(undefined)).toBe("-");
    expect(trade.exchangeLabels.binance).toBe("币安");
  });
});
