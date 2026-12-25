import { describe, expect, it } from "vitest";
import type { FactorTaskInfo } from "@/api/factor/types";
import type { HealthOverview } from "@/api/monitor";
import type { StrategyInstance, StrategyTargetSnapshot } from "@/api/strategy/types";
import {
  TILE_LIMITS,
  activityRows,
  attentionItems,
  factorRows,
  fold,
  freshnessRows,
  hostRows,
  kpiCards,
  type KpiCard,
  scopeOverviewToSpace,
  strategyRows,
  systemStage
} from "./home-model";
import { classify, toneIcon } from "@/views/ops/monitor/health-display";
import { freqSeconds } from "@/views/factor/shared/health";

// 引擎在心跳里报的 lag_seconds：落后的已收盘根数 × 周期（crypto 按 7×24 小时数，收盘后留不超过半个周期、最多 30 秒的计算宽限）。
// 测试按“上一期开盘后过了多久”模拟引擎的算法。
const engineLag = (freq: string, openedSecondsAgo: number) => {
  const period = freqSeconds(freq);
  const grace = Math.min(30, period / 2);
  return Math.max(0, Math.floor((openedSecondsAgo - grace) / period) - 1) * period;
};

// 夹具按 UTC 写，首页的空间磁贴在测试里也按 UTC 显示
const NOW = Date.parse("2026-10-13T10:00:00Z");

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
    updated_at: "1791849600000",
    confirmed_at: "0",
    ...overrides
  };
}
/** 带当前目标的实例：一分钟后过期，count 个标的，两分钟前处理完最近一期。 */
function targeted(id: string, count: number): StrategyInstance {
  return instance(id, {
    target_valid_until: String(NOW + 60_000),
    target_count: count,
    last_bar_end_time: String(NOW - 120_000)
  });
}
const equity: KpiCard = { key: "equity", label: "组合权益", icon: "", tone: "idle", value: "—", unit: "", note: "", target: "" };
function snapshot(validUntil: string, weights: Record<string, string>): StrategyTargetSnapshot {
  return {
    targets: Object.entries(weights).map(([instrument_id, target_weight]) => ({ instrument_id, target_weight, market: "" })),
    session_id: "sess",
    bar_end_time: String(NOW - 120_000),
    valid_until: validUntil,
    result_id: "r"
  };
}

describe("home formatting", () => {
  it("maps monitor statuses to tones", () => {
    expect(["healthy", "degraded", "down", "unknown"].map(status => classify(status).tone)).toEqual([
      "ok",
      "warn",
      "bad",
      "idle"
    ]);
  });
});

