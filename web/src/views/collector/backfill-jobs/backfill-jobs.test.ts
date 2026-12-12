import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import {
  JOB_SEGMENTS,
  jobActive,
  jobDatasetText,
  jobKindText,
  jobRetryable,
  jobSegments,
  jobSourceInfo,
  jobSourceText,
  jobStatusInfo,
  jobSubjectText,
  normalizeSegment,
  quickRange
} from "./backfill-model";

describe("collector backfill helpers", () => {
  it("labels job states, kinds, sources and datasets", () => {
    expect(jobStatusInfo("failed").color).toBe("red");
    expect(jobStatusInfo(undefined).text).toBe("未知");
    expect(jobKindText("force")).toBe("整段重拉");
    expect(jobSourceText("manual")).toBe("手动");
    expect(jobSourceText("auto")).toBe("自动");
    expect(jobSourceText("seed")).toBe("历史补齐");
    expect(jobSourceText("close_refetch")).toBe("收市重取");
    expect(jobSourceText("catchup")).toBe("恢复追赶");
    expect(jobSourceInfo("catchup").color).toBe("cyan");
    expect(jobSourceText("funding_fix")).toBe("资金费更正");
    expect(jobSourceInfo("funding_fix").color).toBe("gold");
    expect(JOB_SEGMENTS).toContainEqual({ key: "funding_fix", label: "资金费更正" });
    expect(jobDatasetText({ dataset_id: "ds", dataset_name: "Binance 现货 K 线 1m" })).toBe("Binance 现货 K 线 1m");
    expect(jobDatasetText({ dataset_id: "ds" })).toBe("ds");
    expect(jobDatasetText({})).toBe("全部数据集");
    expect(normalizeSegment("auto")).toBe("auto");
    expect(normalizeSegment("seed")).toBe("seed");
    expect(normalizeSegment("close_refetch")).toBe("close_refetch");
    expect(normalizeSegment("catchup")).toBe("catchup");
    expect(normalizeSegment("funding_fix")).toBe("funding_fix");
    expect(normalizeSegment("x")).toBe("attention");
  });

  it("computes job segments and actions", () => {
    const job = { status: "failed", succeeded: 6, failed: 2, running: 1, queued: 1, cancelled: 0 };
    expect(jobSegments(job)).toEqual({ total: 10, done: 8, succeeded: 60, failed: 20, running: 10 });
    expect(jobSegments({})).toEqual({ total: 0, done: 0, succeeded: 0, failed: 0, running: 0 });
    expect(jobRetryable(job)).toBe(true);
    expect(jobRetryable({ status: "failed", failed: 0 })).toBe(false);
    expect(jobActive({ status: "queued" })).toBe(true);
    expect(jobActive({ status: "running" })).toBe(true);
    expect(jobActive(job)).toBe(false);
    expect(jobStatusInfo("queued").text).toBe("等待中");
    expect(jobStatusInfo("cancelled").text).toBe("已取消");
  });

  it("快捷范围是取整到分钟的两个时刻，和显示时区无关", () => {
    expect(quickRange(1, Date.parse("2026-10-15T12:34:56Z"))).toEqual([
      Date.parse("2026-10-15T11:34:00Z"),
      Date.parse("2026-10-15T12:34:00Z")
    ]);
  });

  it("formats detail subject text for funding_fix and other backfill sources", () => {
    // 作业本身带 subject_id 时优先直接展示
    expect(jobSubjectText({ source: "funding_fix", subject_id: "BTCUSDT" })).toBe("BTCUSDT");
    expect(jobSubjectText({ source: "manual", subject_id: "ETHUSDT" })).toBe("ETHUSDT");
    // 非 funding_fix 无 subject_id 时展示“全部”
    expect(jobSubjectText({ source: "manual" })).toBe("全部");
    expect(jobSubjectText({ source: "auto", subject_id: "" })).toBe("全部");
    // funding_fix 无 subject_id 且无分块（例如已全部成功，GetKlineBackfill 仅返回 failed_chunks）兜底“按更正合约”
    expect(jobSubjectText({ source: "funding_fix", succeeded: 3, failed: 0 }, [])).toBe("按更正合约");
    expect(jobSubjectText({ source: "funding_fix" })).toBe("按更正合约");
    // funding_fix 仅部分分块失败或超过 50 截断时，不能用局部失败分块冒充全量标的，兜底“按更正合约”
    expect(jobSubjectText({ source: "funding_fix", succeeded: 2, failed: 1 }, [{ subject_id: "SOLUSDT" }])).toBe("按更正合约");
    expect(
      jobSubjectText(
        { source: "funding_fix", failed: 60 },
        Array.from({ length: 50 }, (_, index) => ({ subject_id: `SYM${index}USDT` }))
      )
    ).toBe("按更正合约");
    // funding_fix 分块覆盖全部已知分块时去重列出（<= 3 个直接列出，> 3 个折叠）
    expect(jobSubjectText({ source: "funding_fix", failed: 1 }, [{ subject_id: "BTCUSDT" }])).toBe("BTCUSDT");
    expect(
      jobSubjectText({ source: "funding_fix", failed: 3 }, [
        { subject_id: "BTCUSDT" },
        { subject_id: "ETHUSDT" },
        { subject_id: "BTCUSDT" }
      ])
    ).toBe("BTCUSDT、ETHUSDT");
    expect(
      jobSubjectText({ source: "funding_fix", failed: 3 }, [
        { subject_id: "BTCUSDT" },
        { subject_id: "ETHUSDT" },
        { subject_id: "SOLUSDT" }
      ])
    ).toBe("BTCUSDT、ETHUSDT、SOLUSDT");
    expect(
      jobSubjectText({ source: "funding_fix", failed: 4 }, [
        { subject_id: "BTCUSDT" },
        { subject_id: "ETHUSDT" },
        { subject_id: "SOLUSDT" },
        { subject_id: "XRPUSDT" }
      ])
    ).toBe("BTCUSDT 等 4 个合约");
    // 未携带分块计数（total === 0）但传入完整分块列表时同样按规则展示；全空 subject_id 时兜底
    expect(
      jobSubjectText({ source: "funding_fix" }, [
        { subject_id: "BTCUSDT" },
        { subject_id: "ETHUSDT" },
        { subject_id: "SOLUSDT" },
        { subject_id: "DOGEUSDT" }
      ])
    ).toBe("BTCUSDT 等 4 个合约");
    expect(jobSubjectText({ source: "funding_fix", failed: 1 }, [{ subject_id: "  " }])).toBe("按更正合约");
  });
});

