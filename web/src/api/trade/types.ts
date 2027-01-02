import type { Page, PageResult } from "@/api/page";
import type { RetInfo } from "@/api/ret-info";
import type { FundSettings, OrderSettings } from "./settings";

export type { Page, PageResult, RetInfo };

/** 交易所：binance 币安、okx OKX、hyperliquid Hyperliquid、ashare A 股、hkex 港股、usstock 美股（接口里的小写文本） */
export type Exchange = "binance" | "okx" | "hyperliquid" | "ashare" | "hkex" | "usstock";
/** 市场：spot 现货、swap 永续、equity 股票（接口里的小写文本） */
export type MarketType = "spot" | "swap" | "equity";

export const ExecutionMode = {
  UNSPECIFIED: 0,
  PAPER: 1,
  LIVE: 2
} as const;
export type ExecutionMode = (typeof ExecutionMode)[keyof typeof ExecutionMode];

export const ControlMode = {
  UNSPECIFIED: 0,
  STRATEGY: 1,
  MANUAL: 2
} as const;
export type ControlMode = (typeof ControlMode)[keyof typeof ControlMode];

export const AccountEnvironment = {
  UNSPECIFIED: 0,
  TESTNET: 1,
  PRODUCTION: 2,
  PAPER: 3
} as const;
export type AccountEnvironment = (typeof AccountEnvironment)[keyof typeof AccountEnvironment];

export const OrderType = {
  UNSPECIFIED: 0,
  MARKET: 1,
  LIMIT: 2
} as const;
export type OrderType = (typeof OrderType)[keyof typeof OrderType];

export const FillPolicy = {
  UNSPECIFIED: 0,
  GTC: 1,
  IOC: 2,
  FOK: 3
} as const;
export type FillPolicy = (typeof FillPolicy)[keyof typeof FillPolicy];

export const OrderSide = {
  UNSPECIFIED: 0,
  BUY: 1,
  SELL: 2
} as const;
export type OrderSide = (typeof OrderSide)[keyof typeof OrderSide];

export const TargetLaneState = {
  UNKNOWN: 0,
  WILL_ORDER: 1,
  IN_PLACE: 2,
  BELOW_MIN_NOTIONAL: 3,
  MARKET_DEFERRED: 4,
  BELOW_LOT: 5,
  BLOCKED: 6,
  RESTING: 7
} as const;
export type TargetLaneState = (typeof TargetLaneState)[keyof typeof TargetLaneState];

export const PairState = {
  UNSPECIFIED: 0,
  NORMAL: 1,
  OPENING: 2,
  UNBALANCED: 3,
  COOLING: 4,
  SUSPENDED: 5,
  CLOSING: 6,
  CLOSED: 7,
  UNKNOWN: 8
} as const;
export type PairState = (typeof PairState)[keyof typeof PairState];

export interface AssetBalance {
  asset: string;
  available: string;
  locked: string;
  total: string;
  /** 余额所在的钱包：SPOT、FUTURES、MARGIN、UNIFIED */
  wallet?: string;
  borrowed?: string;
}

export interface TradingAccountSnapshot {
  balances: AssetBalance[];
  equity: string;
  available_funds: string;
  used_margin: string;
  maintenance_margin: string;
  unrealized_pnl: string;
  exchange_updated_at: string;
  /** 交易所给出的总权益，只用于展示核对 */
  exchange_equity?: string;
}

export interface TradingAccount {
  trading_account_id: string;
  space_id: string;
  name: string;
  exchange: Exchange;
  /** 账户已开通的市场，按现货、永续、股票的固定顺序排列 */
  markets: MarketType[];
  execution_mode: ExecutionMode;
  settlement_asset: string;
  margin_mode: string;
  status: string;
  ready: boolean;
  leverage_settings: Record<string, string>;
  snapshot?: TradingAccountSnapshot;
  last_sync_at: string;
  last_ready_at: string;
  last_error: string;
  created_at: string;
  updated_at: string;
  live?: LiveConfig;
  paper?: PaperConfig;
  /** 账户类型，只由交易所检测写入：BINANCE_PORTFOLIO_MARGIN、BINANCE_STANDARD、OKX_UNIFIED；模拟盘和股票为空 */
  account_mode?: string;
  /** 最近一次交易所密钥检测的强类型结果 */
  inspection?: ExchangeInspection;
}

export interface LiveConfig {
  environment: AccountEnvironment;
  credential_secret_id: string;
}

export interface PaperConfig {
  initial_balance: string;
  maker_fee_rate: string;
  taker_fee_rate: string;
  slippage_bps: string;
  /** 已结束订单与成交保留的天数，0 表示不清理；所有模拟账户都按它清理 */
  order_retention_days?: number;
  /** 开通永续时的默认杠杆（1～20），只在建户时生效，不填为 1 倍 */
  leverage?: string;
}

