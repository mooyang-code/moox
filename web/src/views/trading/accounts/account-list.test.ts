import { describe, expect, it } from "vitest";
import {
  AccountEnvironment,
  ExecutionMode,
  type LogicalAccount,
  type PortfolioTag,
  type TradingAccount
} from "@/api/trade/types";
import {
  accountMapOf,
  comboRows,
  envSummaryGroups,
  executionRows,
  filterComboRowsByTag,
  tagsForEnvironment,
  type ComboRow
} from "./account-list";

const account = (id: string, extra: Partial<TradingAccount> = {}) =>
  ({
    trading_account_id: id,
    name: id,
    exchange: "binance",
    markets: ["spot"],
    execution_mode: ExecutionMode.PAPER,
    status: "ENABLED",
    snapshot: { equity: "100" },
    ...extra
  }) as TradingAccount;
const logical = (id: string, members: string[], extra: Partial<LogicalAccount> = {}) =>
  ({
    logical_account_id: id,
    name: id,
    execution_mode: ExecutionMode.PAPER,
    environment: AccountEnvironment.PAPER,
    settlement_asset: "USDT",
    members: members.map((trading_account_id, priority) => ({ trading_account_id, enabled: true, priority })),
    ...extra
  }) as LogicalAccount;

describe("账户列表模型", () => {
  it("按后端 environment 筛选组合，直接使用后端 total_equity，交易所去重", () => {
    const accounts = accountMapOf([
      account("a"),
      account("b", { exchange: "okx" }),
      account("t", {
        execution_mode: ExecutionMode.LIVE,
        live: { environment: AccountEnvironment.TESTNET, credential_secret_id: "s" }
      })
    ]);
    const logicals = [
      logical("p", ["a", "b"], { total_equity: "150" }),
      logical("n", ["t"], { execution_mode: ExecutionMode.LIVE, environment: AccountEnvironment.TESTNET, total_equity: "0" })
    ];
    const paper = comboRows(logicals, accounts, "paper");
    expect(paper).toHaveLength(1);
    expect(paper[0]).toMatchObject({ equity: 150, exchangesText: "币安、OKX" });
    expect(paper[0].members.map(item => item.trading_account_id)).toEqual(["a", "b"]);
    const testnet = comboRows(logicals, accounts, "testnet");
    expect(testnet.map(row => [row.key, row.equity])).toEqual([["n", 0]]);
    expect(comboRows(logicals, accounts, "prod")).toEqual([]);
  });

  it("后端未给出 total_equity（成员未同步）时权益为空，区别于权益为零", () => {
    const accounts = accountMapOf([account("a", { snapshot: undefined })]);
    expect(comboRows([logical("p", ["a"])], accounts, "paper")[0].equity).toBeNull();
    expect(comboRows([logical("z", ["a"], { total_equity: "0" })], accounts, "paper")[0].equity).toBe(0);
  });

  it("执行账户按环境列出，带上所属组合和成员设置（含停用的成员），没加入的组合为空", () => {
    const logicals = [logical("p", ["a"])];
    logicals[0].members.push({ trading_account_id: "off", enabled: false, priority: 9 });
    const accounts = [account("a"), account("off"), account("free"), account("live", { execution_mode: ExecutionMode.LIVE })];
    const paper = executionRows(accounts, logicals, "paper");
    expect(paper.map(row => [row.key, row.logical?.logical_account_id ?? null, row.priority, row.enabled])).toEqual([
      ["a", "p", 0, true],
      ["off", "p", 9, false],
      ["free", null, null, null]
    ]);
    expect(executionRows(accounts, logicals, "prod").map(row => row.key)).toEqual(["live"]);
  });

  it("已关闭的模拟账户（已停用）不列，停用的实盘账户还在", () => {
    const accounts = [
      account("closed", { status: "DISABLED" }),
      account("free"),
      account("live-off", { execution_mode: ExecutionMode.LIVE, status: "DISABLED" })
    ];
    expect(executionRows(accounts, [], "paper").map(row => row.key)).toEqual(["free"]);
    expect(executionRows(accounts, [], "prod").map(row => row.key)).toEqual(["live-off"]);
  });

  it("从列表响应直接解析持仓标的数，缺失时回退为 0", () => {
    const accounts = accountMapOf([account("a")]);
    const rows = comboRows(
      [logical("p1", ["a"], { position_count: 3 }), logical("p2", ["a"]), logical("p3", ["a"], { position_count: 1 })],
      accounts,
      "paper"
    );
    expect(rows.map(row => [row.key, row.positionCount])).toEqual([
      ["p1", 3],
      ["p2", 0],
      ["p3", 1]
    ]);
  });

  it("解析单位净值、多周期收益率、标签与待核对现金流条数，并支持按标签筛选与环境过滤", () => {
    const accounts = accountMapOf([account("a")]);
    const rows = comboRows(
      [
        logical("p1", ["a"], {
          current_nav: "1.125",
          return_1d: "0.01",
          return_7d: "0.05",
          return_30d: "0.10",
          return_all: "0.125",
          tag_ids: ["t1", "t2"],
          pending_cashflow_count: 2
        }),
        logical("p2", ["a"], {
          current_nav: "0.98",
          return_all: "-0.02",
          tag_ids: ["t2"]
        })
      ],
      accounts,
      "paper"
    );
    expect(rows[0]).toMatchObject({
      currentNav: 1.125,
      return1d: 0.01,
      return7d: 0.05,
      return30d: 0.1,
      returnAll: 0.125,
      tagIds: ["t1", "t2"],
      pendingCashflowCount: 2
    });
    expect(filterComboRowsByTag(rows, "t1").map(r => r.key)).toEqual(["p1"]);
    expect(filterComboRowsByTag(rows, "t2").map(r => r.key)).toEqual(["p1", "p2"]);
    expect(filterComboRowsByTag(rows, undefined).map(r => r.key)).toEqual(["p1", "p2"]);

    const tags: PortfolioTag[] = [
      { tag_id: "t1", space_id: "crypto", name: "模拟策略", environment: AccountEnvironment.PAPER, logical_account_ids: ["p1"] },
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
        name: "生产策略",
        environment: AccountEnvironment.PRODUCTION,
        logical_account_ids: ["live1"]
      }
    ];
    expect(tagsForEnvironment(tags, "paper", true).map(t => t.tag_id)).toEqual(["t1", "t_empty"]);
    expect(tagsForEnvironment(tags, "paper", false).map(t => t.tag_id)).toEqual(["t1"]);
  });
});

describe("环境合计", () => {
  it("按结算币分组加总权益，还没有权益的组合不计入、单独计数", () => {
    const row = (asset: string, equity: number | null) => ({ settlementAsset: asset, equity }) as ComboRow;
    expect(envSummaryGroups([row("USDT", 100), row("USDT", null), row("USDT", 50), row("USDC", 10)])).toEqual([
      { settlementAsset: "USDC", count: 1, equity: 10, missing: 0 },
      { settlementAsset: "USDT", count: 3, equity: 150, missing: 1 }
    ]);
    expect(envSummaryGroups([row("USDT", null)])).toEqual([{ settlementAsset: "USDT", count: 1, equity: null, missing: 1 }]);
  });
});
