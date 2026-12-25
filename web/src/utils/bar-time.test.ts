import { describe, expect, it } from "vitest";
import { barKeyZone, formatBarKey, shortBarKey } from "./bar-time";

const KEY = Date.parse("2026-11-12T00:00:00Z");

describe("K 线行键的显示", () => {
  it("日线及以上只写交易日期，不换算时区：美股日线不会显示成早一天", () => {
    expect(formatBarKey(KEY, "1d", "America/New_York")).toBe("2026-11-12");
    expect(formatBarKey(KEY, "1w", "Asia/Shanghai")).toBe("2026-11-12");
    expect(shortBarKey(KEY, "1d", "Asia/Shanghai", KEY)).toBe("11-12");
    expect(barKeyZone("1d", "Asia/Shanghai")).toBe("UTC");
  });

  it("日内周期按空间时区写时间", () => {
    expect(formatBarKey(KEY, "1h@15m", "Asia/Shanghai")).toBe("2026-11-12 08:00:00 UTC+8");
    expect(shortBarKey(KEY, "5m", "Asia/Shanghai", KEY)).toBe("08:00 UTC+8");
    expect(barKeyZone("5m", "Asia/Shanghai")).toBe("Asia/Shanghai");
    expect(formatBarKey("0", "1d", "UTC")).toBe("—");
  });
});
