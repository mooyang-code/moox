package tradepb

import (
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
)

const (
	maxDecimalLength = 256
	maxPageSize      = 1000
)

var (
	canonicalUnsignedDecimalPattern = regexp.MustCompile(
		`^(0|[1-9][0-9]*)(\.[0-9]+)?$`,
	)
	canonicalSignedDecimalPattern = regexp.MustCompile(
		`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`,
	)
	settlementAssetPattern = regexp.MustCompile(
		`^[A-Za-z0-9._-]{1,32}$`,
	)
)

func (r *CreateTradingAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if !validExchange(r.Exchange) || !validMarkets(r.Markets) {
		return fmt.Errorf("exchange and markets are required")
	}
	if (r.Live == nil) == (r.Paper == nil) {
		return fmt.Errorf("exactly one of live or paper config is required")
	}
	if r.Live != nil {
		if !validLiveEnvironment(r.Live.GetEnvironment()) ||
			strings.TrimSpace(r.Live.GetCredentialSecretId()) == "" {
			return fmt.Errorf("live environment and credential_secret_id are required")
		}
		return optionalSettlementAsset(r.SettlementAsset)
	}
	if strings.TrimSpace(r.SettlementAsset) == "" {
		return fmt.Errorf("settlement_asset is required for paper account")
	}
	if len([]rune(r.SettlementAsset)) > maxCashflowAssetLen || !settlementAssetPattern.MatchString(strings.TrimSpace(r.SettlementAsset)) {
		return fmt.Errorf("settlement_asset is invalid")
	}
	if !isCanonicalPositiveDecimal(r.Paper.InitialBalance) ||
		!isOptionalCanonicalUnsignedDecimal(r.Paper.MakerFeeRate) ||
		!isOptionalCanonicalUnsignedDecimal(r.Paper.TakerFeeRate) ||
		!isOptionalCanonicalUnsignedDecimal(r.Paper.SlippageBps) {
		return fmt.Errorf("paper configuration decimals are invalid")
	}
	return nil
}

func (r *UpdateTradingAccountReq) Validate() error {
	if err := requireID(r != nil, value(func() string {
		if r == nil {
			return ""
		}
		return r.TradingAccountId
	}), "trading_account_id"); err != nil {
		return err
	}
	return optionalSettlementAsset(r.SettlementAsset)
}

func (r *GetTradingAccountReq) Validate() error {
	return requireID(r != nil, value(func() string {
		if r == nil {
			return ""
		}
		return r.TradingAccountId
	}), "trading_account_id")
}

func (r *ListTradingAccountsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if r.Exchange != "" && !validExchange(r.Exchange) {
		return fmt.Errorf("invalid exchange")
	}
	if !validOptionalMarketType(r.MarketType) {
		return fmt.Errorf("invalid market_type")
	}
	if r.ExecutionMode != nil && !validExecutionMode(r.GetExecutionMode()) {
		return fmt.Errorf("invalid execution_mode")
	}
	return validatePage(r.Page)
}

func (r *SetLeverageReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.TradingAccountId) == "" ||
		strings.TrimSpace(r.InstrumentId) == "" {
		return fmt.Errorf("trading_account_id and instrument_id are required")
	}
	if !isCanonicalPositiveDecimal(r.Leverage) {
		return fmt.Errorf("leverage must be a canonical positive decimal")
	}
	return nil
}

func (r *SyncTradingAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TradingAccountId) == "" {
		return fmt.Errorf("trading_account_id is required")
	}
	return nil
}

func (r *InspectExchangeCredentialReq) Validate() error {
	if r == nil || !validExchange(r.Exchange) ||
		(r.Environment != AccountEnvironment_ACCOUNT_ENVIRONMENT_TESTNET &&
			r.Environment != AccountEnvironment_ACCOUNT_ENVIRONMENT_PRODUCTION) ||
		strings.TrimSpace(r.CredentialSecretId) == "" {
		return fmt.Errorf("exchange, environment and credential_secret_id are required")
	}
	// 市场可以不填（预览），填了就必须合法且不重复。
	if len(r.Markets) != 0 && !validMarkets(r.Markets) {
		return fmt.Errorf("markets are invalid")
	}
	return nil
}

func (r *ResolveWalletTransferReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TransferId) == "" {
		return fmt.Errorf("transfer_id is required")
	}
	if r.Result != "COMPLETED" && r.Result != "FAILED" {
		return fmt.Errorf("result must be COMPLETED or FAILED")
	}
	if len([]rune(r.Note)) > 200 {
		return fmt.Errorf("note is too long")
	}
	return nil
}

