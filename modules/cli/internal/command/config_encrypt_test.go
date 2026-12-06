package command

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// 首次加密报 encrypted，已加密的报 already_encrypted；错误原样传给调用方。
func TestConfigEncryptCommandReportsStatus(t *testing.T) {
	original := encryptConfigFile
	t.Cleanup(func() { encryptConfigFile = original })
	for already, want := range map[bool]string{false: `"status":"encrypted"`, true: `"status":"already_encrypted"`} {
		encryptConfigFile = func(path string) (bool, error) {
			if path != "./moox.toml" {
				t.Fatalf("路径 = %q", path)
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
	encryptConfigFile = func(string) (bool, error) {
		return false, errors.New("这台电脑上没有解密秘密文件的密钥")
	}
	cmd := newConfigEncryptCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err == nil {
		t.Fatal("错误应传给调用方")
	}
}
