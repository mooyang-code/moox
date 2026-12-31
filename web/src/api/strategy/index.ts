import { call, RequestError } from "@/api/http";
import { ErrorCode } from "@/api/ret-info";
import type { Page, PageResult } from "@/api/page";
import { readAllPages } from "@/api/read-all-pages";
import type {
  CompareReplaysRequest,
  CorrelationMatrix,
  DisplayHidden,
  InstrumentWeight,
  MarginalContribution,
  PortfolioComparisonStats,
  Replay,
  ReplayBar,
  ReplayCompareSeries,
  ReplayComparison,
  ReplayInstrumentEvent,
  ReplaySplitEvaluation,
  ReplaySplitSegment,
  StartedReplay,
  StartReplayRequest,
  Strategy,
  StrategyInstance,
  StrategyResult,
  StrategyResultDetail,
  StrategyResultItem,
  StrategyTargetSnapshot,
  StrategyTaskRequirement,
  ValidateStrategyResult
} from "./types";

/** 时刻字段原样保留 JSON 里的毫秒数字字符串，缺省为 "0"（没有）。 */
function instant(value: unknown): string {
  return value === undefined || value === null || value === "" ? "0" : String(value);
}

function normalizeStrategy(value: Partial<Strategy> | null | undefined): Strategy {
  return {
    strategy_id: value?.strategy_id ?? "",
    name: value?.name ?? "",
    dsl_yaml: value?.dsl_yaml ?? "",
    dsl_hash: value?.dsl_hash ?? "",
    created_at: instant(value?.created_at),
    updated_at: instant(value?.updated_at)
  };
}

/** 接口里的 StrategyTaskRequirement（下划线字段名），页面用的是 StrategyTaskRequirement。 */
interface TaskRequirementWire {
  pool: boolean;
  market_declared: boolean;
  task_keys: string[];
  sources: { name: string; frequency: string }[];
  problems: string[];
  tuned: boolean;
  pool_allocation_method: string;
  pool_drift_start: string;
}

/** ValidateStrategy 的响应；校验不通过时错误响应体里也带 diagnostics 与 requirement。 */
interface ValidateStrategyRsp {
  diagnostics: string[];
  resolved_json: string;
  trial?: StrategyResult;
  trial_items: StrategyResultItem[];
  requirement?: TaskRequirementWire;
}

function normalizeRequirement(value: TaskRequirementWire | undefined): StrategyTaskRequirement | null {
  if (!value) return null;
  return {
    pool: Boolean(value.pool),
    marketDeclared: Boolean(value.market_declared),
    taskKeys: (value.task_keys ?? []).map(String),
    sources: (value.sources ?? []).map(item => ({
      name: String(item?.name ?? ""),
      frequency: String(item?.frequency ?? "")
    })),
    problems: (value.problems ?? []).map(String),
    tuned: Boolean(value.tuned),
    poolAllocationMethod: value.pool_allocation_method ?? "",
    poolDriftStart: value.pool_drift_start ?? ""
  };
}

function normalizeInstance(value: Partial<StrategyInstance> | null | undefined): StrategyInstance {
  return {
    instance_id: value?.instance_id ?? "",
    strategy_id: value?.strategy_id ?? "",
    strategy_name: value?.strategy_name ?? "",
    space_id: value?.space_id ?? "",
    factor_tasks: { ...(value?.factor_tasks ?? {}) },
    logical_account_id: value?.logical_account_id ?? "",
    enabled: Boolean(value?.enabled),
    session_id: value?.session_id ?? "",
    resolved_json: value?.resolved_json || "{}",
    health: value?.health || "ok",
    created_at: instant(value?.created_at),
    updated_at: instant(value?.updated_at),
    missing_factor_tasks: [...(value?.missing_factor_tasks ?? [])],
    confirmed_at: instant(value?.confirmed_at),
    pending_reason: value?.pending_reason ?? "",
    bar: value?.bar ?? "",
    last_bar_end_time: instant(value?.last_bar_end_time),
    last_status: value?.last_status ?? "",
    last_skip_reason: value?.last_skip_reason ?? "",
    target_bar_end_time: instant(value?.target_bar_end_time),
    target_valid_until: instant(value?.target_valid_until),
    target_count: Number(value?.target_count ?? 0)
  };
}

