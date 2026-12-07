package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stdinRecordingFakeSSH struct {
	hostFakeSSH
	stdinData string
}

func (s *stdinRecordingFakeSSH) Run(ctx context.Context, argv []string, stdin io.Reader) (setupssh.Result, error) {
	if stdin != nil {
		raw, _ := io.ReadAll(stdin)
		s.stdinData = string(raw)
	}
	return s.hostFakeSSH.Run(ctx, argv, nil)
}

func writeTestManifestAndSecrets(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	manifest := filepath.Join(dir, "moox.toml")
	rawManifest := `[paths]
deploy_root = "/opt/moox"

[hosts.control]
address = "198.51.100.10"
region = "ap-shanghai"
ssh = { username = "ubuntu", private_key_file = "~/.ssh/moox_ed25519" }

[deployments]
control = ["admin", "monitor", "eventbus"]
`
	require.NoError(t, os.WriteFile(manifest, []byte(rawManifest), 0o600))
	secretsPath := topology.SecretsPathFor(manifest)
	plainSecrets := `[admin]
username = "opsadmin"
password = "old-secret-password"

[tencent_cloud]
secret_id = "AKIDTEST123456"
secret_key = "TESTSECRETKEY123456"
`
	encrypted, err := configcrypt.Encrypt([]byte(plainSecrets), configcrypt.Default())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(secretsPath, encrypted, 0o600))
	return manifest, secretsPath
}

func TestSetupSetPasswordRejectsNonTTYAndValidatesInput(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)
	manifest, _ := writeTestManifestAndSecrets(t)

	prevTerm := stdinIsTerminal
	prevRead := readHiddenInput
	t.Cleanup(func() {
		stdinIsTerminal = prevTerm
		readHiddenInput = prevRead
	})

	run := func(args ...string) (string, string, error) {
		cmd := newSetupSetPasswordCommand()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		cmd.SetContext(context.Background())
		err := cmd.Execute()
		return out.String(), errOut.String(), err
	}

	// 非 TTY 必须拒绝
	stdinIsTerminal = func(io.Reader) bool { return false }
	_, _, err := run("--file", manifest)
	require.ErrorContains(t, err, "交互式终端（TTY）")

	// 两次输入不一致拒绝
	stdinIsTerminal = func(io.Reader) bool { return true }
	inputs := []string{"NewPass123!", "DifferentPass!"}
	readHiddenInput = func(io.Reader) (string, error) {
		v := inputs[0]
		inputs = inputs[1:]
		return v, nil
	}
	_, _, err = run("--file", manifest)
	require.ErrorContains(t, err, "两次输入的密码不一致")

	// 超过 72 字节拒绝
	inputs = []string{strings.Repeat("a", 73)}
	_, _, err = run("--file", manifest)
	require.ErrorContains(t, err, "72 字节")
}

func TestSetupSetPasswordUpdatesRemoteAndSyncsEncryptedSecretsWithoutLeaking(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)
	manifest, _ := writeTestManifestAndSecrets(t)

	cfg, err := topology.Load(manifest)
	require.NoError(t, err)
	fake := &stdinRecordingFakeSSH{
		hostFakeSSH: hostFakeSSH{result: setupssh.Result{Stdout: `{"status":"ok","action":"updated","username":"opsadmin"}`}},
	}
	remote := newHostRemote(cfg, "")
	remote.dial = func(context.Context, topology.Host) (setupssh.Client, error) { return fake, nil }
	prevRemote := openHostRemoteForCommand
	openHostRemoteForCommand = func(string) (*hostRemote, error) { return remote, nil }
	t.Cleanup(func() { openHostRemoteForCommand = prevRemote })

	prevTerm := stdinIsTerminal
	prevRead := readHiddenInput
	t.Cleanup(func() {
		stdinIsTerminal = prevTerm
		readHiddenInput = prevRead
	})
	stdinIsTerminal = func(io.Reader) bool { return true }
	const newPass = "Ultra-Secret-New-Pass-2026!"
	inputs := []string{newPass, newPass}
	readHiddenInput = func(io.Reader) (string, error) {
		v := inputs[0]
		inputs = inputs[1:]
		return v, nil
	}

	cmd := newSetupSetPasswordCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--file", manifest})
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.Execute())

	// 核对远端命令参数与 stdin 密码传输
	require.Len(t, fake.ran, 1)
	assert.Equal(t, []string{
		"/opt/moox/bin/moox-admin-cli", "user", "set-password",
		"--db-path", "/opt/moox/data/admin/admin.db",
		"--username", "opsadmin",
		"--password-stdin",
	}, fake.ran[0])
	assert.Equal(t, newPass+"\n", fake.stdinData)

	// 输出绝不含明文密码
	assert.NotContains(t, stdout.String()+stderr.String(), newPass)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &decoded), stdout.String())
	assert.Equal(t, "updated", decoded["status"])
	assert.Equal(t, "opsadmin", decoded["username"])
	assert.Equal(t, true, decoded["secrets_synced"])

	// 本地加密 moox.secrets.toml 确实已被新密码更新
	updatedSecrets, err := topology.LoadSecrets(manifest)
	require.NoError(t, err)
	defer updatedSecrets.Clear()
	assert.Equal(t, newPass, updatedSecrets.Admin.Password)

	// 模拟本地同步失败时的恢复提示（同样不泄露密码）
	prevSync := syncLocalAdminPassword
	syncLocalAdminPassword = func(string, string) (configinit.SetConfigReport, error) {
		return configinit.SetConfigReport{}, errors.New("disk full")
	}
	t.Cleanup(func() { syncLocalAdminPassword = prevSync })

	inputs = []string{newPass, newPass}
	cmd = newSetupSetPasswordCommand()
	stdout.Reset()
	stderr.Reset()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--file", manifest})
	err = cmd.Execute()
	require.ErrorContains(t, err, "moox-cli config set --file")
	assert.NotContains(t, err.Error()+stdout.String()+stderr.String(), newPass)
}
