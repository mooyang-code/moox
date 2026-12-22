package rpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	delistapp "github.com/mooyang-code/moox/modules/trade/internal/application/delist"
	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	positionapp "github.com/mooyang-code/moox/modules/trade/internal/application/position"
	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/runtime"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

func retInfo(code tradepb.ErrorCode, message string) *tradepb.RetInfo {
	return &tradepb.RetInfo{Code: code, Msg: message}
}

func success() *tradepb.RetInfo {
	return retInfo(tradepb.ErrorCode_SUCCESS, "")
}

// optionalInt 把 proto 的 optional int32 换成 *int：没传是 nil，传了 0 是指向 0 的指针。
func optionalInt(value *int32) *int {
	if value == nil {
		return nil
	}
	converted := int(*value)
	return &converted
}

func int32Pointer(value int) *int32 {
	converted := int32(value)
	return &converted
}

// internalErrorMessage 是兜底分支对外的固定文案：原始错误可能带 SQL、路径、交易所原文，只写日志，不回给前端。
const internalErrorMessage = "交易服务内部错误，请查看日志"

// sqliteConstraintText 出现在 SQLite 约束报错里（“constraint failed: UNIQUE constraint failed: 表.列”）。
const sqliteConstraintText = "constraint failed"

// uniqueConflictMessage 是撞上唯一约束时对外的固定文案（例如重复提交同一个操作、同一条记录刚被别处写入）。
const uniqueConflictMessage = "保存的数据和已有记录冲突（重复提交或刚被别处修改），刷新后再试"

