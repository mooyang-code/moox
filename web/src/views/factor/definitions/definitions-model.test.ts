import fs from "node:fs";
import path from "node:path";
import { describe, expect, it, vi } from "vitest";
import type { FactorDef, FactorInfo, FactorTaskInfo, FactorUsage } from "@/api/factor/types";
import {
  categoryCounts,
  definitionRows,
  deleteCategoryMovingFactors,
  moveFactorsToCategory,
  definitionDeleteState,
  definitionEditState,
  filterDefinitions,
  otherSpacesText,
  orderedCategories,
  usageChips,
  usageCounts,
  usageScope,
  type UsageScope
} from "./definitions-model";

const def = (id: string, patch: Partial<FactorDef> = {}): FactorDef => ({
  factor_id: id,
  name: `${id}_module`,
  factor_type: "timeseries",
  spec_hash: "h",
  input_columns: ["close"],
  outputs: [id.toLowerCase()],
  lookback_periods: 20,
  allow_partial_universe: false,
  created_at: "",
  updated_at: "",
  ...patch
});

const info = (id: string, usages: FactorUsage[] = [], patch: Partial<FactorDef> = {}): FactorInfo => ({
  factor: def(id, patch),
  usages
});

const usage = (taskId: string, spaceId: string, status: FactorUsage["status"], memberKey = "f"): FactorUsage => ({
  task_id: taskId,
  space_id: spaceId,
  member_key: memberKey,
  status
});

const spaces = [
  { space_id: "crypto", name: "加密货币" },
  { space_id: "stockcn", name: "A股" },
  { space_id: "hkstock", name: "港股" }
];

/** 当前空间默认 crypto；任务显示名按 labels 查，查不到回落为任务 ID。 */
const scopeOf = (spaceId = "crypto", labels: Record<string, string> = {}): UsageScope => {
  const tasks = Object.entries(labels).map(([task_id, name]) => ({ factor_task: { task_id, name } }) as FactorTaskInfo);
  return usageScope(spaceId, spaces, tasks, task => task.name);
};

const items: FactorInfo[] = [
  info("Bias", [usage("task_a", "crypto", "enabled", "bias")]),
  info("Momentum", [usage("task_b", "crypto", "disabled", "momentum")], { factor_type: "cross_section" }),
  info("Idle")
];

