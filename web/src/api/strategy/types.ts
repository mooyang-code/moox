export { TotalState } from "@/api/page";
export type { Page, PageResult } from "@/api/page";

// 时刻字段（*_at、bar_end_time、bar_start_time、valid_until、回放的起止与进度、首末根）在 JSON 里是 Unix 毫秒的数字字符串，"0" 表示没有；
// 读取一律经 utils/time-zone 的 toInstantMs / formatInstant，不要直接 Date.parse 或按真值判断有没有。

/** 一个标的的目标权重。 */
export interface InstrumentWeight {
  instrument_id: string;
  target_weight: string;
  /** 目标所在的市场（spot | swap | equity）：同一个标的的现货、永续各是一个目标。 */
  market: string;
  /** 保持当前持仓数量不动（市场不可用或只缺上一根时的冻结）；此时 target_weight 是上一期的目标权重，用来给它预留组合预算 */
  hold: boolean;
}

/** 策略定义：一份 DSL 文本及其内容哈希。 */
export interface Strategy {
  strategy_id: string;
  name: string;
  dsl_yaml: string;
  dsl_hash: string;
  created_at: string;
  updated_at: string;
}

/** 实例：定义 + 一个或两个计算任务（市场 → 任务，创建时选定，永久独占，不可改）+ 可选的组合账户；启用时固化 resolved_json。 */
export interface StrategyInstance {
  instance_id: string;
  strategy_id: string;
  /** 关联策略定义的名称（由服务端关联带出）。 */
  strategy_name: string;
  space_id: string;
  factor_tasks: Record<string, string>;
  logical_account_id: string;
  enabled: boolean;
  session_id: string;
  resolved_json: string;
  health: "ok" | "degraded" | string;
  created_at: string;
  updated_at: string;
  /** 引用的、已在因子服务里不存在的任务（只对停用实例检查）：删除实例没做完，或任务被另外删掉；删除实例即可清理。 */
  missing_factor_tasks?: string[];
  /** 确认实盘的时刻；"0" 表示试运行（挂了账户的实例启用后只发影子目标、不下单）。没挂账户的实例启用时写入，停用、修改都清空。 */
  confirmed_at: string;
  /** 已启用但本期暂不求值的原因，空表示没有：目前只有 history_seeding（绑定的数据集或其源数据集正在历史补齐）。 */
  pending_reason?: string;
  /** 策略周期（取自最近一次会话固化的解析结果，未启用过时为空；如 1m、5m、1h、1d） */
  bar: string;
  /** 当前会话最近处理的一期：周期（毫秒数字字符串）、ok | skipped、跳过原因；停用或还没有结果时为 "0" 与空串。只有列表与详情返回。 */
  last_bar_end_time?: string;
  last_status?: string;
  last_skip_reason?: string;
  /** 当前目标（最近一期 ok）的周期、有效期与标的个数；没有时为 "0" 与 0。只有列表与详情返回。 */
  target_bar_end_time?: string;
  target_valid_until?: string;
  target_count?: number;
}

/** 一个处理过的周期：ok 带目标，skipped 带原因。 */
export interface StrategyResult {
  result_id: string;
  instance_id: string;
  session_id: string;
  bar_end_time: string;
  valid_until: string;
  status: "ok" | "skipped" | string;
  skip_reason: string;
  dsl_hash: string;
  targets: InstrumentWeight[];
  summary_json: string;
  input_json: string;
  publish_status: "none" | "pending" | "sent" | "cancelled" | string;
  created_at: string;
  /** 这一期算出的下一期可变成员参数（JSON：成员键 → 参数名 → {default, overrides}）；没有可变成员时为空串。 */
  next_params_json: string;
  /** 被因子侧接受的时刻；"0" 表示还没送达。 */
  params_delivered_at: string;
  /** 被因子侧明确拒绝的原因（不再重试）。 */
  params_error: string;
}

/** 一条规则下一个标的的解释。 */
export interface StrategyResultItem {
  rule_id: string;
  instrument_id: string;
  /** 入选的权重进入的市场，其余是所选行所在的市场。 */
  market: string;
  stage: string;
  score: string;
  rank: number;
  weight: string;
  reason: string;
  /** 乘在输出权重上的仓位系数（weight 已乘过）；规则没写 scale 时为空。 */
  scale?: string;
}

export interface StrategyResultDetail {
  result: StrategyResult;
  items: StrategyResultItem[];
  dsl_yaml: string;
  resolved_json: string;
}

export interface StrategyTargetSnapshot {
  targets: InstrumentWeight[];
  session_id: string;
  bar_end_time: string;
  valid_until: string;
  result_id: string;
}

/**
 * 建实例要绑定的因子任务，由后端按 DSL 推出（管理台不自己解析 DSL）。
 * marketDeclared 为 false 时只绑一个主帧任务、市场由用户选；附加来源的任务键按所选市场拼成 来源名:市场。
 */
