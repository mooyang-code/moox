import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import {
  cloudStateInfo,
  cronText,
  datasetFunctions,
  datasetLabel,
  datasetNameMap,
  executorText,
  streamPeriodText,
  filterFunctions,
  functionOptions,
  functionStateInfo,
  inspectionInfo,
  levelInfo,
  overallStatus,
  seedEtaText,
  seedPercent,
  seedRows,
  seedStatusText,
  seedSummary,
  seedSummaryText,
  statusSummary,
  unplannedDeleteCommand
} from "./runtime-status-model";

const functions = [
  {
    name: "moox-crypto-binance-spot-tokyo-000",
    region: "ap-tokyo",
    market: "binance-spot",
    datasets: ["ds_spot|1m"],
    state: "applied"
  },
  {
    name: "moox-crypto-binance-spot-tokyo-001",
    region: "ap-tokyo",
    market: "binance-spot",
    datasets: ["ds_spot|1m", "ds_spot|1h"],
    state: "pending"
  },
  {
    name: "moox-stockcn-eastmoney-equity-nanjing-000",
    region: "ap-nanjing",
    market: "eastmoney-equity",
    datasets: ["ds_a|1m"],
    state: "retiring"
  }
];

describe("collector runtime status helpers", () => {
  it("labels health levels and function states", () => {
    expect(levelInfo("error").text).toBe("异常");
    expect(levelInfo("warn").color).toBe("orangered");
    expect(levelInfo(undefined).text).toBe("正常");
    expect(functionStateInfo("pending").text).toBe("下发中");
    expect(functionStateInfo("custom").text).toBe("custom");
  });

  it("describes the auto inspection by where it has reached, with a duration only when it falls behind", () => {
    const now = Date.parse("2026-10-15T15:10:00Z");
    const until = "2026-10-15T15:06:00Z";
    expect(inspectionInfo({ inspected_until: until, inspect_lag_seconds: "120" }, "UTC", now)).toEqual({
      text: "已查至 15:06 UTC",
      color: "var(--color-text-3)"
    });
    expect(inspectionInfo({ inspected_until: until, inspect_lag_seconds: "2520" }, "UTC", now).text).toBe(
      "已查至 15:06 UTC · 落后 42 分钟"
    );
    expect(inspectionInfo({ inspected_until: until, inspect_lag_seconds: "2520" }, "UTC", now).color).toContain("warning");
    const stopped = inspectionInfo({ inspected_until: "2026-10-14T13:00:00Z", inspect_lag_seconds: "7200" }, "UTC", now);
    expect(stopped.text).toBe("已查至 10-14 13:00 UTC · 已停 2 小时");
    expect(stopped.color).toContain("danger");
    // A 股空间按 UTC+8：同一时刻已经是第二天
    expect(inspectionInfo({ inspected_until: "2026-10-15T16:30:00Z" }, "Asia/Shanghai", now).text).toBe(
      "已查至 10-16 00:30 UTC+8"
    );
    expect(inspectionInfo({ inspect_lag_seconds: "0" }, "UTC", now).text).toBe("尚未巡检");
  });

  it("translates cron expressions into Chinese and keeps the raw text when it cannot", () => {
    expect(cronText("0 * * * * * *")).toBe("每分钟");
    expect(cronText("0 */5 * * * * *")).toBe("每 5 分钟");
    expect(cronText("0 0 * * * * *")).toBe("每小时整点");
    expect(cronText("0 30 */2 * * * *")).toBe("每 2 小时第 30 分");
    expect(cronText("10 8 * * *")).toBe("每天 08:10");
    expect(cronText("0 30 9,13 * * 1-5")).toBe("工作日 09:30、13:30");
    expect(cronText("0 */5 9-15 * * 1-5 *")).toBe("工作日 9–15 点每 5 分钟");
    expect(cronText("0 0 3 1 * *")).toBe("每月 1 日 03:00");
    expect(cronText("0 0 3 * * 1,3")).toBe("每周一、三 03:00");
    expect(cronText("5 * * * * *")).toBe("每分钟（第 5 秒）");
    expect(cronText("0 0 0 1 1 * 2026")).toBe("0 0 0 1 1 * 2026");
    expect(cronText("")).toBe("-");
  });

  it("shows dataset display names and falls back to the id", () => {
    const names = datasetNameMap([
      { dataset_id: "ds_spot", frequency: "1m", dataset_name: "Binance 现货 K 线 1m" },
      { dataset_id: "ds_a", frequency: "1m" }
    ]);
    expect(datasetLabel(names, "ds_spot|1m")).toBe("Binance 现货 K 线 1m");
    expect(datasetLabel(names, "ds_spot")).toBe("Binance 现货 K 线 1m");
    expect(datasetLabel(names, "ds_a|1m")).toBe("ds_a|1m");
  });

  it("summarizes status and filters functions by name, dataset and display name", () => {
    const summary = statusSummary({
      functions,
      datasets: [
        { dataset_id: "ds_spot", frequency: "1m", subject_count: 120, gap_bars_24h: 21, gap_subjects_24h: 3 },
        { dataset_id: "ds_a", frequency: "1m", subject_count: 198, gap_bars_24h: 12, gap_subjects_24h: 2 }
      ]
    });
    expect(summary).toEqual({
      functions: 3,
      pendingFunctions: 1,
      retiringFunctions: 1,
      datasets: 2,
      subjects: 318,
      gapBars: 33,
      gapSubjects: 5
    });

    const base = { keyword: "", region: "", market: "", abnormalOnly: false };
    expect(filterFunctions(functions, { ...base, keyword: "DS_SPOT|1H" }).map(item => item.name)).toEqual([
      "moox-crypto-binance-spot-tokyo-001"
    ]);
    const names = datasetNameMap([{ dataset_id: "ds_a", frequency: "1m", dataset_name: "A 股 K 线 1m" }]);
    expect(filterFunctions(functions, { ...base, keyword: "A 股" }, names)).toHaveLength(1);
    expect(filterFunctions(functions, { ...base, region: "ap-nanjing" })).toHaveLength(1);
    expect(filterFunctions(functions, { ...base, abnormalOnly: true })).toHaveLength(2);
    expect(functionOptions(functions, "region")).toEqual(["ap-nanjing", "ap-tokyo"]);
    expect(datasetFunctions(functions, { dataset_id: "ds_spot", frequency: "1m" })).toHaveLength(2);
  });
});

