package account

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func openTestAccountStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func accountCount(t *testing.T, db *store.Store) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.DBForTest().Table("t_trading_accounts").Count(&count).Error)
	return count
}

func seedAccount(t *testing.T, db *store.Store, value store.TradingAccountRecord) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateTradingAccount(value)
	}))
	if value.Ready {
		require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
			return tx.UpdateTradingAccountReadiness(value.SpaceID, value.TradingAccountID, true, 1, "")
		}))
	}
}

func TestCreateValidatesAggregateAndCredential(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*store.TradingAccountRecord)
		secret     ExchangeSecret
		want       error
		wantWrites int64
	}{
		{
			name: "valid SPOT paper account without credential",
			mutate: func(value *store.TradingAccountRecord) {
				value.CredentialSecretID = ""
			},
			wantWrites: 1,
		},
		{
			name:   "missing ID",
			mutate: func(value *store.TradingAccountRecord) { value.TradingAccountID = "" },
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name:   "missing SpaceID",
			mutate: func(value *store.TradingAccountRecord) { value.SpaceID = "" },
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name:   "missing name",
			mutate: func(value *store.TradingAccountRecord) { value.Name = "" },
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name:   "missing Exchange",
			mutate: func(value *store.TradingAccountRecord) { value.Exchange = "" },
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name:   "missing market",
			mutate: func(value *store.TradingAccountRecord) { value.Markets = nil },
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name: "missing execution mode",
			mutate: func(value *store.TradingAccountRecord) {
				value.ExecutionMode = ""
			},
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name: "missing credential secret ID",
			mutate: func(value *store.TradingAccountRecord) {
				setLive(value, exchange.AccountEnvironmentTestnet, "")
			},
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name: "missing settlement asset",
			mutate: func(value *store.TradingAccountRecord) {
				value.SettlementAsset = ""
			},
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name: "wrong credential category",
			mutate: func(value *store.TradingAccountRecord) {
				setLive(value, exchange.AccountEnvironmentTestnet, "secret-1")
			},
			secret: ExchangeSecret{
				SecretID: "secret-1", Category: "cloud",
				Exchange: exchange.ExchangeBinance, Status: "active",
			},
			want: ErrInvalidCredential,
		},
		{
			name: "wrong credential Exchange",
			mutate: func(value *store.TradingAccountRecord) {
				setLive(value, exchange.AccountEnvironmentTestnet, "secret-1")
			},
			secret: ExchangeSecret{
				SecretID: "secret-1", Category: "exchange",
				Exchange: exchange.ExchangeOKX, Status: "active",
			},
			want: ErrInvalidCredential,
		},
		{
			name: "inactive credential",
			mutate: func(value *store.TradingAccountRecord) {
				setLive(value, exchange.AccountEnvironmentTestnet, "secret-1")
			},
			secret: ExchangeSecret{
				SecretID: "secret-1", Category: "exchange",
				Exchange: exchange.ExchangeBinance, Status: "disabled",
			},
			want: ErrInvalidCredential,
		},
		{
			name:   "SPOT rejects margin",
			mutate: func(value *store.TradingAccountRecord) { value.MarginMode = string(exchange.MarginModeCross) },
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name: "SPOT rejects leverage",
			mutate: func(value *store.TradingAccountRecord) {
				value.LeverageSettings = store.LeverageSettings{"BTC-USDT": "2"}
			},
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
		{
			name: "SWAP requires CROSS",
			mutate: func(value *store.TradingAccountRecord) {
				value.Markets = []string{string(exchange.MarketTypeSwap)}
			},
			secret: validSecret(),
			want:   tradingaccount.ErrInvalidAccount,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := validAccount()
			if tt.mutate != nil {
				tt.mutate(&value)
			}
			db := openTestAccountStore(t)
			secrets := &fakeSecrets{secret: tt.secret}
			service := Service{Store: db, Secrets: secrets, Inspector: okInspector}

			_, err := service.Create(context.Background(), value)
			if !errors.Is(err, tt.want) {
				t.Fatalf("Create() error = %v, want %v", err, tt.want)
			}
			if got := accountCount(t, db); got != tt.wantWrites {
				t.Fatalf("Create() rows = %d, want %d", got, tt.wantWrites)
			}
		})
	}
}

