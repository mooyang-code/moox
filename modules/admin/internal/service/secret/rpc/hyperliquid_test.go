package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/mooyang-code/moox/modules/admin/internal/service/secret/dao"
	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	adminschema "github.com/mooyang-code/moox/modules/admin/schema"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func openSecretServiceTestDB(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "admin.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	// SQLite 单连接 + busy_timeout，避免并发测试因 SQLITE_BUSY 误掩盖锁竞争问题。
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.Exec(`PRAGMA busy_timeout = 5000`).Error)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Exec(adminschema.AdminSQL()).Error)

	secretDAO := dao.NewSecretDAO(db, "0123456789abcdef0123456789abcdef")
	return NewService(secretDAO), db
}

func TestHyperliquidSecretCreateMaskingAndValidation(t *testing.T) {
	ctx := context.Background()
	svc, db := openSecretServiceTestDB(t)

	agentKey := "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mixedAgentAddr := "0xDeAdBeEf0123456789DeAdBeEf0123456789DeAd"
	wantAgentAddr := strings.ToLower(mixedAgentAddr)
	mixedMain := "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"
	wantMain := strings.ToLower(mixedMain)
	mixedVault := "0x1234567890AbCdEf1234567890aBcDeF12345678"
	wantVault := strings.ToLower(mixedVault)

	// 创建合法 Hyperliquid 密钥（带混合大小写 key_id、主钱包和 Vault 地址），应规范化为小写并加密存储。
	createRsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
		Secret: &pb.Secret{
			Name:        "HL 生产主账户",
			Category:    "exchange",
			Provider:    "Hyperliquid",
			SecretType:  "api_key",
			KeyId:       "  " + mixedAgentAddr + "  ",
			SecretValue: "  " + agentKey + "  ",
			ExtraConfig: `{"environment":"PRODUCTION","main_wallet_address":"` + mixedMain + `","vault_address":"` + mixedVault + `"}`,
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, createRsp.GetRetInfo().GetCode(), createRsp.GetRetInfo().GetMsg())
	secretID := createRsp.GetSecretId()
	require.NotEmpty(t, secretID)

	// GetSecret 必须脱敏返回 Agent Wallet 私钥，不回显明文；key_id 规范化为小写 EVM 地址。
	getRsp, err := svc.GetSecret(ctx, &pb.GetSecretReq{SecretId: secretID})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, getRsp.GetRetInfo().GetCode())
	require.Equal(t, "hyperliquid", getRsp.GetSecret().GetProvider())
	require.Equal(t, wantAgentAddr, getRsp.GetSecret().GetKeyId())
	require.NotEqual(t, agentKey, getRsp.GetSecret().GetSecretValue())
	require.Contains(t, getRsp.GetSecret().GetSecretValue(), maskChar)

	var storedExtra map[string]string
	require.NoError(t, json.Unmarshal([]byte(getRsp.GetSecret().GetExtraConfig()), &storedExtra))
	require.Equal(t, "production", storedExtra["environment"])
	require.Equal(t, wantMain, storedExtra["main_wallet_address"])
	require.Equal(t, wantVault, storedExtra["vault_address"])

	// GetExchangeCredential 返回明文供 Trade 使用（已去除首尾空白）。
	plainRsp, err := svc.GetExchangeCredential(ctx, &pb.GetExchangeCredentialReq{SecretId: secretID})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, plainRsp.GetRetInfo().GetCode())
	require.Equal(t, agentKey, plainRsp.GetSecret().GetSecretValue())

	// 落库本身是密文，不含明文私钥。
	var rawSecretValue string
	require.NoError(t, db.Raw(`SELECT c_secret_value FROM t_secrets WHERE c_secret_id = ?`, secretID).Scan(&rawSecretValue).Error)
	require.NotEmpty(t, rawSecretValue)
	require.NotContains(t, rawSecretValue, agentKey)

	// DAO 列表过滤 c_provider 大小写不敏感。
	listRsp, err := svc.ListSecrets(ctx, &pb.ListSecretsReq{Category: "exchange", Provider: "HYPERLIQUID"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, listRsp.GetRetInfo().GetCode())
	require.Len(t, listRsp.GetSecrets(), 1)
	require.Equal(t, secretID, listRsp.GetSecrets()[0].GetSecretId())

	// 非法 EVM 地址、vault==main 与缺失必填项全部被拦截。
	for name, extra := range map[string]string{
		"缺少主钱包地址":           `{"environment":"production"}`,
		"空主钱包地址":            `{"environment":"production","main_wallet_address":"   "}`,
		"主钱包长度不足":           `{"environment":"production","main_wallet_address":"0x1234"}`,
		"主钱包缺少0x前缀":         `{"environment":"production","main_wallet_address":"abcdef0123456789abcdef0123456789abcdef01"}`,
		"主钱包含非法十六进制":        `{"environment":"production","main_wallet_address":"0xzzzzef0123456789abcdef0123456789abcdef01"}`,
		"Vault格式非法":         `{"environment":"production","main_wallet_address":"` + wantMain + `","vault_address":"0xbad"}`,
		"Vault等于主钱包":        `{"environment":"production","main_wallet_address":"` + wantMain + `","vault_address":"` + wantMain + `"}`,
		"Vault等于主钱包(大小写混合)": `{"environment":"production","main_wallet_address":"` + mixedMain + `","vault_address":"` + strings.ToUpper(wantMain) + `"}`,
		"缺少环境":              `{"main_wallet_address":"` + wantMain + `"}`,
		"非法环境":              `{"environment":"paper","main_wallet_address":"` + wantMain + `"}`,
	} {
		rsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
			Secret: &pb.Secret{
				Name:        "非法-" + name,
				Category:    "exchange",
				Provider:    "hyperliquid",
				SecretValue: "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				ExtraConfig: extra,
			},
		})
		require.NoError(t, err, name)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "%s: got %v", name, rsp.GetRetInfo())
	}

	// 将 64/66 位私钥误填进明文 key_id、填非 EVM 串、或误把主钱包/Vault 地址当成 Agent Wallet key_id，必须明确拒收。
	validExtra := `{"environment":"testnet","main_wallet_address":"` + wantMain + `","vault_address":"` + wantVault + `"}`
	for name, badKeyID := range map[string]string{
		"66位带0x私钥误入key_id": "0xcccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		"64位无0x私钥误入key_id": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		"随机非EVM字符串":        "not-an-evm-address",
		"少1位地址":            "0xabcdef0123456789abcdef0123456789abcdef0",
		"key_id等于主钱包地址":    mixedMain,
		"key_id等于Vault地址":  mixedVault,
	} {
		rsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
			Secret: &pb.Secret{
				Name:        "非法KeyID-" + name,
				Category:    "exchange",
				Provider:    "hyperliquid",
				KeyId:       badKeyID,
				SecretValue: "0xdddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
				ExtraConfig: validExtra,
			},
		})
		require.NoError(t, err, name)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "%s: got %v", name, rsp.GetRetInfo())
		require.Contains(t, rsp.GetRetInfo().GetMsg(), "key_id")
		require.NotContains(t, rsp.GetRetInfo().GetMsg(), badKeyID, "报错不得回显疑似私钥的误填 key_id")
	}

	// 非法 Agent Wallet 私钥（长度不足、非十六进制、全零、纯空白、42位地址误填）必须拒收，且报错绝不回显原文。
	for name, badSecret := range map[string]string{
		"纯空白":     "   ",
		"太短":      "0x1234abcd",
		"42位地址误填": wantMain,
		"非十六进制字符": "0xzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		"全零带0x":   "0x0000000000000000000000000000000000000000000000000000000000000000",
		"全零无0x":   "0000000000000000000000000000000000000000000000000000000000000000",
		"超长65字节":  "0x" + strings.Repeat("a", 66),
	} {
		rsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
			Secret: &pb.Secret{
				Name:        "非法私钥-" + name,
				Category:    "exchange",
				Provider:    "hyperliquid",
				SecretValue: badSecret,
				ExtraConfig: validExtra,
			},
		})
		require.NoError(t, err, name)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "%s: got %v", name, rsp.GetRetInfo())
		if trimmed := strings.TrimSpace(badSecret); trimmed != "" {
			require.NotContains(t, rsp.GetRetInfo().GetMsg(), trimmed, "报错不得回显私钥原文")
		}
	}
}