describe("home data rows", () => {
  it("lists freshness worst first with named datasets and readable lag", () => {
    const overview: HealthOverview = {
      pipeline: [
        {
          name: "存储",
          datasets: [
            { producer: "storage", dataset_id: "dataset_abc", display_name: "现货K线", frequency: "1h", status: "healthy" },
            {
              producer: "storage",
              dataset_id: "dataset_abc",
              display_name: "现货K线",
              frequency: "1m",
              status: "degraded",
              waiting_bars: 850,
              overdue_seconds: "51035",
              reason: "落后"
            }
          ]
        },
        {
          name: "视图",
          datasets: [
            { producer: "storage_view", dataset_id: "dataset_xyz", display_name: "因子宽表", frequency: "1m", status: "healthy" }
          ]
        }
      ]
    };
    const rows = freshnessRows(overview);
    // 应收的最新一根已到写“已追平”；还没到的写从它收线起已等待多久（这里没有收线时刻，用服务端给的等待时长）。
    expect(rows.map(row => [row.stage, row.name, row.freq, row.lag, row.status])).toEqual([
      ["入库", "现货K线", "1m", "等待 14 小时 10 分", "需关注"],
      ["入库", "现货K线", "1h", "已追平", "正常"],
      ["视图", "因子宽表", "1m", "已追平", "正常"]
    ]);
  });

  it("summarizes factor tasks of the current space with health and lag", () => {
    const sets = [
      {
        factor_task: {
          task_id: "a",
          space_id: "crypto",
          name: "现货K线",
          source_dataset_id: "dataset_abc",
          frequency: "1m",
          status: "enabled"
        },
        members: [{ status: "enabled" }, { status: "enabled" }, { status: "disabled" }],
        last_run: {
          task_id: "a",
          last_period_time: String(Math.floor((NOW - 60_000) / 1000)),
          last_status: "ok",
          lag_seconds: "8"
        }
      },
      {
        factor_task: {
          task_id: "b",
          space_id: "crypto",
          name: "现货K线",
          source_dataset_id: "dataset_abc",
          frequency: "1m",
          status: "enabled"
        },
        members: [],
        last_run: {
          task_id: "b",
          last_period_time: "1791900000",
          last_status: "failed",
          lag_seconds: String(engineLag("1m", 600))
        }
      },
      {
        factor_task: { task_id: "c", space_id: "other", source_dataset_id: "x", frequency: "1h", status: "enabled" },
        members: []
      }
    ] as unknown as FactorTaskInfo[];
    const rows = factorRows(sets, "crypto", NOW, "UTC");
    expect(rows.map(row => [row.taskId, row.label, row.factors, row.health.label, row.tone])).toEqual([
      ["b", "现货K线 · 1m", 0, "失败", "bad"],
      ["a", "现货K线 · 1m", 2, "正常", "ok"]
    ]);
    expect(rows[1].lastPeriod).toBe("09:59 UTC");
    expect(rows[1].lag).toBe("已追平");
    expect(rows[1].behindSeconds).toBe(0);
    expect(rows[0].behindSeconds).toBeGreaterThan(0);
  });

  it("shows what each strategy wants to hold, largest weights first", () => {
    const later = String(NOW + 60_000);
    const rows = strategyRows(
      [targeted("a", 3), instance("off", { enabled: false, session_id: "" })],
      { a: snapshot(later, { "ETH-USDT": "0.1", "BTC-USDT": "0.2", "SOL-USDT": "-0.15" }) },
      NOW
    );
    expect(rows[0]).toMatchObject({
      name: "动量",
      tone: "ok",
      lastBar: "2 分钟前",
      more: 0,
      link: { name: "strategy-detail", params: { instanceId: "a" } }
    });
    expect(rows[0].state.label).toBe("目标有效");
    expect(rows[0].holdings.map(item => `${item.id} ${item.weight}${item.short ? " 空" : ""}`)).toEqual([
      "BTC-USDT 20.0%",
      "SOL-USDT -15.0% 空",
      "ETH-USDT 10.0%"
    ]);
    expect(rows[1]).toMatchObject({ enabled: false, tone: "idle", lastBar: "—" });
    expect(rows[1].state.label).toBe("已停用");
  });

  it("lists only monitor alerts and strategy items, severe ones first", () => {
    const items = attentionItems({
      alerts: [
        {
          id: "a1",
          severity: "warning",
          title: "现货K线 延迟",
          reason: "超过 2 个周期",
          triggered_at: new Date(NOW - 600_000).toISOString()
        },
        { id: "a2", severity: "critical", title: "存储机失联" }
      ],
      strategy: {
        instances: [instance("deg", { health: "degraded" })]
      },
      nowMs: NOW,
      alertTarget: () => "/ops/monitor"
    });
    expect(items.map(item => [item.source, item.tone, item.title])).toEqual([
      ["监控", "bad", "存储机失联"],
      ["策略", "bad", "动量 · deg"],
      ["监控", "warn", "现货K线 延迟"]
    ]);
    expect(items[2].when).toBe("10 分钟前");
  });

  it("takes the host tone and attention from Monitor; high usage does not change the host state", () => {
    const [host, noRule] = hostRows([
      {
        host_id: "h",
        hostname: "vm-1",
        status: "healthy",
        cpu_available: true,
        cpu_percent: 91.2,
        cpu_threshold: 90,
        memory_available: true,
        memory_percent: 30,
        memory_threshold: 90,
        disk_available: false,
        disk_threshold: 85
      },
      { host_id: "g", status: "degraded", cpu_available: true, cpu_percent: 99 }
    ]);
    // 占用高不改变主机状态：状态只看 Monitor 的 status，资源超限由主机类告警报出、进“待处理”
    expect(noRule).toMatchObject({ tone: "warn", attention: true });
    expect(host).toMatchObject({
      name: "vm-1",
      tone: "ok",
      attention: false,
      cpu: "91%",
      memory: "30%",
      disk: "—"
    });
  });

  it("labels key event names and keeps the message as logged", () => {
    const [row] = activityRows(
      [
        {
          cursor: "c1",
          event: "collector_subject_change",
          level: "info",
          message: "dataset_abc 1h：新增 1 个",
          logged_at: String(NOW - 3600_000)
        }
      ],
      NOW,
      "UTC"
    );
    expect(row).toMatchObject({ when: "09:00 UTC", category: "标的变更", title: "dataset_abc 1h：新增 1 个", tone: "idle" });
  });
});

