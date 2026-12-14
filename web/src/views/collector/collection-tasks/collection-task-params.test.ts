import { describe, expect, it } from "vitest";
import {
  buildOutputFieldCatalog,
  outputFieldLabels,
  outputFieldSections,
  buildCollectionTaskParams,
  buildCollectionTaskPayload,
  INGEST_OPTIONS,
  ingestLabel,
  parseKlineResampleParams,
  resampleOutputFieldOptions,
  collectionTaskNameError,
  availableExtraFieldIds,
  baseOutputFieldIds,
  outputFieldSelectable,
  outputFieldVisible,
  pruneUnavailableFields,
  shouldDropUnavailableFields,
  collectionTaskResultLabel,
  normalizeCollectionTask,
  parseCollectionTaskInput,
  taskFrequency,
  isCrossMarketSelection,
  planTaskGroups,
  splitTaskName,
  taskTagSelectionError,
  type TaskTagRoute
} from "./collection-task-params";

describe("collection task params", () => {
  it("builds kline input from selected subject tags", () => {
    const params = buildCollectionTaskParams({
      dataType: "kline",
      provider: " Binance ",
      market: "spot",
      frequency: "1h",
      subjectTags: [" binance_spot "]
    });

    expect(params).toEqual({
      frequency: "1h"
    });
    expect(params).not.toHaveProperty("subject_tags");
    expect(params).not.toHaveProperty("target_dataset_id");
  });

  it("requires at least one subject tag for kline input", () => {
    expect(() =>
      buildCollectionTaskParams({
        dataType: "kline",
        provider: "binance",
        market: "spot",
        frequency: "1h",
        subjectTags: []
      })
    ).toThrow("请选择标的标签");
  });

  it("builds resample inputs from the source task only", () => {
    const params = buildCollectionTaskParams({
      dataType: "kline_resample",
      provider: "",
      market: "spot",
      frequency: "45m",
      sourceTaskId: "task-5m"
    });

    // 源数据集、源周期、序列标签由后端推导，前端只提交源任务与目标频率；没有收盘等待与对齐方式。
    expect(params).toEqual({ source_task_id: "task-5m", target_frequency: "45m" });
    expect(params).not.toHaveProperty("settle_delay_ms");
    expect(params).not.toHaveProperty("alignment");
    expect(params).not.toHaveProperty("source_dataset_id");

    expect(
      buildCollectionTaskParams({ dataType: "kline_resample", provider: "", market: "spot", frequency: "60m", sourceTaskId: "t" })
    ).toMatchObject({
      target_frequency: "1h"
    });
    expect(
      buildCollectionTaskParams({
        dataType: "kline_resample",
        frequency: "1h",
        offsetMinutes: 15,
        sourceTaskId: "task-15m"
      })
    ).toEqual({ source_task_id: "task-15m", target_frequency: "1h@15m" });
    expect(
      buildCollectionTaskParams({
        dataType: "kline_resample",
        frequency: "4h",
        offsetMinutes: 120,
        sourceTaskId: "task-1h"
      })
    ).toEqual({ source_task_id: "task-1h", target_frequency: "4h@2h" });
    expect(
      buildCollectionTaskParams({
        dataType: "kline_resample",
        frequency: "1h",
        offsetMinutes: 0,
        sourceTaskId: "task-15m"
      })
    ).toEqual({ source_task_id: "task-15m", target_frequency: "1h" });
    expect(() =>
      buildCollectionTaskParams({ dataType: "kline_resample", provider: "", market: "spot", frequency: "45m" })
    ).toThrow("请选择源采集任务");
    expect(() =>
      buildCollectionTaskParams({ dataType: "kline_resample", provider: "", market: "spot", frequency: " ", sourceTaskId: "t" })
    ).toThrow("请输入采集频率");

    const payload = buildCollectionTaskPayload(
      { dataType: "kline_resample", provider: "", market: "spot", frequency: "5m", sourceTaskId: "task-1m" },
      { task_name: "合成", description: "", space_id: "crypto", creator: "admin", enabled: true }
    );
    expect(payload).not.toHaveProperty("provider");
    expect(payload.collect_params).toEqual({ source_task_id: "task-1m", target_frequency: "5m" });
  });

  it("parses resample params without coercing provider or market_type", () => {
    const task = normalizeCollectionTask({
      task_id: "resample-routing",
      data_type: "kline_resample",
      collect_params: {
        source_dataset_id: "source-bars",
        source_frequency: "1m",
        source_series_tag: "venue:binance",
        target_frequency: "5m",
        source_task_id: "task-1m"
      }
    });

    const parsed = parseKlineResampleParams(task.collect_params);
    expect(parsed).toEqual({
      source_dataset_id: "source-bars",
      source_frequency: "1m",
      source_series_tag: "venue:binance",
      target_frequency: "5m",
      source_task_id: "task-1m"
    });
    expect(parsed).not.toHaveProperty("provider");
    expect(parsed).not.toHaveProperty("market_type");
    const input = parseCollectionTaskInput(task);
    expect(input).toMatchObject({ sourceTaskId: "task-1m", frequency: "5m", offsetMinutes: 0 });
    expect(input.market).toBeUndefined();
    expect(input.provider).toBeUndefined();

    // 带偏移的已有合成任务拆回基础频率与偏移分钟数，供编辑抽屉正确回显。
    const offsetTask = normalizeCollectionTask({
      task_id: "resample-offset",
      data_type: "kline_resample",
      collect_params: {
        source_task_id: "task-15m",
        source_frequency: "15m",
        target_frequency: "4h@2h",
        output_fields: ["open", "close", "funding_rate"]
      }
    });
    expect(parseCollectionTaskInput(offsetTask)).toMatchObject({
      dataType: "kline_resample",
      frequency: "4h",
      offsetMinutes: 120,
      sourceTaskId: "task-15m",
      sourceFrequency: "15m",
      outputFields: ["open", "close", "funding_rate"]
    });
  });

  it("drives resample output fields from source dataset preview columns", () => {
    const fallback = [
      { field_id: "open", display_name: "开盘价" },
      { field_id: "close", display_name: "收盘价" },
      { field_id: "quote_volume", display_name: "计价币成交额" },
      { field_id: "amount", display_name: "成交额" }
    ];
    const sourceFiveCols = [
      { field_id: "open", display_name: "开盘价", group: "行情价格" },
      { field_id: "high", display_name: "最高价", group: "行情价格" },
      { field_id: "low", display_name: "最低价", group: "行情价格" },
      { field_id: "close", display_name: "收盘价", group: "行情价格" },
      { field_id: "volume", display_name: "成交量", group: "成交估值" }
    ];
    expect(resampleOutputFieldOptions(null, fallback)).toEqual(fallback);
    expect(resampleOutputFieldOptions({ allowed_output_fields: sourceFiveCols }, fallback)).toEqual(sourceFiveCols);
    // 切换源数据集后，源数据集不含的 quote_volume 自动被裁剪。
    const allowedBase = baseOutputFieldIds(resampleOutputFieldOptions({ allowed_output_fields: sourceFiveCols }, fallback));
    expect(pruneUnavailableFields(["open", "close", "quote_volume"], new Set(), true, allowedBase)).toEqual(["open", "close"]);
  });

  it("emits result_config separately from the task payload", () => {
    const task = buildCollectionTaskPayload(
      {
        dataType: "kline",
        provider: "binance",
        market: "swap",
        frequency: "6h",
        subjectTags: ["binance_swap"]
      },
      {
        task_name: "  标的同步  ",
        description: "  同步任务 ",
        space_id: "crypto",
        creator: "admin",
        enabled: false
      }
    );

    expect(task).toMatchObject({
      task_name: "标的同步",
      description: "同步任务",
      data_type: "kline",
      tag_ids: ["binance_swap"],
      enabled: false
    });
    expect(task).not.toHaveProperty("provider");
    expect(task).not.toHaveProperty("market_type");
    expect(task.collect_params).not.toHaveProperty("provider");
    expect(task.collect_params).not.toHaveProperty("market_type");
    expect(task.collect_params).not.toHaveProperty("target_dataset_id");
  });

  it("sends ingest only for a new kline task that picked one", () => {
    const input = {
      dataType: "kline" as const,
      provider: "binance",
      market: "spot" as const,
      frequency: "1m",
      subjectTags: ["binance_spot"]
    };
    const fields = { task_name: "现货", description: "", space_id: "crypto", creator: "admin", enabled: true };
    expect(buildCollectionTaskPayload(input, fields)).not.toHaveProperty("ingest");
    expect(buildCollectionTaskPayload({ ...input, ingest: " scf " }, fields).ingest).toBe("scf");
    const resample = { ...input, dataType: "kline_resample" as const, sourceTaskId: "task-1m", frequency: "5m", ingest: "scf" };
    expect(buildCollectionTaskPayload(resample, fields)).not.toHaveProperty("ingest");
    expect(buildCollectionTaskPayload({ ...input, ingest: "local" }, fields).collect_params).not.toHaveProperty("ingest");
  });

  it("labels the three ingest values and leaves resample tasks blank", () => {
    expect(INGEST_OPTIONS.map(option => option.value)).toEqual(["stream", "scf", "local"]);
    expect(ingestLabel("stream")).toBe("推送");
    expect(ingestLabel("scf")).toBe("云函数拉取");
    expect(ingestLabel("local")).toBe("本地拉取");
    expect(ingestLabel("")).toBe("-");
    expect(normalizeCollectionTask({ task_id: "t", data_type: "kline", ingest: "stream" }).ingest).toBe("stream");
  });

  it("validates trimmed Unicode task names", () => {
    expect(collectionTaskNameError("   ")).toBe("请输入任务名称");
    expect(collectionTaskNameError("a".repeat(81))).toBe("任务名称不能超过 80 个字符");
    expect(collectionTaskNameError("  正常任务  ")).toBeUndefined();
  });

  it("normalizes server task data and derives its frequency", () => {
    const task = normalizeCollectionTask({
      task_id: "task-1",
      task_name: "任务一",
      data_type: "kline_resample",
      tag_ids: ["source_tag"],
      enabled: "false",
      collect_params: '{"target_frequency":"5m"}',
      result: { dataset_id: "dataset-1", status: "ready" }
    });

    expect(task.enabled).toBe(false);
    expect(task.result?.dataset_id).toBe("dataset-1");
    expect(taskFrequency(task)).toBe("5m");
    expect(parseCollectionTaskInput(task)).toMatchObject({
      dataType: "kline_resample",
      frequency: "5m"
    });
  });
});

