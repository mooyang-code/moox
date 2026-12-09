package account

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func liveProductionAccount() store.TradingAccountRecord {
	value := validAccount()
	setLive(&value, exchange.AccountEnvironmentProduction, "secret-1")
	return value
}

func inspectingService(db *store.Store, inspector Inspector, secret ExchangeSecret) *Service {
	return &Service{
		Store: db, Secrets: &fakeSecrets{secret: secret}, Inspector: inspector,
		LiveTradingEnabled: true,
		Now:                func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) },
	}
}

func mustAccount(t *testing.T, db *store.Store, id string) store.TradingAccountRecord {
	t.Helper()
	got, err := db.GetTradingAccountByID(context.Background(), id)
	require.NoError(t, err)
	return got
}

func TestCreateLiveAccountWritesInspectedModeAndResult(t *testing.T) {
	db, inspector := openTestAccountStore(t), &fakeInspector{}
	created, err := inspectingService(db, inspector, validSecret()).Create(context.Background(), liveProductionAccount())
	require.NoError(t, err)
	require.Equal(t, string(exchange.AccountModeBinanceStandard), created.AccountMode)
	require.NotEmpty(t, created.InspectionJSON)
	inspection, err := exchange.ParseInspection(mustAccount(t, db, created.TradingAccountID).InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, exchange.AccountModeBinanceStandard, inspection.AccountMode)
	require.Len(t, inspector.calls, 1)
	require.Equal(t, []exchange.MarketType{exchange.MarketTypeSpot}, inspector.calls[0].Markets)
}

func TestCreateLiveAccountWithBlockersIsRejectedWithoutWrite(t *testing.T) {
	db := openTestAccountStore(t)
	inspector := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		CanWithdraw: true, CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	_, err := inspectingService(db, inspector, validSecret()).Create(context.Background(), liveProductionAccount())
	require.ErrorIs(t, err, ErrInspectionBlocked)
	require.Contains(t, err.Error(), "提现")
	require.Zero(t, accountCount(t, db))
}

func TestCreateLiveAccountWhenInspectionIsInconclusiveIsRejectedWithoutWrite(t *testing.T) {
	db := openTestAccountStore(t)
	inspector := &fakeInspector{err: errors.Join(exchange.ErrInspectionInconclusive, errors.New("timeout"))}
	_, err := inspectingService(db, inspector, validSecret()).Create(context.Background(), liveProductionAccount())
	require.ErrorIs(t, err, ErrInspectionUnavailable)
	require.Zero(t, accountCount(t, db))
}

func TestCreateLiveAccountRejectsReadOnlyCredential(t *testing.T) {
	db := openTestAccountStore(t)
	secret := validSecret()
	secret.ExtraConfig = `{"readonly":"true"}`
	_, err := inspectingService(db, &fakeInspector{}, secret).Create(context.Background(), liveProductionAccount())
	require.ErrorIs(t, err, ErrReadOnlyCredential)
	require.Zero(t, accountCount(t, db))
}

func TestCreateLiveAccountWithoutInspectorIsRejected(t *testing.T) {
	db := openTestAccountStore(t)
	service := inspectingService(db, nil, validSecret())
	service.Inspector = nil
	_, err := service.Create(context.Background(), liveProductionAccount())
	require.ErrorIs(t, err, ErrServiceNotConfigured)
}

func TestCreatePaperAccountSkipsInspection(t *testing.T) {
	db, inspector := openTestAccountStore(t), &fakeInspector{}
	_, err := inspectingService(db, inspector, validSecret()).Create(context.Background(), validAccount())
	require.NoError(t, err)
	require.Empty(t, inspector.calls)
}

