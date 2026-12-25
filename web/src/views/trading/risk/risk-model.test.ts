import { shiftDecimal } from "@/utils/decimal";
import { describe, expect, it } from "vitest";
import { AccountEnvironment, ControlMode, type RiskEvent, type RiskStatus } from "@/api/trade/types";
import {
  draftsOf,
  fmtRiskValue,
  immediateTriggers,
  marginBasisText,
  marginProtectionLoss,
  needsTransferWarning,
  primaryRestriction,
  releaseHint,
  riskEventState,
  riskEventSummary,
  rulesOfDrafts,
  totalDraftsOf,
  totalImmediateTriggers,
  totalRiskNotes,
  totalRiskState,
  withSuggestion
} from "./risk-model";
import { limitDraftOf, limitsOfDraft } from "./limit-model";

function status(patch: Partial<RiskStatus> = {}): RiskStatus {
  return {
    logical_account_id: "la1",
    name: "组合甲",
    environment: AccountEnvironment.PRODUCTION,
    control_mode: ControlMode.STRATEGY,
    settlement_asset: "USDT",
    rules: [
      { setting: { rule: "daily_loss_ratio" }, current: "0.04" },
      { setting: { rule: "daily_loss_amount" }, current: "40" },
      { setting: { rule: "drawdown", enabled: true, limit: "0.3", action: "ALERT", overridden: true }, current: "0.25" }
    ],
    ...patch
  };
}

