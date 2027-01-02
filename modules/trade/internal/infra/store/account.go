package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/packages/sqlitedb"
	"gorm.io/gorm"
)

type LeverageSettings map[string]string
type FillCursors map[string]string

// AssetBalance 是一个钱包里一种资产的余额。内存里所有钱包的余额平铺在一起，每项带钱包；
// 落库时按钱包分组，见 TradingAccountSnapshot 的 MarshalJSON。
type AssetBalance struct {
	Wallet    string `json:"-"`
	Asset     string `json:"asset"`
	Available string `json:"available"`
	Locked    string `json:"locked"`
	Total     string `json:"total"`
	Borrowed  string `json:"borrowed"`
}

type TradingAccountSnapshot struct {
	Balances []AssetBalance
	// Equity 是账户权益，空表示尚未同步权益。
	Equity            string
	AvailableFunds    string
	UsedMargin        string
	MaintenanceMargin string
	UnrealizedPnL     string
	// ExchangeEquity 是交易所给的总权益，只用于展示核对。
	ExchangeEquity string
	// UniMMR 是交易所给的统一账户维持保证金率（空表示没有），见 exchange.AccountSnapshot.UniMMR。
	UniMMR            string
	ExchangeUpdatedAt int64
	// WalletUpdatedAt 记录各钱包余额的更新时间（交易所毫秒）；没有记录的钱包按 ExchangeUpdatedAt 算。
	WalletUpdatedAt map[string]int64
}

// walletSnapshot 是快照落库时一个钱包的写法。
type walletSnapshot struct {
	Wallet    string         `json:"wallet"`
	UpdatedAt int64          `json:"updated_at"`
	Balances  []AssetBalance `json:"balances"`
}

// snapshotDocument 是快照落库的 JSON 结构：权益字段 + 各钱包余额。
type snapshotDocument struct {
	Equity            string           `json:"equity"`
	AvailableFunds    string           `json:"available_funds"`
	UsedMargin        string           `json:"used_margin"`
	MaintenanceMargin string           `json:"maintenance_margin"`
	UnrealizedPnL     string           `json:"unrealized_pnl"`
	ExchangeEquity    string           `json:"exchange_equity"`
	UniMMR            string           `json:"uni_mmr,omitempty"`
	ExchangeUpdatedAt int64            `json:"exchange_updated_at"`
	Wallets           []walletSnapshot `json:"wallets"`
}

// MarshalJSON 把平铺的余额按钱包分组，钱包按名称排序，同一个钱包内保持原有顺序。
func (s TradingAccountSnapshot) MarshalJSON() ([]byte, error) {
	document := snapshotDocument{
		Equity: s.Equity, AvailableFunds: s.AvailableFunds, UsedMargin: s.UsedMargin,
		MaintenanceMargin: s.MaintenanceMargin, UnrealizedPnL: s.UnrealizedPnL,
		ExchangeEquity: s.ExchangeEquity, UniMMR: s.UniMMR, ExchangeUpdatedAt: s.ExchangeUpdatedAt,
		Wallets: []walletSnapshot{},
	}
	index := make(map[string]int)
	for _, balance := range s.Balances {
		at, ok := index[balance.Wallet]
		if !ok {
			updatedAt, known := s.WalletUpdatedAt[balance.Wallet]
			if !known {
				updatedAt = s.ExchangeUpdatedAt
			}
			at = len(document.Wallets)
			index[balance.Wallet] = at
			document.Wallets = append(document.Wallets, walletSnapshot{Wallet: balance.Wallet, UpdatedAt: updatedAt, Balances: []AssetBalance{}})
		}
		document.Wallets[at].Balances = append(document.Wallets[at].Balances, balance)
	}
	sort.SliceStable(document.Wallets, func(i, j int) bool { return document.Wallets[i].Wallet < document.Wallets[j].Wallet })
	return json.Marshal(document)
}

// UnmarshalJSON 读取落库的 JSON，把各钱包的余额还原成带钱包的平铺列表。
func (s *TradingAccountSnapshot) UnmarshalJSON(data []byte) error {
	var document snapshotDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return err
	}
	*s = TradingAccountSnapshot{
		Equity: document.Equity, AvailableFunds: document.AvailableFunds, UsedMargin: document.UsedMargin,
		MaintenanceMargin: document.MaintenanceMargin, UnrealizedPnL: document.UnrealizedPnL,
		ExchangeEquity: document.ExchangeEquity, UniMMR: document.UniMMR, ExchangeUpdatedAt: document.ExchangeUpdatedAt,
	}
	for _, wallet := range document.Wallets {
		if s.WalletUpdatedAt == nil {
			s.WalletUpdatedAt = make(map[string]int64, len(document.Wallets))
		}
		s.WalletUpdatedAt[wallet.Wallet] = wallet.UpdatedAt
		for _, balance := range wallet.Balances {
			balance.Wallet = wallet.Wallet
			s.Balances = append(s.Balances, balance)
		}
	}
	return nil
}

// SnapshotFromExchange 把适配器返回的快照转成落库的快照。
func SnapshotFromExchange(snapshot exchange.AccountSnapshot) TradingAccountSnapshot {
	balances := make([]AssetBalance, 0, len(snapshot.Balances))
	for _, balance := range snapshot.Balances {
		balances = append(balances, AssetBalance{
			Wallet: string(balance.Wallet), Asset: balance.Asset,
			Available: balance.Available.String(), Locked: balance.Locked.String(),
			Total: balance.Total.String(), Borrowed: balance.Borrowed.String(),
		})
	}
	record := TradingAccountSnapshot{
		Balances:          balances,
		AvailableFunds:    snapshot.AvailableFunds.String(),
		UsedMargin:        snapshot.UsedMargin.String(),
		MaintenanceMargin: snapshot.MaintenanceMargin.String(),
		UnrealizedPnL:     snapshot.UnrealizedPnL.String(),
		ExchangeEquity:    snapshot.ExchangeEquity.String(),
		ExchangeUpdatedAt: shared.UnixMilli(snapshot.ExchangeUpdatedAt),
	}
	// 适配器没给权益（模拟盘、币安现货、同时开现货与合约的币安普通账户）时留空，表示尚未同步权益，不落成 "0"。
	if !snapshot.Equity.IsZero() {
		record.Equity = snapshot.Equity.String()
	}
	if !snapshot.UniMMR.IsZero() {
		record.UniMMR = snapshot.UniMMR.String()
	}
	if len(snapshot.WalletUpdatedAt) > 0 {
		record.WalletUpdatedAt = make(map[string]int64, len(snapshot.WalletUpdatedAt))
		for wallet, at := range snapshot.WalletUpdatedAt {
			record.WalletUpdatedAt[string(wallet)] = shared.UnixMilli(at)
		}
	}
	return record
}

