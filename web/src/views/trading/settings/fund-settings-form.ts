import type { FundSettings } from "@/api/trade/settings";
import { percentToRatio, ratioToPercent } from "@/utils/decimal";

/** 资产加一个数值的一行：稳定币的目标比例（百分数），或保证金币的配置值。 */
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
}

/** 哪些项在表单里显示：BNB、小额兑换、稳定币保证金只对币安实盘组合生效，模拟盘和含非币安成员的组合不显示。 */
export interface FundFormScope {
  /** 模拟盘组合没有资金维护任务 */
  paper?: boolean;
  /** 含非币安成员：BNB 与稳定币相关项只适用于币安 */
  nonBinance?: boolean;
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

function rows(values?: Record<string, string>): AssetRow[] {
  return Object.entries(values || {})
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([asset, value]) => ({ asset, value }));
}

/** 直接用 Trade 返回的有效设置（已补齐默认值）；没有设置（读取出错，此时禁止保存）时各项留空，前端不存默认值副本。 */
export function fundSettingsToModel(settings?: Partial<FundSettings>): FundSettingsModel {
  const value = settings || {};
  return {
    reserve_ratio: ratioToPercent(value.reserve_ratio ?? ""),
    bnb_discount: Boolean(value.bnb_discount),
    bnb_reserve_amount: value.bnb_reserve_amount ?? "",
    dust_convert_enabled: Boolean(value.dust_convert_enabled),
    dust_convert_interval_days: value.dust_convert_interval_days ?? 0,
    stablecoin_margin: rows(value.stablecoin_margin).map(row => ({ ...row, value: ratioToPercent(row.value) })),
    margin_coins: rows(value.margin_coins),
    arbitrage_base_assets: (value.arbitrage_base_assets || []).join(", ")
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

/** 币安实盘专属项（BNB、小额兑换、稳定币保证金）不显示时不带（Trade 对缺省项按默认值生效），不带过期的旧值。 */
export function buildFundSettingsRequest(model: FundSettingsModel, scope: FundFormScope = {}): FundSettings {
  const base = parseAssetList(model.arbitrage_base_assets);
  const liveOnly = showsLiveOnlyFields(scope);
  return {
    reserve_ratio: percentToRatio(model.reserve_ratio),
    bnb_discount: liveOnly && model.bnb_discount,
    bnb_reserve_amount: liveOnly ? model.bnb_reserve_amount.trim() : "",
    dust_convert_enabled: liveOnly && model.dust_convert_enabled,
    dust_convert_interval_days: liveOnly ? model.dust_convert_interval_days : 0,
    stablecoin_margin: liveOnly
      ? recordOf(model.stablecoin_margin.map(row => ({ ...row, value: percentToRatio(row.value) })))
      : undefined,
    margin_coins: recordOf(model.margin_coins),
    arbitrage_base_assets: base.length > 0 ? base : undefined
  };
}
