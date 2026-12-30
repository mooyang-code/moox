import { describe, expect, it } from "vitest";
import type { Replay, ReplayBar, StrategyInstance } from "@/api/strategy/types";
import type { Fill, GetPortfolioPerformanceRsp, LogicalAccount, OperatorAction } from "@/api/trade/types";
import {
  DEFAULT_REPLAY_MAX_BARS,
  REVIEW_KNOWN_DIFFERENCES,
  buildReviewComparison,
  calendarTimezone,
  comparisonBarWindow,
  comparisonQueryStartMs,
  computeReviewWindow,
  defaultRebalanceThresholdPct,
  defaultReviewParams,
  filterSessionReplays,
  instanceReviewEligibility,
  parseSessionResolved,
  pickDefaultSessionReplay
} from "./instance-review-model";

const HOUR = 3_600_000;
const DAY = 86_400_000;

function makeInstance(overrides: Partial<StrategyInstance> = {}): StrategyInstance {
  return {
    instance_id: "inst-1",
    strategy_id: "strat-1",
    strategy_name: "动量策略",
    space_id: "crypto",
    factor_tasks: { spot: "task-1" },
    logical_account_id: "la-1",
    enabled: true,
    session_id: "sess-1",
    resolved_json: JSON.stringify({ calendar: "crypto_24x7", bar: "1h", tasks: { spot: { factor_task_id: "task-1" } } }),
    health: "ok",
    created_at: "1760000000000",
    updated_at: "1760000000000",
    missing_factor_tasks: [],
    confirmed_at: "1760000000000",
    pending_reason: "",
    bar: "1h",
    last_bar_end_time: "0",
    last_status: "",
    last_skip_reason: "",
    target_bar_end_time: "0",
    target_valid_until: "0",
    target_count: 0,
    ...overrides
  };
}

function makeReplay(overrides: Partial<Replay> = {}): Replay {
  return {
    replay_id: "rep-1",
    strategy_id: "strat-1",
    dsl_yaml: "name: demo\n",
    space_id: "crypto",
    tasks: { spot: { factor_task_id: "task-1", dataset_id: "ds-1" } },
    start_time: String(Date.parse("2026-06-01T00:00:00Z")),
    end_time: String(Date.parse("2026-06-05T00:00:00Z")),
    spot_fee_bps: 10,
    swap_fee_bps: 0,
    slippage_bps: 0,
    rebalance_threshold: 0.05,
    funding_column: "",
    status: "succeeded",
    progress_time: "0",
    metrics_json: JSON.stringify({
      bars: 4,
      ok_bars: 4,
      skipped_bars: 0,
      initial_equity: 1000,
      final_equity: 1150,
      total_return: 0.15,
      max_drawdown: 0.1,
      calendar_version: "2026.1",
      program_version: "v0.9.0",
      limitations: []
    }),
    error: "",
    created_at: String(Date.parse("2026-06-05T01:00:00Z")),
    updated_at: String(Date.parse("2026-06-05T01:05:00Z")),
    dsl_hash: "sha256:oldhash",
    instance_id: "inst-1",
    session_id: "sess-1",
    calendar: "crypto_24x7",
    input: "view",
    ...overrides
  };
}

function makeBar(timeMs: number, equity: number, turnover = 0): ReplayBar {
  return {
    bar_end_time: String(timeMs),
    status: "ok",
    targets: [],
    positions_json: "{}",
    summary_json: "{}",
    params_json: "{}",
    bar_return: 0,
    equity,
    turnover,
    fee: 0,
    spot_value: equity,
    swap_value: 0,
    swap_gross_value: 0,
    holdings: 1,
    frozen: 0,
    skip_reason: "",
    unfilled: 0,
    liquidated: 0
  };
}

describe("instanceReviewEligibility", () => {
  it("允许已绑定组合、有会话且已确认下单的交易实例", () => {
    expect(instanceReviewEligibility(makeInstance())).toEqual({ eligible: true, reason: "" });
  });

  it("逐项拒绝未加载、仅计算、缺任务、无会话与试运行未确认实例", () => {
    expect(instanceReviewEligibility(null).eligible).toBe(false);
    expect(instanceReviewEligibility(makeInstance({ logical_account_id: "" })).reason).toContain("组合账户");
    expect(instanceReviewEligibility(makeInstance({ missing_factor_tasks: ["t1"] })).reason).toContain("缺失");
    expect(instanceReviewEligibility(makeInstance({ session_id: "" })).reason).toContain("运行会话");
    expect(instanceReviewEligibility(makeInstance({ confirmed_at: "0" })).reason).toContain("尚未确认下单");
  });
});

