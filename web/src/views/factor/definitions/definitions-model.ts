import {
  UNCATEGORIZED,
  type FactorCategory,
  type FactorInfo,
  type FactorTask,
  type FactorTaskInfo,
  type FactorType,
  type FactorUsage,
  type MemberStatus
} from "@/api/factor/types";
import type { Space } from "@/api/storage/spaces";
import { memberStatusTag } from "@/views/factor/shared/status";
import { categoryName, paramsText } from "@/views/factor/shared/params";

export type UsageFilter = "all" | "using" | "idle";

export interface DefinitionFilters {
  type: "" | FactorType;
  usage: UsageFilter;
  keyword: string;
  /** 分类筛选，空为全部。 */
  category?: string;
}

export interface ActionState {
  disabled: boolean;
  reason: string;
}

const allowed: ActionState = { disabled: false, reason: "" };

/** 在用：任一空间有引用。 */
function inUse(item: Pick<FactorInfo, "usages">) {
  return item.usages.length > 0;
}

export function usageCounts(items: FactorInfo[]) {
  const using = items.filter(inUse).length;
  return { all: items.length, using, idle: items.length - using };
}

export function filterDefinitions(items: FactorInfo[], filters: DefinitionFilters) {
  const keyword = filters.keyword.trim().toLowerCase();
  return items.filter(item => {
    const { factor } = item;
    if (filters.type && factor.factor_type !== filters.type) return false;
    if (filters.usage === "using" && !inUse(item)) return false;
    if (filters.usage === "idle" && inUse(item)) return false;
    if (filters.category && categoryOf(factor) !== filters.category) return false;
    if (!keyword) return true;
    return factor.factor_id.toLowerCase().includes(keyword) || factor.name.toLowerCase().includes(keyword);
  });
}

export interface UsageChip {
  /** 列表项的唯一键：同一定义在一个任务里可以用不同参数多次出现，成员键各不相同。 */
  key: string;
  taskId: string;
  /** 引用所在的空间。 */
  spaceId: string;
  /** 引用在其他空间时是那个空间的名称：当前空间里没有这个任务，页面不跳过去、也不查它的结果。 */
  otherSpace?: string;
  /** 成员键；与定义 ID 相同时为空。 */
  memberKey?: string;
  label: string;
  status: MemberStatus;
  statusLabel: string;
  /** 成员的参数摘要（如 span=20, warmup=50000）；没有参数时为空。 */
  paramsText?: string;
}

/** 引用的展示口径：当前空间、当前空间里任务的显示名、空间名。 */
export interface UsageScope {
  /** 当前空间；还没选空间时为空，全部引用都按其他空间展示。 */
  spaceId: string;
  /** 当前空间里任务的显示名（「数据集名 · 频率」）；找不到时返回任务 ID。 */
  taskLabel: (taskId: string) => string;
  /** 空间的显示名；找不到时返回空间 ID。 */
  spaceName: (spaceId: string) => string;
}

/** 按当前空间、空间列表和当前空间的计算任务拼出引用的展示口径。 */
export function usageScope(
  spaceId: string,
  spaces: Pick<Space, "space_id" | "name">[],
  tasks: FactorTaskInfo[],
  taskLabel: (task: FactorTask) => string
): UsageScope {
  return {
    spaceId,
    taskLabel: taskId => {
      const info = tasks.find(item => item.factor_task.task_id === taskId);
      return info ? taskLabel(info.factor_task) : taskId;
    },
    spaceName: id => spaces.find(space => space.space_id === id)?.name || id
  };
}

/** 使用情况 chip + 状态点：当前空间的引用显示「数据集名 · 频率」，其他空间的显示「空间名 · 任务 ID」。 */
export function usageChips(usages: FactorUsage[], scope: UsageScope): UsageChip[] {
  return usages.map(usage => {
    const otherSpace = usage.space_id === scope.spaceId ? undefined : scope.spaceName(usage.space_id);
    return {
      key: `${usage.task_id}/${usage.member_key}`,
      taskId: usage.task_id,
      spaceId: usage.space_id,
      otherSpace,
      memberKey: usage.member_key && usage.member_key !== "" ? usage.member_key : undefined,
      label: otherSpace ? `${otherSpace} · ${usage.task_id}` : scope.taskLabel(usage.task_id),
      status: usage.status,
      statusLabel: memberStatusTag(usage.status).label,
      paramsText: paramsText(usage.params) || undefined
    };
  });
}

type SpaceNames = Pick<UsageScope, "spaceId" | "spaceName">;

/** 引用所在的其他空间，写成「空间「A」「B」」；没有其他空间的引用时为空串。 */
export function otherSpacesText(usages: FactorUsage[], scope: SpaceNames) {
  const names = new Set(usages.filter(usage => usage.space_id !== scope.spaceId).map(usage => scope.spaceName(usage.space_id)));
  return names.size ? `空间${[...names].map(name => `「${name}」`).join("")}` : "";
}

