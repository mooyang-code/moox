import {
  OrderSide,
  TargetLaneState,
  type BlockedTarget,
  type InstrumentQuantity,
  type MarketType,
  type Position,
  type TargetLane
} from "@/api/trade/types";
import { coinOf, marketOfInstrument } from "../shared/markets";
import { decimalAdd, decimalSub } from "../shared/order-rules";

export interface TargetCell {
  /** 目标数量；保持当前持仓时为 null */
  quantity: number | null;
  /** 目标数量的原始小数字符串，算差额用 */
  text: string;
  hold: boolean;
}

export interface CoinRow {
  coin: string;
  targetSpot?: TargetCell;
  targetSwap?: TargetCell;
  actualSpot: number;
  actualSwap: number;
  /** 实际数量的精确小数字符串（与 actualSpot、actualSwap 同口径），算差额用 */
  actualSpotText: string;
  actualSwapText: string;
  /** 按执行账户分开的实际数量（键是执行账户 ID），行内下单默认选持仓最大的账户用 */
  memberSpot: Record<string, number>;
  memberSwap: Record<string, number>;
  /** 实际减目标；这个市场没有目标或保持当前持仓时为 null */
  deviationSpot: number | null;
  deviationSwap: number | null;
  /** 差额的精确小数字符串，行内下单预填数量用，不经过浮点 */
  deviationSpotText: string | null;
  deviationSwapText: string | null;
  /** 现货钱包里这个币的总数，包含不受管理的部分 */
  spotBalance: number;
  /** 股票：可卖数量（扣掉冻结和当日买入）；股票行的目标、实际、偏差记在 Spot 那一列 */
  sellable: number;
  stock: boolean;
  /** 未执行的原因，没有则为空 */
  blockedReason: string;
  /** 被单币每小时上限顺延到下一个整点的说明，没有则为空：不算未执行，状态仍按后端给的结论 */
  deferredReason: string;
  /** 有差额但执行器不会下单的原因（低于最小下单额、不足一手、停牌等），没有则为空 */
  settledReason: string;
  /** 标记价，算市值用；取不到为 0 */
  markSpot: number;
  markSwap: number;
  /** 持仓市值（按标记价，现货加永续的绝对值）；取不到标记价的部分不计 */
  value: number;
  /** 永续开仓均价（多个执行账户按持仓数量加权）；没有永续持仓或取不到为 0 */
  entrySwap: number;
  /** 未实现盈亏：永续持仓的加上现货持币的；都取不到为 null */
  unrealizedPnl: number | null;
  /** 后端说这个市场的差额执行器还会下单，或已挂单等成交；任一为真时整行算未到位，偏差各格按它着色 */
  offSpot: boolean;
  offSwap: boolean;
  /** unknown：后端没给出结论（要用的报价不在缓存里、接口出错，或没给这个标的的 lane） */
  state: "ok" | "off" | "blocked" | "extra" | "unknown";
  /** 相对偏差的最大值，用于排序 */
  worstRatio: number;
}

export interface BuildCoinRowsInput {
  targets: readonly InstrumentQuantity[];
  blocked: readonly BlockedTarget[];
  swapPositions: readonly Position[];
  spotHoldings: readonly Position[];
  /** 目标已收敛：除了还有挂单没成交的，差额只是下不了单的零头，都算到位 */
  converged: boolean;
  /** 后端按标的给的结论（执行器还会不会下单、不下单的原因）；页面只显示，不自己算。目标已收敛又没有挂单、或后端算不出时为空 */
  lanes: readonly TargetLane[];
  /** 有没有策略目标；自主下单的组合没有目标，持仓都不算“不在目标内” */
  hasTarget: boolean;
  /** 目标没有读到过：到没到位都写未知，不能当成没有目标 */
  targetUnread?: boolean;
}

type LaneVerdict = "ok" | "off" | "unknown";

/**
 * 一个市场的结论，只看后端给的 lane，不看合计持仓（两个成员一多一空合计为 0 时后端照样给“还会下单”）。
 * 后端没给这个标的：有目标就是未知；没有目标说明执行器不管它（没有持仓，或是被排除、整项跳过的持仓），不算未到位。
 */
