package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsoleOpenPrintOnlyAndBrowserFallback(t *testing.T) {
	manifest := writeTestSetupManifest(t)
	var openedURLs []string
	previous := openSystemBrowser
	openSystemBrowser = func(u string) error {
		openedURLs = append(openedURLs, u)
		return nil
	}
	t.Cleanup(func() { openSystemBrowser = previous })

	run := func(cmdArgs ...string) (map[string]any, error) {
		cmd := newConsoleCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(cmdArgs)
		cmd.SetContext(context.Background())
		err := cmd.Execute()
		if err != nil {
			return nil, err
		}
		var payload map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &payload), out.String())
		return payload, nil
	}

	// --print-only 不触发系统浏览器
	got, err := run("open", "secrets", "--file", manifest, "--print-only")
	require.NoError(t, err)
	assert.Equal(t, "secrets", got["page"])
	assert.Equal(t, "https://198.51.100.10:9527/#/settings/secrets", got["url"])
	assert.Equal(t, false, got["opened"])
	assert.Empty(t, openedURLs)

	// 默认 home 弹页成功
	got, err = run("open", "--file", manifest)
	require.NoError(t, err)
	assert.Equal(t, "home", got["page"])
	assert.Equal(t, "https://198.51.100.10:9527", got["url"])
	assert.Equal(t, true, got["opened"])
	assert.Equal(t, []string{"https://198.51.100.10:9527"}, openedURLs)

	// 其他页面路由正确
	for page, suffix := range map[string]string{
		"monitor": "/#/ops/monitor",
		"logs":    "/#/ops/logs",
		"trade":   "/#/trading/live",
		"paper":   "/#/trading/paper",
		"testnet": "/#/trading/testnet",
		"blocked": "/#/trading/blocked",
	} {
		got, err = run("open", page, "--file", manifest, "--print-only")
		require.NoError(t, err, page)
		assert.Equal(t, "https://198.51.100.10:9527"+suffix, got["url"], page)
	}

	// 未知页面报错
	_, err = run("open", "unknown-page", "--file", manifest)
	require.ErrorContains(t, err, "未知管理台页面")

	// 无图形界面弹页失败时降级输出 URL，不中断命令
	openSystemBrowser = func(string) error { return errors.New("no DISPLAY") }
	got, err = run("open", "monitor", "--file", manifest)
	require.NoError(t, err)
	assert.Equal(t, false, got["opened"])
	assert.Equal(t, "https://198.51.100.10:9527/#/ops/monitor", got["url"])
	assert.Contains(t, got["error"], "no DISPLAY")
}

func TestSecretOpenAndMonitorChannelOpenShortcuts(t *testing.T) {
	manifest := writeTestSetupManifest(t)
	var openedURLs []string
	previous := openSystemBrowser
	openSystemBrowser = func(u string) error {
		openedURLs = append(openedURLs, u)
		return nil
	}
	t.Cleanup(func() { openSystemBrowser = previous })

	secretCmd := newSecretOpenCommand()
	var out bytes.Buffer
	secretCmd.SetOut(&out)
	secretCmd.SetArgs([]string{"--file", manifest})
	require.NoError(t, secretCmd.Execute())
	assert.Contains(t, out.String(), "https://198.51.100.10:9527/#/settings/secrets")

	// monitor channel open 复用 monitorFlags.File
	oldFile := monitorFlags.File
	monitorFlags.File = manifest
	t.Cleanup(func() { monitorFlags.File = oldFile })
	chCmd := newMonitorChannelCommand()
	out.Reset()
	chCmd.SetOut(&out)
	chCmd.SetArgs([]string{"open"})
	require.NoError(t, chCmd.Execute())
	assert.Contains(t, out.String(), "https://198.51.100.10:9527/#/ops/monitor")
	assert.Equal(t, []string{
		"https://198.51.100.10:9527/#/settings/secrets",
		"https://198.51.100.10:9527/#/ops/monitor",
	}, openedURLs)
}