func TestCreateDoesNotAliasSameNameAcrossExecutionModes(t *testing.T) {
	db := openTestAccountStore(t)
	paper := validAccount()
	seedAccount(t, db, paper)

	live := paper
	live.TradingAccountID = "account-live"
	setLive(&live, exchange.AccountEnvironmentTestnet, "secret-1")
	secrets := &fakeSecrets{secret: validSecret()}
	service := Service{Store: db, Secrets: secrets, Inspector: okInspector}

	_, err := service.Create(context.Background(), live)
	require.ErrorIs(t, err, store.ErrNameTaken)
	got, err := db.GetTradingAccountByID(context.Background(), paper.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, string(exchange.ExecutionModePaper), got.ExecutionMode)
	require.Equal(t, int64(1), accountCount(t, db))
}

func TestCreateProductionAccountIsRejectedWhileLiveTradingIsDisabled(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	secrets := &fakeSecrets{secret: validSecret()}
	service := Service{Store: db, Secrets: secrets, Inspector: okInspector}

	_, err := service.Create(context.Background(), value)
	require.ErrorIs(t, err, ErrLiveTradingDisabled)
	require.Zero(t, secrets.getCalls)
	require.Zero(t, accountCount(t, db))
}

func TestCreateProductionAccountWhenLiveTradingIsEnabled(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	service := Service{
		Inspector:          okInspector,
		Store:              db,
		Secrets:            &fakeSecrets{secret: validSecret()},
		LiveTradingEnabled: true,
	}

	_, err := service.Create(context.Background(), value)
	require.NoError(t, err)
	require.Equal(t, int64(1), accountCount(t, db))
}

func TestCreatePaperAccountDoesNotRequireSecretSource(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	value.CredentialSecretID = ""
	service := Service{Store: db}

	got, err := service.Create(context.Background(), value)
	require.NoError(t, err)
	require.Empty(t, got.CredentialSecretID)
	require.Equal(t, int64(1), accountCount(t, db))
}

func TestUpdateChangesOnlyExplicitMutableFields(t *testing.T) {
	db := openTestAccountStore(t)
	before := validSwapAccount()
	setLive(&before, exchange.AccountEnvironmentTestnet, "secret-1")
	seedAccount(t, db, before)
	service := Service{Store: db, Secrets: &fakeSecrets{secret: validSecret()}, Inspector: okInspector}
	name := "renamed"

	got, err := service.Update(context.Background(), UpdateCommand{
		TradingAccountID: before.TradingAccountID,
		Name:             &name,
	})
	require.NoError(t, err)
	require.Equal(t, name, got.Name)
	if got.Exchange != before.Exchange ||
		!slices.Equal(got.Markets, before.Markets) ||
		got.ExecutionMode != before.ExecutionMode ||
		got.CredentialSecretID != before.CredentialSecretID ||
		got.SettlementAsset != before.SettlementAsset ||
		got.MarginMode != before.MarginMode {
		t.Fatalf("Update() changed immutable or unspecified fields: before=%+v after=%+v", before, got)
	}
}

func TestUpdateEnablingProductionAccountIsRejectedWhileLiveTradingIsDisabled(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	value.Status = string(exchange.AccountStatusDisabled)
	seedAccount(t, db, value)
	status := exchange.AccountStatusEnabled
	service := Service{
		Store:   db,
		Secrets: &fakeSecrets{secret: validSecret()},
	}

	_, err := service.Update(context.Background(), UpdateCommand{
		TradingAccountID: value.TradingAccountID,
		Status:           &status,
	})
	require.ErrorIs(t, err, ErrLiveTradingDisabled)
	stored, err := db.GetTradingAccountByID(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, string(exchange.AccountStatusDisabled), stored.Status)
}

func TestUpdateDisablingProductionAccountIsAllowedWhileLiveTradingIsDisabled(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	value.Status = string(exchange.AccountStatusEnabled)
	seedAccount(t, db, value)
	status := exchange.AccountStatusDisabled
	service := Service{Store: db}

	got, err := service.Update(context.Background(), UpdateCommand{
		TradingAccountID: value.TradingAccountID,
		Status:           &status,
	})
	require.NoError(t, err)
	require.Equal(t, string(exchange.AccountStatusDisabled), got.Status)
}