describe("collection task result label", () => {
  const result = (status: string) => ({ dataset_id: "dataset_task_kline_1m", status });

  it("treats an uninspected list entry of a prepared task as available", () => {
    expect(collectionTaskResultLabel({ prepare_state: "ready", result: result("unknown") })).toBe("结果可用");
  });

  it("keeps tasks that are still preparing in the preparing state", () => {
    expect(collectionTaskResultLabel({ prepare_state: "pending", result: result("unknown") })).toBe("结果准备中");
    expect(collectionTaskResultLabel({ prepare_state: "waiting_view", result: result("pending") })).toBe("结果准备中");
    expect(collectionTaskResultLabel({ prepare_state: "ready", result: { status: "unknown" } })).toBe("结果准备中");
  });

  it("follows the inspected Storage status from task details", () => {
    expect(collectionTaskResultLabel({ prepare_state: "ready", result: result("ready") })).toBe("结果可用");
    expect(collectionTaskResultLabel({ prepare_state: "ready", result: result("pending") })).toBe("结果准备中");
    expect(collectionTaskResultLabel({ prepare_state: "ready", result: result("error") })).toBe("结果异常");
    expect(collectionTaskResultLabel({ prepare_state: "error", result: result("unknown") })).toBe("结果异常");
    expect(collectionTaskResultLabel({ prepare_state: "ready", last_error: "boom", result: result("unknown") })).toBe("结果异常");
  });
});

