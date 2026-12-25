import { describe, expect, it } from "vitest";
import type { HealthOverview } from "@/api/monitor";
import {
  alertGroups,
  barDelay,
  businessKinds,
  expectedBar,
  capacityText,
  componentsByHost,
  hostCards,
  incidentTimeline,
  layerCountText,
  layerSummaries,
  pipelineStages,
  processSummary,
  verdict
} from "./monitor-model";

// Monitor 接口里的时刻是毫秒数字字符串。
const ms = (text: string) => String(Date.parse(text));

const now = Date.parse("2026-10-16T03:00:00Z");
const at = (minutesAgo: number, seconds = 0) => new Date(now - minutesAgo * 60_000 + seconds * 1000).toISOString();

describe("current alerts", () => {
  const overview: HealthOverview = {
    generated_at: String(now),
    alerts: [
      {
        id: "fetch",
        severity: "critical",
        title: "行情采集 scf_timer 协调",
        reason: "采集计划指标已停止上报",
        triggered_at: ms(at(2, 20)),
        object: { type: "business", kind: "kline_freshness" }
      },
      {
        id: "reporter",
        severity: "warning",
        title: "行情采集服务（control 节点）· 运行指标上报",
        triggered_at: ms(at(2)),
        object: { type: "component", host_id: "control", component_id: "collector" }
      },
      {
        id: "dataset",
        severity: "critical",
        title: "现货分钟K线 · 1m",
        reason: "任务运行结果已过期",
        triggered_at: ms(at(189)),
        recovering: true,
        object: { type: "dataset", producer: "factor" },
        dataset: {
          status: "stale",
          output_watermark_at: at(60),
          latest_bar_close_at: ms(at(59)),
          expected_bar_at: at(1),
          expected_bar_close_at: ms(at(0)),
          waiting_bars: 58,
          waiting_since: ms(at(58)),
          late_confirmed: true,
          lateness_limit_seconds: "180"
        }
      }
    ]
  };

  it("groups alerts triggered within a minute and puts the longest first", () => {
    const groups = alertGroups(overview, now);
    expect(groups.map(group => group.lines.map(line => line.key))).toEqual([["dataset"], ["fetch", "reporter"]]);
    expect(groups[0].duration).toBe("3 小时 9 分");
    expect(groups[1].tone).toBe("bad");
    expect(groups[1].lines[1].tone).toBe("warn");
    expect(groups[1].lines[0].link.label).toBe("查看采集结果");
  });

  it("shows the backend title and exposes the dataset facts", () => {
    const [line] = alertGroups(overview, now)[0].lines;
    expect(line.title).toBe("现货分钟K线 · 1m");
    expect(line.recovering).toBe(true);
    expect(line.facts).toEqual(
      expect.arrayContaining([
        // K 线时间按市场时区显示并带时区标记；没有时区时按 UTC。
        { label: "预期K线", value: "02:59 UTC" },
        { label: "到达", value: "未到，已晚 58 分钟（缺 58 根）" },
        { label: "允许迟到", value: "3 分钟" }
      ])
    );
    expect(line.link.href).toBe("#/factor/tasks?tab=results");
  });

  it("summarizes the verdict from alerts first", () => {
    const result = verdict({ overview, loaded: true, error: "", nowMs: now });
    expect(result).toEqual({
      tone: "bad",
      title: "3 项告警进行中",
      detail: "最长已持续 3 小时 9 分 · 其中 2 项同一时间触发，可能是同一个原因"
    });
  });
});

