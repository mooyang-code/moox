package rpc

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/dao"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/model"
)

const (
	providerHyperliquid     = "hyperliquid"
	extraKeyEnvironment     = "environment"
	extraKeyMainWalletAddr  = "main_wallet_address"
	extraKeyVaultAddr       = "vault_address"
	evmAddressLength        = 42
	hexPrivateKeyBodyLength = 64
)

// hyperliquidIdentity 是 Hyperliquid 密钥在唯一性校验中的规范化身份（全部小写）。
type hyperliquidIdentity struct {
	Environment       string
	MainWalletAddress string
	VaultAddress      string
}

// EffectiveAccount 返回该凭据实际交易的目标账户地址：配置 Vault 时为 vault_address，否则为 main_wallet_address。
func (id hyperliquidIdentity) EffectiveAccount() string {
	if id.VaultAddress != "" {
		return id.VaultAddress
	}
	return id.MainWalletAddress
}

func isHyperliquidSecret(record *model.Secret) bool {
	return record != nil &&
		record.Category == "exchange" &&
		strings.EqualFold(strings.TrimSpace(record.Provider), providerHyperliquid)
}

func isHexChar(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// normalizeEVMAddress 校验并规范化 EVM 钱包地址（0x + 40 位十六进制，统一小写）。
func normalizeEVMAddress(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != evmAddressLength {
		return "", false
	}
	if trimmed[0] != '0' || (trimmed[1] != 'x' && trimmed[1] != 'X') {
		return "", false
	}
	for i := 2; i < len(trimmed); i++ {
		if !isHexChar(trimmed[i]) {
			return "", false
		}
	}
	return "0x" + strings.ToLower(trimmed[2:]), true
}

// normalizeHexPrivateKey 校验并规范化 32 字节十六进制私钥：
// 允许可选 0x/0X 前缀 + 64 位十六进制字符，拒绝全零私钥，返回去除 0x 前缀的小写 64 位十六进制串供比对。
func normalizeHexPrivateKey(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == hexPrivateKeyBodyLength+2 && trimmed[0] == '0' && (trimmed[1] == 'x' || trimmed[1] == 'X') {
		trimmed = trimmed[2:]
	}
	if len(trimmed) != hexPrivateKeyBodyLength {
		return "", false
	}
	allZero := true
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !isHexChar(c) {
			return "", false
		}
		if c != '0' {
			allZero = false
		}
	}
	if allZero {
		return "", false
	}
	return strings.ToLower(trimmed), true
}