describe("附加输出字段", () => {
  // 与后端 GetDataTypeConfigs 的 extra_fields 同形：资金费率支持加密永续 5m/15m/30m/1h/1d（1m 不支持）；A 股附加字段只有股票日线。
  const options = [
    {
      field_id: "funding_rate",
      market_id: "crypto",
      instrument_type: "swap",
      frequencies: ["5m", "15m", "30m", "1h", "1d"],
      provider_id: "binance"
    },
    { field_id: "adj_factor", market_id: "stockcn", instrument_type: "equity", frequencies: ["1d"], provider_id: "sina_hfq" },
    { field_id: "sw_l1", market_id: "stockcn", instrument_type: "equity", frequencies: ["1d"], provider_id: "swsresearch" }
  ];
  const swap = { market: "swap" };
  const spot = { market: "spot" };
  const equity = { market: "equity" };
  const available = (spaceId: string, frequency: string, routes: Array<{ market: string }>, dataType = "kline") =>
    [...availableExtraFieldIds({ dataType, spaceId, frequency, routes, options })].sort();

  it("按市场、品种与频率给出可选的附加字段", () => {
    expect(available("stockcn", "1d", [equity])).toEqual(["adj_factor", "sw_l1"]);
    expect(available("stockcn", "5m", [equity])).toEqual([]);
    // 别的市场的字段不出现
    expect(available("crypto", "1d", [swap])).toEqual(["funding_rate"]);
    expect(available("crypto", "1d", [equity])).toEqual([]);
    // 没选标签、不是 K 线采集、接口没给清单时都没有
    expect(available("stockcn", "1d", [])).toEqual([]);
    expect(available("stockcn", "1d", [equity], "kline_resample")).toEqual([]);
    expect([
      ...availableExtraFieldIds({ dataType: "kline", spaceId: "stockcn", frequency: "1d", routes: [equity], options: [] })
    ]).toEqual([]);
    // 空间 ID、频率写法不同也能对上
    expect(available(" StockCN ", "1D", [equity])).toEqual(["adj_factor", "sw_l1"]);
  });

  it("资金费率在永续 5m～30m、1h、1d 且未同时选现货时可选，1m 等不支持周期不可选", () => {
    for (const frequency of ["5m", "15m", "30m", "1h", "1d"]) {
      expect(available("crypto", frequency, [swap]), frequency).toEqual(["funding_rate"]);
    }
    expect(available("crypto", "1d", [swap, swap])).toEqual(["funding_rate"]);
    for (const frequency of ["1m", "4h", "1w", "1mo", "1h@15m", ""]) {
      expect(available("crypto", frequency, [swap]), frequency).toEqual([]);
    }
    expect(available("crypto", "15m", [spot])).toEqual([]);
    // 同时选了现货、永续的标签时选不了
    expect(available("crypto", "15m", [spot, swap])).toEqual([]);
    expect(available("crypto", "1h", [])).toEqual([]);
    expect(available("crypto", "1h", [swap], "kline_resample")).toEqual([]);
  });

  // 基础输出字段来自 GetDataTypeConfigs 的 base_output_fields
  const base = baseOutputFieldIds([
    { field_id: "open", display_name: "开盘价" },
    { field_id: "close", display_name: "收盘价" },
    { field_id: "volume", display_name: "成交量" }
  ]);

  it("字段清单只显示基础输出字段和当前可选的附加字段", () => {
    const now = new Set(["adj_factor"]);
    expect(outputFieldVisible("close", now, base)).toBe(true);
    expect(outputFieldVisible("adj_factor", now, base)).toBe(true);
    expect(outputFieldVisible("sw_l1", now, base)).toBe(false);
    expect(outputFieldVisible("funding_rate", new Set(), base)).toBe(false);
    expect(baseOutputFieldIds(undefined).size).toBe(0);
  });

  it("条件不满足时去掉已选的附加字段", () => {
    const selected = ["close", "adj_factor", "sw_l1"];
    // 频率从 1d 改成 5m：两个附加字段都去掉
    expect(pruneUnavailableFields(selected, new Set(available("stockcn", "5m", [equity])), true, base)).toEqual(["close"]);
    // 只剩一个可选
    expect(pruneUnavailableFields(selected, new Set(["adj_factor"]), true, base)).toEqual(["close", "adj_factor"]);
    // 没有要去掉的、或不该去掉时原样返回同一个数组
    expect(pruneUnavailableFields(selected, new Set(["adj_factor", "sw_l1"]), true, base)).toBe(selected);
    expect(pruneUnavailableFields(selected, new Set(), false, base)).toBe(selected);
    const plain = ["close"];
    expect(pruneUnavailableFields(plain, new Set(), true, base)).toBe(plain);
  });

  it("字段清单没读到、编辑任务标签没读到、或合成预览未返回可合成列时，就不去掉已选项", () => {
    expect(shouldDropUnavailableFields(true, 0, true)).toBe(false);
    expect(shouldDropUnavailableFields(true, 1, false)).toBe(false);
    expect(shouldDropUnavailableFields(false, 1, false)).toBe(false);
    expect(shouldDropUnavailableFields(true, 1, true)).toBe(true);
    expect(shouldDropUnavailableFields(false, 0, true)).toBe(true);
    // 合成任务：源预览的 allowed_output_fields 还没返回时，不把已勾选的 funding_rate 等清掉。
    expect(shouldDropUnavailableFields(true, 1, true, { isResample: true, previewFieldsReady: false })).toBe(false);
    expect(shouldDropUnavailableFields(false, 0, true, { isResample: true, previewFieldsReady: false })).toBe(false);
    expect(shouldDropUnavailableFields(true, 0, true, { isResample: true, previewFieldsReady: true })).toBe(true);
  });

  it("编辑任务时不能新增字段，只能取消或重新勾上原有的", () => {
    // 新建：都能勾
    expect(outputFieldSelectable("adj_factor", false, [], base)).toBe(true);
    // 编辑：原来有的可以重新勾上，原来没有的（基础字段也一样）不能勾
    expect(outputFieldSelectable("adj_factor", true, ["close", "adj_factor"], base)).toBe(true);
    expect(outputFieldSelectable("sw_l1", true, ["close", "adj_factor"], base)).toBe(false);
    expect(outputFieldSelectable("volume", true, ["close", "adj_factor"], base)).toBe(false);
    // 原来没有显式选择（默认字段）：可以收窄到基础字段，不能勾附加字段
    expect(outputFieldSelectable("close", true, [], base)).toBe(true);
    expect(outputFieldSelectable("adj_factor", true, [], base)).toBe(false);
  });
});