// ToExchange 把落库的快照转回交易所快照；空的或无法解析的数值按零处理。
func (s TradingAccountSnapshot) ToExchange() exchange.AccountSnapshot {
	balances := make([]exchange.AssetBalance, 0, len(s.Balances))
	for _, balance := range s.Balances {
		balances = append(balances, exchange.AssetBalance{
			Wallet: exchange.Wallet(balance.Wallet), Asset: balance.Asset,
			Available: decimalOrZero(balance.Available), Locked: decimalOrZero(balance.Locked),
			Total: decimalOrZero(balance.Total), Borrowed: decimalOrZero(balance.Borrowed),
		})
	}
	updatedAt := shared.UnixMilliTime(s.ExchangeUpdatedAt)
	var walletUpdatedAt map[exchange.Wallet]time.Time
	if len(s.WalletUpdatedAt) > 0 {
		walletUpdatedAt = make(map[exchange.Wallet]time.Time, len(s.WalletUpdatedAt))
		for wallet, at := range s.WalletUpdatedAt {
			walletUpdatedAt[exchange.Wallet(wallet)] = shared.UnixMilliTime(at)
		}
	}
	return exchange.AccountSnapshot{
		WalletUpdatedAt: walletUpdatedAt,
		Balances:        balances, Equity: decimalOrZero(s.Equity),
		AvailableFunds:    decimalOrZero(s.AvailableFunds),
		UsedMargin:        decimalOrZero(s.UsedMargin),
		MaintenanceMargin: decimalOrZero(s.MaintenanceMargin),
		UnrealizedPnL:     decimalOrZero(s.UnrealizedPnL),
		ExchangeEquity:    decimalOrZero(s.ExchangeEquity),
		UniMMR:            decimalOrZero(s.UniMMR),
		ExchangeUpdatedAt: updatedAt,
	}
}

func decimalOrZero(raw string) shared.Decimal {
	if raw == "" {
		return shared.Zero()
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero()
	}
	return value
}

// WalletBalances 返回某个钱包里的余额。
func (s TradingAccountSnapshot) WalletBalances(wallet string) []AssetBalance {
	var result []AssetBalance
	for _, balance := range s.Balances {
		if balance.Wallet == wallet {
			result = append(result, balance)
		}
	}
	return result
}

// DefaultLeverageKey 是 LeverageSettings 里账户默认杠杆的键，不是交易标的。
const DefaultLeverageKey = "*"