describe("verdict without alerts", () => {
  const healthy: HealthOverview = {
    generated_at: String(now),
    topology_known: true,
    components: [
      { host_id: "control", component_id: "admin", status: "healthy" },
      { host_id: "control", component_id: "archive-mgr", status: "disabled" }
    ],
    hosts: [{ host_id: "control", status: "healthy" }]
  };
  const run = (overview: HealthOverview, error = "") => verdict({ overview, loaded: true, error, nowMs: now });

  it("is green only with a known topology and nothing to watch", () => {
    expect(run(healthy)).toEqual({ tone: "ok", title: "全部正常", detail: "1 个组件 · 1 台主机" });
    expect(run({ ...healthy, topology_known: false }).title).toBe("部署清单尚未同步");
  });

  it("counts degraded and unknown items as needing attention", () => {
    const overview = { ...healthy, pipeline: [{ id: "factor", datasets: [{ status: "degraded" }, { status: "unknown" }] }] };
    expect(run(overview)).toEqual({ tone: "warn", title: "没有告警，2 项需要关注", detail: "数据链路 2" });
  });

  it("never shows green after a failed refresh", () => {
    const result = run(healthy, "网络错误");
    expect(result.tone).toBe("idle");
    expect(result.title).toBe("监控数据刷新失败");
    expect(result.detail).toContain("不代表当前状态");
  });

  it("counts the home page's strategy items together with alerts", () => {
    const pending = { count: 2, bad: false };
    expect(verdict({ overview: healthy, loaded: true, error: "", nowMs: now, pending })).toEqual({
      tone: "warn",
      title: "2 项策略待处理",
      detail: ""
    });
    expect(verdict({ overview: healthy, loaded: true, error: "", nowMs: now, pending: { count: 1, bad: true } }).tone).toBe(
      "bad"
    );
  });

  it("still states strategy items and failed reads when the monitor read fails", () => {
    // 从未读到监控：策略待办并进标题，色调按待办里有没有异常
    expect(
      verdict({ overview: undefined, loaded: false, error: "boom", nowMs: now, pending: { count: 2, bad: false }, failed: 1 })
    ).toEqual({ tone: "warn", title: "监控数据暂不可用，2 项策略待处理", detail: "boom · 1 项读取失败" });
    // 刷新失败：同样带上策略待办与读取失败
    const refreshFailed = verdict({
      overview: healthy,
      loaded: true,
      error: "网络错误",
      nowMs: now,
      pending: { count: 1, bad: true },
      failed: 2
    });
    expect(refreshFailed.tone).toBe("bad");
    expect(refreshFailed.title).toBe("监控数据刷新失败，1 项策略待处理");
    expect(refreshFailed.detail).toContain("不代表当前状态");
    expect(refreshFailed.detail).toContain("2 项读取失败");
    // 没有策略待办时照旧是灰色
    expect(verdict({ overview: healthy, loaded: true, error: "网络错误", nowMs: now, failed: 1 }).tone).toBe("idle");
  });

  it("never says everything is fine while other reads failed", () => {
    expect(verdict({ overview: healthy, loaded: true, error: "", nowMs: now, failed: 2 })).toEqual({
      tone: "warn",
      title: "监控全部正常，2 项读取失败",
      detail: "1 个组件 · 1 台主机"
    });
    expect(verdict({ overview: undefined, loaded: false, error: "boom", nowMs: now, failed: 1 })).toEqual({
      tone: "idle",
      title: "监控数据暂不可用",
      detail: "boom · 1 项读取失败"
    });
    const degraded = { ...healthy, pipeline: [{ id: "factor", datasets: [{ status: "degraded" }] }] };
    expect(verdict({ overview: degraded, loaded: true, error: "", nowMs: now, failed: 1 }).detail).toBe(
      "数据链路 1 · 1 项读取失败"
    );
  });

  it("keeps disabled components out of the healthy ratio", () => {
    const [components] = layerSummaries(healthy);
    expect(layerCountText(components)).toBe("1 / 1 正常 · 1 项已停用");
  });
});

describe("历史补齐中的数据集", () => {
  it("显示为中性的待生效，不算需要关注", () => {
    const overview: HealthOverview = {
      pipeline: [
        {
          id: "view",
          status: "healthy",
          datasets: [
            {
              producer: "storage_view",
              space_id: "mooxsys",
              dataset_id: "ds_new",
              frequency: "1m",
              status: "disabled",
              reason: "待生效（上游历史补齐中）"
            },
            { producer: "storage_view", space_id: "mooxsys", dataset_id: "ds_off", frequency: "1m", status: "disabled" }
          ]
        }
      ]
    };
    const [stage] = pipelineStages(overview, now);
    const pending = stage.rows.find(row => row.key.includes("ds_new"));
    const stopped = stage.rows.find(row => row.key.includes("ds_off"));
    expect(pending).toMatchObject({ status: "待生效", tone: "idle", attention: false, reason: "待生效（上游历史补齐中）" });
    expect(stopped).toMatchObject({ status: "已停用", attention: false });
    expect(stage.tone).toBe("idle");
    const [, pipeline] = layerSummaries(overview);
    expect(pipeline).toMatchObject({ attention: 0, inactive: 2, tone: "ok" });
  });
});

