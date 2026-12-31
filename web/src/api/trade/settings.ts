import { call } from "@/api/http";
import type { LogicalAccount, RetInfo } from "./types";

/** 组合账户的下单设置，数值用字符串；字段含义见 Trade 的 domain/ordersettings。 */
export interface OrderSettings {
  /** TARGET_RATIO | POSITION_RATIO | EQUITY_RATIO | ALWAYS */
  rebalance_threshold_mode: string;
  rebalance_threshold_ratio: string;
  min_notional_spot: string;
  min_notional_swap: string;
  max_child_notional: string;
  randomize_split: boolean;
  /** 0 表示用默认批间隔 */
  batch_interval_seconds: number;
  /** MARKET | PSEUDO_MARKET */
  order_mode: string;
  slippage_step: string;
  slippage_max: string;
  max_attempts: number;
  resting_ratio: string;
  /** 0 表示挂单保留到下一份目标到达为止 */
  resting_ttl_seconds: number;
  /** 允许普通建仓（0 → 非 0）先挂单 */
  resting_allow_open: boolean;
  /** 允许普通清仓（目标为 0 或标的不在目标里）先挂单；会延迟策略止损出场 */
  resting_allow_close: boolean;
}

/** 组合账户的资金设置，数值用字符串；字段含义见 Trade 的 domain/fundsettings。 */
export interface FundSettings {
  reserve_ratio: string;
  bnb_discount: boolean;
  bnb_reserve_amount: string;
  dust_convert_enabled: boolean;
  /** 0 表示默认 15 天 */
  dust_convert_interval_days: number;
  /** 稳定币及目标比例：必须含 USDT，比例之和为 1 */
  stablecoin_margin?: Record<string, string>;
  /** 保证金币及配置的固定 U 值 */
  margin_coins?: Record<string, string>;
  arbitrage_base_assets?: string[];
}

interface SettingsResponse {
  ret_info: RetInfo;
  logical_account: LogicalAccount;
}

/** 提交空设置（{}）即按 Trade 的默认值重置。 */
export function updateLogicalAccountOrderSettings(logical_account_id: string, settings: Partial<OrderSettings>) {
  return call<{ logical_account_id: string; settings: Partial<OrderSettings> }, SettingsResponse>(
    "trade",
    "UpdateLogicalAccountOrderSettings",
    { logical_account_id, settings }
  );
}

/** 提交空设置（{}）即按 Trade 的默认值重置。 */
export function updateLogicalAccountFundSettings(logical_account_id: string, settings: Partial<FundSettings>) {
  return call<{ logical_account_id: string; settings: Partial<FundSettings> }, SettingsResponse>(
    "trade",
    "UpdateLogicalAccountFundSettings",
    { logical_account_id, settings }
  );
}
