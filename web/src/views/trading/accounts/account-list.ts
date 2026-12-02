import { ExecutionMode, type LogicalAccount, type PortfolioTag, type TradingAccount } from "@/api/trade/types";
import { exchangeLabel } from "@/api/trade";
import {
  logicalInEnvironment,
  accountEnvironment,
  toAccountEnvironment,
  type Environment
} from "@/components/trade-confirm/environment";

export function accountMapOf(accounts: readonly TradingAccount[]): Map<string, TradingAccount> {
  return new Map(accounts.map(account => [account.trading_account_id, account]));
}

/** 已加入组合的执行账户：只要出现在任一组合的成员里（启用或停用都算）就算已加入。 */
export function joinedAccountIds(logicals: readonly LogicalAccount[]): Set<string> {
  return new Set(logicals.flatMap(item => (item.members || []).map(member => member.trading_account_id)));
}

/** 已关闭的模拟账户：关闭会停用账户并移出组合，之后不能再启用，也不再出现在执行账户列表里。 */
export function isClosedPaper(account: Pick<TradingAccount, "execution_mode" | "status">): boolean {
  return account.execution_mode === ExecutionMode.PAPER && account.status !== "ENABLED";
}

/** 执行账户子页签的一行：账户本身，以及它所在的组合（没加入组合时为空）。 */
export interface ExecutionRow {
  key: string;
  account: TradingAccount;
  logical: LogicalAccount | null;
  priority: number | null;
  enabled: boolean | null;
}

/** 当前环境下的执行账户（已关闭的模拟账户不列），带上所属组合；一个账户最多在一个组合里。 */
export function executionRows(
  accounts: readonly TradingAccount[],
  logicals: readonly LogicalAccount[],
  env: Environment
): ExecutionRow[] {
  const owner = new Map<string, { logical: LogicalAccount; priority: number; enabled: boolean }>();
  for (const logical of logicals) {
    for (const member of logical.members || []) {
      owner.set(member.trading_account_id, { logical, priority: member.priority, enabled: member.enabled });
    }
  }
  return accounts
    .filter(item => !isClosedPaper(item) && accountEnvironment(item) === env)
    .map(account => {
      const joined = owner.get(account.trading_account_id);
      return {
        key: account.trading_account_id,
        account,
        logical: joined?.logical ?? null,
        priority: joined?.priority ?? null,
        enabled: joined?.enabled ?? null
      };
    });
}

export interface ComboRow {
  key: string;
  logical: LogicalAccount;
  env: Environment;
  exchangesText: string;
  equity: number | null;
  currentNav: number | null;
  return1d: number | null;
  return7d: number | null;
  return30d: number | null;
  returnAll: number | null;
  /** 最近 30 个交易日的收盘单位净值，画走势小图 */
  navSparkline: number[];
  /** 距历史高点的当前回撤（非负） */
  currentDrawdown: number | null;
  tagIds: string[];
  pendingCashflowCount: number;
  positionCount: number;
  settlementAsset: string;
  /** 组合里能找到的执行账户（含停用的成员） */
  members: TradingAccount[];
}

function optionalNumber(value: string | undefined): number | null {
  if (value === undefined || value === "") return null;
  const n = Number(value);
  return Number.isFinite(n) ? n : null;
}

export function comboRows(
  logicals: readonly LogicalAccount[],
  accounts: ReadonlyMap<string, TradingAccount>,
  env: Environment
): ComboRow[] {
  return logicals
    .filter(logical => logicalInEnvironment(logical, env))
    .map(logical => {
      const members: TradingAccount[] = [];
      for (const member of logical.members || []) {
        const account = accounts.get(member.trading_account_id);
        if (account) members.push(account);
      }
      const exchanges = [...new Set(members.map(item => exchangeLabel(item.exchange)))];
      return {
        key: logical.logical_account_id,
        logical,
        env,
        exchangesText: exchanges.length ? exchanges.join("、") : "-",
        equity: optionalNumber(logical.total_equity),
        currentNav: optionalNumber(logical.current_nav),
        return1d: optionalNumber(logical.return_1d),
        return7d: optionalNumber(logical.return_7d),
        return30d: optionalNumber(logical.return_30d),
        returnAll: optionalNumber(logical.return_all),
        navSparkline: (logical.nav_sparkline || []).map(Number).filter(Number.isFinite),
        currentDrawdown: optionalNumber(logical.current_drawdown),
        tagIds: [...(logical.tag_ids || [])],
        pendingCashflowCount: logical.pending_cashflow_count ?? 0,
        positionCount: logical.position_count ?? 0,
        settlementAsset: logical.settlement_asset,
        members
      };
    });
}

/** 按标签筛选组合行；未选标签时原样返回。 */
export function filterComboRowsByTag(rows: readonly ComboRow[], tagId: string | undefined): ComboRow[] {
  if (!tagId) return [...rows];
  return rows.filter(row => row.tagIds.includes(tagId));
}

/** 当前环境下可见的标签（匹配当前环境，或尚未绑定任何成员的空标签）。 */
export function tagsForEnvironment(tags: readonly PortfolioTag[], env: Environment, includeEmpty = true): PortfolioTag[] {
  const targetEnv = toAccountEnvironment(env);
  return tags.filter(tag => {
    const hasMembers = (tag.logical_account_ids?.length ?? 0) > 0;
    if (!hasMembers || !tag.environment) {
      return includeEmpty;
    }
    return tag.environment === targetEnv;
  });
}

/** 列表顶部的环境合计：按结算币分组的权益合计；还没有权益的组合（没有成员、还没同步）不计入，单独计数。 */
export interface EnvSummaryGroup {
  settlementAsset: string;
  count: number;
  equity: number | null;
  /** 没有计入合计的组合个数 */
  missing: number;
}

export function envSummaryGroups(rows: readonly ComboRow[]): EnvSummaryGroup[] {
  const groups = new Map<string, EnvSummaryGroup>();
  for (const row of rows) {
    const asset = row.settlementAsset || "";
    const group = groups.get(asset) ?? { settlementAsset: asset, count: 0, equity: null, missing: 0 };
    group.count += 1;
    if (row.equity === null) group.missing += 1;
    else group.equity = (group.equity ?? 0) + row.equity;
    groups.set(asset, group);
  }
  return [...groups.values()].sort((a, b) => a.settlementAsset.localeCompare(b.settlementAsset));
}