function normalizeTarget(value: Partial<InstrumentWeight> | null | undefined): InstrumentWeight {
  return {
    instrument_id: value?.instrument_id ?? "",
    target_weight: value?.target_weight ?? "0",
    market: value?.market ?? "",
    hold: Boolean(value?.hold)
  };
}

function normalizeResult(value: Partial<StrategyResult> | null | undefined): StrategyResult {
  return {
    result_id: value?.result_id ?? "",
    instance_id: value?.instance_id ?? "",
    session_id: value?.session_id ?? "",
    bar_end_time: instant(value?.bar_end_time),
    valid_until: instant(value?.valid_until),
    status: value?.status ?? "",
    skip_reason: value?.skip_reason ?? "",
    dsl_hash: value?.dsl_hash ?? "",
    targets: (value?.targets ?? []).map(normalizeTarget),
    summary_json: value?.summary_json || "{}",
    input_json: value?.input_json || "{}",
    publish_status: value?.publish_status ?? "",
    created_at: instant(value?.created_at),
    next_params_json: value?.next_params_json ?? "",
    params_delivered_at: instant(value?.params_delivered_at),
    params_error: value?.params_error ?? ""
  };
}

function normalizeItem(value: Partial<StrategyResultItem> | null | undefined): StrategyResultItem {
  return {
    rule_id: value?.rule_id ?? "",
    instrument_id: value?.instrument_id ?? "",
    market: value?.market ?? "",
    stage: value?.stage ?? "",
    score: value?.score ?? "",
    rank: Number(value?.rank ?? 0),
    weight: value?.weight ?? "",
    reason: value?.reason ?? "",
    scale: value?.scale ?? ""
  };
}

function normalizeReplay(value: Partial<Replay> | null | undefined): Replay {
  return {
    replay_id: value?.replay_id ?? "",
    strategy_id: value?.strategy_id ?? "",
    dsl_yaml: value?.dsl_yaml ?? "",
    space_id: value?.space_id ?? "",
    tasks: Object.fromEntries(
      Object.entries(value?.tasks ?? {}).map(([market, task]) => [
        market,
        { factor_task_id: task?.factor_task_id ?? "", dataset_id: task?.dataset_id ?? "" }
      ])
    ),
    start_time: instant(value?.start_time),
    end_time: instant(value?.end_time),
    spot_fee_bps: Number(value?.spot_fee_bps ?? 0),
    swap_fee_bps: Number(value?.swap_fee_bps ?? 0),
    slippage_bps: Number(value?.slippage_bps ?? 0),
    rebalance_threshold: Number(value?.rebalance_threshold ?? 0),
    funding_column: value?.funding_column ?? "",
    status: value?.status ?? "",
    progress_time: instant(value?.progress_time),
    metrics_json: value?.metrics_json || "{}",
    error: value?.error ?? "",
    created_at: instant(value?.created_at),
    updated_at: instant(value?.updated_at),
    dsl_hash: value?.dsl_hash ?? "",
    instance_id: value?.instance_id ?? "",
    session_id: value?.session_id ?? "",
    calendar: value?.calendar ?? "",
    input: value?.input || "view",
    fill_mode: value?.fill_mode || "close",
    compact_bars: Boolean(value?.compact_bars),
    pinned: Boolean(value?.pinned)
  };
}