func TestExecutionEligibilityUsesCurrentSessionState(t *testing.T) {
	tests := []struct {
		name    string
		status  exchange.AccountStatus
		ready   bool
		wantErr bool
	}{
		{name: "enabled ready", status: exchange.AccountStatusEnabled, ready: true},
		{name: "disabled", status: exchange.AccountStatusDisabled, ready: true, wantErr: true},
		{name: "not ready", status: exchange.AccountStatusEnabled, ready: false, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openTestAccountStore(t)
			value := validAccount()
			value.Status = string(tt.status)
			value.Ready = true // 持久化的同步状态就绪，由会话状态决定当前是否可交易
			seedAccount(t, db, value)
			service := Service{
				Store:        db,
				SessionState: fakeSessionState{ready: tt.ready},
			}

			_, err := service.ExecutionEligibility(context.Background(), value.TradingAccountID)
			if tt.wantErr {
				require.ErrorIs(t, err, tradingaccount.ErrAccountNotExecutable)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// 私有流的持仓/成交更新把持久化状态置为“等待完整同步”时，会话仍然就绪也不能放行：资金信息尚未同步。
func TestExecutionEligibilityRequiresPersistedSyncReadiness(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	value.Ready = false
	seedAccount(t, db, value)
	service := Service{Store: db, SessionState: fakeSessionState{ready: true}}

	_, err := service.ExecutionEligibility(context.Background(), value.TradingAccountID)
	require.ErrorIs(t, err, tradingaccount.ErrAccountNotExecutable)
}

func TestExecutionEligibilityRejectsMissingSessionState(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	value.Ready = true
	seedAccount(t, db, value)
	service := Service{Store: db}

	_, err := service.ExecutionEligibility(context.Background(), value.TradingAccountID)
	require.ErrorIs(t, err, ErrServiceNotConfigured)
}

func TestExecutionEligibilityRejectsProductionWhenLiveTradingDisabled(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	value.Ready = true
	seedAccount(t, db, value)
	service := Service{Store: db, SessionState: fakeSessionState{ready: true}}

	_, err := service.ExecutionEligibility(context.Background(), value.TradingAccountID)
	require.ErrorIs(t, err, ErrLiveTradingDisabled)

	service.LiveTradingEnabled = true
	_, err = service.ExecutionEligibility(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
}

func TestSetLeverageAndPauseUseCommandSpecificWrites(t *testing.T) {
	db := openTestAccountStore(t)
	value := validSwapAccount()
	setLive(&value, exchange.AccountEnvironmentTestnet, "secret-1")
	seedAccount(t, db, value)
	service := Service{Store: db}

	err := service.SetLeverage(
		context.Background(),
		value.TradingAccountID,
		"ETH-USDT-SWAP",
		exchange.NewSymbolKey(exchange.MarketTypeSwap, "ETH-USDT"),
		shared.MustDecimal("3"),
	)
	require.NoError(t, err)
	stored, err := db.GetTradingAccountByID(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "3", stored.LeverageSettings["ETH-USDT-SWAP"])
	require.Equal(t, "5", stored.LeverageSettings["BTC-USDT"])
}

func setLive(value *store.TradingAccountRecord, env exchange.AccountEnvironment, secretID string) {
	value.ExecutionMode = string(exchange.ExecutionModeLive)
	value.Environment = string(env)
	value.CredentialSecretID = secretID
	value.PaperConfig = nil
}

func validAccount() store.TradingAccountRecord {
	return store.TradingAccountRecord{
		TradingAccountID:   "account-1",
		SpaceID:            "space-1",
		Name:               "main",
		Exchange:           string(exchange.ExchangeBinance),
		Markets:            []string{string(exchange.MarketTypeSpot)},
		ExecutionMode:      string(exchange.ExecutionModePaper),
		Environment:        string(exchange.AccountEnvironmentPaper),
		CredentialSecretID: "secret-1",
		PaperConfig: &store.PaperAccountConfigRecord{
			SpaceID:            "space-1",
			TradingAccountID:   "account-1",
			InitialBalance:     "100000",
			MakerFeeRate:       "0",
			TakerFeeRate:       "0",
			SlippageBPS:        "0",
			OrderRetentionDays: tradingaccount.DefaultOrderRetentionDays,
		},
		SettlementAsset: "USDT",
		Status:          string(exchange.AccountStatusEnabled),
	}
}

func validSwapAccount() store.TradingAccountRecord {
	value := validAccount()
	value.Markets = []string{string(exchange.MarketTypeSwap)}
	value.MarginMode = string(exchange.MarginModeCross)
	value.LeverageSettings = store.LeverageSettings{
		"BTC-USDT": "5",
	}
	return value
}

func validSecret() ExchangeSecret {
	return ExchangeSecret{
		SecretID: "secret-1", Category: "exchange",
		Exchange: exchange.ExchangeBinance, Status: "active",
	}
}

// okInspector 对任何密钥都检测通过：币安记为普通账户、OKX 记为统一账户，两个市场都能开通。
var okInspector = &fakeInspector{}

type fakeInspector struct {
	// result 非空时返回它；err 非空时返回错误。
	result  *exchange.Inspection
	err     error
	calls   []exchange.InspectRequest
	onCheck func()
}

func (f *fakeInspector) Inspect(_ context.Context, name exchange.Exchange, request exchange.InspectRequest) (exchange.Inspection, error) {
	f.calls = append(f.calls, request)
	if f.onCheck != nil {
		f.onCheck()
	}
	if f.err != nil {
		return exchange.Inspection{}, f.err
	}
	if f.result != nil {
		return *f.result, nil
	}
	mode := exchange.AccountModeBinanceStandard
	if name == exchange.ExchangeOKX {
		mode = exchange.AccountModeOKXUnified
	}
	return exchange.Inspection{
		Exchange: name, Environment: request.Environment, AccountMode: mode,
		CanTradeSpot: true, CanTradeSwap: true, UniversalTransfer: true,
		AvailableMarkets: []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		InspectedAt:      time.Now().UTC(),
	}, nil
}

type fakeSecrets struct {
	secret   ExchangeSecret
	err      error
	getCalls int
}

func (f *fakeSecrets) GetExchangeSecret(
	_ context.Context,
	_ string,
) (ExchangeSecret, error) {
	f.getCalls++
	return f.secret, f.err
}

type fakeSessionState struct{ ready bool }

func (f fakeSessionState) ReadyFor(store.TradingAccountRecord) bool { return f.ready }
func (f fakeSessionState) Invalidate(string)                        {}

func TestApplyUpdateReplacesCredential(t *testing.T) {
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentTestnet, "secret-a")
	next := "secret-b"
	applyUpdate(&value, UpdateCommand{CredentialSecretID: &next})
	require.Equal(t, "secret-b", value.CredentialSecretID)
}

func liveCredentialAccount(id string, name exchange.Exchange, market exchange.MarketType) store.TradingAccountRecord {
	value := validAccount()
	if market == exchange.MarketTypeSwap {
		value = validSwapAccount()
	}
	value.TradingAccountID, value.Name, value.Exchange = id, id, string(name)
	setLive(&value, exchange.AccountEnvironmentTestnet, "secret-1")
	value.Status = string(exchange.AccountStatusEnabled)
	return value
}

func TestRejectDuplicateCredentialIsUnconditional(t *testing.T) {
	ctx := context.Background()
	db := openTestAccountStore(t)
	service := Service{Store: db}

	for _, name := range []exchange.Exchange{exchange.ExchangeBinance, exchange.ExchangeOKX} {
		existing := liveCredentialAccount(string(name)+"-spot", name, exchange.MarketTypeSpot)
		seedAccount(t, db, existing)

		// 一把密钥只能对应一个执行账户：不管交易所、也不管市场是否相同。账户同时做现货和合约。
		for _, market := range []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap} {
			err := service.rejectDuplicateCredential(ctx, liveCredentialAccount(string(name)+"-second", name, market))
			require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount, "%s %s", name, market)
			require.Contains(t, err.Error(), existing.Name)
		}
	}

	// 不同密钥、账户自身、不同环境都不算重复。
	binance, err := db.GetTradingAccountByID(ctx, "binance-spot")
	require.NoError(t, err)
	other := liveCredentialAccount("binance-other", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&other, exchange.AccountEnvironmentTestnet, "secret-2")
	require.NoError(t, service.rejectDuplicateCredential(ctx, other))
	require.NoError(t, service.rejectDuplicateCredential(ctx, binance))
	production := liveCredentialAccount("binance-production", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&production, exchange.AccountEnvironmentProduction, "secret-1")
	require.NoError(t, service.rejectDuplicateCredential(ctx, production))

	// 停用的账户不占用密钥，重新启用时才检查。
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountConfiguration(binance.SpaceID, binance.TradingAccountID, store.TradingAccountConfiguration{
			Name: binance.Name, CredentialSecretID: binance.CredentialSecretID,
			SettlementAsset: binance.SettlementAsset, MarginMode: binance.MarginMode, Status: "DISABLED",
		})
	}))
	require.NoError(t, service.rejectDuplicateCredential(ctx, liveCredentialAccount("binance-again", exchange.ExchangeBinance, exchange.MarketTypeSpot)))
}

