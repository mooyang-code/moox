import { call, RequestError } from "@/api/http";
import { ErrorCode } from "@/api/ret-info";
import { readAllPages } from "@/api/read-all-pages";

/** 交易账户的交易所会话还没有启动（ErrorCode.TRADE_SESSION_NOT_READY = 19）：请求没有发到交易所，等几秒重试即可。 */
export function isTradeSessionNotReady(error: unknown): boolean {
  return error instanceof RequestError && error.hasCode(ErrorCode.TRADE_SESSION_NOT_READY);
}

/** 执行账户上已有持仓或挂单，加入组合要确认接管（ErrorCode.TRADE_ADOPTION_REQUIRED = 20）。 */
export function isTradeAdoptionRequired(error: unknown): boolean {
  return error instanceof RequestError && error.hasCode(ErrorCode.TRADE_ADOPTION_REQUIRED);
}

/** 对象不存在（ErrorCode.NOT_FOUND）。 */
export function isTradeNotFound(error: unknown): boolean {
  return error instanceof RequestError && error.hasCode(ErrorCode.NOT_FOUND);
}
import type {
  AccountResponse,
  AddLogicalAccountMemberReq,
  BlockedInstrument,
  Cashflow,
  CreateManualCashflowReq,
  CreatePortfolioTagReq,
  CreateTradingAccountReq,
  CreateLogicalAccountReq,
  DigestSchedule,
  TradingAccount,
  ExchangeInspection,
  ExecutionCapabilities,
  Fill,
  GetPortfolioPerformanceReq,
  GetInstrumentQuoteRsp,
  GetPortfolioPerformanceRsp,
  GetPositionAssetDetailReq,
  GetPositionAssetDetailRsp,
  InspectExchangeCredentialReq,
  BillEntry,
  ListAccountBillsReq,
  ListCashflowsReq,
  ListOperatorActionsReq,
  ListTradingAccountsReq,
  ListFillsReq,
  ListOrdersReq,
  ListPositionsReq,
  LogicalAccount,
  LogicalAccountResponse,
  LogicalAccountTarget,
  OperatorAction,
  OperatorActionType,
  Order,
  Page,
  PageResult,
  PortfolioTag,
  QueryCrossAccountExposureReq,
  QueryCrossAccountExposureRsp,
  QueryPositionPnlLeadersReq,
  QueryPositionPnlLeadersRsp,
  ListRiskEventsReq,
  ListRiskStatusReq,
  ReleaseRiskEventsReq,
  RiskEvent,
  RiskSettings,
  RiskStatus,
  UpdateRiskSettingsReq,
  ListTotalRiskEventsReq,
  ListTotalRiskStatusReq,
  ReleaseTotalRiskEventsReq,
  TotalRiskEvent,
  TotalRiskSettings,
  TotalRiskStatus,
  UpdateTotalRiskSettingsReq,
  SetPortfolioTagMembersReq,
  SubmitOrderReq,
  Position,
  ShadowTarget,
  ListPairsRsp,
  SummarizeAccountPnlReq,
  SummarizeAccountPnlRsp,
  TargetLane,
  TradableInstrument,
  TriggerDigestNowRsp,
  RetInfo,
  UnblockInstrumentReq,
  UpdateCashflowReq,
  UpdatePortfolioTagReq,
  UpdateTradingAccountReq,
  UpsertDigestScheduleReq
} from "./types";

export * from "./types";

export function createTradingAccount(req: CreateTradingAccountReq) {
  return call<CreateTradingAccountReq, AccountResponse>("trade", "CreateTradingAccount", req);
}

export function updateTradingAccount(req: UpdateTradingAccountReq) {
  return call<UpdateTradingAccountReq, AccountResponse>("trade", "UpdateTradingAccount", req);
}

export function listTradingAccounts(req: ListTradingAccountsReq = {}) {
  return call<ListTradingAccountsReq, { ret_info: RetInfo; accounts: TradingAccount[]; page_result: PageResult }>(
    "trade",
    "ListTradingAccounts",
    req
  );
}

