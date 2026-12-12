import { describe, expect, it } from "vitest";
import {
  composeTargetBar,
  defaultResampleRange,
  filterResampleFrequencyHints,
  isActiveResampleJob,
  newResampleRequestId,
  parseSubjectInput,
  resampleEarliestNotice,
  resampleJobOriginLabel,
  resampleJobProgress,
  resampleJobStatusLabel,
  resampleOffsetError,
  sourceCandidateReason,
  validateResampleRange
} from "./resample-jobs";

describe("resample jobs", () => {
  it("labels statuses and origins", () => {
    expect(resampleJobStatusLabel("running")).toBe("运行中");
    expect(resampleJobStatusLabel("cancelled")).toBe("已取消");
    expect(resampleJobStatusLabel("")).toBe("-");
    expect(resampleJobOriginLabel("source_backfill")).toBe("补采触发");
    expect(resampleJobOriginLabel("manual")).toBe("手动");
    expect(isActiveResampleJob("running")).toBe(true);
    expect(isActiveResampleJob("queued")).toBe(true);
    expect(isActiveResampleJob("succeeded")).toBe(false);
  });

  it("computes progress from done and total buckets", () => {
    expect(resampleJobProgress({ status: "queued", total_buckets: 0, done_buckets: 0 })).toBe(0);
    expect(resampleJobProgress({ status: "running", total_buckets: 96, done_buckets: 48 })).toBe(50);
    expect(resampleJobProgress({ status: "running", total_buckets: 3, done_buckets: 1 })).toBe(33);
    expect(resampleJobProgress({ status: "running", total_buckets: 2, done_buckets: 5 })).toBe(100);
    expect(resampleJobProgress({ status: "succeeded", total_buckets: 96, done_buckets: 10 })).toBe(100);
  });

  it("greys out source tasks whose frequency cannot build the target (including minute offsets)", () => {
    expect(sourceCandidateReason("5m", "45m")).toBe("");
    expect(sourceCandidateReason("30m", "45m")).toContain("不是源周期 30m 的整数倍");
    expect(sourceCandidateReason("1h", "1h")).toContain("必须长于");
    expect(sourceCandidateReason("1h", "15m")).toContain("必须长于");
    expect(sourceCandidateReason("1w", "1d")).toContain("不是 1m～1d 的固定周期");
    expect(sourceCandidateReason("5m", "")).toBe("");
    expect(sourceCandidateReason("5m", "7m")).toBe("");
    // 偏移同余规则：(targetOffset - sourceOffset) % sourcePeriod == 0
    expect(sourceCandidateReason("15m", "1h@15m")).toBe("");
    expect(sourceCandidateReason("5m", "1h@15m")).toBe("");
    expect(sourceCandidateReason("30m", "1h@15m")).toContain("偏移 15 分不是源周期 30m 的整数倍");
    expect(sourceCandidateReason("1h@15m", "4h@15m")).toBe("");
    expect(sourceCandidateReason("1h@15m", "4h@75m")).toBe("");
    expect(sourceCandidateReason("1h", "4h@15m")).toContain("偏移 15 分不是源周期 1h 的整数倍");
    expect(sourceCandidateReason("1h@15m", "4h")).toContain("目标偏移 0 分与源偏移 15 分之差不是源周期 1h 的整数倍");
    expect(sourceCandidateReason("1h@15m", "1d")).toContain("目标偏移 0 分与源偏移 15 分之差不是源周期 1h 的整数倍");
    expect(sourceCandidateReason("1h@15m", "1h@15m")).toContain("必须长于");
  });

  it("composes canonical bar frequencies from base frequency and offset minutes", () => {
    expect(composeTargetBar("1h", 15)).toBe("1h@15m");
    expect(composeTargetBar("1H", 15)).toBe("1h@15m");
    expect(composeTargetBar("60m", 15)).toBe("1h@15m");
    expect(composeTargetBar("4h", 120)).toBe("4h@2h");
    expect(composeTargetBar("4h", 90)).toBe("4h@90m");
    expect(composeTargetBar("1h", 0)).toBe("1h");
    expect(composeTargetBar("1h", undefined)).toBe("1h");
    expect(composeTargetBar("1H@15m", 0)).toBe("1h@15m");
    expect(composeTargetBar("1h@0m", 0)).toBe("1h");
    expect(composeTargetBar("", 15)).toBe("");
  });

  it("validates offset rules immediately against target period, source period and market alignment", () => {
    // 合法组合
    expect(
      resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 15, sourceFrequency: "15m", alignment: "epoch_utc" })
    ).toBe("");
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 15, sourceFrequency: "5m", alignment: "epoch_utc" })).toBe(
      ""
    );
    expect(
      resampleOffsetError({ targetFrequency: "4h", offsetMinutes: 15, sourceFrequency: "1h@15m", alignment: "epoch_utc" })
    ).toBe("");
    expect(
      resampleOffsetError({ targetFrequency: "4h", offsetMinutes: 75, sourceFrequency: "1h@15m", alignment: "epoch_utc" })
    ).toBe("");
    expect(
      resampleOffsetError({ targetFrequency: "4h", offsetMinutes: 120, sourceFrequency: "1h", alignment: "epoch_utc" })
    ).toBe("");
    // 刚选中偏移源、尚未填目标频率时不提前报错
    expect(
      resampleOffsetError({ targetFrequency: "", offsetMinutes: 0, sourceFrequency: "1h@15m", alignment: "epoch_utc" })
    ).toBe("");
    // 交易时段市场：偏移 0 允许，非零拒绝
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 0, sourceFrequency: "5m", alignment: "session" })).toBe(
      ""
    );
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 15, sourceFrequency: "5m", alignment: "session" })).toBe(
      "交易时段市场不支持 K 线偏移"
    );
    // 偏移不小于目标周期 / 1d 不支持偏移
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 60, sourceFrequency: "5m" })).toContain(
      "必须小于目标周期"
    );
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 75, sourceFrequency: "5m" })).toContain(
      "必须小于目标周期"
    );
    expect(resampleOffsetError({ targetFrequency: "1d", offsetMinutes: 15, sourceFrequency: "5m" })).toContain("不支持 K 线偏移");
    // 非源周期整数倍 / 偏移源同余不满足
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 15, sourceFrequency: "30m" })).toBe(
      "偏移 15 分不是源周期 30m 的整数倍"
    );
    expect(resampleOffsetError({ targetFrequency: "4h", offsetMinutes: 15, sourceFrequency: "1h" })).toBe(
      "偏移 15 分不是源周期 1h 的整数倍"
    );
    expect(resampleOffsetError({ targetFrequency: "4h", offsetMinutes: 0, sourceFrequency: "1h@15m" })).toBe(
      "目标偏移 0 分与源偏移 15 分之差不是源周期 1h 的整数倍"
    );
    // 负数或非整数偏移、重复填偏移
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: -5, sourceFrequency: "5m" })).toContain("非负整数");
    expect(resampleOffsetError({ targetFrequency: "1h", offsetMinutes: 1.5, sourceFrequency: "5m" })).toContain("非负整数");
    expect(resampleOffsetError({ targetFrequency: "1h@15m", offsetMinutes: 15, sourceFrequency: "15m" })).toContain("保持为 0");
    // 不含 @ 但基础周期本身格式不合法（如 7m、50m、45M）
    expect(resampleOffsetError({ targetFrequency: "7m", offsetMinutes: 15, sourceFrequency: "5m" })).toContain(
      "目标基础周期 7m 格式无效"
    );
    expect(resampleOffsetError({ targetFrequency: "7m", offsetMinutes: 0, sourceFrequency: "5m" })).toContain(
      "目标基础周期 7m 格式无效"
    );
    expect(resampleOffsetError({ targetFrequency: "45M", offsetMinutes: 15, sourceFrequency: "15m" })).toContain(
      "目标基础周期 45M 格式无效"
    );
  });

  it("filters preview frequency hints with offset awareness and formats earliest resample notice", () => {
    expect(filterResampleFrequencyHints("15m", ["5m", "15m", "30m", "1h", "4h", "1d"])).toEqual(["30m", "1h", "4h", "1d"]);
    expect(filterResampleFrequencyHints("1h@15m", ["1h@15m", "2h@15m", "4h@15m", "4h", "1d"])).toEqual(["2h@15m", "4h@15m"]);
    expect(resampleEarliestNotice(undefined, "UTC")).toBe("");
    expect(resampleEarliestNotice("0", "UTC")).toBe("");
    expect(resampleEarliestNotice(String(Date.parse("2026-08-30T00:15:00Z")), "UTC")).toBe(
      "受源数据集保留期限制，目标最早只能合成到 2026-08-30 00:15 UTC"
    );
  });

  it("validates the submit range", () => {
    expect(validateResampleRange([1, 2])).toBe("");
    expect(validateResampleRange([2, 1])).toContain("晚于");
    expect(validateResampleRange(null)).toContain("起止时间");
  });

  it("默认范围是最近三天，按空间时区的零点对齐", () => {
    const now = Date.parse("2026-10-22T10:20:00Z");
    expect(defaultResampleRange("UTC", now)).toEqual([Date.parse("2026-10-19T00:00:00Z"), Date.parse("2026-10-22T00:00:00Z")]);
    // A 股空间：北京时间 10-22 零点是 UTC 10-21 16:00
    expect(defaultResampleRange("Asia/Shanghai", now)).toEqual([
      Date.parse("2026-10-18T16:00:00Z"),
      Date.parse("2026-10-21T16:00:00Z")
    ]);
  });

  it("parses subject lists and generates distinct request ids", () => {
    expect(parseSubjectInput("BTC, ETH  SOL\nBTC")).toEqual(["BTC", "ETH", "SOL"]);
    expect(parseSubjectInput("")).toEqual([]);
    expect(newResampleRequestId()).toMatch(/^ui-[0-9a-f]{16}$/);
    expect(newResampleRequestId()).not.toBe(newResampleRequestId());
  });
});
