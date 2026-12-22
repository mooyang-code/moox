import { describe, expect, it } from "vitest";
import { AccountEnvironment, ControlMode, type RiskEvent, type RiskStatus } from "@/api/trade/types";
import {
  draftsOf,
  immediateTriggers,
  needsTransferWarning,
  primaryRestriction,
  riskEventState,
  riskEventSummary,
  rulesOfDrafts,
  shiftDecimal,
  withSuggestion
} from "./risk-model";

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
});