describe("parseSessionResolved & calendarTimezone", () => {
  it("从会话固化的 resolved_json 提取日历、周期、策略池、动态调参与永续标记", () => {
    const meta = parseSessionResolved(
      JSON.stringify({
        calendar: "cn_stock",
        bar: "1d",
        pool: true,
        factor_params: { ma__var: [{ name: "window" }] },
        tasks: { spot: {}, swap: {} }
      })
    );
    expect(meta).toEqual({ calendar: "cn_stock", bar: "1d", pool: true, tuned: true, usesSwap: true });
    expect(parseSessionResolved("{bad")).toEqual({ calendar: "", bar: "", pool: false, tuned: false, usesSwap: false });
  });

  it("按交易日历返回市场时区，未知日历退回显示时区", () => {
    expect(calendarTimezone("cn_stock", "UTC")).toBe("Asia/Shanghai");
    expect(calendarTimezone("hk_stock", "UTC")).toBe("Asia/Shanghai");
    expect(calendarTimezone("us_stock", "UTC")).toBe("America/New_York");
    expect(calendarTimezone("crypto_24x7", "Asia/Tokyo")).toBe("Asia/Tokyo");
  });
});

describe("computeReviewWindow", () => {
  it("非股票日线的确认起点回退 stepMs - 1ms，覆盖确认时正在走的首根 K 线且不漏入已收盘的上一根", () => {
    // 加密日线在 6 月 1 日 10:00 确认：6 月 1 日 00:00~次日 00:00 是正在走的首根
    const confirmedMid = Date.parse("2026-06-01T10:00:00Z");
    const now = confirmedMid + 10 * DAY;
    const winMid = computeReviewWindow(confirmedMid, now, "1d", "UTC", "crypto_24x7");
    expect(winMid.startMs).toBe(confirmedMid - DAY + 1);
    expect(winMid.startMs).toBeLessThanOrEqual(Date.parse("2026-06-01T00:00:00Z"));
    expect(winMid.startMs).toBeGreaterThan(Date.parse("2026-05-31T00:00:00Z"));
    expect(winMid.truncatedByBarCap).toBe(false);

    // 恰好在整点边界确认时，回退 stepMs - 1ms 仍大于前一根的 bar_start，不会多纳入前一根
    const confirmedExact = Date.parse("2026-06-01T08:00:00Z");
    const winExact = computeReviewWindow(confirmedExact, confirmedExact + 2 * DAY, "4h", "UTC", "crypto_24x7");
    expect(winExact.startMs).toBe(confirmedExact - 4 * HOUR + 1);
    expect(winExact.startMs).toBeGreaterThan(Date.parse("2026-06-01T04:00:00Z"));
    expect(winExact.startMs).toBeLessThanOrEqual(Date.parse("2026-06-01T08:00:00Z"));
  });

  it("加密货币超过 20,000 根时截断为最近 20,000 根并给出说明", () => {
    const confirmed = Date.parse("2025-01-01T00:00:00Z");
    const now = confirmed + 25_000 * HOUR;
    const win = computeReviewWindow(confirmed, now, "1h", "UTC", "crypto_24x7");
    expect(win.truncatedByBarCap).toBe(true);
    expect(win.endMs - win.startMs).toBe(DEFAULT_REPLAY_MAX_BARS * HOUR);
    expect(win.truncationNote).toContain("20000");
  });

  it("支持近 N 天预设且不早于确认起点", () => {
    const confirmed = Date.parse("2026-01-01T00:00:00Z");
    const now = confirmed + 100 * DAY;
    const win30 = computeReviewWindow(confirmed, now, "1h", "UTC", "crypto_24x7", 30);
    expect(win30.startMs).toBe(now - 30 * DAY);

    const recentConfirmed = now - 5 * DAY;
    const winClamp = computeReviewWindow(recentConfirmed, now, "1h", "UTC", "crypto_24x7", 30);
    expect(winClamp.startMs).toBe(recentConfirmed - HOUR + 1);
  });

  it("A 股日线按上海时区对齐整天（即使界面显示时区是 UTC）", () => {
    const confirmed = Date.parse("2026-06-01T02:00:00Z"); // 上海 2026-06-01 10:00
    const now = Date.parse("2026-06-03T10:00:00Z"); // 上海 2026-06-03 18:00
    const win = computeReviewWindow(confirmed, now, "1d", "UTC", "cn_stock");
    expect(win.startMs).toBe(Date.parse("2026-05-31T16:00:00Z")); // 上海 2026-06-01 00:00
    expect(win.endMs).toBe(Date.parse("2026-06-03T16:00:00Z")); // 上海 2026-06-04 00:00
    expect(win.truncatedByBarCap).toBe(false);
  });

  it("美股 1m 的 71 天无节假日窗口按交易日上界保守截断，避免超出 20,000 根", () => {
    // 71 自然日最多含 52 个交易日 × 390 根/日 = 20,280 > 20,000
    const confirmed = Date.parse("2026-09-08T13:30:00Z");
    const now = Date.parse("2026-11-17T21:00:00Z");
    const win = computeReviewWindow(confirmed, now, "1m", "America/New_York", "us_stock");
    expect(win.truncatedByBarCap).toBe(true);
    expect(win.startMs).toBeGreaterThan(confirmed);
    expect(win.truncationNote).toContain("View 保留期");
  });
});