describe("collector function detail dialog", () => {
  const dialog = readFileSync(resolve(__dirname, "function-detail-dialog.vue"), "utf8");

  it("lists subjects per dataset with a search box and copyable name", () => {
    expect(dialog).toContain("dataset_subjects");
    expect(dialog).toContain('placeholder="搜索标的"');
    expect(dialog).toContain("datasetLabel(props.datasetNames");
    expect(dialog).toContain("navigator.clipboard.writeText");
  });
});

describe("collector runtime status page", () => {
  const page = readFileSync(resolve(__dirname, "runtime-status.vue"), "utf8");

  it("leads with the overall verdict, dataset health and the function list", () => {
    expect(page).toContain("getCollectorStatus(spaceId)");
    expect(page.indexOf('class="status-card"')).toBeLessThan(page.indexOf("<h3>数据集健康</h3>"));
    expect(page.indexOf("<h3>数据集健康</h3>")).toBeLessThan(page.indexOf('class="function-section"'));
    expect(page).toContain(':events="SUBJECT_CHANGE_EVENTS"');
    expect(page).not.toContain("a-tab-pane");
    expect(page).not.toContain("hash");
  });

  it("还没读到过数据时指标写 —，表格不显示空状态", () => {
    expect(page).toContain('{{ loaded ? summary.functions : "—" }}');
    expect(page).toContain('{{ emptyText("还没有正在采集的数据集") }}');
    expect(page).not.toMatch(/<div class="empty-text">[^{<]+<\/div>/);
  });

  it("WS 区的心跳和最近消息按空间时区显示（后端给的是 RFC3339Nano）", () => {
    expect(page).toContain("心跳 {{ formatInstant(status.stream.heartbeat_at, displayZone) }}");
    expect(page).toContain("{{ formatInstant(record.last_message_at, displayZone) }}");
    expect(page).not.toContain('data-index="last_message_at"');
  });

  it("names the column 自动巡检 and explains it is not data latency", () => {
    expect(page).not.toContain("检查滞后");
    expect(page).toContain("自动巡检");
    expect(page).toContain("INSPECTION_TIP");
  });

  it("shows dataset display names instead of ids", () => {
    expect(page).toContain("record.dataset_name");
    expect(page).toContain("datasetLabel(datasetNames, item)");
  });

  it("keeps the function filters on one row and fits single-line rows per page without any table scrolling", () => {
    const toolbar = page.slice(
      page.indexOf('<div class="pane-toolbar">'),
      page.indexOf("</div>", page.indexOf('<div class="pane-toolbar">'))
    );
    for (const marker of ["函数", "搜索函数名或数据集", "全部地域", "全部市场", "只看异常"]) expect(toolbar).toContain(marker);
    expect(page).toMatch(/\.pane-toolbar\s*\{[^}]*display:\s*flex;[^}]*flex-wrap:\s*wrap;/);
    expect(page).toContain(':pagination="functionPagination"');
    expect(page).not.toContain(":scroll=");
    expect(page).toContain('size="mini"');
    expect(page).toContain("new ResizeObserver(");
    expect(page).toContain("const MIN_FUNCTION_ROWS = 8;");
    expect(page).toMatch(/\.single-line\s*\{[^}]*white-space:\s*nowrap;/);
    expect(page).toContain("watch(functionFilters, () => (functionPage.value = 1), { deep: true })");
  });

  it("opens the function detail dialog from a widened name column", () => {
    expect(page).toContain('@click="openFunction(record)"');
    expect(page).toContain("<FunctionDetailDialog");
    expect(page).toContain("cronText(record.cron)");
    expect(page).toMatch(/title="函数"[^>]*:width="330"|:width="330"[^>]*title="函数"/);
  });

  it("offers the dataset actions and opens the backfill tab for new jobs", () => {
    expect(page).not.toContain("confirmHistoryGaps(");
    expect(page).not.toContain("历史缺口");
    expect(page).toContain("clearSourceAbsences(");
    expect(page).toContain("清除并重新检查");
    expect(page).toContain('tab: "backfills"');
  });

  it("函数区上方只有代码包一个入口：云配置在 moox.toml 里，页面不改", () => {
    const toolbarStart = page.indexOf('<div class="pane-toolbar">');
    const toolbar = page.slice(toolbarStart, page.indexOf("</div>", toolbarStart));
    expect(toolbar).toContain('@click="packageVisible = true">代码包</a-button>');
    expect(page).toContain('<FunctionPackageManage v-model="packageVisible" />');
  });

  it("函数表有云上状态列；计划外的函数单列一组，没有时不显示", () => {
    expect(page).toContain("cloudStateInfo(record).text");
    expect(page).toContain('<section v-if="unplannedFunctions.length" class="unplanned-section">');
    expect(page).toContain("<h3>计划外的函数</h3>");
    expect(page).toContain("定时器已停，不会自动删除");
    for (const title of ['title="函数名"', 'title="地域"', 'title="命名空间"', 'title="删除命令"']) expect(page).toContain(title);
    expect(page).toContain("command: unplannedDeleteCommand(selectedSpaceId.value");
    // 页面不实时读腾讯云：只用 GetCollectorStatus 里的读回结果
    expect(page).not.toContain("ListCloudFunctions");
  });
});

