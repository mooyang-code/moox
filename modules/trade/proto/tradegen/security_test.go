package tradepb

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestTradeRPCExposesOnlyApprovedServicesAndMethods(t *testing.T) {
	want := map[protoreflect.FullName][]protoreflect.Name{
		"trpc.moox.trade.TradeConsoleService": {
			"CreateTradingAccount", "UpdateTradingAccount", "GetTradingAccount", "ListTradingAccounts",
			"SetLeverage", "SyncTradingAccount", "InspectExchangeCredential", "ReinspectTradingAccount", "ResolveWalletTransfer",
			"CreateLogicalAccount", "GetLogicalAccount", "ListLogicalAccounts",
			"UpdateLogicalAccount", "UpdateLogicalAccountOrderSettings", "UpdateLogicalAccountFundSettings", "AddLogicalAccountMember",
			"RemoveLogicalAccountMember", "CloseTargetSession", "PauseLogicalAccount",
			"ResumeLogicalAccount", "FlattenLogicalAccount",
			"SubmitOrder", "CancelOrder", "GetOperatorAction",
			"GetLogicalAccountTarget", "ListShadowTargets", "GetOrder", "ListOrders", "ListFills",
			"ListPositions",
			"GetExecutionCapabilities", "ListTradableInstruments", "GetInstrumentQuote",
			"ListAccountLedger", "FlattenTradingAccount",
			"UnblockInstrument", "ListBlockedInstruments", "ListInstrumentHolders",
			"ListDelists", "SummarizeAccountPnl", "ListPairs", "ListOperatorActions",
			"GetPortfolioPerformance", "ListCashflows", "CreateManualCashflow", "UpdateCashflow",
			"ListPortfolioTags", "CreatePortfolioTag", "UpdatePortfolioTag", "DeletePortfolioTag",
			"SetPortfolioTagMembers", "QueryCrossAccountExposure",
			"QueryPositionPnlLeaders", "GetPositionAssetDetail",
			"ListDigestSchedules", "UpsertDigestSchedule", "DeleteDigestSchedule", "TriggerDigestNow",
			"GetLifecycle", "ControlLifecycle",
			"GetRiskSettings", "UpdateRiskSettings", "ListRiskStatus", "ListRiskEvents", "ReleaseRiskEvents",
			"GetTotalRiskSettings", "UpdateTotalRiskSettings", "ListTotalRiskStatus", "ListTotalRiskEvents", "ReleaseTotalRiskEvents",
		},
	}
	services := File_trade_service_proto.Services()
	if services.Len() != len(want) {
		t.Fatalf("service count = %d, want %d", services.Len(), len(want))
	}
	for serviceName, methods := range want {
		service := services.ByName(serviceName.Name())
		if service == nil || service.FullName() != serviceName {
			t.Fatalf("missing service %s", serviceName)
		}
		if service.Methods().Len() != len(methods) {
			t.Fatalf(
				"%s method count = %d, want %d",
				serviceName,
				service.Methods().Len(),
				len(methods),
			)
		}
		for _, method := range methods {
			if service.Methods().ByName(method) == nil {
				t.Errorf("%s is missing method %s", serviceName, method)
			}
		}
	}
}