func errorInfo(err error) *tradepb.RetInfo {
	if err == nil {
		return success()
	}
	code := tradepb.ErrorCode_INNER_ERR
	switch {
	case errors.Is(err, operatorapp.ErrInvalidActionResult),
		errors.Is(err, accountapp.ErrInspectionUnavailable),
		errors.Is(err, performanceapp.ErrServiceConfig),
		errors.Is(err, performanceapp.ErrBTCPricesUnavailable),
		errors.Is(err, portfolioapp.ErrServiceConfig),
		errors.Is(err, portfolioapp.ErrPublicKlineUnavailable),
		errors.Is(err, digestapp.ErrServiceConfig),
		errors.Is(err, digestapp.ErrNoDigestChannels),
		errors.Is(err, digestapp.ErrDigestDeliveryFailed),
		errors.Is(err, store.ErrFundSettingsUnreadable),
		errors.Is(err, riskapp.ErrSettingsUnreadable),
		errors.Is(err, cashflowapp.ErrServiceConfig),
		errors.Is(err, errServiceUnavailable),
		// 从库里还原的操作失败（撤单、人工单重放）：文案是当时落库的原因。
		errors.Is(err, operatorapp.ErrRecordedFailure):
		code = tradepb.ErrorCode_INNER_ERR
	case errors.Is(err, runtime.ErrSessionConfig):
		// 会话还没建起来：请求没有发到交易所，稍后重试即可；前端据此等几秒重试。
		code = tradepb.ErrorCode_TRADE_SESSION_NOT_READY
	case errors.Is(err, logicalapp.ErrAdoptionRequired):
		// 账户上已有持仓或挂单：前端据此提示勾选“接管已有持仓”再提交。
		code = tradepb.ErrorCode_TRADE_ADOPTION_REQUIRED
	case errors.Is(err, errSpaceRequired):
		code = tradepb.ErrorCode_NO_PERMISSION
	case errors.Is(err, gorm.ErrRecordNotFound),
		errors.Is(err, accountapp.ErrAccountNotFound):
		code = tradepb.ErrorCode_NOT_FOUND
	case errors.Is(err, store.ErrConflict),
		errors.Is(err, accountapp.ErrAccountConflict),
		errors.Is(err, operatorapp.ErrLogicalAccountBusy),
		errors.Is(err, orderapp.ErrIdempotencyConflict),
		errors.Is(err, accountapp.ErrLiveTradingDisabled),
		errors.Is(err, operatorapp.ErrCancelUnconfirmed),
		errors.Is(err, orderapp.ErrExternalConflict),
		errors.Is(err, orderapp.ErrAutomationPaused),
		errors.Is(err, orderapp.ErrRiskRestricted),
		errors.Is(err, operatorapp.ErrExposureLimit),
		errors.Is(err, riskapp.ErrReleaseRejected),
		errors.Is(err, orderapp.ErrAccountNotReady),
		errors.Is(err, equityapp.ErrMemberValuationFailed),
		errors.Is(err, tradingaccount.ErrAccountNotExecutable),
		errors.Is(err, orderapp.ErrInstrumentHalted):
		code = tradepb.ErrorCode_CONFLICT
		if strings.Contains(err.Error(), sqliteConstraintText) {
			// 撞上唯一约束：原文是 SQLite 的约束说明（表名、列名），只写日志，对外回固定文案。
			log.Warnf("交易服务写入冲突：%v", err)
			return retInfo(code, uniqueConflictMessage)
		}
	case errors.Is(err, store.ErrNameTaken),
		errors.Is(err, store.ErrPortfolioTagNameTaken),
		errors.Is(err, store.ErrPortfolioTagInhomogeneous),
		errors.Is(err, logicalapp.ErrMemberNotSynced),
		errors.Is(err, errInstrumentNotInAccount),
		errors.Is(err, store.ErrInvalidRecord),
		errors.Is(err, store.ErrInvalidLogicalAccount),
		errors.Is(err, store.ErrAutomationState),
		errors.Is(err, store.ErrInvalidOperatorAction),
		errors.Is(err, operatorapp.ErrInvalidCommand),
		errors.Is(err, orderapp.ErrCrossZero),
		errors.Is(err, tradingaccount.ErrInvalidAccount),
		errors.Is(err, accountapp.ErrPaperAccountImmutable),
		errors.Is(err, accountapp.ErrOrderRetentionPaperOnly),
		errors.Is(err, accountapp.ErrInvalidOrderRetention),
		errors.Is(err, orderapp.ErrPriceLimit),
		errors.Is(err, logicalapp.ErrMemberHasExposure),
		errors.Is(err, logicalapp.ErrRemovalHasExposure),
		errors.Is(err, store.ErrMemberElsewhere),
		errors.Is(err, accountapp.ErrAccountInLogicalAccount),
		errors.Is(err, operatorapp.ErrNotInLogicalAccount),
		errors.Is(err, delistapp.ErrInvalidRequest),
		errors.Is(err, delistapp.ErrNoMemberOfExchange),
		errors.Is(err, errLedgerUnsupported),
		errors.Is(err, errLedgerUnavailable),
		errors.Is(err, logicalapp.ErrNotReady),
		errors.Is(err, accountapp.ErrInvalidCredential),
		errors.Is(err, accountapp.ErrInspectionBlocked),
		errors.Is(err, accountapp.ErrReadOnlyCredential),
		errors.Is(err, orderdomain.ErrInvalidOrder),
		errors.Is(err, orderdomain.ErrInvalidSpec),
		errors.Is(err, orderapp.ErrAccountOwnership),
		errors.Is(err, orderapp.ErrInstrumentDisabled),
		errors.Is(err, orderapp.ErrQuantityRule),
		errors.Is(err, orderapp.ErrNotionalLimit),
		errors.Is(err, orderapp.ErrInsufficientFunds),
		errors.Is(err, orderapp.ErrLeverageLimit),
		errors.Is(err, orderapp.ErrReduceOnly):
		code = tradepb.ErrorCode_INVALID_PARAM
	default:
		log.Errorf("交易服务内部错误：%v", err)
		// 交易所错误回类别、HTTP 状态和错误码（不带交易所原文），暂时性错误才看得出原因。
		var typed *exchange.Error
		if errors.As(err, &typed) {
			return retInfo(code, exchange.FailureSummary(err))
		}
		return retInfo(code, internalErrorMessage)
	}
	return retInfo(code, userFacingMessage(err))
}

// userFacingMessage 是回给调用方的错误文案：沿 fmt.Errorf 的 %w 包装链逐层判断，某一层自己写的文字（如“%w: 原因”里的
// 原因）整层没有汉字、又是带空格的英文句子时去掉这一层的文字（标的代码、ID 这类标识保留），原文写日志；例如冲突包着的 stale order version 不再显示到页面上。
// 一层之内不再切分；被包装的错误本身（交易所错误、自定义错误类型等）原样保留，不丢交易所原文。
// 整条结果一个汉字都没有的（不是 Trade 自己的错误）原样返回，不吞掉唯一的线索。
func userFacingMessage(err error) string {
	raw := err.Error()
	text, dropped := userFacingLayers(err)
	if !dropped || !containsHan(text) {
		return raw
	}
	log.Infof("交易服务返回的错误去掉了英文内部原因，原文：%s", raw)
	return text
}