export interface LogicalAccountMember {
  trading_account_id: string;
  enabled: boolean;
  priority: number;
  /** 成员账户的交易所与账户类型；只在查询单个组合时给出，其余接口为空。 */
  exchange?: string;
  account_mode?: string;
}

export interface LogicalAccount {
  logical_account_id: string;
  space_id: string;
  name: string;
  control_mode: ControlMode;
  execution_mode: ExecutionMode;
  /** 组合所处环境：1 测试网、2 生产环境、3 模拟盘 */
  environment: AccountEnvironment;
  /** 可交易的市场：启用成员已开通市场的并集（只读，由 Trade 计算）；策略要输出的市场必须都在里面。 */
  markets: MarketType[];
  settlement_asset: string;
  automation_state: "ACTIVE" | "PAUSED" | "" | string;
  pause_reason: string;
  members: LogicalAccountMember[];
  ready: boolean;
  readiness_reasons: string[];
  created_at: string;
  updated_at: string;
  /** 当前非零持仓标的数（合并跨市场去重） */
  position_count?: number;
  /** 启用成员的快照总权益合计，无快照时为空 */
  total_equity?: string;
  /** 当前单位净值（剔除出入金后；尚无权益点时为空） */
  current_nav?: string;
  /** 1 天、7 天、30 天、全部净值收益率（小数字符串，如 0.05 表示 +5%） */
  return_1d?: string;
  return_7d?: string;
  return_30d?: string;
  return_all?: string;
  /** 所属组合标签 ID 列表 */
  tag_ids?: string[];
  /** 待人工核对的现金流条数 */
  pending_cashflow_count?: number;
  /** 最近 30 个交易日的收盘单位净值（升序，最后一个是当前净值）；只在列表接口里返回 */
  nav_sparkline?: string[];
  /** 距成立以来历史高点的当前回撤（非负小数，0.12 表示回撤 12%）；只在列表接口里返回 */
  current_drawdown?: string;
  /** 只读：风控是否限制开仓（有未解除、动作不是只告警的触发记录）与原因 */
  risk_restricted?: boolean;
  risk_restricted_reason?: string;
  /** 限制里包含全部组合风控的触发记录：不在本组合的触发记录里，要到风控管理页解除。 */
  risk_total_restricted?: boolean;
  /** 只读：当前生效的下单设置和资金设置（没写的项已填上默认值），父组件取到后传给设置表单 */
  order_settings?: OrderSettings;
  fund_settings?: FundSettings;
  /** 存的设置读不出来时的说明（此时对应的设置为空）：界面提示并禁止保存，不能按默认值显示 */
  order_settings_error?: string;
  fund_settings_error?: string;
}

export interface Order {
  order_id: string;
  trading_account_id: string;
  client_order_id: string;
  exchange_order_id: string;
  exchange: Exchange;
  market_type: MarketType;
  instrument_id: string;
  exchange_symbol: string;
  order_type: OrderType;
  fill_policy: FillPolicy;
  side: OrderSide;
  quantity: string;
  limit_price?: string;
  reference_price: string;
  reference_price_at: string;
  reduce_position_only: boolean;
  owner_type: string;
  owner_id: string;
  logical_account_id: string;
  instance_id: string;
  state: string;
  filled_quantity: string;
  average_price: string;
  reserved_asset: string;
  reserved_quantity: string;
  remaining_reserved_quantity: string;
  reject_reason: string;
  reject_code?: string;
  version: string;
  submitted_at: string;
  finished_at: string;
  created_at: string;
  updated_at: string;
  /** 伪市价单的第几次尝试，从 0 开始 */
  attempt?: number;
}

export interface Fill {
  fill_id: string;
  exchange_trade_id: string;
  order_id: string;
  exchange_order_id: string;
  trading_account_id: string;
  exchange: Exchange;
  market_type: MarketType;
  instrument_id: string;
  exchange_symbol: string;
  side: OrderSide;
  price: string;
  quantity: string;
  fee: string;
  fee_asset: string;
  settlement_asset: string;
  realized_pnl: string;
  role: string;
  traded_at: string;
  created_at: string;
}

export interface Position {
  /** 持仓所属市场；现货、股票余额与合约持仓统一返回且互不抵消 */
  market_type: MarketType;
  trading_account_id: string;
  instrument_id: string;
  exchange_symbol: string;
  /** 币种或资产代码（如 BTC、USDT、600519.XSHG） */
  asset?: string;
  signed_quantity: string;
  entry_price: string;
  mark_price: string;
  /** 持仓市值（按标记价估值，取不到报价时为空） */
  market_value?: string;
  leverage: string;
  margin_mode: string;
  used_margin: string;
  liquidation_price: string;
  /** 未实现盈亏；实盘现货或取不到报价时为空 */
  unrealized_pnl?: string;
  realized_pnl: string;
  /** 可卖数量：A 股扣掉冻结和当日买入（T+1），现货等于可用余额，合约为空 */
  sellable?: string;
  exchange_updated_at: string;
  updated_at: string;
}