function marketVerdict(lane: TargetLane | undefined, target: TargetCell | undefined): LaneVerdict {
  if (!lane) return target ? "unknown" : "ok";
  const state = lane.state ?? TargetLaneState.UNKNOWN;
  if (state === TargetLaneState.WILL_ORDER || state === TargetLaneState.BLOCKED || state === TargetLaneState.RESTING)
    return "off";
  return state === TargetLaneState.UNKNOWN ? "unknown" : "ok";
}

/** 有差额但执行器不会下单的原因，显示在偏差旁边。市场规则的顺延已经在 blocked_targets 里的，不重复写。 */
function settledText(lane: TargetLane | undefined, deferredReason: string): string {
  switch (lane?.state) {
    case TargetLaneState.BELOW_MIN_NOTIONAL:
      return "差额低于最小下单额";
    case TargetLaneState.BELOW_LOT:
      return "差额不足一手";
    case TargetLaneState.MARKET_DEFERRED:
      return deferredReason ? "" : lane.reason || "暂不可交易";
    case TargetLaneState.BLOCKED:
      return lane.reason || "";
    case TargetLaneState.RESTING:
      return "已挂单，等成交";
    default:
      return "";
  }
}

function blankRow(coin: string): CoinRow {
  return {
    coin,
    actualSpot: 0,
    actualSwap: 0,
    actualSpotText: "0",
    actualSwapText: "0",
    memberSpot: {},
    memberSwap: {},
    deviationSpot: null,
    deviationSwap: null,
    deviationSpotText: null,
    deviationSwapText: null,
    spotBalance: 0,
    sellable: 0,
    stock: false,
    blockedReason: "",
    deferredReason: "",
    settledReason: "",
    markSpot: 0,
    markSwap: 0,
    value: 0,
    entrySwap: 0,
    unrealizedPnl: null,
    offSpot: false,
    offSwap: false,
    state: "ok",
    worstRatio: 0
  };
}

function ratioOf(deviation: number | null, target: TargetCell | undefined, actual: number): number {
  if (deviation === null || !target || target.quantity === null) return 0;
  const base = Math.abs(target.quantity);
  if (base === 0) return actual === 0 ? 0 : 1;
  return Math.abs(deviation) / base;
}

/**
 * 持仓与目标按币合成一行：目标（现货、永续）、实际（现货、永续）、偏差分市场各算各的，
 * 不合成净敞口，对冲的仓位不会互相抵消。
 */