describe("incident timeline", () => {
  const overview: HealthOverview = {
    generated_at: String(now),
    incident_window_hours: 48,
    incidents: [
      {
        id: "a",
        severity: "warning",
        title: "行情采集服务 · 运行指标上报",
        triggered_at: ms(at(30)),
        resolved_at: ms(at(30, 29))
      },
      {
        id: "b",
        severity: "critical",
        title: "行情采集 scf_timer 协调",
        triggered_at: ms(at(30, 1)),
        resolved_at: ms(at(30, 29)),
        notify_failed: true
      },
      {
        id: "c",
        severity: "critical",
        title: "策略结果",
        reason: "一直运行失败",
        triggered_at: ms(at(600)),
        resolved_at: ms(at(411)),
        reminder_count: 37
      },
      { id: "d", severity: "critical", title: "控制台前端 · 健康检查", triggered_at: ms(at(5)), resolved_at: "0", active: true },
      { id: "e", severity: "critical", title: "采集计划", triggered_at: ms(at(120)), resolved_at: "0" }
    ]
  };

  it("merges simultaneous incidents, marks flaps and keeps the newest first", () => {
    const timeline = incidentTimeline(overview, now);
    expect(timeline.total).toBe(5);
    expect(timeline.rows.map(row => row.key)).toEqual(["d", "a|b", "e", "c"]);
    const [active, flap, revoked, long] = timeline.rows;
    expect(active).toMatchObject({ active: true, tone: "bad", outcome: "进行中 · 已持续 5 分钟" });
    expect(flap).toMatchObject({
      title: "行情采集 scf_timer 协调",
      others: ["行情采集服务 · 运行指标上报"],
      flap: true,
      notifyFailed: true
    });
    expect(flap.outcome).toBe("29 秒后恢复");
    expect(flap.time).toMatch(/^\d{2}:\d{2} UTC$/);
    expect(revoked.outcome).toBe("已撤销（检查停用或移除）");
    expect(long).toMatchObject({ flap: false, reminders: 37, outcome: "3 小时 9 分后恢复" });
    expect(timeline.flaps).toBe(1);
    expect(timeline.active).toBe(1);
  });

  it("写出触发时占用最高的进程；合并了几条时带上各自的标题", () => {
    const processes = [
      { pid: 4321, name: "moox-storage-view", cpu_percent: 182.5, cpu_available: true, rss_bytes: "3221225472" },
      { pid: 77, name: "kswapd0" }
    ];
    expect(processSummary(processes)).toBe("moox-storage-view（PID 4321） CPU 182.5%、内存 3 GB；kswapd0（PID 77）");
    expect(processSummary(undefined)).toBe("");
    expect(processSummary(Array.from({ length: 8 }, (_, pid) => ({ pid, name: "p" }))).split("；")).toHaveLength(5);

    const single = incidentTimeline(
      {
        generated_at: String(now),
        incidents: [
          { id: "cpu", severity: "warning", title: "storage CPU", triggered_at: ms(at(30)), resolved_at: ms(at(20)), processes }
        ]
      },
      now
    );
    expect(single.rows[0].processes).toEqual([`触发时占用最高：${processSummary(processes)}`]);

    const merged = incidentTimeline(
      {
        generated_at: String(now),
        incidents: [
          { id: "cpu", severity: "warning", title: "storage CPU", triggered_at: ms(at(30)), resolved_at: ms(at(20)), processes },
          { id: "web", severity: "critical", title: "控制台前端", triggered_at: ms(at(30, 5)), resolved_at: ms(at(20)) }
        ]
      },
      now
    );
    expect(merged.rows).toHaveLength(1);
    expect(merged.rows[0].processes).toEqual([`storage CPU 触发时占用最高：${processSummary(processes)}`]);
    expect(incidentTimeline(overview, now).rows.every(row => row.processes.length === 0)).toBe(true);
  });

  it("never merges incidents in different lifecycle states", () => {
    const timeline = incidentTimeline(
      {
        generated_at: String(now),
        incidents: [
          { id: "resolved", severity: "critical", title: "已恢复项", triggered_at: ms(at(30)), resolved_at: ms(at(25)) },
          { id: "revoked", severity: "critical", title: "已撤销项", triggered_at: ms(at(30, 10)) },
          {
            id: "ongoing",
            severity: "warning",
            title: "进行中项",
            triggered_at: ms(at(30, 20)),
            resolved_at: ms(at(29)),
            active: true
          }
        ]
      },
      now
    );
    expect(timeline.rows.map(row => [row.key, row.outcome])).toEqual([
      ["ongoing", "进行中 · 已持续 29 分 40 秒"],
      ["revoked", "已撤销（检查停用或移除）"],
      ["resolved", "5 分钟后恢复"]
    ]);
  });
});