func TestTradeRPCUsesApprovedEnums(t *testing.T) {
	want := map[protoreflect.Name][]protoreflect.Name{
		"ExecutionMode": {
			"EXECUTION_MODE_UNSPECIFIED", "EXECUTION_MODE_PAPER",
			"EXECUTION_MODE_LIVE",
		},
		"ControlMode": {
			"CONTROL_MODE_UNSPECIFIED", "CONTROL_MODE_STRATEGY", "CONTROL_MODE_MANUAL",
		},
		"AccountEnvironment": {
			"ACCOUNT_ENVIRONMENT_UNSPECIFIED", "ACCOUNT_ENVIRONMENT_TESTNET",
			"ACCOUNT_ENVIRONMENT_PRODUCTION", "ACCOUNT_ENVIRONMENT_PAPER",
		},
		"OrderType": {
			"ORDER_TYPE_UNSPECIFIED", "ORDER_TYPE_MARKET", "ORDER_TYPE_LIMIT",
		},
		"FillPolicy": {
			"FILL_POLICY_UNSPECIFIED", "FILL_POLICY_GTC", "FILL_POLICY_IOC",
			"FILL_POLICY_FOK",
		},
		"OrderSide": {
			"ORDER_SIDE_UNSPECIFIED", "ORDER_SIDE_BUY", "ORDER_SIDE_SELL",
		},
		"TargetLaneState": {
			"TARGET_LANE_STATE_UNKNOWN", "TARGET_LANE_STATE_WILL_ORDER", "TARGET_LANE_STATE_IN_PLACE",
			"TARGET_LANE_STATE_BELOW_MIN_NOTIONAL", "TARGET_LANE_STATE_MARKET_DEFERRED",
			"TARGET_LANE_STATE_BELOW_LOT", "TARGET_LANE_STATE_BLOCKED", "TARGET_LANE_STATE_RESTING",
		},
		"PairState": {
			"PAIR_STATE_UNSPECIFIED", "PAIR_STATE_NORMAL", "PAIR_STATE_OPENING", "PAIR_STATE_UNBALANCED", "PAIR_STATE_COOLING",
			"PAIR_STATE_SUSPENDED", "PAIR_STATE_CLOSING", "PAIR_STATE_CLOSED", "PAIR_STATE_UNKNOWN",
		},
	}
	enums := File_trade_service_proto.Enums()
	if enums.Len() != len(want) {
		t.Fatalf("enum count = %d, want %d", enums.Len(), len(want))
	}
	for name, values := range want {
		enum := enums.ByName(name)
		if enum == nil {
			t.Fatalf("missing enum %s", name)
		}
		if enum.Values().Len() != len(values) {
			t.Fatalf(
				"%s value count = %d, want %d",
				name,
				enum.Values().Len(),
				len(values),
			)
		}
		for index, value := range values {
			if enum.Values().Get(index).Name() != value {
				t.Errorf(
					"%s value %d = %s, want %s",
					name,
					index,
					enum.Values().Get(index).Name(),
					value,
				)
			}
		}
	}
}

func TestManualOrderRequestHasExactApprovedShape(t *testing.T) {
	want := map[protoreflect.Name]protoreflect.FieldNumber{
		"action_id":          1,
		"logical_account_id": 2,
		"trading_account_id": 3,
		"client_order_id":    4,
		"instrument_id":      5,
		"order_type":         6,
		"fill_policy":        7,
		"side":               8,
		"quantity":           10,
		"limit_price":        11,
		"reason":             12,
		"deadline_at":        13,
		"market_type":        14,
	}
	fields := (&SubmitOrderReq{}).ProtoReflect().Descriptor().Fields()
	if fields.Len() != len(want) {
		t.Fatalf("field count = %d, want %d", fields.Len(), len(want))
	}
	for name, number := range want {
		field := fields.ByName(name)
		if field == nil || field.Number() != number {
			t.Errorf("%s = %v, want field %d", name, field, number)
		}
	}
	if !fields.ByName("limit_price").HasOptionalKeyword() {
		t.Error("limit_price must remain proto3 optional")
	}
	for _, forbidden := range []protoreflect.Name{
		"source", "owner_type", "owner_id", "instance_id",
		"strategy_result_id", "reduce_only", "reduce_position_only",
	} {
		if fields.ByName(forbidden) != nil {
			t.Errorf("manual order exposes trusted field %s", forbidden)
		}
	}
}