export function buildCoinRows(input: BuildCoinRowsInput): CoinRow[] {
  const rows = new Map<string, CoinRow>();
  const rowOf = (coin: string) => {
    let row = rows.get(coin);
    if (!row) {
      row = blankRow(coin);
      rows.set(coin, row);
    }
    return row;
  };

  for (const target of input.targets) {
    const cell: TargetCell = {
      quantity: target.hold ? null : Number(target.quantity),
      text: target.hold ? "" : target.quantity,
      hold: Boolean(target.hold)
    };
    const row = rowOf(coinOf(target.instrument_id));
    const market = marketOfInstrument(target.instrument_id);
    if (market === "swap") row.targetSwap = cell;
    else row.targetSpot = cell;
    if (market === "equity") row.stock = true;
  }
  for (const item of input.blocked) {
    const row = rowOf(coinOf(item.instrument_id));
    if (item.deferred) row.deferredReason = row.deferredReason ? `${row.deferredReason}；${item.reason}` : item.reason;
    else row.blockedReason = row.blockedReason ? `${row.blockedReason}；${item.reason}` : item.reason;
  }
  // 永续开仓均价按持仓数量加权：每个币累计 数量×均价 和 数量
  const entryCost = new Map<CoinRow, { cost: number; size: number }>();
  const pnlMissing = new Set<CoinRow>();
  for (const position of input.swapPositions) {
    const row = rowOf(coinOf(position.instrument_id));
    const size = Math.abs(Number(position.signed_quantity)) || 0;
    const entry = Number(position.entry_price) || 0;
    if (size && entry) {
      const sum = entryCost.get(row) ?? { cost: 0, size: 0 };
      entryCost.set(row, { cost: sum.cost + size * entry, size: sum.size + size });
    }
    addPnl(row, Number(position.signed_quantity), position.unrealized_pnl, pnlMissing);
    row.actualSwap += Number(position.signed_quantity);
    row.actualSwapText = decimalAdd(row.actualSwapText, position.signed_quantity);
    row.markSwap ||= Number(position.mark_price) || 0;
    addMember(row.memberSwap, position.trading_account_id, Number(position.signed_quantity));
  }
  for (const holding of input.spotHoldings) {
    const row = rowOf(holding.asset || coinOf(holding.instrument_id));
    const quantity = Number(holding.signed_quantity);
    row.spotBalance += quantity;
    if (holding.instrument_id) {
      row.actualSpot += quantity;
      row.actualSpotText = decimalAdd(row.actualSpotText, holding.signed_quantity);
      row.sellable += Number(holding.sellable || 0);
      row.markSpot ||= Number(holding.mark_price) || 0;
      addPnl(row, quantity, holding.unrealized_pnl, pnlMissing);
      addMember(row.memberSpot, holding.trading_account_id, quantity);
      if (marketOfInstrument(holding.instrument_id) === "equity") row.stock = true;
    }
  }

  // 后端的结论按内部标的 ID 给，这里按（币，市场）对到行上
  const lanes = new Map<string, TargetLane>();
  for (const lane of input.lanes)
    lanes.set(`${coinOf(lane.instrument_id)}|${marketOfInstrument(lane.instrument_id) === "swap" ? "swap" : "spot"}`, lane);
  const result: CoinRow[] = [];
  for (const row of rows.values()) {
    const entry = entryCost.get(row);
    if (entry) row.entrySwap = entry.cost / entry.size;
    if (pnlMissing.has(row)) row.unrealizedPnl = null;
    row.value = Math.abs(row.actualSwap) * row.markSwap + Math.abs(row.actualSpot) * row.markSpot;
    if (row.targetSpot && row.targetSpot.quantity !== null) {
      row.deviationSpot = row.actualSpot - row.targetSpot.quantity;
      row.deviationSpotText = decimalSub(row.actualSpotText, row.targetSpot.text);
    }
    if (row.targetSwap && row.targetSwap.quantity !== null) {
      row.deviationSwap = row.actualSwap - row.targetSwap.quantity;
      row.deviationSwapText = decimalSub(row.actualSwapText, row.targetSwap.text);
    }
    const hasAnyTarget = Boolean(row.targetSpot || row.targetSwap);
    // 目标之外的持仓也要列出：其中受管的现货会被执行器按目标 0 卖掉，永续有仓位也一样。
    const listed = hasAnyTarget || row.blockedReason || row.deferredReason || row.actualSwap !== 0 || row.actualSpot !== 0;
    if (!listed) continue;
    row.worstRatio = Math.max(
      ratioOf(row.deviationSpot, row.targetSpot, row.actualSpot),
      ratioOf(row.deviationSwap, row.targetSwap, row.actualSwap)
    );
    // 没有任何目标的行不按市场判断：策略组合里标为不在目标内，自主下单的组合没有目标
    let unknown = false;
    const resting = (lane?: TargetLane) => (lane?.state === TargetLaneState.RESTING ? lane : undefined);
    let laneSpot = lanes.get(`${row.coin}|spot`);
    let laneSwap = lanes.get(`${row.coin}|swap`);
    // 目标已收敛时只看还有挂单没成交的
    if (input.converged) [laneSpot, laneSwap] = [resting(laneSpot), resting(laneSwap)];
    if (hasAnyTarget && (!input.converged || laneSpot || laneSwap)) {
      const spot = marketVerdict(laneSpot, row.targetSpot);
      const swap = marketVerdict(laneSwap, row.targetSwap);
      row.offSpot = spot === "off";
      row.offSwap = swap === "off";
      unknown = !input.converged && (spot === "unknown" || swap === "unknown");
      row.settledReason = [settledText(laneSpot, row.deferredReason), settledText(laneSwap, row.deferredReason)]
        .filter(Boolean)
        .join("；");
    }
    if (row.blockedReason) row.state = "blocked";
    else if (!hasAnyTarget && input.hasTarget) row.state = "extra";
    else if (row.offSpot || row.offSwap) row.state = "off";
    else if (unknown || input.targetUnread) row.state = "unknown";
    else row.state = "ok";
    result.push(row);
  }
  return result.sort((a, b) => stateOrder(a) - stateOrder(b) || b.worstRatio - a.worstRatio || a.coin.localeCompare(b.coin));
}

