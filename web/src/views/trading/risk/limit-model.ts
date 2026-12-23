import type { RiskLimits } from "@/api/trade";
import { isStrictPositiveDecimal } from "../accounts/detail/cashflows-model";

/** 每小时上限里的一行：标的 ID（或 *）和金额。 */
export interface CapRow {
  key: string;
  value: string;
}

export interface LimitDraft {
  max_symbol_weight: string;
  max_gross_weight: string;
  max_leverage: string;
  hourly_cap_spot: CapRow[];
  hourly_cap_swap: CapRow[];
}

/** 按权益倍数填的三项上限；max 是 Trade 的硬上限，没设置时按它生效。 */
export const multipleLimitFields = [
  { key: "max_symbol_weight", label: "单标的权重", max: 10, hint: "一个标的的目标持仓不超过权益的这么多倍" },
  { key: "max_gross_weight", label: "总敞口", max: 20, hint: "全部持仓名义不超过权益的这么多倍，策略目标和人工开仓都查" },
  { key: "max_leverage", label: "账户杠杆", max: 20, hint: "开仓下单时账户杠杆超过它会被拒绝" }
] as const;

export type MultipleLimitKey = (typeof multipleLimitFields)[number]["key"];

function capRows(caps?: Record<string, string>): CapRow[] {
  return Object.entries(caps || {})
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([key, value]) => ({ key, value }));
}

/** 本范围（空间默认或组合单独设置）已有的上限换成表单。 */
export function limitDraftOf(limits?: RiskLimits): LimitDraft {
  return {
    max_symbol_weight: limits?.max_symbol_weight ?? "",
    max_gross_weight: limits?.max_gross_weight ?? "",
    max_leverage: limits?.max_leverage ?? "",
    hourly_cap_spot: capRows(limits?.hourly_cap_spot),
    hourly_cap_swap: capRows(limits?.hourly_cap_swap)
  };
}

/** 两项都没填的行忽略，只填一项或金额不大于 0 的行报错；重复的标的提交成对象时后一行会悄悄盖掉前一行，所以先查。标的写法由 Trade 校验。 */
function capsOf(rows: CapRow[], label: string): { caps?: Record<string, string>; error?: string } {
  const caps: Record<string, string> = {};
  for (const row of rows) {
    const key = row.key.trim().toUpperCase();
    const value = row.value.trim();
    if (!key && !value) continue;
    if (!key || !isStrictPositiveDecimal(value)) return { error: `${label}每小时上限要同时填标的和大于 0 的金额` };
    if (key in caps) return { error: `${label}每小时上限的标的 ${key} 重复` };
    caps[key] = value;
  }
  return Object.keys(caps).length ? { caps } : {};
}

/** 表单转成本范围的全部上限；没填的字段不带（空间默认里表示没设置，组合里表示跟随默认）。 */
export function limitsOfDraft(draft: LimitDraft, stockOnly = false): { limits: RiskLimits; error?: string } {
  const limits: RiskLimits = {};
  for (const field of multipleLimitFields) {
    const text = draft[field.key].trim();
    if (!text) continue;
    if (!isStrictPositiveDecimal(text) || Number(text) > field.max) {
      return { limits: {}, error: `${field.label}上限要大于 0、不超过 ${field.max}` };
    }
    limits[field.key] = text;
  }
  // 股票组合只有一组上限（走 hourly_cap_spot），提示里不带市场名
  const spot = capsOf(draft.hourly_cap_spot, stockOnly ? "" : "现货");
  // 股票组合没有合约，合约额度不提交
  const swap = capsOf(stockOnly ? [] : draft.hourly_cap_swap, "合约");
  const error = spot.error || swap.error;
  if (error) return { limits: {}, error };
  if (spot.caps) limits.hourly_cap_spot = spot.caps;
  if (swap.caps) limits.hourly_cap_swap = swap.caps;
  return { limits };
}

/** 跟随默认时显示的默认值；作为倍数输入框的占位符，单位由输入框后缀给出。 */
export function describeMultiple(limits: RiskLimits | undefined, key: MultipleLimitKey): string {
  const value = limits?.[key];
  return value ? `默认 ${value}` : "默认不限";
}

export function describeCaps(caps?: Record<string, string>): string {
  const rows = capRows(caps);
  return rows.length ? `默认：${rows.map(row => `${row.key} ${row.value}`).join("、")}` : "默认不限";
}