describe("home tiles", () => {
  const later = String(NOW + 60_000);

  it("draws weight bars relative to the largest bar, cash included", () => {
    const [row] = strategyRows([targeted("a", 2)], { a: snapshot(later, { "BTC-USDT": "0.2", "ETH-USDT": "0.1" }) }, NOW);
    expect(row.gross).toBeCloseTo(0.3);
    expect(row.cash).toEqual({ text: "70.0%", ratio: 1 });
    expect(row.holdings.map(item => item.ratio)).toEqual([0.2 / 0.7, 0.1 / 0.7]);
    expect(row.holdingCount).toBe(2);
  });

  it("还没算出过目标的实例不写成 0% 仓位", () => {
    const [row] = strategyRows([targeted("a", 0)], { a: snapshot("0", {}) }, NOW);
    expect(row.gross).toBeNull();
  });

  it("folds holdings beyond the tile limit into a count", () => {
    const weights = Object.fromEntries(Array.from({ length: 7 }, (_, i) => [`T${i}`, String(0.1 - i * 0.001)]));
    const [row] = strategyRows([targeted("a", 7)], { a: snapshot(later, weights) }, NOW);
    expect(row.holdings).toHaveLength(4);
    expect(row.more).toBe(3);
    expect(row.holdingCount).toBe(7);
  });

  it("folds list tiles to a fixed number of rows", () => {
    expect(fold([1, 2, 3, 4, 5, 6, 7], TILE_LIMITS.attention)).toEqual({ shown: [1, 2, 3, 4, 5], hidden: 2 });
    expect(fold([1, 2], TILE_LIMITS.attention)).toEqual({ shown: [1, 2], hidden: 0 });
  });

  it("builds four stable KPI cards", () => {
    const strategies = strategyRows(
      [targeted("a", 2), instance("off", { enabled: false })],
      { a: snapshot(later, { "BTC-USDT": "0.2", "ETH-USDT": "0.2" }) },
      NOW
    );
    const freshness = freshnessRows(
      {
        pipeline: [
          {
            name: "存储",
            datasets: [
              {
                producer: "storage",
                dataset_id: "d1",
                frequency: "1m",
                status: "degraded",
                latest_bar_close_at: new Date(NOW - 840_000).toISOString(),
                waiting_bars: 14,
                overdue_seconds: "780"
              },
              {
                producer: "storage",
                dataset_id: "d2",
                frequency: "1m",
                status: "healthy",
                latest_bar_close_at: new Date(NOW - 5_000).toISOString()
              }
            ]
          }
        ]
      },
      NOW
    );
    const cards = kpiCards({
      strategies,
      strategyLoaded: true,
      equity,
      factors: [],
      factorLoaded: true,
      freshness,
      alerts: [],
      monitorError: "",
      nowMs: NOW,
      zone: "UTC"
    });
    expect(cards.map(card => [card.key, card.value, card.unit, card.note, card.tone])).toEqual([
      ["strategy", "1", " / 1 有效", "2 个标的 · 40% 仓位", "ok"],
      ["equity", "—", "", "", "idle"],
      ["data", "1", " / 2 正常", "1 条链路需关注 · 收盘 09:46:00 UTC", "warn"],
      ["alerts", "0", "", "组件、数据与主机", "idle"]
    ]);
  });

  it("数据卡写收盘时间，异常的链路和计算任务一起数", () => {
    const set = (id: string, openedSecondsAgo: number, status = "ok") => ({
      factor_task: {
        task_id: id,
        space_id: "crypto",
        name: "现货K线",
        source_dataset_id: "dataset_abc",
        frequency: "1m",
        status: "enabled"
      },
      members: [{ status: "enabled" }, { status: "enabled" }],
      last_run: {
        task_id: id,
        last_period_time: String(Math.floor((NOW - openedSecondsAgo * 1000) / 1000)),
        last_period_close: String(NOW - openedSecondsAgo * 1000 + 60_000),
        last_status: status,
        lag_seconds: String(engineLag("1m", openedSecondsAgo))
      }
    });
    const cardsOf = (sets: unknown[], datasets: unknown[]) =>
      kpiCards({
        strategies: [],
        strategyLoaded: true,
        equity,
        factors: factorRows(sets as FactorTaskInfo[], "crypto", NOW, "UTC"),
        factorLoaded: true,
        freshness: freshnessRows(
          { generated_at: new Date(NOW).toISOString(), pipeline: [{ name: "存储", datasets }] } as never,
          NOW
        ),
        alerts: [],
        monitorError: "",
        nowMs: NOW,
        zone: "UTC"
      });
    const at = (secondsAgo: number) => new Date(NOW - secondsAgo * 1000).toISOString();
    const healthy = cardsOf(
      [set("a", 120)],
      [
        {
          producer: "storage",
          dataset_id: "dataset_abc",
          frequency: "1m",
          status: "healthy",
          output_watermark_at: at(120),
          latest_bar_close_at: at(60)
        }
      ]
    );
    expect(healthy[2]).toMatchObject({ note: "1 个计算任务 · 收盘 09:59:00 UTC", tone: "ok" });
    const bad = cardsOf(
      [set("a", 120), set("b", 1860, "failed")],
      [
        {
          producer: "storage",
          dataset_id: "dataset_abc",
          frequency: "1m",
          status: "healthy",
          output_watermark_at: at(120),
          latest_bar_close_at: at(60)
        },
        {
          producer: "storage",
          dataset_id: "dataset_xyz",
          frequency: "1m",
          status: "degraded",
          output_watermark_at: at(7200),
          latest_bar_close_at: at(7140),
          waiting_bars: 119,
          waiting_since: at(7080)
        }
      ]
    );
    // 异常的任务 / 数据集排在前面：卡片上的时间就是它们自己的收盘时间，不会被正常的覆盖。
    expect(bad[2]).toMatchObject({ note: "1 条链路、1 个计算任务需关注 · 收盘 08:01:00 UTC", tone: "warn" });
    expect(bad[2].hint).toContain("收盘时间");
  });

  it("告警卡按最高级别取色：只有警告时是橙色", () => {
    const tone = (...severities: string[]) =>
      kpiCards({
        strategies: [],
        strategyLoaded: true,
        equity,
        factors: [],
        factorLoaded: true,
        freshness: [],
        alerts: severities.map((severity, index) => ({ id: `a${index}`, severity })),
        monitorError: "",
        nowMs: NOW,
        zone: "UTC"
      })[3].tone;
    expect([tone(), tone("warning"), tone("warning", "critical")]).toEqual(["idle", "warn", "bad"]);
  });

  it("日线任务的最近周期只写交易日期，收盘时刻用引擎给的，不拿行键加 24 小时", () => {
    const close = Date.parse("2026-10-12T07:00:00Z");
    const [row] = factorRows(
      [
        {
          factor_task: { task_id: "d", space_id: "stockcn", name: "A 股日线", frequency: "1d", status: "enabled" },
          members: [],
          last_run: {
            task_id: "d",
            last_period_time: String(Date.parse("2026-10-12T00:00:00Z") / 1000),
            last_period_close: String(close),
            last_status: "complete",
            lag_seconds: "0"
          }
        }
      ] as unknown as FactorTaskInfo[],
      "stockcn",
      NOW,
      "America/New_York"
    );
    expect(row.lastPeriod).toBe("10-12");
    expect(row.periodEndMs).toBe(close);
  });

  it("keeps the KPI cards honest when monitoring is down", () => {
    const cards = kpiCards({
      strategies: [],
      strategyLoaded: false,
      equity,
      factors: [],
      factorLoaded: false,
      freshness: [],
      alerts: undefined,
      monitorError: "boom",
      nowMs: NOW,
      zone: "UTC"
    });
    expect(cards.map(card => card.value)).toEqual(["—", "—", "—", "—"]);
    expect(cards[2].note).toBe("监控数据暂不可用");
  });

  it("drops no-change subject events and shortens the effective time in activity titles", () => {
    const rows = activityRows(
      [
        {
          cursor: "c1",
          event: "collector_subject_change",
          level: "info",
          message: "dataset_abc 1h：新增 0 个、移除 0 个标的，将于 2026-10-12 13:00 生效",
          logged_at: String(NOW - 3600_000)
        },
        {
          cursor: "c2",
          event: "collector_subject_change",
          level: "info",
          message: "dataset_abc 1h：新增 1 个、移除 0 个标的，将于 2026-10-13 09:00 生效",
          logged_at: String(NOW - 7200_000)
        }
      ],
      NOW,
      "UTC"
    );
    expect(rows.map(row => row.title)).toEqual(["dataset_abc 1h：新增 1 个、移除 0 个标的，10-13 09:00 生效"]);
  });

  it('reads "caught up" for factors whose last period was computed on time', () => {
    const sets = (lagSeconds: string) =>
      [
        {
          factor_task: { task_id: "a", space_id: "crypto", source_dataset_id: "d", frequency: "1m", status: "enabled" },
          members: [],
          last_run: { task_id: "a", last_period_time: "1791900000", last_status: "ok", lag_seconds: lagSeconds }
        }
      ] as unknown as FactorTaskInfo[];
    // 上一期开盘后 70 秒、125 秒仍是同一期：1m K 线收盘后才产出，这两个时刻都不是“滞后 1～2 分钟”。
    for (const ago of [70, 125])
      expect(factorRows(sets(String(engineLag("1m", ago))), "crypto", NOW)[0]).toMatchObject({
        lag: "已追平",
        tone: "ok"
      });
    expect(factorRows(sets(String(engineLag("1m", 400))), "crypto", NOW)[0]).toMatchObject({
      lag: "落后 5 分钟",
      tone: "warn"
    });
  });
});