// userFacingLayers 渲染一层错误；dropped 表示这一层或更里面的层去掉了英文文字。
func userFacingLayers(err error) (string, bool) {
	if !isStdWrapper(err) {
		return err.Error(), false
	}
	var children []error
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children = multi.Unwrap()
	} else if child := errors.Unwrap(err); child != nil {
		children = []error{child}
	}
	msg := err.Error()
	if fmt.Sprintf("%T", err) == "*errors.joinError" {
		parts := make([]string, 0, len(children))
		dropped := false
		for _, child := range children {
			text, childDropped := userFacingLayers(child)
			parts, dropped = append(parts, text), dropped || childDropped
		}
		return strings.Join(parts, "\n"), dropped
	}
	// 按顺序在消息里找出每个被包装错误的位置，其余部分是这一层自己写的文字。
	var own strings.Builder
	rendered := make([]string, 0, len(children))
	var withChildren strings.Builder
	dropped := false
	cursor := 0
	for _, child := range children {
		childText := child.Error()
		at := strings.Index(msg[cursor:], childText)
		if at < 0 {
			return msg, false
		}
		own.WriteString(msg[cursor : cursor+at])
		text, childDropped := userFacingLayers(child)
		dropped = dropped || childDropped
		withChildren.WriteString(msg[cursor : cursor+at])
		withChildren.WriteString(text)
		rendered = append(rendered, text)
		cursor += at + len(childText)
	}
	own.WriteString(msg[cursor:])
	withChildren.WriteString(msg[cursor:])
	ownText := strings.Trim(own.String(), " :：;；,，\n")
	// 只去掉英文句子（带空格、没有汉字）：标的代码、账户 ID 这类不带空格的标识照样保留。
	if ownText == "" || containsHan(ownText) || !strings.Contains(ownText, " ") {
		return withChildren.String(), dropped
	}
	return strings.Join(rendered, ": "), true
}

// isStdWrapper 报告错误是不是 fmt.Errorf 或 errors.Join 生成的包装：只有这两种按层拆，其余错误类型原样渲染。
func isStdWrapper(err error) bool {
	switch fmt.Sprintf("%T", err) {
	case "*fmt.wrapError", "*fmt.wrapErrors", "*errors.joinError":
		return true
	}
	return false
}

func containsHan(value string) bool {
	for _, r := range value {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

type pageSpec struct {
	number int
	size   int
	offset int
}

func pageFromPB(value *tradepb.Page) pageSpec {
	number, size := 1, 50
	if value != nil {
		if value.GetPage() > 0 {
			number = int(value.GetPage())
		}
		if value.GetSize() > 0 {
			size = int(value.GetSize())
		}
	}
	if size > 1000 {
		size = 1000
	}
	return pageSpec{number: number, size: size, offset: (number - 1) * size}
}

func pageResult(page pageSpec, total int64) *tradepb.PageResult {
	return &tradepb.PageResult{
		Page: uint32(page.number), Size: uint32(page.size), Total: uint32(total),
		HasMore: int64(page.offset+page.size) < total,
	}
}

// 交易所与市场类型在接口上就是 Trade 内部的小写取值，不再转换；市场集合只换元素类型（反方向见 console.go 的 marketTypes）。
func marketStrings[T ~string](values []T) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = string(value)
	}
	return result
}

func executionModeFromPB(value tradepb.ExecutionMode) exchange.ExecutionMode {
	switch value {
	case tradepb.ExecutionMode_EXECUTION_MODE_PAPER:
		return exchange.ExecutionModePaper
	case tradepb.ExecutionMode_EXECUTION_MODE_LIVE:
		return exchange.ExecutionModeLive
	default:
		return exchange.ExecutionModeUnspecified
	}
}