export interface StrategyTaskRequirement {
  pool: boolean;
  marketDeclared: boolean;
  /** 要绑定的任务键（市场确定时才有）：主帧市场（现货在前）、附加来源的 来源名:市场 */
  taskKeys: string[];
  /** 附加来源（声明顺序） */
  sources: { name: string; frequency: string }[];
  /** 据此建不了实例的问题（中文） */
  problems: string[];
  /** 策略声明了 factor_params（动态调参） */
  tuned: boolean;
  /** 策略池的分配方式：fixed | rotation | inv_vol | drift，非池为空 */
  poolAllocationMethod: string;
  /** 策略池为 drift 时的 allocation.start 或 allocation.initial.at，其余为空 */
  poolDriftStart: string;
}

export interface ValidateStrategyResult {
  diagnostics: string[];
  resolved_json: string;
  trial: StrategyResult | null;
  trial_items: StrategyResultItem[];
  /** DSL 能解析时给出 */
  requirement: StrategyTaskRequirement | null;
}

/** 回放在一个市场读取的计算任务与它的结果数据集。 */
export interface ReplayTask {
  factor_task_id: string;
  dataset_id: string;
}

/** 基于 View 的研究回放任务。 */
export interface Replay {
  replay_id: string;
  strategy_id: string;
  dsl_yaml: string;
  space_id: string;
  /** 各市场（spot | swap | equity）读取的计算任务与结果 View。 */
  tasks: Record<string, ReplayTask>;
  start_time: string;
  end_time: string;
  /** 现货与股票的单边手续费、永续的单边手续费（bps）。 */
  spot_fee_bps: number;
  swap_fee_bps: number;
  /** 滑点（bps）：成交价在基准成交价（close 模式为收盘价、next_open 模式为次根开盘价）上按方向加减这个比例，买入上浮、卖出下浮。 */
  slippage_bps: number;
  /** 调仓阈值（比例）：差额不超过目标金额的这个比例时不调仓；0 表示每根精确调仓。 */
  rebalance_threshold: number;
  /** 永续持仓结算资金费用的列（本根累计的资金费率）；空串表示不计。 */
  funding_column: string;
  status: "queued" | "running" | "succeeded" | "failed" | "cancelled" | string;
  progress_time: string;
  metrics_json: string;
  error: string;
  created_at: string;
  updated_at: string;
  /** 被回放的 DSL 版本（内容哈希）。列表不带 dsl_yaml 全文，详情才有。 */
  dsl_hash: string;
  /** 从实例发起时的来源实例与固化 DSL 的会话。 */
  instance_id: string;
  session_id: string;
  /** 回放所用的日历（crypto_24x7 | cn_stock | hk_stock | us_stock）：股票日线的区间按市场当地日期解释（A 股是上海日期）。 */
  calendar: string;
  /** 主帧的因子数据来源：view 读结果 View；compute 是因子现算（经主机网关调因子引擎，按因子机本地 K 线与回放中的参数现算）。 */
  input: ReplayInput | string;
  /** 成交价模式：close 当期收盘价；next_open 次根开盘价（Delay 1）。 */
  fill_mode: ReplayFillMode | string;
  /** 紧凑落盘模式：不保存逐期 targets_json 与 positions_json，仅保留曲线、指标、摘要与事件。 */
  compact_bars: boolean;
  /** 是否固定为基准（不受保留期与条数上限清理）。 */
  pinned: boolean;
}

/** 回放主帧的因子数据来源。 */
export type ReplayInput = "view" | "compute";

/** 回放成交价模式。 */
export type ReplayFillMode = "close" | "next_open";

/** 回放中一个周期的记录；brief 列表不含目标、持仓与摘要 JSON。 */
export interface ReplayBar {
  bar_end_time: string;
  status: string;
  targets: InstrumentWeight[];
  positions_json: string;
  summary_json: string;
  /** 这一期因子实际生效的、由回放逐期提交的可变成员参数（成员键 → 参数名 → {default, overrides}）；只有因子现算的调参策略有内容。 */
  params_json: string;
  bar_return: number;
  equity: number;
  turnover: number;
  fee: number;
  /** 期末现货类持仓的市值之和；永续持仓的净名义价值（多头为正、空头为负）与总名义价值之和（绝对值相加）。 */
  spot_value: number;
  swap_value: number;
  swap_gross_value: number;
  holdings: number;
  frozen: number;
  skip_reason: string;
  unfilled: number;
  liquidated: number;
}

/** 回放单标的仓位状态变化与缺价清算动作类型。 */
export type ReplayInstrumentAction =
  | "open_long"
  | "close_long"
  | "open_short"
  | "close_short"
  | "reverse_long_to_short"
  | "reverse_short_to_long"
  | "liquidated";

/** 回放单标的在某个市场的一次仓位状态变化或缺价清算事件。 */
export interface ReplayInstrumentEvent {
  bar_end_time: string;
  bar_start_time: string;
  action: ReplayInstrumentAction | string;
  prev_quantity: number;
  quantity: number;
  price: number;
  value: number;
}