describe("systemStage", () => {
  const trial = { enabled: true, logical_account_id: "acc-1", confirmed_at: "" };
  const confirmed = { enabled: true, logical_account_id: "acc-1", confirmed_at: "1794700800000" };
  const observer = { enabled: true, logical_account_id: "", confirmed_at: "1794700800000" };

  it("没有模块上报生命周期状态时不显示", () => {
    expect(systemStage(undefined)).toBeUndefined();
    expect(systemStage({} as HealthOverview)).toBeUndefined();
  });

  it("按运行阶段显示名称与颜色", () => {
    expect(systemStage({ system: { phase: "running", color: "green", health: "healthy" } })).toEqual({
      color: "green",
      label: "运行中",
      issues: []
    });
    expect(systemStage({ system: { phase: "unknown", color: "red", health: "attention", silent_modules: 1 } })?.label).toBe(
      "状态未知 · 有模块停止上报"
    );
  });

  it("试运行只看实例的确认列与启用状态：挂了账户、还没确认实盘的启用实例才算", () => {
    const running = { system: { phase: "running", color: "green", health: "healthy" } } as HealthOverview;
    expect(systemStage(running, [trial, confirmed, observer])).toMatchObject({
      label: "运行中 · 1 个实例试运行",
      color: "yellow"
    });
    expect(systemStage(running, [confirmed, observer, { ...trial, enabled: false }])).toMatchObject({
      label: "运行中",
      color: "green"
    });
    // 暂停、恢复追赶时按模块状态显示，不叠加试运行。
    const paused = { system: { phase: "paused", color: "orange", health: "healthy" } } as HealthOverview;
    expect(systemStage(paused, [trial])).toMatchObject({ label: "已暂停", color: "orange" });
  });

  it("确认实盘后停用再启用：确认列被清空，首页立即显示试运行", () => {
    const running = { system: { phase: "running", color: "green", health: "healthy" } } as HealthOverview;
    expect(systemStage(running, [confirmed])?.label).toBe("运行中");
    // 停用清空确认列；再次启用之后确认列仍是空的。
    const disabled = { ...confirmed, enabled: false, confirmed_at: "" };
    expect(systemStage(running, [disabled])?.label).toBe("运行中");
    const reEnabled = { ...disabled, enabled: true };
    expect(systemStage(running, [reEnabled])).toMatchObject({ label: "运行中 · 1 个实例试运行", color: "yellow" });
  });

  it("有模块停止上报时标红并列出", () => {
    const bad = systemStage({
      system: { phase: "running", color: "red", health: "attention", silent_modules: 1, issues: ["策略服务：停止上报"] }
    });
    expect(bad?.label).toBe("运行中 · 有模块停止上报");
    expect(bad?.color).toBe("red");
    expect(bad?.issues).toEqual(["策略服务：停止上报"]);
  });

  it("有模块未就绪时标红并写明原因（进程仍在上报，例如 Strategy 自检不过）", () => {
    const bad = systemStage({
      system: {
        phase: "running",
        color: "red",
        health: "attention",
        not_ready_modules: 1,
        issues: ["策略服务：未就绪（出站 EventBus 未连接）"]
      }
    });
    expect(bad?.label).toBe("运行中 · 有模块未就绪");
    expect(bad?.color).toBe("red");
    expect(bad?.issues).toEqual(["策略服务：未就绪（出站 EventBus 未连接）"]);
    const both = systemStage({
      system: { phase: "running", color: "red", health: "attention", not_ready_modules: 1, silent_modules: 1 }
    });
    expect(both?.label).toBe("运行中 · 有模块未就绪或停止上报");
  });

  it("暂停与部分暂停", () => {
    const paused = systemStage({
      system: {
        phase: "paused",
        color: "orange",
        health: "healthy",
        issues: ["策略：系统暂停：切换行情源"],
        pause_kinds: { system: 2 }
      }
    });
    expect(paused).toEqual({ color: "orange", label: "已暂停", issues: ["策略：系统暂停：切换行情源"] });
    expect(systemStage({ system: { phase: "partially_paused", color: "orange", health: "healthy" } })?.label).toBe("部分暂停");
  });

  it("恢复追赶：显示追平进度与各模块说明，全部追平后提示待放行", () => {
    const resuming = systemStage({
      system: {
        phase: "resuming",
        color: "cyan",
        health: "healthy",
        resuming_modules: 3,
        caught_up_modules: 1,
        catchup_notes: ["因子引擎：补采 6/10", "策略：被 实例 i1 阻塞"]
      }
    });
    expect(resuming?.label).toBe("恢复中 · 追赶 1/3 个模块");
    expect(resuming?.color).toBe("cyan");
    expect(resuming?.issues).toEqual(["因子引擎：补采 6/10", "策略：被 实例 i1 阻塞"]);
    const done = systemStage({
      system: { phase: "resuming", color: "cyan", health: "healthy", resuming_modules: 3, caught_up_modules: 3 }
    });
    expect(done?.label).toBe("恢复中 · 已追平，待放行");
  });

  it("原因最多显示 3 条，其余折叠", () => {
    const stage = systemStage({ system: { phase: "partially_paused", color: "orange", issues: ["a", "b", "c", "d", "e"] } });
    expect(stage?.issues).toEqual(["a", "b", "c", "另有 2 项"]);
  });
});