function normalizeReplayBar(value: Partial<ReplayBar> | null | undefined): ReplayBar {
  return {
    bar_end_time: instant(value?.bar_end_time),
    status: value?.status ?? "",
    targets: (value?.targets ?? []).map(normalizeTarget),
    positions_json: value?.positions_json || "{}",
    summary_json: value?.summary_json || "{}",
    params_json: value?.params_json || "{}",
    bar_return: Number(value?.bar_return ?? 0),
    equity: Number(value?.equity ?? 0),
    turnover: Number(value?.turnover ?? 0),
    fee: Number(value?.fee ?? 0),
    spot_value: Number(value?.spot_value ?? 0),
    swap_value: Number(value?.swap_value ?? 0),
    swap_gross_value: Number(value?.swap_gross_value ?? 0),
    holdings: Number(value?.holdings ?? 0),
    frozen: Number(value?.frozen ?? 0),
    skip_reason: value?.skip_reason ?? "",
    unfilled: Number(value?.unfilled ?? 0),
    liquidated: Number(value?.liquidated ?? 0)
  };
}

export interface NormalizedPageResult extends PageResult {
  page: number;
  size: number;
  total: number;
  has_more: boolean;
}

export interface PagedList<T> {
  items: T[];
  page: NormalizedPageResult;
}

function pageRequest(params: Page, defaultSize = 20): { page: number; size: number } {
  return { page: params.page ?? 1, size: params.size ?? defaultSize };
}

function normalizePageResult(value: PageResult | undefined, fallback: { page: number; size: number }): NormalizedPageResult {
  return {
    page: Number(value?.page ?? fallback.page),
    size: Number(value?.size ?? fallback.size),
    total: Number(value?.total ?? 0),
    has_more: Boolean(value?.has_more),
    ...(value?.total_state !== undefined ? { total_state: value.total_state } : {})
  };
}

function callStrategy<Req extends object, Rsp>(method: string, request: Req): Promise<Rsp> {
  return call<Req, Rsp>("strategy", method, request);
}

export async function createStrategy(strategy: { strategy_id?: string; dsl_yaml: string }) {
  const response = await callStrategy<{ strategy: typeof strategy }, { strategy?: Strategy }>("CreateStrategy", { strategy });
  return normalizeStrategy(response.strategy);
}

export async function updateStrategy(strategy_id: string, dsl_yaml: string) {
  const response = await callStrategy<{ strategy_id: string; dsl_yaml: string }, { strategy?: Strategy }>("UpdateStrategy", {
    strategy_id,
    dsl_yaml
  });
  return normalizeStrategy(response.strategy);
}

export async function getStrategy(strategy_id: string) {
  return (await getStrategyWithRequirement(strategy_id)).strategy;
}

/** 读取定义，连同后端按 DSL 推出的、建实例要绑定的因子任务。 */
export async function getStrategyWithRequirement(strategy_id: string) {
  const response = await callStrategy<{ strategy_id: string }, { strategy?: Strategy; requirement?: TaskRequirementWire }>(
    "GetStrategy",
    {
      strategy_id
    }
  );
  return { strategy: normalizeStrategy(response.strategy), requirement: normalizeRequirement(response.requirement) };
}

export async function deleteStrategy(strategy_id: string) {
  await callStrategy<{ strategy_id: string }, Record<string, never>>("DeleteStrategy", { strategy_id });
}

export async function listStrategies(params: Page = {}): Promise<PagedList<Strategy>> {
  const page = pageRequest(params);
  const response = await callStrategy<{ page: Page }, { strategies?: Strategy[]; page_result?: PageResult }>("ListStrategies", {
    page
  });
  return {
    items: (response.strategies ?? []).map(normalizeStrategy),
    page: normalizePageResult(response.page_result, page)
  };
}

