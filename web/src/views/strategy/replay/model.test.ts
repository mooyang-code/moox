import { describe, expect, it } from "vitest";
import {
  buildReplaySeriesCsv,
  capacityUnitLabel,
  defaultSplitTimeMs,
  drawdownSeries,
  drawdownSubtext,
  drawdownTooltip,
  equityExposureSeries,
  equitySeries,
  equitySummary,
  formatCapacity,
  replayRangeLabel,
  mergeBars,
  parseBarDetail,
  parseMetrics,
  parseReplayVersions,
  returnDistribution,
  replayCalendarLabel,
  replayFillModeLabel,
  replayFormFromReplay,
  replayMetricsLine,
  recentRange,
  replayBarParams,
  replayFeeText,
  replayThresholdText,
  replayFunding,
  replayInputLabel,
  replayPoolPeriods,
  replayStatusLabel,
  replayTasksText,
  replayUsesSwap
} from "./model";

describe("replay model helpers", () => {
  it("parses finished metrics and ignores empty ones", () => {
    const metrics = parseMetrics(
      '{"bars":10,"ok_bars":9,"skipped_bars":1,"total_return":0.12,"max_drawdown":0.05,"limitations":["研究回放"],"factors":{"ma":"sha256:x"}}'
    );
    expect(metrics).toMatchObject({ bars: 10, ok_bars: 9, total_return: 0.12, limitations: ["研究回放"] });
    expect(parseMetrics("{}")).toBeNull();
    expect(parseMetrics("oops")).toBeNull();
  });

  it("builds an equity series and summarizes the ledger", () => {
    const series = equitySeries([
      {
        bar_end_time: "1788224400000",
        status: "ok",
        targets: [],
        positions_json: "{}",
        summary_json: "{}",
        bar_return: 0,
        equity: 1,
        turnover: 0,
        fee: 0,
        holdings: 0,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      },
      {
        bar_end_time: "bad",
        status: "ok",
        targets: [],
        positions_json: "{}",
        summary_json: "{}",
        bar_return: 0,
        equity: 1.1,
        turnover: 0,
        fee: 0,
        holdings: 0,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      }
    ]);
    expect(series).toHaveLength(1);
    expect(replayStatusLabel("queued")).toBe("排队中");
    expect(replayStatusLabel("running")).toBe("运行中");
    expect(replayStatusLabel("succeeded")).toBe("已完成");
  });

  it("keeps annualized return optional", () => {
    expect(parseMetrics('{"bars":3,"annualized_return":0.5}')?.annualized_return).toBe(0.5);
    expect(parseMetrics('{"bars":3}')?.annualized_return).toBeNull();
  });

  it("merges bars incrementally and reads skip reasons", () => {
    const bar = (time: string) => ({
      bar_end_time: time,
      status: "ok",
      targets: [],
      positions_json: "{}",
      summary_json: "{}",
      bar_return: 0,
      equity: 1,
      turnover: 0,
      fee: 0,
      holdings: 0,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    });
    const known = [bar("2026-09-01T01:00:00Z"), bar("2026-09-01T02:00:00Z")];
    const merged = mergeBars(known, [bar("2026-09-01T02:00:00Z"), bar("2026-09-01T03:00:00Z")]);
    expect(merged.map(item => item.bar_end_time)).toEqual([
      "2026-09-01T01:00:00Z",
      "2026-09-01T02:00:00Z",
      "2026-09-01T03:00:00Z"
    ]);
    expect(mergeBars(known, [])).toBe(known);
  });

  it("builds recent ranges ending at the current whole hour", () => {
    const now = Date.parse("2026-10-08T15:42:10Z");
    expect(recentRange(7, now)).toEqual([Date.parse("2026-10-01T15:00:00Z"), Date.parse("2026-10-08T15:00:00Z")]);
  });

  it("parses a bar's ledger and summary for the detail row", () => {
    const bar = {
      bar_end_time: "1788224400000",
      status: "ok",
      targets: [],
      positions_json:
        '{"cash":0.5,"positions":{"B":{"quantity":2,"last_price":0.25,"value":0.5,"frozen":true,"missing_bars":2},"A":{"quantity":1,"last_price":1,"value":1}}}',
      summary_json:
        '{"decision":{"notes":["说明"]},"ledger":{"traded":0.3,"fee":0.001,"slippage":0.000015,"funding":-0.00002,"unfilled":["C"],"liquidated":["D"]}}',
      bar_return: 0,
      equity: 2,
      turnover: 0,
      fee: 0,
      holdings: 2,
      frozen: 1,
      skip_reason: "",
      unfilled: 1,
      liquidated: 1
    };
    const detail = parseBarDetail(bar);
    expect(detail.cash).toBe(0.25);
    expect(detail.positions.map(position => position.id)).toEqual(["A", "B"]);
    expect(detail.positions[1]).toMatchObject({ frozen: true, missing_bars: 2 });
    expect(detail).toMatchObject({
      traded: 0.3,
      fee: 0.001,
      slippage: 0.000015,
      funding: -0.00002,
      unfilled: ["C"],
      liquidated: ["D"],
      notes: ["说明"],
      buyScale: null
    });
    expect(parseBarDetail({ ...bar, positions_json: "", summary_json: "oops" })).toMatchObject({
      positions: [],
      notes: [],
      cash: 0,
      buyScale: null
    });
    expect(parseBarDetail({ ...bar, summary_json: '{"ledger":{"buy_scale":0}}' }).buyScale).toBe(0);
    expect(parseBarDetail({ ...bar, summary_json: '{"ledger":{"buy_scale":0.4}}' }).buyScale).toBe(0.4);
  });

  it("labels positions by market, orders by absolute value and keeps shorts negative", () => {
    const bar = {
      bar_end_time: "1788224400000",
      status: "ok",
      targets: [],
      positions_json:
        '{"cash":10,"positions":{"A|spot":{"quantity":1,"last_price":10,"value":10},"B|swap":{"quantity":-5,"last_price":20,"value":-100}}}',
      summary_json: '{"ledger":{"unfilled":["C|swap"],"liquidated":["D|spot"]}}',
      bar_return: 0,
      equity: 20,
      turnover: 0,
      fee: 0,
      spot_value: 10,
      swap_value: -100,
      holdings: 2,
      frozen: 0,
      skip_reason: "",
      unfilled: 1,
      liquidated: 1
    };
    const detail = parseBarDetail(bar);
    expect(detail.positions.map(position => position.label)).toEqual(["B（永续）", "A（现货）"]);
    expect(detail.positions[0]).toMatchObject({ id: "B|swap", value: -100, quantity: -5 });
    expect(detail.unfilled).toEqual(["C（永续）"]);
    expect(detail.liquidated).toEqual(["D（现货）"]);
  });

  it("describes the replay tasks and fees by market", () => {
    const single = { tasks: { spot: { factor_task_id: "ftask_a", dataset_id: "v" } }, spot_fee_bps: 10, swap_fee_bps: 0 };
    const mixed = {
      tasks: { swap: { factor_task_id: "ftask_b", dataset_id: "w" }, spot: { factor_task_id: "ftask_a", dataset_id: "v" } },
      spot_fee_bps: 10,
      swap_fee_bps: 5
    };
    expect(replayTasksText(single)).toBe("ftask_a");
    expect(replayTasksText(mixed)).toBe("现货 ftask_a、永续 ftask_b");
    expect(replayFeeText(single)).toBe("10 bps");
    expect(replayFeeText(mixed)).toBe("现货 10 bps、永续 5 bps");
    expect(replayFeeText({ ...single, slippage_bps: 3 }), "有滑点时写在手续费后面").toBe("10 bps，滑点 3 bps");
    expect(replayThresholdText(0.07)).toBe("7%");
    expect(replayThresholdText(0)).toBe("每根精确调仓");
    expect(replayInputLabel("compute")).toBe("因子现算");
    expect(replayInputLabel("view")).toBe("结果 View");
    expect(replayInputLabel(undefined)).toBe("结果 View");
    expect(replayBarParams("{}")).toEqual([]);
    expect(replayBarParams('{"b":{"y":{"default":2}},"a":{"x":{"default":1.5,"overrides":{"A":3}}}}')).toEqual([
      "a x = 1.5（另有 1 个标的单独取值）",
      "b y = 2"
    ]);
    expect(replayUsesSwap(single)).toBe(false);
    expect(replayUsesSwap(mixed)).toBe(true);
    expect(replayUsesSwap(null)).toBe(false);
  });

  it("summarizes the equity curve in text", () => {
    const point = (time: string, equity: number) => ({
      bar_end_time: time,
      status: "ok",
      targets: [],
      positions_json: "{}",
      summary_json: "{}",
      bar_return: 0,
      equity,
      turnover: 0,
      fee: 0,
      holdings: 0,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    });
    expect(equitySummary([], "UTC")).toBe("暂无权益曲线");
    const points = [point("2026-09-01T01:00:00Z", 1), point("2026-09-01T02:00:00Z", 1.2), point("2026-09-01T03:00:00Z", 0.9)];
    expect(equitySummary(points, "UTC")).toBe(
      "权益曲线：共 3 根，2026-09-01 01:00:00 UTC 权益 1.0000，2026-09-01 03:00:00 UTC 权益 0.9000，最高 1.2000，最低 0.9000"
    );
    expect(equitySummary(points, "Asia/Shanghai")).toContain("2026-09-01 09:00:00 UTC+8 权益 1.0000");

    // 超过 V8 函数参数展开上限的长序列也能用循环归约算出极值，不触发栈溢出
    const baseMs = Date.UTC(2026, 8, 1, 0, 0, 0);
    const largeSeries = Array.from({ length: 130_000 }, (_, idx) =>
      point(String(baseMs + idx * 60_000), idx === 50_000 ? 2.5 : idx === 100_000 ? 0.5 : 1)
    );
    expect(equitySummary(largeSeries, "UTC")).toContain("共 130000 根");
    expect(equitySummary(largeSeries, "UTC")).toContain("最高 2.5000，最低 0.5000");
  });

  it("labels A-share daily ranges with dates in the space zone, other ranges with times", () => {
    const sh = "Asia/Shanghai";
    expect(replayRangeLabel({ calendar: "cn_stock", start_time: "1788192000000", end_time: "1790784000000" }, sh)).toBe(
      "2026-09-01 UTC+8 → 2026-10-01 UTC+8（不含结束日）"
    );
    expect(replayRangeLabel({ calendar: "crypto_24x7", start_time: "1788220800000", end_time: "1788307200000" }, "UTC")).toBe(
      "2026-09-01 00:00 UTC → 2026-09-02 00:00 UTC"
    );
    // 港股日线同样按日期写（空间时区 Asia/Hong_Kong）。
    expect(
      replayRangeLabel({ calendar: "hk_stock", start_time: "1793462400000", end_time: "1794931200000" }, "Asia/Hong_Kong")
    ).toBe("2026-11-01 UTC+8 → 2026-11-18 UTC+8（不含结束日）");
    // A 股日内的区间是真实时刻，按空间时区写时刻。
    expect(replayRangeLabel({ calendar: "cn_stock", start_time: "1791428400000", end_time: "1791437400000" }, sh)).toBe(
      "2026-10-08 11:00 UTC+8 → 2026-10-08 13:30 UTC+8"
    );
  });
});