function stateOrder(row: CoinRow): number {
  return { blocked: 0, off: 1, unknown: 2, extra: 3, ok: 4 }[row.state];
}

/**
 * 累计一条持仓的未实现盈亏。接口没给这个数（实盘的现货持币没有）时记进 missing：
 * 这一行只要有一条持仓缺盈亏，整行就显示“—”，不能只拿另一条腿的盈亏当成整行的。
 */
function addPnl(row: CoinRow, quantity: number, value: string | undefined, missing: Set<CoinRow>) {
  if (!quantity) return;
  const amount = value === undefined || value === "" ? NaN : Number(value);
  if (!Number.isFinite(amount)) missing.add(row);
  else row.unrealizedPnl = (row.unrealizedPnl ?? 0) + amount;
}

function addMember(members: Record<string, number>, accountId: string, quantity: number) {
  if (!accountId || !quantity) return;
  members[accountId] = (members[accountId] ?? 0) + quantity;
}

/**
 * 行内下单默认的执行账户：候选账户里（调用方按启用、开通了该市场筛好，保持原来的顺序）这个市场持仓绝对值最大的；
 * 一样大时取靠前的。候选账户都没有持仓时返回 undefined，由调用方按原来的选法取第一个候选。
 * 多成员组合里卖出差额要在持仓所在的账户上下，否则会在别的账户上开出反向仓。
 */
export function largestHolder(row: CoinRow, market: MarketType, candidates: readonly string[]): string | undefined {
  const members = market === "swap" ? row.memberSwap : row.memberSpot;
  let best: string | undefined;
  let size = 0;
  for (const accountId of candidates) {
    const held = Math.abs(members[accountId] ?? 0);
    if (held > size) {
      best = accountId;
      size = held;
    }
  }
  return best;
}

export interface OrderHint {
  market: MarketType;
  instrumentId: string;
  /** 与目标有差额时预填的方向：差额为负要买入，为正要卖出；没有目标或保持当前持仓时为空 */
  side?: typeof OrderSide.BUY | typeof OrderSide.SELL;
  /** 与目标的差额（绝对值） */
  quantity?: string;
}

/** 差额不为零时预填方向和数量：差额为负要买入，为正要卖出，数量是差额的绝对值（精确小数）。 */
function setDeviation(hint: OrderHint, deviation: string | null) {
  if (deviation === null || deviation === "0") return;
  hint.side = deviation.startsWith("-") ? OrderSide.BUY : OrderSide.SELL;
  hint.quantity = deviation.replace(/^-/, "");
}

/**
 * 行内下单的入口：现货、永续各一个（有目标或有持仓的市场才给），带上市场和与目标的差额。
 * 币和计价币拼出内部标的 ID，两个市场都有目标时不会只能下永续。
 */
export function rowOrderHints(row: CoinRow, quote: string): OrderHint[] {
  const hints: OrderHint[] = [];
  // 股票的标的 ID 就是代码本身（600519.XSHG），只有一个市场
  if (row.stock) {
    if (!row.targetSpot && row.actualSpot === 0) return hints;
    const hint: OrderHint = { market: "equity", instrumentId: row.coin };
    setDeviation(hint, row.deviationSpotText);
    return [hint];
  }
  const markets = [
    { market: "spot" as const, target: row.targetSpot, actual: row.actualSpot, deviation: row.deviationSpotText, suffix: "SPOT" },
    { market: "swap" as const, target: row.targetSwap, actual: row.actualSwap, deviation: row.deviationSwapText, suffix: "SWAP" }
  ];
  for (const item of markets) {
    if (!item.target && item.actual === 0) continue;
    const hint: OrderHint = { market: item.market, instrumentId: `${row.coin}-${quote}-${item.suffix}` };
    setDeviation(hint, item.deviation);
    hints.push(hint);
  }
  return hints;
}