/** 校验 DSL；给出 factor_tasks（市场 → 计算任务）时按任务的结果 View 解析绑定并在最新周期试算一次（读全部绑定的 View，不落库）。 */
export async function validateStrategy(
  dsl_yaml: string,
  factor_tasks: Record<string, string> = {}
): Promise<ValidateStrategyResult> {
  let response: ValidateStrategyRsp;
  try {
    response = await callStrategy<{ dsl_yaml: string; factor_tasks?: Record<string, string> }, ValidateStrategyRsp>(
      "ValidateStrategy",
      {
        dsl_yaml,
        factor_tasks: Object.keys(factor_tasks).length ? factor_tasks : undefined
      }
    );
  } catch (error) {
    // 只有服务端明确返回“参数无效”的校验失败才转成诊断结果；断网、HTTP、认证、空间失效等请求错误继续抛出，由页面按请求错误展示。
    // INVALID_PARAM：请求内容本身有问题（DSL 不合法、绑定无法解析）
    if (!(error instanceof RequestError) || !error.hasCode(ErrorCode.INVALID_PARAM)) throw error;
    const rejected = error.response as Partial<ValidateStrategyRsp> | undefined;
    const diagnostics: unknown = rejected?.diagnostics;
    const messages = Array.isArray(diagnostics)
      ? diagnostics.filter((item): item is string => typeof item === "string" && item !== "")
      : [];
    return {
      diagnostics: messages.length ? messages : [error.message],
      resolved_json: "",
      trial: null,
      trial_items: [],
      requirement: normalizeRequirement(rejected?.requirement)
    };
  }
  return {
    diagnostics: response.diagnostics ?? [],
    resolved_json: response.resolved_json ?? "",
    trial: response.trial ? normalizeResult(response.trial) : null,
    trial_items: (response.trial_items ?? []).map(normalizeItem),
    requirement: normalizeRequirement(response.requirement)
  };
}

export async function createInstance(instance: {
  instance_id?: string;
  strategy_id: string;
  factor_tasks: Record<string, string>;
  logical_account_id?: string;
}) {
  const response = await callStrategy<{ instance: typeof instance & { enabled: false } }, { instance?: StrategyInstance }>(
    "CreateStrategyInstance",
    { instance: { ...instance, enabled: false } }
  );
  return normalizeInstance(response.instance);
}

export async function getInstance(instance_id: string) {
  const response = await callStrategy<{ instance_id: string }, { instance?: StrategyInstance }>("GetStrategyInstance", {
    instance_id
  });
  return normalizeInstance(response.instance);
}

export async function listInstances(
  params: Page & { strategy_id?: string; enabled?: boolean } = {}
): Promise<PagedList<StrategyInstance>> {
  const page = pageRequest(params);
  const response = await callStrategy<
    { page: Page; strategy_id?: string; enabled?: boolean },
    { instances?: StrategyInstance[]; page_result?: PageResult }
  >("ListStrategyInstances", {
    page,
    strategy_id: params.strategy_id || undefined,
    // 清空筛选时下拉框给出空字符串：只在确实是布尔值时才发送。
    enabled: typeof params.enabled === "boolean" ? params.enabled : undefined
  });
  return {
    items: (response.instances ?? []).map(normalizeInstance),
    page: normalizePageResult(response.page_result, page)
  };
}

/** 读当前空间的全部实例（可按启用状态筛选），逐页读完。 */
export function listAllInstances(filter: { enabled?: boolean } = {}): Promise<StrategyInstance[]> {
  let read = 0;
  return readAllPages(async page => {
    const rsp = await listInstances({ page, size: 200, ...filter });
    read += rsp.items.length;
    return { items: rsp.items, hasMore: rsp.page.has_more || read < rsp.page.total };
  });
}

export async function setInstanceEnabled(instance_id: string, enabled: boolean) {
  const response = await callStrategy<{ instance_id: string; enabled: boolean }, { instance?: StrategyInstance }>(
    "SetStrategyInstanceEnabled",
    { instance_id, enabled }
  );
  return normalizeInstance(response.instance);
}

/**
 * 确认试运行中的实例转为实盘：下一期起目标交给 Trade 下单。session_id 是页面看过影子目标的那次启用，
 * 实例之后又重新启用过时被拒；失败由调用方提示。
 */
export async function confirmInstance(instance_id: string, session_id: string) {
  const response = await callStrategy<{ instance_id: string; session_id: string }, { instance?: StrategyInstance }>(
    "ConfirmStrategyInstance",
    { instance_id, session_id }
  );
  return normalizeInstance(response.instance);
}

