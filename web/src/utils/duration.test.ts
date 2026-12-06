import { describe, expect, it } from "vitest";
import { durationText, toSeconds } from "./duration";

describe("durationText", () => {
  it("最多两级单位：秒、分、时、天", () => {
    expect(durationText(45)).toBe("45 秒");
    expect(durationText(133)).toBe("2 分 13 秒");
    expect(durationText(120)).toBe("2 分钟");
    expect(durationText(4560)).toBe("1 小时 16 分");
    expect(durationText(3600)).toBe("1 小时");
    expect(durationText(2 * 86400 + 3 * 3600)).toBe("2 天 3 小时");
    expect(durationText(2 * 86400)).toBe("2 天");
  });

  it("接受数字字符串，负数按 0，缺省与无效值写 —", () => {
    expect(durationText("7200")).toBe("2 小时");
    expect(durationText(-5)).toBe("0 秒");
    expect(durationText(undefined)).toBe("—");
    expect(durationText(null)).toBe("—");
    expect(durationText("")).toBe("—");
    expect(durationText("abc")).toBe("—");
  });
});

describe("toSeconds", () => {
  it("int64 字符串转成非负整数秒，缺省为 null", () => {
    expect(toSeconds("51035")).toBe(51035);
    expect(toSeconds(-3)).toBe(0);
    expect(toSeconds("")).toBeNull();
    expect(toSeconds(undefined)).toBeNull();
  });
});
