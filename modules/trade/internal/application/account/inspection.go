package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

var (
	// ErrInspectionBlocked：检测发现阻断项，账户不能建立（或已有账户不能继续下单）。
	ErrInspectionBlocked = errors.New("密钥检测发现阻断项")
	// ErrInspectionUnavailable：这次检测没有成功（超时、限频、5xx），不下结论，请稍后重试。
	ErrInspectionUnavailable = errors.New("密钥检测没有完成")
	// ErrReadOnlyCredential：只读密钥（录入页标记 readonly）不能用来建执行账户。
	ErrReadOnlyCredential = errors.New("只读密钥不能用来建执行账户")
)

// Inspector 按场所检测交易所密钥；execution.Registry 实现它。
type Inspector interface {
	Inspect(context.Context, exchange.Exchange, exchange.InspectRequest) (exchange.Inspection, error)
}

// CredentialFromSecret 把 SecretMgr 里的交易所密钥转成适配器用的凭据；passphrase 等额外配置放在 extra_config（字符串键值）。
func CredentialFromSecret(secret ExchangeSecret) (exchange.Credential, error) {
	extra := map[string]string{}
	if strings.TrimSpace(secret.ExtraConfig) != "" {
		if err := json.Unmarshal([]byte(secret.ExtraConfig), &extra); err != nil {
			return exchange.Credential{}, fmt.Errorf("trade account: 解析密钥额外配置：%w", err)
		}
	}
	return exchange.Credential{
		APIKey: secret.KeyID, APISecret: secret.SecretValue,
		Passphrase: extra["passphrase"], Extra: extra,
	}, nil
}