describe("云上状态", () => {
  const read = { executor: "scf", cloud_read_at: "1794704400000", cloud_exists: true };

  it("只对 scf 函数：推送与本地执行端写“—”", () => {
    expect(cloudStateInfo({ ...read, executor: "stream" })).toEqual({ text: "—", tone: "muted" });
    expect(cloudStateInfo({ ...read, executor: "local" })).toEqual({ text: "—", tone: "muted" });
  });

  it("还没读回写“未读回”，不当成异常", () => {
    expect(cloudStateInfo({ executor: "scf" })).toEqual({ text: "未读回", tone: "muted" });
    expect(cloudStateInfo({ executor: "scf", cloud_read_at: "0" })).toEqual({ text: "未读回", tone: "muted" });
  });

  it("读回了但云上没有写“不存在”", () => {
    expect(cloudStateInfo({ executor: "scf", cloud_read_at: read.cloud_read_at })).toEqual({ text: "不存在", tone: "warn" });
  });

  it("定时器、代码包分别写出不一致的那一项，两项都不一致时都写", () => {
    expect(cloudStateInfo({ ...read, cloud_package_latest: true })).toEqual({ text: "定时器不一致", tone: "warn" });
    expect(cloudStateInfo({ ...read, cloud_timer_matches: true })).toEqual({ text: "代码包落后", tone: "warn" });
    expect(cloudStateInfo(read)).toEqual({ text: "定时器不一致、代码包落后", tone: "warn" });
  });

  it("都一致写“一致”", () => {
    expect(cloudStateInfo({ ...read, cloud_timer_matches: true, cloud_package_latest: true })).toEqual({
      text: "一致",
      tone: "ok"
    });
  });

  it("计划外函数的删除命令可以直接复制执行，带命名空间与地域，不连同在用的同名函数一起删", () => {
    expect(
      unplannedDeleteCommand("crypto", {
        name: "moox-crypto-binance-spot-tokyo-009",
        namespace: "moox-crypto-plan-2",
        region: "ap-tokyo"
      })
    ).toBe(
      "moox-cli collector function delete --space-id crypto --name moox-crypto-binance-spot-tokyo-009 --namespace moox-crypto-plan-2 --region ap-tokyo"
    );
  });
});