describe("definitions model", () => {
  it("usage filter: all/using/idle counts", () => {
    expect(usageCounts(items)).toEqual({ all: 3, using: 2, idle: 1 });
    const ids = (usage: "all" | "using" | "idle") =>
      filterDefinitions(items, { type: "", usage, keyword: "" }).map(item => item.factor.factor_id);
    expect(ids("all")).toEqual(["Bias", "Momentum", "Idle"]);
    expect(ids("using")).toEqual(["Bias", "Momentum"]);
    expect(ids("idle")).toEqual(["Idle"]);
  });

  it("type filter", () => {
    const ids = filterDefinitions(items, { type: "cross_section", usage: "all", keyword: "" }).map(item => item.factor.factor_id);
    expect(ids).toEqual(["Momentum"]);
  });

  it("search by factor_id or module name", () => {
    const byId = filterDefinitions(items, { type: "", usage: "all", keyword: "bias" });
    expect(byId.map(item => item.factor.factor_id)).toEqual(["Bias"]);
    const byModule = filterDefinitions(items, { type: "", usage: "all", keyword: "idle_mod" });
    expect(byModule.map(item => item.factor.factor_id)).toEqual(["Idle"]);
  });

  it("引用的展示口径：任务名取当前空间的计算任务，空间名取空间列表，找不到时回落为 ID", () => {
    const scope = scopeOf("crypto", { task_a: "现货K线 · 1m" });
    expect(scope.spaceId).toBe("crypto");
    expect(scope.taskLabel("task_a")).toBe("现货K线 · 1m");
    expect(scope.taskLabel("task_gone")).toBe("task_gone");
    expect(scope.spaceName("stockcn")).toBe("A股");
    expect(scope.spaceName("space_gone")).toBe("space_gone");
  });

  it("usage chips carry dataset name · freq and status dot", () => {
    const chips = usageChips(
      [usage("task_a", "crypto", "enabled", "bias"), usage("task_gone", "crypto", "disabled", "bias__var")],
      scopeOf("crypto", { task_a: "现货K线 · 1m" })
    );
    expect(chips).toEqual([
      {
        key: "task_a/bias",
        taskId: "task_a",
        spaceId: "crypto",
        otherSpace: undefined,
        memberKey: "bias",
        label: "现货K线 · 1m",
        status: "enabled",
        statusLabel: "已启用",
        paramsText: undefined
      },
      {
        key: "task_gone/bias__var",
        taskId: "task_gone",
        spaceId: "crypto",
        otherSpace: undefined,
        memberKey: "bias__var",
        label: "task_gone",
        status: "disabled",
        statusLabel: "已停用",
        paramsText: undefined
      }
    ]);
  });

  it("usage chips show the fixed params of each member", () => {
    const chips = usageChips(
      [
        { ...usage("task_a", "crypto", "enabled", "ema"), params: { span: 20, warmup: 0 } },
        { ...usage("task_a", "crypto", "enabled", "ema__20_50000"), params: { warmup: 50000, span: 20 } }
      ],
      scopeOf("crypto", { task_a: "5m 计算任务" })
    );
    expect(chips.map(chip => chip.paramsText)).toEqual(["span=20, warmup=0", "span=20, warmup=50000"]);
    expect(chips.map(chip => chip.key)).toEqual(["task_a/ema", "task_a/ema__20_50000"]);
  });

  it("其他空间的引用标出空间名和任务 ID，不用当前空间的任务名", () => {
    const chips = usageChips(
      [
        usage("task_a", "crypto", "enabled", "bias"),
        usage("task_s", "stockcn", "disabled", "bias"),
        usage("task_x", "space_gone", "enabled", "bias")
      ],
      scopeOf("crypto", { task_a: "现货K线 · 1m", task_s: "不该用到" })
    );
    expect(chips.map(chip => [chip.label, chip.spaceId, chip.otherSpace])).toEqual([
      ["现货K线 · 1m", "crypto", undefined],
      ["A股 · task_s", "stockcn", "A股"],
      ["space_gone · task_x", "space_gone", "space_gone"]
    ]);
  });

  it("同一份引用换了当前空间就重新区分本空间与其他空间（编辑页切换空间后芯片据此刷新）", () => {
    const usages = [usage("task_a", "crypto", "enabled", "bias"), usage("task_s", "stockcn", "enabled", "bias")];
    const view = (spaceId: string, labels: Record<string, string>) =>
      usageChips(usages, scopeOf(spaceId, labels)).map(chip => [chip.label, chip.otherSpace]);
    expect(view("crypto", { task_a: "现货K线 · 1m" })).toEqual([
      ["现货K线 · 1m", undefined],
      ["A股 · task_s", "A股"]
    ]);
    expect(view("stockcn", { task_s: "A股日线 · 1d" })).toEqual([
      ["加密货币 · task_a", "加密货币"],
      ["A股日线 · 1d", undefined]
    ]);
  });

  it("还没选空间时全部引用按其他空间展示", () => {
    const [chip] = usageChips(items[0].usages, scopeOf(""));
    expect(chip).toMatchObject({ otherSpace: "加密货币", label: "加密货币 · task_a" });
    expect(definitionEditState(items[0], scopeOf(""))).toEqual({
      disabled: true,
      reason: "空间「加密货币」有 1 个启用中的成员在用，需先到对应空间停用"
    });
  });

  it("edit locked when any enabled usage, with reason", () => {
    expect(definitionEditState(items[0], scopeOf())).toEqual({ disabled: true, reason: "被启用中的计算任务使用，需先停用" });
    expect(definitionEditState(items[1], scopeOf()).disabled).toBe(false);
  });

  it("delete locked when any usage, with reason", () => {
    expect(definitionDeleteState(items[0], scopeOf()).disabled).toBe(true);
    expect(definitionDeleteState(items[1], scopeOf())).toEqual({
      disabled: true,
      reason: "仍被计算任务使用，需先从计算任务中移除"
    });
  });

  it("其他空间在用时：启用的挡编辑和删除，停用的只挡删除，说明里写出空间名", () => {
    const foreign = {
      usages: [usage("t1", "stockcn", "enabled"), usage("t2", "hkstock", "enabled"), usage("t3", "stockcn", "disabled", "f__5")]
    };
    expect(definitionEditState(foreign, scopeOf())).toEqual({
      disabled: true,
      reason: "空间「A股」「港股」有 2 个启用中的成员在用，需先到对应空间停用"
    });
    expect(definitionDeleteState(foreign, scopeOf())).toEqual({
      disabled: true,
      reason: "空间「A股」「港股」有 3 个成员在用，需先到对应空间移除"
    });
    const disabledOnly = { usages: [usage("t3", "stockcn", "disabled")] };
    expect(definitionEditState(disabledOnly, scopeOf())).toEqual({ disabled: false, reason: "" });
    expect(definitionDeleteState(disabledOnly, scopeOf())).toEqual({
      disabled: true,
      reason: "空间「A股」有 1 个成员在用，需先到对应空间移除"
    });
  });

  it("当前空间只有停用成员、其他空间有启用成员：编辑按其他空间说明，删除按当前空间说明", () => {
    const mixed = { usages: [usage("t1", "crypto", "disabled"), usage("t2", "stockcn", "enabled")] };
    expect(definitionEditState(mixed, scopeOf()).reason).toBe("空间「A股」有 1 个启用中的成员在用，需先到对应空间停用");
    expect(definitionDeleteState(mixed, scopeOf()).reason).toBe("仍被计算任务使用，需先从计算任务中移除");
  });

  it("只有其他空间在用的因子算作在用：计数、筛选和说明一致", () => {
    const foreignOnly = info("f9", [usage("t1", "stockcn", "disabled"), usage("t2", "stockcn", "disabled", "f__5")]);
    expect(usageCounts([foreignOnly])).toEqual({ all: 1, using: 1, idle: 0 });
    expect(filterDefinitions([foreignOnly], { keyword: "", type: "", usage: "idle" })).toEqual([]);
    expect(otherSpacesText(foreignOnly.usages, scopeOf())).toBe("空间「A股」");
    expect(otherSpacesText(items[0].usages, scopeOf())).toBe("");
  });

  it("unused definition can be edited and deleted", () => {
    expect(definitionEditState(items[2], scopeOf())).toEqual({ disabled: false, reason: "" });
    expect(definitionDeleteState(items[2], scopeOf())).toEqual({ disabled: false, reason: "" });
  });
});