type TradingAccountRecord struct {
	SpaceID          string
	TradingAccountID string
	Name             string
	Exchange         string
	// Markets 是已开通的市场，按 spot、swap、equity 的固定顺序排列。
	Markets       []string
	ExecutionMode string
	// AccountMode 只由交易所检测写入；InspectionJSON 是最近一次检测的结果。
	AccountMode        string
	InspectionJSON     string
	Environment        string
	PaperConfig        *PaperAccountConfigRecord
	CredentialSecretID string
	SettlementAsset    string
	MarginMode         string
	Status             string
	Ready              bool
	LeverageSettings   LeverageSettings
	FillCursors        FillCursors
	Snapshot           TradingAccountSnapshot
	SnapshotSourceTime int64
	// BalancePending 是各钱包待余额确认的水位（钱包 -> 毫秒）；没有条目表示该钱包没有待确认的成交或私有余额更新。
	BalancePending map[string]int64
	// LastDustConvertAt 是上次小额资产兑换 BNB 的时间（毫秒），0 表示从没兑换过。
	LastDustConvertAt int64
	LastSyncAt        int64
	LastReadyAt       int64
	LastError         string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// FundMaintenanceApplies 报告资金维护（BNB 抵扣、BNB 补买、小额兑 BNB）对这个账户是否生效：
// 只有币安生产环境的实盘账户；其他交易所没有 BNB，测试网的币没有真实价值。
func (r TradingAccountRecord) FundMaintenanceApplies() bool {
	return r.Exchange == string(exchange.ExchangeBinance) &&
		r.ExecutionMode == string(exchange.ExecutionModeLive) &&
		r.Environment == string(exchange.AccountEnvironmentProduction)
}

// MarginMonitorScope 报告保证金率风控会不会看这个账户：生产环境、已启用、开通了永续的实盘账户。
// 测试网和模拟盘不监控。
func (r TradingAccountRecord) MarginMonitorScope() bool {
	return r.ExecutionMode == string(exchange.ExecutionModeLive) &&
		r.Environment == string(exchange.AccountEnvironmentProduction) &&
		r.Status == string(exchange.AccountStatusEnabled) &&
		r.SupportsMarket(string(exchange.MarketTypeSwap))
}

// MarginMonitored 报告保证金率风控对这个账户是否生效（不管是否就绪：没就绪的账户这一轮不判断，
// 但快照太久没更新的告警照发）：在监控范围内，且账户类型已检测出是币安普通账户、币安统一账户或 OKX 统一账户。
func (r TradingAccountRecord) MarginMonitored() bool {
	if !r.MarginMonitorScope() {
		return false
	}
	switch exchange.AccountMode(r.AccountMode) {
	case exchange.AccountModeBinanceStandard, exchange.AccountModeBinancePortfolioMargin:
		return r.Exchange == string(exchange.ExchangeBinance)
	case exchange.AccountModeOKXUnified:
		return r.Exchange == string(exchange.ExchangeOKX)
	}
	return false
}

// HasBalanceMarket 报告账户是否开通了持仓来自余额的市场（现货、股票）。
func (r TradingAccountRecord) HasBalanceMarket() bool {
	return slices.ContainsFunc(r.Markets, func(market string) bool {
		return exchange.RuleFor(market).PositionFromBalance
	})
}

// HasPositionMarket 报告账户是否开通了持仓来自持仓表（而不是余额）的市场，例如 SWAP。
func (r TradingAccountRecord) HasPositionMarket() bool {
	return slices.ContainsFunc(r.Markets, func(market string) bool {
		return !exchange.RuleFor(market).PositionFromBalance
	})
}

// WalletFor 返回某个市场的资金在这个账户里所在的钱包；模拟盘只有一个统一钱包。
func (r TradingAccountRecord) WalletFor(market string) exchange.Wallet {
	if r.ExecutionMode == string(exchange.ExecutionModePaper) {
		return exchange.WalletUnified
	}
	return exchange.WalletFor(exchange.Exchange(r.Exchange), exchange.AccountMode(r.AccountMode), exchange.MarketType(market))
}

// IsSpotWallet 报告钱包里是否放着现货（持仓来自余额的市场）；空钱包（快照没有钱包信息）当作现货。
func (r TradingAccountRecord) IsSpotWallet(wallet string) bool {
	if wallet == "" {
		return true
	}
	for _, market := range r.Markets {
		if exchange.RuleFor(market).PositionFromBalance && string(r.WalletFor(market)) == wallet {
			return true
		}
	}
	return false
}

// SpotBalances 返回放着现货的钱包里的余额。普通账户的合约钱包里的非结算资产不是现货持仓，不在其中。
func (r TradingAccountRecord) SpotBalances() []AssetBalance {
	var result []AssetBalance
	for _, balance := range r.Snapshot.Balances {
		if r.IsSpotWallet(balance.Wallet) {
			result = append(result, balance)
		}
	}
	return result
}

// HasBalancePending 报告是否有任何钱包还在等余额确认。
func (r TradingAccountRecord) HasBalancePending() bool {
	return len(r.BalancePending) > 0
}

// SupportsMarket 报告账户是否已开通某个市场。
func (r TradingAccountRecord) SupportsMarket(market string) bool {
	return slices.Contains(r.Markets, market)
}

// MarketTypes 返回账户已开通市场的类型化切片。
func (r TradingAccountRecord) MarketTypes() []exchange.MarketType {
	result := make([]exchange.MarketType, len(r.Markets))
	for i, market := range r.Markets {
		result[i] = exchange.MarketType(market)
	}
	return result
}

// HasLeverageMarket 报告账户是否开通了需要配置杠杆和保证金模式的市场（SWAP）。
func (r TradingAccountRecord) HasLeverageMarket() bool {
	return slices.ContainsFunc(r.Markets, func(market string) bool {
		return exchange.RuleFor(market).Leverage
	})
}

// SharesFundsAcrossMarkets 报告各市场是否共用一个资金池（币安统一账户、OKX 统一账户与模拟盘）。
func (r TradingAccountRecord) SharesFundsAcrossMarkets() bool {
	return tradingaccount.SharesFundsAcrossMarkets(
		exchange.ExecutionMode(r.ExecutionMode),
		exchange.Exchange(r.Exchange),
		exchange.AccountMode(r.AccountMode),
	)
}

// MarketsSharingFunds 返回和某个市场占用同一份资金的市场。
func (r TradingAccountRecord) MarketsSharingFunds(market exchange.MarketType) []string {
	var markets []string
	wallet := r.WalletFor(string(market))
	for _, candidate := range r.Markets {
		if r.SharesFundsAcrossMarkets() || r.WalletFor(candidate) == wallet {
			markets = append(markets, candidate)
		}
	}
	return markets
}

// MarketForInstrument 返回内部标的 ID 在这个账户里所属的市场。
func (r TradingAccountRecord) MarketForInstrument(instrumentID string) exchange.MarketType {
	return exchange.ResolveInstrumentMarket(instrumentID, r.MarketTypes())
}

// EffectiveEnvironment 返回账户的三值环境（PAPER / TESTNET / PRODUCTION），与组合环境校验对齐。
func (r TradingAccountRecord) EffectiveEnvironment() exchange.AccountEnvironment {
	if r.ExecutionMode == string(exchange.ExecutionModePaper) {
		return exchange.AccountEnvironmentPaper
	}
	return exchange.AccountEnvironment(r.Environment)
}

// MarketDataEnvironment 返回读取行情与标的规则时使用的环境（模拟盘用 PRODUCTION，实盘用自身环境）。
func (r TradingAccountRecord) MarketDataEnvironment() exchange.AccountEnvironment {
	return tradingaccount.MarketDataEnvironment(
		exchange.ExecutionMode(r.ExecutionMode),
		exchange.AccountEnvironment(r.Environment),
	)
}

// LeverageDecimal 读取指定键（标的 ID 或 "*"）的杠杆倍数。
func (r TradingAccountRecord) LeverageDecimal(key string) (shared.Decimal, bool) {
	raw, ok := r.LeverageSettings[key]
	if !ok {
		return shared.Zero(), false
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero(), false
	}
	return value, true
}

// PaperDecimals 解析模拟盘配置的初始资金、挂单费率、吃单费率与滑点。
func (r TradingAccountRecord) PaperDecimals() (initial, maker, taker, slippage shared.Decimal, ok bool) {
	if r.PaperConfig == nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), shared.Zero(), false
	}
	var err error
	if initial, err = shared.ParseDecimal(r.PaperConfig.InitialBalance); err != nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), shared.Zero(), false
	}
	if maker, err = parseOptionalZeroDecimal(r.PaperConfig.MakerFeeRate); err != nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), shared.Zero(), false
	}
	if taker, err = parseOptionalZeroDecimal(r.PaperConfig.TakerFeeRate); err != nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), shared.Zero(), false
	}
	if slippage, err = parseOptionalZeroDecimal(r.PaperConfig.SlippageBPS); err != nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), shared.Zero(), false
	}
	return initial, maker, taker, slippage, true
}

func parseOptionalZeroDecimal(raw string) (shared.Decimal, error) {
	if strings.TrimSpace(raw) == "" {
		return shared.Zero(), nil
	}
	return shared.ParseDecimal(raw)
}

// InspectionBlockers 返回最近一次检测里按账户已开通市场算出的阻断项：有任何一项，账户都不能下单。
// 还没有检测过的账户（模拟盘、股票，或检测前的实盘账户）没有阻断项；检测结果解析失败时不阻断，由复查重新写入。
func (r TradingAccountRecord) InspectionBlockers() []exchange.InspectionFinding {
	if r.ExecutionMode != string(exchange.ExecutionModeLive) {
		return nil
	}
	inspection, err := exchange.ParseInspection(r.InspectionJSON)
	if err != nil {
		return nil
	}
	return inspection.BlockersFor(r.MarketTypes())
}