/** 读全部执行账户：按 has_more 逐页读完。 */
export function listAllTradingAccounts(): Promise<TradingAccount[]> {
  return readAllPages(async page => {
    const rsp = await listTradingAccounts({ page: { page, size: 200 } });
    return { items: rsp.accounts || [], hasMore: rsp.page_result?.has_more === true };
  });
}

export function setLeverage(req: { trading_account_id: string; instrument_id: string; leverage: string }) {
  return call<typeof req, AccountResponse>("trade", "SetLeverage", req);
}

export function syncTradingAccount(trading_account_id: string) {
  return call<
    { trading_account_id: string },
    {
      ret_info: RetInfo;
      fills_ingested: number;
      orders_updated: number;
      positions_updated: number;
      account_snapshot_updated: boolean;
      unknown_orders_resolved: number;
      ready: boolean;
      warnings: string[];
    }
  >("trade", "SyncTradingAccount", { trading_account_id });
}

// 只读检测一把交易所密钥，不保存；检测没有完成（超时、限频）时返回业务错误，不代表密钥有问题。
export function inspectExchangeCredential(req: InspectExchangeCredentialReq) {
  return call<InspectExchangeCredentialReq, { ret_info: RetInfo; inspection: ExchangeInspection }>(
    "trade",
    "InspectExchangeCredential",
    req
  );
}

// 对已有账户重新检测，结果写回账户类型和检测结果。
export function reinspectTradingAccount(trading_account_id: string) {
  return call<
    { trading_account_id: string },
    { ret_info: RetInfo; inspection: ExchangeInspection; account: TradingAccount; mode_changed: boolean }
  >("trade", "ReinspectTradingAccount", { trading_account_id });
}

export function getExecutionCapabilities(trading_account_id: string) {
  return call<{ trading_account_id: string }, { ret_info: RetInfo; capabilities: ExecutionCapabilities }>(
    "trade",
    "GetExecutionCapabilities",
    { trading_account_id }
  );
}

export function listTradableInstruments(trading_account_id: string) {
  return call<{ trading_account_id: string }, { ret_info: RetInfo; instruments: TradableInstrument[] }>(
    "trade",
    "ListTradableInstruments",
    { trading_account_id }
  );
}

/** 一个标的的最新报价；没有的价为空串。 */
export function getInstrumentQuote(trading_account_id: string, instrument_id: string) {
  return call<{ trading_account_id: string; instrument_id: string }, GetInstrumentQuoteRsp>("trade", "GetInstrumentQuote", {
    trading_account_id,
    instrument_id
  });
}

/** 从交易所即查资金流水（手续费、资金费、已实现盈亏、划转等），按时间倒序 */
export function listAccountBills(req: ListAccountBillsReq) {
  return call<ListAccountBillsReq, { ret_info: RetInfo; entries: BillEntry[]; has_more: boolean }>(
    "trade",
    "ListAccountBills",
    req
  );
}

/** 下架名单：被禁止买入的标的，全局，不分空间 */
export function listBlockedInstruments() {
  return call<Record<string, never>, { ret_info: RetInfo; instruments: BlockedInstrument[] }>(
    "trade",
    "ListBlockedInstruments",
    {}
  );
}

/** 解除一个标的的买入禁止；不在名单里不算错误，removed 为 false。对应的下架清仓还在跑时会提前结束 */
export function unblockInstrument(req: UnblockInstrumentReq) {
  return call<UnblockInstrumentReq, { ret_info: RetInfo; removed: boolean }>("trade", "UnblockInstrument", req);
}

/** 只平组合账户里的这一个执行账户；组合账户会被暂停 */
export function flattenTradingAccount(action_id: string, trading_account_id: string, reason: string) {
  return call<{ action_id: string; trading_account_id: string; reason: string }, { ret_info: RetInfo; action: OperatorAction }>(
    "trade",
    "FlattenTradingAccount",
    { action_id, trading_account_id, reason }
  );
}

export function createLogicalAccount(req: CreateLogicalAccountReq) {
  return call<CreateLogicalAccountReq, LogicalAccountResponse>("trade", "CreateLogicalAccount", req);
}

export function getLogicalAccount(logical_account_id: string) {
  return call<{ logical_account_id: string }, LogicalAccountResponse>("trade", "GetLogicalAccount", { logical_account_id });
}