// encodeInspectionWithUID 构造一份只带 ExchangeUID 的检测结果 JSON，模拟 inspectForSave 写回账户的
// InspectionJSON；rejectDuplicateExchangeUID 只看这个字段。
func encodeInspectionWithUID(t *testing.T, uid string) string {
	t.Helper()
	encoded, err := exchange.Inspection{ExchangeUID: uid, InspectedAt: time.Now().UTC()}.Encode()
	require.NoError(t, err)
	return encoded
}

// checkDuplicateUID 在事务里调 rejectDuplicateExchangeUID：生产代码必须在写库事务内调用
// （没有数据库唯一索引兜底，只能靠事务内查、写之间不被并发事务插队保证不重复），测试照着同样的方式调。
func checkDuplicateUID(t *testing.T, db *store.Store, value store.TradingAccountRecord) error {
	t.Helper()
	return db.Transaction(context.Background(), func(tx *store.Tx) error {
		return rejectDuplicateExchangeUID(tx, value)
	})
}

func TestRejectDuplicateExchangeUIDCatchesSameRealAccountBehindDifferentCredential(t *testing.T) {
	db := openTestAccountStore(t)

	existing := liveCredentialAccount("binance-spot", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	existing.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	seedAccount(t, db, existing)

	// 换了一把密钥（CredentialSecretID 不同），但背后是交易所上同一个真实账户（UID 相同）：
	// rejectDuplicateCredential 按密钥记录判不出来，必须靠 UID 兜底。
	same := liveCredentialAccount("binance-second", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&same, exchange.AccountEnvironmentTestnet, "secret-2")
	same.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	err := checkDuplicateUID(t, db, same)
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)
	require.Contains(t, err.Error(), existing.Name)

	// 同一个 UID 但市场不同（比如一个开现货、一个开合约）照样算重复：一个真实账户不能拆成两个执行账户。
	differentMarket := liveCredentialAccount("binance-swap", exchange.ExchangeBinance, exchange.MarketTypeSwap)
	setLive(&differentMarket, exchange.AccountEnvironmentTestnet, "secret-6")
	differentMarket.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	err = checkDuplicateUID(t, db, differentMarket)
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)

	// 自己（同一个 TradingAccountID）正常换密钥、UID 不变，不能把自己判成重复。
	require.NoError(t, checkDuplicateUID(t, db, existing))

	// UID 不同（是两个不同的真实账户）不算重复。
	different := liveCredentialAccount("binance-third", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&different, exchange.AccountEnvironmentTestnet, "secret-3")
	different.InspectionJSON = encodeInspectionWithUID(t, "uid-2")
	require.NoError(t, checkDuplicateUID(t, db, different))

	// UID 读不到（这把密钥没调通 /api/v3/account）不参与去重，不能拦；两个都读不到 UID 的账户也不能互判重复。
	unknown := liveCredentialAccount("binance-fourth", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&unknown, exchange.AccountEnvironmentTestnet, "secret-4")
	require.NoError(t, checkDuplicateUID(t, db, unknown))
	seedAccount(t, db, unknown)
	unknown2 := liveCredentialAccount("binance-fourth-b", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&unknown2, exchange.AccountEnvironmentTestnet, "secret-4b")
	require.NoError(t, checkDuplicateUID(t, db, unknown2))

	// 不同环境（测试网 vs 生产）不算重复。
	production := liveCredentialAccount("binance-fifth", exchange.ExchangeBinance, exchange.MarketTypeSpot)
	setLive(&production, exchange.AccountEnvironmentProduction, "secret-5")
	production.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	require.NoError(t, checkDuplicateUID(t, db, production))

	// 不同交易所碰巧用了同一个 UID 字符串不算重复（各交易所的 UID 命名空间互相独立）。
	okxSameUIDString := liveCredentialAccount("okx-spot", exchange.ExchangeOKX, exchange.MarketTypeSpot)
	setLive(&okxSameUIDString, exchange.AccountEnvironmentTestnet, "secret-7")
	okxSameUIDString.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	require.NoError(t, checkDuplicateUID(t, db, okxSameUIDString))

	// 停用的账户不占用 UID：existing 停用后，另一个账户用同样的 UID 不再算重复。
	require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateTradingAccountConfiguration(existing.SpaceID, existing.TradingAccountID, store.TradingAccountConfiguration{
			Name: existing.Name, CredentialSecretID: existing.CredentialSecretID,
			SettlementAsset: existing.SettlementAsset, MarginMode: existing.MarginMode, Status: "DISABLED",
		})
	}))
	require.NoError(t, checkDuplicateUID(t, db, same))
}