func (r *ReinspectTradingAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TradingAccountId) == "" {
		return fmt.Errorf("trading_account_id is required")
	}
	return nil
}

func (r *GetInstrumentQuoteReq) Validate() error {
	if err := requireID(r != nil, r.GetTradingAccountId(), "trading_account_id"); err != nil {
		return err
	}
	return requireID(true, r.GetInstrumentId(), "instrument_id")
}

func (r *ListTradableInstrumentsReq) Validate() error {
	return requireID(r != nil, value(func() string {
		if r == nil {
			return ""
		}
		return r.TradingAccountId
	}), "trading_account_id")
}

func (r *GetExecutionCapabilitiesReq) Validate() error {
	return requireID(r != nil, value(func() string {
		if r == nil {
			return ""
		}
		return r.TradingAccountId
	}), "trading_account_id")
}

func (r *CreateLogicalAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.Name) == "" ||
		!validLogicalEnvironment(r.Environment) ||
		strings.TrimSpace(r.SettlementAsset) == "" {
		return fmt.Errorf(
			"name, environment and settlement_asset are required",
		)
	}
	if len([]rune(r.SettlementAsset)) > maxCashflowAssetLen || !settlementAssetPattern.MatchString(strings.TrimSpace(r.SettlementAsset)) {
		return fmt.Errorf("settlement_asset is invalid")
	}
	if !validCreationControlMode(r.ControlMode) {
		return fmt.Errorf("control_mode is invalid")
	}
	return nil
}

// validMarkets 要求市场集合非空、每项合法且不重复；顺序和 equity 不能与现货、合约混合由服务端规范化时校验。
func validMarkets(markets []string) bool {
	if len(markets) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(markets))
	for _, market := range markets {
		if !validMarketType(market) {
			return false
		}
		if _, duplicate := seen[market]; duplicate {
			return false
		}
		seen[market] = struct{}{}
	}
	return true
}

func validCreationControlMode(mode ControlMode) bool {
	return mode == ControlMode_CONTROL_MODE_UNSPECIFIED || mode == ControlMode_CONTROL_MODE_STRATEGY || mode == ControlMode_CONTROL_MODE_MANUAL
}

func (r *GetLogicalAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	return nil
}

func (r *ListLogicalAccountsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return validatePage(r.Page)
}

func (r *UpdateLogicalAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" ||
		strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("logical_account_id and name are required")
	}
	return nil
}

func (r *UpdateLogicalAccountOrderSettingsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" || r.Settings == nil {
		return fmt.Errorf("logical_account_id and settings are required")
	}
	return nil
}

func (r *UpdateLogicalAccountFundSettingsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" || r.Settings == nil {
		return fmt.Errorf("logical_account_id and settings are required")
	}
	return nil
}

func (r *AddLogicalAccountMemberReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.LogicalAccountId) == "" ||
		strings.TrimSpace(r.TradingAccountId) == "" {
		return fmt.Errorf(
			"logical_account_id and trading_account_id are required",
		)
	}
	return nil
}

func (r *RemoveLogicalAccountMemberReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.LogicalAccountId) == "" ||
		strings.TrimSpace(r.TradingAccountId) == "" {
		return fmt.Errorf(
			"logical_account_id and trading_account_id are required",
		)
	}
	return nil
}

func (r *CloseTargetSessionReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" || strings.TrimSpace(r.InstanceId) == "" || strings.TrimSpace(r.SessionId) == "" || r.SessionStartedAt <= 0 {
		return fmt.Errorf("logical_account_id, instance_id, session_id and a positive session_started_at are required")
	}
	return nil
}

func (r *PauseLogicalAccountReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.LogicalAccountId) == "" ||
		strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("logical_account_id and reason are required")
	}
	return nil
}

func (r *ResumeLogicalAccountReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	return validateRiskEventIDs(r.RiskEventIds)
}

func (r *FlattenLogicalAccountReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.ActionId) == "" ||
		strings.TrimSpace(r.LogicalAccountId) == "" ||
		strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("action_id, logical_account_id and reason are required")
	}
	return nil
}

func (r *FlattenTradingAccountReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.ActionId) == "" ||
		strings.TrimSpace(r.TradingAccountId) == "" ||
		strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("action_id, trading_account_id and reason are required")
	}
	return nil
}