describe("definitions page contract", () => {
  const page = fs.readFileSync(path.resolve(__dirname, "index.vue"), "utf8");
  const definitionsTab = fs.readFileSync(path.resolve(__dirname, "definitions-tab.vue"), "utf8");
  const table = fs.readFileSync(path.resolve(__dirname, "definition-table.vue"), "utf8");

  it("definitions page has no enable/disable action and no status column", () => {
    for (const source of [page, definitionsTab, table]) {
      expect(source).not.toContain("setFactorMemberStatus");
      expect(source).not.toContain('title="状态"');
      expect(source).not.toContain('title="最近周期"');
    }
    expect(table).toContain('title="使用情况"');
    expect(table).toContain("未被使用");
  });

  it("reads definitions without the spec and fetches it only for the detail view", () => {
    expect(definitionsTab).toContain("listFactors");
    expect(definitionsTab).not.toContain("include_spec");
    expect(fs.readFileSync(path.resolve(__dirname, "factor-detail-drawer.vue"), "utf8")).toContain("getFactor");
  });
});

describe("分类树", () => {
  const info = (id: string, category?: string): FactorInfo => ({ factor: def(id, { category_id: category }), usages: [] });

  it("按 sort_order 排序，未分类固定最后（清单里没有时补上）", () => {
    expect(
      orderedCategories([
        { category_id: "uncategorized", name: "未分类", sort_order: 0 },
        { category_id: "trend", name: "趋势类", sort_order: 2 },
        { category_id: "momentum", name: "动量类", sort_order: 1 }
      ]).map(item => item.category_id)
    ).toEqual(["momentum", "trend", "uncategorized"]);
    expect(orderedCategories([]).map(item => item.category_id)).toEqual(["uncategorized"]);
  });

  it("按过滤后的定义计数，没有分类的算未分类", () => {
    const items = [info("A", "trend"), info("B", "trend"), info("C")];
    const filtered = filterDefinitions(items, { type: "", usage: "all", keyword: "A" });
    expect(categoryCounts(items)).toEqual({ trend: 2, uncategorized: 1 });
    expect(categoryCounts(filtered)).toEqual({ trend: 1 });
  });

  it("删除非空分类：逐个迁到未分类后再删除；中途失败就停止且不删除", async () => {
    const items = [info("A", "trend"), info("B", "momentum"), info("C", "trend")];
    const setCategory = vi.fn().mockResolvedValue(undefined);
    const deleteCategory = vi.fn().mockResolvedValue(undefined);
    await expect(deleteCategoryMovingFactors("trend", items, { setCategory, deleteCategory })).resolves.toEqual({
      deleted: true,
      moved: ["A", "C"]
    });
    expect(setCategory.mock.calls).toEqual([
      ["A", "uncategorized"],
      ["C", "uncategorized"]
    ]);
    expect(deleteCategory).toHaveBeenCalledWith("trend");

    setCategory.mockReset().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error("boom"));
    deleteCategory.mockReset();
    const result = await deleteCategoryMovingFactors("trend", items, { setCategory, deleteCategory });
    expect(result).toMatchObject({ deleted: false, moved: ["A"], failed: "C" });
    expect(deleteCategory).not.toHaveBeenCalled();
  });
});