describe("回放对比", () => {
  it("列表显示累计收益和最大回撤；还没有指标时为空", () => {
    expect(replayMetricsLine('{"bars":10,"total_return":0.1234,"max_drawdown":0.05}')).toBe("累计收益 12.34% · 最大回撤 5.00%");
    expect(replayMetricsLine("")).toBe("");
  });

  it("按此配置重新发起：带上当时的 DSL、任务、区间和手续费", () => {
    const base = {
      replay_id: "r1",
      strategy_id: "s1",
      dsl_yaml: "name: demo",
      tasks: { swap: { factor_task_id: "ft1", dataset_id: "v1" } },
      start_time: "1790812800000",
      end_time: "1790899200000",
      spot_fee_bps: 8,
      swap_fee_bps: 5,
      slippage_bps: 2,
      rebalance_threshold: 0.07
    } as never;
    expect(replayFormFromReplay(base)).toMatchObject({
      source: "dsl",
      dsl_yaml: "name: demo",
      instance_id: "",
      instance_strategy_id: "",
      tasks: { swap: "ft1" },
      range: [Date.UTC(2026, 9, 1), Date.UTC(2026, 9, 2)],
      spot_fee_bps: 8,
      swap_fee_bps: 5,
      slippage_bps: 2,
      rebalance_threshold_pct: 7
    });
    // 资金费列随配置带回表单，没写时为空串。
    expect(replayFormFromReplay(base)).toMatchObject({ funding_column: "" });
    expect(replayFormFromReplay({ ...(base as object), funding_column: "funding_rate" } as never)).toMatchObject({
      funding_column: "funding_rate"
    });
  });
});