func TestCreateAcceptsMultiMarketAccount(t *testing.T) {
	value := validAccount()
	value.Markets = []string{string(exchange.MarketTypeSpot), string(exchange.MarketTypeSwap)}
	value.MarginMode = string(exchange.MarginModeCross)
	value.LeverageSettings = store.LeverageSettings{"*": "1"}

	created, err := (&Service{Store: openTestAccountStore(t)}).Create(context.Background(), value)

	require.NoError(t, err)
	require.Equal(t, value.Markets, created.Markets)
}

func TestUpdateRejectsDisablingAccountStillInLogicalAccount(t *testing.T) {
	ctx := context.Background()
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	value.Status = string(exchange.AccountStatusEnabled)
	seedAccount(t, db, value)
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: value.SpaceID, LogicalAccountID: "logical-1", Name: "组合一",
			Environment: "PRODUCTION", SettlementAsset: "USDT", PauseReason: "configure",
		}); err != nil {
			return err
		}
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: value.SpaceID, LogicalAccountID: "logical-1", TradingAccountID: value.TradingAccountID, Enabled: true, Priority: 1,
		})
	}))
	status := exchange.AccountStatusDisabled
	service := Service{Store: db}

	_, err := service.Update(ctx, UpdateCommand{TradingAccountID: value.TradingAccountID, Status: &status})
	require.ErrorIs(t, err, ErrAccountInLogicalAccount)
	require.Contains(t, err.Error(), "组合一")
	stored, err := db.GetTradingAccountByID(ctx, value.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "ENABLED", stored.Status)

	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.DeleteLogicalAccountMember(value.SpaceID, "logical-1", value.TradingAccountID)
	}))
	updated, err := service.Update(ctx, UpdateCommand{TradingAccountID: value.TradingAccountID, Status: &status})
	require.NoError(t, err)
	require.Equal(t, "DISABLED", updated.Status)
}