// maxBillWindow 是资金流水一次查询的最长时间窗（OKX 归档账单只保留 3 个月）。
const maxBillWindow = 90 * 24 * 60 * 60 * 1000

func (r *ListAccountBillsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TradingAccountId) == "" {
		return fmt.Errorf("trading_account_id is required")
	}
	if err := validateTimeRange(r.StartTime, r.EndTime); err != nil {
		return err
	}
	if r.StartTime > 0 {
		end := r.EndTime
		if end == 0 {
			end = time.Now().UnixMilli()
		}
		if end-r.StartTime > maxBillWindow {
			return fmt.Errorf("时间范围不能超过 90 天")
		}
	}
	if r.Limit < 0 || r.Limit > 1000 {
		return fmt.Errorf("limit must be between 0 and 1000")
	}
	if !validOptionalMarketType(r.MarketType) {
		return fmt.Errorf("market_type is invalid")
	}
	return nil
}

func (r *SubmitOrderReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	if strings.TrimSpace(r.ActionId) == "" ||
		strings.TrimSpace(r.TradingAccountId) == "" ||
		strings.TrimSpace(r.ClientOrderId) == "" ||
		strings.TrimSpace(r.InstrumentId) == "" ||
		strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf(
			"action_id, trading_account_id, client_order_id, instrument_id and reason are required",
		)
	}
	if r.DeadlineAt < 0 {
		return fmt.Errorf("deadline_at must be zero or positive Unix milliseconds")
	}
	if !validOptionalMarketType(r.MarketType) {
		return fmt.Errorf("market_type is invalid")
	}
	if !validOrderType(r.OrderType) ||
		!validFillPolicy(r.FillPolicy) ||
		!validOrderSide(r.Side) {
		return fmt.Errorf("order type, fill policy or side is invalid")
	}
	if !isCanonicalPositiveDecimal(r.Quantity) {
		return fmt.Errorf("quantity must be a canonical positive decimal")
	}
	switch r.OrderType {
	case OrderType_ORDER_TYPE_MARKET:
		if r.LimitPrice != nil ||
			r.FillPolicy != FillPolicy_FILL_POLICY_UNSPECIFIED {
			return fmt.Errorf(
				"market order cannot have limit_price or fill_policy",
			)
		}
	case OrderType_ORDER_TYPE_LIMIT:
		if r.LimitPrice == nil ||
			!isCanonicalPositiveDecimal(r.GetLimitPrice()) ||
			r.FillPolicy == FillPolicy_FILL_POLICY_UNSPECIFIED {
			return fmt.Errorf(
				"limit order requires positive limit_price and fill_policy",
			)
		}
	default:
		return fmt.Errorf("unsupported order_type")
	}
	return nil
}

func (r *CancelOrderReq) Validate() error {
	if r == nil ||
		strings.TrimSpace(r.ActionId) == "" ||
		strings.TrimSpace(r.OrderId) == "" ||
		strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("action_id, order_id and reason are required")
	}
	return nil
}

func (r *GetOperatorActionReq) Validate() error {
	if r == nil || strings.TrimSpace(r.ActionId) == "" {
		return fmt.Errorf("action_id is required")
	}
	return nil
}

func (r *GetLogicalAccountTargetReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	return nil
}

// maxShadowTargets 是一次最多列出的影子目标条数。
const maxShadowTargets = 200

func (r *ListShadowTargetsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.InstanceId) == "" {
		return fmt.Errorf("instance_id is required")
	}
	if r.Limit < 0 || r.Limit > maxShadowTargets {
		return fmt.Errorf("limit must be between 0 and %d", maxShadowTargets)
	}
	return nil
}

func (r *GetOrderReq) Validate() error {
	if r == nil || strings.TrimSpace(r.OrderId) == "" {
		return fmt.Errorf("order_id is required")
	}
	return nil
}

func (r *ListOrdersReq) Validate() error {
	if r == nil ||
		(strings.TrimSpace(r.LogicalAccountId) == "" &&
			strings.TrimSpace(r.TradingAccountId) == "") {
		return fmt.Errorf(
			"logical_account_id or trading_account_id is required",
		)
	}
	if r.OwnerType != "" && !validOrderOwnerType(r.OwnerType) {
		return fmt.Errorf("owner_type is invalid")
	}
	if err := validateTimeRange(r.StartTime, r.EndTime); err != nil {
		return err
	}
	return validatePage(r.Page)
}

