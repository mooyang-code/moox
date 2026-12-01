import fs from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import type { RecalcJob } from "@/api/factor/types";
import { jobDisplay, progressPercent, segmentStatuses } from "./recalc-model";

const job = (patch: Partial<RecalcJob> = {}): RecalcJob => ({
  job_id: "job-1",
  task_id: "task_a",
  members: ["Bias"],
  subjects: [],
  start_time: "2026-10-01T00:00:00Z",
  end_time: "2026-10-03T00:00:00Z",
  status: "running",
  progress_time: "2026-10-02T00:00:00Z",
  error: "",
  created_at: "",
  updated_at: "",
  ...patch
});

describe("recalc model", () => {
  it("status segment filters (all / running / succeeded / failed+cancelled)", () => {
    expect(segmentStatuses("all")).toBeUndefined();
    expect(segmentStatuses("running")).toEqual(["queued", "running"]);
    expect(segmentStatuses("succeeded")).toEqual(["succeeded"]);
    expect(segmentStatuses("failed")).toEqual(["failed", "cancelled"]);
  });

  it("degraded note renders as 部分降级 not error", () => {
    const degraded = jobDisplay(job({ status: "succeeded", error: "degraded: 3 chunks skipped" }));
    expect(degraded).toMatchObject({ degraded: true, degradedText: "3 chunks skipped", errorText: "" });
    expect(degraded.statusLabel).toBe("已完成");
    const failed = jobDisplay(job({ status: "failed", error: "storage read timeout" }));
    expect(failed).toMatchObject({ degraded: false, errorText: "storage read timeout" });
    expect(jobDisplay(job({ status: "succeeded" }))).toMatchObject({ degraded: false, errorText: "" });
  });

  it("progress percent from progress_time within range", () => {
    expect(progressPercent(job())).toBe(50);
    expect(progressPercent(job({ status: "succeeded" }))).toBe(100);
    expect(progressPercent(job({ progress_time: "" }))).toBe(0);
  });
});

describe("recalc page contract", () => {
  const page = fs.readFileSync(path.resolve(__dirname, "index.vue"), "utf8");

  it("recalc tab has no explanation row, uses info-tip", () => {
    expect(page).toContain("InfoTip");
    expect(page).not.toContain("recalc-tip");
    expect(page).not.toContain('<a-alert type="info"');
  });

  it("uses listRecalcJobs and cancelRecalcJob, not getRecalcJob", () => {
    expect(page).toContain("listRecalcJobs");
    expect(page).toContain("cancelRecalcJob");
    expect(page).not.toContain("getRecalcJob");
  });

  it("uses splitJobNote semantics for degraded jobs", () => {
    expect(page).toContain("部分降级");
  });
});
