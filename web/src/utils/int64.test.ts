import { describe, expect, it } from "vitest";
import { hasInt64 } from "./int64";

describe("hasInt64", () => {
  it("零值、空值与非法值都算没有值", () => {
    for (const raw of ["0", "", undefined, null, 0, "abc", "-5"]) expect(hasInt64(raw)).toBe(false);
  });
  it("正数字符串与正数算有值", () => {
    expect(hasInt64("1717200000")).toBe(true);
    expect(hasInt64(1)).toBe(true);
  });
});
