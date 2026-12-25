import type { ComputedRef, InjectionKey, Ref } from "vue";
import type {
  GetPortfolioPerformanceRsp,
  LogicalAccount,
  LogicalAccountTarget,
  Order,
  OrderSide,
  TradingAccount
} from "@/api/trade";
import type { Environment } from "@/components/trade-confirm/environment";
import type { PositionSnapshot } from "../shared/position-snapshot";
import type { StrategyLink } from "../shared/strategy-link";
import type { ActionTracker } from "./action-tracker";
import type { CoinRow } from "./positions-model";

/** 下单对话框的预填：方向（BUY 买入、SELL 卖出）和数量；close 为真时按所选账户的当前持仓填成平仓。 */
export interface OrderPrefill {
  side?: typeof OrderSide.BUY | typeof OrderSide.SELL;
  quantity?: string;
  close?: boolean;
}

/** 详情页壳提供给各页签的数据和操作。 */
export interface DetailContext {
  logical: ComputedRef<LogicalAccount>;
  /** 本空间全部执行账户（含未加入组合的），添加成员时从里面选 */
  allAccounts: Ref<TradingAccount[]>;
  accounts: ComputedRef<Map<string, TradingAccount>>;
  env: ComputedRef<Environment>;
  target: Ref<LogicalAccountTarget | null>;
  /** 最近一次读目标失败；target 仍是上一次读到的，没读到过为 null */
  targetFailed: Ref<boolean>;
  targetExpired: ComputedRef<boolean>;
  snapshot: Ref<PositionSnapshot>;
  coinRows: ComputedRef<CoinRow[]>;
  strategy: Ref<StrategyLink | null>;
  /** 成立以来、结算币口径的净值、多周期收益与回撤（页头和概览右栏共用）；打开组合和数据变化后重读，不跟 5 秒轮询 */
  performance: Ref<GetPortfolioPerformanceRsp | null>;
  performanceError: Ref<string>;
  tracker: ActionTracker;
  /** 订单、成交、操作记录的刷新计数：撤单、下单成功后加一，页签据此重新读取 */
  dataVersion: Ref<number>;
  /** 暂停自动执行后才能增删、改成员 */
  membersEditable: ComputedRef<boolean>;
  /** 清仓进行中：期间不能再下单或清仓 */
  flattenRunning: ComputedRef<boolean>;
  reload: () => Promise<void>;
  /** 增删改现金流、成员或资金设置后递增数据版本号，触发概览净值曲线与绩效指标同步刷新 */
  bumpDataVersion?: () => void;
  openOrder: (instrumentId?: string, accountId?: string, prefill?: OrderPrefill) => void;
  openFlatten: (account?: TradingAccount) => void;
  openCancel: (order: Order) => void;
  syncAccounts: (accounts: TradingAccount[]) => Promise<void>;
}

export const detailContextKey: InjectionKey<DetailContext> = Symbol("trading-account-detail");
