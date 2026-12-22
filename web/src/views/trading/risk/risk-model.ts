import {
  AccountEnvironment,
  type RiskAction,
  type RiskEvent,
  type RiskRule,
  type RiskRuleName,
  type RiskStatus
} from "@/api/trade";
import { isStrictPositiveDecimal } from "../accounts/detail/cashflows-model";
import { fmtMoney } from "../accounts/shared/format";

export const riskRuleNames: readonly RiskRuleName[] = ["daily_loss_ratio", "daily_loss_amount", "drawdown"];

export const riskRuleLabels: Record<string, string> = {
  daily_loss_ratio: "当日亏损比例",
  daily_loss_amount: "当日亏损金额",
  drawdown: "最大回撤"
};

export const riskActionLabels: Record<string, string> = {
  ALERT: "只告警",
  PAUSE: "暂停",
  PAUSE_FLATTEN: "暂停并清仓"
};

export const riskReleaseLabels: Record<string, string> = {
  USER: "人工解除",
  DAY_ROLL: "跨日结束",
  SETTINGS: "改设置后结束"
};

/** 打开开关时预填的建议上限（接口里的小数）；金额不预填。 */
const suggestedLimits: Partial<Record<RiskRuleName, string>> = { daily_loss_ratio: "0.05", drawdown: "0.2" };

export function isRatioRule(rule: string): boolean {
  return rule !== "daily_loss_amount";
}

/** 把十进制字符串的小数点移动 places 位（正数向右），按字符串处理，不经过浮点数。 */
export function shiftDecimal(value: string, places: number): string {
  const [integer, fraction = ""] = value.split(".");
  let digits = integer + fraction;
  let point = integer.length + places;
  if (point <= 0) {
    digits = "0".repeat(1 - point) + digits;
    point = 1;
  }
  if (point > digits.length) digits += "0".repeat(point - digits.length);
  const head = digits.slice(0, point).replace(/^0+(?=\d)/, "");
  const tail = digits.slice(point).replace(/0+$/, "");
  return tail ? `${head}.${tail}` : head;
}

/** 上限在表单里的写法：比例按百分数（0.05 → 5），金额原样。 */
export function limitToInput(rule: string, limit: string | undefined): string {
  if (!limit) return "";
  return isRatioRule(rule) ? shiftDecimal(limit, 2) : limit;
}

export function fmtRiskLimit(rule: string, limit: string | undefined, asset: string): string {
  if (!limit) return "—";
  return isRatioRule(rule) ? `${shiftDecimal(limit, 2)}%` : `${fmtMoney(limit)} ${asset}`;
}

/** 当前读数：比例保留两位百分数；负数表示没有亏损。 */
export function fmtRiskValue(rule: string, value: string | undefined, asset: string): string {
  if (!value) return "—";
  return isRatioRule(rule) ? `${(Number(value) * 100).toFixed(2)}%` : `${fmtMoney(value)} ${asset}`;
}

export interface RuleDraft {
  rule: RiskRuleName;
  /** 只用于组合单独设置：跟随空间默认 */
  follow: boolean;
  enabled: boolean;
  /** 比例按百分数填 */
  limit: string;
  action: RiskAction | "";
}

/** 由本范围（空间默认或组合单独设置）已有的规则生成表单；没写的规则算跟随默认、关闭。 */
export function draftsOf(rules: readonly RiskRule[] | undefined): RuleDraft[] {
  return riskRuleNames.map(rule => {
    const found = rules?.find(item => item.rule === rule);
    return {
      rule,
      follow: !found,
      enabled: Boolean(found?.enabled),
      limit: limitToInput(rule, found?.limit),
      action: (found?.action as RiskAction) || ""
    };
  });
}

/** 打开开关时补建议值：没填上限的比例规则填建议值，动作默认“暂停”。 */
export function withSuggestion(draft: RuleDraft): RuleDraft {
  if (!draft.enabled) return draft;
  const suggested = suggestedLimits[draft.rule];
  return {
    ...draft,
    limit: draft.limit || (suggested ? shiftDecimal(suggested, 2) : ""),
    action: draft.action || "PAUSE"
  };
}

/** 表单转成接口里本范围的全部规则；overrideScope 表示组合单独设置。 */
export function rulesOfDrafts(drafts: readonly RuleDraft[], overrideScope: boolean): { rules: RiskRule[]; error?: string } {
  const rules: RiskRule[] = [];
  for (const draft of drafts) {
    if (overrideScope && draft.follow) continue;
    const text = draft.limit.trim();
    if (!overrideScope && !draft.enabled && !text && !draft.action) continue;
    const label = riskRuleLabels[draft.rule];
    if (text && !isStrictPositiveDecimal(text)) return { rules: [], error: `${label}的上限要填大于 0 的数` };
    if (text && isRatioRule(draft.rule) && Number(text) >= 100) return { rules: [], error: `${label}的上限是百分数，要小于 100` };
    if (draft.enabled && !text) return { rules: [], error: `${label}已开启，请填写上限` };
    if (draft.enabled && !draft.action) return { rules: [], error: `${label}已开启，请选择触发后的动作` };
    rules.push({
      rule: draft.rule,
      enabled: draft.enabled,
      ...(text ? { limit: isRatioRule(draft.rule) ? shiftDecimal(text, -2) : text } : {}),
      ...(draft.action ? { action: draft.action } : {})
    });
  }
  return { rules };
}