export function listLogicalAccounts(page: Page = {}) {
  return call<{ page: Page }, { ret_info: RetInfo; logical_accounts: LogicalAccount[]; page_result: PageResult }>(
    "trade",
    "ListLogicalAccounts",
    { page }
  );
}

/** 读全部组合：按 has_more 逐页读完，不靠写死的大页。 */
export function listAllLogicalAccounts(): Promise<LogicalAccount[]> {
  return readAllPages(async page => {
    const rsp = await listLogicalAccounts({ page, size: 200 });
    return { items: rsp.logical_accounts || [], hasMore: rsp.page_result?.has_more === true };
  });
}

export function updateLogicalAccount(logical_account_id: string, name: string) {
  return call<{ logical_account_id: string; name: string }, LogicalAccountResponse>("trade", "UpdateLogicalAccount", {
    logical_account_id,
    name
  });
}

export function addLogicalAccountMember(req: AddLogicalAccountMemberReq) {
  return call<AddLogicalAccountMemberReq, LogicalAccountResponse>("trade", "AddLogicalAccountMember", req);
}

export function removeLogicalAccountMember(logical_account_id: string, trading_account_id: string) {
  return call<{ logical_account_id: string; trading_account_id: string }, LogicalAccountResponse>(
    "trade",
    "RemoveLogicalAccountMember",
    { logical_account_id, trading_account_id }
  );
}

export function pauseLogicalAccount(logical_account_id: string, reason: string) {
  return call<{ logical_account_id: string; reason: string }, LogicalAccountResponse>("trade", "PauseLogicalAccount", {
    logical_account_id,
    reason
  });
}

/** 组合有未解除的风控触发记录时，risk_event_ids 要传页面上看到的全部记录 ID，恢复时一并解除。 */
export function resumeLogicalAccount(logical_account_id: string, risk_event_ids?: string[]) {
  return call<{ logical_account_id: string; risk_event_ids?: string[] }, LogicalAccountResponse & { warning?: string }>(
    "trade",
    "ResumeLogicalAccount",
    { logical_account_id, ...(risk_event_ids?.length ? { risk_event_ids } : {}) }
  );
}

// ===== 风控 =====

export function getRiskSettings(logical_account_id?: string) {
  return call<{ logical_account_id?: string }, { ret_info: RetInfo; settings?: RiskSettings }>(
    "trade",
    "GetRiskSettings",
    logical_account_id ? { logical_account_id } : {}
  );
}

export function updateRiskSettings(req: UpdateRiskSettingsReq) {
  return call<UpdateRiskSettingsReq, { ret_info: RetInfo; settings?: RiskSettings }>("trade", "UpdateRiskSettings", req);
}

export function listRiskStatus(req: ListRiskStatusReq = {}) {
  return call<ListRiskStatusReq, { ret_info: RetInfo; statuses?: RiskStatus[] }>("trade", "ListRiskStatus", req);
}

export function listRiskEvents(req: ListRiskEventsReq = {}) {
  return call<ListRiskEventsReq, { ret_info: RetInfo; events?: RiskEvent[]; page_result?: PageResult }>(
    "trade",
    "ListRiskEvents",
    req
  );
}

export function releaseRiskEvents(req: ReleaseRiskEventsReq) {
  return call<ReleaseRiskEventsReq, { ret_info: RetInfo }>("trade", "ReleaseRiskEvents", req);
}

// ===== 全部组合风控（按当前空间、环境与结算币分桶） =====

export function getTotalRiskSettings(environment: TotalRiskSettings["environment"], settlement_asset: string) {
  return call<
    { environment: TotalRiskSettings["environment"]; settlement_asset: string },
    { ret_info: RetInfo; settings?: TotalRiskSettings }
  >("trade", "GetTotalRiskSettings", { environment, settlement_asset });
}

export function updateTotalRiskSettings(req: UpdateTotalRiskSettingsReq) {
  return call<UpdateTotalRiskSettingsReq, { ret_info: RetInfo; settings?: TotalRiskSettings }>(
    "trade",
    "UpdateTotalRiskSettings",
    req
  );
}