// Validate 校验执行账户的字段完整性、市场规范、实盘/模拟盘配置、SWAP 结算资产与杠杆约束。
func (r TradingAccountRecord) Validate() error {
	exch := exchange.Exchange(r.Exchange)
	execMode := exchange.ExecutionMode(r.ExecutionMode)
	status := exchange.AccountStatus(r.Status)
	if blank(r.TradingAccountID) ||
		blank(r.SpaceID) ||
		blank(r.Name) ||
		!exch.Valid() ||
		!execMode.Valid() ||
		blank(r.SettlementAsset) ||
		!tradingaccount.ValidStatus(status) {
		return tradingaccount.InvalidAccount("缺少必填字段或取值不受支持（名称、交易所、执行方式、结算资产、状态）")
	}
	env := exchange.AccountEnvironment(r.Environment)
	if execMode == exchange.ExecutionModePaper && env == exchange.AccountEnvironmentUnspecified {
		env = exchange.AccountEnvironmentPaper
	}
	if err := tradingaccount.ValidateMarkets(exch, execMode, env, exchange.AccountMode(r.AccountMode), r.MarketTypes()); err != nil {
		return err
	}
	switch execMode {
	case exchange.ExecutionModeLive:
		if r.PaperConfig != nil {
			return tradingaccount.InvalidAccount("实盘账户不能携带模拟配置")
		}
		if !exchange.AccountEnvironment(r.Environment).ValidLive() || blank(r.CredentialSecretID) {
			return tradingaccount.InvalidAccount("实盘账户必须带环境和密钥")
		}
	case exchange.ExecutionModePaper:
		if r.PaperConfig == nil {
			return tradingaccount.InvalidAccount("模拟账户必须带模拟配置")
		}
		if r.Environment != "" && r.Environment != string(exchange.AccountEnvironmentPaper) {
			return tradingaccount.InvalidAccount("模拟账户环境必须为 PAPER 或空")
		}
		initial, maker, taker, slippage, ok := r.PaperDecimals()
		if !ok {
			return tradingaccount.InvalidAccount("模拟配置数值格式不合法")
		}
		if err := tradingaccount.ValidatePaperParams(initial, maker, taker, slippage, r.PaperConfig.OrderRetentionDays); err != nil {
			return err
		}
	}
	if err := tradingaccount.ValidateSwapSettlementAsset(exch, r.HasLeverageMarket(), r.SettlementAsset); err != nil {
		return err
	}
	return tradingaccount.ValidateLeverageRules(r.HasLeverageMarket(), exchange.MarginMode(r.MarginMode), r.LeverageSettings)
}

// ExecutionEligibility 校验执行账户当前是否允许下单。
func (r TradingAccountRecord) ExecutionEligibility() error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Status != string(exchange.AccountStatusEnabled) || !r.Ready {
		return tradingaccount.ErrAccountNotExecutable
	}
	if blockers := r.InspectionBlockers(); len(blockers) != 0 {
		return fmt.Errorf("%w：%s", tradingaccount.ErrAccountNotExecutable, blockers[0].Message)
	}
	return nil
}

