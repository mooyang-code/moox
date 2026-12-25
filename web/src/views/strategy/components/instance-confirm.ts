import type { Environment } from "@/components/trade-confirm/environment";
import type { LogicalAccount, RiskRule, ShadowTarget } from "@/api/trade/types";
import { percent } from "@/views/strategy/model";

/** 确认后会怎样：写清楚单子下到哪里，模拟盘不能说成实盘。 */
export function confirmEffect(env: Environment): string {
  const where = { paper: "在模拟盘里按目标成交", testnet: "向交易所测试网下单", prod: "向交易所下真实订单" }[env];
  return `下一期起按策略目标${where}。停用再启用会回到试运行，要重新开始。`;
}

/** “开始下单”对话框（接口叫确认实例，ConfirmStrategyInstance）的说明文案。 */
export const CONFIRM_COPY = {
  noTargets:
    "本次启用还没有影子目标（还没到第一期收盘，或目标被交易模块拒绝，拒绝原因见组合详情的目标记录）。开始后第一期就直接按目标下单。",
  canceled: "已取消，实例仍在试运行",
  done: "已开始，下一期起按目标下单"
};

export interface ConfirmHooks {
  /** 确认成功、对话框关闭之后；或失败过一次之后取消（调用方据此重读实例）。 */
  onSettled?: (ok: boolean) => void;
}

/** 只留本次启用（当前会话）的影子目标：旧会话的是上一次试运行留下的，不能拿来判断这一次。 */
export function currentSessionTargets(targets: readonly ShadowTarget[], sessionId: string): ShadowTarget[] {
  return targets.filter(target => target.session_id === sessionId);
}

/**
 * 一条影子目标写成一行：标的、目标权重和换算出的数量，保持的标的写“保持”，空目标写“清仓”。
 * 例：BTC-USDT 60.00%（0.01）；ETH-USDT 保持
 */
export function shadowTargetSummary(target: ShadowTarget): string {
  const weights = target.weights || [];
  if (!weights.length) return "清仓（目标为空）";
  const quantities = new Map((target.targets || []).map(item => [item.instrument_id, item]));
  return weights
    .map(weight => {
      if (weight.hold) return `${weight.instrument_id} 保持`;
      const quantity = quantities.get(weight.instrument_id)?.quantity;
      return `${weight.instrument_id} ${percent(weight.target_weight)}${quantity ? `（${quantity}）` : ""}`;
    })
    .join("；");
}

/**
 * 永续开满后会不会马上触发币安普通账户的保证金规则：规则看的是合约钱包权益 ÷ 合约持仓名义，不高于阈值就触发。
 * 买现货的钱不在合约钱包里，刚开满时约等于（1 − 现货仓位）÷ 永续仓位，按本次试运行影子目标里最低的一份算。
 * 引擎的权重向零截断、开仓还要扣手续费，所以留一点余量。没有风险或判断不了时返回空串。只提示，不拦截。
 */
export function marginWarning(
  logical: Pick<LogicalAccount, "members"> | null,
  targets: readonly ShadowTarget[],
  rules: readonly RiskRule[]
): string {
  if (!logical?.members?.some(member => member.enabled && member.account_mode === "BINANCE_STANDARD")) return "";
  const rule = rules.find(item => item.rule === "margin_ratio" && item.enabled);
  const limit = Number(rule?.limit);
  if (!(limit > 0)) return "";
  const ratios = targets.flatMap(target => {
    const gross = (suffix: string) =>
      (target.weights || [])
        .filter(weight => weight.instrument_id.endsWith(suffix))
        .reduce((sum, weight) => sum + Math.abs(Number(weight.target_weight) || 0), 0);
    const swap = gross("-SWAP");
    return swap ? [Math.max(0, 1 - gross("-SPOT")) / swap] : [];
  });
  if (!ratios.length) return "";
  const ratio = Math.min(...ratios);
  if (ratio > limit + 0.005) return "";
  return `按影子目标开满后，保证金率约 ${ratio.toFixed(2)}，这个组合低到 ${limit} 就触发保证金规则。请降低策略的总仓位，或给这个组合单独调低阈值。`;
}