func executionModeToPB(value string) tradepb.ExecutionMode {
	switch exchange.ExecutionMode(value) {
	case exchange.ExecutionModePaper:
		return tradepb.ExecutionMode_EXECUTION_MODE_PAPER
	case exchange.ExecutionModeLive:
		return tradepb.ExecutionMode_EXECUTION_MODE_LIVE
	default:
		return tradepb.ExecutionMode_EXECUTION_MODE_UNSPECIFIED
	}
}

func environmentFromPB(value tradepb.AccountEnvironment) exchange.AccountEnvironment {
	switch value {
	case tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER:
		return exchange.AccountEnvironmentPaper
	case tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_TESTNET:
		return exchange.AccountEnvironmentTestnet
	case tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PRODUCTION:
		return exchange.AccountEnvironmentProduction
	default:
		return exchange.AccountEnvironmentUnspecified
	}
}

func environmentToPB(value string) tradepb.AccountEnvironment {
	switch exchange.AccountEnvironment(value) {
	case exchange.AccountEnvironmentPaper:
		return tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER
	case exchange.AccountEnvironmentTestnet:
		return tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_TESTNET
	case exchange.AccountEnvironmentProduction:
		return tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PRODUCTION
	default:
		return tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_UNSPECIFIED
	}
}

func orderTypeFromPB(value tradepb.OrderType) exchange.OrderType {
	switch value {
	case tradepb.OrderType_ORDER_TYPE_MARKET:
		return exchange.OrderTypeMarket
	case tradepb.OrderType_ORDER_TYPE_LIMIT:
		return exchange.OrderTypeLimit
	default:
		return exchange.OrderTypeUnspecified
	}
}

func orderTypeToPB(value string) tradepb.OrderType {
	switch exchange.OrderType(value) {
	case exchange.OrderTypeMarket:
		return tradepb.OrderType_ORDER_TYPE_MARKET
	case exchange.OrderTypeLimit:
		return tradepb.OrderType_ORDER_TYPE_LIMIT
	default:
		return tradepb.OrderType_ORDER_TYPE_UNSPECIFIED
	}
}

func fillPolicyFromPB(value tradepb.FillPolicy) exchange.FillPolicy {
	switch value {
	case tradepb.FillPolicy_FILL_POLICY_GTC:
		return exchange.FillPolicyGTC
	case tradepb.FillPolicy_FILL_POLICY_IOC:
		return exchange.FillPolicyIOC
	case tradepb.FillPolicy_FILL_POLICY_FOK:
		return exchange.FillPolicyFOK
	default:
		return exchange.FillPolicyUnspecified
	}
}

func fillPolicyToPB(value string) tradepb.FillPolicy {
	switch exchange.FillPolicy(value) {
	case exchange.FillPolicyGTC:
		return tradepb.FillPolicy_FILL_POLICY_GTC
	case exchange.FillPolicyIOC:
		return tradepb.FillPolicy_FILL_POLICY_IOC
	case exchange.FillPolicyFOK:
		return tradepb.FillPolicy_FILL_POLICY_FOK
	default:
		return tradepb.FillPolicy_FILL_POLICY_UNSPECIFIED
	}
}

func sideFromPB(value tradepb.OrderSide) exchange.Side {
	switch value {
	case tradepb.OrderSide_ORDER_SIDE_BUY:
		return exchange.SideBuy
	case tradepb.OrderSide_ORDER_SIDE_SELL:
		return exchange.SideSell
	default:
		return exchange.SideUnspecified
	}
}

func sideToPB(value string) tradepb.OrderSide {
	switch exchange.Side(value) {
	case exchange.SideBuy:
		return tradepb.OrderSide_ORDER_SIDE_BUY
	case exchange.SideSell:
		return tradepb.OrderSide_ORDER_SIDE_SELL
	default:
		return tradepb.OrderSide_ORDER_SIDE_UNSPECIFIED
	}
}

func storedInspectionToPB(raw string) *tradepb.ExchangeInspection {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	parsed, err := exchange.ParseInspection(trimmed)
	if err != nil {
		return nil
	}
	return inspectionToPB(parsed)
}