func TestHyperliquidPerEnvironmentUniquenessSchemeB(t *testing.T) {
	ctx := context.Background()
	svc, _ := openSecretServiceTestDB(t)

	mixedMain := "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"
	lowerMain := strings.ToLower(mixedMain)
	otherMain := "0x3333333333333333333333333333333333333333"
	vaultA := "0x1111111111111111111111111111111111111111"
	vaultB := "0x2222222222222222222222222222222222222222"

	create := func(name, key, extra string) *pb.CreateSecretRsp {
		rsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
			Secret: &pb.Secret{
				Name:        name,
				Category:    "exchange",
				Provider:    "hyperliquid",
				SecretValue: key,
				ExtraConfig: extra,
			},
		})
		require.NoError(t, err)
		return rsp
	}

	key1 := "0x1010101010101010101010101010101010101010101010101010101010101010"
	// 1. 生产环境创建主账户凭据成功。
	first := create("HL生产1", key1,
		`{"environment":"production","main_wallet_address":"`+mixedMain+`"}`)
	require.Equal(t, pb.ErrorCode_SUCCESS, first.GetRetInfo().GetCode(), first.GetRetInfo().GetMsg())

	// 2. 同环境、相同主钱包地址（大小写混合 0xAbC... vs 0xabc...）绑定第二个 Agent Wallet 必须被拒绝。
	dup := create("HL生产重复", "0x2020202020202020202020202020202020202020202020202020202020202020",
		`{"environment":"production","main_wallet_address":"`+lowerMain+`"}`)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, dup.GetRetInfo().GetCode())
	require.Contains(t, dup.GetRetInfo().GetMsg(), lowerMain)

	// 3. 不同环境（testnet）使用同一主钱包地址与同一私钥允许（环境隔离）。
	testnet := create("HL测试网", key1,
		`{"environment":"testnet","main_wallet_address":"`+lowerMain+`"}`)
	require.Equal(t, pb.ErrorCode_SUCCESS, testnet.GetRetInfo().GetCode(), testnet.GetRetInfo().GetMsg())

	// 4. 同环境下复用相同 Agent Wallet 私钥（无 0x + 大写）绑定另一个交易账户（Vault 或不同主账户）必须被拒绝且不泄漏私钥！
	reuseKeyNoPrefix := strings.ToUpper(strings.TrimPrefix(key1, "0x"))
	dupKeyVault := create("HL生产VaultA复用私钥", reuseKeyNoPrefix,
		`{"environment":"production","main_wallet_address":"`+lowerMain+`","vault_address":"`+vaultA+`"}`)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, dupKeyVault.GetRetInfo().GetCode())
	require.Contains(t, dupKeyVault.GetRetInfo().GetMsg(), "私钥")
	require.NotContains(t, strings.ToLower(dupKeyVault.GetRetInfo().GetMsg()), strings.ToLower(reuseKeyNoPrefix))

	dupKeyOtherMain := create("HL生产其他主账户复用私钥", key1,
		`{"environment":"production","main_wallet_address":"`+otherMain+`"}`)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, dupKeyOtherMain.GetRetInfo().GetCode())
	require.Contains(t, dupKeyOtherMain.GetRetInfo().GetMsg(), "私钥")

	// 5. 同主钱包地址下使用独立 Agent Wallet 私钥绑定不同 Vault 账户允许独立共存。
	withVault := create("HL生产VaultA", "0x4040404040404040404040404040404040404040404040404040404040404040",
		`{"environment":"production","main_wallet_address":"`+lowerMain+`","vault_address":"`+vaultA+`"}`)
	require.Equal(t, pb.ErrorCode_SUCCESS, withVault.GetRetInfo().GetCode(), withVault.GetRetInfo().GetMsg())

	// 6. 相同 Vault 账户重复绑定被拒。
	dupVault := create("HL生产VaultA重复", "0x5050505050505050505050505050505050505050505050505050505050505050",
		`{"environment":"production","main_wallet_address":"`+mixedMain+`","vault_address":"`+strings.ToUpper(vaultA)+`"}`)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, dupVault.GetRetInfo().GetCode())
	require.Contains(t, dupVault.GetRetInfo().GetMsg(), "不能重复绑定")

	// 7. 跨角色碰撞拦截：
	// (a) 已有 (main=lowerMain, vault=vaultA) 有效交易账户为 vaultA，再创建 (main=vaultA, vault="") 必须拒绝；
	crossRoleMainMatchesVault := create("HL跨角色-主撞Vault", "0x5151515151515151515151515151515151515151515151515151515151515151",
		`{"environment":"production","main_wallet_address":"`+vaultA+`"}`)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, crossRoleMainMatchesVault.GetRetInfo().GetCode())
	require.Contains(t, crossRoleMainMatchesVault.GetRetInfo().GetMsg(), vaultA)

	// (b) 已有 (main=lowerMain, vault="") 有效交易账户为 lowerMain，再创建 (main=otherMain, vault=lowerMain) 必须拒绝！
	crossRoleVaultMatchesMain := create("HL跨角色-Vault撞主", "0x5252525252525252525252525252525252525252525252525252525252525252",
		`{"environment":"production","main_wallet_address":"`+otherMain+`","vault_address":"`+mixedMain+`"}`)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, crossRoleVaultMatchesMain.GetRetInfo().GetCode())
	require.Contains(t, crossRoleVaultMatchesMain.GetRetInfo().GetMsg(), lowerMain)

	// 8. UpdateSecret 锁定主钱包地址与 Vault 地址不可原地修改；且把测试网改为生产环境若撞重也会被拒绝。
	badUpdate, err := svc.UpdateSecret(ctx, &pb.UpdateSecretReq{
		SecretId:    first.GetSecretId(),
		Name:        "HL生产1",
		Category:    "exchange",
		Provider:    "hyperliquid",
		SecretType:  "api_key",
		ExtraConfig: `{"environment":"production","main_wallet_address":"` + vaultB + `"}`,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, badUpdate.GetRetInfo().GetCode())
	require.Contains(t, badUpdate.GetRetInfo().GetMsg(), "不可修改")

	envConflict, err := svc.UpdateSecret(ctx, &pb.UpdateSecretReq{
		SecretId:    testnet.GetSecretId(),
		Name:        "HL测试网改生产",
		Category:    "exchange",
		Provider:    "hyperliquid",
		SecretType:  "api_key",
		ExtraConfig: `{"environment":"production","main_wallet_address":"` + lowerMain + `"}`,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, envConflict.GetRetInfo().GetCode())
	require.Contains(t, envConflict.GetRetInfo().GetMsg(), "不能重复绑定")

	// 9. 禁用第一条后允许创建轮换凭据；之后再试图重新启用第一条必须被唯一性检查拦截。
	toggleOff, err := svc.ToggleSecretStatus(ctx, &pb.ToggleSecretStatusReq{SecretId: first.GetSecretId(), Status: "inactive"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, toggleOff.GetRetInfo().GetCode())

	rotated := create("HL生产轮换", "0x6060606060606060606060606060606060606060606060606060606060606060",
		`{"environment":"production","main_wallet_address":"`+lowerMain+`"}`)
	require.Equal(t, pb.ErrorCode_SUCCESS, rotated.GetRetInfo().GetCode(), rotated.GetRetInfo().GetMsg())

	toggleOnConflict, err := svc.ToggleSecretStatus(ctx, &pb.ToggleSecretStatusReq{SecretId: first.GetSecretId(), Status: "active"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, toggleOnConflict.GetRetInfo().GetCode())
	require.Contains(t, toggleOnConflict.GetRetInfo().GetMsg(), "不能重复绑定")
}

func TestHyperliquidConcurrentUniquenessAndTOCTOUProtection(t *testing.T) {
	ctx := context.Background()

	t.Run("并发 CreateSecret 与 ImportSecrets 竞争同一有效交易账户仅允许 1 条成功", func(t *testing.T) {
		svc, _ := openSecretServiceTestDB(t)
		mainAddr := "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		const workers = 6

		passphrase := "strong-test-passphrase-1234"
		bundles := make([]string, workers/2)
		for i := range bundles {
			key := fmt.Sprintf("0x%064x", 0x1000+i)
			b, err := sealBundle([]bundleSecret{{
				SecretID:    fmt.Sprintf("hl-import-%d", i),
				Name:        fmt.Sprintf("HL导入-%d", i),
				Category:    "exchange",
				Provider:    "hyperliquid",
				SecretType:  "api_key",
				SecretValue: key,
				ExtraConfig: `{"environment":"production","main_wallet_address":"` + mainAddr + `"}`,
				Status:      "active",
			}}, passphrase, time.Now())
			require.NoError(t, err)
			bundles[i] = b
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers/2; i++ {
			i := i
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, _ = svc.CreateSecret(ctx, &pb.CreateSecretReq{
					Secret: &pb.Secret{
						Name:        fmt.Sprintf("HL创建-%d", i),
						Category:    "exchange",
						Provider:    "hyperliquid",
						SecretValue: fmt.Sprintf("0x%064x", 0x2000+i),
						ExtraConfig: `{"environment":"production","main_wallet_address":"` + mainAddr + `"}`,
					},
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, _ = svc.ImportSecrets(ctx, &pb.ImportSecretsReq{
					Bundle:     bundles[i],
					Passphrase: passphrase,
					Overwrite:  true,
				})
			}()
		}
		close(start)
		wg.Wait()

		listRsp, err := svc.ListSecrets(ctx, &pb.ListSecretsReq{Category: "exchange", Provider: "hyperliquid", Status: "active"})
		require.NoError(t, err)
		require.Len(t, listRsp.GetSecrets(), 1, "同一环境下并发创建与导入只允许落库 1 条启用的 Hyperliquid 凭据")
	})

	t.Run("并发 CreateSecret 与 ImportSecrets 竞争同一 Agent Wallet 私钥仅允许 1 条成功", func(t *testing.T) {
		svc, _ := openSecretServiceTestDB(t)
		sharedKey := "0x7777777777777777777777777777777777777777777777777777777777777777"
		passphrase := "strong-test-passphrase-5678"

		b, err := sealBundle([]bundleSecret{{
			SecretID:    "hl-import-shared-key",
			Name:        "HL导入同私钥",
			Category:    "exchange",
			Provider:    "hyperliquid",
			SecretType:  "api_key",
			SecretValue: strings.TrimPrefix(sharedKey, "0x"),
			ExtraConfig: `{"environment":"production","main_wallet_address":"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`,
			Status:      "active",
		}}, passphrase, time.Now())
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _ = svc.CreateSecret(ctx, &pb.CreateSecretReq{
					Secret: &pb.Secret{
						Name:        fmt.Sprintf("HL创建同私钥-%d", i),
						Category:    "exchange",
						Provider:    "hyperliquid",
						SecretValue: sharedKey,
						ExtraConfig: fmt.Sprintf(`{"environment":"production","main_wallet_address":"0x%040x"}`, 0x100+i),
					},
				})
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = svc.ImportSecrets(ctx, &pb.ImportSecretsReq{
				Bundle:     b,
				Passphrase: passphrase,
				Overwrite:  true,
			})
		}()
		close(start)
		wg.Wait()

		listRsp, err := svc.ListSecrets(ctx, &pb.ListSecretsReq{Category: "exchange", Provider: "hyperliquid", Status: "active"})
		require.NoError(t, err)
		require.Len(t, listRsp.GetSecrets(), 1, "同一环境下复用相同 Agent Wallet 私钥并发写入只允许 1 条启用")
	})

	t.Run("并发 UpdateSecret(inactive改环境) 与 ToggleSecretStatus(active) 严格互斥", func(t *testing.T) {
		svc, _ := openSecretServiceTestDB(t)
		mainAddr := "0xcccccccccccccccccccccccccccccccccccccccc"

		// 已有一条 production 启用密钥。
		activeRsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
			Secret: &pb.Secret{
				Name:        "HL生产已启用",
				Category:    "exchange",
				Provider:    "hyperliquid",
				SecretValue: "0x8181818181818181818181818181818181818181818181818181818181818181",
				ExtraConfig: `{"environment":"production","main_wallet_address":"` + mainAddr + `"}`,
				Status:      "active",
			},
		})
		require.NoError(t, err)
		require.Equal(t, pb.ErrorCode_SUCCESS, activeRsp.GetRetInfo().GetCode())

		// 重复多轮竞争：另一条同地址密钥处于 inactive + testnet，并发执行 UpdateSecret(改为 production) 与 ToggleSecretStatus(active)。
		for round := 0; round < 10; round++ {
			candRsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{
				Secret: &pb.Secret{
					Name:        fmt.Sprintf("HL停用候选-%d", round),
					Category:    "exchange",
					Provider:    "hyperliquid",
					SecretValue: fmt.Sprintf("0x%064x", 0x9000+round),
					ExtraConfig: `{"environment":"testnet","main_wallet_address":"` + mainAddr + `"}`,
					Status:      "inactive",
				},
			})
			require.NoError(t, err)
			require.Equal(t, pb.ErrorCode_SUCCESS, candRsp.GetRetInfo().GetCode())
			candID := candRsp.GetSecretId()

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, _ = svc.UpdateSecret(ctx, &pb.UpdateSecretReq{
					SecretId:    candID,
					Name:        fmt.Sprintf("HL停用候选-%d", round),
					Category:    "exchange",
					Provider:    "hyperliquid",
					SecretType:  "api_key",
					ExtraConfig: `{"environment":"production","main_wallet_address":"` + mainAddr + `"}`,
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, _ = svc.ToggleSecretStatus(ctx, &pb.ToggleSecretStatusReq{
					SecretId: candID,
					Status:   "active",
				})
			}()
			close(start)
			wg.Wait()

			// 无论哪种调度顺序，production 下有效交易账户 mainAddr 的启用密钥绝不能超过 1 条。
			cand, err := svc.GetSecret(ctx, &pb.GetSecretReq{SecretId: candID})
			require.NoError(t, err)
			var extra map[string]string
			require.NoError(t, json.Unmarshal([]byte(cand.GetSecret().GetExtraConfig()), &extra))
			require.False(t, cand.GetSecret().GetStatus() == "active" && extra["environment"] == "production",
				"round %d 出现 TOCTOU 绕过：候选密钥同时变为 active + production", round)

			// 清理本轮候选，避免影响下一轮。
			_, _ = svc.DeleteSecret(ctx, &pb.DeleteSecretReq{SecretId: candID})
		}
	})
}
