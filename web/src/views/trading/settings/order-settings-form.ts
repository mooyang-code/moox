import type { OrderSettings } from "@/api/trade/settings";
import { percentToRatio, ratioToPercent } from "@/utils/decimal";

/** 表单里的值：比例、滑点、挂单比例是百分数，提交时换回小数。 */
export interface OrderSettingsModel {
  rebalance_threshold_mode: string;
  rebalance_threshold_ratio: string;
  min_notional_spot: string;
  min_notional_swap: string;
  max_child_notional: string;
  randomize_split: boolean;
  batch_interval_seconds: number;
  order_mode: string;
  slippage_step: string;
  slippage_max: string;
  max_attempts: number;
  resting_ratio: string;
  resting_ttl_seconds: number;
  resting_allow_open: boolean;
  resting_allow_close: boolean;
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

/**
 * 设置换成表单。Trade 返回的是已经补齐默认值的有效设置；没有设置（读取出错，此时禁止保存）时各项留空。
 * 前端不保存默认值副本：默认值、取值区间都以 Trade 的 domain/ordersettings 为准。
 */
export function orderSettingsToModel(settings?: Partial<OrderSettings>): OrderSettingsModel {
  return {
    rebalance_threshold_mode: settings?.rebalance_threshold_mode ?? "",
    rebalance_threshold_ratio: ratioToPercent(settings?.rebalance_threshold_ratio ?? ""),
    min_notional_spot: settings?.min_notional_spot ?? "",
    min_notional_swap: settings?.min_notional_swap ?? "",
    max_child_notional: settings?.max_child_notional ?? "",
    randomize_split: settings?.randomize_split ?? false,
    batch_interval_seconds: settings?.batch_interval_seconds ?? 0,
    order_mode: settings?.order_mode ?? "",
    slippage_step: ratioToPercent(settings?.slippage_step ?? ""),
    slippage_max: ratioToPercent(settings?.slippage_max ?? ""),
    max_attempts: settings?.max_attempts ?? 0,
    resting_ratio: ratioToPercent(settings?.resting_ratio ?? ""),
    resting_ttl_seconds: settings?.resting_ttl_seconds ?? 0,
    resting_allow_open: settings?.resting_allow_open ?? false,
    resting_allow_close: settings?.resting_allow_close ?? false
  };
}

export function buildOrderSettingsRequest(model: OrderSettingsModel): OrderSettings {
  return {
    rebalance_threshold_mode: model.rebalance_threshold_mode,
    rebalance_threshold_ratio: percentToRatio(model.rebalance_threshold_ratio),
    min_notional_spot: model.min_notional_spot.trim(),
    min_notional_swap: model.min_notional_swap.trim(),
    max_child_notional: model.max_child_notional.trim(),
    randomize_split: model.randomize_split,
    batch_interval_seconds: model.batch_interval_seconds,
    order_mode: model.order_mode,
    slippage_step: percentToRatio(model.slippage_step),
    slippage_max: percentToRatio(model.slippage_max),
    max_attempts: model.max_attempts,
    resting_ratio: percentToRatio(model.resting_ratio),
    resting_ttl_seconds: model.resting_ttl_seconds,
    resting_allow_open: model.resting_allow_open,
    resting_allow_close: model.resting_allow_close
  };
}