describe("defaultReviewParams & session replay helpers", () => {
  it("从组合下单设置带出 TARGET_RATIO 与 ALWAYS 调仓阈值", () => {
    const ratioAccount = {
      order_settings: { rebalance_threshold_mode: "TARGET_RATIO", rebalance_threshold_ratio: "0.025" }
    } as unknown as LogicalAccount;
    const alwaysAccount = {
      order_settings: { rebalance_threshold_mode: "ALWAYS" }
    } as unknown as LogicalAccount;

    expect(defaultRebalanceThresholdPct(ratioAccount)).toBe(2.5);
    expect(defaultRebalanceThresholdPct(alwaysAccount)).toBe(0);
    expect(defaultRebalanceThresholdPct(null)).toBe(5);
    expect(defaultReviewParams(ratioAccount, true)).toEqual({
      spot_fee_bps: 10,
      swap_fee_bps: 5,
      slippage_bps: 0,
      rebalance_threshold_pct: 2.5,
      funding_column: ""
    });
  });

  it("按实例与会话筛选回放，并优先选择与确认下单有重叠的最新一条", () => {
    const confirmed = Date.parse("2026-06-01T00:00:00Z");
    const olderPreConfirm = makeReplay({
      replay_id: "rep-pre",
      end_time: String(confirmed - DAY),
      created_at: String(confirmed + 3 * DAY)
    });
    const matchedOverlap = makeReplay({
      replay_id: "rep-ok",
      end_time: String(confirmed + 2 * DAY),
      created_at: String(confirmed + 2 * DAY)
    });
    const otherSession = makeReplay({ replay_id: "rep-other", session_id: "sess-2" });

    const filtered = filterSessionReplays([otherSession, matchedOverlap, olderPreConfirm], "inst-1", "sess-1");
    expect(filtered.map(r => r.replay_id)).toEqual(["rep-pre", "rep-ok"]);
    expect(pickDefaultSessionReplay(filtered, confirmed)?.replay_id).toBe("rep-ok");
    expect(pickDefaultSessionReplay([olderPreConfirm], confirmed)).toBeNull();
  });

  it("实盘数据查询起点不早于确认下单时刻，且按 bars 真实收线时刻计算确认后窗口", () => {
    const t0 = Date.parse("2026-05-01T00:00:00Z");
    const confirmed = Date.parse("2026-06-01T00:00:00Z");
    const tEnd = Date.parse("2026-06-10T00:00:00Z");
    expect(comparisonQueryStartMs(t0, tEnd, confirmed)).toBe(confirmed);
    expect(comparisonQueryStartMs(t0, confirmed, confirmed)).toBe(confirmed);
    expect(comparisonQueryStartMs(confirmed + DAY, tEnd, confirmed)).toBe(confirmed + DAY);

    const barWin = comparisonBarWindow([makeBar(confirmed - DAY, 950), makeBar(confirmed, 1000), makeBar(tEnd, 1100)], confirmed);
    expect(barWin).toEqual({ hasConfirmedBars: true, firstConfirmedEndMs: confirmed, lastConfirmedEndMs: tEnd });
    expect(comparisonBarWindow([makeBar(confirmed - DAY, 950)], confirmed)).toEqual({
      hasConfirmedBars: false,
      firstConfirmedEndMs: null,
      lastConfirmedEndMs: null
    });
    expect(REVIEW_KNOWN_DIFFERENCES.some(d => d.includes("美股日线"))).toBe(true);
  });
});

