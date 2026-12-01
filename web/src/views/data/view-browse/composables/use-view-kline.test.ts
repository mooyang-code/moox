import { ref } from "vue";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Row } from "@/api/storage/types";

const mocks = vi.hoisted(() => ({
  queryTimeSeriesRows: vi.fn(),
  messageWarning: vi.fn(),
  messageError: vi.fn()
}));

vi.mock("@/api/storage/view", () => ({
  queryTimeSeriesRows: mocks.queryTimeSeriesRows
}));
vi.mock("@arco-design/web-vue", () => ({
  Message: { warning: mocks.messageWarning, error: mocks.messageError }
}));

import { useViewKline } from "./use-view-kline";
import type { ViewFilterState } from "../view-browse-utils";

function makeKlineRow(day: number, subjectId = "600000.XSHG", seriesTag = ""): Row {
  const iso = new Date(Date.UTC(2026, 0, day, 7, 0, 0)).toISOString();
  return {
    key: {
      space_id: "stockcn",
      dataset_id: "ds_daily",
      time_series: {
        subject_id: subjectId,
        frequency: "1d",
        series_tag: seriesTag,
        data_time: iso
      }
    },
    fields: [
      { field_id: "open", value: { double_value: 10 + day } },
      { field_id: "high", value: { double_value: 11 + day } },
      { field_id: "low", value: { double_value: 9 + day } },
      { field_id: "close", value: { double_value: 10.5 + day } },
      { field_id: "volume", value: { double_value: 1000 * day } }
    ]
  };
}

describe("useViewKline", () => {
  beforeEach(() => {
    mocks.queryTimeSeriesRows.mockReset();
    mocks.messageWarning.mockReset();
    mocks.messageError.mockReset();
  });

  it("按 limit 单次请求且不重复行（即使返回行数不足 limit 且 has_more 为 true）", async () => {
    const thirtyRows = Array.from({ length: 30 }, (_, index) => makeKlineRow(30 - index));
    mocks.queryTimeSeriesRows.mockResolvedValue({
      rows: thirtyRows,
      page_result: { page: 1, size: 30, total: 0, has_more: true }
    });

    const filters = ref<ViewFilterState[]>([
      { fieldName: "subject_id", operator: "eq", value: "600000.XSHG" },
      { fieldName: "series_tag", operator: "empty" }
    ]);
    const kline = useViewKline({
      spaceId: () => "stockcn",
      datasetId: () => "ds_daily",
      zone: () => "Asia/Shanghai",
      filters,
      columnNames: () => ["open", "high", "low", "close", "volume"],
      ownFilterExprs: () => undefined,
      previewRange: () => ({ start_time: "2026-01-29T00:00:00Z", end_time: "2026-01-30T00:00:00Z" })
    });

    await kline.openKlineModal();

    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledTimes(1);
    expect(mocks.queryTimeSeriesRows.mock.calls[0][0]).toMatchObject({
      limit: 200,
      page: { page: 1, size: 200 },
      total_mode: "NONE"
    });
    expect(kline.klineVisible.value).toBe(true);
    expect(kline.klineRecords.value).toHaveLength(30);
    const uniqueTimestamps = new Set(kline.klineRecords.value.map(item => item.timestamp));
    expect(uniqueTimestamps.size).toBe(30);
  });

  it("openRowKline 与行级刷新取消 24 小时预览窗截断，且不重复请求", async () => {
    const dailyRows = Array.from({ length: 10 }, (_, index) => makeKlineRow(10 - index));
    mocks.queryTimeSeriesRows.mockResolvedValue({
      rows: dailyRows,
      page_result: { page: 1, size: 10, total: 0, has_more: false }
    });

    const previewRange = vi.fn(() => ({
      start_time: "2026-01-29T00:00:00Z",
      end_time: "2026-01-30T00:00:00Z"
    }));
    const kline = useViewKline({
      spaceId: () => "stockcn",
      datasetId: () => "ds_daily",
      zone: () => "Asia/Shanghai",
      filters: ref<ViewFilterState[]>([]),
      columnNames: () => ["open", "high", "low", "close", "volume"],
      ownFilterExprs: () => undefined,
      previewRange
    });

    await kline.openRowKline({
      rawKey: { time_series: { subject_id: "600000.XSHG", series_tag: "" } }
    });

    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledTimes(1);
    expect(mocks.queryTimeSeriesRows.mock.calls[0][0].time_range).toBeUndefined();
    expect(mocks.queryTimeSeriesRows.mock.calls[0][0].page).toEqual({ page: 1, size: 200 });
    expect(previewRange).not.toHaveBeenCalled();
    expect(kline.klineRecords.value).toHaveLength(10);

    // 调整条数后弹窗内刷新同样不带预览窗截断，且单页大小跟随 limit
    kline.klineLimit.value = 500;
    mocks.queryTimeSeriesRows.mockClear();
    await kline.reloadKlineRecords();

    expect(mocks.queryTimeSeriesRows).toHaveBeenCalledTimes(1);
    expect(mocks.queryTimeSeriesRows.mock.calls[0][0].time_range).toBeUndefined();
    expect(mocks.queryTimeSeriesRows.mock.calls[0][0].limit).toBe(500);
    expect(mocks.queryTimeSeriesRows.mock.calls[0][0].page).toEqual({ page: 1, size: 500 });
  });
});
