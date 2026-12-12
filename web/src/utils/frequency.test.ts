import { describe, expect, it } from "vitest";
import {
  STANDARD_FREQUENCIES,
  barSeconds,
  formatBar,
  frequencyMinutes,
  isCanonicalBar,
  isCanonicalFrequency,
  normalizeFrequency,
  parseBar,
  parseFrequency
} from "./frequency";

describe("frequency", () => {
  it("normalizes aliases to canonical frequencies", () => {
    expect(normalizeFrequency("1H")).toBe("1h");
    expect(normalizeFrequency(" 60m ")).toBe("1h");
    expect(normalizeFrequency("1M")).toBe("1mo");
    expect(normalizeFrequency("1m")).toBe("1m");
    expect(normalizeFrequency("1D")).toBe("1d");
    expect(normalizeFrequency("240m")).toBe("4h");
    expect(normalizeFrequency("1440m")).toBe("1d");
    expect(normalizeFrequency("120m")).toBe("2h");
    expect(normalizeFrequency("12H")).toBe("12h");
  });

  it("accepts every divisor of one day as a canonical intraday period", () => {
    for (const value of ["45m", "2h", "3h", "12h", "288m", "90m"]) {
      expect(parseFrequency(value)).toBe(value);
      expect(isCanonicalFrequency(value)).toBe(true);
    }
  });

  it("leaves invalid values for validation to reject", () => {
    // 7m / 50m / 5h 不能整除一天；45M 的大写 M 是月；05m 带前导零；60M 别名已删除；普通频率函数继续拒绝 @。
    for (const value of ["7m", "50m", "5h", "45M", "05m", "60M", "0m", "25h", "2d", "1.5h", "", "1h@15m", "1h@0m", "4h@2h"]) {
      expect(parseFrequency(value)).toBeUndefined();
      expect(normalizeFrequency(value)).toBe(value.trim());
      expect(isCanonicalFrequency(value)).toBe(false);
    }
  });

  it("marks aliases as non canonical", () => {
    for (const value of ["1H", "1M", "60m", "1D", "120m", "1440m"]) {
      expect(isCanonicalFrequency(value)).toBe(false);
    }
    for (const value of STANDARD_FREQUENCIES) {
      expect(isCanonicalFrequency(value)).toBe(true);
    }
  });

  it("reports fixed durations in minutes", () => {
    expect(frequencyMinutes("45m")).toBe(45);
    expect(frequencyMinutes("2h")).toBe(120);
    expect(frequencyMinutes("1d")).toBe(1440);
    expect(frequencyMinutes("1w")).toBe(0);
    expect(frequencyMinutes("1mo")).toBe(0);
    expect(frequencyMinutes("7m")).toBe(0);
    expect(frequencyMinutes("1h@15m")).toBe(0);
  });

  it("parses and normalizes bar frequencies with optional offsets (aligned with Go ParseBar)", () => {
    const cases: Array<{ raw: string; base: string; offsetMinutes: number; canonical: string; isCanonical: boolean }> = [
      // 普通频率（无偏移，含 30s / 1d / 1w / 1mo 与别名）
      { raw: "30s", base: "30s", offsetMinutes: 0, canonical: "30s", isCanonical: true },
      { raw: "30S", base: "30s", offsetMinutes: 0, canonical: "30s", isCanonical: false },
      { raw: "1m", base: "1m", offsetMinutes: 0, canonical: "1m", isCanonical: true },
      { raw: "5m", base: "5m", offsetMinutes: 0, canonical: "5m", isCanonical: true },
      { raw: "45m", base: "45m", offsetMinutes: 0, canonical: "45m", isCanonical: true },
      { raw: "1h", base: "1h", offsetMinutes: 0, canonical: "1h", isCanonical: true },
      { raw: "1H", base: "1h", offsetMinutes: 0, canonical: "1h", isCanonical: false },
      { raw: "60m", base: "1h", offsetMinutes: 0, canonical: "1h", isCanonical: false },
      { raw: "4h", base: "4h", offsetMinutes: 0, canonical: "4h", isCanonical: true },
      { raw: "1d", base: "1d", offsetMinutes: 0, canonical: "1d", isCanonical: true },
      { raw: "1D", base: "1d", offsetMinutes: 0, canonical: "1d", isCanonical: false },
      { raw: "1440m", base: "1d", offsetMinutes: 0, canonical: "1d", isCanonical: false },
      { raw: "24h", base: "1d", offsetMinutes: 0, canonical: "1d", isCanonical: false },
      { raw: "1w", base: "1w", offsetMinutes: 0, canonical: "1w", isCanonical: true },
      { raw: "1W", base: "1w", offsetMinutes: 0, canonical: "1w", isCanonical: false },
      { raw: "1mo", base: "1mo", offsetMinutes: 0, canonical: "1mo", isCanonical: true },
      { raw: "1M", base: "1mo", offsetMinutes: 0, canonical: "1mo", isCanonical: false },
      { raw: "1MO", base: "1mo", offsetMinutes: 0, canonical: "1mo", isCanonical: false },
      { raw: "1Mo", base: "1mo", offsetMinutes: 0, canonical: "1mo", isCanonical: false },

      // 带偏移（规范写法与归一）
      { raw: "1h@15m", base: "1h", offsetMinutes: 15, canonical: "1h@15m", isCanonical: true },
      { raw: "1H@15m", base: "1h", offsetMinutes: 15, canonical: "1h@15m", isCanonical: false },
      { raw: " 1h@15m ", base: "1h", offsetMinutes: 15, canonical: "1h@15m", isCanonical: false },
      { raw: "60m@15m", base: "1h", offsetMinutes: 15, canonical: "1h@15m", isCanonical: false },
      { raw: "1h@0m", base: "1h", offsetMinutes: 0, canonical: "1h", isCanonical: false },
      { raw: "1h@0h", base: "1h", offsetMinutes: 0, canonical: "1h", isCanonical: false },
      { raw: "1H@0H", base: "1h", offsetMinutes: 0, canonical: "1h", isCanonical: false },
      { raw: "1m@0m", base: "1m", offsetMinutes: 0, canonical: "1m", isCanonical: false },
      { raw: "4h@120m", base: "4h", offsetMinutes: 120, canonical: "4h@2h", isCanonical: false },
      { raw: "4h@2h", base: "4h", offsetMinutes: 120, canonical: "4h@2h", isCanonical: true },
      { raw: "4H@2H", base: "4h", offsetMinutes: 120, canonical: "4h@2h", isCanonical: false },
      { raw: "4h@90m", base: "4h", offsetMinutes: 90, canonical: "4h@90m", isCanonical: true },
      { raw: "4h@1h", base: "4h", offsetMinutes: 60, canonical: "4h@1h", isCanonical: true },
      { raw: "4h@60m", base: "4h", offsetMinutes: 60, canonical: "4h@1h", isCanonical: false },
      { raw: "1h@7m", base: "1h", offsetMinutes: 7, canonical: "1h@7m", isCanonical: true },
      { raw: "1h@55m", base: "1h", offsetMinutes: 55, canonical: "1h@55m", isCanonical: true },
      { raw: "15m@5m", base: "15m", offsetMinutes: 5, canonical: "15m@5m", isCanonical: true },
      { raw: "3h@45m", base: "3h", offsetMinutes: 45, canonical: "3h@45m", isCanonical: true },
      { raw: "12h@11h", base: "12h", offsetMinutes: 660, canonical: "12h@11h", isCanonical: true },
      { raw: "12h@719m", base: "12h", offsetMinutes: 719, canonical: "12h@719m", isCanonical: true }
    ];

    for (const tc of cases) {
      expect(parseBar(tc.raw)).toEqual({
        base: tc.base,
        offsetMinutes: tc.offsetMinutes,
        canonical: tc.canonical
      });
      expect(isCanonicalBar(tc.raw)).toBe(tc.isCanonical);
      expect(isCanonicalBar(tc.canonical)).toBe(true);
    }
  });

  it("rejects invalid bar frequencies and offsets (aligned with Go ParseBar)", () => {
    const invalid = [
      "",
      "   ",
      "7m",
      "7m@1m",
      "45M",
      "60M",
      // 偏移 >= 周期
      "1m@1m",
      "15m@15m",
      "15m@20m",
      "1h@60m",
      "1h@1h",
      "1h@75m",
      "4h@240m",
      "4h@4h",
      "4h@300m",
      "12h@720m",
      "12h@12h",
      // 非日内整分钟周期不支持 @（C8）
      "1d@16h",
      "1d@15m",
      "1d@0m",
      "1D@1h",
      "1440m@15m",
      "24h@1h",
      "1w@1h",
      "1w@0m",
      "1mo@1h",
      "1mo@0m",
      "1M@15m",
      "1M@0m",
      "30s@10s",
      "30s@0m",
      // 偏移语法错误
      "1h@30s",
      "1h@0s",
      "1h@15M",
      "1h@05m",
      "1h@00m",
      "1h@00h",
      "1h@01h",
      "01h@15m",
      "1h@-15m",
      "1h@+15m",
      "1h@15",
      "1h@0",
      "1h@1.5h",
      "1h@",
      "@15m",
      "@",
      "1h@15m@5m",
      "1h @ 15m",
      "1h@ 15m",
      "1h @15m",
      "1h@999999m",
      "1h@1d"
    ];

    for (const raw of invalid) {
      expect(parseBar(raw), raw).toBeUndefined();
      expect(isCanonicalBar(raw), raw).toBe(false);
    }
  });

  it("formats bar display text for console", () => {
    expect(formatBar("1h@15m")).toBe("1h（偏移 15 分）");
    expect(formatBar("1H@15m")).toBe("1h（偏移 15 分）");
    expect(formatBar("4h@2h")).toBe("4h（偏移 120 分）");
    expect(formatBar("4h@90m")).toBe("4h（偏移 90 分）");
    expect(formatBar("1h@0m")).toBe("1h");
    expect(formatBar("1h")).toBe("1h");
    expect(formatBar("60m")).toBe("1h");
    expect(formatBar("1M")).toBe("1mo");
    expect(formatBar("1m")).toBe("1m");
    expect(formatBar("1d")).toBe("1d");
    expect(formatBar(" weird ")).toBe("weird");
    expect(formatBar("")).toBe("");
  });

  it("computes base period seconds for bar frequencies", () => {
    expect(barSeconds("30s")).toBe(30);
    expect(barSeconds("1m")).toBe(60);
    expect(barSeconds("15m@5m")).toBe(900);
    expect(barSeconds("45m")).toBe(2700);
    expect(barSeconds("1h")).toBe(3600);
    expect(barSeconds("1h@15m")).toBe(3600);
    expect(barSeconds("1H@15m")).toBe(3600);
    expect(barSeconds("4h@2h")).toBe(14400);
    expect(barSeconds("1d")).toBe(86400);
    expect(barSeconds("1w")).toBe(7 * 86400);
    expect(barSeconds("1mo")).toBe(0);
    expect(barSeconds("1M")).toBe(0);
    expect(barSeconds("1h@60m")).toBe(0);
    expect(barSeconds("1d@16h")).toBe(0);
    expect(barSeconds("weird")).toBe(0);
    expect(barSeconds("")).toBe(0);
  });
});
