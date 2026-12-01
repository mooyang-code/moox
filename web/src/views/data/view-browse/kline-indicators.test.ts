import { describe, expect, it } from "vitest";
import {
  KLINE_INDICATOR_STORAGE_KEY,
  MAX_EXTRA_SUB_INDICATORS,
  canEnableIndicator,
  defaultIndicatorSelection,
  extraSubIndicatorCount,
  indicatorCreatePayload,
  indicatorDisabledReason,
  inferPricePrecision,
  inferVolumePrecision,
  klineChartMinHeight,
  loadIndicatorSelection,
  normalizeIndicatorSelection,
  saveIndicatorSelection,
  toggleIndicator,
  type StorageLike
} from "./kline-indicators";

function memoryStorage(initial: Record<string, string> = {}): StorageLike & { data: Record<string, string> } {
  const data = { ...initial };
  return {
    data,
    getItem: key => (key in data ? data[key] : null),
    setItem: (key, value) => {
      data[key] = value;
    }
  };
}

describe("kline-indicators", () => {
  it("默认开启 VOL 副图，不开启主图叠加指标", () => {
    expect(defaultIndicatorSelection()).toEqual({ main: [], sub: ["VOL"] });
    expect(indicatorCreatePayload("MA")).toEqual({ name: "MA", calcParams: [5, 10, 20, 60] });
    expect(indicatorCreatePayload("EMA")).toEqual({ name: "EMA", calcParams: [12, 26] });
    expect(indicatorCreatePayload("BOLL")).toEqual({ name: "BOLL", calcParams: [20, 2] });
  });

  it("支持主图多选叠加与取消", () => {
    let state = defaultIndicatorSelection();
    state = toggleIndicator(state, "MA").next;
    state = toggleIndicator(state, "EMA").next;
    state = toggleIndicator(state, "BOLL").next;
    expect(state.main).toEqual(["MA", "EMA", "BOLL"]);

    const removed = toggleIndicator(state, "EMA");
    expect(removed.enabled).toBe(false);
    expect(removed.next.main).toEqual(["MA", "BOLL"]);
  });

  it("副图除 VOL 外最多同时开启 2 个，超限时拒绝并允许关闭后再开", () => {
    let state = defaultIndicatorSelection();
    expect(extraSubIndicatorCount(state.sub)).toBe(0);
    expect(indicatorDisabledReason(state, "KDJ")).toBe("");

    state = toggleIndicator(state, "MACD").next;
    state = toggleIndicator(state, "RSI").next;
    expect(state.sub).toEqual(["VOL", "MACD", "RSI"]);
    expect(extraSubIndicatorCount(state.sub)).toBe(MAX_EXTRA_SUB_INDICATORS);
    expect(canEnableIndicator(state, "KDJ")).toBe(false);
    expect(indicatorDisabledReason(state, "KDJ")).toContain("最多同时开启 2 个");

    const blocked = toggleIndicator(state, "KDJ");
    expect(blocked.enabled).toBe(false);
    expect(blocked.blockedReason).toBe(indicatorDisabledReason(state, "KDJ"));
    expect(blocked.next).toEqual(state);

    // 关闭 VOL 不影响非 VOL 副图上限，但仍允许重新开启 VOL
    const withoutVol = toggleIndicator(state, "VOL");
    expect(withoutVol.next.sub).toEqual(["MACD", "RSI"]);
    expect(canEnableIndicator(withoutVol.next, "VOL")).toBe(true);
    expect(canEnableIndicator(withoutVol.next, "KDJ")).toBe(false);

    // 关闭一个非 VOL 指标后可开启 KDJ
    const withoutRsi = toggleIndicator(state, "RSI").next;
    expect(canEnableIndicator(withoutRsi, "KDJ")).toBe(true);
    const withKdj = toggleIndicator(withoutRsi, "KDJ");
    expect(withKdj.enabled).toBe(true);
    expect(withKdj.next.sub).toEqual(["VOL", "MACD", "KDJ"]);
  });

  it("按副图数量返回最小高度，按价格样本推断小数精度", () => {
    expect(klineChartMinHeight(0)).toBe(420);
    expect(klineChartMinHeight(1)).toBe(420);
    expect(klineChartMinHeight(2)).toBe(520);
    expect(klineChartMinHeight(3)).toBe(600);

    expect(inferPricePrecision([])).toBe(2);
    expect(inferPricePrecision([{ open: 1500, high: 1510.5, low: 1495.25, close: 1502 }])).toBe(2);
    expect(inferPricePrecision([{ open: 0.1456, high: 0.15, low: 0.14, close: 0.148 }])).toBe(4);
    expect(inferPricePrecision([{ open: 0.00001234, high: 0.000013, low: 0.000012, close: 0.0000125 }])).toBe(8);
    expect(inferPricePrecision([{ open: 1e-9, high: 2e-9, low: 1e-9, close: 1.5e-9 }])).toBe(8);
    expect(inferPricePrecision([{ open: 1.5e21, high: 1.6e21, low: 1.4e21, close: Number.MAX_VALUE }])).toBe(2);
    expect(inferPricePrecision([{ open: -12.3456, high: -12.1, low: -12.5, close: -12.2 }])).toBe(4);
    expect(
      inferPricePrecision([{ open: Number.NaN, high: Number.POSITIVE_INFINITY, low: Number.NEGATIVE_INFINITY, close: 0 }])
    ).toBe(2);
  });

  it("按成交量样本动态推断 0～6 位小数精度", () => {
    expect(inferVolumePrecision([])).toBe(0);
    expect(inferVolumePrecision([{}])).toBe(0);
    expect(inferVolumePrecision([{ volume: 0 }, { volume: 100 }, { volume: 2500 }])).toBe(0);
    expect(inferVolumePrecision([{ volume: 12.5 }])).toBe(1);
    expect(inferVolumePrecision([{ volume: 100 }, { volume: 0.05 }, { volume: 0.0025 }])).toBe(4);
    expect(inferVolumePrecision([{ volume: 0.001234 }])).toBe(6);
    expect(inferVolumePrecision([{ volume: 0.00123456 }])).toBe(6);
    expect(inferVolumePrecision([{ volume: 1e-7 }])).toBe(6);
    expect(inferVolumePrecision([{ volume: -0.125 }])).toBe(3);
    expect(
      inferVolumePrecision([
        { volume: Number.NaN },
        { volume: Number.POSITIVE_INFINITY },
        { volume: Number.NEGATIVE_INFINITY },
        { volume: 1.5e21 }
      ])
    ).toBe(0);
  });

  it("规范化与本地存储读取对非法数据安全兜底", () => {
    expect(normalizeIndicatorSelection(null)).toEqual({ main: [], sub: ["VOL"] });
    expect(normalizeIndicatorSelection("invalid")).toEqual({ main: [], sub: ["VOL"] });
    expect(normalizeIndicatorSelection([])).toEqual({ main: [], sub: ["VOL"] });
    expect(normalizeIndicatorSelection({})).toEqual({ main: [], sub: ["VOL"] });
    // 仅提供 main 缺少 sub 时，sub 回退默认 VOL
    expect(normalizeIndicatorSelection({ main: ["MA"] })).toEqual({ main: ["MA"], sub: ["VOL"] });
    // 用户明确全部关闭时保留空数组
    expect(normalizeIndicatorSelection({ main: [], sub: [] })).toEqual({ main: [], sub: [] });
    // 过滤未知项、跨区项、重复项与超出上限的副图；位于尾部的 VOL 仍保留
    expect(
      normalizeIndicatorSelection({
        main: ["MA", "VOL", "UNKNOWN", "MA", "BOLL"],
        sub: ["MA", "MACD", "RSI", "KDJ", "MACD", "VOL"]
      })
    ).toEqual({ main: ["MA", "BOLL"], sub: ["MACD", "RSI", "VOL"] });

    // storage 为空或损坏 JSON 兜底
    expect(loadIndicatorSelection(null)).toEqual({ main: [], sub: ["VOL"] });
    expect(loadIndicatorSelection(memoryStorage({ [KLINE_INDICATOR_STORAGE_KEY]: "{broken" }))).toEqual({
      main: [],
      sub: ["VOL"]
    });
    // 抛出异常的存储兜底
    const throwingStorage: StorageLike = {
      getItem: () => {
        throw new Error("denied");
      },
      setItem: () => {
        throw new Error("quota");
      }
    };
    expect(loadIndicatorSelection(throwingStorage)).toEqual({ main: [], sub: ["VOL"] });
    expect(() => saveIndicatorSelection({ main: ["MA"], sub: ["VOL"] }, throwingStorage)).not.toThrow();

    // 正常读写往返
    const store = memoryStorage();
    saveIndicatorSelection({ main: ["MA", "EMA"], sub: ["VOL", "MACD"] }, store);
    expect(loadIndicatorSelection(store)).toEqual({ main: ["MA", "EMA"], sub: ["VOL", "MACD"] });
  });
});
