import { describe, expect, it } from "vitest";
import type { Replay, StrategyInstance } from "@/api/strategy/types";
import { activeReplays, pendingItems, sortInstancesByPriority, stateOf, type AttentionInput } from "./attention-model";

const NOW = Date.parse("2026-10-10T12:00:00Z");

function instance(id: string, overrides: Partial<StrategyInstance> = {}): StrategyInstance {
  return {
    instance_id: id,
    strategy_id: "s1",
    strategy_name: "动量",
    space_id: "crypto",
    factor_tasks: {},
    logical_account_id: "",
    enabled: true,
    session_id: "sess",
    resolved_json: "{}",
    health: "ok",
    created_at: "0",
    updated_at: "1791590400000",
    confirmed_at: "0",
    ...overrides
  };
}
/** 带当前目标的实例：validUntil 是目标有效期。 */
function targeted(id: string, validUntil: string, overrides: Partial<StrategyInstance> = {}): StrategyInstance {
  return instance(id, { target_valid_until: String(Date.parse(validUntil)), target_count: 1, ...overrides });
}
function input(overrides: Partial<AttentionInput> = {}): AttentionInput {
  return { instances: [], nowMs: NOW, ...overrides };
}

describe("策略的待处理与进行中的回放", () => {
  it("orders enabled instances before disabled ones and degraded before healthy", () => {
    const ordered = sortInstancesByPriority([
      instance("off", { enabled: false, updated_at: "1791590400000" }),
      instance("ok-old", { updated_at: "1791504000000" }),
      instance("deg", { health: "degraded", updated_at: "1791417600000" }),
      instance("ok-new", { updated_at: "1791590400000" })
    ]);
    expect(ordered.map(item => item.instance_id)).toEqual(["deg", "ok-new", "ok-old", "off"]);
  });

  it("按实例自带的当前目标判断状态，不用逐个读目标", () => {
    expect(stateOf(targeted("a", "2026-10-10T13:00:00Z"), NOW)).toBe("valid");
    expect(stateOf(targeted("z", "2026-10-10T13:00:00Z", { target_count: 0 }), NOW)).toBe("zero");
    expect(stateOf(targeted("b", "2026-10-10T11:30:00Z"), NOW)).toBe("expired");
    expect(stateOf(instance("c", { target_valid_until: "0" }), NOW)).toBe("empty");
    expect(stateOf(targeted("d", "2026-10-10T13:00:00Z", { enabled: false }), NOW)).toBe("inactive");
  });

  it("lists one pending item per instance by severity and links to instance detail", () => {
    const items = pendingItems(
      input({
        instances: [
          targeted("deg", "2026-10-10T11:00:00Z", { health: "degraded" }),
          targeted("exp", "2026-10-10T11:00:00Z"),
          instance("off", { enabled: false }),
          targeted("fine", "2026-10-10T13:00:00Z")
        ]
      })
    );
    expect(items.map(item => [item.instanceId, item.kind, item.target])).toEqual([
      ["deg", "degraded", { name: "strategy-detail", params: { instanceId: "deg" } }],
      ["exp", "expired", { name: "strategy-detail", params: { instanceId: "exp" } }]
    ]);
    expect(items[0].title).toBe("动量 · deg");
  });

  it("绑定的组合账户已暂停时列为待处理，链接到组合账户", () => {
    const items = pendingItems(
      input({
        instances: [
          targeted("p", "2026-10-10T13:00:00Z", { logical_account_id: "acc1" }),
          targeted("q", "2026-10-10T13:00:00Z", { logical_account_id: "acc2" })
        ],
        pausedAccounts: new Set(["acc1"])
      })
    );
    expect(items.map(item => [item.instanceId, item.kind])).toEqual([["p", "paused"]]);
    expect(items[0].target).toEqual({ name: "trading-account-detail", params: { logical_account_id: "acc1" } });
  });

  it("keeps only queued and running replays", () => {
    expect(activeReplays([{ status: "queued" }, { status: "failed" }, { status: "running" }] as Replay[])).toHaveLength(2);
  });
});