func TestUpdateCredentialRequiresPassingInspectionAndStoresResult(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.AccountMode = string(exchange.AccountModeBinanceStandard)
	seedAccount(t, db, value)
	next := "secret-2"
	secret := validSecret()
	secret.SecretID = next

	inspector := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinancePortfolioMargin,
		CanTradeSpot: true, CanTradeSwap: true, InspectedAt: time.Now().UTC(),
	}}
	service := inspectingService(db, inspector, secret)
	updated, err := service.Update(context.Background(), UpdateCommand{TradingAccountID: value.TradingAccountID, CredentialSecretID: &next})
	require.NoError(t, err)
	require.Equal(t, string(exchange.AccountModeBinancePortfolioMargin), updated.AccountMode)
	require.NotEmpty(t, updated.InspectionJSON)

	// 新密钥检测发现阻断项：不保存。
	blocked := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		CanWithdraw: true, CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	third := "secret-3"
	secret.SecretID = third
	_, err = inspectingService(db, blocked, secret).Update(context.Background(), UpdateCommand{TradingAccountID: value.TradingAccountID, CredentialSecretID: &third})
	require.ErrorIs(t, err, ErrInspectionBlocked)
	require.Equal(t, next, mustAccount(t, db, value.TradingAccountID).CredentialSecretID)
}

func TestReinspectKeepsLastResultOnTransportErrorAndCountsFailures(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.AccountMode = string(exchange.AccountModeBinanceStandard)
	good := exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		CanTradeSpot: true, InspectedAt: time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC),
	}
	encoded, err := good.Encode()
	require.NoError(t, err)
	value.InspectionJSON = encoded
	seedAccount(t, db, value)

	failing := &fakeInspector{err: errors.Join(exchange.ErrInspectionInconclusive, errors.New("HTTP 503"))}
	service := inspectingService(db, failing, validSecret())
	for i := 1; i <= 6; i++ {
		result, err := service.Reinspect(context.Background(), value.TradingAccountID)
		require.NoError(t, err)
		require.True(t, result.Inconclusive)
		require.False(t, result.Blocked, "传输错误不触发阻断")
		require.False(t, result.ModeChanged)
		require.Equal(t, i, result.Inspection.ConsecutiveFailures)
	}
	// 会话绑定时的立即复查失败不计入连续失败次数。
	uncounted, err := service.ReinspectUncounted(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, uncounted.Inconclusive)
	require.Equal(t, 6, uncounted.Inspection.ConsecutiveFailures)
	stored := mustAccount(t, db, value.TradingAccountID)
	kept, err := exchange.ParseInspection(stored.InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, 6, kept.ConsecutiveFailures)
	require.Equal(t, exchange.AccountModeBinanceStandard, kept.AccountMode, "保留上次的账户类型")
	require.True(t, kept.InspectedAt.Equal(good.InspectedAt), "保留上次的检测时间")
	require.Equal(t, string(exchange.AccountModeBinanceStandard), stored.AccountMode)

	// 检测成功后失败计数清零。
	recovered := inspectingService(db, &fakeInspector{}, validSecret())
	result, err := recovered.Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.False(t, result.Inconclusive)
	require.Zero(t, result.Inspection.ConsecutiveFailures)
	after, err := exchange.ParseInspection(mustAccount(t, db, value.TradingAccountID).InspectionJSON)
	require.NoError(t, err)
	require.Zero(t, after.ConsecutiveFailures)
}

func TestReinspectReportsModeChangeAndBlockers(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.AccountMode = string(exchange.AccountModeBinanceStandard)
	seedAccount(t, db, value)

	changed := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinancePortfolioMargin,
		CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	result, err := inspectingService(db, changed, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, result.ModeChanged)
	require.Equal(t, exchange.AccountModeBinanceStandard, result.PreviousMode)
	require.Equal(t, string(exchange.AccountModeBinancePortfolioMargin), mustAccount(t, db, value.TradingAccountID).AccountMode)

	withdraw := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinancePortfolioMargin,
		CanWithdraw: true, CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	result, err = inspectingService(db, withdraw, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, result.Blocked)
	require.False(t, result.ModeChanged)
	// 阻断项写进账户后，账户不再满足下单条件。
	account := mustAccount(t, db, value.TradingAccountID)
	account.Ready = true
	require.ErrorIs(t, account.ExecutionEligibility(), tradingaccount.ErrAccountNotExecutable)
}