func accountToPB(value store.TradingAccountRecord) *tradepb.TradingAccount {
	if value.TradingAccountID == "" {
		return nil
	}
	balances := make([]*tradepb.AssetBalance, 0, len(value.Snapshot.Balances))
	for _, balance := range value.Snapshot.Balances {
		balances = append(balances, &tradepb.AssetBalance{
			Asset: balance.Asset, Available: balance.Available,
			Locked: balance.Locked, Total: balance.Total,
			Wallet: balance.Wallet, Borrowed: balance.Borrowed,
		})
	}
	account := &tradepb.TradingAccount{
		TradingAccountId: value.TradingAccountID, SpaceId: value.SpaceID,
		Name: value.Name, Exchange: value.Exchange,
		Markets:         marketStrings(value.Markets),
		AccountMode:     value.AccountMode,
		Inspection:      storedInspectionToPB(value.InspectionJSON),
		ExecutionMode:   executionModeToPB(value.ExecutionMode),
		SettlementAsset: value.SettlementAsset, MarginMode: value.MarginMode,
		Status: value.Status, Ready: value.Ready,
		LeverageSettings: mapCopy(value.LeverageSettings),
		Snapshot: &tradepb.TradingAccountSnapshot{
			Balances: balances, Equity: value.Snapshot.Equity,
			AvailableFunds:    value.Snapshot.AvailableFunds,
			UsedMargin:        value.Snapshot.UsedMargin,
			MaintenanceMargin: value.Snapshot.MaintenanceMargin,
			UnrealizedPnl:     value.Snapshot.UnrealizedPnL,
			ExchangeEquity:    value.Snapshot.ExchangeEquity,
			ExchangeUpdatedAt: value.Snapshot.ExchangeUpdatedAt,
		},
		LastSyncAt: value.LastSyncAt, LastReadyAt: value.LastReadyAt,
		LastError: value.LastError, CreatedAt: unixMilli(value.CreatedAt),
		UpdatedAt: unixMilli(value.UpdatedAt),
	}
	if value.ExecutionMode == string(exchange.ExecutionModePaper) {
		config := value.PaperConfig
		if config == nil {
			config = &store.PaperAccountConfigRecord{}
		}
		account.ExecutionConfig = &tradepb.TradingAccount_Paper{Paper: &tradepb.PaperConfig{
			InitialBalance: config.InitialBalance, MakerFeeRate: config.MakerFeeRate,
			TakerFeeRate: config.TakerFeeRate, SlippageBps: config.SlippageBPS,
			OrderRetentionDays: int32Pointer(config.OrderRetentionDays),
		}}
	} else {
		account.ExecutionConfig = &tradepb.TradingAccount_Live{Live: &tradepb.LiveConfig{
			Environment: environmentToPB(value.Environment), CredentialSecretId: value.CredentialSecretID,
		}}
	}
	return account
}

func logicalAccountToPB(
	value store.LogicalAccountRecord,
	members []store.LogicalAccountMemberRecord,
	markets []string,
	readiness logicalapp.Readiness,
) *tradepb.LogicalAccount {
	if value.LogicalAccountID == "" {
		return nil
	}
	pbMembers := make([]*tradepb.LogicalAccountMember, 0, len(members))
	for _, member := range members {
		pbMembers = append(pbMembers, &tradepb.LogicalAccountMember{
			TradingAccountId: member.TradingAccountID,
			Enabled:          member.Enabled,
			Priority:         int32(member.Priority),
		})
	}
	orderSettings, orderSettingsError := orderSettingsToPB(value.OrderSettingsJSON)
	fundSettings, fundSettingsError := fundSettingsToPB(value.FundSettingsJSON)
	return &tradepb.LogicalAccount{
		LogicalAccountId:        value.LogicalAccountID,
		SpaceId:                 value.SpaceID,
		Name:                    value.Name,
		Environment:             environmentToPB(value.Environment),
		ExecutionMode:           executionModeToPB(value.ExecutionMode()),
		ControlMode:             controlModeToPB(value.ControlMode),
		Markets:                 marketStrings(markets),
		SettlementAsset:         value.SettlementAsset,
		AutomationState:         value.AutomationState(),
		PauseReason:             value.PauseReason,
		Members:                 pbMembers,
		Ready:                   readiness.Ready,
		ReadinessReasons:        append([]string(nil), readiness.Reasons...),
		MarginMonitorApplicable: readiness.MarginMonitorApplicable,
		CreatedAt:               unixMilli(value.CreatedAt),
		UpdatedAt:               unixMilli(value.UpdatedAt),
		OrderSettings:           orderSettings, OrderSettingsError: orderSettingsError,
		FundSettings: fundSettings, FundSettingsError: fundSettingsError,
	}
}