describe("首页的空间范围", () => {
  it("数据新鲜度只保留当前空间的数据集", () => {
    const overview: HealthOverview = {
      pipeline: [
        {
          name: "入库",
          datasets: [
            { dataset_id: "a", space_id: "crypto" },
            { dataset_id: "b", space_id: "stockcn" }
          ]
        }
      ]
    } as HealthOverview;
    const scoped = scopeOverviewToSpace(overview, "crypto");
    expect(scoped?.pipeline?.[0].datasets?.map(item => item.dataset_id)).toEqual(["a"]);
    expect(overview.pipeline?.[0].datasets).toHaveLength(2);
    expect(scopeOverviewToSpace(undefined, "crypto")).toBeUndefined();
  });

  it("别的空间的告警在标题前写空间名，当前空间的不加", () => {
    const base = {
      strategy: { instances: [] },
      nowMs: NOW,
      alertTarget: () => "",
      spaceLabel: (id: string) => (id === "crypto" ? "" : "A股市场")
    };
    const items = attentionItems({
      ...base,
      alerts: [
        { id: "a1", title: "数据中断", object: { space_id: "stockcn" } },
        { id: "a2", title: "延迟", object: { space_id: "crypto" } }
      ]
    });
    expect(items.map(item => item.title)).toEqual(["A股市场 · 数据中断", "延迟"]);
  });
});