describe("选了现货、永续两个市场的标签时按市场拆任务", () => {
  const spotTag: TaskTagRoute = { tag_id: "tag_spot", source: "binance", market: "spot" };
  const swapTag: TaskTagRoute = { tag_id: "tag_swap", source: "binance", market: "swap" };

  it("识别跨市场的选择", () => {
    expect(isCrossMarketSelection([spotTag])).toBe(false);
    expect(isCrossMarketSelection([spotTag, { ...spotTag, tag_id: "tag_spot_2" }])).toBe(false);
    expect(isCrossMarketSelection([spotTag, swapTag])).toBe(true);
  });

  it("来源不同、或现货永续之外的跨市场选择不能一起建", () => {
    expect(taskTagSelectionError([spotTag, swapTag])).toBe("");
    expect(taskTagSelectionError([spotTag, { ...swapTag, source: "okx" }])).toContain("同一来源");
    expect(taskTagSelectionError([spotTag, swapTag, { ...spotTag, tag_id: "e", market: "equity" }])).toContain("现货和永续");
  });

  it("一个市场时只建一个任务；跨市场时按市场各一个，现货在前", () => {
    expect(planTaskGroups([spotTag])).toEqual([{ suffix: "", tagIds: ["tag_spot"] }]);
    expect(planTaskGroups([swapTag, spotTag])).toEqual([
      { suffix: "现货", tagIds: ["tag_spot"] },
      { suffix: "永续", tagIds: ["tag_swap"] }
    ]);
    expect(splitTaskName(" 币安 1 分钟 ", "永续")).toBe("币安 1 分钟（永续）");
    expect(splitTaskName("币安", "")).toBe("币安");
  });
});