func TestReinspectRejectsPaperAccount(t *testing.T) {
	db := openTestAccountStore(t)
	value := validAccount()
	seedAccount(t, db, value)
	_, err := inspectingService(db, &fakeInspector{}, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)
}

// 交易所拒绝了密钥（鉴权类错误）时没能读出账户类型：已有账户的类型沿用，不能被清空，也不算类型变化；阻断项照常生效。
func TestReinspectKeepsAccountModeWhenCredentialIsRejected(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.AccountMode = string(exchange.AccountModeBinancePortfolioMargin)
	seedAccount(t, db, value)

	rejected := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, CredentialRejected: "交易所返回鉴权类错误 -2015", InspectedAt: time.Now().UTC(),
	}}
	result, err := inspectingService(db, rejected, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, result.Blocked, "密钥被拒绝是阻断项")
	require.False(t, result.ModeChanged)
	got := mustAccount(t, db, value.TradingAccountID)
	require.Equal(t, string(exchange.AccountModeBinancePortfolioMargin), got.AccountMode)
	stored, err := exchange.ParseInspection(got.InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, exchange.AccountModeBinancePortfolioMargin, stored.AccountMode, "检测结果里的类型也要沿用")

	// 已有统一账户在 papi、fapi 都被拒绝时会被判成“疑似统一账户旧密钥”（类型记作普通账户）：同样沿用原类型。
	suspected := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		PortfolioMarginSuspected: true, CanTradeSpot: true, CanTradeSwap: true, InspectedAt: time.Now().UTC(),
	}}
	result, err = inspectingService(db, suspected, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, result.Blocked)
	require.False(t, result.ModeChanged)
	require.Equal(t, string(exchange.AccountModeBinancePortfolioMargin), mustAccount(t, db, value.TradingAccountID).AccountMode)

	// 第一次检测（账户还没有类型）：照常写入检测出的类型，不是“变化”。
	fresh := liveProductionAccount()
	fresh.TradingAccountID = "account-2"
	fresh.Name = "main-2"
	fresh.CredentialSecretID = "secret-2"
	seedAccount(t, db, fresh)
	freshSecret := validSecret()
	freshSecret.SecretID = "secret-2"
	result, err = inspectingService(db, &fakeInspector{}, freshSecret).Reinspect(context.Background(), fresh.TradingAccountID)
	require.NoError(t, err)
	require.False(t, result.ModeChanged)
	require.Equal(t, string(exchange.AccountModeBinanceStandard), mustAccount(t, db, fresh.TradingAccountID).AccountMode)
}

// 密钥被拒绝时同样不能让 UID 判重失效：常见流程是用户先在交易所停用旧密钥再回系统换密钥，这中间的一次
// 定期复查会先碰到“密钥被拒绝”，不能把已经记下的 ExchangeUID 冲成空串，否则紧接着换新密钥建账户时
// rejectDuplicateExchangeUID 读到的是空 UID，判重直接失效。
func TestReinspectKeepsExchangeUIDWhenCredentialIsRejected(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	seeded, err := exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		ExchangeUID: "uid-1", CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}.Encode()
	require.NoError(t, err)
	value.InspectionJSON, value.AccountMode = seeded, string(exchange.AccountModeBinanceStandard)
	seedAccount(t, db, value)

	rejected := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, CredentialRejected: "交易所返回鉴权类错误 -2015", InspectedAt: time.Now().UTC(),
	}}
	_, err = inspectingService(db, rejected, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	stored, err := exchange.ParseInspection(mustAccount(t, db, value.TradingAccountID).InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, "uid-1", stored.ExchangeUID, "密钥被拒绝不能把已经记下的 UID 冲掉")
}

