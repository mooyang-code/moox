package command

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// 交易（TradeMgr）写操作：账户与组合的创建、修改，杠杆，成员，暂停与恢复，人工下单、撤单、清仓，模拟账户的开关。
// 会改动账户或发出订单的命令都默认只预览，--yes 才执行；对实盘账户执行前要先得到用户的明确同意。

// mergeLogicalSettings 取回组合账户现有的 key（order_settings 或 fund_settings），把用户给的字段合并进 settings：
// 这两个修改接口整体替换设置，只给一个字段会把其余设置清空。参数里没有的设置项用 --data 的 settings 对象给出，同样与已有设置合并。
func mergeLogicalSettings(key string) rpcMerge {
	return mergeExisting("settings", nil, func(ctx context.Context, inv rpcInvocation, request map[string]any) (map[string]any, error) {
		id, _ := lookupRequest(request, "logical_account_id")
		account, err := fetchObject(ctx, inv, "GetLogicalAccount", map[string]any{"logical_account_id": id}, "logical_account")
		if err != nil {
			return nil, err
		}
		// 存的设置读不出来时服务端给的是空对象或按默认值填的设置，再提交会把原设置覆盖掉，和管理台一样拒绝保存。
		if message, _ := account[key+"_error"].(string); message != "" {
			return nil, fmt.Errorf("组合现有的 %s 读不出来（%s），先在管理台核对后再改", key, message)
		}
		settings, _ := account[key].(map[string]any)
		if settings == nil {
			return nil, fmt.Errorf("组合没有返回 %s", key)
		}
		return settings, nil
	})
}

// mergeRiskSettings 只改给出的规则和上限：取回本范围（空间默认或组合单独设置）现有的设置，规则按规则名整条替换，
// 上限按字段替换（空串或 {} 删掉这个字段）。follow_default 删掉这一条规则（组合改回跟随默认，空间默认改回内置默认）。
// 接口本身按范围整组替换，不合并会清掉没给的部分。
func mergeRiskSettings(ctx context.Context, inv rpcInvocation, request map[string]any) error {
	var given []any
	if raw, present := request["rules"]; present {
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("--rules 要写成 JSON 数组")
		}
		given = list
	}
	limits, _ := request["limits"].(map[string]any)
	if len(given) == 0 && len(limits) == 0 {
		return fmt.Errorf("至少给出 --rules 或一个下单前上限参数")
	}
	get, scope := map[string]any{}, "defaults"
	if id, ok := lookupRequestString(request, "logical_account_id"); ok {
		get["logical_account_id"], scope = id, "overrides"
	}
	settings, err := fetchObject(ctx, inv, "GetRiskSettings", get, "settings")
	if err != nil {
		return fmt.Errorf("取回现有风控设置失败：%w", err)
	}
	merged, err := mergeRiskRules(settings, scope, given)
	if err != nil {
		return err
	}
	request["rules"] = merged
	request["limits"] = mergeRiskLimits(settings, scope, limits)
	return nil
}

// totalRiskEnvironments 是全部组合风控命令的环境取值说明。
const totalRiskEnvironments = "ACCOUNT_ENVIRONMENT_PAPER、ACCOUNT_ENVIRONMENT_TESTNET 或 ACCOUNT_ENVIRONMENT_PRODUCTION"

// mergeTotalRiskSettings 只改给出的全部组合规则：取回本空间该环境同结算币分桶现有设置，规则按规则名整条替换。
// 接口本身整份替换，不合并会清掉没给的规则。
func mergeTotalRiskSettings(ctx context.Context, inv rpcInvocation, request map[string]any) error {
	var rules []any
	if raw, present := request["rules"]; present {
		list, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("--rules 要写成 JSON 数组")
		}
		rules = list
	}
	if len(rules) == 0 {
		return fmt.Errorf("请用 --rules 给出要改的规则")
	}
	settings, err := fetchObject(ctx, inv, "GetTotalRiskSettings", map[string]any{
		"environment":      request["environment"],
		"settlement_asset": request["settlement_asset"],
	}, "settings")
	if err != nil {
		return fmt.Errorf("取回现有全部组合风控设置失败：%w", err)
	}
	merged, err := mergeTotalRiskRules(settings, rules)
	if err != nil {
		return err
	}
	request["rules"] = merged
	return nil
}