func validOrderOwnerType(value string) bool {
	switch value {
	case "TARGET", "OPERATOR", "EXTERNAL", "SYSTEM":
		return true
	}
	return false
}

func (r *ListFillsReq) Validate() error {
	if r == nil || (strings.TrimSpace(r.TradingAccountId) == "" && strings.TrimSpace(r.LogicalAccountId) == "") {
		return fmt.Errorf("trading_account_id or logical_account_id is required")
	}
	if err := validateTimeRange(r.StartTime, r.EndTime); err != nil {
		return err
	}
	return validatePage(r.Page)
}

func (r *ListPositionsReq) Validate() error {
	if r == nil ||
		(strings.TrimSpace(r.LogicalAccountId) == "" &&
			strings.TrimSpace(r.TradingAccountId) == "") {
		return fmt.Errorf(
			"logical_account_id or trading_account_id is required",
		)
	}
	return nil
}

// 交易所与市场类型在接口上是小写文本，取值与 Trade 内部常量一致。
const (
	marketSpot   = "spot"
	marketSwap   = "swap"
	marketEquity = "equity"
)

// validExchange 只收 binance、okx、hyperliquid、ashare、hkex、usstock 六个小写值。
func validExchange(value string) bool {
	switch value {
	case "binance", "okx", "hyperliquid", "ashare", "hkex", "usstock":
		return true
	default:
		return false
	}
}

// validOptionalMarketType 允许不填（空串）；填了必须是已知市场。
func validOptionalMarketType(value string) bool {
	return value == "" || validMarketType(value)
}

func validMarketType(value string) bool {
	return value == marketSpot || value == marketSwap || value == marketEquity
}

func validExecutionMode(value ExecutionMode) bool {
	return value == ExecutionMode_EXECUTION_MODE_PAPER ||
		value == ExecutionMode_EXECUTION_MODE_LIVE
}

func validLiveEnvironment(value AccountEnvironment) bool {
	return value == AccountEnvironment_ACCOUNT_ENVIRONMENT_TESTNET ||
		value == AccountEnvironment_ACCOUNT_ENVIRONMENT_PRODUCTION
}

func validLogicalEnvironment(value AccountEnvironment) bool {
	return value == AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER ||
		value == AccountEnvironment_ACCOUNT_ENVIRONMENT_TESTNET ||
		value == AccountEnvironment_ACCOUNT_ENVIRONMENT_PRODUCTION
}

func validOrderType(value OrderType) bool {
	return value == OrderType_ORDER_TYPE_MARKET ||
		value == OrderType_ORDER_TYPE_LIMIT
}

func validFillPolicy(value FillPolicy) bool {
	switch value {
	case FillPolicy_FILL_POLICY_UNSPECIFIED,
		FillPolicy_FILL_POLICY_GTC,
		FillPolicy_FILL_POLICY_IOC,
		FillPolicy_FILL_POLICY_FOK:
		return true
	default:
		return false
	}
}

func validOrderSide(value OrderSide) bool {
	return value == OrderSide_ORDER_SIDE_BUY ||
		value == OrderSide_ORDER_SIDE_SELL
}

func validatePage(page *Page) error {
	if page == nil {
		return nil
	}
	if page.Size > maxPageSize {
		return fmt.Errorf("page.size must not exceed %d", maxPageSize)
	}
	if page.Cursor != strings.TrimSpace(page.Cursor) {
		return fmt.Errorf("page.cursor must not have surrounding whitespace")
	}
	return nil
}

func validateTimeRange(startTime, endTime int64) error {
	if startTime < 0 || endTime < 0 {
		return fmt.Errorf("time range must not be negative")
	}
	if startTime > 0 && endTime > 0 && endTime < startTime {
		return fmt.Errorf("end_time must not be before start_time")
	}
	return nil
}

func isCanonicalPositiveDecimal(value string) bool {
	if len(value) == 0 ||
		len(value) > maxDecimalLength ||
		!canonicalUnsignedDecimalPattern.MatchString(value) {
		return false
	}
	number, ok := new(big.Rat).SetString(value)
	return ok && number.Sign() > 0
}

func isOptionalCanonicalUnsignedDecimal(value string) bool {
	if value == "" {
		return true
	}
	return len(value) <= maxDecimalLength && canonicalUnsignedDecimalPattern.MatchString(value)
}

func requireID(present bool, id string, field string) error {
	if !present || strings.TrimSpace(id) == "" {
		return fmt.Errorf("%s is required", field)
	}
	return nil
}