/** 删除已停用的实例，连同它关联的计算任务和结果数据集；失败由调用方提示（超时时删除可能已做了一部分，重试安全）。 */
export async function deleteInstance(instance_id: string) {
  // incomplete 只在失败的响应里有意义（删除已开始，再删一次即可做完）；成功时为 false
  await callStrategy<{ instance_id: string }, { incomplete: boolean }>("DeleteStrategyInstance", { instance_id });
}

export async function listStrategyResults(
  instance_id: string,
  params: Page & { session_id?: string } = {}
): Promise<PagedList<StrategyResult>> {
  const page = pageRequest(params);
  const response = await callStrategy<
    { instance_id: string; session_id?: string; page: Page },
    { results?: StrategyResult[]; page_result?: PageResult }
  >("ListStrategyResults", { instance_id, session_id: params.session_id || undefined, page });
  return {
    items: (response.results ?? []).map(normalizeResult),
    page: normalizePageResult(response.page_result, page)
  };
}

/** 读取一个结果及其解释明细、所属会话固化的 DSL 版本与绑定解析。 */
export async function getStrategyResult(result_id: string): Promise<StrategyResultDetail> {
  const response = await callStrategy<
    { result_id: string },
    { result?: StrategyResult; items?: StrategyResultItem[]; dsl_yaml?: string; resolved_json?: string }
  >("GetStrategyResult", { result_id });
  return {
    result: normalizeResult(response.result),
    items: (response.items ?? []).map(normalizeItem),
    dsl_yaml: response.dsl_yaml ?? "",
    resolved_json: response.resolved_json || "{}"
  };
}

export async function listStrategyTargets(instance_id: string): Promise<StrategyTargetSnapshot> {
  const response = await callStrategy<
    { instance_id: string },
    { targets?: InstrumentWeight[]; session_id?: string; bar_end_time?: string; valid_until?: string; result_id?: string }
  >("ListStrategyTargets", { instance_id });
  return {
    targets: (response.targets ?? []).map(normalizeTarget),
    session_id: response.session_id ?? "",
    bar_end_time: instant(response.bar_end_time),
    valid_until: instant(response.valid_until),
    result_id: response.result_id ?? ""
  };
}

export async function startReplay(request: StartReplayRequest): Promise<StartedReplay> {
  const response = await callStrategy<
    StartReplayRequest,
    { replay?: Replay; bar_count?: number; first_bar_end?: string; last_bar_end?: string }
  >("StartReplay", request);
  return {
    replay: normalizeReplay(response.replay),
    bar_count: Number(response.bar_count ?? 0),
    first_bar_end: instant(response.first_bar_end),
    last_bar_end: instant(response.last_bar_end)
  };
}

export async function getReplay(replay_id: string) {
  const response = await callStrategy<{ replay_id: string }, { replay?: Replay }>("GetReplay", { replay_id });
  return normalizeReplay(response.replay);
}

export async function listReplays(params: Page = {}): Promise<PagedList<Replay>> {
  const page = pageRequest(params);
  const response = await callStrategy<{ page: Page }, { replays?: Replay[]; page_result?: PageResult }>("ListReplays", {
    page
  });
  return {
    items: (response.replays ?? []).map(normalizeReplay),
    page: normalizePageResult(response.page_result, page)
  };
}

/**
 * 分页读取回放的周期记录。brief 只返回曲线与摘要字段（每页最多 5000 根），用于权益曲线；
 * 完整记录含目标与持仓（每页最多 100 根），用于表格当前页。
 */
export async function listReplayBars(replay_id: string, params: Page & { brief?: boolean } = {}): Promise<PagedList<ReplayBar>> {
  const page = pageRequest(params, 50);
  const response = await callStrategy<
    { replay_id: string; page: Page; brief: boolean },
    { bars?: ReplayBar[]; page_result?: PageResult }
  >("ListReplayBars", {
    replay_id,
    page,
    brief: Boolean(params.brief)
  });
  return {
    items: (response.bars ?? []).map(normalizeReplayBar),
    page: normalizePageResult(response.page_result, page)
  };
}