func TestTradeRPCDoesNotExposeRemovedVocabulary(t *testing.T) {
	for _, method := range []protoreflect.Name{
		"PauseAccount", "PlaceOrder", "CancelAllOrders", "SubmitTarget",
		"GetExecution", "ListExecutions",
	} {
		if descriptor := findMethod(method); descriptor != nil {
			t.Errorf("removed method still declared: %s", descriptor.FullName())
		}
	}

	forbiddenFields := map[protoreflect.Name]bool{
		"provider":              true,
		"channel_id":            true,
		"quote_amount":          true,
		"api_key":               true,
		"api_secret":            true,
		"passphrase":            true,
		"source":                true,
		"strategy_execution_id": true,
		"execution_binding_id":  true,
		"control_state":         true,
		"control_revision":      true,
	}
	messages := File_trade_service_proto.Messages()
	for i := 0; i < messages.Len(); i++ {
		message := messages.Get(i)
		for j := 0; j < message.Fields().Len(); j++ {
			field := message.Fields().Get(j)
			if forbiddenFields[field.Name()] {
				t.Errorf("removed field still declared: %s", field.FullName())
			}
		}
	}

	source, err := os.ReadFile(filepath.Join("..", "trade_service.proto"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"TimeInForce", "PauseAccount", "PlaceOrder", "SubmitTarget",
		"TargetIntent", "TradeTarget", "target_quantity",
	} {
		if strings.Contains(string(source), forbidden) {
			t.Errorf("removed declaration %q still appears in proto", forbidden)
		}
	}
}

func TestEveryPublicRPCRequestImplementsValidation(t *testing.T) {
	services := File_trade_service_proto.Services()
	for i := 0; i < services.Len(); i++ {
		service := services.Get(i)
		for j := 0; j < service.Methods().Len(); j++ {
			method := service.Methods().Get(j)
			messageType, err := protoregistry.GlobalTypes.FindMessageByName(
				method.Input().FullName(),
			)
			if err != nil {
				t.Fatalf("%s input type: %v", method.FullName(), err)
			}
			request := messageType.New().Interface()
			if _, ok := request.(interface{ Validate() error }); !ok {
				t.Errorf(
					"%s input %T does not implement Validate() error",
					method.FullName(),
					request,
				)
			}
		}
	}
}

func TestScopedRequestsRejectMissingIdentity(t *testing.T) {
	requests := []any{
		&UpdateTradingAccountReq{},
		&GetTradingAccountReq{},
		&SetLeverageReq{},
		&SyncTradingAccountReq{},
		&ReinspectTradingAccountReq{},
		&ResolveWalletTransferReq{},
		&GetLogicalAccountReq{},
		&UpdateLogicalAccountReq{},
		&UpdateLogicalAccountOrderSettingsReq{},
		&UpdateLogicalAccountFundSettingsReq{},
		&AddLogicalAccountMemberReq{},
		&RemoveLogicalAccountMemberReq{},
		&CloseTargetSessionReq{},
		&PauseLogicalAccountReq{},
		&ResumeLogicalAccountReq{},
		&FlattenLogicalAccountReq{},
		&FlattenTradingAccountReq{},
		&ListAccountLedgerReq{},
		&SubmitOrderReq{},
		&CancelOrderReq{},
		&GetOperatorActionReq{},
		&GetLogicalAccountTargetReq{},
		&ListShadowTargetsReq{},
		&GetOrderReq{},
		&ListOrdersReq{},
		&ListFillsReq{},
		&ListPositionsReq{},
		&GetPortfolioPerformanceReq{},
		&ListCashflowsReq{},
		&CreateManualCashflowReq{},
		&UpdateCashflowReq{},
		&CreatePortfolioTagReq{},
		&UpdatePortfolioTagReq{},
		&DeletePortfolioTagReq{},
		&SetPortfolioTagMembersReq{},
		&QueryCrossAccountExposureReq{},
		&QueryPositionPnlLeadersReq{},
		&GetPositionAssetDetailReq{},
		&UpsertDigestScheduleReq{},
		&DeleteDigestScheduleReq{},
		&TriggerDigestNowReq{},
	}
	for _, request := range requests {
		t.Run(reflect.TypeOf(request).Elem().Name(), func(t *testing.T) {
			if err := validateRequest(request); err == nil {
				t.Fatal("zero request was accepted")
			}
		})
	}

	pagedRequests := []any{
		&ListTradingAccountsReq{Page: &Page{Size: 1001}},
		&ListLogicalAccountsReq{Page: &Page{Size: 1001}},
		&ListOrdersReq{
			TradingAccountId: "account-1",
			Page:             &Page{Size: 1001},
		},
		&ListFillsReq{
			TradingAccountId: "account-1",
			Page:             &Page{Size: 1001},
		},
	}
	for _, request := range pagedRequests {
		t.Run(reflect.TypeOf(request).Elem().Name()+"Page", func(t *testing.T) {
			if err := validateRequest(request); err == nil {
				t.Fatal("oversized page was accepted")
			}
		})
	}
	if err := (&ListOrdersReq{
		TradingAccountId: "account-1",
		StartTime:        20,
		EndTime:          10,
	}).Validate(); err == nil {
		t.Fatal("reversed time range was accepted")
	}
}

func TestCreateTradingAccountRequiresLiveConfig(t *testing.T) {
	base := func() *CreateTradingAccountReq {
		return &CreateTradingAccountReq{
			Name: "live", Exchange: "okx",
			Markets: []string{"swap"},
			Live:    &LiveConfig{Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_TESTNET, CredentialSecretId: "secret-1"},
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid live request rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*CreateTradingAccountReq)
	}{
		{"missing live config", func(req *CreateTradingAccountReq) { req.Live = nil }},
		{"missing credential", func(req *CreateTradingAccountReq) { req.Live.CredentialSecretId = "" }},
		{"paper environment removed", func(req *CreateTradingAccountReq) {
			req.Live.Environment = AccountEnvironment_ACCOUNT_ENVIRONMENT_UNSPECIFIED
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := base()
			tc.mutate(req)
			if err := req.Validate(); err == nil {
				t.Fatal("invalid live config was accepted")
			}
		})
	}
}

func TestManualOrderValidation(t *testing.T) {
	newMarketOrder := func() *SubmitOrderReq {
		return &SubmitOrderReq{
			ActionId:         "action-1",
			LogicalAccountId: "logical-1",
			TradingAccountId: "account-1",
			ClientOrderId:    "client-1",
			InstrumentId:     "BTCUSDT",
			OrderType:        OrderType_ORDER_TYPE_MARKET,
			FillPolicy:       FillPolicy_FILL_POLICY_UNSPECIFIED,
			Side:             OrderSide_ORDER_SIDE_BUY,
			Quantity:         "1",
			Reason:           "operator intervention",
		}
	}

	if err := newMarketOrder().Validate(); err != nil {
		t.Fatalf("valid market order rejected: %v", err)
	}
	price := "100"
	marketWithLimit := newMarketOrder()
	marketWithLimit.LimitPrice = &price
	if err := marketWithLimit.Validate(); err == nil {
		t.Fatal("market order accepted limit_price")
	}

	limit := newMarketOrder()
	limit.OrderType = OrderType_ORDER_TYPE_LIMIT
	limit.FillPolicy = FillPolicy_FILL_POLICY_GTC
	limit.LimitPrice = &price
	if err := limit.Validate(); err != nil {
		t.Fatalf("valid limit order rejected: %v", err)
	}

	for _, quantity := range []string{
		"", "0", "-1", "+1", ".5", "1.", "01", "1e3", "NaN",
		strings.Repeat("9", 257),
	} {
		t.Run("quantity "+quantity, func(t *testing.T) {
			req := newMarketOrder()
			req.Quantity = quantity
			if err := req.Validate(); err == nil {
				t.Fatalf("invalid quantity %q was accepted", quantity)
			}
		})
	}

	for _, mutate := range []func(*SubmitOrderReq){
		func(req *SubmitOrderReq) { req.OrderType = OrderType(99) },
		func(req *SubmitOrderReq) { req.FillPolicy = FillPolicy(99) },
		func(req *SubmitOrderReq) { req.Side = OrderSide(99) },
	} {
		req := newMarketOrder()
		mutate(req)
		if err := req.Validate(); err == nil {
			t.Fatal("unknown enum value was accepted")
		}
	}
}

func TestLogicalOperationValidationRequiresActionAndReason(t *testing.T) {
	if err := (&PauseLogicalAccountReq{
		LogicalAccountId: "logical-1",
		Reason:           "manual intervention",
	}).Validate(); err != nil {
		t.Fatalf("valid pause rejected: %v", err)
	}
	if err := (&FlattenLogicalAccountReq{
		ActionId:         "action-1",
		LogicalAccountId: "logical-1",
		Reason:           "close every member",
	}).Validate(); err != nil {
		t.Fatalf("valid flatten rejected: %v", err)
	}
	if err := (&FlattenLogicalAccountReq{
		ActionId:         "action-1",
		LogicalAccountId: "logical-1",
	}).Validate(); err == nil {
		t.Fatal("flatten without reason was accepted")
	}
}

func TestPortfolioPerformanceAndCashflowValidation(t *testing.T) {
	// GetPortfolioPerformanceReq: logical_account_id、tag_id、environment 三选一，时间范围不能负或反转。
	if err := (&GetPortfolioPerformanceReq{LogicalAccountId: "la-1"}).Validate(); err != nil {
		t.Fatalf("valid GetPortfolioPerformanceReq rejected: %v", err)
	}
	if err := (&GetPortfolioPerformanceReq{LogicalAccountId: "la-1", TagId: "tag-1"}).Validate(); err == nil {
		t.Fatal("both logical_account_id and tag_id accepted")
	}
	// 按环境汇总：只带 environment（可选结算币）要放行，总览页环境合计与 moox-cli trade perf --environment 走这条。
	if err := (&GetPortfolioPerformanceReq{Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER}).Validate(); err != nil {
		t.Fatalf("environment-only GetPortfolioPerformanceReq rejected: %v", err)
	}
	if err := (&GetPortfolioPerformanceReq{Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_PRODUCTION, SettlementAsset: "USDT", StartTime: 50, EndTime: 100}).Validate(); err != nil {
		t.Fatalf("environment with settlement_asset rejected: %v", err)
	}
	if err := (&GetPortfolioPerformanceReq{LogicalAccountId: "la-1", Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER}).Validate(); err == nil {
		t.Fatal("both logical_account_id and environment accepted")
	}
	if err := (&GetPortfolioPerformanceReq{Environment: AccountEnvironment(99)}).Validate(); err == nil {
		t.Fatal("unknown environment accepted")
	}
	if err := (&GetPortfolioPerformanceReq{}).Validate(); err == nil {
		t.Fatal("GetPortfolioPerformanceReq without any scope accepted")
	}
	if err := (&GetPortfolioPerformanceReq{LogicalAccountId: "la-1", StartTime: 100, EndTime: 50}).Validate(); err == nil {
		t.Fatal("reversed time range accepted")
	}
	if err := (&GetPortfolioPerformanceReq{TagId: "tag-1", StartTime: -1}).Validate(); err == nil {
		t.Fatal("negative start_time accepted")
	}

	// ListCashflowsReq: 互斥 ID、合法状态、limit 上限、时间范围。
	if err := (&ListCashflowsReq{TagId: "tag-1", Status: "CONFIRMED", Limit: 100}).Validate(); err != nil {
		t.Fatalf("valid ListCashflowsReq rejected: %v", err)
	}
	if err := (&ListCashflowsReq{LogicalAccountId: "la-1", TagId: "tag-1"}).Validate(); err == nil {
		t.Fatal("ListCashflowsReq accepted both IDs")
	}
	if err := (&ListCashflowsReq{LogicalAccountId: "la-1", Status: "BAD"}).Validate(); err == nil {
		t.Fatal("invalid status accepted")
	}
	if err := (&ListCashflowsReq{LogicalAccountId: "la-1", Limit: 1001}).Validate(); err == nil {
		t.Fatal("oversized limit accepted")
	}
	if err := (&ListCashflowsReq{LogicalAccountId: "la-1", Limit: -1}).Validate(); err == nil {
		t.Fatal("negative limit accepted")
	}

	// CreateManualCashflowReq: 带符号非零规范小数、长度与备注上限。
	if err := (&CreateManualCashflowReq{
		LogicalAccountId: "la-1", Asset: "BTC", Amount: "-0.5", Value: "-30000", OccurredAt: 1000, Note: "手工记录",
	}).Validate(); err != nil {
		t.Fatalf("valid CreateManualCashflowReq rejected: %v", err)
	}
	for _, badVal := range []string{"", "0", "-0", "0.00", "+10", "1e6", "NaN", " 10", strings.Repeat("9", 257)} {
		if err := (&CreateManualCashflowReq{LogicalAccountId: "la-1", Value: badVal}).Validate(); err == nil {
			t.Fatalf("invalid value %q accepted", badVal)
		}
	}
	if err := (&CreateManualCashflowReq{LogicalAccountId: "la-1", Value: "100", Amount: "0"}).Validate(); err == nil {
		t.Fatal("zero amount accepted")
	}
	if err := (&CreateManualCashflowReq{LogicalAccountId: "la-1", Value: "100", Asset: strings.Repeat("A", 33)}).Validate(); err == nil {
		t.Fatal("oversized asset accepted")
	}
	if err := (&CreateManualCashflowReq{LogicalAccountId: "la-1", Value: "100", Note: strings.Repeat("注", 201)}).Validate(); err == nil {
		t.Fatal("oversized note accepted")
	}
	if err := (&CreateManualCashflowReq{LogicalAccountId: "la-1", Value: "100", OccurredAt: -1}).Validate(); err == nil {
		t.Fatal("negative occurred_at accepted")
	}

	// UpdateCashflowReq: 状态/备注至少其一、非法状态和超长备注被拒。
	goodStatus := "IGNORED"
	goodNote := "人工核对"
	if err := (&UpdateCashflowReq{CashflowId: "cf-1", Status: &goodStatus, Note: &goodNote}).Validate(); err != nil {
		t.Fatalf("valid UpdateCashflowReq rejected: %v", err)
	}
	if err := (&UpdateCashflowReq{CashflowId: "cf-1"}).Validate(); err == nil {
		t.Fatal("empty UpdateCashflowReq accepted")
	}
	badStatus := "UNKNOWN"
	if err := (&UpdateCashflowReq{CashflowId: "cf-1", Status: &badStatus}).Validate(); err == nil {
		t.Fatal("invalid UpdateCashflowReq status accepted")
	}
	longNote := strings.Repeat("长", 201)
	if err := (&UpdateCashflowReq{CashflowId: "cf-1", Note: &longNote}).Validate(); err == nil {
		t.Fatal("oversized UpdateCashflowReq note accepted")
	}

	// Portfolio tag & cross-account exposure validations.
	if err := (&ListPortfolioTagsReq{}).Validate(); err != nil {
		t.Fatalf("valid ListPortfolioTagsReq rejected: %v", err)
	}
	if err := (&CreatePortfolioTagReq{Name: "趋势组", Description: "说明", Color: "#165dff", LogicalAccountIds: []string{"la-1"}}).Validate(); err != nil {
		t.Fatalf("valid CreatePortfolioTagReq rejected: %v", err)
	}
	if err := (&CreatePortfolioTagReq{Name: strings.Repeat("名", 65)}).Validate(); err == nil {
		t.Fatal("oversized tag name accepted")
	}
	if err := (&CreatePortfolioTagReq{Name: "组" + strings.Repeat(" ", 64)}).Validate(); err == nil {
		t.Fatal("whitespace-padded oversized tag name accepted")
	}
	if err := (&CreatePortfolioTagReq{Name: "组", Description: strings.Repeat("说", 201)}).Validate(); err == nil {
		t.Fatal("oversized tag description accepted")
	}
	if err := (&CreatePortfolioTagReq{Name: "组", Color: strings.Repeat("#", 33)}).Validate(); err == nil {
		t.Fatal("oversized tag color accepted")
	}
	if err := (&QueryCrossAccountExposureReq{Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER, SettlementAsset: "USDT" + strings.Repeat(" ", 30)}).Validate(); err == nil {
		t.Fatal("whitespace-padded oversized settlement_asset accepted")
	}
	if err := (&CreatePortfolioTagReq{Name: "组", LogicalAccountIds: []string{"  "}}).Validate(); err == nil {
		t.Fatal("empty logical_account_id in CreatePortfolioTagReq accepted")
	}
	if err := (&SetPortfolioTagMembersReq{TagId: "tag-1"}).Validate(); err != nil {
		t.Fatalf("clearing tag members rejected: %v", err)
	}
	if err := (&QueryCrossAccountExposureReq{Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER, SettlementAsset: "USDT"}).Validate(); err != nil {
		t.Fatalf("valid QueryCrossAccountExposureReq rejected: %v", err)
	}
	if err := (&QueryCrossAccountExposureReq{Environment: AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER, TagId: "tag-1"}).Validate(); err == nil {
		t.Fatal("both environment and tag_id accepted")
	}
	if err := (&QueryCrossAccountExposureReq{Environment: AccountEnvironment(99)}).Validate(); err == nil {
		t.Fatal("unknown environment accepted")
	}

	// PnL leaders & asset detail validations.
	if err := (&QueryPositionPnlLeadersReq{LogicalAccountId: "la-1", WindowHours: 24}).Validate(); err != nil {
		t.Fatalf("valid QueryPositionPnlLeadersReq rejected: %v", err)
	}
	if err := (&QueryPositionPnlLeadersReq{LogicalAccountId: "la-1", TagId: "tag-1"}).Validate(); err == nil {
		t.Fatal("multiple scopes accepted in QueryPositionPnlLeadersReq")
	}
	if err := (&QueryPositionPnlLeadersReq{LogicalAccountId: "la-1", WindowHours: 721}).Validate(); err == nil {
		t.Fatal("oversized window_hours accepted")
	}
	if err := (&QueryPositionPnlLeadersReq{LogicalAccountId: "la-1", WindowHours: -1}).Validate(); err == nil {
		t.Fatal("negative window_hours accepted")
	}
	if err := (&GetPositionAssetDetailReq{Asset: "BTC", TagId: "tag-1", Days: 7}).Validate(); err != nil {
		t.Fatalf("valid GetPositionAssetDetailReq rejected: %v", err)
	}
	if err := (&GetPositionAssetDetailReq{TagId: "tag-1"}).Validate(); err == nil {
		t.Fatal("empty asset accepted in GetPositionAssetDetailReq")
	}
	if err := (&GetPositionAssetDetailReq{Asset: "BTC", LogicalAccountId: "la-1", Days: 91}).Validate(); err == nil {
		t.Fatal("oversized days accepted in GetPositionAssetDetailReq")
	}
	if err := (&GetPositionAssetDetailReq{Asset: "BTC", LogicalAccountId: "la-1", Days: -1}).Validate(); err == nil {
		t.Fatal("negative days accepted in GetPositionAssetDetailReq")
	}

	// Whitespace-padded length checks & Digest schedule validations.
	if err := (&CreateManualCashflowReq{
		LogicalAccountId: "la-1",
		Value:            "100",
		Asset:            "BTC" + strings.Repeat(" ", 40),
	}).Validate(); err == nil {
		t.Fatal("whitespace-padded oversized asset accepted in CreateManualCashflowReq")
	}
	if err := (&UpsertDigestScheduleReq{
		ScopeType: "LOGICAL_ACCOUNT",
		ScopeId:   "la-1",
		Timezone:  "Asia/Shanghai",
		SendTime:  "08:00",
	}).Validate(); err != nil {
		t.Fatalf("valid UpsertDigestScheduleReq rejected: %v", err)
	}
	if err := (&UpsertDigestScheduleReq{
		ScheduleId: strings.Repeat("s", 65),
		ScopeType:  "LOGICAL_ACCOUNT",
		ScopeId:    "la-1",
	}).Validate(); err == nil {
		t.Fatal("oversized schedule_id accepted in UpsertDigestScheduleReq")
	}
	if err := (&UpsertDigestScheduleReq{
		ScopeType: "LOGICAL_ACCOUNT",
		ScopeId:   "la-1" + strings.Repeat(" ", 130),
	}).Validate(); err == nil {
		t.Fatal("whitespace-padded oversized scope_id accepted in UpsertDigestScheduleReq")
	}
	if err := (&UpsertDigestScheduleReq{
		ScopeType: "LOGICAL_ACCOUNT",
		ScopeId:   "la-1",
		Timezone:  "UTC" + strings.Repeat(" ", 70),
	}).Validate(); err == nil {
		t.Fatal("whitespace-padded oversized timezone accepted in UpsertDigestScheduleReq")
	}
	if err := (&DeleteDigestScheduleReq{ScheduleId: "sch-1"}).Validate(); err != nil {
		t.Fatalf("valid DeleteDigestScheduleReq rejected: %v", err)
	}
	if err := (&TriggerDigestNowReq{ScheduleId: "sch-1"}).Validate(); err != nil {
		t.Fatalf("valid TriggerDigestNowReq rejected: %v", err)
	}
}

func validateRequest(request any) error {
	validator, ok := request.(interface{ Validate() error })
	if !ok {
		return nil
	}
	return validator.Validate()
}

func findMethod(name protoreflect.Name) protoreflect.MethodDescriptor {
	services := File_trade_service_proto.Services()
	for i := 0; i < services.Len(); i++ {
		if method := services.Get(i).Methods().ByName(name); method != nil {
			return method
		}
	}
	return nil
}