describe("策略池回放", () => {
  const bar = (time: string, summary: unknown, status = "ok") =>
    ({
      bar_end_time: time,
      status,
      targets: [],
      positions_json: "{}",
      summary_json: typeof summary === "string" ? summary : JSON.stringify(summary),
      bar_return: 0,
      equity: 1,
      turnover: 0,
      fee: 0,
      spot_value: 0,
      swap_value: 0,
      holdings: 0,
      frozen: 0,
      skip_reason: "",
      unfilled: 0,
      liquidated: 0
    }) as never;
  const decision = (ratio: string) => ({
    decision: {
      pool: { method: "drift", members: [{ id: "a", status: "ok", ratio, drifted: "0.31" }], drift: { phase: "drift" } },
      limits: [{ instrument_id: "BTC", side: "long", excess: "0.1", round: 1 }]
    },
    ledger: {}
  });

  it("池明细在每期 summary_json 的 decision 下，按时间从旧到新整理", () => {
    const periods = replayPoolPeriods(
      [bar("2026-09-01T02:00:00Z", decision("0.4"), "skipped"), bar("2026-09-01T01:00:00Z", decision("0.3"))],
      "rp1"
    );
    expect(periods.map(item => [item.time, item.sessionId, item.resultStatus, item.members[0].ratio])).toEqual([
      ["2026-09-01T01:00:00Z", "rp1", "ok", 0.3],
      ["2026-09-01T02:00:00Z", "rp1", "skipped", 0.4]
    ]);
    expect(periods[0]).toMatchObject({ method: "drift", drift: { phase: "drift" } });
    expect(periods[0].members[0].drifted).toBe(0.31);
    expect(periods[0].limits).toEqual([{ instrumentId: "BTC", side: "long", excess: 0.1, round: 1, to: "" }]);
  });

  it("单策略回放、brief 记录与损坏的摘要没有池明细", () => {
    expect(
      replayPoolPeriods(
        [
          bar("2026-09-01T01:00:00Z", { decision: { rules: {} }, ledger: {} }),
          bar("2026-09-01T02:00:00Z", "{}"),
          bar("2026-09-01T03:00:00Z", "{坏的"),
          bar("2026-09-01T04:00:00Z", { pool: { members: [{ id: "a" }] } })
        ],
        "r"
      )
    ).toEqual([]);
  });

  it("资金费列：单策略回放取回放任务上的，策略池回放取池 DSL 的 fees.funding_column", () => {
    expect(replayFunding({ funding_column: "funding_rate", dsl_yaml: "" })).toBe("funding_rate");
    expect(
      replayFunding({ funding_column: "", dsl_yaml: "strategy_pool:\n  fees: {swap_bps: 5, funding_column: funding_rate}\n" })
    ).toBe("funding_rate");
    expect(replayFunding({ funding_column: "", dsl_yaml: "strategy_pool:\n  fees: {swap_bps: 5}\n" })).toBe("");
    expect(replayFunding({ funding_column: "", dsl_yaml: "name: [" })).toBe("");
    expect(replayFunding({ funding_column: "" } as never)).toBe("");
  });

  it("解析风险调整指标与最大回撤起止/恢复副行提示", () => {
    const m = parseMetrics(
      JSON.stringify({
        bars: 20,
        ok_bars: 18,
        skipped_bars: 2,
        initial_equity: 1,
        final_equity: 1.2,
        total_return: 0.2,
        annualized_return: 0.8,
        max_drawdown: 0.1,
        annualized_volatility: 0.25,
        daily_annualized_volatility: 0.21,
        sharpe_ratio: 1.85,
        daily_sharpe_ratio: 1.72,
        sortino_ratio: 2.4,
        calmar_ratio: 8,
        fitness: 1.35,
        total_traded: 12.5,
        total_slippage: 0.0025,
        gross_margin_bps: 18.4,
        net_margin_bps: 12.1,
        max_drawdown_peak_at: "2026-09-01T01:00:00Z",
        max_drawdown_trough_at: "2026-09-01T04:00:00Z",
        max_drawdown_recovered_at: "2026-09-01T08:00:00Z",
        max_drawdown_bars: 3,
        max_drawdown_recovery_bars: 4,
        positive_bars: 11,
        negative_bars: 7,
        flat_bars: 2,
        bar_win_rate: 0.6111,
        bar_payoff_ratio: 1.32,
        limitations: []
      })
    )!;
    expect(m.sharpe_ratio).toBe(1.85);
    expect(m.daily_sharpe_ratio).toBe(1.72);
    expect(m.daily_annualized_volatility).toBe(0.21);
    expect(m.fitness).toBe(1.35);
    expect(m.total_traded).toBe(12.5);
    expect(m.total_slippage).toBe(0.0025);
    expect(m.gross_margin_bps).toBe(18.4);
    expect(m.net_margin_bps).toBe(12.1);
    expect(m.sortino_ratio).toBe(2.4);

    // 旧版回放缺少 total_traded 与 total_slippage：两者均解析为 null，避免误显示为 0.00%。
    const legacy = parseMetrics(JSON.stringify({ bars: 10, total_return: 0.05, total_fee: 0.001 }))!;
    expect(legacy.total_traded).toBeNull();
    expect(legacy.total_slippage).toBeNull();
    expect(legacy.gross_margin_bps).toBeNull();
    expect(legacy.daily_sharpe_ratio).toBeNull();
    expect(legacy.fitness).toBeNull();

    // 新版回放含 total_traded 但滑点为 0（后端 omitempty 省略 total_slippage）：total_slippage 归 0；且零值与负值 Margin/Fitness 正确保留。
    const newZeroSlip = parseMetrics(
      JSON.stringify({
        bars: 10,
        total_traded: 5.5,
        gross_margin_bps: 0,
        net_margin_bps: -3.25,
        daily_sharpe_ratio: -0.8,
        fitness: -0.42
      })
    )!;
    expect(newZeroSlip.total_traded).toBe(5.5);
    expect(newZeroSlip.total_slippage).toBe(0);
    expect(newZeroSlip.gross_margin_bps).toBe(0);
    expect(newZeroSlip.net_margin_bps).toBe(-3.25);
    expect(newZeroSlip.fitness).toBe(-0.42);
    expect(m.calmar_ratio).toBe(8);
    expect(m.annualized_volatility).toBe(0.25);
    expect(m.bar_win_rate).toBe(0.6111);
    expect(m.bar_payoff_ratio).toBe(1.32);
    expect(drawdownSubtext(m)).toBe("峰值→谷底 3 期，恢复 4 期");
    expect(drawdownTooltip(m, "UTC")).toContain("峰值 2026-09-01 01:00:00 UTC");
    expect(drawdownTooltip(m, "UTC")).toContain("恢复 2026-09-01 08:00:00 UTC");
    expect(drawdownSubtext({ max_drawdown: 0.1, max_drawdown_bars: 5, max_drawdown_recovery_bars: null })).toBe(
      "峰值→谷底 5 期，尚未恢复"
    );
    expect(drawdownSubtext({ max_drawdown: 0, max_drawdown_bars: 0, max_drawdown_recovery_bars: null })).toBe("");
  });

  it("构造权益与仓位/敞口序列、水下回撤、收益分布及持仓权重", () => {
    const mk = (ts: string, equity: number, barReturn: number, spot: number, swap: number, swapGross: number) =>
      ({
        bar_end_time: ts,
        status: "ok",
        targets: [],
        positions_json:
          '{"cash":0.2,"positions":{"BTC|swap":{"quantity":1,"last_price":1,"value":1},"ETH|swap":{"quantity":-1,"last_price":1,"value":-1}}}',
        summary_json: "{}",
        params_json: "{}",
        bar_return: barReturn,
        equity,
        turnover: 0.1,
        fee: 0.001,
        spot_value: spot,
        swap_value: swap,
        swap_gross_value: swapGross,
        holdings: 2,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      }) as never;

    const sample = [
      mk("2026-09-01T01:00:00Z", 1.0, 0.0, 0.5, 0, 2.0),
      mk("2026-09-01T02:00:00Z", 1.2, 0.2, 0.6, 0.2, 2.4),
      mk("2026-09-01T03:00:00Z", 0.9, -0.25, 0.45, -0.3, 1.8),
      mk("2026-09-01T04:00:00Z", 1.08, 0.2, 0.54, 0, 2.16),
      mk("2026-09-01T05:00:00Z", 1.08, 0.0, 0, 0, 0)
    ];

    const spotExp = equityExposureSeries(sample, false);
    expect(spotExp.equity).toHaveLength(5);
    expect(spotExp.exposure.map(p => [p.series, p.ratio])).toEqual([
      ["仓位利用率", 0.5],
      ["仓位利用率", 0.5],
      ["仓位利用率", 0.5],
      ["仓位利用率", 0.5],
      ["仓位利用率", 0]
    ]);

    const swapExp = equityExposureSeries(sample, true);
    // 首期：spot=0.5, swapGross=2.0, swapNet=0, eq=1.0 → 总敞口 2.5，净敞口 0.5。
    expect(swapExp.exposure.slice(0, 2)).toMatchObject([
      { series: "总敞口率", ratio: 2.5 },
      { series: "净敞口率", ratio: 0.5 }
    ]);

    const dd = drawdownSeries(sample, 1.0);
    expect(dd.map(p => Number(p.drawdown.toFixed(4)))).toEqual([0, 0, -0.25, -0.1, -0.1]);

    const distAll = returnDistribution(sample, { excludeFlat: false });
    expect(distAll).toMatchObject({ totalBars: 5, usedBars: 5, positive: 2, negative: 1, flat: 2 });
    expect(distAll.bins.reduce((s, b) => s + b.count, 0)).toBe(5);
    expect(distAll.stdDev).not.toBeNull();
    expect(distAll.skewness).not.toBeNull();
    expect(distAll.excessKurtosis).not.toBeNull();

    const distNoFlat = returnDistribution(sample, { excludeFlat: true });
    expect(distNoFlat).toMatchObject({ totalBars: 5, usedBars: 3, positive: 2, negative: 1, flat: 2 });
    expect(distNoFlat.bins.reduce((s, b) => s + b.count, 0)).toBe(3);

    const detail = parseBarDetail(sample[0]);
    expect(detail.positions.map(p => [p.id, p.weight])).toEqual([
      ["BTC|swap", 1],
      ["ETH|swap", -1]
    ]);
    expect(detail.maxWeightScale).toBe(1);
  });

  it("导出带 UTF-8 BOM 的周期 CSV，含永续与现货列且防公式注入", () => {
    const csv = buildReplaySeriesCsv(
      [
        {
          bar_end_time: "2026-09-01T01:00:00Z",
          status: "skipped",
          targets: [],
          positions_json: "{}",
          summary_json: "{}",
          params_json: "{}",
          bar_return: -0.05,
          equity: 0.95001234,
          turnover: 0.12000123,
          fee: 0.00000045,
          spot_value: 0.2,
          swap_value: -0.1,
          swap_gross_value: 1.5,
          holdings: 2,
          frozen: 0,
          skip_reason: "=SUM(A1)",
          unfilled: 1,
          liquidated: 0
        }
      ],
      { zone: "UTC", usesSwap: true, initialEquity: 1 }
    );
    expect(csv.startsWith("\uFEFF")).toBe(true);
    expect(csv).toContain("永续净名义价值,永续总名义价值,总敞口率(%),净敞口率(%)");
    expect(csv).toContain("'=SUM(A1)");
    expect(csv).toContain("0.95001234");
    expect(csv).toContain("12.000123");
    expect(csv).toContain("0.00000045");
    expect(csv).toContain("1.50000000");

    // 现货/股票模式导出 14 列（不含永续列）并正确转义逗号、双引号与换行
    const spotCsv = buildReplaySeriesCsv(
      [
        {
          bar_end_time: "2026-09-01T01:00:00Z",
          status: "skipped",
          targets: [],
          positions_json: "{}",
          summary_json: "{}",
          params_json: "{}",
          bar_return: 0,
          equity: 0,
          turnover: 0,
          fee: 0,
          spot_value: 0,
          swap_value: 0,
          swap_gross_value: 0,
          holdings: 0,
          frozen: 0,
          skip_reason: 'a, "b"\nc',
          unfilled: 0,
          liquidated: 0
        }
      ],
      { zone: "UTC", usesSwap: false, initialEquity: 1 }
    );
    expect(spotCsv).toContain("现货市值,仓位利用率(%),持仓数");
    expect(spotCsv).not.toContain("永续总名义价值");
    expect(spotCsv).toContain('"a, ""b""\nc"');

    // 边界：首根即回撤时 drawdownTooltip 补写“峰值 初始权益”；爆仓截断收益分布；equity<=0 与杠杆仓位 maxWeightScale>1
    expect(
      drawdownTooltip(
        { max_drawdown_peak_at: "", max_drawdown_trough_at: "2026-09-01T01:00:00Z", max_drawdown_recovered_at: "" },
        "UTC"
      )
    ).toBe("峰值 初始权益 · 谷底 2026-09-01 01:00:00 UTC");

    const bankruptBars = [
      {
        bar_end_time: "2026-09-01T01:00:00Z",
        status: "ok",
        targets: [],
        positions_json: '{"cash":0,"positions":{"BTC|swap":{"quantity":2,"last_price":1,"value":2}}}',
        summary_json: "{}",
        params_json: "{}",
        bar_return: 0.1,
        equity: 1,
        turnover: 0,
        fee: 0,
        spot_value: 0,
        swap_value: 2,
        swap_gross_value: 2,
        holdings: 1,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      },
      {
        bar_end_time: "2026-09-01T02:00:00Z",
        status: "ok",
        targets: [],
        positions_json: "{}",
        summary_json: "{}",
        params_json: "{}",
        bar_return: -1,
        equity: 0,
        turnover: 0,
        fee: 0,
        spot_value: 0,
        swap_value: 0,
        swap_gross_value: 0,
        holdings: 0,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      },
      {
        bar_end_time: "2026-09-01T03:00:00Z",
        status: "ok",
        targets: [],
        positions_json: "{}",
        summary_json: "{}",
        params_json: "{}",
        bar_return: 0,
        equity: 0,
        turnover: 0,
        fee: 0,
        spot_value: 0,
        swap_value: 0,
        swap_gross_value: 0,
        holdings: 0,
        frozen: 0,
        skip_reason: "",
        unfilled: 0,
        liquidated: 0
      }
    ];
    expect(equityExposureSeries(bankruptBars, true).exposure[2]).toMatchObject({ series: "总敞口率", ratio: 0 });
    expect(parseBarDetail(bankruptBars[0]).maxWeightScale).toBe(2);
    expect(returnDistribution(bankruptBars, { bankruptAt: "2026-09-01T02:00:00Z" })).toMatchObject({
      totalBars: 2,
      usedBars: 2,
      positive: 1,
      negative: 1,
      flat: 0
    });
    // 运行中爆仓或调仓扣费导致 equity <= 0（尚未写入 bankruptAt 或 bankruptAt 晚一期）：首期 equity <= 0 后立即冻结后续零收益样本
    expect(returnDistribution(bankruptBars)).toMatchObject({
      totalBars: 2,
      usedBars: 2,
      positive: 1,
      negative: 1,
      flat: 0
    });
    expect(returnDistribution(bankruptBars, { bankruptAt: "2026-09-01T03:00:00Z" })).toMatchObject({
      totalBars: 2,
      usedBars: 2,
      positive: 1,
      negative: 1,
      flat: 0
    });
    // 非升序输入同样按时间顺序截断，避免较晚的零权益/爆仓期提前冻结较早的有效样本
    const shuffled = [bankruptBars[2], bankruptBars[1], bankruptBars[0]];
    expect(returnDistribution(shuffled)).toMatchObject({
      totalBars: 2,
      usedBars: 2,
      positive: 1,
      negative: 1,
      flat: 0
    });
    expect(returnDistribution(shuffled, { bankruptAt: "2026-09-01T02:00:00Z" })).toMatchObject({
      totalBars: 2,
      usedBars: 2,
      positive: 1,
      negative: 1,
      flat: 0
    });
    expect(returnDistribution(shuffled, { bankruptAt: "2026-09-01T03:00:00Z" })).toMatchObject({
      totalBars: 2,
      usedBars: 2,
      positive: 1,
      negative: 1,
      flat: 0
    });
    // 归零当期 bar_return 非有限数时仍冻结后续空仓零收益期（对齐后端 metrics.go）
    const nanBankruptBars = [bankruptBars[0], { ...bankruptBars[1], bar_return: Number.NaN }, bankruptBars[2]];
    expect(returnDistribution(nanBankruptBars)).toMatchObject({
      totalBars: 1,
      usedBars: 1,
      positive: 1,
      negative: 0,
      flat: 0
    });
  });

  it("extracts replay calendar_version and program_version even on zero-bar failures", () => {
    expect(parseReplayVersions('{"calendar_version":"2026-11-07","program_version":"v0.9.1"}')).toEqual({
      calendarVersion: "2026-11-07",
      programVersion: "v0.9.1"
    });
    expect(parseReplayVersions("{}")).toEqual({ calendarVersion: "", programVersion: "" });
    expect(parseMetrics('{"bars":5,"calendar_version":"2026-11-07","program_version":"v0.9.1"}')).toMatchObject({
      calendar_version: "2026-11-07",
      program_version: "v0.9.1"
    });
    expect(replayCalendarLabel("cn_stock", "2026-11-07")).toBe("A 股（cn_stock） · 数据版本 2026-11-07");
    expect(replayCalendarLabel("crypto_24x7", "")).toBe("加密货币 7×24（crypto_24x7）");
  });

  it("formats fill_mode, limit_up/limit_down unfilled reasons, and preserves compact_bars in replayFormFromReplay", () => {
    expect(replayFillModeLabel("close")).toBe("当期收盘价");
    expect(replayFillModeLabel("next_open")).toBe("次根开盘价（Delay 1）");
    expect(replayFillModeLabel("")).toBe("当期收盘价");

    const detail = parseBarDetail({
      bar_end_time: "1788224400000",
      status: "ok",
      targets: [],
      positions_json: "{}",
      summary_json: JSON.stringify({
        ledger: {
          traded: 0,
          fee: 0,
          unfilled: ["600001.SH|equity", "600002.SH|equity", "600003.SH|equity"],
          unfilled_reasons: { "600001.SH|equity": "limit_up", "600002.SH|equity": "limit_down" }
        }
      }),
      params_json: "{}",
      bar_return: 0,
      equity: 1,
      turnover: 0,
      fee: 0,
      spot_value: 0,
      swap_value: 0,
      swap_gross_value: 0,
      holdings: 0,
      frozen: 0,
      skip_reason: "",
      unfilled: 3,
      liquidated: 0
    });
    expect(detail.unfilled).toEqual(["600001.SH（股票）（涨停不可买）", "600002.SH（股票）（跌停不可卖）", "600003.SH（股票）"]);

    const form = replayFormFromReplay({
      replay_id: "r1",
      strategy_id: "s1",
      dsl_yaml: "name: demo",
      space_id: "cn",
      tasks: { equity: { factor_task_id: "ft_cn", dataset_id: "ds_cn" } },
      start_time: "1788220800000",
      end_time: "1788307200000",
      spot_fee_bps: 5,
      swap_fee_bps: 0,
      slippage_bps: 2,
      rebalance_threshold: 0.05,
      funding_column: "",
      status: "succeeded",
      progress_time: "0",
      metrics_json: "{}",
      error: "",
      created_at: "0",
      updated_at: "0",
      dsl_hash: "h",
      instance_id: "",
      session_id: "",
      calendar: "cn_stock",
      input: "view",
      fill_mode: "next_open",
      compact_bars: true,
      pinned: true
    });
    expect(form.fill_mode).toBe("next_open");
    expect(form.compact_bars).toBe(true);
  });

  it("parses PR 1a stability breakdowns, leg attribution, ex-post beta, capacity and default split", () => {
    const parsed = parseMetrics(
      JSON.stringify({
        bars: 750,
        ok_bars: 748,
        initial_equity: 100,
        final_equity: 135,
        total_return: 0.35,
        total_traded: 500,
        yearly: [
          {
            period: "2024",
            bars: 365,
            ok_bars: 365,
            total_return: -0.04,
            max_drawdown: 0.12,
            daily_sharpe_ratio: -0.3,
            average_turnover: 0.1,
            total_traded: 250,
            gross_margin_bps: 12.5,
            net_margin_bps: 5.5
          },
          {
            period: "2025",
            bars: 385,
            ok_bars: 383,
            total_return: 0.40625,
            max_drawdown: 0.06,
            daily_sharpe_ratio: 1.9,
            average_turnover: 0.11,
            total_traded: 250
          }
        ],
        quarterly: [{ period: "2024-Q1", bars: 90, ok_bars: 90, total_return: 0.02, max_drawdown: 0.03 }],
        worst_year: { period: "2024", bars: 365, ok_bars: 365, total_return: -0.04, max_drawdown: 0.12 },
        recent_two_years: { period: "2024-06-30~2026-06-30", bars: 730, ok_bars: 728, total_return: 0.31, max_drawdown: 0.08 },
        leg_attribution: {
          long: { price_pnl: 25, fee: 1, slippage: 0.5, funding: -0.5, net_pnl: 23, average_exposure: 0.6 },
          short: { price_pnl: 12, fee: 0.8, slippage: 0.2, funding: 1, net_pnl: 12, average_exposure: 0.4 }
        },
        ex_post_beta: 0.1234,
        ex_post_beta_benchmark: "BTC-USDT",
        ex_post_beta_samples: 180,
        capacity_p10: 250000,
        capacity_samples: 120
      })
    )!;
    expect(parsed.yearly).toHaveLength(2);
    expect(parsed.worst_year?.period).toBe("2024");
    expect(parsed.recent_two_years?.period).toBe("2024-06-30~2026-06-30");
    expect(parsed.leg_attribution?.long.net_pnl).toBe(23);
    expect(parsed.leg_attribution?.short.funding).toBe(1);
    expect(parsed.ex_post_beta).toBe(0.1234);
    expect(parsed.ex_post_beta_benchmark).toBe("BTC-USDT");
    expect(parsed.ex_post_beta_samples).toBe(180);
    expect(parsed.capacity_p10).toBe(250000);
    expect(parsed.capacity_samples).toBe(120);

    // 旧版无 PR 1a 字段时安全回退为空数组/null。
    const legacy = parseMetrics(JSON.stringify({ bars: 10, ok_bars: 10 }))!;
    expect(legacy.yearly).toEqual([]);
    expect(legacy.quarterly).toEqual([]);
    expect(legacy.worst_year).toBeNull();
    expect(legacy.recent_two_years).toBeNull();
    expect(legacy.leg_attribution).toBeNull();
    expect(legacy.ex_post_beta).toBeNull();
    expect(legacy.capacity_p10).toBeNull();

    expect(capacityUnitLabel("cn_stock")).toBe("元");
    expect(capacityUnitLabel("hk_stock")).toBe("港元");
    expect(capacityUnitLabel("us_stock")).toBe("美元");
    expect(capacityUnitLabel("crypto_24x7")).toBe("USDT");
    expect(formatCapacity(250000, "cn_stock")).toBe("25.00 万元");
    expect(formatCapacity(150_000_000, "crypto_24x7")).toBe("1.50 亿 USDT");
    expect(formatCapacity(500, "crypto_24x7")).toBe("500.00 USDT");
    expect(formatCapacity(0, "crypto_24x7")).toBe("0.00 USDT");
    expect(formatCapacity(null, "cn_stock")).toBe("-");

    const bars = Array.from({ length: 10 }, (_, idx) => ({
      bar_end_time: String(Date.UTC(2026, 0, idx + 2)),
      status: "ok"
    })) as any[];
    expect(defaultSplitTimeMs([], 0.7)).toBeNull();
    expect(defaultSplitTimeMs(bars.slice(0, 1), 0.7)).toBeNull();
    expect(defaultSplitTimeMs(bars, 0.7)).toBe(Date.UTC(2026, 0, 8));
  });
});
