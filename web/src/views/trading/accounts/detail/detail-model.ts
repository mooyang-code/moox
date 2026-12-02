import type { LogicalAccount, LogicalAccountTarget, OperatorAction, TradingAccount } from "@/api/trade";
import type { PositionSnapshot } from "../shared/position-snapshot";

export const detailTabs = [
  { key: "overview", label: "概览" },
  { key: "positions", label: "持仓与目标" },
  { key: "trades", label: "交易记录" },
  { key: "cashflows", label: "出入金" },
  { key: "settings", label: "成员与设置" }
] as const;

export type DetailTab = (typeof detailTabs)[number]["key"];

/** 交易记录页签里的三种记录：订单、成交、资金流水。 */
export const tradeKinds = [
  { key: "orders", label: "订单" },
  { key: "fills", label: "成交" },
  { key: "ledger", label: "资金流水" }
] as const;

export type TradeKind = (typeof tradeKinds)[number]["key"];

/** 订单、成交、资金流水原来各是一个页签，旧链接（?tab=orders 等）落到交易记录里对应的那种记录。 */
export function legacyTradeKind(value: unknown): TradeKind | null {
  return tradeKinds.find(item => item.key === value)?.key ?? null;
}

export function tabFromQuery(value: unknown): DetailTab {
  if (legacyTradeKind(value)) return "trades";
  return detailTabs.find(item => item.key === value)?.key ?? "overview";
}

export function tradeKindFromQuery(value: unknown): TradeKind {
  return legacyTradeKind(value) ?? "orders";
}

function num(value: string | undefined): number {
  const n = Number(value);
  return Number.isFinite(n) ? n : 0;
}

function optionalNum(value: string | undefined): number | null {
  if (value === undefined || value === "") return null;
  const n = Number(value);
  return Number.isFinite(n) ? n : null;
}

/** 组合权益合计：直接读后端汇总的 total_equity；未同步时为空，区分于权益为零。 */
export function logicalEquity(logical: Pick<LogicalAccount, "total_equity"> | null | undefined): number | null {
  return optionalNum(logical?.total_equity);
}

export interface MemberTotals {
  available: number | null;
  margin: number;
  unrealizedPnl: number;
}

/** 启用成员的可用资金、保证金与未实现盈亏合计（总权益直接使用后端汇总的 logical.total_equity）。 */
export function memberTotals(accounts: readonly TradingAccount[]): MemberTotals {
  // 后端总会带 snapshot，首次同步前里面的可用资金与权益为空串：按没读到算，不当成 0
  const withSnapshot = accounts.filter(item => item.snapshot?.available_funds || item.snapshot?.equity);
  return {
    available: withSnapshot.length ? withSnapshot.reduce((sum, item) => sum + num(item.snapshot?.available_funds), 0) : null,
    margin: withSnapshot.reduce((sum, item) => sum + num(item.snapshot?.used_margin), 0),
    unrealizedPnl: withSnapshot.reduce((sum, item) => sum + num(item.snapshot?.unrealized_pnl), 0)
  };
}

/** 清仓预览：要平掉的持仓个数和价值（永续取标记价，现货取估值）。accountId 为空表示整个组合。 */
export function flattenPreview(snapshot: PositionSnapshot, accountId?: string) {
  const swaps = snapshot.swapPositions.filter(item => !accountId || item.trading_account_id === accountId);
  const spots = snapshot.spotHoldings.filter(
    item => item.instrument_id && Number(item.signed_quantity) !== 0 && (!accountId || item.trading_account_id === accountId)
  );
  const value =
    swaps.reduce((sum, item) => sum + Math.abs(num(item.signed_quantity) * num(item.mark_price)), 0) +
    spots.reduce((sum, item) => sum + Math.abs(num(item.market_value)), 0);
  return { positions: swaps.length + spots.length, value };
}

export function targetExpired(target: LogicalAccountTarget | null, now = Date.now()): boolean {
  if (!target) return false;
  const validUntil = Number(target.valid_until);
  return target.status === "EXPIRED" || (Number.isFinite(validUntil) && validUntil > 0 && validUntil <= now);
}

/** 清仓动作进度：撤单和平仓各完成多少没有逐项数据，页头只显示动作状态和各执行账户的结果。 */
export function isFlattenRunning(action: OperatorAction | null): boolean {
  return Boolean(action && action.action_type === "FLATTEN" && action.status === "RUNNING");
}

/** 刷新页面后接回跟踪：最近的人工操作里还在进行中的那一个（记录按时间倒序）。 */
export function runningAction(actions: OperatorAction[] | undefined): OperatorAction | null {
  return (actions || []).find(action => action.status === "RUNNING") ?? null;
}

/** 订单状态的配色：订单列表和订单详情共用。 */
export function orderStateTone(state: string): "ok" | "bad" | "warn" | "run" | "" {
  switch (state) {
    case "FILLED":
      return "ok";
    case "REJECTED":
    case "EXPIRED":
      return "bad";
    case "PARTIALLY_FILLED":
    case "CANCELING":
    case "SUBMIT_UNKNOWN":
    case "CANCEL_UNKNOWN":
      return "warn";
    case "CANCELED":
    case "PARTIALLY_CANCELED":
      return "";
    default:
      return "run";
  }
}