function normalizeReplayInstrumentEvent(raw: Partial<ReplayInstrumentEvent> | null | undefined): ReplayInstrumentEvent {
  return {
    bar_end_time: instant(raw?.bar_end_time),
    bar_start_time: instant(raw?.bar_start_time),
    action: raw?.action ?? "",
    prev_quantity: Number(raw?.prev_quantity ?? 0),
    quantity: Number(raw?.quantity ?? 0),
    price: Number(raw?.price ?? 0),
    value: Number(raw?.value ?? 0)
  };
}

/** 读取单标的在整次回放区间内的仓位状态变化与缺价清算事件（按市场隔离）。 */
export async function listReplayInstrumentEvents(
  replay_id: string,
  params: { instrument_id: string; market?: string }
): Promise<ReplayInstrumentEvent[]> {
  const response = await callStrategy<
    { replay_id: string; instrument_id: string; market?: string },
    { events?: ReplayInstrumentEvent[] }
  >("ListReplayInstrumentEvents", {
    replay_id,
    instrument_id: params.instrument_id,
    ...(params.market ? { market: params.market } : {})
  });
  return (response.events ?? []).map(normalizeReplayInstrumentEvent);
}

export async function cancelReplay(replay_id: string) {
  const response = await callStrategy<{ replay_id: string }, { replay?: Replay }>("CancelReplay", { replay_id });
  return normalizeReplay(response.replay);
}

/** 固定或取消固定回放基准（已固定的回放不受保留期与条数上限清理）。 */
export async function pinReplay(replay_id: string, pinned: boolean) {
  const response = await callStrategy<{ replay_id: string; pinned: boolean }, { replay?: Replay }>("PinReplay", {
    replay_id,
    pinned
  });
  return normalizeReplay(response.replay);
}

interface RawReplaySplitSegment {
  bars?: number;
  ok_bars?: number;
  first_bar_end?: string;
  last_bar_end?: string;
  total_return?: number;
  annualized_return?: number;
  max_drawdown?: number;
  sharpe_ratio?: number;
  daily_sharpe_ratio?: number;
  average_turnover?: number;
}