describe("layers", () => {
  it("groups components by host with problems first", () => {
    const hosts = componentsByHost({
      components: [
        { host_id: "storage", component_id: "storage-primary", name: "存储主服务", status: "healthy" },
        { host_id: "control", component_id: "admin", name: "管理后台", status: "healthy" },
        { host_id: "control", component_id: "collector", name: "行情采集服务", status: "down", reason: "未就绪：数据库不可用" },
        { host_id: "control", component_id: "eventbus", name: "消息总线", status: "degraded", reporter: { status: "degraded" } }
      ]
    });
    expect(hosts.map(host => host.hostId)).toEqual(["control", "storage"]);
    expect(hosts[0].chips.map(chip => [chip.name, chip.tone, chip.status])).toEqual([
      ["行情采集服务", "bad", "异常"],
      ["消息总线", "warn", "需关注"],
      ["管理后台", "ok", "正常"]
    ]);
  });

  it("shows each dataset's latest bar delay: on time, late but arrived, waiting, and calendar issues", () => {
    const close = at(10);
    const stages = pipelineStages(
      {
        pipeline: [
          { id: "collection", status: "healthy", datasets: [] },
          {
            id: "factor",
            status: "healthy",
            datasets: [
              {
                producer: "factor",
                space_id: "crypto",
                dataset_id: "dataset_abc",
                display_name: "现货分钟K线",
                frequency: "1m",
                status: "healthy",
                output_watermark_at: at(11),
                latest_bar_close_at: ms(close),
                arrived_at: ms(at(10, 5)),
                delay_known: true,
                delay_seconds: "5",
                lateness_limit_seconds: "600"
              },
              {
                producer: "factor",
                space_id: "crypto",
                dataset_id: "dataset_late",
                frequency: "1m",
                status: "healthy",
                output_watermark_at: at(41),
                latest_bar_close_at: ms(at(40)),
                arrived_at: ms(at(0)),
                delay_known: true,
                delay_seconds: "2400",
                lateness_limit_seconds: "600"
              },
              {
                producer: "factor",
                space_id: "crypto",
                dataset_id: "dataset_wait",
                frequency: "1m",
                status: "stale",
                reason: "等待中",
                output_watermark_at: at(15),
                waiting_bars: 3,
                waiting_since: ms(at(12)),
                late_confirmed: true,
                overdue_seconds: "700",
                lateness_limit_seconds: "600"
              },
              {
                producer: "factor",
                space_id: "stockcn",
                dataset_id: "dataset_cal",
                frequency: "1m",
                status: "unknown",
                reason: "日历未覆盖：2027-01-04",
                clock_issue: "日历未覆盖：2027-01-04",
                lateness_limit_seconds: "600"
              }
            ]
          },
          { id: "trade", status: "disabled", datasets: [] }
        ]
      },
      now
    );
    expect(stages.map(stage => [stage.label, stage.total, stage.note])).toEqual([
      ["采集", 0, "服务正常，暂无数据集观测"],
      ["因子", 4, ""],
      ["交易", 0, "未部署"]
    ]);
    expect(stages[1].rows.map(row => [row.name, row.delay, row.delayTone, row.attention])).toEqual([
      // 判为过期：从应到时间起按服务端时钟计时，标红。
      ["dataset_wait", "未到，已晚 12 分钟（缺 3 根）", "bad", true],
      ["dataset_cal", "日历未覆盖：2027-01-04", "bad", true],
      // 迟到但已到：标橙，当前状态仍正常。
      ["dataset_late", "延迟 40 分钟", "warn", false],
      // 准时：延迟在到达那一刻定值。
      ["现货分钟K线", "延迟 5 秒", "ok", false]
    ]);
    expect(stages[1].rows[2].delayTitle).toContain("迟到，已恢复");
    // 没有交易日历的系统数据（mooxsys）不判断到达延迟：只显示“—”，不给提示。
    const [view] = pipelineStages(
      {
        pipeline: [
          {
            id: "view",
            status: "healthy",
            datasets: [
              {
                producer: "storage_view",
                space_id: "mooxsys",
                dataset_id: "view_mooxsys_host_resource",
                frequency: "1m",
                status: "healthy",
                output_watermark_at: at(1)
              }
            ]
          }
        ]
      },
      now
    );
    expect(view.label).toBe("视图");
    expect(view.rows[0]).toMatchObject({ delay: "—", delayTitle: "", delayTone: "idle" });
    expect(stages[1].rows[3].limit).toBe("10 分钟");
  });

  it("labels business checks by kind and treats retired checks as inactive", () => {
    const kinds = businessKinds(
      {
        business_checks: [
          {
            check_id: "kline_freshness:crypto:view_a:1m",
            name: "现货分钟K线 · K线结果",
            kind: "kline_freshness",
            status: "healthy"
          },
          {
            check_id: "kline_freshness:stockcn:view_b:1m",
            kind: "kline_freshness",
            status: "disabled",
            reason: "已停用或移除，不再检查"
          },
          {
            check_id: "attention:collector:fetch_coordination_failing",
            kind: "attention",
            module: "collector",
            status: "down",
            reason: "采集计划指标已停止上报"
          }
        ]
      },
      now
    );
    expect(kinds.map(kind => [kind.label, kind.healthy, kind.total, kind.inactive, kind.tone])).toEqual([
      ["K 线新鲜度", 1, 2, 1, "ok"],
      ["关注项", 0, 1, 0, "bad"]
    ]);
    expect(kinds[1].items[0]).toMatchObject({ title: "关注项 · collector", attention: true });
  });

  it("draws host meters against their alert thresholds", () => {
    const [card] = hostCards(
      {
        hosts: [
          {
            host_id: "control",
            address: "203.0.113.10",
            status: "healthy",
            cpu_available: true,
            cpu_percent: 85,
            cpu_threshold: 80,
            memory_available: true,
            memory_percent: 82,
            memory_threshold: 90,
            disk_available: false
          }
        ]
      },
      now
    );
    expect(card.meters.map(meter => [meter.label, meter.tone, meter.threshold])).toEqual([
      ["CPU", "bad", 80],
      ["内存", "ok", 90],
      ["磁盘", "idle", null]
    ]);
    expect(card.href).toBe("#/ops/hosts?tab=monitor&host_id=control");
  });

  it("shows host capacity next to each usage meter", () => {
    const [card] = hostCards(
      {
        hosts: [
          {
            host_id: "storage",
            status: "healthy",
            cpu_available: true,
            cpu_percent: 9,
            cpu_cores: 4,
            memory_available: true,
            memory_percent: 40,
            memory_total_bytes: String(8 * 1024 ** 3),
            memory_used_bytes: String(3.2 * 1024 ** 3),
            disk_available: true,
            disk_percent: 62,
            disk_total_bytes: String(200 * 1024 ** 3),
            disk_used_bytes: String(124 * 1024 ** 3),
            disk_mountpoint: "/data"
          }
        ]
      },
      now
    );
    expect(card.meters.map(meter => meter.capacity)).toEqual(["4 核", "3.2 / 8 GB", "124 / 200 GB"]);
    expect(card.meters[2].capacityTitle).toContain("/data");
    expect(capacityText(undefined, undefined)).toBe("");
    expect(capacityText(512 * 1024 ** 2, 2 * 1024 ** 4)).toBe("0 / 2 TB");
  });

  it("puts strategy results after factors and names rows by the producer's display name", () => {
    const stages = pipelineStages({
      pipeline: [
        { id: "factor", status: "healthy", datasets: [] },
        {
          id: "strategy",
          status: "healthy",
          datasets: [
            {
              producer: "strategy",
              space_id: "crypto",
              dataset_id: "strategy_26d51f7e-4c40-4e33-b637-4ec72d4cd7e6",
              display_name: "binance_spot_momentum（26d51f7e）",
              frequency: "1m",
              status: "healthy"
            }
          ]
        },
        { id: "trade", status: "healthy", datasets: [] }
      ]
    });
    expect(stages.map(stage => stage.label)).toEqual(["因子", "策略计算", "交易"]);
    expect(stages[1].rows[0]).toMatchObject({ name: "binance_spot_momentum（26d51f7e）", producer: "策略" });
  });
});