// 同一把密钥（指纹没变）这次检测没能读出 UID（比如币安这次调 /api/v3/account 偶发限频）：沿用上次的 UID，
// 不能让一次偶发失败悄悄抹掉已经建立的去重保护。
func TestReinspectKeepsExchangeUIDWhenSameCredentialFailsToReadUIDThisTime(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	secret := validSecret()
	secret.KeyID = "key-unchanged"
	seeded, err := exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		ExchangeUID: "uid-1", CredentialFingerprint: exchange.CredentialFingerprint(secret.KeyID),
		CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}.Encode()
	require.NoError(t, err)
	value.InspectionJSON, value.AccountMode = seeded, string(exchange.AccountModeBinanceStandard)
	seedAccount(t, db, value)

	// 新一轮检测的账户类型、权限都读成功了（不是密钥被拒绝），只是这次恰好没读出 UID。
	degraded := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	_, err = inspectingService(db, degraded, secret).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	stored, err := exchange.ParseInspection(mustAccount(t, db, value.TradingAccountID).InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, "uid-1", stored.ExchangeUID, "同一把密钥这次没读到 UID，应该沿用上次的")
}

// 密钥真的换了（指纹变了）又没能读出新 UID：不能沿用旧密钥的 UID，必须留空，否则会把旧真实账户的 UID
// 错接到新密钥上，干扰去重判断。
func TestReinspectDropsExchangeUIDWhenCredentialFingerprintChangedAndNewUIDUnknown(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	seeded, err := exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		ExchangeUID: "uid-1", CredentialFingerprint: exchange.CredentialFingerprint("old-key"),
		CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}.Encode()
	require.NoError(t, err)
	value.InspectionJSON, value.AccountMode = seeded, string(exchange.AccountModeBinanceStandard)
	seedAccount(t, db, value)

	secret := validSecret()
	secret.KeyID = "new-key" // 指纹和上次不同：是真的换了一把密钥，不是同一把密钥偶发读失败。
	changedKey := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	_, err = inspectingService(db, changedKey, secret).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	stored, err := exchange.ParseInspection(mustAccount(t, db, value.TradingAccountID).InspectionJSON)
	require.NoError(t, err)
	require.Empty(t, stored.ExchangeUID, "指纹变了又没读到新 UID，不能沿用旧密钥的 UID")
}

// 签名检测没有结论、只测到时钟偏差（结果里账户类型为空）：在上次结果的基础上只更新时钟偏差、检测时间和阻断项，
// 权限字段不被清零，也不会因为写回账户类型而冒出“没有交易权限”等假阻断项。
func TestReinspectClockOnlyKeepsPreviousPermissions(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.AccountMode = string(exchange.AccountModeBinanceStandard)
	value.Markets = []string{string(exchange.MarketTypeSpot), string(exchange.MarketTypeSwap)}
	value.MarginMode = string(exchange.MarginModeCross)
	previous := exchange.Inspection{
		Exchange: exchange.ExchangeBinance, Environment: exchange.AccountEnvironmentProduction,
		AccountMode: exchange.AccountModeBinanceStandard, CanTradeSpot: true, CanTradeSwap: true, UniversalTransfer: true,
		InspectedAt: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC),
	}
	encoded, err := previous.Encode()
	require.NoError(t, err)
	value.InspectionJSON = encoded
	seedAccount(t, db, value)

	checkedAt := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	clockOnly := exchange.Inspection{
		Exchange: exchange.ExchangeBinance, Environment: exchange.AccountEnvironmentProduction,
		InspectedAt: checkedAt, ClockSkewMillis: 4000,
	}
	clockOnly.ApplyFindings(value.MarketTypes())
	result, err := inspectingService(db, &fakeInspector{result: &clockOnly}, validSecret()).Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, result.Blocked)
	require.False(t, result.ModeChanged)
	stored, err := exchange.ParseInspection(mustAccount(t, db, value.TradingAccountID).InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, exchange.AccountModeBinanceStandard, stored.AccountMode)
	require.True(t, stored.CanTradeSpot && stored.CanTradeSwap && stored.UniversalTransfer, "权限字段沿用上次结果")
	require.Equal(t, int64(4000), stored.ClockSkewMillis)
	require.True(t, stored.InspectedAt.Equal(checkedAt))
	blockers := stored.BlockersFor(value.MarketTypes())
	require.Len(t, blockers, 1, "只剩时钟偏差一项阻断")
	require.Equal(t, exchange.FindingClockSkew, blockers[0].Code)
	require.Equal(t, blockers, stored.Blockers)
}