describe("collector backfill page", () => {
  const page = readFileSync(resolve(__dirname, "index.vue"), "utf8");
  const dialog = readFileSync(resolve(__dirname, "kline-range-dialog.vue"), "utf8");

  it("is a standalone tab like factor recalc: toolbar, dataset filter, segments and a job table", () => {
    expect(page).toContain('class="moox-page backfill-page"');
    expect(page).not.toContain("条补采作业");
    expect(page).toContain("<InfoTip");
    expect(page).toContain('placeholder="全部数据集"');
    expect(page).toContain('v-for="item in JOB_SEGMENTS"');
    expect(page).toContain("listKlineBackfills(space, filterOf(), page.value, pageSize)");
    expect(page).toContain('fixed="right"');
  });

  it("keeps filters and the opened job in the URL and polls while jobs run", () => {
    expect(page).toContain('tab: "backfills"');
    expect(page).toContain("route.query.job");
    expect(page).toContain("usePolling(");
  });

  it("retries failed chunks and shows dataset display names and funding_fix subject fallback", () => {
    expect(page).toContain("retryKlineBackfill(");
    expect(page).toContain("重试失败分块");
    expect(page).toContain("jobDatasetText(record)");
    expect(page).toContain("jobSubjectText(detail.job, detail.failed_chunks)");
    expect(page).not.toContain('detail.job.subject_id || "全部"');
  });

  it("按空间时区选范围，只检查缺口、补采提示走 skill", () => {
    expect(dialog).toContain("<ZonedRangePicker");
    expect(dialog).toContain(':zone="displayZone"');
    expect(dialog).toContain("moox skill");
    expect(dialog).not.toContain("submitKlineBackfill");
  });
});