describe("定义表格与批量移动", () => {
  it("表格行把 factor_id、updated_at 提到顶层并带分类名、参数与操作状态", () => {
    const item: FactorInfo = {
      factor: def("Rsi", {
        category_id: "momentum",
        updated_at: "t1",
        params: [{ name: "window", type: "int", min: 2, max: 120, default_value: 14 }]
      }),
      usages: [usage("s1", "crypto", "enabled", "rsi")]
    };
    const [row] = definitionRows([item], [{ category_id: "momentum", name: "动量类" }], scopeOf("crypto", { s1: "任务 s1" }));
    expect(row).toMatchObject({ factor_id: "Rsi", updated_at: "t1", category: "动量类", paramNames: "window" });
    expect(row.chips[0].label).toBe("任务 s1");
    expect(row.edit.disabled).toBe(true);
    expect(row.remove.disabled).toBe(true);
  });

  it("表格行按完整的引用列表判断：只被其他空间引用时也挡住编辑和删除", () => {
    const [row] = definitionRows([info("Rsi", [usage("s9", "stockcn", "enabled", "rsi")])], [], scopeOf());
    expect(row.chips[0]).toMatchObject({ otherSpace: "A股", label: "A股 · s9" });
    expect(row.edit).toEqual({ disabled: true, reason: "空间「A股」有 1 个启用中的成员在用，需先到对应空间停用" });
    expect(row.remove).toEqual({ disabled: true, reason: "空间「A股」有 1 个成员在用，需先到对应空间移除" });
  });

  it("逐个移动，中途失败就停止", async () => {
    const setCategory = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error("boom"));
    const result = await moveFactorsToCategory(["A", "B", "C"], "trend", setCategory);
    expect(result).toMatchObject({ moved: ["A"], failed: "B" });
    expect(setCategory).toHaveBeenCalledTimes(2);
  });
});