export interface InstrumentQuantity {
  instrument_id: string;
  quantity: string;
  hold?: boolean;
  /** 配对目标两条腿共同的 id，其他目标为空。 */
  pair_id?: string;
}

/** 影子目标里一个标的的目标权重；hold 表示保持当前持仓数量不动。 */
export interface ShadowWeight {
  instrument_id: string;
  target_weight: string;
  hold?: boolean;
}

/** 试运行中的策略实例（挂了账户、还没确认实盘）发来的影子目标：Trade 只换算成数量并记录，不下单。时间是毫秒。 */
export interface ShadowTarget {
  target_id: string;
  logical_account_id: string;
  instance_id: string;
  session_id: string;
  session_started_at?: string;
  strategy_id: string;
  bar_end_time: string;
  valid_until?: string;
  weights?: ShadowWeight[];
  equity?: string;
  equity_source_time?: string;
  reference_prices?: Record<string, string>;
  targets?: InstrumentQuantity[];
  recorded_at?: string;
}

export interface TradableInstrument {
  instrument_id: string;
  quantity_step: string;
  min_quantity: string;
  min_notional: string;
  price_tick: string;
}

/** 一个标的的最新报价；没有的价为空串（股票休市时可能只有最新价）。 */
export interface GetInstrumentQuoteRsp {
  ret_info: RetInfo;
  bid: string;
  ask: string;
  last: string;
  /** 报价的时刻，毫秒 */
  source_time: string;
  /** 停牌或已退市，不能下单 */
  halted: boolean;
}

export interface BlockedTarget {
  instrument_id: string;
  quantity: string;
  reason: string;
  reason_code?: string;
  /** 不是未执行，而是被单币每小时上限顺延到下一个整点：用中性色显示“顺延”，不计入“未执行” */
  deferred?: boolean;
}

/** 下架名单里的一项：名单标的只减不增，不能交易时整项跳过。名单是全局的，不分空间。 */
export interface BlockedInstrument {
  exchange: Exchange;
  market_type: MarketType;
  exchange_symbol: string;
  /** 写入时能从标的表查到的内部标的 ID 和基础资产，只用于展示，查不到为空 */
  instrument_id: string;
  base_asset: string;
  /** 写入名单时的原因 */
  reason: string;
  /** 写入时间，毫秒 */
  blocked_at: string;
  /** 范围：ALL 对所有账户生效；PAPER_ONLY 只对模拟盘账户生效（演练） */
  scope: string;
  /** 写入或把范围升级为 ALL 的那条下架记录 */
  delist_id: string;
}

export interface UnblockInstrumentReq {
  exchange: Exchange;
  market_type: MarketType;
  exchange_symbol: string;
}

/**
 * 执行器对目标里一条标的的结论（对应 TargetLaneState）。
 */
export interface TargetLane {
  instrument_id: string;
  state?: TargetLaneState;
  reason?: string;
}

export interface LogicalAccountTarget {
  target_id: string;
  logical_account_id: string;
  targets: InstrumentQuantity[];
  status: string;
  blocked_targets: BlockedTarget[];
  last_error: string;
  accepted_at: string;
  updated_at: string;
  instance_id?: string;
  session_id?: string;
  strategy_id?: string;
  bar_end_time?: string;
  valid_until?: string;
}

export interface OperatorRemainingPosition {
  instrument_id?: string;
  asset?: string;
  quantity: string;
  reason: string;
}

export interface OperatorActionAccountStatus {
  trading_account_id: string;
  status: string;
  child_order_ids?: string[];
  remaining_positions?: OperatorRemainingPosition[];
  /** 下不了单的现货零头，不算剩余 */
  dust_positions?: OperatorRemainingPosition[];
  error?: string;
}

export interface OperatorActionResult {
  order_id?: string;
  unblocked?: boolean;
  account_statuses?: OperatorActionAccountStatus[];
  remaining_positions?: OperatorRemainingPosition[];
  manual_check_order_ids?: string[];
}