export function listTotalRiskStatus(req: ListTotalRiskStatusReq = {}) {
  return call<ListTotalRiskStatusReq, { ret_info: RetInfo; statuses?: TotalRiskStatus[] }>("trade", "ListTotalRiskStatus", req);
}

export function listTotalRiskEvents(req: ListTotalRiskEventsReq = {}) {
  return call<ListTotalRiskEventsReq, { ret_info: RetInfo; events?: TotalRiskEvent[]; page_result?: PageResult }>(
    "trade",
    "ListTotalRiskEvents",
    req
  );
}

export function releaseTotalRiskEvents(req: ReleaseTotalRiskEventsReq) {
  return call<ReleaseTotalRiskEventsReq, { ret_info: RetInfo }>("trade", "ReleaseTotalRiskEvents", req);
}

export function flattenLogicalAccount(action_id: string, logical_account_id: string, reason: string) {
  return call<{ action_id: string; logical_account_id: string; reason: string }, { ret_info: RetInfo; action: OperatorAction }>(
    "trade",
    "FlattenLogicalAccount",
    { action_id, logical_account_id, reason }
  );
}

/** 人工下单的唯一入口：要不要先暂停组合由后端按控制模式决定。策略驱动的组合提交被顺延时响应里没有 order。 */
export function submitOrder(req: SubmitOrderReq) {
  return call<SubmitOrderReq, { ret_info: RetInfo; action: OperatorAction; order?: Order }>("trade", "SubmitOrder", req);
}

export function cancelOrder(action_id: string, order_id: string, reason: string) {
  return call<
    { action_id: string; order_id: string; reason: string },
    { ret_info: RetInfo; action: OperatorAction; order: Order }
  >("trade", "CancelOrder", { action_id, order_id, reason });
}

export function getOperatorAction(action_id: string) {
  return call<{ action_id: string }, { ret_info: RetInfo; action: OperatorAction }>("trade", "GetOperatorAction", { action_id });
}

export function getLogicalAccountTarget(logical_account_id: string) {
  return call<{ logical_account_id: string }, { ret_info: RetInfo; target?: LogicalAccountTarget; lanes?: TargetLane[] }>(
    "trade",
    "GetLogicalAccountTarget",
    { logical_account_id }
  );
}

/** 列出策略实例最近的影子目标（从新到旧）：确认实盘前先看它们。 */
export function listShadowTargets(instance_id: string, limit = 20) {
  return call<{ instance_id: string; limit: number }, { ret_info: RetInfo; targets?: ShadowTarget[] }>(
    "trade",
    "ListShadowTargets",
    { instance_id, limit }
  );
}

export function getOrder(order_id: string) {
  return call<{ order_id: string }, { ret_info: RetInfo; order: Order }>("trade", "GetOrder", { order_id });
}

export function listOrders(req: ListOrdersReq = {}) {
  return call<ListOrdersReq, { ret_info: RetInfo; orders: Order[]; page_result: PageResult }>("trade", "ListOrders", req);
}

export function listFills(req: ListFillsReq = {}) {
  return call<ListFillsReq, { ret_info: RetInfo; fills: Fill[]; page_result: PageResult }>("trade", "ListFills", req);
}

export function listPositions(req: ListPositionsReq) {
  return call<ListPositionsReq, { ret_info: RetInfo; positions: Position[] }>("trade", "ListPositions", req);
}

/** 收益拆解：手续费、已实现盈亏按资产分别汇总，资金费从交易所即查，不折算 */
export function summarizeAccountPnl(req: SummarizeAccountPnlReq) {
  return call<SummarizeAccountPnlReq, SummarizeAccountPnlRsp>("trade", "SummarizeAccountPnl", req);
}

/** 组合里的配对：比例、状态与建仓以来的收益拆分；不是配对组合时为空 */
export function listPairs(logicalAccountId: string) {
  return call<{ logical_account_id: string }, ListPairsRsp>("trade", "ListPairs", { logical_account_id: logicalAccountId });
}

export function listOperatorActions(req: ListOperatorActionsReq) {
  return call<ListOperatorActionsReq, { ret_info: RetInfo; actions?: OperatorAction[]; page_result?: PageResult }>(
    "trade",
    "ListOperatorActions",
    req
  );
}