type tradingAccountRow struct {
	SpaceID              string `gorm:"column:c_space_id"`
	TradingAccountID     string `gorm:"column:c_trading_account_id"`
	Name                 string `gorm:"column:c_name"`
	Exchange             string `gorm:"column:c_exchange"`
	Markets              string `gorm:"column:c_markets"`
	ExecutionMode        string `gorm:"column:c_execution_mode"`
	AccountMode          string `gorm:"column:c_account_mode"`
	InspectionJSON       string `gorm:"column:c_inspection_json"`
	Environment          string `gorm:"column:c_live_environment"`
	CredentialSecretID   string `gorm:"column:c_credential_secret_id"`
	SettlementAsset      string `gorm:"column:c_settlement_asset"`
	MarginMode           string `gorm:"column:c_margin_mode"`
	Status               string `gorm:"column:c_status"`
	Ready                bool   `gorm:"column:c_ready"`
	LeverageSettingsJSON string `gorm:"column:c_leverage_settings_json"`
	FillCursorsJSON      string `gorm:"column:c_fill_cursors_json"`
	SnapshotJSON         string `gorm:"column:c_snapshot_json"`
	SnapshotSourceTime   int64  `gorm:"column:c_snapshot_source_time"`
	BalancePendingJSON   string `gorm:"column:c_balance_pending_json"`
	LastDustConvertAt    int64  `gorm:"column:c_last_dust_convert_at"`
	LastSyncAt           int64  `gorm:"column:c_last_sync_at"`
	LastReadyAt          int64  `gorm:"column:c_last_ready_at"`
	LastError            string `gorm:"column:c_last_error"`
	CreatedAt            int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt            int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (tradingAccountRow) TableName() string {
	return "t_trading_accounts"
}

// ErrNameTaken 是新建或改名时名称在空间内已被占用：执行账户、组合账户各自在空间内不能重名，
// 关闭的模拟账户只是停用，记录和名称都还在。
var ErrNameTaken = errors.New("名称已被使用，请换一个（已关闭的模拟账户也占用名称）")

// 写入撞上的名称唯一约束：一张表有几个唯一约束，要按报错文字（“… 表.列, 表.列”）里的列名分清是哪一个；
// 别的唯一约束（例如密钥）照旧当冲突。
const (
	uniqueTradingAccountName = "t_trading_accounts.c_space_id, t_trading_accounts.c_name"
	uniqueLogicalAccountName = "t_logical_accounts.c_space_id, t_logical_accounts.c_name"
)

// nameWriteError 把撞上名称唯一约束的写入错误换成 ErrNameTaken，其余照 writeError 处理。
func nameWriteError(err error, constraints ...string) error {
	if err == nil {
		return nil
	}
	if message := err.Error(); sqlitedb.IsUnique(err) {
		for _, constraint := range constraints {
			if strings.Contains(message, constraint) {
				return ErrNameTaken
			}
		}
	}
	return writeError(err)
}

func (tx *Tx) CreateTradingAccount(record TradingAccountRecord) error {
	tx.accountsWritten = true
	if tx.store != nil {
		tx.store.identities.Invalidate()
	}
	record.SettlementAsset = strings.ToUpper(strings.TrimSpace(record.SettlementAsset))
	if record.SpaceID == "" || record.TradingAccountID == "" || record.Name == "" ||
		record.Exchange == "" || len(record.Markets) == 0 || record.ExecutionMode == "" ||
		record.SettlementAsset == "" || record.Status == "" ||
		(record.ExecutionMode == "LIVE" && record.CredentialSecretID == "") {
		return fmt.Errorf("%w: incomplete Exchange account", ErrInvalidRecord)
	}
	if record.ExecutionMode == "PAPER" {
		if record.PaperConfig == nil {
			record.PaperConfig = &PaperAccountConfigRecord{SpaceID: record.SpaceID, TradingAccountID: record.TradingAccountID, InitialBalance: "100000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0",
				OrderRetentionDays: tradingaccount.DefaultOrderRetentionDays}
		}
		record.Environment = ""
		record.CredentialSecretID = ""
	}
	leverageJSON, err := encodeLeverageSettings(record.LeverageSettings)
	if err != nil {
		return err
	}
	fillCursorsJSON, err := encodeFillCursors(record.FillCursors)
	if err != nil {
		return err
	}
	snapshotJSON, err := encodeSnapshot(record.Snapshot)
	if err != nil {
		return err
	}
	markets, err := encodeMarkets(record.Markets)
	if err != nil {
		return err
	}
	if record.InspectionJSON == "" {
		record.InspectionJSON = "{}"
	}
	row := tradingAccountRow{
		SpaceID: record.SpaceID, TradingAccountID: record.TradingAccountID,
		Name: record.Name, Exchange: record.Exchange, Markets: markets,
		ExecutionMode: record.ExecutionMode, AccountMode: record.AccountMode,
		InspectionJSON: record.InspectionJSON, Environment: record.Environment,
		CredentialSecretID: record.CredentialSecretID,
		SettlementAsset:    record.SettlementAsset, MarginMode: record.MarginMode,
		Status:               record.Status,
		Ready:                record.Ready,
		LeverageSettingsJSON: leverageJSON,
		FillCursorsJSON:      fillCursorsJSON, SnapshotJSON: snapshotJSON,
		SnapshotSourceTime: record.SnapshotSourceTime, LastSyncAt: record.LastSyncAt,
		LastReadyAt: record.LastReadyAt, LastError: record.LastError,
	}
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	err = tx.db.Exec(execInsertTradingAccount,
		row.SpaceID, row.TradingAccountID, row.Name, row.Exchange, row.Markets,
		row.ExecutionMode, row.AccountMode, row.InspectionJSON,
		row.Environment, row.CredentialSecretID,
		row.SettlementAsset, row.MarginMode,
		row.Status, row.Ready,
		row.LeverageSettingsJSON,
		row.FillCursorsJSON, row.SnapshotJSON,
		row.SnapshotSourceTime, row.LastSyncAt, row.LastReadyAt, row.LastError, createdAt.UTC().UnixMilli(),
	).Error
	if err != nil {
		return nameWriteError(err, uniqueTradingAccountName)
	}
	if record.ExecutionMode == "PAPER" && record.PaperConfig != nil {
		return tx.CreatePaperAccountConfig(*record.PaperConfig)
	}
	return nil
}

type TradingAccountConfiguration struct {
	Name               string
	CredentialSecretID string
	SettlementAsset    string
	MarginMode         string
	Status             string
}

func (tx *Tx) UpdateTradingAccountConfiguration(
	spaceID string,
	tradingAccountID string,
	config TradingAccountConfiguration,
) error {
	config.SettlementAsset = strings.ToUpper(strings.TrimSpace(config.SettlementAsset))
	if blank(spaceID) || blank(tradingAccountID) || blank(config.Name) ||
		blank(config.SettlementAsset) || blank(config.Status) {
		return fmt.Errorf("%w: incomplete Exchange account configuration", ErrInvalidRecord)
	}
	var current struct {
		ExecutionMode   string `gorm:"column:c_execution_mode"`
		SettlementAsset string `gorm:"column:c_settlement_asset"`
		Status          string `gorm:"column:c_status"`
	}
	result := tx.db.Raw(queryTradingAccountConfigState, spaceID, tradingAccountID).Scan(&current)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("%w: missing Exchange account configuration", ErrInvalidRecord)
	}
	if current.ExecutionMode == "LIVE" && blank(config.CredentialSecretID) {
		return fmt.Errorf("%w: LIVE requires an Exchange credential", ErrInvalidRecord)
	}
	if current.ExecutionMode == "PAPER" {
		if current.Status == "DISABLED" && config.Status == "ENABLED" {
			return fmt.Errorf("%w: closed paper account cannot be re-enabled", ErrConflict)
		}
		config.CredentialSecretID = ""
	}
	if current.SettlementAsset != config.SettlementAsset {
		var membershipCount int64
		if err := tx.db.Table("t_logical_account_members").
			Where(
				"c_space_id = ? AND c_trading_account_id = ?",
				spaceID,
				tradingAccountID,
			).
			Count(&membershipCount).Error; err != nil {
			return err
		}
		if membershipCount != 0 {
			return fmt.Errorf(
				"%w: remove Exchange account from its logical account before changing settlement asset",
				ErrConflict,
			)
		}
	}
	result = tx.db.Exec(execUpdateTradingAccountConfig, config.Name, config.CredentialSecretID, config.SettlementAsset,
		config.MarginMode, config.Status,
		config.CredentialSecretID, config.SettlementAsset,
		config.MarginMode, config.Status,
		spaceID, tradingAccountID)
	if result.Error != nil {
		return nameWriteError(result.Error, uniqueTradingAccountName)
	}
	return requireUpdated(result.Error, result.RowsAffected, "Exchange account configuration")
}

// setTradingAccountInspectionSQL 写入检测出的账户类型和检测结果；账户类型变了就把就绪置为否，让会话重建后重新同步。
const setTradingAccountInspectionSQL = `
	UPDATE t_trading_accounts
	SET c_account_mode = ?, c_inspection_json = ?,
		c_ready = CASE WHEN c_account_mode <> ? THEN 0 ELSE c_ready END,
		c_mtime = ` + sqlUnixMilliNow + `
	WHERE c_space_id = ? AND c_trading_account_id = ? AND c_credential_secret_id = ?
`

// SetTradingAccountInspection 写入最近一次检测的结果。credentialSecretID 是这次检测所用的密钥 ID：
// 检测最长 12 秒（account.inspectTimeout），期间账户换了密钥，旧密钥的结果不能覆盖新密钥的，更新不到返回 ErrConflict。
func (tx *Tx) SetTradingAccountInspection(spaceID, tradingAccountID, credentialSecretID, accountMode, inspectionJSON string) error {
	if blank(spaceID) || blank(tradingAccountID) || blank(inspectionJSON) {
		return fmt.Errorf("%w: incomplete Exchange account inspection", ErrInvalidRecord)
	}
	result := tx.db.Exec(setTradingAccountInspectionSQL, accountMode, inspectionJSON, accountMode, spaceID, tradingAccountID, credentialSecretID)
	if result.Error == nil && result.RowsAffected == 0 {
		return fmt.Errorf("%w: Exchange account inspection was computed for a different credential", ErrConflict)
	}
	return requireUpdated(result.Error, result.RowsAffected, "Exchange account inspection")
}

func (tx *Tx) SetTradingAccountLeverage(
	spaceID string,
	tradingAccountID string,
	settings LeverageSettings,
) error {
	if blank(spaceID) || blank(tradingAccountID) {
		return fmt.Errorf("%w: incomplete Exchange account leverage", ErrInvalidRecord)
	}
	encoded, err := encodeLeverageSettings(settings)
	if err != nil {
		return err
	}
	result := tx.db.Exec(execUpdateLeverageSettings, encoded, spaceID, tradingAccountID)
	return requireUpdated(result.Error, result.RowsAffected, "Exchange account leverage")
}