func value(read func() string) string {
	return read()
}

// 下架名单只收现货和永续。
func validDelistMarket(market string) bool {
	return market == marketSpot || market == marketSwap
}

func validateInstrumentKey(exchange, market, symbol string) error {
	if !validExchange(exchange) || !validDelistMarket(market) || strings.TrimSpace(symbol) == "" {
		return fmt.Errorf("exchange, market_type (spot or swap) and exchange_symbol are required")
	}
	if symbol != strings.TrimSpace(symbol) {
		return fmt.Errorf("exchange_symbol must not have surrounding whitespace")
	}
	return nil
}

func (r *UnblockInstrumentReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return validateInstrumentKey(r.Exchange, r.MarketType, r.ExchangeSymbol)
}

func (r *ListBlockedInstrumentsReq) Validate() error { return nil }

func (r *ListInstrumentHoldersReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return validateInstrumentKey(r.Exchange, r.MarketType, r.ExchangeSymbol)
}

func (r *ListDelistsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if r.Limit < 0 || r.Limit > 500 {
		return fmt.Errorf("limit must be between 0 and 500")
	}
	return nil
}

func (r *SummarizeAccountPnlReq) Validate() error {
	if r == nil || (strings.TrimSpace(r.LogicalAccountId) == "" && strings.TrimSpace(r.TradingAccountId) == "") {
		return fmt.Errorf("logical_account_id or trading_account_id is required")
	}
	if err := validateTimeRange(r.StartTime, r.EndTime); err != nil {
		return err
	}
	// 成交汇总逐行读成交表，资金费最长也只查 90 天：时间范围和资金流水一样限制在 90 天内。
	if r.StartTime > 0 {
		end := r.EndTime
		if end == 0 {
			end = time.Now().UnixMilli()
		}
		if end-r.StartTime > maxBillWindow {
			return fmt.Errorf("时间范围不能超过 90 天")
		}
	}
	return nil
}

func (r *ListPairsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	return nil
}

var validOperatorActionTypes = map[string]struct{}{
	"MANUAL_ORDER": {}, "CANCEL_ORDER": {}, "FLATTEN": {}, "REDUCE": {}, "DELIST_FLATTEN": {},
}

func (r *ListOperatorActionsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	if r.ActionType != "" {
		if _, ok := validOperatorActionTypes[r.ActionType]; !ok {
			return fmt.Errorf("action_type is invalid")
		}
	}
	if err := validateTimeRange(r.StartTime, r.EndTime); err != nil {
		return err
	}
	return validatePage(r.Page)
}

const (
	maxCashflowLimit    = 1000
	maxCashflowAssetLen = 32
	maxCashflowNoteLen  = 200
)

func isCanonicalSignedNonZeroDecimal(value string) bool {
	if len(value) == 0 ||
		len(value) > maxDecimalLength ||
		!canonicalSignedDecimalPattern.MatchString(value) {
		return false
	}
	number, ok := new(big.Rat).SetString(value)
	return ok && number.Sign() != 0
}

func (r *GetPortfolioPerformanceReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := validateThreeWayPortfolioScope(r.LogicalAccountId, r.TagId, r.Environment, r.SettlementAsset); err != nil {
		return err
	}
	return validateTimeRange(r.StartTime, r.EndTime)
}

func (r *ListCashflowsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	hasLogical := strings.TrimSpace(r.LogicalAccountId) != ""
	hasTag := strings.TrimSpace(r.TagId) != ""
	if hasLogical == hasTag {
		return fmt.Errorf("logical_account_id and tag_id must provide exactly one")
	}
	if r.Status != "" {
		switch strings.TrimSpace(r.Status) {
		case "CONFIRMED", "PENDING_REVIEW", "IGNORED":
		default:
			return fmt.Errorf("status is invalid")
		}
	}
	if r.Limit < 0 || r.Limit > maxCashflowLimit {
		return fmt.Errorf("limit must be between 0 and %d", maxCashflowLimit)
	}
	return validateTimeRange(r.StartTime, r.EndTime)
}

