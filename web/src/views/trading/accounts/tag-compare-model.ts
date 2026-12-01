import type { GetPortfolioPerformanceRsp, LogicalAccount, PortfolioTag } from "@/api/trade/types";
import { logicalInEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { tagsForEnvironment } from "./account-list";
import { parseOptionalNumber, periodReturnOf } from "./shared/performance-model";

export const TAG_COLOR_PRESETS = [
  "#165dff",
  "#00b42a",
  "#ff7d00",
  "#722ed1",
  "#0fc6c2",
  "#f53f3f",
  "#eb2f96",
  "#86909c"
] as const;

export interface CompareTargetOption {
  key: string;
  kind: "tag" | "logical";
  id: string;
  label: string;
  sub: string;
  color?: string;
}

export function buildCompareTargetOptions(
  tags: readonly PortfolioTag[],
  logicals: readonly LogicalAccount[],
  env: Environment
): CompareTargetOption[] {
  const options: CompareTargetOption[] = [];
  for (const tag of tagsForEnvironment(tags, env, false)) {
    const count = tag.logical_account_ids?.length ?? 0;
    if (count === 0) continue;
    options.push({
      key: `tag:${tag.tag_id}`,
      kind: "tag",
      id: tag.tag_id,
      label: `[标签] ${tag.name}`,
      sub: `${count} 个组合 · ${tag.settlement_asset || "—"}`,
      color: tag.color || undefined
    });
  }
  for (const logical of logicals) {
    if (!logicalInEnvironment(logical, env)) continue;
    options.push({
      key: `logical:${logical.logical_account_id}`,
      kind: "logical",
      id: logical.logical_account_id,
      label: logical.name,
      sub: logical.settlement_asset
    });
  }
  return options;
}

/** 校验所选成员组合是否满足同一环境与同一结算币（仅作前端即时提示，后端仍会强校验）。 */
export function checkTagMemberHomogeneity(memberIds: readonly string[], logicals: readonly LogicalAccount[]): string | null {
  if (memberIds.length <= 1) return null;
  const byId = new Map(logicals.map(item => [item.logical_account_id, item]));
  let baseEnv: number | undefined;
  let baseSettlement: string | undefined;
  for (const id of memberIds) {
    const item = byId.get(id);
    if (!item) continue;
    if (baseEnv === undefined) {
      baseEnv = item.environment;
      baseSettlement = item.settlement_asset;
      continue;
    }
    if (item.environment !== baseEnv) {
      return "同一标签内的组合必须属于相同环境（模拟盘 / 测试网 / 生产环境）";
    }
    if (item.settlement_asset !== baseSettlement) {
      return `同一标签内的组合必须使用相同结算币（发现 ${baseSettlement} 与 ${item.settlement_asset}）`;
    }
  }
  return null;
}

export interface CompareMetricsRow {
  key: string;
  label: string;
  kind: "tag" | "logical";
  settlementAsset: string;
  currentNav: number | null;
  return1d: number | null;
  return7d: number | null;
  return30d: number | null;
  return90d: number | null;
  returnAll: number | null;
  currentDrawdown: number | null;
  drawdownExceeded: boolean;
  maxDrawdown: number | null;
  annualizedReturn: number | null;
  sharpeRatio: number | null;
  sortinoRatio: number | null;
  calmarRatio: number | null;
  tradingDays: number;
  insufficientReason: string;
}

export function buildCompareMetricsRow(
  option: Pick<CompareTargetOption, "key" | "label" | "kind">,
  perf: GetPortfolioPerformanceRsp
): CompareMetricsRow {
  const m = perf.metrics;
  return {
    key: option.key,
    label: option.label,
    kind: option.kind,
    settlementAsset: perf.settlement_asset || "",
    currentNav: parseOptionalNumber(perf.current_nav),
    return1d: parseOptionalNumber(periodReturnOf(perf.period_returns, "1d")?.return_rate),
    return7d: parseOptionalNumber(periodReturnOf(perf.period_returns, "7d")?.return_rate),
    return30d: parseOptionalNumber(periodReturnOf(perf.period_returns, "30d")?.return_rate),
    return90d: parseOptionalNumber(periodReturnOf(perf.period_returns, "90d")?.return_rate),
    returnAll: parseOptionalNumber(periodReturnOf(perf.period_returns, "all")?.return_rate),
    currentDrawdown: parseOptionalNumber(m?.current_drawdown),
    drawdownExceeded: Boolean(perf.drawdown_exceeds_threshold),
    maxDrawdown: parseOptionalNumber(m?.max_drawdown),
    annualizedReturn: parseOptionalNumber(m?.annualized_return),
    sharpeRatio: parseOptionalNumber(m?.sharpe_ratio),
    sortinoRatio: parseOptionalNumber(m?.sortino_ratio),
    calmarRatio: parseOptionalNumber(m?.calmar_ratio),
    tradingDays: m?.trading_days ?? 0,
    insufficientReason: m?.insufficient_sample_reason || ""
  };
}
