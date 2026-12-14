import type { CrossAccountExposureItem, LogicalAccount } from "@/api/trade/types";
import { logicalInEnvironment, type Environment } from "@/components/trade-confirm/environment";
import { parseOptionalNumber } from "./shared/performance-model";

export function isCryptoSpace(spaceId: string | undefined): boolean {
  return (spaceId || "").trim().toLowerCase() === "crypto";
}

/** 当前环境下出现过的结算币列表（排序去重），用于环境维度敞口与盈亏贡献榜过滤。 */
export function settlementOptionsForEnv(logicals: readonly LogicalAccount[], env: Environment): string[] {
  const set = new Set<string>();
  for (const item of logicals) {
    if (logicalInEnvironment(item, env) && item.settlement_asset) {
      set.add(item.settlement_asset);
    }
  }
  return Array.from(set).sort();
}

/** 表格行内横条的满刻度（占权益比例）：最大占比与提醒线的 1.25 倍中较大的一个，至少 10%，提醒线始终画得下。 */
export function exposureBarScale(items: readonly CrossAccountExposureItem[] | undefined, threshold: number | null): number {
  const ratios = (items || []).map(item => Math.abs(parseOptionalNumber(item.equity_ratio) ?? 0));
  return Math.max(0.1, (threshold ?? 0) * 1.25, ...ratios);
}

/** 以 0 为中线的横条：多头向右、空头向左；half 是中线到一端的像素宽。没有占比时不画。 */
export function exposureBarGeometry(
  ratio: number | null,
  scale: number,
  half: number
): { x: number; width: number; long: boolean } | null {
  if (ratio === null || !Number.isFinite(ratio) || scale <= 0) return null;
  const width = Math.min(Math.abs(ratio) / scale, 1) * half;
  return { x: ratio >= 0 ? half : half - width, width, long: ratio >= 0 };
}
