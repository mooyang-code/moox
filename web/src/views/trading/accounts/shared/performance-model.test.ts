import { describe, expect, it } from "vitest";
import type { GetPortfolioPerformanceRsp } from "@/api/trade/types";
import {
  buildComparisonChartSpec,
  buildCurveMarkers,
  buildCurveSeries,
  buildDrawdownSeries,
  buildPerfChartSpec,
  drawdownClass,
  fmtDrawdown,
  parseOptionalNumber,
  perfRangeBounds
} from "./performance-model";

const t0 = 1_700_000_000_000; // 整分基准桶
const samplePerf: GetPortfolioPerformanceRsp = {
  ret_info: { code: 0, msg: "ok" },
  settlement_asset: "USDT",
  current_equity: "1100",
  current_nav: "1.1000",
  drawdown_warning_threshold: "0.15",
  curve: [
    { bucket_time: String(t0), equity: "1000", nav: "1.0", basis_reset: false },
    { bucket_time: String(t0 + 60_000), equity: "1550", nav: "1.05", basis_reset: false },
    { bucket_time: String(t0 + 120_000), equity: "1100", nav: "1.1", basis_reset: true }
  ],
  underwater: [
    { time: String(t0), drawdown: "0" },
    { time: String(t0 + 60_000), drawdown: "-0.08" },
    { time: String(t0 + 120_000), drawdown: "-0.02" }
  ],
  cashflows: [
    {
      cashflow_id: "cf_1",
      space_id: "crypto",
      logical_account_id: "la_1",
      cashflow_source: "MANUAL",
      asset: "USDT",
      amount: "500",
      value: "500",
      valuation_source: "MANUAL_INPUT",
      // 发生在 t0 + 60_000 桶内的第 30 秒：按后端 t_i + 60_000 > t_cf 规则应归属 t0 + 60_000 桶，而非推迟到下一桶
      occurred_at: String(t0 + 60_000 + 30_000),
      status: "CONFIRMED",
      note: "补录转入"
    },
    {
      cashflow_id: "cf_2",
      space_id: "crypto",
      logical_account_id: "la_1",
      cashflow_source: "MANUAL",
      asset: "USDT",
      amount: "-100",
      value: "-100",
      valuation_source: "MANUAL_INPUT",
      occurred_at: String(t0 + 60_000 + 40_000),
      status: "IGNORED"
    }
  ]
};

