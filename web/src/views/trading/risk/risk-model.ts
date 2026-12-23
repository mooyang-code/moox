import {
  AccountEnvironment,
  type RiskAction,
  type RiskEvent,
  type RiskRule,
  type RiskRuleName,
  type RiskStatus,
  type TotalRiskStatus
} from "@/api/trade";
import { isStrictPositiveDecimal } from "../accounts/detail/cashflows-model";
import { fmtMoney } from "../accounts/shared/format";

/** 按权益判断亏损的规则。 */
export const lossRuleNames: readonly RiskRuleName[] = ["daily_loss_ratio", "daily_loss_amount", "drawdown"];
/** 按账户保证金率判断的规则，只对实盘账户生效。 */
export const marginRuleNames: readonly RiskRuleName[] = ["margin_ratio", "unified_mmr"];
export const riskRuleNames: readonly RiskRuleName[] = [...lossRuleNames, ...marginRuleNames];
/** 全部组合（本空间同一环境合计）只支持当日亏损。 */
export const totalRuleNames: readonly RiskRuleName[] = ["daily_loss_ratio", "daily_loss_amount"];

export function isMarginRule(rule: string): boolean {
  return (marginRuleNames as readonly string[]).includes(rule);
}

export const riskRuleLabels: Record<string, string> = {
  daily_loss_ratio: "当日亏损比例",
  daily_loss_amount: "当日亏损金额",
  drawdown: "最大回撤",
  margin_ratio: "保证金率",
  unified_mmr: "统一账户维持保证金率"
};

/** 读数列的名称：回撤读数是距最高点的当前回落，规则名“最大回撤”说的是上限。 */
export const riskReadingLabels: Record<string, string> = { ...riskRuleLabels, drawdown: "当前回撤" };

export const riskActionLabels: Record<string, string> = {
  ALERT: "只告警",
  PAUSE: "暂停",
  PAUSE_REDUCE: "暂停并减仓",
  PAUSE_FLATTEN: "暂停并清仓"
};

/** 一条规则可选的动作：减仓只用于保证金规则。 */
export function actionsFor(rule: string): RiskAction[] {
  return isMarginRule(rule) ? ["ALERT", "PAUSE", "PAUSE_REDUCE", "PAUSE_FLATTEN"] : ["ALERT", "PAUSE", "PAUSE_FLATTEN"];
}

export const riskReleaseLabels: Record<string, string> = {
  USER: "人工解除",
  DAY_ROLL: "跨日结束",
  SETTINGS: "改设置后结束"
};

/** 打开开关时预填的建议上限（接口里的小数）；金额不预填。 */
const suggestedLimits: Partial<Record<RiskRuleName, string>> = {
  daily_loss_ratio: "0.05",
  drawdown: "0.2",
  margin_ratio: "0.5",
  unified_mmr: "1.5"
};

/** 上限按百分数填和显示的规则；保证金阈值按小数原样，金额按结算币。 */
export function isRatioRule(rule: string): boolean {
  return rule === "daily_loss_ratio" || rule === "drawdown";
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

/** 上限在表单里的写法：比例按百分数（0.05 → 5），金额和保证金阈值原样。 */
export function limitToInput(rule: string, limit: string | undefined): string {
  if (!limit) return "";
  return isRatioRule(rule) ? shiftDecimal(limit, 2) : limit;
}

export function fmtRiskLimit(rule: string, limit: string | undefined, asset: string): string {
  if (!limit) return "—";
  if (isMarginRule(rule)) return limit;
  return isRatioRule(rule) ? `${shiftDecimal(limit, 2)}%` : `${fmtMoney(limit)} ${asset}`;
}

/** 当前读数：比例保留两位百分数；当日亏损为负数表示赚钱，写作“盈利”；保证金读数保留四位小数。 */
export function fmtRiskValue(rule: string, value: string | undefined, asset: string): string {
  if (!value) return "—";
  if (isMarginRule(rule)) return String(Number(Number(value).toFixed(4)));
  const number = isRatioRule(rule) ? Number(value) * 100 : Number(value);
  const size = Math.abs(number);
  const text = isRatioRule(rule) ? `${size.toFixed(2)}%` : `${fmtMoney(size)} ${asset}`;
  // 舍入后为 0 时不写盈亏
  return number < 0 && Number(size.toFixed(2)) > 0 ? `盈利 ${text}` : text;
}

export interface RuleDraft {
  rule: RiskRuleName;
  /** 只用于组合单独设置：跟随空间默认 */
  follow: boolean;
  enabled: boolean;
  /** 亏损比例按百分数填，保证金阈值按小数填 */
  limit: string;
  action: RiskAction | "";
  /** 减仓比例按百分数填，只在“暂停并减仓”时提交，空表示默认 10 */
  reduceRatio: string;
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
      action: (found?.action as RiskAction) || "",
      reduceRatio: found?.reduce_ratio ? shiftDecimal(found.reduce_ratio, 2) : ""
    };
  });
}

