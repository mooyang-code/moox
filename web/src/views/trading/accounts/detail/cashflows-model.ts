import type { CreateManualCashflowReq, LogicalAccount, PortfolioTag } from "@/api/trade/types";

export interface ManualCashflowDraft {
  direction: "in" | "out";
  valueInput: string;
  asset: string;
  amountInput: string;
  tradingAccountId: string;
  occurredAt: number | null;
  note: string;
}

/** 与后端 shared.ParseDecimal 严格一致的无符号十进制正则（拒绝科学计数法、前导零、进制前缀与正负号）。 */
const STRICT_UNSIGNED_DECIMAL_RE = /^(0|[1-9]\d*)(\.\d+)?$/;

export function isStrictPositiveDecimal(raw: string): boolean {
  const text = raw.trim();
  if (!STRICT_UNSIGNED_DECIMAL_RE.test(text)) return false;
  const n = Number(text);
  return Number.isFinite(n) && n > 0;
}

/** 发生时间允许比当前时刻晚这么多（时钟误差），与后端一致。 */
const OCCURRED_AT_SKEW_MS = 60_000;

/** 校验并构造手工补录现金流请求参数（返回错误字符串或合法请求体）。 */
export function buildManualCashflowReq(
  logicalAccountId: string,
  settlementAsset: string,
  draft: ManualCashflowDraft,
  now = Date.now()
): { req?: CreateManualCashflowReq; error?: string } {
  const rawValue = draft.valueInput.trim();
  if (!isStrictPositiveDecimal(rawValue)) {
    return { error: "请填写大于 0 的规范十进制金额（不支持正负号、科学计数法或前导零）" };
  }
  const sign = draft.direction === "out" ? "-" : "";
  const signedValue = `${sign}${rawValue}`;

  const asset = draft.asset.trim().toUpperCase() || settlementAsset.toUpperCase();
  const isNonSettlement = asset !== settlementAsset.toUpperCase();
  let signedAmount: string | undefined;
  if (isNonSettlement) {
    const rawAmount = draft.amountInput.trim();
    if (!isStrictPositiveDecimal(rawAmount)) {
      return { error: `非结算币（${asset}）必须填写大于 0 的规范十进制原始数量` };
    }
    signedAmount = `${sign}${rawAmount}`;
  }
  // 结算币现金流不再发送可能残留的隐藏 amountInput，交由后端自动按 amount = value 处理。

  // 发生时间必填：默认取当前时间的话，跨日补录或补录较早的出入金会被风控算成亏损
  if (!draft.occurredAt || draft.occurredAt <= 0) return { error: "请填写发生时间（实际到账或转出的时间）" };
  if (draft.occurredAt > now + OCCURRED_AT_SKEW_MS) return { error: "发生时间不能晚于当前时间" };

  return {
    req: {
      logical_account_id: logicalAccountId,
      ...(draft.tradingAccountId ? { trading_account_id: draft.tradingAccountId } : {}),
      asset,
      ...(signedAmount ? { amount: signedAmount } : {}),
      value: signedValue,
      occurred_at: String(draft.occurredAt),
      ...(draft.note.trim() ? { note: draft.note.trim() } : {})
    }
  };
}

/** 当前组合可绑定（或已绑定）的标签列表：空标签、同环境同结算币标签，以及当前已经绑定的标签。 */
export function compatibleTagsForLogical(tags: readonly PortfolioTag[], logical: LogicalAccount): PortfolioTag[] {
  return tags.filter(tag => {
    const members = tag.logical_account_ids || [];
    if (members.includes(logical.logical_account_id)) return true;
    if (!members.length || !tag.environment) return true;
    return tag.environment === logical.environment && tag.settlement_asset === logical.settlement_asset;
  });
}

/** 校验资产日报发送时刻（严格 HH:MM，00:00～23:59）。 */
export function isValidSendTime(text: string): boolean {
  return /^([01]\d|2[0-3]):[0-5]\d$/.test(text.trim());
}
