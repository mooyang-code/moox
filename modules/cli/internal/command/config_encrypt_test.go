package command

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

// 首次加密报 encrypted，已加密的报 already_encrypted；未传 --file 时默认按全局解析；错误原样传给调用方。
func TestConfigEncryptCommandReportsStatus(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(topology.ConfigEnv, "")

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	wantDefault := filepath.Join(home, ".config", "moox", topology.FileName)
	original := encryptConfigFile
	t.Cleanup(func() { encryptConfigFile = original })
	for already, want := range map[bool]string{false: `"status":"encrypted"`, true: `"status":"already_encrypted"`} {
		encryptConfigFile = func(path string) (bool, error) {
			if path != wantDefault {
				t.Fatalf("路径 = %q，期望 %q", path, wantDefault)
			}
			return already, nil
		}
		cmd := newConfigEncryptCommand()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("输出 = %s，应含 %s", stdout.String(), want)
		}
	}
	// --secrets 自动指向同目录的 moox.secrets.toml。
	wantSecrets := filepath.Join(home, ".config", "moox", topology.SecretsFileName)
	encryptConfigFile = func(path string) (bool, error) {
		if path != wantSecrets {
			t.Fatalf("--secrets 路径 = %q，期望 %q", path, wantSecrets)
		}
		return false, nil
	}
	cmd := newConfigEncryptCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--secrets"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	encryptConfigFile = func(string) (bool, error) {
		return false, errors.New("这台电脑上没有解密秘密文件的密钥")
	}
	cmd = newConfigEncryptCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err == nil {
		t.Fatal("错误应传给调用方")
	}
}
