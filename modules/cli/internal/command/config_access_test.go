package command

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
)

// configSetFixture 写一份能通过校验的 moox.toml，label 是字符串、port 是整数。
func configSetFixture(t *testing.T) string {
	t.Helper()
	t.Cleanup(configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{}))
	path := filepath.Join(t.TempDir(), "moox.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[eventbus]
port = 4333

[hosts.control]
label = "控制机"
address = "203.0.113.8"
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "storage-primary"]
`), 0o600))
	return path
}

// 命令行上只写 表名.键 时，新值从标准输入读（去掉结尾的换行），输出里不出现这个值。
func TestConfigSetReadsTheValueFromStdin(t *testing.T) {
	path := configSetFixture(t)
	t.Cleanup(func() { stdinIsTerminal = isTerminalInput })
	stdinIsTerminal = func(io.Reader) bool { return false }

	cmd := newConfigSetCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader("存储主机\n"))
	cmd.SetArgs([]string{"hosts.control.label", "--file", path, "--yes"})
	require.NoError(t, cmd.Execute())

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(after), `label = "存储主机"`)
	assert.Contains(t, stdout.String(), `"written":true`)
	assert.NotContains(t, stdout.String()+stderr.String(), "存储主机", "输出里不出现配置值")
}

// 在终端上只写 表名.键 时提示输入且不回显；纯数字的新值写进字符串键仍是字符串。
func TestConfigSetPromptsWithoutEchoingOnATerminal(t *testing.T) {
	path := configSetFixture(t)
	t.Cleanup(func() { stdinIsTerminal, readHiddenInput = isTerminalInput, readHiddenInputFrom })
	stdinIsTerminal = func(io.Reader) bool { return true }
	readHiddenInput = func(io.Reader) (string, error) { return "123456", nil }

	cmd := newConfigSetCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"hosts.control.label", "--file", path, "--yes"})
	require.NoError(t, cmd.Execute())

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(after), `label = "123456"`, "字符串键的新值仍写成字符串")
	assert.Contains(t, stderr.String(), "不回显")
	assert.NotContains(t, stdout.String()+stderr.String(), "123456", "输入的值不回显")
}

// 整数键只接受整数，报错里不带值。
func TestConfigSetRefusesAValueOfAnotherType(t *testing.T) {
	path := configSetFixture(t)
	cmd := newConfigSetCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"eventbus.port=四千", "--file", path, "--yes"})
	err := cmd.Execute()
	require.ErrorContains(t, err, "原来是整数")
	assert.NotContains(t, err.Error(), "四千")
}

// 读到空的新值就报错不写回：标准输入是空的（Agent 的 shell、定时任务）、在终端上粘贴失败只按了回车，都不把原值悄悄清空。
func TestConfigSetRefusesAnEmptyNewValue(t *testing.T) {
	for _, onATerminal := range []bool{false, true} {
		path := configSetFixture(t)
		t.Cleanup(func() { stdinIsTerminal, readHiddenInput = isTerminalInput, readHiddenInputFrom })
		stdinIsTerminal = func(io.Reader) bool { return onATerminal }
		readHiddenInput = func(io.Reader) (string, error) { return "", nil }

		cmd := newConfigSetCommand()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetIn(strings.NewReader(""))
		cmd.SetArgs([]string{"hosts.control.label", "--file", path, "--yes"})
		require.ErrorContains(t, cmd.Execute(), "没有读到新值")

		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(after), `label = "控制机"`, "原值没有被清空")
	}
}