/** IS/OOS 样本内外切分中单段（样本内或样本外）的绩效摘要。 */
export interface ReplaySplitSegment {
  bars: number;
  ok_bars: number;
  first_bar_end: string;
  last_bar_end: string;
  total_return: number;
  annualized_return: number | null;
  max_drawdown: number;
  sharpe_ratio: number | null;
  daily_sharpe_ratio: number | null;
  average_turnover: number;
}

/** 按指定切分时刻重算已有回放曲线的样本内（IS）与样本外（OOS）对比结果。 */
export interface ReplaySplitEvaluation {
  split_time: string;
  in_sample: ReplaySplitSegment;
  out_of_sample: ReplaySplitSegment;
  sharpe_consistency: number | null;
  daily_sharpe_consistency: number | null;
  note: string;
}

/** 服务端 CompareReplays 请求参数。 */
export interface CompareReplaysRequest {
  replay_ids: string[];
  benchmark_id?: string;
  base_weights?: Record<string, number>;
  candidate_id?: string;
  candidate_weight?: number;
}

/** 单条回放在共同对齐区间上的重算绩效、超额指标与归零累计收益曲线。 */
export interface ReplayCompareSeries {
  replay_id: string;
  total_return: number;
  annualized_return: number | null;
  annualized_volatility: number | null;
  daily_sharpe_ratio: number | null;
  max_drawdown: number;
  calmar_ratio: number | null;
  excess_total_return: number | null;
  excess_annualized_return: number | null;
  tracking_error: number | null;
  information_ratio: number | null;
  cumulative_returns: number[];
  bankrupt_in_overlap: boolean;
}

export interface CorrelationMatrixRow {
  replay_id: string;
  values: Array<number | null>;
}

export interface CorrelationMatrix {
  samples: number;
  min_samples: number;
  insufficient_sample: boolean;
  rows: CorrelationMatrixRow[];
}

export interface PortfolioComparisonStats {
  total_return: number;
  annualized_return: number | null;
  annualized_volatility: number | null;
  daily_sharpe_ratio: number | null;
  max_drawdown: number;
}

export interface MarginalContribution {
  normalized_base_weights: Record<string, number>;
  candidate_id: string;
  candidate_weight: number;
  before: PortfolioComparisonStats;
  after: PortfolioComparisonStats;
  delta_total_return: number;
  delta_annualized_return: number | null;
  delta_annualized_volatility: number | null;
  delta_daily_sharpe_ratio: number | null;
  delta_max_drawdown: number;
  candidate_base_correlation: number | null;
  candidate_base_downside_correlation: number | null;
  base_downside_samples: number;
  note: string;
}

/** 服务端 CompareReplays 共同区间日频对齐对比响应。 */
export interface ReplayComparison {
  calendar: string;
  annualization_days: number;
  overlap_days: number;
  overlap_start_time: string;
  overlap_end_time: string;
  curve_times: string[];
  items: ReplayCompareSeries[];
  full_correlation: CorrelationMatrix;
  downside_correlation: CorrelationMatrix;
  benchmark_id: string;
  marginal: MarginalContribution | null;
  note: string;
}

/** strategy_id、dsl_yaml、instance_id 三选一。 */
export interface StartReplayRequest {
  strategy_id?: string;
  dsl_yaml?: string;
  instance_id?: string;
  /** 市场 → 回放读取的计算任务；从实例发起时可省略（读实例关联的任务），给了必须一致。 */
  factor_tasks: Record<string, string>;
  /** 回放区间 [start_time, end_time)，Unix 毫秒。 */
  start_time: number;
  end_time: number;
  spot_fee_bps: number;
  swap_fee_bps: number;
  /** 滑点（bps，0～200）：成交价在基准成交价（close 模式为收盘价、next_open 模式为次根开盘价）上按方向加减这个比例。 */
  slippage_bps: number;
  /** 调仓阈值（比例，0～0.5）；0 表示每根精确调仓。 */
  rebalance_threshold: number;
  /** 可选：永续持仓按这一列结算资金费；不写不计。 */
  funding_column?: string;
  /** 主帧的因子数据来源，不写按 view；声明了 factor_params 的策略必须用 compute。 */
  input?: ReplayInput;
  /** 成交价模式，不写按 close；next_open 按次根开盘价（Delay 1）成交。 */
  fill_mode?: ReplayFillMode;
  /** 紧凑落盘模式：不保存逐期 targets_json 与 positions_json。 */
  compact_bars?: boolean;
}

/** 发起回放的结果：任务与实际回放的根数、首末根 bar_end。 */
export interface StartedReplay {
  replay: Replay;
  bar_count: number;
  first_bar_end: string;
  last_bar_end: string;
}

/** 实例外显设置里隐藏的内容（默认全部展示）：只影响控制台展示与默认导出，不影响 View 的列和策略能读到的数据。 */
export interface DisplayHidden {
  categories: string[];
  members: string[];
  columns: string[];
}
