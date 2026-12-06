import { describe, expect, it } from "vitest";
import { SUBJECT_CHANGE_EVENTS, eventSpaceId, keyEventLabel, keyEventsLogsQL } from "./key-events";

describe("关键事件的 LogsQL", () => {
  it("一个事件名用精确匹配，多个用 in，不给事件名查全部带事件名的日志", () => {
    expect(keyEventsLogsQL(["admin_login"])).toBe('event:="admin_login"');
    expect(keyEventsLogsQL(SUBJECT_CHANGE_EVENTS)).toBe('event:in("collector_subject_change", "collector_fetch_plan_applied")');
    expect(keyEventsLogsQL([])).toBe("event:*");
  });

  it("空间写成顶层的精确匹配；系统事件查空间字段为空的", () => {
    expect(keyEventsLogsQL(["collector_subject_change"], { spaceId: "crypto" })).toBe(
      'event:="collector_subject_change" space_id:="crypto"'
    );
    expect(keyEventsLogsQL([], { global: true })).toBe('event:* space_id:""');
    // 空间为空字符串时不加条件（不限空间）
    expect(keyEventsLogsQL([], { spaceId: "" })).toBe("event:*");
  });
});

describe("关键事件的显示", () => {
  it("事件名写中文，没有登记的原样显示；空间取字段 space_id", () => {
    expect(keyEventLabel("collector_subject_change")).toBe("标的变更");
    expect(keyEventLabel("admin_login")).toBe("登录");
    expect(keyEventLabel("trade_custom")).toBe("trade_custom");
    expect(eventSpaceId({ fields: { space_id: "crypto" } })).toBe("crypto");
    expect(eventSpaceId({})).toBe("");
  });
});