// mergeTotalRiskRules 按规则名替换现有设置里的规则；返回顺序与服务端一致。
func mergeTotalRiskRules(settings map[string]any, given []any) ([]any, error) {
	var order []string
	current := map[string]map[string]any{}
	existing, _ := settings["rules"].([]any)
	for _, item := range existing {
		object, _ := item.(map[string]any)
		name, _ := object["rule"].(string)
		delete(object, "overridden")
		order = append(order, name)
		current[name] = object
	}
	for _, item := range given {
		object, _ := item.(map[string]any)
		name, _ := object["rule"].(string)
		if !slices.Contains(order, name) {
			return nil, fmt.Errorf("不认识的规则 %q，可用：%s", name, strings.Join(order, "、"))
		}
		if _, follow := object["follow_default"]; follow {
			return nil, fmt.Errorf("全部组合没有默认设置，关掉一条规则写 \"enabled\":false")
		}
		current[name] = object
	}
	merged := make([]any, 0, len(order))
	for _, name := range order {
		merged = append(merged, current[name])
	}
	return merged, nil
}

// mergeRiskLimits 把给出的上限字段合进本范围现有的上限；空串、空对象表示删掉这个字段。
func mergeRiskLimits(settings map[string]any, scope string, given map[string]any) map[string]any {
	key := "default_limits"
	if scope == "overrides" {
		key = "override_limits"
	}
	empty := func(value any) bool {
		switch v := value.(type) {
		case nil:
			return true
		case string:
			return v == ""
		case map[string]any:
			return len(v) == 0
		}
		return false
	}
	merged := map[string]any{}
	existing, _ := settings[key].(map[string]any)
	for field, value := range existing {
		if !empty(value) {
			merged[field] = value
		}
	}
	for field, value := range given {
		if empty(value) {
			delete(merged, field)
			continue
		}
		merged[field] = value
	}
	return merged
}

// mergeRiskRules 把给出的规则合进 settings[scope]；返回顺序与生效设置一致。
func mergeRiskRules(settings map[string]any, scope string, given []any) ([]any, error) {
	ruleName := func(item any) string {
		object, _ := item.(map[string]any)
		name, _ := object["rule"].(string)
		return name
	}
	var order []string
	effective, _ := settings["effective"].([]any)
	for _, item := range effective {
		order = append(order, ruleName(item))
	}
	current := map[string]map[string]any{}
	existing, _ := settings[scope].([]any)
	for _, item := range existing {
		object, _ := item.(map[string]any)
		delete(object, "overridden")
		current[ruleName(item)] = object
	}
	for _, item := range given {
		object, _ := item.(map[string]any)
		name := ruleName(item)
		if !slices.Contains(order, name) {
			return nil, fmt.Errorf("不认识的规则 %q，可用：%s", name, strings.Join(order, "、"))
		}
		if raw, exists := object["follow_default"]; exists {
			// 写成字符串或数字时不能当成 false：那会把这条规则保存成单独关闭。
			follow, ok := raw.(bool)
			if !ok {
				return nil, fmt.Errorf("规则 %s 的 follow_default 只能是 true 或 false", name)
			}
			if follow {
				delete(current, name)
				continue
			}
			delete(object, "follow_default")
		}
		current[name] = object
	}
	merged := make([]any, 0, len(current))
	for _, name := range order {
		if object, ok := current[name]; ok {
			merged = append(merged, object)
		}
	}
	return merged, nil
}

