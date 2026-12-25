import type { GetPortfolioPerformanceRsp, LogicalAccount } from "@/api/trade";
import { environmentMenus, logicalEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { fmtMoney, fmtPercent, fmtSigned } from "@/views/trading/accounts/shared/format";
import { periodReturnOf } from "@/views/trading/accounts/shared/performance-model";
import type { KpiCard } from "./home-model";

/** 首页只看一个环境、一种结算币的组合合计：有实盘看实盘，否则看模拟盘，再否则看测试账户。 */
export interface EquityScope {
  env: Environment;
  asset: string;
  /** 权益合计；一个组合都还没同步出权益时为 null。 */
  equity: number | null;
  /** 没算进合计的组合数：结算币不同，或还没同步出权益。 */
  excluded: number;
  /** 被风控限制开仓的组合数。 */
  restricted: number;
}

const ENV_ORDER: Environment[] = ["prod", "paper", "testnet"];

export function equityScope(logicals: LogicalAccount[]): EquityScope | null {
  for (const env of ENV_ORDER) {
    // 没有成员的组合还没定下环境，不算
    const combos = logicals.filter(item => logicalEnvironment(item) === env && item.members?.length);
    if (!combos.length) continue;
    // 同一环境里结算币不同的组合不能相加，取组合最多的那种
    const byAsset = new Map<string, LogicalAccount[]>();
    for (const item of combos) byAsset.set(item.settlement_asset, [...(byAsset.get(item.settlement_asset) || []), item]);
    const [asset, items] = [...byAsset].sort((a, b) => b[1].length - a[1].length)[0];
    const values = items.map(item => item.total_equity).filter((value): value is string => Boolean(value));
    return {
      env,
      asset,
      equity: values.length ? values.reduce((sum, value) => sum + Number(value), 0) : null,
      excluded: combos.length - values.length,
      restricted: combos.filter(item => item.risk_restricted).length
    };
  }
  return null;
}

export function equityCard(input: {
  loaded: boolean;
  error: string;
  scope: EquityScope | null;
  performance: GetPortfolioPerformanceRsp | null;
}): KpiCard {
  const { scope } = input;
  const day = periodReturnOf(input.performance?.period_returns, "1d");
  const card = {
    key: "equity",
    label: "组合权益",
    icon: "icon-safe",
    target: environmentMenus[scope?.env ?? "paper"].path,
    hint: "当前空间全部组合的权益合计；有实盘时只算实盘，没有实盘时算模拟盘；结算币不同或还没同步出权益的组合不算"
  };
  if (!scope)
    return {
      ...card,
      tone: "idle",
      value: "—",
      unit: "",
      note: input.error ? "读取失败" : input.loaded ? "还没有组合账户" : "读取中"
    };
  const profit = input.error
    ? input.performance
      ? "读取失败，显示的是上一次的数"
      : "近 1 天收益读取失败"
    : day?.return_rate
      ? `近 1 天 ${fmtSigned(day.net_pnl)}（${fmtPercent(Number(day.return_rate))}）`
      : "近 1 天收益暂无";
  const partial = scope.equity !== null && scope.excluded ? `，另有 ${scope.excluded} 个组合没算进来` : "";
  return {
    ...card,
    label: `组合权益 · ${environmentMenus[scope.env].title}`,
    tone: scope.restricted ? "bad" : "idle",
    value: fmtMoney(scope.equity),
    unit: scope.equity === null ? "" : ` ${scope.asset}`,
    note: scope.restricted ? `${scope.restricted} 个组合被风控限制开仓` : profit + partial
  };
}
