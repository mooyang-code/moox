import type { Page, PageResult } from "@/api/page";

export type { Page, PageResult };

export interface RetInfo {
  code: number | string;
  msg: string;
}

/** 交易所：binance 币安、okx OKX、ashare A 股、hkex 港股、usstock 美股（接口里的小写文本） */
export type Exchange = "binance" | "okx" | "ashare" | "hkex" | "usstock";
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

export const PositionSide = {
  UNSPECIFIED: 0,
  NET: 1
} as const;
export type PositionSide = (typeof PositionSide)[keyof typeof PositionSide];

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
  BLOCKED: 6
} as const;
export type TargetLaneState = (typeof TargetLaneState)[keyof typeof TargetLaneState];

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
  /** 最近一次检测的结果（JSON） */
  inspection_json?: string;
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
}

export interface LogicalAccountMember {
  trading_account_id: string;
  enabled: boolean;
  priority: number;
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
  /** 近 24 小时权益绝对变化，历史点不足时为空 */
  equity_change_24h?: string;
  /** 近 24 小时权益变化比例（如 0.05 表示 +5%），历史点不足或起点为 0 时为空 */
  equity_change_pct_24h?: string;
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
  position_side: PositionSide;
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
  position_side: PositionSide;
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
  position_side: PositionSide;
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
  session_started_at?: number | string;
  strategy_id: string;
  bar_end_time: number | string;
  valid_until?: number | string;
  weights?: ShadowWeight[];
  equity?: string;
  equity_source_time?: number | string;
  reference_prices?: Record<string, string>;
  targets?: InstrumentQuantity[];
  recorded_at?: number | string;
}

export interface TradableInstrument {
  instrument_id: string;
  quantity_step: string;
  min_quantity: string;
  min_notional: string;
  price_tick: string;
}

export interface BlockedTarget extends InstrumentQuantity {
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
  bar_end_time?: number | string;
  valid_until?: number | string;
}

export interface OperatorAction {
  action_id: string;
  logical_account_id: string;
  action_type: string;
  reason: string;
  status: string;
  result_json: string;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface RemainingPosition {
  instrument_id?: string;
  asset?: string;
  quantity: string;
  reason: string;
}

export interface FlattenAccountResult {
  trading_account_id: string;
  status: string;
  child_order_ids?: string[];
  remaining_positions?: RemainingPosition[];
  /** 下不了单的现货零头，不算剩余 */
  dust_positions?: RemainingPosition[];
  error?: string;
}

export interface FlattenResult {
  accounts: FlattenAccountResult[];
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
  margin_mode?: string;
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
  position_side?: PositionSide;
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

export interface EquityPoint {
  bucket_time: string;
  equity: string;
  available_funds: string;
  used_margin: string;
  unrealized_pnl?: string;
  source_time: string;
}

export interface ExecutionCapabilities {
  can_place_order: boolean;
  unavailable_reason: string;
  order_types: OrderType[];
  fill_policies: FillPolicy[];
  can_close_paper_account: boolean;
  /** 能否查询资金流水（币安现货没有统一流水接口） */
  ledger?: boolean;
}

/** 资金流水类型：TRADE、FEE、REALIZED_PNL、FUNDING_FEE、TRANSFER、LIQUIDATION、INTEREST、OTHER */
export type LedgerType = "TRADE" | "FEE" | "REALIZED_PNL" | "FUNDING_FEE" | "TRANSFER" | "LIQUIDATION" | "INTEREST" | "OTHER";

export interface LedgerEntry {
  id: string;
  time: string;
  type: LedgerType;
  exchange_type?: string;
  asset: string;
  amount: string;
  exchange_symbol?: string;
  trade_id?: string;
  info?: string;
  market_type?: MarketType;
}

export interface ListAccountLedgerReq {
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
  inspected_at?: number | string;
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

/** 收益拆解。proto3 的零值不出现在 JSON 里：没有的数组就是空，没有的布尔就是 false */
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