describe("expected bar", () => {
  // 1m 数据集：最新一根 02:58 开盘（02:59 收线）、准时到达；预期 K 线是 02:59 那根（03:00 收线），允许迟到 30 秒。
  const base = {
    producer: "storage",
    space_id: "crypto",
    dataset_id: "dataset_abc",
    frequency: "1m",
    status: "healthy",
    output_watermark_at: at(2),
    latest_bar_close_at: ms(at(1)),
    arrived_at: ms(at(1, 1)),
    delay_known: true,
    delay_seconds: "1",
    lateness_limit_seconds: "30"
  };
  const waiting = {
    ...base,
    expected_bar_at: at(1),
    expected_bar_close_at: ms(at(0)),
    waiting_bars: 1,
    waiting_since: ms(at(0))
  };
  const later = (seconds: number) => now + seconds * 1000;

  it("日线的预期 K 线只写日期，不换算成当地时间", () => {
    const daily = { ...base, frequency: "1d", timezone: "Asia/Shanghai", expected_bar_at: "2026-07-09T00:00:00Z" };
    expect(expectedBar(daily, barDelay(daily, now), now).text).toBe("07-09");
  });

  it("shows the expected bar next to the latest one once it has arrived", () => {
    const arrived = { ...base, expected_bar_at: at(2), expected_bar_close_at: ms(at(1)) };
    const delay = barDelay(arrived, now);
    expect(delay).toMatchObject({ text: "延迟 1 秒", tone: "ok" });
    const expected = expectedBar(arrived, delay, now);
    expect(expected.text).toBe("02:58 UTC");
    expect(expected.tone).toBe("ok");
    expect(expected.title).toContain("已到");
    expect(expectedBar({ ...base }, delay, now)).toEqual({ text: "—", tone: "idle", title: "" });
    // 还没有任何产出：不写“已到”。
    const empty = { ...base, output_watermark_at: undefined, expected_bar_at: at(2), expected_bar_close_at: ms(at(1)) };
    expect(expectedBar(empty, barDelay(empty, now), now)).toMatchObject({ tone: "idle" });
    expect(expectedBar(empty, barDelay(empty, now), now).title).toContain("还没有任何产出");
  });

  it("counts the bar that should have arrived from its due time", () => {
    // 允许迟到之内：等待中，按正文色显示。
    const delay = barDelay(waiting, later(25));
    expect(delay).toMatchObject({ text: "等待中，已晚 25 秒", tone: "ok" });
    expect(delay.title).toContain("还没收到");
    expect(delay.title).toContain("上一根");
    const expected = expectedBar(waiting, delay, later(25));
    expect(expected).toMatchObject({ text: "02:59 UTC", tone: "ok" });
    expect(expected.title).toContain("应在");
    expect(expected.title).toContain("还没收到");
    // 已晚超过允许迟到、但还没被上报确认（后端仍判正常）：标橙，等下次上报确认。
    const pending = barDelay(waiting, later(45));
    expect(pending).toMatchObject({ text: "等待中，已晚 45 秒", tone: "warn", ratio: 1.5 });
    expect(pending.title).toContain("等生产者下次上报确认");
    // 上报确认已晚超过允许迟到（后端判为过期，概览里投影为 degraded）：标红，写“未到”。
    const confirmed = { ...waiting, status: "degraded" as const, late_confirmed: true, waiting_bars: 2 };
    const stale = barDelay(confirmed, later(65));
    expect(stale).toMatchObject({ text: "未到，已晚 1 分 5 秒（缺 2 根）", tone: "bad" });
    expect(stale.title).not.toContain("等生产者下次上报确认");
    expect(expectedBar(confirmed, stale, later(65)).tone).toBe("bad");
    // 数据集因别的原因降级（例如数据积累中），后端没有确认迟到：不标红。
    const warming = { ...waiting, status: "degraded" as const, reason: "数据积累中，结果暂不完整" };
    expect(barDelay(warming, later(10)).tone).toBe("ok");
    expect(barDelay(warming, later(45))).toMatchObject({ text: "等待中，已晚 45 秒", tone: "warn" });
  });

  it('接口里没有的时刻是 "0"，按没有处理', () => {
    // 网关 JSON 输出零值：没有收线、到达、应到时刻时这几个字段是 "0"，不能当作有值。
    const none = {
      ...base,
      output_watermark_at: "",
      latest_bar_close_at: "0",
      arrived_at: "0",
      delay_known: false,
      delay_seconds: "0",
      expected_bar_close_at: "0",
      waiting_since: "0"
    };
    expect(barDelay(none, now)).toEqual({ text: "—", tone: "idle", title: "", ratio: 0 });
  });
});

