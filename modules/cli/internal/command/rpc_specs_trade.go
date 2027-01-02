package command

// 交易（TradeMgr）只读查询。写操作见 rpc_specs_trade_write.go。

const tradeMgrSvc = "trpc.moox.trade.TradeMgr"

func init() {
	rpcGroupShort["trade"] = "交易：账户、组合、订单、成交、持仓、权益、收益拆解、操作记录、下架名单；写操作默认只预览，--yes 才执行"
	rpcGroupShort["trade account"] = "交易账户"
	rpcGroupShort["trade logical"] = "逻辑账户"
	rpcGroupShort["trade order"] = "订单"
	rpcGroupShort["trade blocked"] = "下架名单"
	rpcGroupShort["trade delist"] = "下架记录与时间线"
	rpcGroupShort["trade paper"] = "模拟账户"
	rpcGroupShort["trade shadow"] = "试运行中的策略实例发来的影子目标（只换算、不下单）"
	rpcGroupShort["trade cashflow"] = "组合现金流（出入金与结构变动）"
	rpcGroupShort["trade tag"] = "组合标签"
	rpcGroupShort["trade digest"] = "资产日报计划"
	rpcGroupShort["trade transfer"] = "钱包划转人工处理"
	rpcGroupShort["trade risk"] = "风控：亏损、回撤、保证金率与下单前上限的设置、当前值和触发记录"
	rpcGroupShort["trade risk settings"] = "风控设置：空间默认与组合单独设置"
	rpcGroupShort["trade risk total"] = "全部组合风控：本空间同一环境同结算币合计的当日总亏损"
	rpcGroupShort["trade risk total settings"] = "全部组合风控设置：按环境与结算币分别保存的规则"

	registerRPCSpecs(
		rpcSpec{Path: []string{"trade", "account", "list"}, Short: "列出交易账户", Service: tradeMgrSvc, Method: "ListTradingAccounts", Page: rpcPageSize,
			Flags: []rpcFlag{strFlag("exchange", "exchange", "按交易所过滤（binance、okx、hyperliquid、ashare、hkex 或 usstock）"), strFlag("market-type", "market_type", "按已开通的市场过滤（spot、swap 或 equity）"), strFlag("execution-mode", "execution_mode", "按执行模式过滤（EXECUTION_MODE_PAPER 或 EXECUTION_MODE_LIVE）"), strFlag("status", "status", "按状态过滤（ENABLED、DISABLED 或 ERROR）")}},
		rpcSpec{Path: []string{"trade", "account", "show"}, Short: "查看交易账户", Service: tradeMgrSvc, Method: "GetTradingAccount",
			Flags: []rpcFlag{reqFlag("account-id", "trading_account_id", "交易账户 ID")}},
		rpcSpec{Path: []string{"trade", "inspect-credential"}, Short: "检测一把交易所密钥的账户类型和权限（只读，不落库，不下单）", Service: tradeMgrSvc, Method: "InspectExchangeCredential", NoSpace: true,
			Flags: []rpcFlag{reqFlag("exchange", "exchange", "交易所（binance 或 okx）"), reqFlag("environment", "environment", "环境（ACCOUNT_ENVIRONMENT_PRODUCTION 或 ACCOUNT_ENVIRONMENT_TESTNET）"),
				reqFlag("credential-secret-id", "credential_secret_id", "密钥管理里的交易所密钥 ID"), jsonFlag("markets", "markets", "要开通的市场，JSON 数组，如 [\"spot\",\"swap\"]；不填时只拦和市场无关的问题，和市场有关的（双向持仓、缺万向划转权限等）写在提醒里")}},
		rpcSpec{Path: []string{"trade", "logical", "list"}, Short: "列出逻辑账户", Service: tradeMgrSvc, Method: "ListLogicalAccounts", Page: rpcPageSize},
		rpcSpec{Path: []string{"trade", "logical", "show"}, Short: "查看逻辑账户", Service: tradeMgrSvc, Method: "GetLogicalAccount",
			Flags: []rpcFlag{reqFlag("logical-account-id", "logical_account_id", "逻辑账户 ID")}},
		rpcSpec{Path: []string{"trade", "logical", "target"}, Short: "查看逻辑账户当前的目标", Service: tradeMgrSvc, Method: "GetLogicalAccountTarget",
			Flags: []rpcFlag{reqFlag("logical-account-id", "logical_account_id", "逻辑账户 ID")}},
		rpcSpec{Path: []string{"trade", "shadow", "list"}, Short: "列出试运行中的策略实例最近的影子目标（权重、换算出的数量，从新到旧）", Service: tradeMgrSvc, Method: "ListShadowTargets",
			Flags: []rpcFlag{reqFlag("instance-id", "instance_id", "策略实例 ID"), intFlag("limit", "limit", "最多列出的条数（默认 20，最多 200）")}},
		rpcSpec{Path: []string{"trade", "order", "list"}, Short: "列出订单", Service: tradeMgrSvc, Method: "ListOrders", Page: rpcPageSize,
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "逻辑账户 ID"), strFlag("account-id", "trading_account_id", "交易账户 ID"), strFlag("instrument-id", "instrument_id", "合约或标的"),
				strFlag("state", "state", "订单状态（PENDING、SUBMITTING、SUBMIT_UNKNOWN、OPEN、PARTIALLY_FILLED、CANCELING、CANCEL_UNKNOWN、FILLED、CANCELED、PARTIALLY_CANCELED、REJECTED 或 EXPIRED）"), strFlag("owner-type", "owner_type", "按订单来源过滤：TARGET（策略目标）、OPERATOR（人工操作）、EXTERNAL（外部）、SYSTEM（BNB 补买、稳定币调平）"),
				boolFlag("only-open", "only_open", "只列未完成订单"), instantFlag("start-time", "start_time", "起点（RFC3339）", false), instantFlag("end-time", "end_time", "终点（RFC3339）", false)}},
		rpcSpec{Path: []string{"trade", "order", "show"}, Short: "查看订单", Service: tradeMgrSvc, Method: "GetOrder",
			Flags: []rpcFlag{reqFlag("order-id", "order_id", "订单 ID")}},
		rpcSpec{Path: []string{"trade", "fills"}, Short: "列出成交", Service: tradeMgrSvc, Method: "ListFills", Page: rpcPageSize,
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "逻辑账户 ID"), strFlag("account-id", "trading_account_id", "交易账户 ID"), strFlag("order-id", "order_id", "订单 ID"), strFlag("instrument-id", "instrument_id", "合约或标的"),
				instantFlag("start-time", "start_time", "起点（RFC3339）", false), instantFlag("end-time", "end_time", "终点（RFC3339）", false)}},
		rpcSpec{Path: []string{"trade", "positions"}, Short: "列出持仓（统一含永续合约与现货/股票余额）", Service: tradeMgrSvc, Method: "ListPositions",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "逻辑账户 ID"), strFlag("account-id", "trading_account_id", "交易账户 ID"), strFlag("instrument-id", "instrument_id", "合约或标的")}},
		rpcSpec{Path: []string{"trade", "bills"}, Short: "查询交易账户的资金流水（手续费、资金费、已实现盈亏、划转）", Service: tradeMgrSvc, Method: "ListAccountBills",
			Flags: []rpcFlag{reqFlag("account-id", "trading_account_id", "交易账户 ID"), instantFlag("start-time", "start_time", "起点（RFC3339，默认 7 天前）", false),
				instantFlag("end-time", "end_time", "终点（RFC3339，默认现在）", false), intFlag("limit", "limit", "最多条数（默认 200，最多 1000）"),
				strFlag("market-type", "market_type", "要查流水的市场（spot 或 swap）；账户开通多个市场且都支持流水时必填")}},
		rpcSpec{Path: []string{"trade", "capabilities"}, Short: "查看交易账户的执行能力", Service: tradeMgrSvc, Method: "GetExecutionCapabilities",
			Flags: []rpcFlag{reqFlag("account-id", "trading_account_id", "交易账户 ID")}},
		rpcSpec{Path: []string{"trade", "instruments"}, Short: "列出交易账户可下单的标的", Service: tradeMgrSvc, Method: "ListTradableInstruments",
			Flags: []rpcFlag{reqFlag("account-id", "trading_account_id", "交易账户 ID")}},
		rpcSpec{Path: []string{"trade", "quote"}, Short: "查看一个标的的最新报价（买一、卖一、最新价）", Service: tradeMgrSvc, Method: "GetInstrumentQuote",
			Flags: []rpcFlag{reqFlag("account-id", "trading_account_id", "交易账户 ID"), reqFlag("instrument-id", "instrument_id", "合约或标的")}},
		rpcSpec{Path: []string{"trade", "action"}, Short: "查看一次操作的执行结果", Service: tradeMgrSvc, Method: "GetOperatorAction",
			Flags: []rpcFlag{reqFlag("action-id", "action_id", "操作 ID")}},
		rpcSpec{Path: []string{"trade", "actions"}, Short: "列出组合的人工操作记录（人工单、撤单、清仓、减仓、下架清仓）", Service: tradeMgrSvc, Method: "ListOperatorActions", Page: rpcPageSize,
			Flags: []rpcFlag{reqFlag("logical-account-id", "logical_account_id", "逻辑账户 ID"), strFlag("action-type", "action_type", "按动作类型过滤：MANUAL_ORDER、CANCEL_ORDER、FLATTEN、REDUCE、DELIST_FLATTEN"),
				instantFlag("start-time", "start_time", "起点（RFC3339）", false), instantFlag("end-time", "end_time", "终点（RFC3339）", false)}},
		rpcSpec{Path: []string{"trade", "pnl"}, Short: "收益拆解：手续费、已实现盈亏、策略下单的滑点与挂单占比，和资金费（交易所流水，时间范围最长 90 天，取不全时标明截断）", Service: tradeMgrSvc, Method: "SummarizeAccountPnl",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "逻辑账户 ID（与 --account-id 二选一）"), strFlag("account-id", "trading_account_id", "交易账户 ID（与 --logical-account-id 二选一）"),
				instantFlag("start-time", "start_time", "起点（RFC3339，默认 7 天前）", false), instantFlag("end-time", "end_time", "终点（RFC3339，默认现在）", false)}},
		rpcSpec{Path: []string{"trade", "pairs"}, Short: "列出组合的配对：两条腿的持仓与比例、状态，和建仓以来的资金费、价差、手续费（含最近 7 天退出的）", Service: tradeMgrSvc, Method: "ListPairs",
			Flags: []rpcFlag{reqFlag("logical-account-id", "logical_account_id", "逻辑账户 ID")}},
		rpcSpec{Path: []string{"trade", "blocked", "list"}, Short: "列出下架名单（全局，名单里的标的只减不增）", Service: tradeMgrSvc, Method: "ListBlockedInstruments", NoSpace: true},
		rpcSpec{Path: []string{"trade", "holders"}, Short: "列出策略持有某个标的的执行账户（跨空间，全局；零头和模拟盘有标记）", Service: tradeMgrSvc, Method: "ListInstrumentHolders", NoSpace: true,
			Flags: []rpcFlag{reqFlag("exchange", "exchange", "交易所（binance 或 okx）"), reqFlag("market-type", "market_type", "市场（spot 或 swap）"),
				reqFlag("exchange-symbol", "exchange_symbol", "交易所代码，例如 FOOUSDT、FOO-USDT-SWAP"), boolFlag("paper-only", "paper_only", "只看模拟盘")}},
		rpcSpec{Path: []string{"trade", "delist", "list"}, Short: "列出下架记录（全局，按创建时间倒序）：状态、已规划轮次、各轮各组合的清仓动作", Service: tradeMgrSvc, Method: "ListDelists", NoSpace: true,
			Flags: []rpcFlag{boolFlag("active-only", "active_only", "只列进行中的"), intFlag("limit", "limit", "最多返回几条（默认 100，最多 500）")}},
		rpcSpec{Path: []string{"trade", "perf"}, Short: "查询组合、标签或某个环境全部组合的单位净值曲线、多周期收益、回撤与绩效指标", Service: tradeMgrSvc, Method: "GetPortfolioPerformance",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "组合 ID（三选一）"), strFlag("tag-id", "tag_id", "标签 ID（三选一）"),
				strFlag("environment", "environment", "按环境汇总同一结算币的全部组合（ACCOUNT_ENVIRONMENT_PAPER/TESTNET/PRODUCTION，三选一）"),
				strFlag("settlement-asset", "settlement_asset", "按环境汇总时的结算币（环境里只有一种时可省略）"),
				instantFlag("start-time", "start_time", "起点（RFC3339）", false), instantFlag("end-time", "end_time", "终点（RFC3339）", false),
				boolFlag("btc-denominated", "btc_denominated", "是否按 BTC 本位折算（仅加密货币空间）")}},
		rpcSpec{Path: []string{"trade", "cashflow", "list"}, Short: "列出组合或标签的现金流记录", Service: tradeMgrSvc, Method: "ListCashflows",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "组合 ID（与 --tag-id 二选一）"), strFlag("tag-id", "tag_id", "标签 ID（与 --logical-account-id 二选一）"),
				strFlag("status", "status", "状态过滤（CONFIRMED、PENDING_REVIEW、IGNORED）"),
				instantFlag("start-time", "start_time", "起点（RFC3339）", false), instantFlag("end-time", "end_time", "终点（RFC3339）", false),
				intFlag("limit", "limit", "最多返回条数（默认 200，最多 1000）")}},
		rpcSpec{Path: []string{"trade", "tag", "list"}, Short: "列出当前空间的组合标签及成员列表", Service: tradeMgrSvc, Method: "ListPortfolioTags"},
		rpcSpec{Path: []string{"trade", "risk", "status"}, Short: "查看各组合的当前风险、上限、是否限制开仓与清仓进度", Service: tradeMgrSvc, Method: "ListRiskStatus",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "只看这个组合"), strFlag("environment", "environment", "按环境过滤（ACCOUNT_ENVIRONMENT_PAPER、ACCOUNT_ENVIRONMENT_TESTNET 或 ACCOUNT_ENVIRONMENT_PRODUCTION）")}},
		rpcSpec{Path: []string{"trade", "risk", "events"}, Short: "列出风控触发记录（从新到旧）", Service: tradeMgrSvc, Method: "ListRiskEvents", Page: rpcPageSize,
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "只看这个组合"), boolFlag("active-only", "active_only", "只列未解除的记录")}},
		rpcSpec{Path: []string{"trade", "risk", "settings", "show"}, Short: "查看风控设置：不给组合时是空间默认，给组合时还有单独设置与最终生效值", Service: tradeMgrSvc, Method: "GetRiskSettings",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "组合 ID")}},
		rpcSpec{Path: []string{"trade", "risk", "total", "status"}, Short: "查看本空间全部组合（按环境与结算币分桶合计）的当日亏损、上限与未解除记录", Service: tradeMgrSvc, Method: "ListTotalRiskStatus",
			Flags: []rpcFlag{strFlag("environment", "environment", "只看一个环境（"+totalRiskEnvironments+"；不给时三个都看）"), strFlag("settlement-asset", "settlement_asset", "只看一个结算币分桶（如 USDT、USDC、CNY；不给时看全部已有分桶）")}},
		rpcSpec{Path: []string{"trade", "risk", "total", "events"}, Short: "列出本空间全部组合的风控触发记录（从新到旧）", Service: tradeMgrSvc, Method: "ListTotalRiskEvents", Page: rpcPageSize,
			Flags: []rpcFlag{strFlag("environment", "environment", "只看一个环境（"+totalRiskEnvironments+"）"), strFlag("settlement-asset", "settlement_asset", "只看一个结算币分桶（如 USDT、USDC、CNY）"), boolFlag("active-only", "active_only", "只列未解除的记录")}},
		rpcSpec{Path: []string{"trade", "risk", "total", "settings", "show"}, Short: "查看本空间一个环境指定结算币分桶全部组合的风控设置", Service: tradeMgrSvc, Method: "GetTotalRiskSettings",
			Flags: []rpcFlag{reqFlag("environment", "environment", "账户环境（"+totalRiskEnvironments+"）"), reqFlag("settlement-asset", "settlement_asset", "结算币（如 USDT、USDC、CNY、HKD 或 USD）")}},
		rpcSpec{Path: []string{"trade", "exposure"}, Short: "查询某环境或标签下跨组合的净敞口与集中度占比", Service: tradeMgrSvc, Method: "QueryCrossAccountExposure",
			Flags: []rpcFlag{strFlag("environment", "environment", "账户环境（ACCOUNT_ENVIRONMENT_PAPER/TESTNET/PRODUCTION，与 --tag-id 二选一）"),
				strFlag("tag-id", "tag_id", "标签 ID（与 --environment 二选一）"),
				strFlag("settlement-asset", "settlement_asset", "按结算币过滤（同环境存在多种结算币时必填）")}},
		rpcSpec{Path: []string{"trade", "pnl-leaders"}, Short: "查询加密货币持仓过去 X 小时估算盈亏贡献榜（盈利前十与亏损前十）", Service: tradeMgrSvc, Method: "QueryPositionPnlLeaders",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "组合 ID（与 --tag-id、--environment 三选一）"),
				strFlag("tag-id", "tag_id", "标签 ID（与 --logical-account-id、--environment 三选一）"),
				strFlag("environment", "environment", "账户环境（ACCOUNT_ENVIRONMENT_PAPER、ACCOUNT_ENVIRONMENT_TESTNET 或 ACCOUNT_ENVIRONMENT_PRODUCTION，三选一）"),
				strFlag("settlement-asset", "settlement_asset", "按结算币过滤"),
				intFlag("window-hours", "window_hours", "回看小时数（默认 24，范围 1～720）")}},
		rpcSpec{Path: []string{"trade", "asset-detail"}, Short: "查询加密货币单标的近 N 天 1 小时公开 K 线、持仓成本线与成交打点", Service: tradeMgrSvc, Method: "GetPositionAssetDetail",
			Flags: []rpcFlag{reqFlag("asset", "asset", "标的基础资产，如 BTC"),
				strFlag("logical-account-id", "logical_account_id", "组合 ID（三选一）"),
				strFlag("tag-id", "tag_id", "标签 ID（三选一）"),
				strFlag("environment", "environment", "账户环境（ACCOUNT_ENVIRONMENT_PAPER、ACCOUNT_ENVIRONMENT_TESTNET 或 ACCOUNT_ENVIRONMENT_PRODUCTION，三选一）"),
				strFlag("settlement-asset", "settlement_asset", "按结算币过滤"),
				intFlag("days", "days", "回看天数（默认 7，范围 1～90）")}},
		rpcSpec{Path: []string{"trade", "digest", "list"}, Short: "列出当前空间的资产日报计划", Service: tradeMgrSvc, Method: "ListDigestSchedules"},
	)
}