describe("WS 推送执行端", () => {
  it("推送与本地执行端显示类型，SCF 函数显示地域", () => {
    expect(executorText({ executor: "stream", region: "" })).toBe("WS 推送");
    expect(executorText({ executor: "local" })).toBe("本地执行端");
    expect(executorText({ executor: "scf", region: "ap-tokyo" })).toBe("ap-tokyo");
    expect(executorText({ region: "ap-tokyo" })).toBe("ap-tokyo");
  });
  it("周期统计显示到达、缺失与写入完成", () => {
    expect(
      streamPeriodText({ arrived: 510, expected: 511, missing: 1, suspected: 1, commit_done_ms: "420", committed: true })
    ).toEqual({
      arrived: "510/511",
      missing: "缺 1（疑似下架 1）",
      done: "0.42 秒"
    });
    expect(streamPeriodText({ arrived: 0, expected: 2, missing: 2 }).done).toBe("零到达");
  });
});

describe("运行状态的顶部结论", () => {
  it("还没读到时显示读取中，不说正常", () => {
    const result = overallStatus({ status: {}, loaded: false, error: "" });
    expect(result.info.text).toBe("读取中");
    expect(result.healthy).toBe(false);
  });

  it("首次读取失败时显示无法读取和原因，不说正常", () => {
    const result = overallStatus({ status: {}, loaded: false, error: "网络错误" });
    expect(result.level).toBe("error");
    expect(result.info.text).toBe("无法读取运行状态");
    expect(result.reasons).toEqual(["网络错误"]);
    expect(result.healthy).toBe(false);
  });

  it("读到了且没有问题时才算正常", () => {
    expect(overallStatus({ status: { level: "ok" }, loaded: true, error: "" }).healthy).toBe(true);
    expect(overallStatus({ status: { level: "warn", reasons: ["慢"] }, loaded: true, error: "" }).healthy).toBe(false);
  });
});