/** 组合改为不用默认：还没填过的规则先带出空间默认的值，避免一勾选就变成关闭。 */
export function ownDraft(draft: RuleDraft, defaults: readonly RiskRule[] | undefined): RuleDraft {
  const blank = !draft.enabled && !draft.limit.trim() && !draft.action;
  const base = blank ? draftsOf(defaults).find(item => item.rule === draft.rule) : undefined;
  return { ...(base ?? draft), follow: false };
}

/** 全部组合的表单：两条当日亏损规则。 */
export function totalDraftsOf(rules: readonly RiskRule[] | undefined): RuleDraft[] {
  return draftsOf(rules).filter(draft => totalRuleNames.includes(draft.rule));
}

/**
 * 全部组合设置保存后下一轮就会触发的规则：开启、当前读数已经达到上限，且这条规则没有未解除的限制开仓记录
 * （只告警记录在设置变了时会结束、下一轮重新判断）。
 */
export function totalImmediateTriggers(status: TotalRiskStatus | undefined, rules: readonly RiskRule[]): ImmediateTrigger[] {
  const triggers: ImmediateTrigger[] = [];
  for (const item of status?.rules || []) {
    const rule = item.setting.rule;
    const next = rules.find(value => value.rule === rule);
    if (!next?.enabled || !next.limit || !item.current) continue;
    const unchanged = item.setting.enabled && item.setting.limit === next.limit && item.setting.action === next.action;
    if (unchanged || !breaches(rule, Number(item.current), Number(next.limit))) continue;
    if (status?.active_events?.some(entry => entry.event.rule === rule && isRestricting(entry.event))) continue;
    triggers.push({
      name: "全部组合",
      rule,
      current: item.current,
      limit: next.limit,
      action: next.action || "",
      asset: status?.currency || ""
    });
  }
  return triggers;
}

/** 打开开关时补建议值：没填上限的比例和保证金规则填建议值，动作默认“暂停”，保证金规则默认“暂停并减仓”。 */
export function withSuggestion(draft: RuleDraft): RuleDraft {
  if (!draft.enabled) return draft;
  const suggested = suggestedLimits[draft.rule];
  return {
    ...draft,
    limit: draft.limit || limitToInput(draft.rule, suggested),
    action: draft.action || (isMarginRule(draft.rule) ? "PAUSE_REDUCE" : "PAUSE")
  };
}

/** 表单转成接口里本范围的全部规则；overrideScope 表示组合单独设置。 */
export function rulesOfDrafts(drafts: readonly RuleDraft[], overrideScope: boolean): { rules: RiskRule[]; error?: string } {
  const rules: RiskRule[] = [];
  for (const draft of drafts) {
    if (overrideScope && draft.follow) continue;
    const text = draft.limit.trim();
    // 空间默认里没写、也没动过的规则不写进去，用内置默认
    if (!overrideScope && draft.follow && !draft.enabled && !text && !draft.action) continue;
    const label = riskRuleLabels[draft.rule];
    const name = isMarginRule(draft.rule) ? "阈值" : "上限";
    const invalid = limitError(draft.rule, text);
    if (invalid) return { rules: [], error: invalid };
    if (draft.enabled && !text) return { rules: [], error: `${label}已开启，请填写${name}` };
    if (draft.enabled && !draft.action) return { rules: [], error: `${label}已开启，请选择触发后的动作` };
    const ratio = draft.action === "PAUSE_REDUCE" ? draft.reduceRatio.trim() : "";
    if (ratio && (!isStrictPositiveDecimal(ratio) || Number(ratio) >= 100)) {
      return { rules: [], error: `${label}的减仓比例是百分数，要大于 0、小于 100` };
    }
    rules.push({
      rule: draft.rule,
      enabled: draft.enabled,
      ...(text ? { limit: isRatioRule(draft.rule) ? shiftDecimal(text, -2) : text } : {}),
      ...(draft.action ? { action: draft.action } : {}),
      ...(ratio ? { reduce_ratio: shiftDecimal(ratio, -2) } : {})
    });
  }
  return { rules };
}