// loadCredential 读取并核对一把交易所密钥（分类、交易所、状态），返回凭据和是否只读。
func (s *Service) loadCredential(ctx context.Context, name exchange.Exchange, secretID string) (exchange.Credential, bool, error) {
	if s.Secrets == nil {
		return exchange.Credential{}, false, ErrServiceNotConfigured
	}
	secret, err := s.Secrets.GetExchangeSecret(ctx, secretID)
	if err != nil {
		return exchange.Credential{}, false, err
	}
	if secret.SecretID != secretID || secret.Category != "exchange" || secret.Exchange != name || secret.Status != "active" {
		return exchange.Credential{}, false, ErrInvalidCredential
	}
	credential, err := CredentialFromSecret(secret)
	if err != nil {
		return exchange.Credential{}, false, err
	}
	return credential, credential.Extra["readonly"] == "true", nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// InspectCredential 只读检测一把密钥，不落库：录入密钥和建账户前预览。markets 为空时阻断项只有和市场无关的（提现权限、密钥被拒绝等），和市场有关的问题（双向持仓、缺万向划转权限、OKX 现货模式开永续等）写成提醒。
// 检测没有成功（传输错误）时返回 ErrInspectionUnavailable，调用方不能当作“有问题”。
func (s *Service) InspectCredential(
	ctx context.Context,
	name exchange.Exchange,
	environment exchange.AccountEnvironment,
	secretID string,
	markets []exchange.MarketType,
) (exchange.Inspection, error) {
	if s == nil || s.Inspector == nil {
		return exchange.Inspection{}, ErrServiceNotConfigured
	}
	credential, _, err := s.loadCredential(ctx, name, secretID)
	if err != nil {
		return exchange.Inspection{}, err
	}
	return s.inspect(ctx, name, exchange.InspectRequest{Environment: environment, Credential: credential, Markets: markets})
}

// inspectTimeout 是一次检测的总时限，要小于 TradeConsoleService 的服务端超时（config/trpc_go.yaml 的 15000ms）；
// 服务目录里两个检测方法上写的 timeout_ms 与服务端超时一致（15000）。正常检测一两秒完成，到点按没有结论处理。
const inspectTimeout = 12 * time.Second

func (s *Service) inspect(ctx context.Context, name exchange.Exchange, request exchange.InspectRequest) (exchange.Inspection, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	inspection, err := s.Inspector.Inspect(ctx, name, request)
	if err != nil {
		if errors.Is(err, exchange.ErrInspectionInconclusive) || errors.Is(err, context.DeadlineExceeded) {
			// 错误文本会存库、返回前端，原始错误可能带签名后的请求串和交易所响应体，只留简短的中文说明。
			return exchange.Inspection{}, fmt.Errorf("%w：%s", ErrInspectionUnavailable, FailureSummary(err))
		}
		return exchange.Inspection{}, err
	}
	inspection.CredentialFingerprint = exchange.CredentialFingerprint(request.Credential.APIKey)
	return inspection, nil
}

// FailureSummary 把检测失败的错误转成简短的中文说明：类别、HTTP 状态和错误码，不含请求串和响应体原文。
func FailureSummary(err error) string {
	var typed *exchange.Error
	if !errors.As(err, &typed) && errors.Is(err, context.DeadlineExceeded) {
		return "检测超时"
	}
	return exchange.FailureSummary(err)
}

// inspectForSave 在建账户、换密钥、重新启用之前检测：检测没完成或有阻断项都不能保存；
// 通过后把账户类型和检测结果写进账户。只读密钥不能用来建执行账户。
func (s *Service) inspectForSave(ctx context.Context, value store.TradingAccountRecord) (store.TradingAccountRecord, error) {
	if value.ExecutionMode != string(exchange.ExecutionModeLive) {
		return value, nil
	}
	if s.Inspector == nil {
		return store.TradingAccountRecord{}, ErrServiceNotConfigured
	}
	exch := exchange.Exchange(value.Exchange)
	markets := value.MarketTypes()
	credential, readOnly, err := s.loadCredential(ctx, exch, value.CredentialSecretID)
	if err != nil {
		return store.TradingAccountRecord{}, err
	}
	if readOnly {
		return store.TradingAccountRecord{}, ErrReadOnlyCredential
	}
	inspection, err := s.inspect(ctx, exch, exchange.InspectRequest{
		Environment: value.EffectiveEnvironment(), Credential: credential, Markets: markets,
	})
	if err != nil {
		return store.TradingAccountRecord{}, err
	}
	if blockers := inspection.BlockersFor(markets); len(blockers) != 0 {
		return store.TradingAccountRecord{}, fmt.Errorf("%w：%s", ErrInspectionBlocked, joinFindings(blockers))
	}
	encoded, err := inspection.Encode()
	if err != nil {
		return store.TradingAccountRecord{}, err
	}
	value.AccountMode, value.InspectionJSON = string(inspection.AccountMode), encoded
	return value, nil
}

func joinFindings(findings []exchange.InspectionFinding) string {
	messages := make([]string, 0, len(findings))
	for _, finding := range findings {
		messages = append(messages, finding.Message)
	}
	return strings.Join(messages, "；")
}

// ReinspectResult 是对已有账户重新检测的结果。
type ReinspectResult struct {
	Inspection exchange.Inspection
	// PreviousMode 是检测前账户里的账户类型；ModeChanged 表示相比上次变了（上次为空不算变化）。
	PreviousMode exchange.AccountMode
	ModeChanged  bool
	// Blocked 表示按账户已开通的市场算出了阻断项。
	Blocked bool
	// Inconclusive 表示这次没有检测成功，保留了上次的结果，只累加失败次数。
	Inconclusive bool
	Cause        error
}

// Reinspect 对已有账户重新检测并把结果写回账户类型和检测结果。
// 传输错误（超时、限频、5xx）不下结论：保留上次结果，只累加连续失败次数，不触发阻断；调用方在次数到阈值时告警。
func (s *Service) Reinspect(ctx context.Context, accountID string) (ReinspectResult, error) {
	return s.reinspect(ctx, accountID, true)
}

// ReinspectUncounted 同 Reinspect，但这次没检测成功不计入连续失败次数：会话绑定时的立即复查是额外的一次，
// 不能让“连续 N 次复查没成功”的告警提前触发（次数只按每小时的定期复查累计）。
func (s *Service) ReinspectUncounted(ctx context.Context, accountID string) (ReinspectResult, error) {
	return s.reinspect(ctx, accountID, false)
}

func (s *Service) reinspect(ctx context.Context, accountID string, countFailure bool) (ReinspectResult, error) {
	if s == nil || s.Store == nil || s.Inspector == nil {
		return ReinspectResult{}, ErrServiceNotConfigured
	}
	current, err := s.getAccount(ctx, accountID)
	if err != nil {
		return ReinspectResult{}, err
	}
	if current.ExecutionMode != string(exchange.ExecutionModeLive) {
		return ReinspectResult{}, fmt.Errorf("%w：只有实盘账户需要检测", tradingaccount.ErrInvalidAccount)
	}
	exch := exchange.Exchange(current.Exchange)
	markets := current.MarketTypes()
	currentMode := exchange.AccountMode(current.AccountMode)
	secretID := current.CredentialSecretID
	credential, _, err := s.loadCredential(ctx, exch, secretID)
	if err != nil {
		return ReinspectResult{}, err
	}
	previous, _ := exchange.ParseInspection(current.InspectionJSON)
	result := ReinspectResult{PreviousMode: currentMode}
	inspection, err := s.inspect(ctx, exch, exchange.InspectRequest{
		Environment: current.EffectiveEnvironment(), Credential: credential, Markets: markets,
	})
	if err != nil {
		if !errors.Is(err, ErrInspectionUnavailable) {
			return ReinspectResult{}, err
		}
		if countFailure {
			previous.ConsecutiveFailures++
			previous.LastFailure, previous.LastFailureAt = truncateRunes(err.Error(), 200), s.now()
			encoded, encodeErr := previous.Encode()
			if encodeErr != nil {
				return ReinspectResult{}, encodeErr
			}
			if writeErr := s.setInspection(ctx, accountID, secretID, currentMode, encoded); writeErr != nil {
				return ReinspectResult{}, staleInspection(writeErr)
			}
		}
		result.Inspection, result.Inconclusive, result.Cause = previous, true, err
		result.Blocked = previous.Blocked(markets)
		return result, nil
	}
	// 签名检测没有结论、只测到了时钟偏差（账户类型为空且密钥没被拒绝）：权限字段全是零值，不是检测到的事实。
	// 在上次结果的基础上只更新时钟偏差、检测时间和阻断项，不覆盖权限字段，也不把账户类型写回去造出假阻断项。
	if inspection.AccountMode == exchange.AccountModeUnspecified && inspection.CredentialRejected == "" {
		previous.ClockSkewMillis, previous.InspectedAt = inspection.ClockSkewMillis, inspection.InspectedAt
		previous.ApplyFindings(markets)
		encoded, err := previous.Encode()
		if err != nil {
			return ReinspectResult{}, err
		}
		if err := s.setInspection(ctx, accountID, secretID, currentMode, encoded); err != nil {
			return ReinspectResult{}, staleInspection(err)
		}
		result.Inspection = previous
		result.Blocked = previous.Blocked(markets)
		return result, nil
	}
	// 交易所拒绝了密钥，或疑似统一账户旧密钥（papi、fapi 都被拒）：这次检测的结论是“密钥有问题”，不是“账户类型变了”，
	// 也没能读出账户类型。已有账户的类型沿用，否则会话会被换成另一种适配器、账户类型被清空；阻断项照常生效。
	if currentMode != exchange.AccountModeUnspecified &&
		(inspection.CredentialRejected != "" || inspection.PortfolioMarginSuspected) {
		inspection.AccountMode = currentMode
	}
	// UID 只用来去重，这次没读到不代表账户换了、或者这把密钥不再对应那个真实账户：密钥被拒、疑似统一账户
	// 旧密钥、或密钥内容没变（指纹相同，只是这次调 UID 接口没成功）时，沿用上次已经读到的 UID，不能让一次
	// 偶发的读取失败（限频、密钥被临时吊销又恢复等）悄悄抹掉已经建立的去重保护。真的换了把不同的密钥
	//（指纹变了）又没能读出新 UID，才按读不到处理，不沿用旧密钥的 UID。
	if inspection.ExchangeUID == "" && previous.ExchangeUID != "" &&
		(inspection.CredentialRejected != "" || inspection.PortfolioMarginSuspected ||
			inspection.CredentialFingerprint == previous.CredentialFingerprint) {
		inspection.ExchangeUID = previous.ExchangeUID
	}
	encoded, err := inspection.Encode()
	if err != nil {
		return ReinspectResult{}, err
	}
	if err := s.setInspection(ctx, accountID, secretID, inspection.AccountMode, encoded); err != nil {
		return ReinspectResult{}, staleInspection(err)
	}
	result.Inspection = inspection
	result.ModeChanged = currentMode != exchange.AccountModeUnspecified && currentMode != inspection.AccountMode
	result.Blocked = inspection.Blocked(markets)
	return result, nil
}

// staleInspection 说明检测期间账户换了密钥：旧密钥的结果已丢弃，不覆盖新密钥的结果。
func staleInspection(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("%w：账户在检测期间换了密钥，这次检测结果已丢弃，请对新密钥重新检测", err)
	}
	return err
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