describe("输出字段目录", () => {
  it("基础字段在前、附加字段按字段 ID 去重，没写分组的归到“其他”", () => {
    const catalog = buildOutputFieldCatalog(
      [{ field_id: "close", display_name: "收盘价", group: "行情价格" }],
      [
        {
          field_id: "funding_rate",
          display_name: "资金费率",
          group: "合约指标",
          market_id: "crypto",
          instrument_type: "swap",
          provider_id: "binance"
        },
        {
          field_id: "funding_rate",
          display_name: "资金费率",
          group: "合约指标",
          market_id: "crypto",
          instrument_type: "swap",
          provider_id: "okx"
        },
        { field_id: "x", display_name: "", market_id: "crypto", instrument_type: "swap", provider_id: "binance" }
      ]
    );
    expect(catalog).toEqual([
      { field_id: "close", display_name: "收盘价", group: "行情价格" },
      { field_id: "funding_rate", display_name: "资金费率", group: "合约指标" },
      { field_id: "x", display_name: "x", group: "其他" }
    ]);
    expect(outputFieldLabels(["close", "gone"], catalog)).toEqual([
      { id: "close", name: "收盘价" },
      { id: "gone", name: "gone" }
    ]);
    expect(outputFieldSections(catalog, id => id !== "x", "资金").map(section => section.name)).toEqual(["合约指标"]);
  });
});
