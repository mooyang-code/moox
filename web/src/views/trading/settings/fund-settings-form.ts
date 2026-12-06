import type { FundSettings } from "@/api/trade/settings";

/** 资产加一个数值的一行：稳定币的目标比例，或保证金币的配置值。 */
export interface AssetRow {
  asset: string;
  value: string;
}

export interface FundSettingsModel {
  reserve_ratio: string;
  bnb_discount: boolean;
  bnb_reserve_amount: string;
  dust_convert_enabled: boolean;
  dust_convert_interval_days: number;
  stablecoin_margin: AssetRow[];
  margin_coins: AssetRow[];
  /** 套利底仓，逗号或空格分隔 */
  arbitrage_base_assets: string;
  /** 以下三项空表示由 Trade 取默认值 */
  margin_ratio_threshold: string;
  unified_mmr_threshold: string;
  margin_reduce_ratio: string;
  margin_monitor_disabled: boolean;
}

/**
 * 哪些项在表单里显示：BNB、小额兑换、稳定币保证金只对币安实盘组合生效，模拟盘和含非币安成员的组合不显示；
 * 保证金率监控是否适用由 Trade 在 LogicalAccount.margin_monitor_applicable 上给出，前端不另判。
 */
export interface FundFormScope {
  /** 模拟盘组合没有资金维护任务 */
  paper?: boolean;
  /** 含非币安成员：BNB 与稳定币相关项只适用于币安 */
  nonBinance?: boolean;
  /** LogicalAccount.margin_monitor_applicable：只有明确为 true 时显示保证金率监控 */
  marginMonitorApplicable?: boolean;
  /** 组合里有币安普通账户（现货、合约两个钱包；统一账户不算）：BNB 保留金额旁要说明补买只到现货钱包 */
  standardAccount?: boolean;
}

/**
 * BNB 保留金额旁的说明，和后端 fundmaint.BNBBounds 一致：统一账户一个钱包，市值低于“保留金额减 10”才补买到保留金额；
 * 普通账户只补现货钱包，目标和容差都减半（保留金额的一半、5）。组合里没有普通账户时只说统一账户的规则。
 */
export function bnbReserveHints(scope: FundFormScope = {}): string[] {
  const rule = "BNB 市值低于这个金额减 10 时市价补买到这个金额；0 表示不保留。保留期间 BNB 不参与策略持仓";
  if (!showsLiveOnlyFields(scope) || scope.standardAccount !== true) return [rule];
  return [
    `统一账户：${rule}`,
    "普通账户：只补现货钱包，现货钱包 BNB 市值低于这个金额的一半减 5 时补买到这个金额的一半；合约手续费用 BNB 抵扣需要在合约钱包里自行放入 BNB"
  ];
}

export function showsLiveOnlyFields(scope: FundFormScope = {}): boolean {
  return !scope.paper && !scope.nonBinance;
}

/** 保证金率监控是否显示：只看 Trade 给出的适用范围。 */
export function showsMarginMonitor(scope: FundFormScope = {}): boolean {
  return scope.marginMonitorApplicable === true;
}

/** 保证金率监控不显示时给用户的说明；显示时返回空串。模拟盘的整体说明由表单另给，这里也返回空串。 */
export function marginMonitorHiddenNote(scope: FundFormScope = {}): string {
  if (showsMarginMonitor(scope) || scope.paper) return "";
  return "这个组合不在保证金率监控的范围内";
}

/** 监控区块不显示时，这四项不可编辑也不校验，提交时沿用库里已存的值，不能用默认值把它们悄悄重置。 */
export function withStoredMarginMonitor(
  model: FundSettingsModel,
  stored: FundSettings | undefined,
  scope: FundFormScope = {}
): FundSettingsModel {
  if (showsMarginMonitor(scope)) return model;
  const saved = fundSettingsToModel(stored);
  return {
    ...model,
    margin_ratio_threshold: saved.margin_ratio_threshold,
    unified_mmr_threshold: saved.unified_mmr_threshold,
    margin_reduce_ratio: saved.margin_reduce_ratio,
    margin_monitor_disabled: saved.margin_monitor_disabled
  };
}

/** 这次保存会把保证金率监控从开着改成关闭：生产、测试网组合要先确认；模拟盘不监控，不用确认。 */
export function turnsOffMarginMonitor(stored: FundSettings | undefined, next: Partial<FundSettings>, paper: boolean): boolean {
  return !paper && Boolean(next.margin_monitor_disabled) && !stored?.margin_monitor_disabled;
}

