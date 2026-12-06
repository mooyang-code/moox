package configinit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

// readConfigFile 与 CLI 读配置用同一套校验（topology.ReadFile）：只读普通文件、不跟随符号链接、不超过 1 MiB；
// private 为 true（秘密文件）时还要求 0600 且属于本人、读取时没被替换。
func readConfigFile(path string, private bool) ([]byte, error) {
	return topology.ReadFile(path, private)
}

// replaceFile 先写同目录的临时文件（0600、落盘），再原子改名替换，中途失败不会留下半截配置。
func replaceFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("无法写入 %s：%w", filepath.Dir(path), err)
	}
	tmp := file.Name()
	cleanup := func(err error) error {
		_ = file.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("保存 %s 失败：%w", path, err)
	}
	if err := file.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return cleanup(err)
	}
	if _, err := file.Write(data); err != nil {
		return cleanup(err)
	}
	if err := file.Sync(); err != nil {
		return cleanup(err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存 %s 失败：%w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存 %s 失败：%w", path, err)
	}
	return nil
}

// EncryptFile 把明文保存的 moox.secrets.toml 原样加密保存；path 是 moox.toml 或秘密文件本身的路径。
// 已经加密的只核对能否解开，不改动。
func EncryptFile(path string, keys configcrypt.KeyStore) (alreadyEncrypted bool, err error) {
	if keys == nil {
		keys = configcrypt.Default()
	}
	if filepath.Base(path) != topology.SecretsFileName {
		path = topology.SecretsPathFor(path)
	}
	raw, err := readConfigFile(path, true)
	if err != nil {
		return false, err
	}
	if configcrypt.IsEncrypted(raw) {
		plain, err := configcrypt.Decrypt(raw, keys)
		if err != nil {
			return true, err
		}
		clear(plain)
		return true, nil
	}
	if _, err := topology.ParseSecrets(raw); err != nil {
		return false, fmt.Errorf("当前的 moox.secrets.toml 校验没有通过，先修好再加密：%w", err)
	}
	sealed, err := configcrypt.Encrypt(raw, keys)
	if err != nil {
		return false, err
	}
	return false, replaceFile(path, sealed)
}