// 检测结果记录被检测密钥的指纹（API Key 的哈希前缀，不存明文）。
func TestInspectionRecordsCredentialFingerprintWithoutPlaintext(t *testing.T) {
	db := openTestAccountStore(t)
	secret := validSecret()
	secret.KeyID = "my-api-key-plaintext"
	created, err := inspectingService(db, &fakeInspector{}, secret).Create(context.Background(), liveProductionAccount())
	require.NoError(t, err)
	inspection, err := exchange.ParseInspection(created.InspectionJSON)
	require.NoError(t, err)
	require.Equal(t, exchange.CredentialFingerprint("my-api-key-plaintext"), inspection.CredentialFingerprint)
	require.Len(t, inspection.CredentialFingerprint, 12)
	require.NotContains(t, created.InspectionJSON, "my-api-key-plaintext")
	require.NotEqual(t, exchange.CredentialFingerprint("another-key"), inspection.CredentialFingerprint)
}

// 复查最长要等十几秒：期间账户换了密钥，旧密钥的结果不能覆盖新密钥的。
func TestReinspectDiscardsResultWhenCredentialChangedDuringInspection(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.AccountMode = string(exchange.AccountModeBinanceStandard)
	seedAccount(t, db, value)
	service := inspectingService(db, &fakeInspector{}, validSecret())
	service.Inspector = inspectorFunc(func(ctx context.Context, name exchange.Exchange, request exchange.InspectRequest) (exchange.Inspection, error) {
		// 检测进行中，账户换了密钥。
		require.NoError(t, db.DBForTest().Exec(
			`UPDATE t_trading_accounts SET c_credential_secret_id = 'secret-2' WHERE c_trading_account_id = ?`,
			value.TradingAccountID,
		).Error)
		return (&fakeInspector{}).Inspect(ctx, name, request)
	})
	_, err := service.Reinspect(context.Background(), value.TradingAccountID)
	require.ErrorIs(t, err, store.ErrConflict)
	require.Contains(t, err.Error(), "换了密钥")
	require.Equal(t, "{}", mustAccount(t, db, value.TradingAccountID).InspectionJSON, "新密钥的账户没有被旧结果覆盖")
}

type inspectorFunc func(context.Context, exchange.Exchange, exchange.InspectRequest) (exchange.Inspection, error)

func (f inspectorFunc) Inspect(ctx context.Context, name exchange.Exchange, request exchange.InspectRequest) (exchange.Inspection, error) {
	return f(ctx, name, request)
}

// 存库、返回前端的失败说明不带请求串（可能含签名）和交易所响应体原文。
func TestInspectionFailureTextHasNoRawRequestOrBody(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	seedAccount(t, db, value)
	raw := &exchange.Error{
		Kind: exchange.ErrorTransportUnknown, HTTPStatus: 503, Code: "-1003",
		Err: errors.New(`Get "https://papi.binance.com/papi/v1/account?timestamp=1&signature=deadbeef": http 503: {"msg":"secret-body"}`),
	}
	service := inspectingService(db, &fakeInspector{err: errors.Join(exchange.ErrInspectionInconclusive, raw)}, validSecret())
	result, err := service.Reinspect(context.Background(), value.TradingAccountID)
	require.NoError(t, err)
	require.True(t, result.Inconclusive)
	for _, text := range []string{result.Inspection.LastFailure, result.Cause.Error(), mustAccount(t, db, value.TradingAccountID).InspectionJSON} {
		require.NotContains(t, text, "signature")
		require.NotContains(t, text, "secret-body")
		require.NotContains(t, text, "papi.binance.com")
	}
	require.Contains(t, result.Inspection.LastFailure, "HTTP 503")
	require.Contains(t, result.Inspection.LastFailure, "-1003")

	_, err = service.InspectCredential(context.Background(), exchange.ExchangeBinance, exchange.AccountEnvironmentProduction, "secret-1", nil)
	require.ErrorIs(t, err, ErrInspectionUnavailable)
	require.NotContains(t, err.Error(), "signature")
	require.NotContains(t, err.Error(), "secret-body")
}