/** 目标里涉及的币的个数：同一个币的现货、永续目标算一个。 */
export function targetCoinCount(targets: readonly InstrumentQuantity[]): number {
  return new Set(targets.map(item => coinOf(item.instrument_id))).size;
}

export type PositionFilter = "all" | "off" | "holding";

export function filterCoinRows(rows: readonly CoinRow[], filter: PositionFilter, search: string): CoinRow[] {
  const keyword = search.trim().toUpperCase();
  return rows.filter(row => {
    if (keyword && !row.coin.includes(keyword)) return false;
    if (filter === "off") return row.state !== "ok";
    if (filter === "holding") return row.actualSpot !== 0 || row.actualSwap !== 0;
    return true;
  });
}

/** 这些行里有没有现货（或股票）一侧的内容：都没有时页面不显示现货各列。 */
export function hasSpotSide(rows: readonly CoinRow[]): boolean {
  return rows.some(row => row.targetSpot || row.actualSpot !== 0 || row.spotBalance !== 0);
}

/** 这些行里有没有永续一侧的内容。 */
export function hasSwapSide(rows: readonly CoinRow[]): boolean {
  return rows.some(row => row.targetSwap || row.actualSwap !== 0);
}

/** 显示用：浮点相减的误差只留 8 位有效数字。 */
export function cleanNumber(value: number): number {
  return Number(value.toPrecision(8));
}

/** 差额的一行：某个市场还差买或卖多少（数量与按标记价折算的金额）。 */
export interface GapLine {
  market: "spot" | "swap";
  /** 还差买（实际少于目标）或还差卖 */
  side: "buy" | "sell";
  quantity: number;
  /** 按标记价折算的金额；取不到标记价时为空 */
  amount: number | null;
  /** 后端说执行器还会对这个市场下单（未到位）；为假时只是零头或不下单的差额 */
  off: boolean;
}

/** 每个市场与目标的差额，按金额写“还差买/还差卖”；保持当前持仓、没有差额的市场不列。 */
export function gapLines(row: CoinRow): GapLine[] {
  const lines: GapLine[] = [];
  const items = [
    { market: "spot" as const, deviation: row.deviationSpot, mark: row.markSpot, off: row.offSpot },
    { market: "swap" as const, deviation: row.deviationSwap, mark: row.markSwap, off: row.offSwap }
  ];
  for (const item of items) {
    if (item.deviation === null) continue;
    const quantity = Math.abs(cleanNumber(item.deviation));
    if (quantity === 0) continue;
    lines.push({
      market: item.market,
      side: item.deviation < 0 ? "buy" : "sell",
      quantity,
      amount: item.mark > 0 ? quantity * item.mark : null,
      off: item.off
    });
  }
  return lines;
}

/** 持仓页顶部的一行汇总：持仓币数、多头与空头名义（现货算多头，永续按方向），未到位个数与还差的金额。 */
export interface PositionSummary {
  holding: number;
  longNotional: number;
  shortNotional: number;
  off: number;
  offAmount: number;
}

export function positionSummary(rows: readonly CoinRow[]): PositionSummary {
  let longNotional = 0;
  let shortNotional = 0;
  let holding = 0;
  let off = 0;
  let offAmount = 0;
  for (const row of rows) {
    if (row.actualSpot !== 0 || row.actualSwap !== 0) holding += 1;
    if (row.markSpot > 0) longNotional += Math.abs(row.actualSpot) * row.markSpot;
    if (row.markSwap > 0) {
      const swap = row.actualSwap * row.markSwap;
      if (swap > 0) longNotional += swap;
      else shortNotional += -swap;
    }
    if (row.state !== "ok") {
      off += 1;
      for (const line of gapLines(row)) if (line.off && line.amount !== null) offAmount += line.amount;
    }
  }
  return { holding, longNotional, shortNotional, off, offAmount };
}