describe("risk-model", () => {
  it("shifts decimals without floating point", () => {
    expect(shiftDecimal("5", -2)).toBe("0.05");
    expect(shiftDecimal("0.05", 2)).toBe("5");
    expect(shiftDecimal("12.5", -2)).toBe("0.125");
    expect(shiftDecimal("0.007", 2)).toBe("0.7");
    expect(shiftDecimal("100", -2)).toBe("1");
  });

  it("writes a negative daily loss as profit", () => {
    expect(fmtRiskValue("daily_loss_ratio", "-0.004", "USDT")).toBe("盈利 0.40%");
    expect(fmtRiskValue("daily_loss_amount", "-394.14", "USDT")).toBe("盈利 394.14 USDT");
    expect(fmtRiskValue("daily_loss_ratio", "0.0055", "USDT")).toBe("0.55%");
    // 舍入后为 0 时不写盈亏
    expect(fmtRiskValue("daily_loss_ratio", "-0.000001", "USDT")).toBe("0.00%");
    expect(fmtRiskValue("drawdown", "0.0439", "USDT")).toBe("4.39%");
  });

  it("round-trips rule drafts and skips follow-default rules", () => {
    const drafts = draftsOf([{ rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" }]);
    expect(drafts[0]).toMatchObject({ follow: false, enabled: true, limit: "5", action: "PAUSE" });
    expect(drafts[2]).toMatchObject({ follow: true, enabled: false, limit: "" });
    expect(rulesOfDrafts(drafts, false).rules).toEqual([
      { rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" }
    ]);
    // 组合单独设置里不跟随、且关闭的规则要写进去，表示对这个组合关掉
    drafts[1].follow = false;
    expect(rulesOfDrafts(drafts, true).rules).toEqual([
      { rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" },
      { rule: "daily_loss_amount", enabled: false }
    ]);
  });

  it("validates limits", () => {
    const drafts = draftsOf([]);
    drafts[0].enabled = true;
    expect(rulesOfDrafts(drafts, false).error).toContain("请填写上限");
    drafts[0].limit = "100";
    expect(rulesOfDrafts(drafts, false).error).toContain("小于 100");
    drafts[0].limit = "-1";
    expect(rulesOfDrafts(drafts, false).error).toContain("大于 0");
    drafts[0].limit = "5";
    expect(rulesOfDrafts(drafts, false).error).toContain("动作");
  });

  it("suggests limits when a rule is switched on", () => {
    const [ratio, amount] = draftsOf([]);
    expect(withSuggestion({ ...ratio, enabled: true })).toMatchObject({ limit: "5", action: "PAUSE" });
    expect(withSuggestion({ ...amount, enabled: true })).toMatchObject({ limit: "", action: "PAUSE" });
  });

  it("lists composites that would trigger right after saving", () => {
    const rules = [
      { rule: "daily_loss_ratio", enabled: true, limit: "0.03", action: "PAUSE_FLATTEN" },
      { rule: "drawdown", enabled: true, limit: "0.2", action: "PAUSE" }
    ];
    // 改空间默认：回撤在这个组合上单独设置过，不受影响
    expect(immediateTriggers([status()], rules, [])).toEqual([
      { name: "组合甲", rule: "daily_loss_ratio", current: "0.04", limit: "0.03", action: "PAUSE_FLATTEN", asset: "USDT" }
    ]);
    // 改组合单独设置
    expect(immediateTriggers([status()], rules, [], "la1").map(item => item.rule)).toEqual(["daily_loss_ratio", "drawdown"]);
    // 已经限制开仓的规则不再列出；只告警记录保存时会结束、按新动作重新判断，仍要列出
    const restricted = status({ active_events: [{ rule: "daily_loss_ratio", action: "PAUSE" } as RiskEvent] });
    expect(immediateTriggers([restricted], rules, [])).toEqual([]);
    const alerted = status({ active_events: [{ rule: "daily_loss_ratio", action: "ALERT" } as RiskEvent] });
    expect(immediateTriggers([alerted], rules, []).map(item => item.action)).toEqual(["PAUSE_FLATTEN"]);
    expect(needsTransferWarning([status()], rules, [])).toBe(true);
    expect(needsTransferWarning([status({ environment: AccountEnvironment.PAPER })], rules, [])).toBe(false);
  });

  it("describes event state like the alerts", () => {
    const event: RiskEvent = {
      event_id: "e1",
      logical_account_id: "la1",
      rule: "daily_loss_ratio",
      action: "PAUSE_FLATTEN",
      limit: "0.05",
      observed: "0.1",
      triggered_at: "1"
    };
    expect(riskEventState(event).text).toBe("已限制开仓，等待清仓");
    expect(riskEventState({ ...event, flatten_status: "PARTIAL" }).text).toBe("清仓未完成，需要人工处理");
    expect(riskEventState({ ...event, released_at: "2", release_source: "DAY_ROLL" }).text).toBe("跨日结束");
    expect(riskEventSummary(event, "USDT")).toBe("当日亏损比例 10.00%（上限 5%）");
  });

  it("picks the restriction that matters most", () => {
    const event = (id: string, action: RiskEvent["action"], flatten_status?: string) =>
      ({ event_id: id, action, flatten_status }) as RiskEvent;
    expect(primaryRestriction([event("a", "ALERT")])).toBeUndefined();
    expect(primaryRestriction([event("a", "ALERT"), event("b", "PAUSE")])?.event_id).toBe("b");
    expect(primaryRestriction([event("b", "PAUSE"), event("c", "PAUSE_FLATTEN")])?.event_id).toBe("c");
    const pair = [event("waiting", "PAUSE_FLATTEN", ""), event("running", "PAUSE_FLATTEN", "RUNNING")];
    expect(primaryRestriction(pair)?.event_id).toBe("running");
    const failed = [event("done", "PAUSE_FLATTEN", "COMPLETED"), event("partial", "PAUSE_FLATTEN", "PARTIAL")];
    expect(primaryRestriction([...failed, event("waiting", "PAUSE_FLATTEN", "")])?.event_id).toBe("partial");
  });

  it("handles margin rules: suggestions, reduce ratio and ranges", () => {
    const drafts = draftsOf([
      { rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" },
      { rule: "unified_mmr", enabled: false }
    ]);
    const margin = drafts.find(draft => draft.rule === "margin_ratio")!;
    expect(margin).toMatchObject({ follow: false, enabled: true, limit: "0.5", action: "PAUSE_REDUCE", reduceRatio: "10" });
    // 空间默认：写了的保证金规则（包括关掉的）原样写回，不能悄悄回到内置默认
    expect(rulesOfDrafts(drafts, false).rules).toEqual([
      { rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_REDUCE", reduce_ratio: "0.1" },
      { rule: "unified_mmr", enabled: false }
    ]);
    expect(withSuggestion({ ...draftsOf([])[4], enabled: true })).toMatchObject({ limit: "1.5", action: "PAUSE_REDUCE" });
    // 改成只告警后减仓比例不再提交
    margin.action = "ALERT";
    expect(rulesOfDrafts(drafts, false).rules[0]).toEqual({ rule: "margin_ratio", enabled: true, limit: "0.5", action: "ALERT" });
    margin.action = "PAUSE_REDUCE";
    margin.reduceRatio = "100";
    expect(rulesOfDrafts(drafts, false).error).toContain("减仓比例");
    margin.reduceRatio = "";
    margin.limit = "11";
    expect(rulesOfDrafts(drafts, false).error).toContain("不超过 10");
    margin.limit = "0.5";
    const mmr = drafts.find(draft => draft.rule === "unified_mmr")!;
    Object.assign(mmr, { enabled: true, limit: "1", action: "PAUSE" });
    expect(rulesOfDrafts(drafts, false).error).toContain("大于 1");
  });

  it("warns when margin protection is switched off and judges margin triggers by direction", () => {
    const protectedStatus = status({
      margin_applicable: true,
      rules: [
        { setting: { rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_REDUCE" }, current: "0.6" },
        { setting: { rule: "unified_mmr", enabled: true, limit: "1.5", action: "PAUSE_REDUCE" } }
      ]
    });
    const off = [{ rule: "margin_ratio", enabled: false }];
    expect(marginProtectionLoss([protectedStatus], off, [])).toEqual(["组合甲"]);
    expect(marginProtectionLoss([{ ...protectedStatus, margin_applicable: false }], off, [])).toEqual([]);
    const alert = [{ rule: "margin_ratio", enabled: true, limit: "0.5", action: "ALERT" }];
    expect(marginProtectionLoss([protectedStatus], alert, [])).toEqual(["组合甲"]);
    // 保证金率不高于阈值才触发
    const lower = [{ rule: "margin_ratio", enabled: true, limit: "0.6", action: "PAUSE_REDUCE" }];
    expect(immediateTriggers([protectedStatus], lower, []).map(item => item.rule)).toEqual(["margin_ratio"]);
    const higher = [{ rule: "margin_ratio", enabled: true, limit: "0.4", action: "PAUSE_REDUCE" }];
    expect(immediateTriggers([protectedStatus], higher, [])).toEqual([]);
    // 保证金规则的清仓不提示出入金
    const flatten = [{ rule: "margin_ratio", enabled: true, limit: "0.5", action: "PAUSE_FLATTEN" }];
    expect(needsTransferWarning([protectedStatus], flatten, [])).toBe(false);
  });

  it("describes margin events and basis", () => {
    const event: RiskEvent = {
      event_id: "e2",
      logical_account_id: "la1",
      rule: "margin_ratio",
      action: "PAUSE_REDUCE",
      limit: "0.5",
      observed: "0.42345678",
      triggered_at: "1"
    };
    expect(riskEventSummary(event, "USDT")).toBe("保证金率 0.4235（阈值 0.5）");
    expect(riskEventState(event).text).toBe("已限制开仓，超限时按比例减仓");
    expect(releaseHint([event])).toBe("保证金率仍超过阈值时一分钟内会再次触发");
    expect(releaseHint([event, { ...event, rule: "drawdown" }])).toContain("重新计算");
    const pause = { ...event, event_id: "e3", rule: "drawdown", action: "PAUSE" };
    expect(primaryRestriction([pause, event])?.event_id).toBe("e2");
    expect(marginBasisText(status({ environment: AccountEnvironment.PAPER }), undefined)).toBe("模拟盘不判断保证金率");
    expect(marginBasisText(status(), undefined)).toBe("不在保证金率风控范围内");
    expect(marginBasisText(status({ margin_applicable: true }), "0.6")).toBe("");
  });

  it("collects pre-trade limits and rejects values over the hard ceilings", () => {
    const draft = limitDraftOf({ max_gross_weight: "3", hourly_cap_spot: { "*": "100" } });
    draft.max_leverage = " 5 ";
    draft.hourly_cap_swap = [
      { key: "btc-usdt-swap", value: "1000" },
      { key: "", value: "" }
    ];
    expect(limitsOfDraft(draft).limits).toEqual({
      max_gross_weight: "3",
      max_leverage: "5",
      hourly_cap_spot: { "*": "100" },
      hourly_cap_swap: { "BTC-USDT-SWAP": "1000" }
    });
    expect(limitsOfDraft(limitDraftOf()).limits).toEqual({});
    draft.max_symbol_weight = "11";
    expect(limitsOfDraft(draft).error).toContain("不超过 10");
    draft.max_symbol_weight = "";
    draft.hourly_cap_swap.push({ key: "BTC-USDT-SWAP", value: "1" });
    expect(limitsOfDraft(draft).error).toBe("合约每小时上限的标的 BTC-USDT-SWAP 重复");
  });

  it("builds the whole-environment settings form and flags immediate triggers", () => {
    expect(totalDraftsOf([{ rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE" }]).map(d => d.rule)).toEqual(
      ["daily_loss_ratio", "daily_loss_amount"]
    );
    const total = {
      environment: AccountEnvironment.PAPER,
      rules: [
        { setting: { rule: "daily_loss_ratio" }, current: "0.04" },
        { setting: { rule: "daily_loss_amount", enabled: true, limit: "500", action: "PAUSE" }, current: "600" }
      ]
    };
    const rules = [
      { rule: "daily_loss_ratio", enabled: true, limit: "0.03", action: "PAUSE_FLATTEN" },
      { rule: "daily_loss_amount", enabled: true, limit: "500", action: "PAUSE" }
    ];
    expect(totalImmediateTriggers({ ...total, currency: "CNY" }, rules).map(item => [item.rule, item.asset])).toEqual([
      ["daily_loss_ratio", "CNY"]
    ]);
    const active = {
      environment: AccountEnvironment.PAPER,
      event: {
        event_id: "e1",
        logical_account_id: "",
        rule: "daily_loss_ratio",
        action: "PAUSE",
        limit: "0.02",
        observed: "0.04",
        triggered_at: "1"
      }
    };
    expect(totalImmediateTriggers({ ...total, active_events: [active] }, rules)).toEqual([]);
  });

  it("summarizes a whole-environment state", () => {
    const rules = [{ setting: { rule: "daily_loss_ratio", enabled: true, limit: "0.05", action: "PAUSE_FLATTEN" } }];
    const event = {
      event_id: "e1",
      logical_account_id: "",
      rule: "daily_loss_ratio",
      action: "PAUSE_FLATTEN",
      limit: "0.05",
      observed: "0.06",
      triggered_at: "1",
      flatten_status: "PARTIAL"
    };
    const total = { environment: AccountEnvironment.PRODUCTION, rules };
    expect(totalRiskState({ environment: AccountEnvironment.PAPER }).text).toBe("未开启");
    expect(totalRiskState(total).text).toBe("正常");
    // 按别的币种结算的组合只作说明，不算异常；停更的要留意。
    const excluded = { ...total, excluded_accounts: ["甲（USDC）"] };
    expect(totalRiskState(excluded).text).toBe("正常");
    expect(totalRiskNotes(excluded)).toEqual(["结算币不同、不计入合计：甲（USDC）"]);
    expect(totalRiskState({ ...total, stale_accounts: ["组合乙"] }).tone).toBe("warn");
    const restricted = {
      ...total,
      active_events: [{ environment: AccountEnvironment.PRODUCTION, event, flatten_incomplete: ["组合甲"] }],
      stale_accounts: ["组合乙"]
    };
    expect(totalRiskState(restricted).text).toBe("清仓未完成，需要人工处理");
    expect(totalRiskNotes(restricted)).toEqual(["超过 10 分钟没有新数据（按最后一个点计）：组合乙", "清仓未完成：组合甲"]);
  });
});