// ===== 组合绩效与现金流 =====

export function getPortfolioPerformance(req: GetPortfolioPerformanceReq) {
  return call<GetPortfolioPerformanceReq, GetPortfolioPerformanceRsp>("trade", "GetPortfolioPerformance", req);
}

export function listCashflows(req: ListCashflowsReq = {}) {
  return call<ListCashflowsReq, { ret_info: RetInfo; cashflows?: Cashflow[] }>("trade", "ListCashflows", req);
}

export function createManualCashflow(req: CreateManualCashflowReq) {
  return call<CreateManualCashflowReq, { ret_info: RetInfo; cashflow: Cashflow }>("trade", "CreateManualCashflow", req);
}

export function updateCashflow(req: UpdateCashflowReq) {
  return call<UpdateCashflowReq, { ret_info: RetInfo; cashflow: Cashflow }>("trade", "UpdateCashflow", req);
}

// ===== 组合标签与跨账户净敞口 =====

export function listPortfolioTags() {
  return call<Record<string, never>, { ret_info: RetInfo; tags?: PortfolioTag[] }>("trade", "ListPortfolioTags", {});
}

export function createPortfolioTag(req: CreatePortfolioTagReq) {
  return call<CreatePortfolioTagReq, { ret_info: RetInfo; tag: PortfolioTag }>("trade", "CreatePortfolioTag", req);
}

export function updatePortfolioTag(req: UpdatePortfolioTagReq) {
  return call<UpdatePortfolioTagReq, { ret_info: RetInfo; tag: PortfolioTag }>("trade", "UpdatePortfolioTag", req);
}

export function deletePortfolioTag(tag_id: string) {
  return call<{ tag_id: string }, { ret_info: RetInfo }>("trade", "DeletePortfolioTag", { tag_id });
}

export function setPortfolioTagMembers(req: SetPortfolioTagMembersReq) {
  return call<SetPortfolioTagMembersReq, { ret_info: RetInfo; tag: PortfolioTag }>("trade", "SetPortfolioTagMembers", req);
}

export function queryCrossAccountExposure(req: QueryCrossAccountExposureReq) {
  return call<QueryCrossAccountExposureReq, QueryCrossAccountExposureRsp>("trade", "QueryCrossAccountExposure", req);
}

// ===== 加密货币盈亏贡献榜与 K 线持仓复盘 =====

export function queryPositionPnlLeaders(req: QueryPositionPnlLeadersReq) {
  return call<QueryPositionPnlLeadersReq, QueryPositionPnlLeadersRsp>("trade", "QueryPositionPnlLeaders", req);
}

export function getPositionAssetDetail(req: GetPositionAssetDetailReq) {
  return call<GetPositionAssetDetailReq, GetPositionAssetDetailRsp>("trade", "GetPositionAssetDetail", req);
}

// ===== 资产日报计划 =====

export function listDigestSchedules() {
  return call<Record<string, never>, { ret_info: RetInfo; schedules?: DigestSchedule[] }>("trade", "ListDigestSchedules", {});
}

export function upsertDigestSchedule(req: UpsertDigestScheduleReq) {
  return call<UpsertDigestScheduleReq, { ret_info: RetInfo; schedule: DigestSchedule }>("trade", "UpsertDigestSchedule", req);
}

export function deleteDigestSchedule(schedule_id: string) {
  return call<{ schedule_id: string }, { ret_info: RetInfo }>("trade", "DeleteDigestSchedule", { schedule_id });
}

export function triggerDigestNow(schedule_id: string) {
  return call<{ schedule_id: string }, TriggerDigestNowRsp>("trade", "TriggerDigestNow", { schedule_id });
}

export const cashflowSourceLabels: Record<string, string> = {
  MEMBER_JOIN: "成员加入",
  MEMBER_LEAVE: "成员移出",
  MEMBER_ENABLE: "成员启用",
  MEMBER_DISABLE: "成员停用",
  SETTINGS_ADJUST: "资金设置变更",
  MANUAL: "手工补录",
  EXCHANGE_DEPOSIT: "交易所充值",
  EXCHANGE_WITHDRAW: "交易所提现",
  EXCHANGE_TRANSFER: "交易所划转",
  JUMP_SUSPECT: "疑似出入金跳变"
};