func (r *CreateManualCashflowReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	if !isCanonicalSignedNonZeroDecimal(r.Value) {
		return fmt.Errorf("value must be a canonical non-zero decimal")
	}
	if r.Amount != "" && !isCanonicalSignedNonZeroDecimal(r.Amount) {
		return fmt.Errorf("amount must be a canonical non-zero decimal")
	}
	if len([]rune(r.Asset)) > maxCashflowAssetLen {
		return fmt.Errorf("asset is too long")
	}
	if len([]rune(r.Note)) > maxCashflowNoteLen {
		return fmt.Errorf("note is too long")
	}
	if r.OccurredAt <= 0 {
		return fmt.Errorf("必须填写现金流发生时间")
	}
	return nil
}

func (r *UpdateCashflowReq) Validate() error {
	if r == nil || strings.TrimSpace(r.CashflowId) == "" {
		return fmt.Errorf("cashflow_id is required")
	}
	if r.Status == nil && r.Note == nil {
		return fmt.Errorf("status or note is required")
	}
	if r.Status != nil {
		switch strings.TrimSpace(*r.Status) {
		case "CONFIRMED", "PENDING_REVIEW", "IGNORED":
		default:
			return fmt.Errorf("status is invalid")
		}
	}
	if r.Note != nil && len([]rune(*r.Note)) > maxCashflowNoteLen {
		return fmt.Errorf("note is too long")
	}
	return nil
}

const (
	maxPortfolioTagNameLen = 64
	maxPortfolioTagDescLen = 200
	maxPortfolioTagColor   = 32
	maxPortfolioTagMembers = 500
)

func validatePortfolioTagMeta(name, desc, color string) error {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return fmt.Errorf("name is required")
	}
	if len([]rune(name)) > maxPortfolioTagNameLen {
		return fmt.Errorf("name is too long")
	}
	if len([]rune(desc)) > maxPortfolioTagDescLen {
		return fmt.Errorf("description is too long")
	}
	if len([]rune(color)) > maxPortfolioTagColor {
		return fmt.Errorf("color is too long")
	}
	return nil
}

func validatePortfolioTagMemberIDs(ids []string) error {
	if len(ids) > maxPortfolioTagMembers {
		return fmt.Errorf("logical_account_ids exceeds limit %d", maxPortfolioTagMembers)
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("logical_account_id must not be empty")
		}
	}
	return nil
}

func (r *ListPortfolioTagsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return nil
}

func (r *CreatePortfolioTagReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := validatePortfolioTagMeta(r.Name, r.Description, r.Color); err != nil {
		return err
	}
	return validatePortfolioTagMemberIDs(r.LogicalAccountIds)
}

func (r *UpdatePortfolioTagReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TagId) == "" {
		return fmt.Errorf("tag_id is required")
	}
	return validatePortfolioTagMeta(r.Name, r.Description, r.Color)
}

func (r *DeletePortfolioTagReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TagId) == "" {
		return fmt.Errorf("tag_id is required")
	}
	return nil
}

func (r *SetPortfolioTagMembersReq) Validate() error {
	if r == nil || strings.TrimSpace(r.TagId) == "" {
		return fmt.Errorf("tag_id is required")
	}
	return validatePortfolioTagMemberIDs(r.LogicalAccountIds)
}

func (r *QueryCrossAccountExposureReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	hasEnv := r.Environment != AccountEnvironment_ACCOUNT_ENVIRONMENT_UNSPECIFIED
	hasTag := strings.TrimSpace(r.TagId) != ""
	if hasEnv == hasTag {
		return fmt.Errorf("environment and tag_id must provide exactly one")
	}
	if hasEnv && !validLogicalEnvironment(r.Environment) {
		return fmt.Errorf("environment is invalid")
	}
	return optionalSettlementAsset(r.SettlementAsset)
}

const (
	maxPnlWindowHours  = 720
	maxAssetDetailDays = 90
)

func validateThreeWayPortfolioScope(logicalID, tagID string, env AccountEnvironment, settlementAsset string) error {
	specified := 0
	if strings.TrimSpace(logicalID) != "" {
		specified++
	}
	if strings.TrimSpace(tagID) != "" {
		specified++
	}
	hasEnv := env != AccountEnvironment_ACCOUNT_ENVIRONMENT_UNSPECIFIED
	if hasEnv {
		specified++
	}
	if specified != 1 {
		return fmt.Errorf("logical_account_id, tag_id and environment must provide exactly one")
	}
	if hasEnv && !validLogicalEnvironment(env) {
		return fmt.Errorf("environment is invalid")
	}
	return optionalSettlementAsset(settlementAsset)
}

func (r *QueryPositionPnlLeadersReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := validateThreeWayPortfolioScope(r.LogicalAccountId, r.TagId, r.Environment, r.SettlementAsset); err != nil {
		return err
	}
	if r.WindowHours < 0 || r.WindowHours > maxPnlWindowHours {
		return fmt.Errorf("window_hours must be between 0 and %d", maxPnlWindowHours)
	}
	return nil
}

func (r *GetPositionAssetDetailReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if strings.TrimSpace(r.Asset) == "" {
		return fmt.Errorf("asset is required")
	}
	if len([]rune(r.Asset)) > maxCashflowAssetLen {
		return fmt.Errorf("asset is too long")
	}
	if err := validateThreeWayPortfolioScope(r.LogicalAccountId, r.TagId, r.Environment, r.SettlementAsset); err != nil {
		return err
	}
	if r.Days < 0 || r.Days > maxAssetDetailDays {
		return fmt.Errorf("days must be between 0 and %d", maxAssetDetailDays)
	}
	return nil
}

const (
	maxDigestScheduleIDLen = 64
	maxDigestTimezoneLen   = 64
	maxDigestScopeIDLen    = 128
)

func (r *ListDigestSchedulesReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return nil
}

func (r *UpsertDigestScheduleReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if len([]rune(r.ScheduleId)) > maxDigestScheduleIDLen {
		return fmt.Errorf("schedule_id is too long")
	}
	if len([]rune(r.ScopeId)) > maxDigestScopeIDLen {
		return fmt.Errorf("scope_id is too long")
	}
	scopeType := strings.TrimSpace(r.ScopeType)
	scopeID := strings.TrimSpace(r.ScopeId)
	if scopeID == "" {
		return fmt.Errorf("scope_id is required")
	}
	switch scopeType {
	case "SPACE":
		switch strings.ToUpper(scopeID) {
		case "PAPER", "TESTNET", "PRODUCTION":
		default:
			return fmt.Errorf("SPACE scope_id must be PAPER, TESTNET, or PRODUCTION")
		}
	case "LOGICAL_ACCOUNT", "TAG":
	default:
		return fmt.Errorf("scope_type is invalid")
	}
	if len([]rune(r.Timezone)) > maxDigestTimezoneLen {
		return fmt.Errorf("timezone is too long")
	}
	if st := strings.TrimSpace(r.SendTime); st != "" {
		if len(st) != 5 || st[2] != ':' ||
			st[0] < '0' || st[0] > '9' || st[1] < '0' || st[1] > '9' ||
			st[3] < '0' || st[3] > '9' || st[4] < '0' || st[4] > '9' {
			return fmt.Errorf("send_time must be HH:MM")
		}
		h := int(st[0]-'0')*10 + int(st[1]-'0')
		m := int(st[3]-'0')*10 + int(st[4]-'0')
		if h > 23 || m > 59 {
			return fmt.Errorf("send_time is invalid")
		}
	}
	return nil
}

func (r *DeleteDigestScheduleReq) Validate() error {
	if r == nil || strings.TrimSpace(r.ScheduleId) == "" {
		return fmt.Errorf("schedule_id is required")
	}
	return nil
}

func (r *TriggerDigestNowReq) Validate() error {
	if r == nil || strings.TrimSpace(r.ScheduleId) == "" {
		return fmt.Errorf("schedule_id is required")
	}
	return nil
}

const (
	maxRiskEventIDs = 100
	maxRiskNoteLen  = 200
)

// validRiskRules 要和 internal/domain/risksettings 的规则名一致（rpc 包的测试校对）。
var validRiskRules = map[string]struct{}{
	"daily_loss_ratio": {}, "daily_loss_amount": {}, "drawdown": {}, "margin_ratio": {}, "unified_mmr": {},
}

func validateRiskEventIDs(ids []string) error {
	if len(ids) > maxRiskEventIDs {
		return fmt.Errorf("一次最多处理 %d 条风控记录", maxRiskEventIDs)
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("风控记录 ID 不能为空")
		}
	}
	return nil
}

func (r *GetRiskSettingsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return nil
}

// Validate 只拦结构错误（未知或重复的规则）；上限与动作的取值由 domain/risksettings 严格校验。
func (r *UpdateRiskSettingsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	seen := map[string]bool{}
	for _, rule := range r.Rules {
		if _, ok := validRiskRules[rule.GetRule()]; !ok {
			return fmt.Errorf("未知的风控规则 %q", rule.GetRule())
		}
		if seen[rule.GetRule()] {
			return fmt.Errorf("风控规则 %q 重复", rule.GetRule())
		}
		seen[rule.GetRule()] = true
	}
	return nil
}