func (tx *Tx) UpdateTradingAccountFacts(
	spaceID string,
	tradingAccountID string,
	fillCursors FillCursors,
	snapshot TradingAccountSnapshot,
	snapshotSourceTime int64,
	lastSyncAt int64,
) error {
	if blank(spaceID) || blank(tradingAccountID) || lastSyncAt <= 0 {
		return fmt.Errorf("%w: incomplete Exchange account facts", ErrInvalidRecord)
	}
	fillCursorsJSON, err := encodeFillCursors(fillCursors)
	if err != nil {
		return err
	}
	snapshotJSON, err := encodeSnapshot(snapshot)
	if err != nil {
		return err
	}
	result := tx.db.Exec(execUpdateTradingAccountFacts, fillCursorsJSON, snapshotJSON, snapshotSourceTime, lastSyncAt,
		spaceID, tradingAccountID)
	return requireUpdated(result.Error, result.RowsAffected, "Exchange account facts")
}

func (tx *Tx) UpdateTradingAccountSnapshot(
	spaceID string,
	tradingAccountID string,
	snapshot TradingAccountSnapshot,
) error {
	if blank(spaceID) || blank(tradingAccountID) || snapshot.ExchangeUpdatedAt <= 0 {
		return fmt.Errorf("%w: incomplete Exchange account snapshot", ErrInvalidRecord)
	}
	snapshotJSON, err := encodeSnapshot(snapshot)
	if err != nil {
		return err
	}
	result := tx.db.Exec(execUpdateAccountSnapshot, snapshotJSON, spaceID, tradingAccountID)
	return requireUpdated(result.Error, result.RowsAffected, "Exchange account snapshot")
}

// RaiseBalancePending 把某个钱包待余额确认的水位抬到至少 until（毫秒，只升不降）。
func (tx *Tx) RaiseBalancePending(spaceID, tradingAccountID string, wallet exchange.Wallet, until int64) error {
	if blank(spaceID) || blank(tradingAccountID) || !wallet.Valid() || until <= 0 {
		return fmt.Errorf("%w: incomplete balance pending watermark", ErrInvalidRecord)
	}
	path := "$." + string(wallet)
	result := tx.db.Exec(execRaiseBalancePending, path, path, until, spaceID, tradingAccountID)
	return requireUpdated(result.Error, result.RowsAffected, "balance pending watermark")
}

// ClearBalancePendingThrough 在完整余额快照覆盖某个钱包的水位（覆盖时间 >= 水位）后清掉该钱包的水位；水位更高时保持不变。
func (tx *Tx) ClearBalancePendingThrough(spaceID, tradingAccountID string, wallet exchange.Wallet, coveredUntil int64) error {
	if blank(spaceID) || blank(tradingAccountID) || !wallet.Valid() {
		return fmt.Errorf("%w: incomplete balance pending watermark", ErrInvalidRecord)
	}
	path := "$." + string(wallet)
	result := tx.db.Exec(execClearBalancePendingThrough, path, spaceID, tradingAccountID, path, coveredUntil)
	if result.Error != nil {
		return writeError(result.Error)
	}
	return nil
}

// SetLastDustConvertAt 记录上次小额资产兑换 BNB 的时间（毫秒）。
func (tx *Tx) SetLastDustConvertAt(spaceID, tradingAccountID string, at int64) error {
	if blank(spaceID) || blank(tradingAccountID) || at <= 0 {
		return fmt.Errorf("%w: incomplete dust convert time", ErrInvalidRecord)
	}
	result := tx.db.Exec(execSetLastDustConvertAt, at, spaceID, tradingAccountID)
	return requireUpdated(result.Error, result.RowsAffected, "dust convert time")
}

func (tx *Tx) UpdateTradingAccountReadiness(
	spaceID string,
	tradingAccountID string,
	ready bool,
	now int64,
	lastError string,
) error {
	if blank(spaceID) || blank(tradingAccountID) || now <= 0 {
		return fmt.Errorf("%w: incomplete Exchange account readiness", ErrInvalidRecord)
	}
	result := tx.db.Exec(execUpdateAccountReadiness, ready, ready, now, lastError, spaceID, tradingAccountID)
	return requireUpdated(result.Error, result.RowsAffected, "Exchange account readiness")
}

func requireUpdated(err error, rowsAffected int64, label string) error {
	if err != nil {
		return writeError(err)
	}
	if rowsAffected != 1 {
		return fmt.Errorf("%w: missing %s", ErrInvalidRecord, label)
	}
	return nil
}

func (s *Store) GetTradingAccount(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
) (TradingAccountRecord, error) {
	var row tradingAccountRow
	err := s.db.WithContext(ctx).
		Where("c_space_id = ? AND c_trading_account_id = ?", spaceID, tradingAccountID).
		Take(&row).Error
	if err != nil {
		return TradingAccountRecord{}, err
	}
	record, err := decodeAccountRow(row)
	if err != nil {
		return TradingAccountRecord{}, err
	}
	if err := loadPaperConfig(s.db, ctx, &record); err != nil {
		return TradingAccountRecord{}, err
	}
	return record, nil
}

func (tx *Tx) GetTradingAccount(
	spaceID string,
	tradingAccountID string,
) (TradingAccountRecord, error) {
	var row tradingAccountRow
	err := tx.db.
		Where("c_space_id = ? AND c_trading_account_id = ?", spaceID, tradingAccountID).
		Take(&row).Error
	if err != nil {
		return TradingAccountRecord{}, err
	}
	record, err := decodeAccountRow(row)
	if err != nil {
		return TradingAccountRecord{}, err
	}
	if err := loadPaperConfig(tx.db, context.Background(), &record); err != nil {
		return TradingAccountRecord{}, err
	}
	return record, nil
}

