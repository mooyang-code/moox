package configinit

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

// 明文秘密文件首次加密、已加密的只核对不改动、换电脑（没有解密密钥）要提示、校验不过的不加密。
func TestEncryptFileIsIdempotent(t *testing.T) {
	rendered := sampleRendered(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "moox.toml")
	secrets := filepath.Join(dir, topology.SecretsFileName)
	if err := os.WriteFile(path, rendered.Config, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secrets, rendered.Secrets, 0o600); err != nil {
		t.Fatal(err)
	}
	keys := &configcrypt.MemoryStore{}
	already, err := EncryptFile(path, keys)
	if err != nil || already {
		t.Fatalf("第一次应加密秘密文件: %v %v", already, err)
	}
	raw, _ := os.ReadFile(secrets)
	if plain, err := configcrypt.Decrypt(raw, keys); err != nil || string(plain) != string(rendered.Secrets) {
		t.Fatal("加密后应能解开且内容不变")
	}
	if config, _ := os.ReadFile(path); string(config) != string(rendered.Config) {
		t.Fatal("moox.toml 不加密")
	}
	already, err = EncryptFile(secrets, keys)
	if err != nil || !already {
		t.Fatalf("已加密的文件只核对: %v %v", already, err)
	}
	if again, _ := os.ReadFile(secrets); !bytes.Equal(again, raw) {
		t.Fatal("已加密的文件不应被改动")
	}
	if _, err := EncryptFile(path, &configcrypt.MemoryStore{}); !errors.Is(err, configcrypt.ErrKeyMissing) {
		t.Fatalf("换一台电脑（没有密钥）时应提示，实际 %v", err)
	}
	broken := filepath.Join(t.TempDir(), topology.SecretsFileName)
	_ = os.WriteFile(broken, []byte("unknown = 1\n"), 0o600)
	if _, err := EncryptFile(broken, keys); err == nil {
		t.Fatal("校验不过的秘密文件不应加密")
	}
}
