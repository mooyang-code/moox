import type { OrderSettings } from "@/api/trade/settings";

/** 每小时上限里的一行：标的 ID（或 *）和金额。 */
export interface CapRow {
  key: string;
  value: string;
}

export interface OrderSettingsModel {
  rebalance_threshold_mode: string;
  rebalance_threshold_ratio: string;
  min_notional_spot: string;
  min_notional_swap: string;
  hourly_cap_spot: CapRow[];
  hourly_cap_swap: CapRow[];
  max_child_notional: string;
  randomize_split: boolean;
  batch_interval_seconds: number;
  order_mode: string;
  slippage_step: string;
  slippage_max: string;
  max_attempts: number;
  resting_ratio: string;
  resting_ttl_seconds: number;
}

export const thresholdModeOptions = [
  { value: "TARGET_RATIO", label: "按目标数量：差额不超过目标数量 × 比例就不调" },
  { value: "POSITION_RATIO", label: "按持仓金额：调仓金额低于持仓金额 × 比例就不调" },
  { value: "EQUITY_RATIO", label: "按组合权益：调仓金额低于权益 × 比例就不调" },
  { value: "ALWAYS", label: "每期都调" }
];

export const orderModeOptions = [
  { value: "PSEUDO_MARKET", label: "伪市价单（限价 + IOC，滑点逐次放大）" },
  { value: "MARKET", label: "市价单" }
];

function capRows(caps?: Record<string, string>): CapRow[] {
  return Object.entries(caps || {})
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([key, value]) => ({ key, value }));
}

/**
 * 设置换成表单。Trade 返回的是已经补齐默认值的有效设置；没有设置（读取出错，此时禁止保存）时各项留空。
 * 前端不保存默认值副本：默认值、取值区间都以 Trade 的 domain/ordersettings 为准。
 */
export function orderSettingsToModel(settings?: Partial<OrderSettings>): OrderSettingsModel {
  return {
    rebalance_threshold_mode: settings?.rebalance_threshold_mode ?? "",
    rebalance_threshold_ratio: settings?.rebalance_threshold_ratio ?? "",
    min_notional_spot: settings?.min_notional_spot ?? "",
    min_notional_swap: settings?.min_notional_swap ?? "",
    hourly_cap_spot: capRows(settings?.hourly_cap_spot),
    hourly_cap_swap: capRows(settings?.hourly_cap_swap),
    max_child_notional: settings?.max_child_notional ?? "",
    randomize_split: settings?.randomize_split ?? false,
    batch_interval_seconds: settings?.batch_interval_seconds ?? 0,
    order_mode: settings?.order_mode ?? "",
    slippage_step: settings?.slippage_step ?? "",
    slippage_max: settings?.slippage_max ?? "",
    max_attempts: settings?.max_attempts ?? 0,
    resting_ratio: settings?.resting_ratio ?? "",
    resting_ttl_seconds: settings?.resting_ttl_seconds ?? 0
  };
}

/**
 * 提交前只查每小时上限里重复的标的：两行写成同一个键，提交成对象时后一行会悄悄盖掉前一行。
 * 标的写法、金额和其他各项的取值区间由 Trade 校验，保存失败时显示它的原因。
 */
export function validateOrderSettingsModel(model: OrderSettingsModel, stockOnly = false): string {
  // A 股组合只有一组上限（走 hourly_cap_spot），提示里不带市场名
  for (const [rows, label] of [
    [model.hourly_cap_spot, stockOnly ? "" : "现货"],
    [model.hourly_cap_swap, "合约"]
  ] as const) {
    const seen = new Set<string>();
    for (const row of rows) {
      const key = row.key.trim().toUpperCase();
      if (seen.has(key)) return `${label}每小时上限的标的 ${key || "（空）"} 重复`;
      seen.add(key);
    }
  }
  return "";
}

function capsRequest(rows: CapRow[]): Record<string, string> | undefined {
  if (rows.length === 0) return undefined;
  return Object.fromEntries(rows.map(row => [row.key.trim().toUpperCase(), row.value.trim()]));
}

export function buildOrderSettingsRequest(model: OrderSettingsModel): OrderSettings {
  return {
    rebalance_threshold_mode: model.rebalance_threshold_mode,
    rebalance_threshold_ratio: model.rebalance_threshold_ratio.trim(),
    min_notional_spot: model.min_notional_spot.trim(),
    min_notional_swap: model.min_notional_swap.trim(),
    hourly_cap_spot: capsRequest(model.hourly_cap_spot),
    hourly_cap_swap: capsRequest(model.hourly_cap_swap),
    max_child_notional: model.max_child_notional.trim(),
    randomize_split: model.randomize_split,
    batch_interval_seconds: model.batch_interval_seconds,
    order_mode: model.order_mode,
    slippage_step: model.slippage_step.trim(),
    slippage_max: model.slippage_max.trim(),
    max_attempts: model.max_attempts,
    resting_ratio: model.resting_ratio.trim(),
    resting_ttl_seconds: model.resting_ttl_seconds
  };
}