// validateAndNormalizeHyperliquidSecret 校验并规范化 Hyperliquid 交易所密钥的 provider、key_id、secret_value 与 extra_config：
// - key_id 可选；非空时须为合法 42 位 EVM 地址（统一小写），防止误将 64/66 位私钥写入明文 key_id
// - secret_value 须为合法 32 字节非全零十六进制私钥（可选 0x + 64 位 hex），仅做首尾去空白且不在报错中回显原文
// - environment 必填且为 production 或 testnet（统一小写）
// - main_wallet_address 必填且为合法 42 位 EVM 地址（统一小写）
// - vault_address 可选；非空时须为合法 42 位 EVM 地址（统一小写）且不得与 main_wallet_address 相同，空白时删除
func validateAndNormalizeHyperliquidSecret(record *model.Secret) (hyperliquidIdentity, error) {
	if !isHyperliquidSecret(record) {
		return hyperliquidIdentity{}, nil
	}
	record.Provider = providerHyperliquid

	trimmedKeyID := strings.TrimSpace(record.KeyID)
	if trimmedKeyID != "" {
		normalizedKeyID, ok := normalizeEVMAddress(trimmedKeyID)
		if !ok {
			return hyperliquidIdentity{}, errors.New("Hyperliquid Agent Wallet 地址（key_id）格式无效，须留空或填写 0x 开头的 42 位十六进制 EVM 地址，切勿将私钥填入 key_id")
		}
		record.KeyID = normalizedKeyID
	} else {
		record.KeyID = ""
	}

	if _, ok := normalizeHexPrivateKey(record.SecretValue); !ok {
		return hyperliquidIdentity{}, errors.New("Hyperliquid Agent Wallet 私钥（secret_value）格式无效，须为 32 字节非全零十六进制私钥（64 位 hex，可选 0x 前缀）")
	}
	record.SecretValue = strings.TrimSpace(record.SecretValue)

	object, err := decodeExtraConfig(record.ExtraConfig)
	if err != nil {
		return hyperliquidIdentity{}, err
	}

	rawEnv, ok := object[extraKeyEnvironment].(string)
	env := strings.ToLower(strings.TrimSpace(rawEnv))
	if !ok || (env != "production" && env != "testnet") {
		return hyperliquidIdentity{}, errors.New("Hyperliquid 密钥必须在 extra_config 中指定合法环境（production 或 testnet）")
	}

	rawMain, hasMain := object[extraKeyMainWalletAddr]
	if !hasMain || rawMain == nil {
		return hyperliquidIdentity{}, errors.New("Hyperliquid 密钥必须在 extra_config 中填写主钱包地址（main_wallet_address）")
	}
	mainText, ok := rawMain.(string)
	if !ok || strings.TrimSpace(mainText) == "" {
		return hyperliquidIdentity{}, errors.New("Hyperliquid 密钥必须在 extra_config 中填写主钱包地址（main_wallet_address）")
	}
	mainAddr, ok := normalizeEVMAddress(mainText)
	if !ok {
		return hyperliquidIdentity{}, errors.New("Hyperliquid 主钱包地址（main_wallet_address）格式无效，须为 0x 开头的 42 位十六进制 EVM 地址")
	}

	var vaultAddr string
	if rawVault, hasVault := object[extraKeyVaultAddr]; hasVault && rawVault != nil {
		vaultText, ok := rawVault.(string)
		if !ok {
			return hyperliquidIdentity{}, errors.New("Hyperliquid Vault 地址（vault_address）格式无效，须为 0x 开头的 42 位十六进制 EVM 地址")
		}
		if strings.TrimSpace(vaultText) != "" {
			normalizedVault, valid := normalizeEVMAddress(vaultText)
			if !valid {
				return hyperliquidIdentity{}, errors.New("Hyperliquid Vault 地址（vault_address）格式无效，须为 0x 开头的 42 位十六进制 EVM 地址")
			}
			vaultAddr = normalizedVault
		}
	}
	if vaultAddr != "" && vaultAddr == mainAddr {
		return hyperliquidIdentity{}, errors.New("Hyperliquid Vault 地址（vault_address）不能与主钱包地址（main_wallet_address）相同")
	}
	if record.KeyID != "" && record.KeyID == mainAddr {
		return hyperliquidIdentity{}, errors.New("Hyperliquid Agent Wallet 地址（key_id）不能与主钱包地址（main_wallet_address）相同，请使用独立的 API Agent Wallet")
	}
	if record.KeyID != "" && vaultAddr != "" && record.KeyID == vaultAddr {
		return hyperliquidIdentity{}, errors.New("Hyperliquid Agent Wallet 地址（key_id）不能与 Vault 地址（vault_address）相同，请使用独立的 API Agent Wallet")
	}

	object[extraKeyEnvironment] = env
	object[extraKeyMainWalletAddr] = mainAddr
	if vaultAddr != "" {
		object[extraKeyVaultAddr] = vaultAddr
	} else {
		delete(object, extraKeyVaultAddr)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return hyperliquidIdentity{}, fmt.Errorf("序列化 extra_config 失败: %w", err)
	}
	record.ExtraConfig = string(encoded)
	return hyperliquidIdentity{
		Environment:       env,
		MainWalletAddress: mainAddr,
		VaultAddress:      vaultAddr,
	}, nil
}

func extractHyperliquidIdentity(extraConfig string) (hyperliquidIdentity, bool) {
	object, err := decodeExtraConfig(extraConfig)
	if err != nil {
		return hyperliquidIdentity{}, false
	}
	rawEnv, _ := object[extraKeyEnvironment].(string)
	env := strings.ToLower(strings.TrimSpace(rawEnv))
	if env != "production" && env != "testnet" {
		return hyperliquidIdentity{}, false
	}
	rawMain, _ := object[extraKeyMainWalletAddr].(string)
	mainAddr, ok := normalizeEVMAddress(rawMain)
	if !ok {
		return hyperliquidIdentity{}, false
	}
	var vaultAddr string
	if rawVault, _ := object[extraKeyVaultAddr].(string); strings.TrimSpace(rawVault) != "" {
		normalized, valid := normalizeEVMAddress(rawVault)
		if !valid {
			return hyperliquidIdentity{}, false
		}
		vaultAddr = normalized
	}
	if vaultAddr != "" && vaultAddr == mainAddr {
		return hyperliquidIdentity{}, false
	}
	return hyperliquidIdentity{
		Environment:       env,
		MainWalletAddress: mainAddr,
		VaultAddress:      vaultAddr,
	}, true
}