func orderToPB(value store.OrderRecord) *tradepb.Order {
	if value.OrderID == "" {
		return nil
	}
	return &tradepb.Order{
		OrderId: value.OrderID, TradingAccountId: value.TradingAccountID,
		ClientOrderId: value.ClientOrderID, ExchangeOrderId: value.ExchangeOrderID,
		Exchange: value.Exchange, MarketType: value.MarketType,
		InstrumentId: value.InstrumentID, ExchangeSymbol: value.ExchangeSymbol,
		OrderType:  orderTypeToPB(value.OrderType),
		FillPolicy: fillPolicyToPB(value.TimeInForce), Side: sideToPB(value.Side),
		Quantity:   value.Quantity,
		LimitPrice: value.LimitPrice, ReferencePrice: value.ReferencePrice,
		ReferencePriceAt:   value.ReferencePriceAt,
		ReducePositionOnly: value.ReduceOnly,
		OwnerType:          value.OwnerType, OwnerId: value.OwnerID,
		LogicalAccountId: value.LogicalAccountID, InstanceId: value.InstanceID,
		State: value.State, Attempt: int32(value.Attempt), FilledQuantity: value.FilledQuantity,
		AveragePrice: value.AveragePrice, ReservedAsset: value.ReservedAsset,
		ReservedQuantity:          value.ReservedQuantity,
		RemainingReservedQuantity: value.RemainingReservedQuantity,
		RejectCode:                value.RejectCode,
		RejectReason:              value.RejectReason, Version: value.Version,
		SubmittedAt: value.SubmittedAt, FinishedAt: value.FinishedAt,
		CreatedAt: unixMilli(value.CreatedAt), UpdatedAt: unixMilli(value.UpdatedAt),
	}
}

func fillToPB(value store.FillRecord) *tradepb.Fill {
	return &tradepb.Fill{
		FillId: value.FillID, ExchangeTradeId: value.ExchangeTradeID,
		OrderId: value.OrderID, ExchangeOrderId: value.ExchangeOrderID,
		TradingAccountId: value.TradingAccountID,
		Exchange:         value.Exchange, MarketType: value.MarketType,
		InstrumentId: value.InstrumentID, ExchangeSymbol: value.ExchangeSymbol, Side: sideToPB(value.Side),
		Price: value.Price, Quantity: value.Quantity, Fee: value.Fee,
		FeeAsset: value.FeeAsset, SettlementAsset: value.SettlementAsset,
		RealizedPnl: value.RealizedPnL, Role: value.Role,
		TradedAt: value.TradedAt, CreatedAt: unixMilli(value.CreatedAt),
	}
}

func positionToPB(value positionapp.Position) *tradepb.Position {
	item := &tradepb.Position{
		MarketType:        value.MarketType,
		TradingAccountId:  value.TradingAccountID,
		InstrumentId:      value.InstrumentID,
		ExchangeSymbol:    value.ExchangeSymbol,
		Asset:             value.Asset,
		SignedQuantity:    value.SignedQuantity,
		EntryPrice:        value.EntryPrice,
		MarkPrice:         value.MarkPrice,
		MarketValue:       value.MarketValue,
		Leverage:          value.Leverage,
		MarginMode:        value.MarginMode,
		UsedMargin:        value.UsedMargin,
		LiquidationPrice:  value.LiquidationPrice,
		RealizedPnl:       value.RealizedPnL,
		Sellable:          value.Sellable,
		ExchangeUpdatedAt: value.ExchangeUpdatedAt,
		UpdatedAt:         value.UpdatedAt,
	}
	if value.UnrealizedPnL != nil {
		pnl := *value.UnrealizedPnL
		item.UnrealizedPnl = &pnl
	}
	return item
}

