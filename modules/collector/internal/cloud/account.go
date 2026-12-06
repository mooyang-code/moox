package cloud

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidParam 表示调用方传入的参数不合法。
	ErrInvalidParam = errors.New("参数无效")
	// ErrNotFound 表示代码包不存在。
	ErrNotFound = errors.New("资源不存在")
	// ErrConflict 表示资源当前状态不允许此操作。
	ErrConflict = errors.New("状态冲突")
)

type taggedError struct {
	sentinel error
	msg      string
}

func (e taggedError) Error() string { return e.msg }
func (e taggedError) Unwrap() error { return e.sentinel }

func wrapError(sentinel error, format string, args ...any) error {
	return taggedError{sentinel: sentinel, msg: fmt.Sprintf(format, args...)}
}

// Account 是 Collector 用的那一个腾讯云账号，来自配置 scf_plan.cloud_account：
// 只有密钥 ID（指向 Admin SecretMgr 里类别 cloud、厂商 tencent 的那条）与代码包用的 COS 桶，没有密钥本身。
// 换账号就是改 moox.toml 后重新部署，不入库、不经接口改。
type Account struct {
	// AccountID 是云账号标识：腾讯云按子账号限频，限流配额以它为准，同一账号轮换密钥后不变。
	AccountID          string
	CredentialSecretID string
	COSRegion          string
	COSBucket          string
}

// Validate 检查云配置是否够用：账号 ID 与密钥 ID 必填。缺了是本机配置没写全，不是调用方传错参数，
// 所以返回普通错误（与 Packages 缺 COS 桶、地域的口径一致），不包 ErrInvalidParam。
func (a Account) Validate() error {
	if strings.TrimSpace(a.AccountID) == "" {
		return fmt.Errorf("没有配置 scf_plan.cloud_account.account_id")
	}
	if strings.TrimSpace(a.CredentialSecretID) == "" {
		return fmt.Errorf("没有配置 scf_plan.cloud_account.credential_secret_id（SecretMgr 里类别为 cloud、厂商为 tencent 的密钥 ID）")
	}
	return nil
}