func init() {
	accountID := reqFlag("account-id", "trading_account_id", "交易账户 ID")
	logicalID := reqFlag("logical-account-id", "logical_account_id", "逻辑账户 ID")
	// 暂停、清仓、下单、撤单的服务端都要求写原因。
	reason := rpcFlag{Name: "reason", Field: "reason", Kind: rpcString, Usage: "原因（写进操作记录）", Default: "moox-cli 人工操作"}
	usdt := rpcFlag{Name: "settlement-asset", Field: "settlement_asset", Kind: rpcString, Usage: "结算资产", Default: "USDT"}
	registerRPCSpecs(
		// ---- 交易账户 ----
		rpcSpec{Path: []string{"trade", "account", "create"}, Destructive: true, Short: "新建实盘或测试网交易账户（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "CreateTradingAccount",
			Flags: []rpcFlag{reqFlag("name", "name", "账户名称"), reqFlag("exchange", "exchange", "交易所（binance 或 okx）"),
				{Name: "markets", Field: "markets", Kind: rpcJSON, Required: true, Usage: "开通的市场，JSON 数组，如 [\"spot\",\"swap\"]"}, usdt,
				reqFlag("environment", "live.environment", "环境（ACCOUNT_ENVIRONMENT_PRODUCTION 或 ACCOUNT_ENVIRONMENT_TESTNET）"),
				reqFlag("credential-secret-id", "live.credential_secret_id", "密钥管理里的交易所密钥 ID")}},
		rpcSpec{Path: []string{"trade", "account", "update"}, Destructive: true, Short: "修改交易账户：只改给出的字段（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateTradingAccount",
			Flags: []rpcFlag{accountID, strFlag("name", "name", "账户名称"), strFlag("credential-secret-id", "credential_secret_id", "换用的交易所密钥 ID"),
				strFlag("settlement-asset", "settlement_asset", "结算资产"),
				strFlag("status", "status", "状态（ENABLED 或 DISABLED）"), intFlag("order-retention-days", "order_retention_days", "模拟账户订单与成交明细保留天数（0 不清理，1～365；仅模拟账户可改，实盘传此参数会被拒绝）")}},
		rpcSpec{Path: []string{"trade", "account", "leverage"}, Destructive: true, Short: "设置杠杆（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "SetLeverage",
			Flags: []rpcFlag{accountID, reqFlag("instrument-id", "instrument_id", "标的 ID；* 表示账户默认值"), reqFlag("leverage", "leverage", "杠杆倍数，如 1、3")}},
		rpcSpec{Path: []string{"trade", "account", "sync"}, Short: "立即同步交易账户的余额与持仓", Service: tradeMgrSvc, Method: "SyncTradingAccount", Flags: []rpcFlag{accountID}},
		rpcSpec{Path: []string{"trade", "account", "reinspect"}, Destructive: true, Short: "重新检测交易账户的类型与权限（检测出问题时可能连带暂停所在组合；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "ReinspectTradingAccount", Flags: []rpcFlag{accountID}},
		rpcSpec{Path: []string{"trade", "account", "flatten"}, Destructive: true, AutoIDs: []string{"action_id"}, Short: "平掉交易账户的全部持仓（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "FlattenTradingAccount",
			Flags: []rpcFlag{accountID, reason}},

		// ---- 逻辑账户（组合） ----
		rpcSpec{Path: []string{"trade", "logical", "create"}, Destructive: true, Short: "新建逻辑账户（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "CreateLogicalAccount",
			Flags: []rpcFlag{reqFlag("name", "name", "名称"), reqFlag("environment", "environment", "环境（ACCOUNT_ENVIRONMENT_PAPER、ACCOUNT_ENVIRONMENT_TESTNET 或 ACCOUNT_ENVIRONMENT_PRODUCTION）"),
				usdt, strFlag("control-mode", "control_mode", "控制方式（CONTROL_MODE_STRATEGY 或 CONTROL_MODE_MANUAL）")}},
		rpcSpec{Path: []string{"trade", "logical", "update"}, Destructive: true, Short: "修改逻辑账户名称（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateLogicalAccount",
			Flags: []rpcFlag{logicalID, reqFlag("name", "name", "名称")}},
		rpcSpec{Path: []string{"trade", "logical", "order-settings"}, Destructive: true, Merge: mergeLogicalSettings("order_settings"), Short: "修改组合的下单设置：只改给出的字段，其余保持（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateLogicalAccountOrderSettings",
			Flags: []rpcFlag{logicalID, strFlag("rebalance-threshold-mode", "settings.rebalance_threshold_mode", "调仓阈值方式：TARGET_RATIO、POSITION_RATIO、EQUITY_RATIO、ALWAYS"),
				strFlag("rebalance-threshold-ratio", "settings.rebalance_threshold_ratio", "调仓阈值比例（默认 0.05，范围 [0, 1]）"), strFlag("min-notional-spot", "settings.min_notional_spot", "现货最小下单金额"),
				strFlag("min-notional-swap", "settings.min_notional_swap", "永续最小下单金额"), strFlag("max-child-notional", "settings.max_child_notional", "单笔子单金额上限（默认 100000，范围 (0, 1000000]）"),
				strFlag("order-mode", "settings.order_mode", "下单方式：MARKET 或 PSEUDO_MARKET"), strFlag("slippage-step", "settings.slippage_step", "伪市价单每次加的滑点（默认 0.015，范围 (0, 0.5)）"),
				strFlag("slippage-max", "settings.slippage_max", "伪市价单滑点上限（默认 0.06，须 >= slippage-step 且 < 0.5）"), intFlag("batch-interval-seconds", "settings.batch_interval_seconds", "分批下单间隔秒数（0 用默认，范围 0～3600）"),
				boolFlag("randomize-split", "settings.randomize_split", "是否随机拆单金额"),
				intFlag("max-attempts", "settings.max_attempts", "伪市价最大尝试次数（默认 4，范围 1～10）"),
				strFlag("resting-ratio", "settings.resting_ratio", "挂单比例（默认 0，范围 [0, 1]）"),
				intFlag("resting-ttl-seconds", "settings.resting_ttl_seconds", "挂单寿命秒数（0 表示保留到下份目标到达，上限 604800）"),
				boolFlag("resting-allow-open", "settings.resting_allow_open", "允许普通建仓（0 → 非 0）按挂单比例先挂单；开启时须比例 > 0 且寿命在 5～3600 秒"),
				boolFlag("resting-allow-close", "settings.resting_allow_close", "允许普通清仓（目标为 0 或标的不在目标里）按挂单比例先挂单；会延迟策略止损出场，须比例 > 0 且寿命在 5～3600 秒")}},
		rpcSpec{Path: []string{"trade", "logical", "fund-settings"}, Destructive: true, Merge: mergeLogicalSettings("fund_settings"), Short: "修改组合的资金设置：只改给出的字段，其余保持（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateLogicalAccountFundSettings",
			Flags: []rpcFlag{logicalID, strFlag("reserve-ratio", "settings.reserve_ratio", "资金预留比例：换算目标时从权益里扣掉的比例，0.05 表示 5%"),
				strFlag("bnb-reserve-amount", "settings.bnb_reserve_amount", "BNB 保留金额（USDT，0 关闭；开启时须严格大于 10）"), boolFlag("bnb-discount", "settings.bnb_discount", "用 BNB 抵扣手续费"),
				boolFlag("dust-convert", "settings.dust_convert_enabled", "定期把现货零头兑成 BNB"),
				intFlag("dust-convert-interval-days", "settings.dust_convert_interval_days", "小额零头兑 BNB 间隔天数（默认 15，范围 1～365）"),
				jsonFlag("stablecoin-margin", "settings.stablecoin_margin", `稳定币保证金目标比例 JSON（须含结算币且和为 1），如 '{"USDT":"0.7","USDC":"0.3"}'`),
				jsonFlag("margin-coins", "settings.margin_coins", `保证金币固定 U 值映射 JSON（不含结算币、非负），如 '{"WBETH":"5000"}'`),
				listFlag("arbitrage-base-assets", "settings.arbitrage_base_assets", "套利底仓资产列表，逗号分隔或可重复")}},
		rpcSpec{Path: []string{"trade", "logical", "add-member"}, Destructive: true, Short: "把交易账户加进组合，或修改已有成员：每次整条覆盖，--enabled 与 --priority 都要给（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "AddLogicalAccountMember",
			Flags: []rpcFlag{logicalID, accountID, {Name: "enabled", Field: "enabled", Kind: rpcBool, Required: true, Usage: "参与执行（--enabled=false 表示停用）"},
				{Name: "priority", Field: "priority", Kind: rpcInt, Required: true, Usage: "优先级（小的先下单）"},
				boolFlag("adopt-existing-exposure", "adopt_existing_exposure", "接管账户里已有的持仓")}},
		rpcSpec{Path: []string{"trade", "logical", "remove-member"}, Destructive: true, Short: "把交易账户移出组合（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "RemoveLogicalAccountMember",
			Flags: []rpcFlag{logicalID, accountID}},
		rpcSpec{Path: []string{"trade", "logical", "pause"}, Destructive: true, Short: "暂停组合的自动执行（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "PauseLogicalAccount",
			Flags: []rpcFlag{logicalID, reason}},
		rpcSpec{Path: []string{"trade", "logical", "resume"}, Destructive: true, Short: "恢复组合的自动执行（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "ResumeLogicalAccount",
			Flags: []rpcFlag{logicalID, listFlag("risk-event-ids", "risk_event_ids", "组合有未解除的风控记录时必须带上全部记录 ID（trade risk events --active-only 查看），恢复时一并解除")}},
		rpcSpec{Path: []string{"trade", "logical", "flatten"}, Destructive: true, AutoIDs: []string{"action_id"}, Short: "清仓整个组合（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "FlattenLogicalAccount",
			Flags: []rpcFlag{logicalID, reason}},

		// ---- 人工订单 ----
		rpcSpec{Path: []string{"trade", "order", "submit"}, Destructive: true, AutoIDs: []string{"action_id", "client_order_id"}, Short: "人工下单（默认只预览，--yes 才执行；超时后先用 trade actions 或 trade order list 查是否已下，重试要用 --data 带上原 action_id 和 client_order_id）", Service: tradeMgrSvc, Method: "SubmitOrder",
			Flags: []rpcFlag{logicalID, accountID, reqFlag("instrument-id", "instrument_id", "标的 ID"), reqFlag("market-type", "market_type", "市场（spot、swap 或 equity）"),
				reqFlag("side", "side", "方向（ORDER_SIDE_BUY 或 ORDER_SIDE_SELL）"), reqFlag("quantity", "quantity", "数量"),
				{Name: "order-type", Field: "order_type", Kind: rpcString, Default: "ORDER_TYPE_MARKET", Usage: "订单类型（ORDER_TYPE_MARKET 或 ORDER_TYPE_LIMIT）"},
				strFlag("limit-price", "limit_price", "限价单价格（限价单必填）"),
				strFlag("fill-policy", "fill_policy", "成交方式（限价单必填：FILL_POLICY_GTC、FILL_POLICY_IOC 或 FILL_POLICY_FOK；市价单不能给）"),
				instantFlag("deadline-at", "deadline_at", "截止时间（RFC3339）", false), reason}},
		rpcSpec{Path: []string{"trade", "order", "cancel"}, Destructive: true, AutoIDs: []string{"action_id"}, Short: "撤单（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "CancelOrder",
			Flags: []rpcFlag{reqFlag("order-id", "order_id", "订单 ID"), reason}},

		// ---- 模拟账户 ----
		rpcSpec{Path: []string{"trade", "paper", "create"}, Destructive: true, Short: "新建模拟账户（与实盘建户一致，需另行加入组合；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "CreateTradingAccount",
			Flags: []rpcFlag{reqFlag("account-name", "name", "模拟账户名称"), reqFlag("exchange", "exchange", "模拟的交易所（binance、okx、ashare、hkex 或 usstock）"),
				{Name: "markets", Field: "markets", Kind: rpcJSON, Required: true, Usage: "开通的市场，JSON 数组，如 [\"swap\"]"}, usdt,
				strFlag("margin-mode", "margin_mode", "保证金模式（开永续时写 CROSS）"), reqFlag("initial-balance", "paper.initial_balance", "初始资金"),
				{Name: "maker-fee-rate", Field: "paper.maker_fee_rate", Kind: rpcString, Default: "0.0002", Usage: "挂单费率"},
				{Name: "taker-fee-rate", Field: "paper.taker_fee_rate", Kind: rpcString, Default: "0.0005", Usage: "吃单费率"},
				{Name: "slippage-bps", Field: "paper.slippage_bps", Kind: rpcString, Default: "1", Usage: "滑点（基点）"},
				strFlag("leverage", "paper.leverage", "开通永续时的默认杠杆（1～20，不写为 1 倍，建后不能改）"),
				intFlag("order-retention-days", "paper.order_retention_days", "订单与成交明细保留天数（0 不清理，默认 5）")}},
		rpcSpec{Path: []string{"trade", "paper", "close"}, Destructive: true, Short: "关闭模拟账户（需先移出组合，仅限模拟盘账户，不可逆；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateTradingAccount", Fixed: map[string]any{"status": "DISABLED"}, Flags: []rpcFlag{accountID}, Merge: requirePaperTradingAccount},

		// ---- 现金流、组合标签与资产日报 ----
		rpcSpec{Path: []string{"trade", "cashflow", "create"}, Destructive: true, Short: "手工补录一笔组合现金流（正数转入、负数转出；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "CreateManualCashflow",
			Flags: []rpcFlag{logicalID, strFlag("account-id", "trading_account_id", "关联的执行账户 ID（可选）"), reqFlag("value", "value", "结算币折算金额（正数转入、负数转出）"),
				strFlag("asset", "asset", "资产代码（留空默认结算币）"), strFlag("amount", "amount", "原始资产数量（留空默认等于 value）"),
				instantFlag("occurred-at", "occurred_at", "实际到账或扣款时刻（RFC3339），不能晚于现在", true),
				strFlag("note", "note", "备注说明")}},
		rpcSpec{Path: []string{"trade", "cashflow", "update"}, Destructive: true, Short: "确认、忽略或修改现金流备注（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateCashflow",
			Flags: []rpcFlag{reqFlag("cashflow-id", "cashflow_id", "现金流 ID"),
				strFlag("status", "status", "目标状态（CONFIRMED、IGNORED）"), strFlag("note", "note", "新备注")}},
		// ---- 风控 ----
		rpcSpec{Path: []string{"trade", "risk", "settings", "set"}, Destructive: true, Merge: mergeRiskSettings, Short: "修改风控设置：只改给出的规则和上限（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateRiskSettings",
			Flags: []rpcFlag{strFlag("logical-account-id", "logical_account_id", "组合 ID（不给时改空间默认）"),
				jsonFlag("rules", "rules", `规则 JSON 数组，每条整条替换，如 '[{"rule":"daily_loss_ratio","enabled":true,"limit":"0.05","action":"PAUSE"}]'；规则有 daily_loss_ratio、daily_loss_amount、drawdown、margin_ratio、unified_mmr，动作有 ALERT、PAUSE、PAUSE_REDUCE（只用于保证金规则，配 reduce_ratio 减仓比例）、PAUSE_FLATTEN；写 {"rule":"drawdown","follow_default":true} 删掉这一条`),
				strFlag("max-symbol-weight", "limits.max_symbol_weight", "单标的权重上限（权益的倍数，不超过 10；传空串删掉）"),
				strFlag("max-gross-weight", "limits.max_gross_weight", "总敞口上限（权益的倍数，不超过 20；传空串删掉）"),
				strFlag("max-leverage", "limits.max_leverage", "账户杠杆上限（不超过 20；传空串删掉）"),
				jsonFlag("hourly-cap-spot", "limits.hourly_cap_spot", `现货和股票单标的每小时下单金额上限 JSON 映射（键为 "*"、-SPOT 标的或股票代码），如 '{"*":"50000"}'；传 {} 删掉`),
				jsonFlag("hourly-cap-swap", "limits.hourly_cap_swap", `永续单标的每小时下单金额上限 JSON 映射（键为 "*" 或 -SWAP 标的），如 '{"*":"50000"}'；传 {} 删掉`)}},
		rpcSpec{Path: []string{"trade", "risk", "release"}, Destructive: true, Short: "解除风控触发记录：自主下单组合解除开仓限制，只告警记录表示已知晓；策略组合恢复自动执行用 trade logical resume（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "ReleaseRiskEvents",
			Flags: []rpcFlag{logicalID, {Name: "event-ids", Field: "event_ids", Kind: rpcStrings, Required: true, Usage: "要解除的记录 ID，逗号分隔或可重复"}, reqFlag("note", "note", "解除原因（记进触发记录）")}},
		rpcSpec{Path: []string{"trade", "risk", "total", "settings", "set"}, Destructive: true, Merge: mergeTotalRiskSettings, Short: "修改本空间一个环境指定结算币分桶全部组合的风控设置：只改给出的规则（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdateTotalRiskSettings",
			Flags: []rpcFlag{reqFlag("environment", "environment", "账户环境（"+totalRiskEnvironments+"）"),
				reqFlag("settlement-asset", "settlement_asset", "结算币（如 USDT、USDC、CNY、HKD 或 USD）"),
				jsonFlag("rules", "rules", `规则 JSON 数组，每条整条替换，如 '[{"rule":"daily_loss_amount","enabled":true,"limit":"1000","action":"PAUSE"}]'；只支持 daily_loss_ratio、daily_loss_amount（金额单位为 --settlement-asset 对应的结算币），动作有 ALERT、PAUSE、PAUSE_FLATTEN；关掉一条写 {"rule":"daily_loss_ratio","enabled":false}`)}},
		rpcSpec{Path: []string{"trade", "risk", "total", "release"}, Destructive: true, Short: "解除本空间全部组合指定结算币分桶的风控记录，之后用 trade logical resume 分别恢复策略组合（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "ReleaseTotalRiskEvents",
			Flags: []rpcFlag{reqFlag("environment", "environment", "账户环境（"+totalRiskEnvironments+"）"), reqFlag("settlement-asset", "settlement_asset", "结算币（如 USDT、USDC、CNY、HKD 或 USD）"), {Name: "event-ids", Field: "event_ids", Kind: rpcStrings, Required: true, Usage: "要解除的记录 ID，逗号分隔或可重复"}, reqFlag("note", "note", "解除原因（记进触发记录）")}},

		rpcSpec{Path: []string{"trade", "tag", "create"}, Destructive: true, Short: "新建组合标签（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "CreatePortfolioTag",
			Flags: []rpcFlag{reqFlag("name", "name", "标签名称"), strFlag("description", "description", "说明"),
				strFlag("color", "color", "颜色标记"), jsonFlag("logical-account-ids", "logical_account_ids", "初始成员组合 ID 列表（JSON 数组）")}},
		rpcSpec{Path: []string{"trade", "tag", "update"}, Destructive: true, Short: "更新组合标签信息（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpdatePortfolioTag",
			Flags: []rpcFlag{reqFlag("tag-id", "tag_id", "标签 ID"), reqFlag("name", "name", "标签名称"),
				strFlag("description", "description", "说明"), strFlag("color", "color", "颜色标记")}},
		rpcSpec{Path: []string{"trade", "tag", "delete"}, Destructive: true, Short: "删除组合标签（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "DeletePortfolioTag",
			Flags: []rpcFlag{reqFlag("tag-id", "tag_id", "标签 ID")}},
		rpcSpec{Path: []string{"trade", "tag", "set-members"}, Destructive: true, Short: "整体设置标签的成员组合（同环境且同结算币；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "SetPortfolioTagMembers",
			Flags: []rpcFlag{reqFlag("tag-id", "tag_id", "标签 ID"), {Name: "logical-account-ids", Field: "logical_account_ids", Kind: rpcJSON, Required: true, Usage: "成员组合 ID 列表（JSON 数组）"}}},
		rpcSpec{Path: []string{"trade", "digest", "upsert"}, Destructive: true, Short: "新建或整条覆盖更新资产日报计划（需显式指定 --enabled 与 --redact-amount；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UpsertDigestSchedule",
			Flags: []rpcFlag{strFlag("schedule-id", "schedule_id", "计划 ID（新建可留空）"),
				reqFlag("scope-type", "scope_type", "范围类型（SPACE、LOGICAL_ACCOUNT 或 TAG）"),
				reqFlag("scope-id", "scope_id", "范围 ID（SPACE 时填 PAPER/TESTNET/PRODUCTION）"),
				{Name: "enabled", Field: "enabled", Kind: rpcBool, Required: true, Usage: "是否启用定时发送（必填，整条覆盖）"},
				strFlag("timezone", "timezone", "IANA 时区（默认 Asia/Shanghai）"),
				strFlag("send-time", "send_time", "每日发送时刻 HH:MM（默认 08:00）"),
				{Name: "redact-amount", Field: "redact_amount", Kind: rpcBool, Required: true, Usage: "是否开启金额脱敏（必填，防止覆盖更新时误关脱敏）"}}},
		rpcSpec{Path: []string{"trade", "digest", "delete"}, Destructive: true, Short: "删除资产日报计划（默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "DeleteDigestSchedule",
			Flags: []rpcFlag{reqFlag("schedule-id", "schedule_id", "计划 ID")}},
		rpcSpec{Path: []string{"trade", "digest", "trigger"}, Destructive: true, Short: "立即试发一条资产日报（不修改当日定时发送标记；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "TriggerDigestNow",
			Flags: []rpcFlag{reqFlag("schedule-id", "schedule_id", "计划 ID")}},

		// ---- 下架解除与钱包划转人工处理 ----
		rpcSpec{Path: []string{"trade", "blocked", "unblock"}, Destructive: true, NoSpace: true, Short: "解除下架禁止并取消进行中的下架处理（解除后策略会恢复买入，实盘前须用户明确同意；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "UnblockInstrument",
			Flags: []rpcFlag{reqFlag("exchange", "exchange", "交易所（binance 或 okx）"), reqFlag("market-type", "market_type", "市场（spot 或 swap）"),
				reqFlag("exchange-symbol", "exchange_symbol", "交易所原始代码，例如 FOOUSDT、FOO-USDT-SWAP")}},
		rpcSpec{Path: []string{"trade", "transfer", "resolve"}, Destructive: true, Short: "人工结束超时未对账的钱包划转记录（须先由用户到交易所核对是否到账；默认只预览，--yes 才执行）", Service: tradeMgrSvc, Method: "ResolveWalletTransfer",
			Flags: []rpcFlag{reqFlag("transfer-id", "transfer_id", "划转编号（从 Trade 日志查得）"),
				reqFlag("result", "result", "人工核对结果：COMPLETED（已到账）或 FAILED（未到账）"),
				strFlag("note", "note", "核对说明（可选）")}},
	)
}

// requirePaperTradingAccount 在预览与执行关闭模拟账户前校验目标账户确为模拟盘，
// 防止通过 trade paper close 误操作停用实盘账户。
func requirePaperTradingAccount(ctx context.Context, inv rpcInvocation, request map[string]any) error {
	id, ok := lookupRequestString(request, "trading_account_id")
	if !ok || strings.TrimSpace(id) == "" {
		return nil
	}
	account, err := fetchObject(ctx, inv, "GetTradingAccount", map[string]any{"trading_account_id": id}, "account")
	if err != nil {
		return fmt.Errorf("查询执行账户失败：%w", err)
	}
	mode := account["execution_mode"]
	if !isPaperExecutionMode(mode) {
		return fmt.Errorf("账户 %s 不是模拟盘账户（execution_mode=%v），停用实盘账户请改用 trade account update", id, mode)
	}
	return nil
}

func isPaperExecutionMode(mode any) bool {
	switch value := mode.(type) {
	case string:
		upper := strings.ToUpper(strings.TrimSpace(value))
		return upper == "EXECUTION_MODE_PAPER" || upper == "PAPER" || upper == "1"
	case float64:
		return value == 1
	default:
		return false
	}
}