func (r *ListRiskStatusReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if _, ok := AccountEnvironment_name[int32(r.Environment)]; !ok {
		return fmt.Errorf("environment is invalid")
	}
	return nil
}

func (r *ListRiskEventsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	return validatePage(r.Page)
}

func (r *ReleaseRiskEventsReq) Validate() error {
	if r == nil || strings.TrimSpace(r.LogicalAccountId) == "" {
		return fmt.Errorf("logical_account_id is required")
	}
	if len(r.EventIds) == 0 {
		return fmt.Errorf("没有指定要解除的记录")
	}
	if strings.TrimSpace(r.Note) == "" || len([]rune(r.Note)) > maxRiskNoteLen {
		return fmt.Errorf("解除说明必填，最多 %d 个字", maxRiskNoteLen)
	}
	return validateRiskEventIDs(r.EventIds)
}

// validTotalRiskRules 要和 internal/domain/risksettings 的 TotalRules 一致（rpc 包的测试校对）。
var validTotalRiskRules = map[string]struct{}{"daily_loss_ratio": {}, "daily_loss_amount": {}}

// requireEnvironment 要求指定模拟盘、测试网或实盘之一。
func requireEnvironment(value AccountEnvironment) error {
	if _, ok := AccountEnvironment_name[int32(value)]; !ok || value == AccountEnvironment_ACCOUNT_ENVIRONMENT_UNSPECIFIED {
		return fmt.Errorf("environment is required")
	}
	return nil
}

func optionalEnvironment(value AccountEnvironment) error {
	if _, ok := AccountEnvironment_name[int32(value)]; !ok {
		return fmt.Errorf("environment is invalid")
	}
	return nil
}

func requireSettlementAsset(value string) error {
	if len([]rune(value)) > maxCashflowAssetLen {
		return fmt.Errorf("settlement_asset is too long")
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("settlement_asset is required")
	}
	if !settlementAssetPattern.MatchString(trimmed) {
		return fmt.Errorf("settlement_asset is invalid")
	}
	return nil
}

func optionalSettlementAsset(value string) error {
	if value == "" {
		return nil
	}
	if len([]rune(value)) > maxCashflowAssetLen {
		return fmt.Errorf("settlement_asset is too long")
	}
	trimmed := strings.TrimSpace(value)
	if !settlementAssetPattern.MatchString(trimmed) {
		return fmt.Errorf("settlement_asset is invalid")
	}
	return nil
}

func (r *GetTotalRiskSettingsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := requireEnvironment(r.Environment); err != nil {
		return err
	}
	return requireSettlementAsset(r.SettlementAsset)
}

func (r *UpdateTotalRiskSettingsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := requireEnvironment(r.Environment); err != nil {
		return err
	}
	if err := requireSettlementAsset(r.SettlementAsset); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(r.Rules))
	for _, rule := range r.Rules {
		if _, ok := validTotalRiskRules[rule.GetRule()]; !ok {
			return fmt.Errorf("全部组合风控规则 %q 不支持", rule.GetRule())
		}
		if _, duplicated := seen[rule.GetRule()]; duplicated {
			return fmt.Errorf("风控规则 %q 重复", rule.GetRule())
		}
		seen[rule.GetRule()] = struct{}{}
	}
	return nil
}

func (r *ListTotalRiskStatusReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := optionalEnvironment(r.Environment); err != nil {
		return err
	}
	return optionalSettlementAsset(r.SettlementAsset)
}

func (r *ListTotalRiskEventsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := optionalEnvironment(r.Environment); err != nil {
		return err
	}
	if err := optionalSettlementAsset(r.SettlementAsset); err != nil {
		return err
	}
	return validatePage(r.Page)
}

func (r *ReleaseTotalRiskEventsReq) Validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if err := requireEnvironment(r.Environment); err != nil {
		return err
	}
	if err := requireSettlementAsset(r.SettlementAsset); err != nil {
		return err
	}
	if len(r.EventIds) == 0 {
		return fmt.Errorf("没有指定要解除的记录")
	}
	if strings.TrimSpace(r.Note) == "" || len([]rune(r.Note)) > maxRiskNoteLen {
		return fmt.Errorf("解除说明必填，最多 %d 个字", maxRiskNoteLen)
	}
	return validateRiskEventIDs(r.EventIds)
}