/** 上限或阈值的取值范围，和 Trade 的校验一致；空串不查。 */
function limitError(rule: string, text: string): string {
  if (!text) return "";
  const label = riskRuleLabels[rule];
  if (!isStrictPositiveDecimal(text)) return `${label}的${isMarginRule(rule) ? "阈值" : "上限"}要填大于 0 的数`;
  if (isRatioRule(rule) && Number(text) >= 100) return `${label}的上限是百分数，要小于 100`;
  if (rule === "margin_ratio" && Number(text) > 10) return `${label}的阈值不超过 10`;
  if (rule === "unified_mmr" && (Number(text) <= 1 || Number(text) > 100)) return `${label}的阈值要大于 1、不超过 100`;
  return "";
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

/** 读数是否触发：亏损规则达到上限，保证金率不高于阈值，维持保证金率低于阈值。 */
function breaches(rule: string, current: number, limit: number): boolean {
  if (rule === "margin_ratio") return current <= limit;
  if (rule === "unified_mmr") return current < limit;
  return current >= limit;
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
      if (unchanged || !breaches(rule, Number(item.current), Number(next.limit))) continue;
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

/** 保存后不再按保证金率自动限制开仓或减仓的组合：原来有效的保证金规则被关掉，或改成只告警。 */
export function marginProtectionLoss(
  statuses: readonly RiskStatus[],
  rules: readonly RiskRule[],
  defaults: readonly RiskRule[],
  scopeId = ""
): string[] {
  return affected(statuses, scopeId)
    .filter(
      status =>
        status.margin_applicable &&
        nextEffective(status, rules, defaults, scopeId).some(
          ({ item, next }) =>
            isMarginRule(item.setting.rule) &&
            Boolean(item.setting.enabled) &&
            item.setting.action !== "ALERT" &&
            next !== undefined &&
            (!next.enabled || next.action === "ALERT")
        )
    )
    .map(status => status.name);
}

/** 实盘组合的亏损规则开了“暂停并清仓”：要提醒交易所直接充值、提现不会自动记录，提现会被算成亏损。 */
export function needsTransferWarning(
  statuses: readonly RiskStatus[],
  rules: readonly RiskRule[],
  defaults: readonly RiskRule[],
  scopeId = ""
): boolean {
  return affected(statuses, scopeId).some(
    status =>
      status.environment === AccountEnvironment.PRODUCTION &&
      nextEffective(status, rules, defaults, scopeId).some(
        ({ item, next }) => !isMarginRule(item.setting.rule) && next?.enabled && next.action === "PAUSE_FLATTEN"
      )
  );
}

export const transferWarning =
  "在交易所直接充值、提现不会自动记录，提现会被算成亏损。出入金前先把动作改为只告警，到账后按实际时间补录，10 分钟后再改回。";

/** 保证金读数的说明（风控管理页与组合详情风控页签）；有读数时返回空串，由页面显示快照时间。 */
export function marginBasisText(status: RiskStatus, current: string | undefined): string {
  if (status.environment === AccountEnvironment.PAPER) return "模拟盘不判断保证金率";
  if (!status.margin_applicable) return "不在保证金率风控范围内";
  return current ? "" : "暂无数据（没有合约持仓，或账户快照过期）";
}

export function isActiveEvent(event: RiskEvent): boolean {
  return !Number(event.released_at || 0);
}

/** 限制开仓：未解除且动作不是只告警。 */
export function isRestricting(event: RiskEvent): boolean {
  return isActiveEvent(event) && event.action !== "ALERT";
}

/** 清仓记录展示状态的先后：在清仓的最要紧，其次是没清完、还没发起，最后是已清完。 */
const flattenStatusOrder: Record<string, number> = { RUNNING: 0, PARTIAL: 1, FAILED: 1, "": 2, COMPLETED: 3 };

/**
 * 挑出代表组合当前状态的那条限制开仓记录：清仓记录优先于减仓记录、减仓优先于只暂停，多条清仓记录按清仓进度挑。
 * 没有限制开仓时返回 undefined。
 */
export function primaryRestriction(events: RiskEvent[]): RiskEvent | undefined {
  const restricting = events.filter(isRestricting);
  const flattening = restricting.filter(event => event.action === "PAUSE_FLATTEN");
  if (!flattening.length) return restricting.find(event => event.action === "PAUSE_REDUCE") ?? restricting[0];
  const rank = (event: RiskEvent) => flattenStatusOrder[event.flatten_status || ""] ?? 2;
  return [...flattening].sort((a, b) => rank(a) - rank(b))[0];
}

/** 记录现状的文字与色调；和告警里的说法一致。 */
export function riskEventState(event: RiskEvent): { text: string; tone: "ok" | "warn" | "bad" | "" } {
  if (!isActiveEvent(event)) return { text: riskReleaseLabels[event.release_source || ""] || "已解除", tone: "" };
  if (event.action === "ALERT") {
    return { text: event.degraded ? "只告警，有持仓取不到价，算出的亏损可能偏大" : "只告警", tone: "warn" };
  }
  if (event.action === "PAUSE_REDUCE") return { text: "已限制开仓，超限时按比例减仓", tone: "bad" };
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

/** 全部组合一个环境的状态文字：优先看限制开仓的记录。 */
export function totalRiskState(status: TotalRiskStatus): { text: string; tone: "ok" | "warn" | "bad" | "" } {
  if (status.settings_error) return { text: status.settings_error, tone: "bad" };
  const events = (status.active_events || []).map(item => item.event);
  const restricting = primaryRestriction(events);
  if (restricting) return riskEventState(restricting);
  if (events.length) return { text: "只告警", tone: "warn" };
  if (!status.rules?.some(item => item.setting.enabled)) return { text: "未开启", tone: "" };
  if (status.stale_accounts?.length) return { text: "有组合数据停更", tone: "warn" };
  return { text: "正常", tone: "ok" };
}

/** 状态下面的补充说明：币种不同没计入、数据停更、清仓没做完的组合。 */
export function totalRiskNotes(status: TotalRiskStatus): string[] {
  const notes: string[] = [];
  if (status.excluded_accounts?.length) notes.push(`结算币不同、不计入合计：${status.excluded_accounts.join("、")}`);
  if (status.stale_accounts?.length) notes.push(`超过 10 分钟没有新数据（按最后一个点计）：${status.stale_accounts.join("、")}`);
  const incomplete = (status.active_events || []).flatMap(item => item.flatten_incomplete || []);
  if (incomplete.length) notes.push(`清仓未完成：${[...new Set(incomplete)].join("、")}`);
  return notes;
}

/** 一条记录的两段：规则与读数、括号里的上限。表格里只在两段之间换行，避免数字从中间断开。 */
export function riskEventParts(event: RiskEvent, asset: string): [string, string] {
  const name = isMarginRule(event.rule) ? "阈值" : "上限";
  return [
    `${riskRuleLabels[event.rule] || event.rule} ${fmtRiskValue(event.rule, event.observed, asset)}`,
    `（${name} ${fmtRiskLimit(event.rule, event.limit, asset)}）`
  ];
}

/** 一条记录的一句话：“当日亏损比例 10.00%（上限 5%）”“保证金率 0.42（阈值 0.5）”。 */
export function riskEventSummary(event: RiskEvent, asset: string): string {
  return riskEventParts(event, asset).join("");
}

/** 解除这些记录后会怎样：亏损规则从现在起重新计算；保证金率是即时读数，仍超限会很快再次触发。 */
export function releaseHint(events: readonly RiskEvent[]): string {
  const parts: string[] = [];
  if (events.some(event => !isMarginRule(event.rule))) parts.push("当日亏损和回撤从现在起重新计算");
  if (events.some(event => isMarginRule(event.rule))) parts.push("保证金率仍超过阈值时一分钟内会再次触发");
  return parts.join("；");
}