describe("buildReviewComparison", () => {
  const t0 = Date.parse("2026-06-01T00:00:00Z");

  it("从回放首期开始时以 initial_equity 对齐开仓手续费，同频采样消除盘中回撤假差异", () => {
    const replay = makeReplay({ start_time: String(t0), end_time: String(t0 + 4 * DAY) });
    // 两边均在首期扣 0.3% 开仓费（1000 -> 997），随后次日涨 10%，第三日不变；实盘盘中曾短暂跌 10% 但收线持平
    const replayBars: ReplayBar[] = [
      makeBar(t0 + DAY, 997, 1.0),
      makeBar(t0 + 2 * DAY, 1096.7, 0),
      makeBar(t0 + 3 * DAY, 1096.7, 0)
    ];
    const performance = {
      curve: [
        { bucket_time: String(t0 + DAY), equity: "1000", nav: "1.0" }, // 收线当下尚未开仓
        { bucket_time: String(t0 + DAY + 5 * 60_000), equity: "997", nav: "0.997" }, // 开仓扣费
        { bucket_time: String(t0 + DAY + 12 * HOUR), equity: "900", nav: "0.90" }, // 盘中深跌 10% 后修复
        { bucket_time: String(t0 + 2 * DAY), equity: "1096.7", nav: "1.0967" },
        { bucket_time: String(t0 + 3 * DAY), equity: "1096.7", nav: "1.0967" }
      ],
      cashflows: [{ cashflow_source: "MEMBER_JOIN", occurred_at: String(t0 - HOUR) }],
      pending_cashflow_count: 0
    } as unknown as GetPortfolioPerformanceRsp;

    const res = buildReviewComparison({
      replay,
      replayBars,
      performance,
      fills: [{ traded_at: String(t0 + DAY + 60_000) } as Fill],
      fillsTruncated: false,
      operatorActions: [],
      confirmedAtMs: t0,
      currentStrategyDslHash: "sha256:oldhash",
      zone: "UTC"
    });

    expect(res.overlapStart).toBe(t0 + DAY);
    expect(res.overlapEnd).toBe(t0 + 3 * DAY);
    expect(res.replayReturn).toBeCloseTo(0.0967, 6);
    expect(res.actualReturn).toBeCloseTo(0.0967, 6);
    expect(res.rows[0].diffText).toBe("0.00 个百分点");
    // 同频收线点上盘中深跌不制造 10% 假差异；开仓费 0.3% 计入回放期初最大回撤
    expect(res.replayMaxDrawdown).toBeCloseTo(0.003, 6);
    expect(res.actualMaxDrawdown).toBeCloseTo(0, 6);
    expect(res.confounders).toEqual([]);
    expect(REVIEW_KNOWN_DIFFERENCES.some(d => d.includes("空仓与空规则状态"))).toBe(true);
  });

  it("实际净值首点晚于回放首根时按同一收线时刻对齐，不产生 1 根 bar 偏移", () => {
    // 回放首根在 Day1 15:00，实际净值从 Day1 15:05 才有记录：对齐窗口应为 Day2 15:00 -> Day3 15:00
    const d1 = Date.parse("2026-06-01T07:00:00Z"); // 上海 15:00
    const d2 = d1 + DAY;
    const d3 = d1 + 2 * DAY;
    const replay = makeReplay({ start_time: String(d1 - DAY), end_time: String(d3 + DAY) });
    const replayBars = [makeBar(d1, 1000, 0.5), makeBar(d2, 1100, 0), makeBar(d3, 1210, 0)];
    const performance = {
      curve: [
        { bucket_time: String(d1 + 5 * 60_000), equity: "1000", nav: "1.0" },
        { bucket_time: String(d2), equity: "1100", nav: "1.1" },
        { bucket_time: String(d3), equity: "1210", nav: "1.21" }
      ],
      cashflows: [],
      pending_cashflow_count: 0
    } as unknown as GetPortfolioPerformanceRsp;

    const res = buildReviewComparison({
      replay,
      replayBars,
      performance,
      fills: [],
      fillsTruncated: false,
      operatorActions: [],
      confirmedAtMs: d1 - HOUR,
      zone: "Asia/Shanghai"
    });

    expect(res.overlapStart).toBe(d2);
    expect(res.overlapEnd).toBe(d3);
    expect(res.replayReturn).toBeCloseTo(0.1, 6);
    expect(res.actualReturn).toBeCloseTo(0.1, 6);
    expect(res.rows[0].diffText).toBe("0.00 个百分点");
  });

  it("保留模拟爆仓（equity <= 0）周期，计算真实亏损与 >100% 回撤并展示爆仓提示", () => {
    const bankruptAt = t0 + 3 * DAY;
    const replay = makeReplay({
      start_time: String(t0),
      end_time: String(t0 + 4 * DAY),
      metrics_json: JSON.stringify({
        bars: 3,
        ok_bars: 3,
        skipped_bars: 0,
        initial_equity: 1000,
        final_equity: -50,
        bankrupt_at: String(bankruptAt),
        limitations: []
      })
    });
    const replayBars = [makeBar(t0 + DAY, 1000), makeBar(t0 + 2 * DAY, 900), makeBar(bankruptAt, -50)];
    const performance = {
      curve: [
        { bucket_time: String(t0 + DAY), equity: "1000", nav: "1.0" },
        { bucket_time: String(t0 + 2 * DAY), equity: "950", nav: "0.95" },
        { bucket_time: String(bankruptAt), equity: "900", nav: "0.9" }
      ],
      cashflows: [],
      pending_cashflow_count: 0
    } as unknown as GetPortfolioPerformanceRsp;

    const res = buildReviewComparison({
      replay,
      replayBars,
      performance,
      fills: [],
      fillsTruncated: false,
      operatorActions: [],
      confirmedAtMs: t0,
      zone: "UTC"
    });

    expect(res.replayReturn).toBeCloseTo(-1.05, 6);
    expect(res.replayMaxDrawdown).toBeCloseTo(1.05, 6);
    expect(res.rows[0].replayText).toBe("-105.00%");
    expect(res.rows[1].replayText).toBe("105.00%");
    expect(res.coverageNotes.some(n => n.includes("模拟爆仓"))).toBe(true);
  });

  it("仅 1 个对齐周期时不输出虚假 0.00% 收益差，且不给 VChart 喂入不可见的单点折线", () => {
    const replay = makeReplay({ start_time: String(t0), end_time: String(t0 + 2 * DAY) });
    const res = buildReviewComparison({
      replay,
      replayBars: [makeBar(t0 + DAY, 1000)],
      performance: {
        curve: [
          { bucket_time: String(t0 + DAY), equity: "1000", nav: "1.0" },
          { bucket_time: String(t0 + 2 * DAY), equity: "1100", nav: "1.1" }
        ],
        cashflows: [],
        pending_cashflow_count: 0
      } as unknown as GetPortfolioPerformanceRsp,
      fills: [],
      fillsTruncated: false,
      operatorActions: [],
      confirmedAtMs: t0,
      zone: "UTC"
    });

    expect(res.replayReturn).toBeNull();
    expect(res.actualReturn).toBeNull();
    expect(res.points).toEqual([]);
    expect(res.rows[0].replayText).toBe("—");
    expect(res.rows[0].diffText).toBe("—");
    expect(res.coverageNotes.some(n => n.includes("不足 2 个"))).toBe(true);
  });

  it("识别人工处置、口径重置、成员/资金设置变更与待核对出入金为混杂因素，DSL 修改归入中性提示", () => {
    const replay = makeReplay({ start_time: String(t0 + 2 * DAY), end_time: String(t0 + 5 * DAY) });
    const replayBars = [makeBar(t0 + 2 * DAY, 1000, 0.3), makeBar(t0 + 3 * DAY, 1050, 0)];
    const performance = {
      curve: [
        { bucket_time: String(t0 + 2 * DAY), equity: "1000", nav: "1.0", basis_reset: false },
        { bucket_time: String(t0 + 2 * DAY + HOUR), equity: "1010", nav: "1.01", basis_reset: true },
        { bucket_time: String(t0 + 3 * DAY), equity: "1020", nav: "1.02", basis_reset: false }
      ],
      cashflows: [
        { cashflow_source: "MEMBER_DISABLE", occurred_at: String(t0 + 2 * DAY + HOUR) },
        { cashflow_source: "SETTINGS_ADJUST", occurred_at: String(t0 + 2 * DAY + 2 * HOUR) }
      ],
      pending_cashflow_count: 2
    } as unknown as GetPortfolioPerformanceRsp;

    const res = buildReviewComparison({
      replay,
      replayBars,
      performance,
      fills: [{ traded_at: String(t0 + 2 * DAY + HOUR) } as Fill],
      fillsTruncated: true,
      operatorActions: [{ action_id: "a1" } as OperatorAction],
      operatorActionTotal: 120,
      confirmedAtMs: t0,
      currentStrategyDslHash: "sha256:newhash",
      zone: "UTC"
    });

    // DSL 修改属于中性版本提示，不在混杂因素中
    expect(res.confounders).toHaveLength(4);
    expect(res.confounders.some(c => c.includes("120 条"))).toBe(true);
    expect(res.confounders.some(c => c.includes("风控/下架处置"))).toBe(true);
    expect(res.confounders.some(c => c.includes("口径重置"))).toBe(true);
    expect(res.confounders.some(c => c.includes("2 次执行账户成员变动、启停切换或资金设置变更"))).toBe(true);
    expect(res.confounders.some(c => c.includes("待核对出入金"))).toBe(true);
    expect(res.coverageNotes.some(n => n.includes("不影响本次对比可比性"))).toBe(true);
    expect(res.coverageNotes.some(n => n.includes("晚于确认下单时刻"))).toBe(true);
    expect(res.coverageNotes.some(n => n.includes("超出单次拉取上限"))).toBe(true);
    expect(res.rows[2].actualText).toBe("1+ 天");
    expect(res.rows[2].diffText).toContain("已截断");
  });

  it("处理组合无净值与确认前旧回放（不误报人工操作混杂因素）两种退化场景", () => {
    const replay = makeReplay({ start_time: String(t0), end_time: String(t0 + 2 * DAY) });
    const noActual = buildReviewComparison({
      replay,
      replayBars: [makeBar(t0, 1000, 0.2), makeBar(t0 + DAY, 1050, 0)],
      performance: { curve: [], cashflows: [], pending_cashflow_count: 0 } as unknown as GetPortfolioPerformanceRsp,
      fills: [],
      fillsTruncated: false,
      operatorActions: [],
      confirmedAtMs: t0,
      zone: "UTC"
    });
    expect(noActual.actualReturn).toBeNull();
    expect(noActual.replayReturn).toBeCloseTo(0.05, 6);
    expect(noActual.points).toHaveLength(2);
    expect(noActual.coverageNotes.some(n => n.includes("暂无实际净值"))).toBe(true);

    const preConfirmOnly = buildReviewComparison({
      replay,
      replayBars: [makeBar(t0 - 2 * DAY, 1000, 0.2), makeBar(t0 - DAY, 1050, 0)],
      performance: {
        curve: [{ bucket_time: String(t0), equity: "1000", nav: "1.0" }],
        cashflows: [],
        pending_cashflow_count: 1
      } as unknown as GetPortfolioPerformanceRsp,
      fills: [],
      fillsTruncated: false,
      operatorActions: [{ action_id: "pre-1" } as OperatorAction],
      operatorActionTotal: 3,
      confirmedAtMs: t0,
      zone: "UTC"
    });
    expect(preConfirmOnly.overlapStart).toBeNull();
    expect(preConfirmOnly.points).toEqual([]);
    expect(preConfirmOnly.confounders).toEqual([]);
    expect(preConfirmOnly.coverageNotes.some(n => n.includes("早于确认下单时刻"))).toBe(true);
  });
});