describe("performance-model", () => {
  it("parses optional numbers while treating empty or blank protojson strings as null", () => {
    expect(parseOptionalNumber(undefined)).toBeNull();
    expect(parseOptionalNumber(null)).toBeNull();
    expect(parseOptionalNumber("")).toBeNull();
    expect(parseOptionalNumber("   ")).toBeNull();
    expect(parseOptionalNumber("NaN")).toBeNull();
    expect(parseOptionalNumber("Infinity")).toBeNull();
    expect(parseOptionalNumber("0")).toBe(0);
    expect(parseOptionalNumber(0)).toBe(0);
    expect(parseOptionalNumber("1.25")).toBe(1.25);
    expect(parseOptionalNumber("-0.5")).toBe(-0.5);
  });

  it("formats non-negative backend drawdown ratios as unsigned percentages, same as replay and risk", () => {
    expect(fmtDrawdown("0.15")).toBe("15.00%");
    expect(fmtDrawdown("-0.15")).toBe("15.00%");
    expect(fmtDrawdown("0")).toBe("0.00%");
    expect(fmtDrawdown("")).toBe("—");
    expect(drawdownClass("0.15")).toBe("tx-neg");
    expect(drawdownClass("-0.05")).toBe("tx-neg");
    expect(drawdownClass("0")).toBe("");
    expect(drawdownClass(undefined)).toBe("");
  });

  it("computes range bounds and omits start/end for all", () => {
    expect(perfRangeBounds("all", t0)).toEqual({});
    expect(perfRangeBounds("7d", t0)).toEqual({
      start_time: String(t0 - 7 * 86_400_000),
      end_time: String(t0)
    });
  });

  it("transforms curve series for nav, cumulative return, and equity views", () => {
    const nav = buildCurveSeries(samplePerf.curve, "nav");
    expect(nav.map(p => p.value)).toEqual([1, 1.05, 1.1]);

    const ret = buildCurveSeries(samplePerf.curve, "return");
    expect(ret[0].value).toBeCloseTo(0, 8);
    expect(ret[1].value).toBeCloseTo(0.05, 8);
    expect(ret[2].value).toBeCloseTo(0.1, 8);

    const eq = buildCurveSeries(samplePerf.curve, "equity");
    expect(eq.map(p => p.value)).toEqual([1000, 1550, 1100]);
  });

  it("anchors confirmed cashflows using t_i + 60s > t_cf matching backend nav.go and ignores IGNORED cashflows", () => {
    const series = buildCurveSeries(samplePerf.curve, "nav");
    const markers = buildCurveMarkers(series, samplePerf.cashflows, "USDT");
    expect(markers).toHaveLength(2);
    expect(markers[0]).toMatchObject({
      time: t0 + 60_000,
      value: 1.05,
      kind: "inflow",
      kindLabel: "资金流入"
    });
    expect(markers[0].summary).toContain("手工补录");
    expect(markers[0].summary).toContain("+500.00 USDT");
    expect(markers[1]).toMatchObject({
      time: t0 + 120_000,
      value: 1.1,
      kind: "basis_reset"
    });
  });

  it("disables dimension tooltip on scatter markers and enables autoRange/clip on drawdown threshold markLine", () => {
    const navSpec = buildPerfChartSpec(samplePerf, "nav", "UTC", "USDT") as Record<string, any>;
    expect(navSpec.type).toBe("common");
    expect(navSpec.series).toHaveLength(2);
    expect(navSpec.series[1].tooltip.dimension.visible).toBe(false);

    const ddSpec = buildPerfChartSpec(samplePerf, "drawdown", "Asia/Shanghai", "USDT") as Record<string, any>;
    expect(ddSpec.type).toBe("area");
    expect(ddSpec.markLine[0].clip).toBe(true);
    expect(ddSpec.markLine[0].label.confine).toBe(true);
    expect(ddSpec.axes[1].softMin).toBe(-0.15);
    expect(buildDrawdownSeries(samplePerf.underwater)).toHaveLength(3);
  });

  it("separates identically named comparison targets by seriesId, preserves tag colors, and renders single-point markers cleanly", () => {
    const singlePointPerf: GetPortfolioPerformanceRsp = {
      ...samplePerf,
      curve: [{ bucket_time: String(t0), equity: "1000", nav: "1.0" }]
    };
    const compareSpec = buildComparisonChartSpec(
      [
        { id: "tag:t1", label: "同名策略", color: "#722ed1", perf: samplePerf },
        { id: "logical:l1", label: "同名策略", perf: singlePointPerf }
      ],
      "return",
      "UTC"
    ) as Record<string, any>;
    expect(compareSpec.type).toBe("line");
    expect(compareSpec.seriesField).toBe("seriesId");
    expect(compareSpec.color.domain).toEqual(["tag:t1", "logical:l1"]);
    expect(compareSpec.color.range[0]).toBe("#722ed1");
    expect(compareSpec.point.visible).toBe(true);
    expect(compareSpec.point.style.visible({ single: true })).toBe(true);
    expect(compareSpec.point.style.visible({ single: false })).toBe(false);

    // 全部为多点系列时完全关闭 point 图元，不产生冗余描边节点
    const multiOnlySpec = buildComparisonChartSpec(
      [{ id: "tag:t1", label: "多点策略", perf: samplePerf }],
      "nav",
      "UTC"
    ) as Record<string, any>;
    expect(multiOnlySpec.point).toEqual({ visible: false });
  });

  it("极小回撤按展示精度四舍五入为 0 时不显示红色 -0.00%", () => {
    expect(fmtDrawdown("0.00001")).toBe("0.00%");
    expect(drawdownClass("0.00001")).toBe("");
    expect(fmtDrawdown("0.00004")).toBe("0.00%");
    expect(drawdownClass("0.00004")).toBe("");
    expect(fmtDrawdown("0.0001")).toBe("0.01%");
    expect(drawdownClass("0.0001")).toBe("tx-neg");
  });
  it("uses NAV 1 as the return baseline only when the curve starts at inception and the first point is not a basis reset", () => {
    const curve = [
      { bucket_time: String(t0), equity: "1020", nav: "1.02", basis_reset: false },
      { bucket_time: String(t0 + 60_000), equity: "1122", nav: "1.122", basis_reset: false }
    ];
    // 窗口内：以第一个点为起点
    expect(buildCurveSeries(curve, "return").map(p => p.value)).toEqual([0, expect.closeTo(0.1, 10)]);
    // 成立以来：以净值 1 为起点，终点与“成立以来”收益一致
    expect(buildCurveSeries(curve, "return", true).map(p => p.value)).toEqual([
      expect.closeTo(0.02, 10),
      expect.closeTo(0.122, 10)
    ]);
    // 首个点是口径重置时没有可信的初始净值，仍以该点为起点
    const resetCurve = [{ ...curve[0], basis_reset: true }, curve[1]];
    expect(buildCurveSeries(resetCurve, "return", true)[0].value).toBe(0);
  });

  it("gives every comparison series a distinct color when tags share a color or collide with the palette", () => {
    const spec = buildComparisonChartSpec(
      [
        { id: "tag:a", label: "标签甲", color: "#165DFF", perf: samplePerf },
        { id: "tag:b", label: "标签乙", color: "#165dff", perf: samplePerf },
        { id: "logical:l1", label: "组合一", perf: samplePerf }
      ],
      "nav",
      "UTC"
    ) as Record<string, any>;
    const colors = spec.color.range as string[];
    expect(colors[0]).toBe("#165dff");
    expect(new Set(colors).size).toBe(3);
  });
});