/** 被任一已启用成员引用时不能编辑（后端规则 D20），其他空间的启用成员也算。 */
export function definitionEditState(item: Pick<FactorInfo, "usages">, scope: SpaceNames): ActionState {
  const enabled = item.usages.filter(usage => usage.status === "enabled");
  if (enabled.some(usage => usage.space_id === scope.spaceId))
    return { disabled: true, reason: "被启用中的计算任务使用，需先停用" };
  if (!enabled.length) return allowed;
  return {
    disabled: true,
    reason: `${otherSpacesText(enabled, scope)}有 ${enabled.length} 个启用中的成员在用，需先到对应空间停用`
  };
}

/** 仍被任一计算任务引用时不能删除（D21），其他空间的引用（启用、停用都算）也挡住删除。 */
export function definitionDeleteState(item: Pick<FactorInfo, "usages">, scope: SpaceNames): ActionState {
  if (item.usages.some(usage => usage.space_id === scope.spaceId))
    return { disabled: true, reason: "仍被计算任务使用，需先从计算任务中移除" };
  if (!item.usages.length) return allowed;
  return {
    disabled: true,
    reason: `${otherSpacesText(item.usages, scope)}有 ${item.usages.length} 个成员在用，需先到对应空间移除`
  };
}

/** 分类 ID 合法形式：小写字母开头，只含小写字母、数字、下划线，最长 32 位。 */
export const CATEGORY_ID_PATTERN = /^[a-z][a-z0-9_]{0,31}$/;

export function categoryOf(factor: Pick<FactorInfo["factor"], "category_id">) {
  return factor.category_id || UNCATEGORIZED;
}

/** 分类树的顺序：按 sort_order，未分类固定最后（清单里没有时补上）。 */
export function orderedCategories(categories: FactorCategory[]): FactorCategory[] {
  const rest = categories
    .filter(item => item.category_id !== UNCATEGORIZED)
    .sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0));
  const uncategorized = categories.find(item => item.category_id === UNCATEGORIZED) ?? {
    category_id: UNCATEGORIZED,
    name: "未分类"
  };
  return [...rest, uncategorized];
}

/** 各分类的数量：传入的是已按关键词、类型、使用情况过滤（但未按分类过滤）的定义。 */
export function categoryCounts(items: FactorInfo[]): Record<string, number> {
  const counts: Record<string, number> = {};
  for (const { factor } of items) {
    const id = categoryOf(factor);
    counts[id] = (counts[id] ?? 0) + 1;
  }
  return counts;
}

export interface CategoryDeleteApi {
  setCategory: (factorId: string, categoryId: string) => Promise<unknown>;
  deleteCategory: (categoryId: string) => Promise<unknown>;
}

/**
 * 删除分类：后端只允许删除空分类，所以先把其中的定义（取自未经筛选的全量清单）逐个改到未分类，
 * 全部成功后再删除。中途失败就停止，不删除分类，返回失败的定义。
 */
export async function deleteCategoryMovingFactors(categoryId: string, allItems: FactorInfo[], api: CategoryDeleteApi) {
  const moving = allItems.filter(item => categoryOf(item.factor) === categoryId).map(item => item.factor.factor_id);
  const moved: string[] = [];
  for (const factorId of moving) {
    try {
      await api.setCategory(factorId, UNCATEGORIZED);
      moved.push(factorId);
    } catch (error) {
      return { deleted: false, moved, failed: factorId, error };
    }
  }
  await api.deleteCategory(categoryId);
  return { deleted: true, moved };
}

/** 定义表格的一行：factor_id 与 updated_at 提到顶层，供表格按列排序。 */
export interface DefinitionRow {
  factor_id: string;
  updated_at: string;
  factor: FactorInfo["factor"];
  category: string;
  paramNames: string;
  chips: UsageChip[];
  edit: ActionState;
  remove: ActionState;
}

export function definitionRows(items: FactorInfo[], categories: FactorCategory[], scope: UsageScope): DefinitionRow[] {
  return items.map(item => ({
    factor_id: item.factor.factor_id,
    updated_at: item.factor.updated_at,
    factor: item.factor,
    category: categoryName(categories, item.factor.category_id),
    paramNames: (item.factor.params ?? []).map(param => param.name).join(", ") || "-",
    chips: usageChips(item.usages, scope),
    edit: definitionEditState(item, scope),
    remove: definitionDeleteState(item, scope)
  }));
}

/** 批量移动分类：逐个调用，中途失败就停止，返回已移动的定义与失败的那个。 */
export async function moveFactorsToCategory(
  factorIds: string[],
  categoryId: string,
  setCategory: CategoryDeleteApi["setCategory"]
) {
  const moved: string[] = [];
  for (const factorId of factorIds) {
    try {
      await setCategory(factorId, categoryId);
      moved.push(factorId);
    } catch (error) {
      return { moved, failed: factorId, error };
    }
  }
  return { moved };
}