describe("历史补齐", () => {
  it("状态、进度与预计剩余的文字", () => {
    expect(seedStatusText("running")).toBe("补齐中");
    expect(seedStatusText("done")).toBe("已完成");
    expect(seedStatusText("skipped")).toBe("已手动放行");
    expect(seedStatusText("failed")).toBe("补齐失败，已放行");
    expect(seedEtaText(0)).toBe("估算中");
    expect(seedEtaText(undefined)).toBe("估算中");
    expect(seedEtaText(20)).toBe("约 1 分钟");
    expect(seedEtaText(1800)).toBe("约 30 分钟");
    // 先取整到分钟，不出现“约 2 分 13 秒”这种过细的估计
    expect(seedEtaText(133)).toBe("约 2 分钟");
    expect(seedEtaText("5400")).toBe("约 1 小时 30 分");
    expect(seedPercent({ done_chunks: 1, total_chunks: 3 })).toBe(33);
    expect(seedPercent({ done_chunks: 0, total_chunks: 0 })).toBe(0);
  });

  it("行保持后端顺序，用展示名，预计剩余只给补齐中的", () => {
    const names = datasetNameMap([{ dataset_id: "ds_a", frequency: "1m", dataset_name: "现货分钟K线" }]);
    const rows = seedRows(
      [
        {
          dataset_id: "ds_a",
          frequency: "1m",
          status: "running",
          done_chunks: 5,
          total_chunks: 20,
          failed_chunks: 2,
          eta_seconds: "600",
          target_from: "2026-01-01T00:00:00Z"
        },
        { dataset_id: "ds_b", frequency: "1h", status: "done", done_chunks: 4, total_chunks: 4, eta_seconds: "0" }
      ],
      names
    );
    expect(rows.map(row => row.name)).toEqual(["现货分钟K线", "ds_b"]);
    expect(rows[0]).toMatchObject({ progressText: "5/20（25%）", etaText: "约 10 分钟", failedChunks: 2, statusText: "补齐中" });
    expect(rows[1]).toMatchObject({ etaText: "", failedChunks: 0, statusText: "已完成", progressText: "4/4（100%）" });
    expect(seedRows(undefined, names)).toEqual([]);
  });
});

describe("seedSummary", () => {
  it("没有补齐中或后台补齐的数据集时不显示", () => {
    expect(seedSummary(undefined)).toBeUndefined();
    expect(seedSummary([{ status: "done", done_chunks: 3, total_chunks: 3 }, { status: "skipped" }])).toBeUndefined();
  });

  it("有数据集还在等时只汇总它们，进度按放行段", () => {
    const summary = seedSummary([
      {
        status: "running",
        release_done_chunks: 1,
        release_total_chunks: 4,
        done_chunks: 1,
        total_chunks: 40,
        eta_seconds: "7200"
      },
      { status: "running", release_done_chunks: 3, release_total_chunks: 4, eta_seconds: "60" },
      { status: "backfilling", done_chunks: 9, total_chunks: 10 }
    ]);
    expect(summary?.stage).toBe("waiting");
    expect(seedSummaryText(summary!)).toBe("2 个数据集 · 近期历史已完成 50% · 预计剩余约 2 小时");
  });

  it("都已可用时汇总后台补齐进度", () => {
    const summary = seedSummary([{ status: "backfilling", done_chunks: 1, total_chunks: 4, eta_seconds: "0" }]);
    expect(summary?.stage).toBe("backfilling");
    expect(seedSummaryText(summary!)).toBe("1 个数据集 · 已完成 25% · 预计剩余估算中");
  });
});
