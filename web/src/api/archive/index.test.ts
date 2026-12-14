import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({ call: vi.fn(async () => ({})), reportError: vi.fn() }));
vi.mock("@/api/http", () => ({ call: mocks.call, reportError: mocks.reportError }));
import * as archive from "./index";

beforeEach(() => {
  mocks.call.mockReset().mockResolvedValue({});
  mocks.reportError.mockReset();
});

const lastCall = () => mocks.call.mock.calls.at(-1) as unknown as [string, string, Record<string, unknown>, unknown];

describe("归档接口封装", () => {
  it("服务名是 archive，方法名和请求体对得上，请求体里没有 space_id", async () => {
    const cases: [() => Promise<unknown>, string, Record<string, unknown>][] = [
      [() => archive.getArchiveOverview(), "GetArchiveOverview", {}],
      [() => archive.listArchiveTasks({ page: 1, size: 100 }), "ListArchiveTasks", { page: { page: 1, size: 100 } }],
      [() => archive.prepareArchiveTask("ds"), "PrepareArchiveTask", { dataset_id: "ds" }],
      [
        () => archive.prepareArchiveTask("ds", "binance-spot-1m"),
        "PrepareArchiveTask",
        { dataset_id: "ds", dir_name: "binance-spot-1m" }
      ],
      [
        () => archive.createArchiveTask({ dataset_id: "ds", backfill_from: "", disabled: false, dir_name: "" }),
        "CreateArchiveTask",
        { dataset_id: "ds", backfill_from: "", disabled: false, dir_name: "" }
      ],
      [
        () => archive.updateArchiveTask({ dataset_id: "ds", status: "disabled" }),
        "UpdateArchiveTask",
        { dataset_id: "ds", status: "disabled" }
      ],
      [() => archive.deleteArchiveTask("ds"), "DeleteArchiveTask", { dataset_id: "ds" }],
      [() => archive.clearArchiveUnrecoverable({ dataset_id: "ds" }), "ClearArchiveUnrecoverable", { dataset_id: "ds" }],
      [() => archive.runArchiveTaskNow("ds"), "RunArchiveTaskNow", { dataset_id: "ds" }],
      [
        () => archive.backfillArchiveRange({ dataset_id: "ds", range_start: "a", range_end: "b" }),
        "BackfillArchiveRange",
        { dataset_id: "ds", range_start: "a", range_end: "b" }
      ],
      [() => archive.cancelArchiveRun("r1"), "CancelArchiveRun", { run_id: "r1" }],
      [
        () => archive.listArchiveRuns({ dataset_id: "ds", status: "cancelled", page: { page: 1, size: 50 } }),
        "ListArchiveRuns",
        { dataset_id: "ds", status: "cancelled", page: { page: 1, size: 50 } }
      ],
      [
        () => archive.listArchivePartitions({ dataset_id: "ds", from_month: "2026-10", page: { page: 1, size: 50 } }),
        "ListArchivePartitions",
        { dataset_id: "ds", from_month: "2026-10", page: { page: 1, size: 50 } }
      ],
      [
        () => archive.getArchivePartition("ds", "2026-11-07"),
        "GetArchivePartition",
        { dataset_id: "ds", partition_key: "2026-11-07" }
      ]
    ];
    expect(cases).toHaveLength(14);
    for (const [run, method, body] of cases) {
      await run();
      const [service, called, req] = lastCall();
      expect(service).toBe("archive");
      expect(called).toBe(method);
      expect(req).toEqual(body);
      expect(req).not.toHaveProperty("space_id");
    }
  });

  it("失败只抛给调用方，不在接口封装里提示", async () => {
    const failure = new Error("任务已有排队中或运行中的运行");
    mocks.call.mockRejectedValueOnce(failure);
    await expect(archive.runArchiveTaskNow("ds")).rejects.toBe(failure);
    expect(mocks.reportError).not.toHaveBeenCalled();
  });

  it("listAllArchiveTasks 逐页翻完所有归档任务，不截断在单页", async () => {
    const page1 = Array.from({ length: 200 }, (_, i) => ({ dataset_id: `ds_${i}` }));
    const page2 = [{ dataset_id: "ds_200" }, { dataset_id: "ds_201" }];
    mocks.call
      .mockResolvedValueOnce({ tasks: page1, page_result: { page: 1, size: 200, total: 202, has_more: true } })
      .mockResolvedValueOnce({ tasks: page2, page_result: { page: 2, size: 200, total: 202, has_more: false } });

    const all = await archive.listAllArchiveTasks();
    expect(all).toHaveLength(202);
    expect(all[201].dataset_id).toBe("ds_201");
    expect(mocks.call).toHaveBeenNthCalledWith(1, "archive", "ListArchiveTasks", { page: { page: 1, size: 200 } });
    expect(mocks.call).toHaveBeenNthCalledWith(2, "archive", "ListArchiveTasks", { page: { page: 2, size: 200 } });
  });

  it("listAllArchiveTasks 在 has_more 缺省但 total 未读满时继续翻页", async () => {
    mocks.call
      .mockResolvedValueOnce({ tasks: [{ dataset_id: "ds_1" }], page_result: { total: 2 } })
      .mockResolvedValueOnce({ tasks: [{ dataset_id: "ds_2" }], page_result: { total: 2 } });

    const all = await archive.listAllArchiveTasks();
    expect(all.map(item => item.dataset_id)).toEqual(["ds_1", "ds_2"]);
    expect(mocks.call).toHaveBeenCalledTimes(2);
  });
});