function optionalNumber(value: unknown): number | null {
  if (value === undefined || value === null || value === "") return null;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function normalizeReplaySplitSegment(raw: RawReplaySplitSegment | null | undefined): ReplaySplitSegment {
  return {
    bars: Number(raw?.bars ?? 0),
    ok_bars: Number(raw?.ok_bars ?? 0),
    first_bar_end: instant(raw?.first_bar_end),
    last_bar_end: instant(raw?.last_bar_end),
    total_return: Number(raw?.total_return ?? 0),
    annualized_return: optionalNumber(raw?.annualized_return),
    max_drawdown: Number(raw?.max_drawdown ?? 0),
    sharpe_ratio: optionalNumber(raw?.sharpe_ratio),
    daily_sharpe_ratio: optionalNumber(raw?.daily_sharpe_ratio),
    average_turnover: Number(raw?.average_turnover ?? 0)
  };
}

/** 按指定切分时刻（Unix 毫秒）即时重算已有回放曲线的样本内（IS）与样本外（OOS）绩效对比。 */
export async function evaluateReplaySplit(replay_id: string, split_time: number): Promise<ReplaySplitEvaluation> {
  const response = await callStrategy<
    { replay_id: string; split_time: number },
    {
      split_time?: string;
      in_sample?: RawReplaySplitSegment;
      out_of_sample?: RawReplaySplitSegment;
      sharpe_consistency?: number;
      daily_sharpe_consistency?: number;
      note?: string;
    }
  >("EvaluateReplaySplit", {
    replay_id,
    split_time
  });
  return {
    split_time: instant(response.split_time),
    in_sample: normalizeReplaySplitSegment(response.in_sample),
    out_of_sample: normalizeReplaySplitSegment(response.out_of_sample),
    sharpe_consistency: optionalNumber(response.sharpe_consistency),
    daily_sharpe_consistency: optionalNumber(response.daily_sharpe_consistency),
    note: response.note ?? ""
  };
}

interface RawCompareSeries {
  replay_id?: string;
  total_return?: number;
  annualized_return?: number;
  annualized_volatility?: number;
  daily_sharpe_ratio?: number;
  max_drawdown?: number;
  calmar_ratio?: number;
  excess_total_return?: number;
  excess_annualized_return?: number;
  tracking_error?: number;
  information_ratio?: number;
  cumulative_returns?: number[];
  bankrupt_in_overlap?: boolean;
}

interface RawCorrelationMatrix {
  samples?: number;
  min_samples?: number;
  insufficient_sample?: boolean;
  rows?: Array<{ replay_id?: string; cells?: Array<{ value?: number }> }>;
}

interface RawPortfolioStats {
  total_return?: number;
  annualized_return?: number;
  annualized_volatility?: number;
  daily_sharpe_ratio?: number;
  max_drawdown?: number;
}

interface RawMarginalContribution {
  normalized_base_weights?: Record<string, number>;
  candidate_id?: string;
  candidate_weight?: number;
  before?: RawPortfolioStats;
  after?: RawPortfolioStats;
  delta_total_return?: number;
  delta_annualized_return?: number;
  delta_annualized_volatility?: number;
  delta_daily_sharpe_ratio?: number;
  delta_max_drawdown?: number;
  candidate_base_correlation?: number;
  candidate_base_downside_correlation?: number;
  base_downside_samples?: number;
  note?: string;
}

function normalizeCompareSeries(raw: RawCompareSeries | null | undefined): ReplayCompareSeries {
  return {
    replay_id: raw?.replay_id ?? "",
    total_return: Number(raw?.total_return ?? 0),
    annualized_return: optionalNumber(raw?.annualized_return),
    annualized_volatility: optionalNumber(raw?.annualized_volatility),
    daily_sharpe_ratio: optionalNumber(raw?.daily_sharpe_ratio),
    max_drawdown: Number(raw?.max_drawdown ?? 0),
    calmar_ratio: optionalNumber(raw?.calmar_ratio),
    excess_total_return: optionalNumber(raw?.excess_total_return),
    excess_annualized_return: optionalNumber(raw?.excess_annualized_return),
    tracking_error: optionalNumber(raw?.tracking_error),
    information_ratio: optionalNumber(raw?.information_ratio),
    cumulative_returns: (raw?.cumulative_returns ?? []).map(v => Number(v)),
    bankrupt_in_overlap: Boolean(raw?.bankrupt_in_overlap)
  };
}

function normalizeCorrelationMatrix(raw: RawCorrelationMatrix | null | undefined): CorrelationMatrix {
  return {
    samples: Number(raw?.samples ?? 0),
    min_samples: Number(raw?.min_samples ?? 0),
    insufficient_sample: Boolean(raw?.insufficient_sample),
    rows: (raw?.rows ?? []).map(row => ({
      replay_id: row.replay_id ?? "",
      values: (row.cells ?? []).map(cell => optionalNumber(cell?.value))
    }))
  };
}

function normalizePortfolioStats(raw: RawPortfolioStats | null | undefined): PortfolioComparisonStats {
  return {
    total_return: Number(raw?.total_return ?? 0),
    annualized_return: optionalNumber(raw?.annualized_return),
    annualized_volatility: optionalNumber(raw?.annualized_volatility),
    daily_sharpe_ratio: optionalNumber(raw?.daily_sharpe_ratio),
    max_drawdown: Number(raw?.max_drawdown ?? 0)
  };
}

function normalizeMarginalContribution(raw: RawMarginalContribution | null | undefined): MarginalContribution | null {
  if (!raw || !raw.candidate_id) return null;
  const weights: Record<string, number> = {};
  for (const [k, v] of Object.entries(raw.normalized_base_weights ?? {})) {
    weights[k] = Number(v);
  }
  return {
    normalized_base_weights: weights,
    candidate_id: raw.candidate_id,
    candidate_weight: Number(raw.candidate_weight ?? 0),
    before: normalizePortfolioStats(raw.before),
    after: normalizePortfolioStats(raw.after),
    delta_total_return: Number(raw.delta_total_return ?? 0),
    delta_annualized_return: optionalNumber(raw.delta_annualized_return),
    delta_annualized_volatility: optionalNumber(raw.delta_annualized_volatility),
    delta_daily_sharpe_ratio: optionalNumber(raw.delta_daily_sharpe_ratio),
    delta_max_drawdown: Number(raw.delta_max_drawdown ?? 0),
    candidate_base_correlation: optionalNumber(raw.candidate_base_correlation),
    candidate_base_downside_correlation: optionalNumber(raw.candidate_base_downside_correlation),
    base_downside_samples: Number(raw.base_downside_samples ?? 0),
    note: raw.note ?? ""
  };
}

/** 服务端按共同区间日频内连接对齐对比多条回放、双相关矩阵与可选策略池边际贡献。 */
export async function compareReplays(req: CompareReplaysRequest): Promise<ReplayComparison> {
  const payload: CompareReplaysRequest = {
    replay_ids: req.replay_ids,
    ...(req.benchmark_id ? { benchmark_id: req.benchmark_id } : {}),
    ...(req.base_weights && Object.keys(req.base_weights).length ? { base_weights: req.base_weights } : {}),
    ...(req.candidate_id ? { candidate_id: req.candidate_id } : {}),
    ...(req.candidate_weight !== undefined && req.candidate_weight > 0 ? { candidate_weight: req.candidate_weight } : {})
  };
  const response = await callStrategy<
    CompareReplaysRequest,
    {
      calendar?: string;
      annualization_days?: number;
      overlap_days?: number;
      overlap_start_time?: string;
      overlap_end_time?: string;
      curve_times?: string[];
      items?: RawCompareSeries[];
      full_correlation?: RawCorrelationMatrix;
      downside_correlation?: RawCorrelationMatrix;
      benchmark_id?: string;
      marginal?: RawMarginalContribution;
      note?: string;
    }
  >("CompareReplays", payload);
  return {
    calendar: response.calendar ?? "",
    annualization_days: Number(response.annualization_days ?? 0),
    overlap_days: Number(response.overlap_days ?? 0),
    overlap_start_time: instant(response.overlap_start_time),
    overlap_end_time: instant(response.overlap_end_time),
    curve_times: (response.curve_times ?? []).map(instant),
    items: (response.items ?? []).map(normalizeCompareSeries),
    full_correlation: normalizeCorrelationMatrix(response.full_correlation),
    downside_correlation: normalizeCorrelationMatrix(response.downside_correlation),
    benchmark_id: response.benchmark_id ?? "",
    marginal: normalizeMarginalContribution(response.marginal),
    note: response.note ?? ""
  };
}

function normalizeHidden(value: Partial<DisplayHidden> | null | undefined): DisplayHidden {
  return { categories: value?.categories ?? [], members: value?.members ?? [], columns: value?.columns ?? [] };
}

/** 读取实例的外显设置（隐藏的分类、成员与列；没有设置时全部展示）。 */
export async function getStrategyDisplaySettings(instance_id: string): Promise<DisplayHidden> {
  const response = await callStrategy<{ instance_id: string }, { hidden?: DisplayHidden }>("GetStrategyDisplaySettings", {
    instance_id
  });
  return normalizeHidden(response.hidden);
}

/** 保存实例的外显设置；改了立即生效，不进会话快照与哈希。 */
export async function setStrategyDisplaySettings(instance_id: string, hidden: DisplayHidden): Promise<DisplayHidden> {
  const response = await callStrategy<{ instance_id: string; hidden: DisplayHidden }, { hidden?: DisplayHidden }>(
    "SetStrategyDisplaySettings",
    {
      instance_id,
      hidden
    }
  );
  return normalizeHidden(response.hidden);
}