function rows(values?: Record<string, string>): AssetRow[] {
  return Object.entries(values || {})
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([asset, value]) => ({ asset, value }));
}

/** 直接用 Trade 返回的有效设置（已补齐默认值）；没有设置（读取出错，此时禁止保存）时各项留空，前端不存默认值副本。 */
export function fundSettingsToModel(settings?: Partial<FundSettings>): FundSettingsModel {
  const value = settings || {};
  return {
    reserve_ratio: value.reserve_ratio ?? "",
    bnb_discount: Boolean(value.bnb_discount),
    bnb_reserve_amount: value.bnb_reserve_amount ?? "",
    dust_convert_enabled: Boolean(value.dust_convert_enabled),
    dust_convert_interval_days: value.dust_convert_interval_days ?? 0,
    stablecoin_margin: rows(value.stablecoin_margin),
    margin_coins: rows(value.margin_coins),
    arbitrage_base_assets: (value.arbitrage_base_assets || []).join(", "),
    margin_ratio_threshold: value.margin_ratio_threshold ?? "",
    unified_mmr_threshold: value.unified_mmr_threshold ?? "",
    margin_reduce_ratio: value.margin_reduce_ratio ?? "",
    margin_monitor_disabled: Boolean(value.margin_monitor_disabled)
  };
}

export function parseAssetList(text: string): string[] {
  return text
    .split(/[\s,，]+/)
    .map(item => item.trim().toUpperCase())
    .filter(Boolean);
}

/**
 * 提交前只检查同一张资产表里有没有重复的资产（转成对象时同名键会被静默覆盖）；取值范围、比例之和、结算币等规则以 Trade 的校验为准。
 * 返回第一条错误，空串表示通过。
 */
export function validateFundSettingsModel(model: FundSettingsModel, scope: FundFormScope = {}): string {
  const groups: Array<[string, AssetRow[]]> = [
    ["稳定币保证金", showsLiveOnlyFields(scope) ? model.stablecoin_margin : []],
    ["保证金币", model.margin_coins]
  ];
  for (const [group, list] of groups) {
    const seen = new Set<string>();
    for (const row of list) {
      const asset = row.asset.trim().toUpperCase();
      if (seen.has(asset)) return `${group}里的资产 ${asset} 重复`;
      seen.add(asset);
    }
  }
  return "";
}

function recordOf(list: AssetRow[]): Record<string, string> | undefined {
  if (list.length === 0) return undefined;
  return Object.fromEntries(list.map(row => [row.asset.trim().toUpperCase(), row.value.trim()]));
}

/** 空串不带这个字段，由 Trade 取默认值。 */
const orUndefined = (value: string): string | undefined => value.trim() || undefined;

/**
 * 币安实盘专属项（BNB、小额兑换、稳定币保证金）不显示时不带（Trade 对缺省项按默认值生效），不带过期的旧值；
 * 保证金率监控四项一律按 model 提交，不显示时调用方先用 withStoredMarginMonitor 换成库里已存的值。
 */
export function buildFundSettingsRequest(model: FundSettingsModel, scope: FundFormScope = {}): FundSettings {
  const base = parseAssetList(model.arbitrage_base_assets);
  const liveOnly = showsLiveOnlyFields(scope);
  return {
    reserve_ratio: model.reserve_ratio.trim(),
    bnb_discount: liveOnly && model.bnb_discount,
    bnb_reserve_amount: liveOnly ? model.bnb_reserve_amount.trim() : "",
    dust_convert_enabled: liveOnly && model.dust_convert_enabled,
    dust_convert_interval_days: liveOnly ? model.dust_convert_interval_days : 0,
    stablecoin_margin: liveOnly ? recordOf(model.stablecoin_margin) : undefined,
    margin_coins: recordOf(model.margin_coins),
    arbitrage_base_assets: base.length > 0 ? base : undefined,
    margin_ratio_threshold: orUndefined(model.margin_ratio_threshold),
    unified_mmr_threshold: orUndefined(model.unified_mmr_threshold),
    margin_reduce_ratio: orUndefined(model.margin_reduce_ratio),
    margin_monitor_disabled: model.margin_monitor_disabled
  };
}