// 下面两个测试走完整的 Create/Update 接线（不是直接调 rejectDuplicateExchangeUID），确认调用顺序、
// 以及把谁（value 还是 inspected/latest）传给判重函数这些接线细节没有写错。

func TestCreateLiveAccountRejectsSameRealAccountBehindDifferentCredential(t *testing.T) {
	db := openTestAccountStore(t)
	existing := liveProductionAccount()
	existing.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	seedAccount(t, db, existing)

	second := liveProductionAccount()
	second.TradingAccountID, second.Name, second.CredentialSecretID = "account-2", "main-2", "secret-2"
	secondSecret := validSecret()
	secondSecret.SecretID = "secret-2"
	inspector := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		ExchangeUID: "uid-1", CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	_, err := inspectingService(db, inspector, secondSecret).Create(context.Background(), second)
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)
	require.Contains(t, err.Error(), existing.Name)
	require.Equal(t, int64(1), accountCount(t, db), "重复账户不能落库")
}

func TestUpdateCredentialRejectsSameRealAccountBehindDifferentCredential(t *testing.T) {
	db := openTestAccountStore(t)
	existing := liveProductionAccount()
	existing.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	seedAccount(t, db, existing)

	other := liveProductionAccount()
	other.TradingAccountID, other.Name, other.CredentialSecretID = "account-2", "main-2", "secret-2"
	other.InspectionJSON = encodeInspectionWithUID(t, "uid-2")
	seedAccount(t, db, other)

	// account-2 换了一把密钥，背后其实是 account-1 那个真实账户（同一个 UID）。
	third := "secret-3"
	secret := validSecret()
	secret.SecretID = third
	inspector := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		ExchangeUID: "uid-1", CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	_, err := inspectingService(db, inspector, secret).Update(context.Background(), UpdateCommand{TradingAccountID: other.TradingAccountID, CredentialSecretID: &third})
	require.ErrorIs(t, err, tradingaccount.ErrInvalidAccount)
	require.Contains(t, err.Error(), existing.Name)
	require.Equal(t, "secret-2", mustAccount(t, db, other.TradingAccountID).CredentialSecretID, "拒绝后不能换上新密钥")
}

// 正常换密钥、UID 不变（还是自己这个真实账户）：不能把自己判成重复。
func TestUpdateCredentialAllowsSameAccountKeepingSameExchangeUID(t *testing.T) {
	db := openTestAccountStore(t)
	value := liveProductionAccount()
	value.InspectionJSON = encodeInspectionWithUID(t, "uid-1")
	seedAccount(t, db, value)

	next := "secret-2"
	secret := validSecret()
	secret.SecretID = next
	inspector := &fakeInspector{result: &exchange.Inspection{
		Exchange: exchange.ExchangeBinance, AccountMode: exchange.AccountModeBinanceStandard,
		ExchangeUID: "uid-1", CanTradeSpot: true, InspectedAt: time.Now().UTC(),
	}}
	_, err := inspectingService(db, inspector, secret).Update(context.Background(), UpdateCommand{TradingAccountID: value.TradingAccountID, CredentialSecretID: &next})
	require.NoError(t, err)
	require.Equal(t, next, mustAccount(t, db, value.TradingAccountID).CredentialSecretID)
}