/** 保存后一个组合每条规则的生效设置：rules 是本范围的新内容，defaults 是空间默认（改组合单独设置时用）。 */
function nextEffective(status: RiskStatus, rules: readonly RiskRule[], defaults: readonly RiskRule[], scopeId: string) {
  return (status.rules || []).map(item => {
    const name = item.setting.rule;
    const changed = rules.find(rule => rule.rule === name);
    let next: RiskRule | undefined;
    if (scopeId) next = changed ?? defaults.find(rule => rule.rule === name);
    else next = item.setting.overridden ? item.setting : changed;
    return { item, next };
  });
}

/** 这次改动影响到的组合：scopeId 为空是空间默认（影响没单独设置的组合），否则只有这个组合。 */
function affected(statuses: readonly RiskStatus[], scopeId: string) {
  return statuses.filter(status => !scopeId || status.logical_account_id === scopeId);
}

export interface ImmediateTrigger {
  name: string;
  rule: string;
  current: string;
  limit: string;
  action: string;
  asset: string;
}

/**
 * 保存后会马上触发的组合与动作：改动过的规则当前读数已经达到新上限、且这条规则没有未解除的限制开仓记录。
 * 只告警记录在保存时会结束、下一轮按新设置重新判断，所以不能因为有它就不列。
 */
export function immediateTriggers(
  statuses: readonly RiskStatus[],
  rules: readonly RiskRule[],
  defaults: readonly RiskRule[],
  scopeId = ""
): ImmediateTrigger[] {
  const triggers: ImmediateTrigger[] = [];
  for (const status of affected(statuses, scopeId)) {
    for (const { item, next } of nextEffective(status, rules, defaults, scopeId)) {
      const rule = item.setting.rule;
      if (!next?.enabled || !next.limit || !item.current) continue;
      const unchanged = item.setting.enabled && item.setting.limit === next.limit && item.setting.action === next.action;
      if (unchanged || Number(item.current) < Number(next.limit)) continue;
      if (status.active_events?.some(event => event.rule === rule && isRestricting(event))) continue;
      triggers.push({
        name: status.name,
        rule,
        current: item.current,
        limit: next.limit,
        action: next.action || "",
        asset: status.settlement_asset
      });
    }
  }
  return triggers;
}

/** 实盘组合开了“暂停并清仓”：要提醒交易所直接充值、提现不会自动记录，提现会被算成亏损。 */
export function needsTransferWarning(
  statuses: readonly RiskStatus[],
  rules: readonly RiskRule[],
  defaults: readonly RiskRule[],
  scopeId = ""
): boolean {
  return affected(statuses, scopeId).some(
    status =>
      status.environment === AccountEnvironment.PRODUCTION &&
      nextEffective(status, rules, defaults, scopeId).some(({ next }) => next?.enabled && next.action === "PAUSE_FLATTEN")
  );
}

export const transferWarning =
  "在交易所直接充值、提现不会自动记录，提现会被算成亏损。出入金前先把动作改为只告警，到账后按实际时间补录，10 分钟后再改回。";

export function isActiveEvent(event: RiskEvent): boolean {
  return !Number(event.released_at || 0);
}

/** 限制开仓：未解除且动作不是只告警。 */
export function isRestricting(event: RiskEvent): boolean {
  return isActiveEvent(event) && event.action !== "ALERT";
}

/** 清仓记录展示状态的先后：在清仓的最要紧，其次是没清完、还没发起，最后是已清完。 */
const flattenStatusOrder: Record<string, number> = { RUNNING: 0, PARTIAL: 1, FAILED: 1, "": 2, COMPLETED: 3 };

/** 挑出代表组合当前状态的那条限制开仓记录：清仓记录优先于只暂停记录，多条清仓记录按清仓进度挑。没有限制开仓时返回 undefined。 */
export function primaryRestriction(events: RiskEvent[]): RiskEvent | undefined {
  const restricting = events.filter(isRestricting);
  const flattening = restricting.filter(event => event.action === "PAUSE_FLATTEN");
  if (!flattening.length) return restricting[0];
  const rank = (event: RiskEvent) => flattenStatusOrder[event.flatten_status || ""] ?? 2;
  return [...flattening].sort((a, b) => rank(a) - rank(b))[0];
}

/** 记录现状的文字与色调；和告警里的说法一致。 */
export function riskEventState(event: RiskEvent): { text: string; tone: "ok" | "warn" | "bad" | "" } {
  if (!isActiveEvent(event)) return { text: riskReleaseLabels[event.release_source || ""] || "已解除", tone: "" };
  if (event.action === "ALERT") {
    return { text: event.degraded ? "只告警，有持仓取不到价，读数可能偏大" : "只告警", tone: "warn" };
  }
  if (event.action !== "PAUSE_FLATTEN") {
    return {
      text: event.degraded ? "已限制开仓，没有自动清仓；有持仓取不到价，请人工确认" : "已限制开仓",
      tone: "bad"
    };
  }
  switch (event.flatten_status) {
    case "RUNNING":
      return { text: "清仓中", tone: "bad" };
    case "COMPLETED":
      return { text: "已清仓，限制开仓中", tone: "bad" };
    case "PARTIAL":
    case "FAILED":
      return { text: "清仓未完成，需要人工处理", tone: "bad" };
    default:
      return { text: "已限制开仓，等待清仓", tone: "bad" };
  }
}

/** 一条记录的一句话：“当日亏损比例 10.00%（上限 5%）”。 */
export function riskEventSummary(event: RiskEvent, asset: string): string {
  return `${riskRuleLabels[event.rule] || event.rule} ${fmtRiskValue(event.rule, event.observed, asset)}（上限 ${fmtRiskLimit(event.rule, event.limit, asset)}）`;
}