func logicalAccountTargetToPB(
	value store.LogicalAccountTargetRecord,
) *tradepb.LogicalAccountTarget {
	if value.LogicalAccountID == "" {
		return nil
	}
	targets := make([]*tradepb.InstrumentQuantity, 0, len(value.Targets))
	for _, target := range value.Targets {
		targets = append(targets, &tradepb.InstrumentQuantity{
			InstrumentId: target.InstrumentID,
			Quantity:     target.Quantity,
			Hold:         target.Hold,
		})
	}
	blocked := make([]*tradepb.BlockedTarget, 0, len(value.BlockedTargets))
	for _, target := range value.BlockedTargets {
		blocked = append(blocked, &tradepb.BlockedTarget{
			InstrumentId: target.InstrumentID,
			Quantity:     target.Quantity,
			Reason:       target.Reason,
			ReasonCode:   target.ReasonCode,
			Deferred:     target.Deferred,
		})
	}
	return &tradepb.LogicalAccountTarget{
		TargetId: value.TargetID, LogicalAccountId: value.LogicalAccountID,
		InstanceId: value.InstanceID, SessionId: value.SessionID, StrategyId: value.StrategyID,
		BarEndTime: value.BarEndTime, ValidUntil: value.ValidUntil,
		Targets: targets, Status: value.Status, BlockedTargets: blocked,
		LastError: value.LastError, AcceptedAt: value.AcceptedAt,
		UpdatedAt: unixMilli(value.UpdatedAt),
	}
}

type storedOperatorActionResult struct {
	OrderID             string                             `json:"order_id"`
	Unblocked           bool                               `json:"unblocked"`
	Accounts            []operatorapp.FlattenAccountResult `json:"accounts"`
	ManualCheckOrderIDs []string                           `json:"manual_check_child_order_ids"`
}

func remainingPositionsToPB(items []operatorapp.RemainingPosition) []*tradepb.OperatorRemainingPosition {
	if len(items) == 0 {
		return nil
	}
	out := make([]*tradepb.OperatorRemainingPosition, 0, len(items))
	for _, item := range items {
		out = append(out, &tradepb.OperatorRemainingPosition{
			InstrumentId: item.InstrumentID,
			Asset:        item.Asset,
			Quantity:     item.Quantity,
			Reason:       item.Reason,
		})
	}
	return out
}

func operatorActionResultToPB(value store.OperatorActionRecord) *tradepb.OperatorActionResult {
	if value.ResultJSON == nil {
		return nil
	}
	raw := strings.TrimSpace(*value.ResultJSON)
	if raw == "" || raw == "{}" {
		return nil
	}
	var stored storedOperatorActionResult
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil
	}
	if stored.OrderID == "" && !stored.Unblocked && len(stored.Accounts) == 0 && len(stored.ManualCheckOrderIDs) == 0 {
		return nil
	}
	result := &tradepb.OperatorActionResult{
		OrderId:             stored.OrderID,
		Unblocked:           stored.Unblocked,
		ManualCheckOrderIds: append([]string(nil), stored.ManualCheckOrderIDs...),
	}
	if len(stored.Accounts) > 0 {
		result.AccountStatuses = make([]*tradepb.OperatorActionAccountStatus, 0, len(stored.Accounts))
		for _, account := range stored.Accounts {
			remaining := remainingPositionsToPB(account.Remaining)
			result.AccountStatuses = append(result.AccountStatuses, &tradepb.OperatorActionAccountStatus{
				TradingAccountId:   account.TradingAccountID,
				Status:             account.Status,
				ChildOrderIds:      append([]string(nil), account.ChildOrderIDs...),
				RemainingPositions: remaining,
				DustPositions:      remainingPositionsToPB(account.Dust),
				Error:              account.Error,
			})
			result.RemainingPositions = append(result.RemainingPositions, remaining...)
		}
	}
	return result
}

func operatorActionToPB(value store.OperatorActionRecord) *tradepb.OperatorAction {
	if value.ActionID == "" {
		return nil
	}
	return &tradepb.OperatorAction{
		ActionId: value.ActionID, LogicalAccountId: value.LogicalAccountID,
		ActionType: value.ActionType, Reason: value.Reason, Status: value.Status,
		Result: operatorActionResultToPB(value), LastError: value.LastError,
		CreatedAt: unixMilli(value.CreatedAt), UpdatedAt: unixMilli(value.UpdatedAt),
	}
}

func unixMilli(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixMilli()
}

func mapCopy(values map[string]string) map[string]string {
	copied := make(map[string]string, len(values))
	for key, value := range values {
		copied[key] = value
	}
	return copied
}

func normalized(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}