export interface OperatorAction {
  action_id: string;
  logical_account_id: string;
  action_type: string;
  reason: string;
  status: string;
  result?: OperatorActionResult;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface CreateTradingAccountReq {
  name: string;
  exchange: Exchange;
  /** 要开通的市场：加密货币取现货、永续的子集，股票为 equity */
  markets: MarketType[];
  settlement_asset: string;
  margin_mode?: string;
  live?: LiveConfig;
  paper?: PaperConfig;
}

export interface UpdateTradingAccountReq {
  trading_account_id: string;
  name?: string;
  credential_secret_id?: string;
  settlement_asset?: string;
  status?: string;
  /** 模拟账户的订单保留天数（0～365，0 表示不清理），不传表示不改；实盘账户传了会被拒绝 */
  order_retention_days?: number;
}

export interface ListTradingAccountsReq {
  exchange?: Exchange;
  /** 只列已开通了该市场的账户 */
  market_type?: MarketType;
  execution_mode?: ExecutionMode;
  status?: string;
  page?: Page;
}

export interface CreateLogicalAccountReq {
  name: string;
  control_mode?: ControlMode;
  /** 组合所处环境：1 测试网、2 生产环境、3 模拟盘 */
  environment: AccountEnvironment;
  settlement_asset: string;
}

export interface AddLogicalAccountMemberReq {
  logical_account_id: string;
  trading_account_id: string;
  enabled: boolean;
  priority: number;
  adopt_existing_exposure: boolean;
}

/** 人工下单：策略驱动的组合先暂停再下单，自主下单的组合直接受理，由后端按组合的控制模式决定。 */
export interface SubmitOrderReq {
  action_id: string;
  logical_account_id: string;
  trading_account_id: string;
  client_order_id: string;
  instrument_id: string;
  order_type: OrderType;
  fill_policy: FillPolicy;
  side: OrderSide;
  quantity: string;
  limit_price?: string;
  reason: string;
  deadline_at?: string;
  /** 订单所在市场；账户开通了多个市场时必填 */
  market_type?: MarketType;
}

export interface ListOrdersReq {
  logical_account_id?: string;
  trading_account_id?: string;
  instrument_id?: string;
  state?: string;
  only_open?: boolean;
  start_time?: string;
  end_time?: string;
  page?: Page;
  /** 订单来源：TARGET、OPERATOR、EXTERNAL、SYSTEM；空表示全部 */
  owner_type?: string;
}

export interface ListFillsReq {
  logical_account_id?: string;
  trading_account_id?: string;
  order_id?: string;
  instrument_id?: string;
  start_time?: string;
  end_time?: string;
  page?: Page;
}

export interface ListPositionsReq {
  logical_account_id?: string;
  trading_account_id?: string;
  instrument_id?: string;
}

export interface AccountResponse {
  ret_info: RetInfo;
  account: TradingAccount;
}

export interface LogicalAccountResponse {
  ret_info: RetInfo;
  logical_account: LogicalAccount;
}

export interface ExecutionCapabilities {
  can_place_order: boolean;
  unavailable_reason: string;
  order_types: OrderType[];
  fill_policies: FillPolicy[];
  can_close_paper_account: boolean;
  /** 能否查询资金流水（币安现货没有统一流水接口） */
  bills?: boolean;
}

/** 资金流水类型：TRADE、FEE、REALIZED_PNL、FUNDING_FEE、TRANSFER、LIQUIDATION、INTEREST、OTHER */
export type BillType = "TRADE" | "FEE" | "REALIZED_PNL" | "FUNDING_FEE" | "TRANSFER" | "LIQUIDATION" | "INTEREST" | "OTHER";

export interface BillEntry {
  id: string;
  time: string;
  type: BillType;
  exchange_type?: string;
  asset: string;
  amount: string;
  exchange_symbol?: string;
  trade_id?: string;
  info?: string;
  market_type?: MarketType;
}

export interface ListAccountBillsReq {
  trading_account_id: string;
  /** 要查流水的市场；账户只有一个市场支持流水时可省略 */
  market_type?: MarketType;
  start_time?: string;
  end_time?: string;
  limit?: number;
}

// 交易所密钥检测（InspectExchangeCredential、ReinspectTradingAccount）的返回。
export interface InspectionFinding {
  code: string;
  message: string;
}

export interface ExchangeInspection {
  account_mode?: string;
  skipped?: boolean;
  can_withdraw?: boolean;
  can_trade_spot?: boolean;
  can_trade_swap?: boolean;
  universal_transfer?: boolean;
  ip_restricted?: boolean;
  raw_permissions?: string;
  okx_acct_lv?: string;
  position_mode?: string;
  multi_assets_margin?: boolean;
  available_markets?: MarketType[];
  blockers?: InspectionFinding[];
  warnings?: InspectionFinding[];
  inspected_at?: string;
  consecutive_failures?: number;
  last_failure?: string;
}

export interface InspectExchangeCredentialReq {
  exchange: Exchange;
  environment: AccountEnvironment;
  credential_secret_id: string;
  markets?: MarketType[];
}

/** 一个资产加一个金额；金额是字符串小数 */
export interface PnlAmount {
  asset: string;
  amount: string;
}

/** logical_account_id 和 trading_account_id 二选一；时间是毫秒时间戳，不传时后端默认近 7 天 */
export interface SummarizeAccountPnlReq {
  logical_account_id?: string;
  trading_account_id?: string;
  start_time?: string;
  end_time?: string;
}

/** 收益拆解。 */
export interface SummarizeAccountPnlRsp {
  ret_info: RetInfo;
  /** 手续费，按手续费资产分别汇总，不折算；正数是支付 */
  fees?: PnlAmount[];
  /** 已实现盈亏，按结算资产汇总 */
  realized_pnl?: PnlAmount[];
  /** 资金费，按结算资产汇总，收到为正、支付为负 */
  funding_fees?: PnlAmount[];
  fill_count?: string;
  /** false 表示没取到资金费（没有永续市场、交易所不支持），原因见 funding_note */
  funding_available?: boolean;
  /** true 表示资金费只是一部分：流水太多没取完 */
  funding_truncated?: boolean;
  funding_note?: string;
  /** 资金费实际统计的起点（毫秒时间戳） */
  funding_from?: string;
  /** 策略目标单的成交成本，每个市场一条 */
  execution_costs?: ExecutionCost[];
}

/** 策略目标单在一个市场上的成交成本；人工单、清仓单、外部单不算 */
export interface ExecutionCost {
  market_type: string;
  /** 成交额与其中按挂单成交的部分 */
  notional: string;
  maker_notional: string;
  /** 市价、IOC 单比下单前最新成交价差多少（基点），正数是买贵了或卖便宜了；没有这类单时没有 */
  slippage_bps?: string;
  /** 算进来的最早一笔单的提交时间（毫秒时间戳） */
  first_order_at?: string;
  /** 生产环境的实盘才为真 */
  live?: boolean;
}

export interface PairLeg {
  instrument_id: string;
  /** 带符号的持仓数量；停牌读不到时没有 */
  position?: string;
  price?: string;
  /** 带符号的名义价值 */
  notional?: string;
}

/** 组合里的一对（一多一空两条腿）与建仓以来的收益；收益算不出来的项没有，原因见 note */
export interface Pair {
  pair_id: string;
  long: PairLeg;
  short: PairLeg;
  state?: PairState;
  cooling_until?: string;
  /** 空腿名义 ÷ 多腿名义 */
  target_ratio?: string;
  actual_ratio?: string;
  /** 从最早一笔还留着的成交算起（毫秒时间戳），没有成交时为 0 */
  since?: string;
  /** 资金费净收入，收到为正 */
  funding?: string;
  /** 价差盈亏：两条腿的涨跌合计 */
  spread?: string;
  /** 手续费，正数是支出 */
  fee?: string;
  net?: string;
  /** 其他币种的手续费（例如 BNB 抵扣），没有折算进 net */
  other_fees?: PnlAmount[];
  note?: string;
}

export interface ListPairsRsp {
  ret_info: RetInfo;
  pairs?: Pair[];
  settlement_asset?: string;
}

/** 操作类型：MANUAL_ORDER、CANCEL_ORDER、FLATTEN、REDUCE、DELIST_FLATTEN */
export type OperatorActionType = "MANUAL_ORDER" | "CANCEL_ORDER" | "FLATTEN" | "REDUCE" | "DELIST_FLATTEN";

export interface ListOperatorActionsReq {
  logical_account_id: string;
  action_type?: OperatorActionType;
  start_time?: string;
  end_time?: string;
  page?: Page;
}

// ===== 组合绩效与现金流 =====

export type CashflowStatus = "CONFIRMED" | "PENDING_REVIEW" | "IGNORED";

export interface Cashflow {
  cashflow_id: string;
  space_id: string;
  logical_account_id: string;
  trading_account_id?: string;
  /** MEMBER_JOIN、MEMBER_LEAVE、MEMBER_ENABLE、MEMBER_DISABLE、SETTINGS_ADJUST、MANUAL、EXCHANGE_DEPOSIT、EXCHANGE_WITHDRAW、EXCHANGE_TRANSFER、JUMP_SUSPECT */
  cashflow_source: string;
  asset: string;
  amount: string;
  value: string;
  /** SETTLEMENT_PARITY、SNAPSHOT、EXCHANGE_KLINE、CURRENT_FALLBACK、MANUAL_INPUT */
  valuation_source: string;
  exchange_ref_id?: string;
  /** 现金流发生时刻（Unix 毫秒字符串） */
  occurred_at: string;
  status: CashflowStatus | string;
  note?: string;
  created_at?: string;
  updated_at?: string;
}

export interface ListCashflowsReq {
  logical_account_id?: string;
  tag_id?: string;
  status?: CashflowStatus | string;
  start_time?: string;
  end_time?: string;
  limit?: number;
}

export interface CreateManualCashflowReq {
  logical_account_id: string;
  trading_account_id?: string;
  asset?: string;
  amount?: string;
  /** 折算为结算币的带符号金额：转入为正，转出为负 */
  value: string;
  /** Unix 毫秒字符串：实际到账或扣款时刻，必填且不能晚于当前时刻 */
  occurred_at: string;
  note?: string;
}

export interface UpdateCashflowReq {
  cashflow_id: string;
  status?: CashflowStatus;
  note?: string;
}

export interface PortfolioNavPoint {
  bucket_time: string;
  /** 始终为结算币口径的绝对权益 */
  equity: string;
  /** 单位净值；btc_denominated=true 时为 BTC 本位单位净值 */
  nav: string;
  basis_reset?: boolean;
}

export interface PortfolioDrawdownPoint {
  time: string;
  /** 非正小数字符串，0 表示高点，-0.05 表示回撤 5% */
  drawdown: string;
}

export interface PortfolioPeriodReturn {
  /** 1d、7d、30d、90d、all */
  period: string;
  return_rate?: string;
  /** 剔除出入金后的结算币净盈亏；btc_denominated=true 时为空 */
  net_pnl?: string;
}

export interface PortfolioMetrics {
  max_drawdown?: string;
  current_drawdown?: string;
  max_drawdown_peak_at?: string;
  max_drawdown_trough_at?: string;
  max_drawdown_recovered_at?: string;
  max_drawdown_days?: number;
  max_drawdown_recovery_days?: number;
  annualized_return?: string;
  annualized_volatility?: string;
  sharpe_ratio?: string;
  sortino_ratio?: string;
  calmar_ratio?: string;
  profit_days?: number;
  loss_days?: number;
  flat_days?: number;
  daily_win_rate?: string;
  daily_payoff_ratio?: string;
  trading_days?: number;
  daily_return_samples?: number;
  insufficient_sample_reason?: string;
}

export interface GetPortfolioPerformanceReq {
  /** logical_account_id、tag_id、environment 三选一 */
  logical_account_id?: string;
  tag_id?: string;
  start_time?: string;
  end_time?: string;
  btc_denominated?: boolean;
  /** 按环境汇总同一结算币的全部组合 */
  environment?: AccountEnvironment;
  /** 按环境汇总时的结算币；环境里只有一种结算币时可以不填 */
  settlement_asset?: string;
}

export interface GetPortfolioPerformanceRsp {
  ret_info: RetInfo;
  settlement_asset?: string;
  environment?: AccountEnvironment;
  btc_denominated?: boolean;
  current_equity?: string;
  current_nav?: string;
  window_return?: string;
  window_net_pnl?: string;
  curve?: PortfolioNavPoint[];
  period_returns?: PortfolioPeriodReturn[];
  metrics?: PortfolioMetrics;
  underwater?: PortfolioDrawdownPoint[];
  cashflows?: Cashflow[];
  pending_cashflow_count?: number;
  drawdown_warning_threshold?: string;
  drawdown_exceeds_threshold?: boolean;
}

// ===== 组合标签与跨账户净敞口 =====

export interface PortfolioTag {
  tag_id: string;
  space_id: string;
  name: string;
  description?: string;
  color?: string;
  logical_account_ids?: string[];
  environment?: AccountEnvironment;
  settlement_asset?: string;
  created_at?: string;
  updated_at?: string;
}

export interface CreatePortfolioTagReq {
  name: string;
  description?: string;
  color?: string;
  logical_account_ids?: string[];
}

export interface UpdatePortfolioTagReq {
  tag_id: string;
  name: string;
  description?: string;
  color?: string;
}

export interface SetPortfolioTagMembersReq {
  tag_id: string;
  logical_account_ids: string[];
}

export interface CrossAccountExposureItem {
  asset: string;
  signed_quantity: string;
  net_notional: string;
  gross_notional: string;
  long_notional: string;
  short_notional: string;
  logical_account_count: number;
  logical_account_ids?: string[];
  equity_ratio?: string;
  exceeds_threshold?: boolean;
  valuation_incomplete?: boolean;
}

export interface QueryCrossAccountExposureReq {
  environment?: AccountEnvironment;
  tag_id?: string;
  settlement_asset?: string;
}

export interface QueryCrossAccountExposureRsp {
  ret_info: RetInfo;
  environment?: AccountEnvironment;
  settlement_asset?: string;
  logical_account_count?: number;
  total_equity?: string;
  total_equity_incomplete?: boolean;
  concentration_threshold?: string;
  items?: CrossAccountExposureItem[];
}

// ===== 加密货币盈亏贡献榜与 K 线持仓复盘 =====

export interface PositionPnlLeader {
  asset: string;
  signed_quantity: string;
  current_price: string;
  past_price: string;
  price_change_pct: string;
  current_notional: string;
  estimated_pnl: string;
  logical_account_count: number;
  logical_account_ids?: string[];
}

export interface QueryPositionPnlLeadersReq {
  logical_account_id?: string;
  tag_id?: string;
  environment?: AccountEnvironment;
  settlement_asset?: string;
  window_hours?: number;
}

export interface QueryPositionPnlLeadersRsp {
  ret_info: RetInfo;
  environment?: AccountEnvironment;
  settlement_asset?: string;
  window_hours?: number;
  as_of?: string;
  note?: string;
  gainers?: PositionPnlLeader[];
  losers?: PositionPnlLeader[];
  skipped_assets?: string[];
}

export interface PublicKline {
  open_time: string;
  close_time: string;
  open: string;
  high: string;
  low: string;
  close: string;
  volume: string;
}

export interface AssetLogicalHolding {
  logical_account_id: string;
  logical_account_name: string;
  trading_account_id: string;
  trading_account_name: string;
  exchange: Exchange | string;
  execution_mode: ExecutionMode;
  market_type: MarketType | string;
  instrument_id: string;
  signed_quantity: string;
  mark_price?: string;
  market_value?: string;
  /** 仅永续合约与模拟盘返回成本价（show_cost_line=true）；实盘现货不返回 */
  entry_price?: string;
  show_cost_line?: boolean;
  unrealized_pnl?: string;
}

export interface AssetFillMarker {
  fill_id: string;
  order_id: string;
  logical_account_id: string;
  logical_account_name: string;
  trading_account_id: string;
  market_type: MarketType | string;
  instrument_id: string;
  side: OrderSide;
  price: string;
  quantity: string;
  fee?: string;
  fee_asset?: string;
  realized_pnl?: string;
  traded_at: string;
}

export interface GetPositionAssetDetailReq {
  asset: string;
  logical_account_id?: string;
  tag_id?: string;
  environment?: AccountEnvironment;
  settlement_asset?: string;
  days?: number;
}

export interface GetPositionAssetDetailRsp {
  ret_info: RetInfo;
  asset?: string;
  settlement_asset?: string;
  kline_symbol?: string;
  kline_market_type?: string;
  start_time?: string;
  end_time?: string;
  klines?: PublicKline[];
  holdings?: AssetLogicalHolding[];
  fills?: AssetFillMarker[];
  fills_truncated?: boolean;
  /** 模拟盘成交明细保留边界（Unix 毫秒字符串）；0 或空表示无模拟盘截断边界 */
  fill_retention_boundary_at?: string;
  fill_retention_days?: number;
  fill_retention_note?: string;
}

// ===== 资产日报计划 =====

export type DigestScopeType = "SPACE" | "LOGICAL_ACCOUNT" | "TAG";

export interface DigestSchedule {
  schedule_id: string;
  space_id: string;
  scope_type: DigestScopeType | string;
  scope_id: string;
  enabled?: boolean;
  timezone: string;
  send_time: string;
  redact_amount?: boolean;
  last_sent_date?: string;
  last_error?: string;
  created_at?: string;
  updated_at?: string;
}

export interface UpsertDigestScheduleReq {
  schedule_id?: string;
  scope_type: DigestScopeType;
  scope_id: string;
  enabled: boolean;
  timezone: string;
  send_time: string;
  redact_amount: boolean;
}

export interface DigestDeliveryTarget {
  target_id: string;
  target_type: string;
  success?: boolean;
  error_message?: string;
}

export interface TriggerDigestNowRsp {
  ret_info: RetInfo;
  title?: string;
  markdown_body?: string;
  attempted?: number;
  succeeded?: number;
  results?: DigestDeliveryTarget[];
}

// ===== 风控 =====

export type RiskRuleName = "daily_loss_ratio" | "daily_loss_amount" | "drawdown" | "margin_ratio" | "unified_mmr";

export type RiskAction = "ALERT" | "PAUSE" | "PAUSE_REDUCE" | "PAUSE_FLATTEN";

export interface RiskRule {
  rule: RiskRuleName | string;
  enabled?: boolean;
  /** 亏损比例与回撤写小数（0.05 即 5%），金额按组合结算币；保证金规则是阈值本身 */
  limit?: string;
  action?: RiskAction | "" | string;
  /** 只在生效设置里：取的是组合单独设置 */
  overridden?: boolean;
  /** 只有 PAUSE_REDUCE 能填：减仓比例小数（0.1 即 10%） */
  reduce_ratio?: string;
}

/** 下单前上限：权重与杠杆是权益的倍数，空表示没设置；每小时额度的键是标的 ID 或 *，没有条目表示不限。 */
export interface RiskLimits {
  max_symbol_weight?: string;
  max_gross_weight?: string;
  max_leverage?: string;
  hourly_cap_spot?: Record<string, string>;
  hourly_cap_swap?: Record<string, string>;
}

export interface RiskSettings {
  /** 空间默认里写了的规则；没写的用内置默认（亏损规则关闭，保证金规则开启） */
  defaults?: RiskRule[];
  overrides?: RiskRule[];
  /** 全部规则的最终生效值 */
  effective?: RiskRule[];
  default_limits?: RiskLimits;
  override_limits?: RiskLimits;
  effective_limits?: RiskLimits;
}

export interface UpdateRiskSettingsReq {
  /** 不传时改空间默认 */
  logical_account_id?: string;
  /** 本范围的全部规则：没列出的规则在组合上跟随默认、在空间默认里用内置默认 */
  rules: RiskRule[];
  /** 本范围的全部下单前上限，和规则一样整份替换：不传等于清空 */
  limits: RiskLimits;
}

export interface RiskRuleStatus {
  setting: RiskRule;
  /** 当前值；算不出时为空 */
  current?: string;
  /** 以下时刻都是 Unix 毫秒字符串 */
  since?: string;
  point_time?: string;
  base_time?: string;
  base_equity?: string;
  net_cashflow?: string;
  equity?: string;
}

export interface RiskEvent {
  event_id: string;
  logical_account_id: string;
  rule: RiskRuleName | string;
  action: RiskAction | string;
  limit: string;
  observed: string;
  base_time?: string;
  base_equity?: string;
  net_cashflow?: string;
  equity?: string;
  degraded?: boolean;
  triggered_at: string;
  released_at?: string;
  release_source?: string;
  release_note?: string;
  /** 清仓动作状态：还没发起或不需要清仓时为空 */
  flatten_status?: string;
}

export interface RiskStatus {
  logical_account_id: string;
  name: string;
  environment: AccountEnvironment;
  control_mode: ControlMode;
  settlement_asset: string;
  restricted?: boolean;
  rules?: RiskRuleStatus[];
  active_events?: RiskEvent[];
  latest_equity?: string;
  latest_time?: string;
  degraded?: boolean;
  settings_error?: string;
  /** 开着规则却读不到数据时的说明 */
  data_error?: string;
  /** 保证金率风控是否对这个组合生效（实盘、有生产环境的永续账户） */
  margin_applicable?: boolean;
  /** 因全部组合风控记录限制开仓时的原因，空表示没有 */
  total_restriction?: string;
}

/** 全部组合风控：本空间同一环境、同一结算币分桶下的组合合计，只看当日亏损。 */
export interface TotalRiskSettings {
  environment: AccountEnvironment;
  settlement_asset: string;
  /** 固定两条：当日亏损比例、当日亏损金额（该分桶的结算币） */
  rules?: RiskRule[];
}

export interface UpdateTotalRiskSettingsReq {
  environment: AccountEnvironment;
  settlement_asset: string;
  /** 整份替换 */
  rules: RiskRule[];
}

export interface TotalRiskEvent {
  environment: AccountEnvironment;
  settlement_asset: string;
  /** logical_account_id 为空，金额单位是该分桶的结算币；flatten_status 是同分桶各组合清仓进度的汇总 */
  event: RiskEvent;
  /** 清仓部分完成或失败的组合名 */
  flatten_incomplete?: string[];
}

export interface TotalRiskStatus {
  environment: AccountEnvironment;
  restricted?: boolean;
  /** 该分桶的结算币（也是合计与上限金额的单位） */
  settlement_asset: string;
  rules?: RiskRuleStatus[];
  active_events?: TotalRiskEvent[];
  latest_equity?: string;
  latest_time?: string;
  degraded?: boolean;
  account_count?: number;
  stale_accounts?: string[];
  settings_error?: string;
}

export interface ListTotalRiskStatusReq {
  environment?: AccountEnvironment;
  settlement_asset?: string;
}

export interface ListTotalRiskEventsReq {
  environment?: AccountEnvironment;
  settlement_asset?: string;
  active_only?: boolean;
  page?: Page;
}

export interface ReleaseTotalRiskEventsReq {
  environment: AccountEnvironment;
  settlement_asset: string;
  event_ids: string[];
  note: string;
}

export interface ListRiskStatusReq {
  environment?: AccountEnvironment;
  logical_account_id?: string;
}

export interface ListRiskEventsReq {
  logical_account_id?: string;
  active_only?: boolean;
  page?: Page;
}

export interface ReleaseRiskEventsReq {
  logical_account_id: string;
  event_ids: string[];
  note: string;
}