func (s *Store) ListTradingAccounts(
	ctx context.Context,
	spaceID string,
) ([]TradingAccountRecord, error) {
	var rows []tradingAccountRow
	if err := s.db.WithContext(ctx).
		Where("c_space_id = ?", spaceID).
		Order("c_name, c_trading_account_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]TradingAccountRecord, 0, len(rows))
	for _, row := range rows {
		record, err := decodeAccountRow(row)
		if err != nil {
			return nil, err
		}
		if err := loadPaperConfig(s.db, ctx, &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

// BatchGetTradingAccountsByIDs 批量读取多个执行账户主表记录（不加载模拟配置），供组合列表批量计算市场与就绪度。
func (s *Store) BatchGetTradingAccountsByIDs(
	ctx context.Context,
	tradingAccountIDs []string,
) (map[string]TradingAccountRecord, error) {
	result := make(map[string]TradingAccountRecord, len(tradingAccountIDs))
	if len(tradingAccountIDs) == 0 {
		return result, nil
	}
	var rows []tradingAccountRow
	if err := s.db.WithContext(ctx).
		Where("c_trading_account_id IN ?", tradingAccountIDs).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		record, err := decodeAccountRow(row)
		if err != nil {
			return nil, err
		}
		result[record.TradingAccountID] = record
	}
	return result, nil
}

func (s *Store) ListAllTradingAccounts(ctx context.Context) ([]TradingAccountRecord, error) {
	var rows []tradingAccountRow
	if err := s.db.WithContext(ctx).Order("c_space_id, c_name, c_trading_account_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]TradingAccountRecord, 0, len(rows))
	for _, row := range rows {
		record, err := decodeAccountRow(row)
		if err != nil {
			return nil, err
		}
		if err := loadPaperConfig(s.db, ctx, &record); err != nil {
			return nil, err
		}
		result = append(result, record)
	}
	return result, nil
}

func (s *Store) GetTradingAccountByID(
	ctx context.Context,
	tradingAccountID string,
) (TradingAccountRecord, error) {
	if blank(tradingAccountID) {
		return TradingAccountRecord{}, fmt.Errorf("%w: empty Exchange account ID", ErrInvalidRecord)
	}
	var rows []tradingAccountRow
	if err := s.db.WithContext(ctx).
		Where("c_trading_account_id = ?", tradingAccountID).
		Limit(2).
		Find(&rows).Error; err != nil {
		return TradingAccountRecord{}, err
	}
	if len(rows) != 1 {
		return TradingAccountRecord{}, fmt.Errorf(
			"%w: Exchange account ID must identify exactly one account",
			ErrInvalidRecord,
		)
	}
	record, err := decodeAccountRow(rows[0])
	if err != nil {
		return TradingAccountRecord{}, err
	}
	if err := loadPaperConfig(s.db, ctx, &record); err != nil {
		return TradingAccountRecord{}, err
	}
	return record, nil
}

func (s *Store) ListEnabledTradingAccounts(
	ctx context.Context,
) ([]TradingAccountRecord, error) {
	var rows []tradingAccountRow
	if err := s.db.WithContext(ctx).
		Where("c_status = ?", "ENABLED").
		Order("c_space_id, c_trading_account_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]TradingAccountRecord, 0, len(rows))
	for _, row := range rows {
		record, err := decodeAccountRow(row)
		if err != nil {
			return nil, err
		}
		if err := loadPaperConfig(s.db, ctx, &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

// ListEnabledTradingAccounts 是事务内版本：给写库前的判重用，要看到本事务刚写但还没提交的数据，
// 不能像 Store 版本那样只读已提交的快照。
func (tx *Tx) ListEnabledTradingAccounts() ([]TradingAccountRecord, error) {
	var rows []tradingAccountRow
	if err := tx.db.
		Where("c_status = ?", "ENABLED").
		Order("c_space_id, c_trading_account_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]TradingAccountRecord, 0, len(rows))
	for _, row := range rows {
		record, err := decodeAccountRow(row)
		if err != nil {
			return nil, err
		}
		if err := loadPaperConfig(tx.db, context.Background(), &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

func decodeAccountRow(row tradingAccountRow) (TradingAccountRecord, error) {
	var leverage LeverageSettings
	if err := json.Unmarshal([]byte(row.LeverageSettingsJSON), &leverage); err != nil {
		return TradingAccountRecord{}, fmt.Errorf("%w: leverage JSON: %v", ErrInvalidRecord, err)
	}
	var snapshot TradingAccountSnapshot
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &snapshot); err != nil {
		return TradingAccountRecord{}, fmt.Errorf("%w: snapshot JSON: %v", ErrInvalidRecord, err)
	}
	if _, err := encodeLeverageSettings(leverage); err != nil {
		return TradingAccountRecord{}, err
	}
	var fillCursors FillCursors
	if err := json.Unmarshal([]byte(row.FillCursorsJSON), &fillCursors); err != nil {
		return TradingAccountRecord{}, fmt.Errorf("%w: Fill cursors JSON: %v", ErrInvalidRecord, err)
	}
	if _, err := encodeFillCursors(fillCursors); err != nil {
		return TradingAccountRecord{}, err
	}
	if _, err := encodeSnapshot(snapshot); err != nil {
		return TradingAccountRecord{}, err
	}
	markets, err := decodeMarkets(row.Markets)
	if err != nil {
		return TradingAccountRecord{}, err
	}
	var balancePending map[string]int64
	if err := json.Unmarshal([]byte(row.BalancePendingJSON), &balancePending); err != nil {
		return TradingAccountRecord{}, fmt.Errorf("%w: balance pending JSON: %v", ErrInvalidRecord, err)
	}
	return TradingAccountRecord{
		SpaceID: row.SpaceID, TradingAccountID: row.TradingAccountID,
		Name: row.Name, Exchange: row.Exchange, Markets: markets,
		ExecutionMode: row.ExecutionMode, AccountMode: row.AccountMode,
		InspectionJSON: row.InspectionJSON, Environment: row.Environment,
		CredentialSecretID: row.CredentialSecretID,
		SettlementAsset:    row.SettlementAsset, MarginMode: row.MarginMode,
		Status:           row.Status,
		Ready:            row.Ready,
		LeverageSettings: leverage, FillCursors: fillCursors,
		Snapshot:           snapshot,
		SnapshotSourceTime: row.SnapshotSourceTime, BalancePending: balancePending, LastDustConvertAt: row.LastDustConvertAt, LastSyncAt: row.LastSyncAt,
		LastReadyAt: row.LastReadyAt, LastError: row.LastError,
		CreatedAt: unixMilliTime(row.CreatedAt), UpdatedAt: unixMilliTime(row.UpdatedAt),
	}, nil
}

func loadPaperConfig(db *gorm.DB, ctx context.Context, record *TradingAccountRecord) error {
	if record == nil || record.ExecutionMode != "PAPER" {
		return nil
	}
	var row paperAccountConfigRow
	if err := db.WithContext(ctx).Table("t_paper_account_configs").
		Where("c_space_id = ? AND c_trading_account_id = ?", record.SpaceID, record.TradingAccountID).
		Take(&row).Error; err != nil {
		return err
	}
	config := row.record()
	record.PaperConfig = &config
	return nil
}

func encodeFillCursors(cursors FillCursors) (string, error) {
	if cursors == nil {
		return "{}", nil
	}
	canonical := make(FillCursors, len(cursors))
	for symbol, cursor := range cursors {
		if blank(symbol) || blank(cursor) {
			return "", fmt.Errorf("%w: incomplete Fill cursor", ErrInvalidRecord)
		}
		canonical[symbol] = cursor
	}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("%w: encode Fill cursors: %v", ErrInvalidRecord, err)
	}
	return string(data), nil
}

func encodeLeverageSettings(settings LeverageSettings) (string, error) {
	if settings == nil {
		return "{}", nil
	}
	canonical := make(LeverageSettings, len(settings))
	for symbol, raw := range settings {
		if symbol == "" {
			return "", fmt.Errorf("%w: empty leverage symbol", ErrInvalidRecord)
		}
		value, err := shared.ParseDecimal(raw)
		if err != nil || value.Cmp(shared.Zero()) <= 0 {
			return "", fmt.Errorf("%w: leverage for %s", ErrInvalidRecord, symbol)
		}
		canonical[symbol] = value.String()
	}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("%w: encode leverage: %v", ErrInvalidRecord, err)
	}
	return string(data), nil
}

func encodeSnapshot(snapshot TradingAccountSnapshot) (string, error) {
	// 先复制余额再规范化，不改动调用方持有的快照。
	snapshot.Balances = append([]AssetBalance(nil), snapshot.Balances...)
	seen := make(map[string]struct{}, len(snapshot.Balances))
	for i := range snapshot.Balances {
		balance := &snapshot.Balances[i]
		if balance.Asset == "" {
			return "", fmt.Errorf("%w: empty balance asset", ErrInvalidRecord)
		}
		if !exchange.Wallet(balance.Wallet).Valid() {
			return "", fmt.Errorf("%w: balance %s has unsupported wallet %q", ErrInvalidRecord, balance.Asset, balance.Wallet)
		}
		key := balance.Wallet + "/" + balance.Asset
		if _, duplicate := seen[key]; duplicate {
			return "", fmt.Errorf("%w: duplicate balance %s in wallet %s", ErrInvalidRecord, balance.Asset, balance.Wallet)
		}
		seen[key] = struct{}{}
		for _, value := range []*string{&balance.Available, &balance.Locked, &balance.Total, &balance.Borrowed} {
			canonical, err := canonicalOptionalDecimal(*value)
			if err != nil {
				return "", err
			}
			*value = canonical
		}
	}
	for _, value := range []*string{
		&snapshot.Equity,
		&snapshot.AvailableFunds,
		&snapshot.UsedMargin,
		&snapshot.MaintenanceMargin,
		&snapshot.UnrealizedPnL,
		&snapshot.ExchangeEquity,
		&snapshot.UniMMR,
	} {
		canonical, err := canonicalOptionalDecimal(*value)
		if err != nil {
			return "", err
		}
		*value = canonical
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return "", fmt.Errorf("%w: encode snapshot: %v", ErrInvalidRecord, err)
	}
	return string(data), nil
}

// encodeMarkets 把已开通的市场写成库里的逗号分隔文本；输入必须已经是规范写法。
func encodeMarkets(markets []string) (string, error) {
	typed := make([]exchange.MarketType, len(markets))
	for i, market := range markets {
		typed[i] = exchange.MarketType(market)
	}
	normalized, err := exchange.NormalizeMarkets(typed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	encoded := exchange.JoinMarkets(normalized)
	if encoded != strings.Join(markets, ",") {
		return "", fmt.Errorf("%w: markets %v are not canonical", ErrInvalidRecord, markets)
	}
	return encoded, nil
}

func decodeMarkets(raw string) ([]string, error) {
	typed, err := exchange.ParseMarkets(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	markets := make([]string, len(typed))
	for i, market := range typed {
		markets[i] = string(market)
	}
	return markets, nil
}

func canonicalOptionalDecimal(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return "", fmt.Errorf("%w: decimal %q", ErrInvalidRecord, raw)
	}
	return value.String(), nil
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	execInsertTradingAccount = `INSERT INTO t_trading_accounts (
			c_space_id, c_trading_account_id, c_name, c_exchange, c_markets,
			c_execution_mode, c_account_mode, c_inspection_json,
			c_live_environment, c_credential_secret_id,
			c_settlement_asset, c_margin_mode,
			c_status, c_ready,
			c_leverage_settings_json,
			c_fill_cursors_json, c_snapshot_json, c_snapshot_source_time,
			c_last_sync_at, c_last_ready_at,
			c_last_error, c_ctime
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	// 钱包待余额确认水位只升不降；参数依次是 JSON 路径、JSON 路径、水位、空间、执行账户。
	execRaiseBalancePending = `UPDATE t_trading_accounts
		SET c_balance_pending_json = json_set(
				c_balance_pending_json, ?,
				MAX(COALESCE(json_extract(c_balance_pending_json, ?), 0), ?)
			),
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	execClearBalancePendingThrough = `UPDATE t_trading_accounts
		SET c_balance_pending_json = json_remove(c_balance_pending_json, ?), c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?
			AND COALESCE(json_extract(c_balance_pending_json, ?), 0) <= ?`
	execSetLastDustConvertAt = `UPDATE t_trading_accounts
		SET c_last_dust_convert_at = ?, c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	queryTradingAccountConfigState = `SELECT c_execution_mode, c_settlement_asset, c_status
		FROM t_trading_accounts
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	execUpdateTradingAccountConfig = `UPDATE t_trading_accounts
		SET c_name = ?, c_credential_secret_id = ?, c_settlement_asset = ?,
			c_margin_mode = ?, c_status = ?,
			c_ready = CASE
				WHEN c_credential_secret_id <> ?
					OR c_settlement_asset <> ?
					OR c_margin_mode <> ?
					OR c_status <> ?
				THEN 0
				ELSE c_ready
			END,
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	execUpdateLeverageSettings = `UPDATE t_trading_accounts
		SET c_leverage_settings_json = ?,
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	execUpdateTradingAccountFacts = `UPDATE t_trading_accounts
		SET c_fill_cursors_json = ?, c_snapshot_json = ?,
			c_snapshot_source_time = ?, c_last_sync_at = ?,
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	execUpdateAccountSnapshot = `UPDATE t_trading_accounts
		SET c_snapshot_json = ?, c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
	execUpdateAccountReadiness = `UPDATE t_trading_accounts
		SET c_ready = ?,
			c_last_ready_at = CASE WHEN ? THEN ? ELSE c_last_ready_at END,
			c_last_error = ?,
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_trading_account_id = ?`
)