describe("状态图标", () => {
  it("maps tones to status icons", () => {
    expect([toneIcon("ok"), toneIcon("warn"), toneIcon("bad"), toneIcon("idle")]).toEqual([
      "icon-check-circle-fill",
      "icon-exclamation-circle-fill",
      "icon-close-circle-fill",
      "icon-minus-circle-fill"
    ]);
  });
});

describe("带偏移频率的展示与滞后判断", () => {
  it("数据新鲜度与因子任务行用 formatBar 展示偏移并按基础周期计算收盘和滞后", () => {
    const overview: HealthOverview = {
      generated_at: String(NOW),
      pipeline: [
        {
          id: "storage",
          name: "入库",
          datasets: [
            {
              producer: "storage",
              space_id: "crypto",
              dataset_id: "ds_1h_15m",
              display_name: "永续偏移小时线",
              frequency: "1h@15m",
              status: "healthy",
              waiting_bars: 0
            }
          ]
        }
      ]
    };
    const [fresh] = freshnessRows(overview, NOW);
    expect(fresh.freq).toBe("1h（偏移 15m）");

    const openSec = Math.floor(Date.parse("2026-10-13T07:15:00Z") / 1000);
    const sets: FactorTaskInfo[] = [
      {
        factor_task: {
          task_id: "ft_offset",
          name: "偏移动量",
          space_id: "crypto",
          source_dataset_id: "ds_1h_15m",
          result_dataset_id: "res_offset",
          frequency: "1h@15m",
          status: "enabled"
        },
        members: [],
        last_run: {
          task_id: "ft_offset",
          last_period_close: String((openSec + 3600) * 1000),
          last_period_time: String(openSec),
          last_status: "complete",
          lag_seconds: "7200"
        }
      } as unknown as FactorTaskInfo
    ];
    const [factor] = factorRows(sets, "crypto", NOW, "UTC");
    expect(factor.label).toBe("偏移动量 · 1h（偏移 15m）");
    expect(factor.health.key).toBe("lagging");
    expect(factor.behindSeconds).toBe(7200);
    expect(factor.periodEndMs).toBe(Date.parse("2026-10-13T08:15:00Z"));
  });
});