func extractHyperliquidEnvironment(extraConfig string) string {
	object, err := decodeExtraConfig(extraConfig)
	if err != nil {
		return ""
	}
	rawEnv, _ := object[extraKeyEnvironment].(string)
	env := strings.ToLower(strings.TrimSpace(rawEnv))
	if env != "production" && env != "testnet" {
		return ""
	}
	return env
}

// hyperliquidWalletFieldsChanged 判断 Hyperliquid 的主钱包地址或 Vault 地址是否发生变化（两者属于账户身份，创建后不可修改）。
func hyperliquidWalletFieldsChanged(existingConfig, nextConfig string) bool {
	oldID, oldOK := extractHyperliquidIdentity(existingConfig)
	newID, newOK := extractHyperliquidIdentity(nextConfig)
	if !oldOK || !newOK {
		return true
	}
	return oldID.MainWalletAddress != newID.MainWalletAddress || oldID.VaultAddress != newID.VaultAddress
}

// checkHyperliquidUniqueness 校验同一环境下 Hyperliquid 的双重唯一性：
// 1. 有效交易账户（vault_address 非空取 vault_address，否则取 main_wallet_address）唯一，防止跨角色/同账户并发撞仓；
// 2. Agent Wallet 私钥（规范化去除可选 0x 前缀并转小写 64 hex 后常量时间比对）唯一，防止同 Signer 并发下单撞 nonce。
// 调用方须持有 s.hyperliquidMu。
func (s *Service) checkHyperliquidUniqueness(ctx context.Context, identity hyperliquidIdentity, secretValue, excludeSecretID string) error {
	candidateKey, keyOK := normalizeHexPrivateKey(secretValue)
	if !keyOK {
		return errors.New("Hyperliquid Agent Wallet 私钥（secret_value）格式无效，须为 32 字节非全零十六进制私钥（64 位 hex，可选 0x 前缀）")
	}
	targetAccount := identity.EffectiveAccount()

	for offset := 0; ; offset += exportPageSize {
		records, total, err := s.store.List(ctx, offset, exportPageSize, &dao.SecretFilters{
			Category: "exchange",
			Provider: providerHyperliquid,
		})
		if err != nil {
			return err
		}
		for i := range records {
			rec := &records[i]
			if rec.SecretID == excludeSecretID {
				continue
			}
			if rec.Status != "" && rec.Status != "active" {
				continue
			}
			if !isHyperliquidSecret(rec) {
				continue
			}
			other, ok := extractHyperliquidIdentity(rec.ExtraConfig)
			otherEnv := other.Environment
			if !ok {
				otherEnv = extractHyperliquidEnvironment(rec.ExtraConfig)
			}
			if otherEnv != identity.Environment {
				continue
			}
			if ok && other.EffectiveAccount() == targetAccount {
				switch {
				case identity.VaultAddress == "" && other.VaultAddress == "":
					return fmt.Errorf("同一环境（%s）下主钱包地址 %s 已绑定其他启用的 Hyperliquid 密钥（%s），不能重复绑定",
						identity.Environment, targetAccount, rec.Name)
				case identity.VaultAddress != "" && other.VaultAddress != "":
					return fmt.Errorf("同一环境（%s）下 Vault 地址 %s 已绑定其他启用的 Hyperliquid 密钥（%s），不能重复绑定",
						identity.Environment, targetAccount, rec.Name)
				default:
					return fmt.Errorf("同一环境（%s）下有效交易账户地址 %s 已绑定其他启用的 Hyperliquid 密钥（%s），不能重复绑定",
						identity.Environment, targetAccount, rec.Name)
				}
			}
			if otherKey, otherKeyOK := normalizeHexPrivateKey(rec.SecretValue); otherKeyOK &&
				subtle.ConstantTimeCompare([]byte(candidateKey), []byte(otherKey)) == 1 {
				return fmt.Errorf("同一环境（%s）下该 Agent Wallet 私钥已被其他启用的 Hyperliquid 密钥（%s）绑定，不能重复绑定，请为每个交易账户配置独立的 Agent Wallet 私钥",
					identity.Environment, rec.Name)
			}
		}
		if len(records) < exportPageSize || int64(offset+exportPageSize) >= total {
			break
		}
	}
	return nil
}