// 前置归属校验通过后、进入写库事务前账户被加入组合：写库事务内复查必须拦截停用。
func TestUpdateDisableRechecksMembershipInTransaction(t *testing.T) {
	ctx := context.Background()
	db := openTestAccountStore(t)
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentTestnet, "secret-1")
	value.Status = string(exchange.AccountStatusEnabled)
	seedAccount(t, db, value)
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: value.SpaceID, LogicalAccountID: "logical-1", Name: "组合一",
			Environment: "TESTNET", SettlementAsset: "USDT", PauseReason: "configure",
		})
	}))

	// 在前置校验之后、写库事务之前的检测钩子里写入成员，稳定复现锁前校验失效的窗口。
	inspector := &fakeInspector{
		onCheck: func() {
			require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
				return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
					SpaceID: value.SpaceID, LogicalAccountID: "logical-1",
					TradingAccountID: value.TradingAccountID, Enabled: true, Priority: 1,
				})
			}))
		},
	}
	nextSecret := "secret-2"
	disabled := exchange.AccountStatusDisabled
	service := Service{
		Store: db,
		Secrets: &fakeSecrets{secret: ExchangeSecret{
			SecretID: nextSecret, Category: "exchange",
			Exchange: exchange.ExchangeBinance, Status: "active",
		}},
		Inspector: inspector,
	}

	_, err := service.Update(ctx, UpdateCommand{
		TradingAccountID:   value.TradingAccountID,
		CredentialSecretID: &nextSecret,
		Status:             &disabled,
	})
	require.ErrorIs(t, err, ErrAccountInLogicalAccount)
	require.Contains(t, err.Error(), "组合一")

	stored, err := db.GetTradingAccountByID(ctx, value.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, string(exchange.AccountStatusEnabled), stored.Status)
	require.Equal(t, "secret-1", stored.CredentialSecretID)
}

type noopAccountSyncer struct{}

func (noopAccountSyncer) SyncAccount(context.Context, string) error { return nil }