describe("market time zone", () => {
  it("shows A-share times in Beijing time with the zone mark", () => {
    const stock = {
      producer: "storage",
      space_id: "stockcn",
      dataset_id: "dataset_stockcn_kline_1m",
      frequency: "1m",
      status: "healthy" as const,
      timezone: "Asia/Shanghai",
      output_watermark_at: "2026-10-16T01:30:00Z",
      expected_bar_at: "2026-10-16T01:30:00Z",
      expected_bar_close_at: ms("2026-10-16T01:31:00Z"),
      latest_bar_close_at: ms("2026-10-16T01:31:00Z"),
      arrived_at: ms("2026-10-16T01:31:02Z"),
      delay_known: true,
      delay_seconds: "2",
      lateness_limit_seconds: "90"
    };
    const [stage] = pipelineStages({ pipeline: [{ id: "storage", status: "healthy", datasets: [stock] }] }, now);
    expect(stage.rows[0]).toMatchObject({ latest: "09:30 UTC+8", expected: "09:30 UTC+8" });
    expect(stage.rows[0].delayTitle).toBe("09:31 UTC+8 收线，09:31:02 UTC+8 到达");
    expect(stage.rows[0].expectedTitle).toContain("09:31:00 UTC+8 收线");
  });
});

describe("当前告警的进程排行", () => {
  it("主机告警的详情里列出占用最高的进程，别的告警没有这一项", () => {
    const groups = alertGroups(
      {
        generated_at: String(now),
        alerts: [
          {
            id: "cpu",
            severity: "warning",
            title: "storage CPU",
            triggered_at: ms(at(10)),
            processes: [{ pid: 9, name: "moox-storage-primary", cpu_percent: 120, cpu_available: true, rss_bytes: "1048576" }]
          },
          { id: "web", severity: "critical", title: "控制台前端", triggered_at: ms(at(40)) }
        ]
      },
      now
    );
    const lines = groups.flatMap(group => group.lines);
    const fact = (key: string) => lines.find(line => line.key === key)?.facts.find(item => item.label === "占用最高的进程");
    expect(fact("cpu")?.value).toBe("moox-storage-primary（PID 9） CPU 120.0%、内存 1 MB");
    expect(fact("web")).toBeUndefined();
  });
});
