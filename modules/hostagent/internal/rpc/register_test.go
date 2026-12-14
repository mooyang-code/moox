package rpc

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/hostagent/internal/app"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go"
)

func TestRegister_InvalidInputs_ShouldReturnError(t *testing.T) {
	a := &app.Agent{}
	assert.Error(t, Register(nil, a))
	assert.Error(t, Register(nil, nil))
}

func TestRegister_ConfiguredService_ShouldSucceed(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "trpc_go.yaml"))
	require.NoError(t, err)
	// 复制一份到临时目录、文件日志改写到那里，不在源码目录里留下 logs/。
	dir := t.TempDir()
	raw = bytes.ReplaceAll(raw, []byte("log_path: ./logs"), []byte("log_path: "+dir))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "trpc_go.yaml"), raw, 0o600))
	t.Chdir(dir)

	require.NoError(t, Register(trpc.NewServer(), &app.Agent{}))
}