// 停用实盘账户与并发加入组合：无论调度顺序如何，归属校验都不能被绕过，绝不能出现“已停用仍在组合中”。
func TestUpdateDisableAndAddMemberConcurrentNeverBypassMembershipCheck(t *testing.T) {
	ctx := context.Background()
	db := openTestAccountStore(t)
	now := time.Unix(1_700_000_000, 0)
	accountSvc := Service{Store: db}
	logicalSvc := logicalapp.Service{
		Store:  db,
		Syncer: noopAccountSyncer{},
		Now:    func() time.Time { return now },
	}
	disabled := exchange.AccountStatusDisabled

	for i := range 20 {
		accountID := fmt.Sprintf("live-%d", i)
		logicalID := fmt.Sprintf("logical-%d", i)
		value := validAccount()
		value.TradingAccountID = accountID
		value.Name = accountID
		setLive(&value, exchange.AccountEnvironmentTestnet, fmt.Sprintf("secret-%d", i))
		value.Status = string(exchange.AccountStatusEnabled)
		require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
			if err := tx.CreateTradingAccount(value); err != nil {
				return err
			}
			if err := tx.UpdateTradingAccountReadiness(value.SpaceID, accountID, true, now.UnixMilli(), ""); err != nil {
				return err
			}
			return tx.CreateLogicalAccount(store.LogicalAccountRecord{
				SpaceID: value.SpaceID, LogicalAccountID: logicalID, Name: logicalID,
				Environment: "TESTNET", SettlementAsset: "USDT", PauseReason: "configure",
			})
		}))

		start := make(chan struct{})
		var disableErr, addErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, disableErr = accountSvc.Update(ctx, UpdateCommand{
				TradingAccountID: accountID,
				Status:           &disabled,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, addErr = logicalSvc.AddMember(ctx, logicalapp.AddMemberCommand{
				SpaceID: value.SpaceID, LogicalAccountID: logicalID,
				TradingAccountID: accountID, Enabled: true, Priority: 1,
			})
		}()
		close(start)
		wg.Wait()

		require.False(t, disableErr == nil && addErr == nil, "停用和并发加成员绝不能同时成功")
		stored, err := db.GetTradingAccountByID(ctx, accountID)
		require.NoError(t, err)
		_, _, memberErr := db.FindLogicalAccountMembership(ctx, value.SpaceID, accountID)
		inLogical := memberErr == nil
		if memberErr != nil {
			require.ErrorIs(t, memberErr, gorm.ErrRecordNotFound)
		}
		require.False(t, stored.Status == string(exchange.AccountStatusDisabled) && inLogical,
			"已停用的账户绝不能留在组合里")
		if inLogical {
			require.ErrorIs(t, disableErr, ErrAccountInLogicalAccount)
		}
	}
}

// 实盘永续账户的结算资产只能是 USDT：建户时拒绝且不落库，现货账户不受这条限制。
func TestCreateRejectsLiveSwapAccountWithNonUSDTSettlement(t *testing.T) {
	db := openTestAccountStore(t)
	service := Service{Store: db, Secrets: &fakeSecrets{secret: validSecret()}, Inspector: okInspector}

	value := validSwapAccount()
	setLive(&value, exchange.AccountEnvironmentTestnet, "secret-1")
	value.SettlementAsset = "USDC"
	_, err := service.Create(context.Background(), value)
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)
	require.ErrorContains(t, err, "SWAP 账户结算资产必须为 USDT")
	require.Zero(t, accountCount(t, db))

	spot := validAccount()
	spot.SettlementAsset = "USDC"
	require.NoError(t, spot.Validate())
}

// 实盘永续账户改结算资产：改成 USDC 被拒，库里仍是 USDT。
func TestUpdateRejectsLiveSwapAccountChangingSettlementToNonUSDT(t *testing.T) {
	db := openTestAccountStore(t)
	value := validSwapAccount()
	setLive(&value, exchange.AccountEnvironmentTestnet, "secret-1")
	seedAccount(t, db, value)
	service := Service{Store: db, Secrets: &fakeSecrets{secret: validSecret()}, Inspector: okInspector}

	asset := "USDC"
	_, err := service.Update(context.Background(), UpdateCommand{
		TradingAccountID: value.TradingAccountID, SettlementAsset: &asset,
	})
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)
	stored, err := db.GetTradingAccount(context.Background(), value.SpaceID, value.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "USDT", stored.SettlementAsset)
}
