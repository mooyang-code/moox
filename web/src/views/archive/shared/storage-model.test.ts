import { describe, expect, it } from "vitest";
import type { ArchiveRemoteState } from "@/api/archive";
import {
  archiveQueryFor,
  dirNameError,
  dirNameOwner,
  diskStatus,
  downloadBlockedReason,
  parseArchiveQuery,
  partitionPathPreview,
  recentCellText
} from "./archive-model";

const GiB = 1024 ** 3;

describe("分区下载按钮", () => {
  it("远端已校验或本地已导出可下载，未知状态与未就绪给出原因", () => {
    expect(downloadBlockedReason({ remote_state: "verified" })).toBe("");
    expect(downloadBlockedReason({ remote_state: "pending" })).toBe("远端副本还没有上传或校验");
    expect(downloadBlockedReason({ remote_state: "pending", remote_key: "k" })).toBe("远端只有旧版本，当前版本还没有上传或校验");
    expect(downloadBlockedReason({ remote_state: "failed", remote_error: "超时" })).toBe("远端副本上传失败：超时");
    expect(downloadBlockedReason({ remote_state: "none" })).toBe("分区还没有导出文件");
    expect(downloadBlockedReason({ remote_state: "off", file_path: "crypto/collect/x/2026/20261107.csv.gz" })).toBe("");
    expect(downloadBlockedReason({ remote_state: "off", file_path: "" })).toBe("分区还没有导出文件");
    expect(downloadBlockedReason({ remote_state: "off" })).toBe("分区还没有导出文件");
    expect(downloadBlockedReason({ file_path: "crypto/collect/x/2026/20261107.csv.gz" })).toBe("");
    expect(
      downloadBlockedReason({
        remote_state: "" as ArchiveRemoteState,
        file_path: "crypto/collect/x/2026/20261107.csv.gz"
      })
    ).toBe("");
    expect(
      downloadBlockedReason({
        remote_state: "unexpected" as ArchiveRemoteState,
        file_path: "crypto/collect/x/2026/20261107.csv.gz"
      })
    ).toBe("当前状态不可下载");
  });
});

describe("磁盘", () => {
  it("已用 / 总量、可用；差额是 root 保留空间", () => {
    const disk = diskStatus({
      disk_total_bytes: String(100 * GiB),
      disk_used_bytes: String(30 * GiB),
      disk_free_bytes: String(65 * GiB),
      min_free_bytes: String(5 * GiB)
    });
    expect(disk?.text).toBe("已用 30 GB / 共 100 GB，可用 65 GB");
    expect(disk?.insufficient).toBe(false);
    expect(disk?.title).toContain("比总量少 5 GB，是文件系统给 root 的保留空间");
  });

  it("暂停领取以 worker 自报为准", () => {
    const low = {
      disk_total_bytes: String(100 * GiB),
      disk_used_bytes: String(96 * GiB),
      disk_free_bytes: String(4 * GiB),
      min_free_bytes: String(5 * GiB)
    };
    const paused = diskStatus({ ...low, claim_paused: true });
    expect(paused?.insufficient).toBe(true);
    expect(paused?.warning).toBe("磁盘空间不足（可用低于下限 5 GB），已暂停领取新运行");
    // 可用低于下限但 worker 没报暂停：页面不自己推算
    expect(diskStatus(low)?.insufficient).toBe(false);
    expect(diskStatus(low)?.warning).toBe("");
  });

  it("下限没上报时提示不带数值；总量为 0 时不显示", () => {
    expect(diskStatus({ disk_total_bytes: "100", disk_free_bytes: "0" })?.insufficient).toBe(false);
    expect(diskStatus({ disk_total_bytes: "100", disk_free_bytes: "0", claim_paused: true })?.warning).toBe(
      "磁盘空间不足（可用低于下限），已暂停领取新运行"
    );
    expect(diskStatus({ disk_total_bytes: "0" })).toBeNull();
    expect(diskStatus(undefined)).toBeNull();
  });
});

describe("目录名", () => {
  it.each([
    ["binance-spot-1m", ""],
    ["", "请填写目录名"],
    ["a".repeat(65), "目录名最长 64 个字符"],
    ["Binance", "只能用小写字母、数字和单个连字符，不能以连字符开头或结尾"],
    ["a--b", "只能用小写字母、数字和单个连字符，不能以连字符开头或结尾"],
    ["-a", "只能用小写字母、数字和单个连字符，不能以连字符开头或结尾"],
    ["a_b", "只能用小写字母、数字和单个连字符，不能以连字符开头或结尾"]
  ])("%s", (name, error) => {
    expect(dirNameError(name)).toBe(error);
  });

  it("路径预览和 worker 的 RelPath 一致：日分区文件名是年月日，月分区是年月", () => {
    expect(partitionPathPreview("crypto", "collect", "binance-spot-kline-1m", "day")).toBe(
      "crypto/collect/binance-spot-kline-1m/<yyyy>/<yyyymmdd>.csv.gz"
    );
    expect(partitionPathPreview("crypto", "factor", "x-1d", "month")).toBe("crypto/factor/x-1d/<yyyy>/<yyyymm>.csv.gz");
    expect(partitionPathPreview("crypto", "", "", "day")).toBe("crypto/<用途>/<目录名>/<yyyy>/<yyyymmdd>.csv.gz");
    // 有归档根目录时写成绝对路径
    expect(partitionPathPreview("crypto", "collect", "a-1m", "day", "/data/moox/archive/")).toBe(
      "/data/moox/archive/crypto/collect/a-1m/<yyyy>/<yyyymmdd>.csv.gz"
    );
  });

  it("占用目录名的任务按用途与目录名找", () => {
    const tasks = [
      { dataset_id: "a", purpose: "collect", dir_name: "x-1m" },
      { dataset_id: "b", purpose: "factor", dir_name: "x-1m" }
    ];
    expect(dirNameOwner(tasks, "factor", "x-1m")?.dataset_id).toBe("b");
    expect(dirNameOwner(tasks, "collect", "y-1m")).toBeUndefined();
  });
});

describe("最新数据", () => {
  it("缺失值和空字符串分开显示，时间按空间时区", () => {
    expect(recentCellText(null, { name: "close", type: "double" }, "1m", "UTC")).toBe("—");
    expect(recentCellText("", { name: "tag", type: "string" }, "1m", "UTC")).toBe('""');
    expect(recentCellText("1.5", { name: "close", type: "double" }, "1m", "UTC")).toBe("1.5");
    const time = { name: "data_time", type: "time" };
    expect(recentCellText("2026-11-07T04:40:00Z", time, "1m", "Asia/Shanghai")).toBe("2026-11-07 12:40:00 UTC+8");
    // 日线的行键只表示日期，不换算成当地时间
    expect(recentCellText("2026-11-07T00:00:00Z", time, "1d", "America/New_York")).toBe("2026-11-07");
  });

  it("页签和标的进 URL", () => {
    const query = parseArchiveQuery({ task: "ds", tab: "recent", subject: "BTC-USDT" });
    expect(query).toMatchObject({ tab: "recent", subject: "BTC-USDT" });
    expect(archiveQueryFor(query)).toEqual({ task: "ds", tab: "recent", subject: "BTC-USDT" });
    // 其他页签不写标的
    expect(archiveQueryFor({ ...query, tab: "runs" })).toEqual({ task: "ds" });
  });
});