export const cashflowStatusLabels: Record<string, string> = {
  CONFIRMED: "已确认",
  PENDING_REVIEW: "待核对",
  IGNORED: "已忽略"
};

export const valuationSourceLabels: Record<string, string> = {
  SETTLEMENT_PARITY: "结算币等值",
  SNAPSHOT: "成员快照估值",
  EXCHANGE_KLINE: "历史 K 线折算",
  CURRENT_FALLBACK: "当前价兜底（请复核）",
  MANUAL_INPUT: "手工录入"
};

/** 交易所的中文名，按接口里的小写取值取。 */
export const exchangeLabels: Record<string, string> = {
  binance: "币安",
  okx: "OKX",
  hyperliquid: "Hyperliquid",
  ashare: "A 股",
  hkex: "港股",
  usstock: "美股"
};

/** 交易所的中文名；未知值得到“-”。 */
export function exchangeLabel(exchange: string | undefined): string {
  return (exchange && exchangeLabels[exchange]) || "-";
}
export const orderStateLabels: Record<string, string> = {
  PENDING: "等待提交",
  SUBMITTING: "提交中",
  SUBMIT_UNKNOWN: "提交状态未知",
  OPEN: "挂单中",
  PARTIALLY_FILLED: "部分成交",
  CANCELING: "撤单中",
  CANCEL_UNKNOWN: "撤单状态未知",
  FILLED: "已成交",
  CANCELED: "已撤销",
  PARTIALLY_CANCELED: "部分撤销",
  REJECTED: "已拒绝",
  EXPIRED: "已过期"
};
/** 模拟撮合写的英文原因换成中文；收盘撤单、超出涨跌停价、停牌、不在交易时段等本来就是中文，原样显示。 */
const orderReasonTexts: Record<string, string> = {
  "paper limit order is not marketable": "限价没能立即成交",
  "paper reservation insufficient at match": "撮合时资金不足",
  "paper limit price invalid": "限价无效",
  "paper reduce-only capacity changed": "只减仓数量已变化",
  "paper matcher reducer is not configured": "撮合未配置"
};

export function orderReasonText(reason: string | undefined): string {
  const text = (reason || "").trim();
  return orderReasonTexts[text] || text;
}

export const actionStateLabels: Record<string, string> = {
  RUNNING: "执行中",
  COMPLETED: "已完成",
  PARTIAL: "部分完成",
  FAILED: "失败"
};
/** 人工操作的类型名：操作记录、页头进度条都用这一张表，同一个动作处处叫法一致。 */
export const operatorActionTypeLabels: Record<OperatorActionType, string> = {
  MANUAL_ORDER: "人工下单",
  CANCEL_ORDER: "撤单",
  FLATTEN: "整组清仓",
  REDUCE: "按比例减仓",
  DELIST_FLATTEN: "下架清仓"
};
export const targetStateLabels: Record<string, string> = {
  PENDING: "等待执行",
  CONVERGING: "调仓中",
  CONVERGED: "已到位",
  BLOCKED: "执行受阻",
  EXPIRED: "已过期"
};

/** 未完成的订单：和后端 activeOrderStates 一致（含等待提交、提交中，这两种还不能撤）。 */
export function isActiveOrderState(state: string): boolean {
  return ["PENDING", "SUBMITTING", "SUBMIT_UNKNOWN", "OPEN", "PARTIALLY_FILLED", "CANCELING", "CANCEL_UNKNOWN"].includes(
    state.toUpperCase()
  );
}

export function canCancelOrderState(state: string): boolean {
  return ["OPEN", "PARTIALLY_FILLED", "SUBMIT_UNKNOWN", "CANCELING", "CANCEL_UNKNOWN"].includes(state.toUpperCase());
}

export const orderOwnerLabels: Record<string, string> = {
  TARGET: "策略",
  OPERATOR: "人工",
  EXTERNAL: "外部",
  SYSTEM: "系统"
};
