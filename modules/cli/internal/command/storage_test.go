package command

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestRunStorageMaintenanceBinaryDelegatesRepairView(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	var script string
	if runtime.GOOS == "windows" {
		script = filepath.Join(dir, "storage-cli.cmd")
		body := "@echo off\r\n(\r\nfor %%A in (%*) do @echo %%~A\r\n) > \"" + argsFile + "\"\r\n"
		require.NoError(t, os.WriteFile(script, []byte(body), 0o644))
	} else {
		script = filepath.Join(dir, "storage-cli")
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+argsFile+"\"\n"), 0o755))
	}
	t.Setenv("MOOX_STORAGE_CLI", script)

	var stdout, stderr bytes.Buffer
	require.NoError(t, runStorageMaintenanceBinaryAction(context.Background(), nil, &stdout, &stderr, "repair-view", []string{"--space-id", "crypto", "--yes"}))
	raw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Equal(t, "repair-view\n--space-id\ncrypto\n--yes\n", strings.ReplaceAll(string(raw), "\r\n", "\n"))
}

func TestStorageRemoteArgsAddPathDefaultsAndDefaultToPreview(t *testing.T) {
	repair := storageMaintenanceActions[0]
	require.Equal(t, "repair-view", repair.Action)
	args := storageRemoteArgs(repair, "/data/moox", []string{"--space-id", "crypto", "--dataset-id", "dataset_v1"})
	require.Equal(t, []string{
		"--space-id", "crypto", "--dataset-id", "dataset_v1",
		"--storage-conf", "/data/moox/config/storage-primary/storage.yaml",
		"--view-conf", "/data/moox/config/storage-view/storage.yaml",
		"--dry-run",
	}, args, "没有 --yes 时默认预览")

	args = storageRemoteArgs(repair, "/data/moox", []string{"--storage-conf=/custom.yaml", "-view-conf", "/custom-view.yaml", "--yes"})
	require.Equal(t, []string{"--storage-conf=/custom.yaml", "-view-conf", "/custom-view.yaml", "--yes"}, args, "用户给了的路径与 --yes 不改动")

	args = storageRemoteArgs(repair, "/r", []string{"--dry-run"})
	require.NotContains(t, args[1:], "--dry-run", "已经有 --dry-run 不重复加")
}

func TestStorageMaintenanceRunsOnStorageHostWithLogScript(t *testing.T) {
	t.Setenv("MOOX_STORAGE_CLI", "")
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: "{\"status\":\"dry_run\"}\n"}}
	useHostFake(t, fake)
	var repair *cobra.Command
	for _, action := range storageMaintenanceActions {
		if action.Action == "repair-view" {
			repair = action.command()
		}
	}
	var out, errOut bytes.Buffer
	repair.SetOut(&out)
	repair.SetErr(&errOut)
	repair.SetContext(context.Background())
	require.NoError(t, repair.RunE(repair, []string{"--host", "storage", "--space-id", "crypto", "--dataset-id", "dataset_v1", "--consumer", "view_0123456789ab"}))
	require.Len(t, fake.ran, 1)
	argv := fake.ran[0]
	require.Equal(t, []string{"sh", "-c"}, argv[:2])
	require.Equal(t, storageRemoteScript, argv[2])
	require.Equal(t, []string{"sh", "/data/moox/logs/storage-maintenance", "repair-view", "/data/moox/bin/moox-storage-cli", "repair-view"}, argv[3:8])
	require.Contains(t, argv, "--dry-run")
	require.NotContains(t, argv, "--host", "--host 由 moox-cli 取走，不传给存储机")
	require.Equal(t, "{\"status\":\"dry_run\"}\n", out.String())

	fake.result, fake.runErr = setupssh.Result{Stderr: "need --yes", ExitCode: 2}, errors.New("ssh_command_failed")
	err := repair.RunE(repair, []string{"--host", "storage", "--yes"})
	var exit *hostExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 2, exit.ExitCode())
	require.Contains(t, errOut.String(), "need --yes")
}

func TestStorageMaintenanceNeedsStorageHostWhenNoneDeployed(t *testing.T) {
	t.Setenv("MOOX_STORAGE_CLI", "")
	useHostFake(t, &hostFakeSSH{})
	period := storageMaintenanceActions[len(storageMaintenanceActions)-1].command()
	period.SetContext(context.Background())
	period.SetOut(&bytes.Buffer{})
	err := period.RunE(period, []string{"--path", "/x"})
	require.ErrorContains(t, err, "没有部署 storage-primary")
}

func TestStorageMaintenanceHelpDoesNotNeedRemote(t *testing.T) {
	previous := openHostRemoteForCommand
	openHostRemoteForCommand = func(string) (*hostRemote, error) {
		t.Fatal("--help 不能连接主机")
		return nil, nil
	}
	t.Cleanup(func() { openHostRemoteForCommand = previous })
	cmd := storageMaintenanceActions[0].command()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, cmd.RunE(cmd, []string{"--help"}))
	require.Contains(t, out.String(), "经 SSH 在存储机上执行")
}

func TestHasCLIFlag(t *testing.T) {
	require.True(t, hasCLIFlag([]string{"--yes"}, "--yes"))
	require.True(t, hasCLIFlag([]string{"-yes"}, "--yes"))
	require.True(t, hasCLIFlag([]string{"--storage-conf=/x"}, "--storage-conf"))
	require.False(t, hasCLIFlag([]string{"--yesterday"}, "--yes"))
	require.False(t, hasCLIFlag([]string{"--", "--yes"}, "--yes"))
}

func TestStorageMaintenanceStripsGlobalOperatorDirFlag(t *testing.T) {
	t.Setenv("MOOX_STORAGE_CLI", "")
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: "{\"status\":\"dry_run\"}\n"}}
	useHostFake(t, fake)

	mountCommands(rootCmd)
	var out, errOut bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&errOut)
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
	})
	rootCmd.SetArgs([]string{"--operator-dir", "/tmp/custom-op", "storage", "repair-view", "--host", "storage", "--space-id", "crypto", "--dataset-id", "dataset_v1"})
	require.Equal(t, 0, execute(rootCmd, &errOut), errOut.String())
	require.Len(t, fake.ran, 1)
	require.NotContains(t, fake.ran[0], "--operator-dir", "--operator-dir 不得泄漏给远端 moox-storage-cli")
	require.NotContains(t, fake.ran[0], "/tmp/custom-op")
}

func TestStorageMaintenanceRegistersTagHistoryActions(t *testing.T) {
	byAction := make(map[string]storageMaintenanceAction, len(storageMaintenanceActions))
	for _, a := range storageMaintenanceActions {
		byAction[a.Action] = a
	}

	migrate, ok := byAction["migrate-metadata"]
	require.True(t, ok)
	require.Equal(t, []string{
		"--storage-conf", "/data/moox/config/storage-primary/storage.yaml",
		"--dry-run",
	}, storageRemoteArgs(migrate, "/data/moox", nil))

	exportAct, ok := byAction["export-tag-history"]
	require.True(t, ok)
	require.Equal(t, []string{
		"--space-id", "crypto",
		"--storage-conf", "/data/moox/config/storage-primary/storage.yaml",
	}, storageRemoteArgs(exportAct, "/data/moox", []string{"--space-id", "crypto"}), "只读导出不自动追加 --dry-run")

	for _, name := range []string{"import-tag-history", "derive-tag-history"} {
		act, exists := byAction[name]
		require.True(t, exists, "missing action %s", name)
		args := storageRemoteArgs(act, "/data/moox", []string{"--input", "/tmp/in.jsonl"})
		require.Contains(t, args, "--storage-conf")
		require.Contains(t, args, "--dry-run")
	}
}

func TestStorageExportStreamsDirectWithoutOutputFlag(t *testing.T) {
	t.Setenv("MOOX_STORAGE_CLI", "")
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: "{\"event_type\":\"anchor\"}\n"}}
	useHostFake(t, fake)

	var exportCmd *cobra.Command
	for _, action := range storageMaintenanceActions {
		if action.Action == "export-tag-history" {
			exportCmd = action.command()
		}
	}
	require.NotNil(t, exportCmd)

	// 未传 --output 时直接透传远端二进制 stdout/stderr，不走 storageRemoteScript 的 2>&1 合流。
	var out, errOut bytes.Buffer
	exportCmd.SetOut(&out)
	exportCmd.SetErr(&errOut)
	exportCmd.SetContext(context.Background())
	require.NoError(t, exportCmd.RunE(exportCmd, []string{"--host", "storage", "--space-id", "crypto"}))
	require.Len(t, fake.ran, 1)
	require.Equal(t, []string{
		"/data/moox/bin/moox-storage-cli", "export-tag-history",
		"--space-id", "crypto",
		"--storage-conf", "/data/moox/config/storage-primary/storage.yaml",
	}, fake.ran[0])
	require.Equal(t, "{\"event_type\":\"anchor\"}\n", out.String())

	// 显式传 --output - / --output=- / -output - / --output "" 也走直接透传。
	for _, flagArgs := range [][]string{
		{"--host", "storage", "--output", "-"},
		{"--host", "storage", "--output=-"},
		{"--host", "storage", "-output", "-"},
		{"--host", "storage", "--output="},
	} {
		out.Reset()
		prevLen := len(fake.ran)
		require.NoError(t, exportCmd.RunE(exportCmd, flagArgs))
		require.Len(t, fake.ran, prevLen+1)
		require.Equal(t, "/data/moox/bin/moox-storage-cli", fake.ran[prevLen][0], "args=%v 应直接透传 stdout", flagArgs)
	}

	// 传了实际文件路径的 --output 时走 storageRemoteScript 记录维护日志。
	out.Reset()
	prevLen := len(fake.ran)
	require.NoError(t, exportCmd.RunE(exportCmd, []string{"--host", "storage", "--output", "/tmp/out.jsonl"}))
	require.Len(t, fake.ran, prevLen+1)
	require.Equal(t, []string{"sh", "-c"}, fake.ran[prevLen][:2])
}

func TestRunStorageMaintenanceBinaryAllowsZeroArgMigrate(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	var script string
	if runtime.GOOS == "windows" {
		script = filepath.Join(dir, "storage-cli.cmd")
		body := "@echo off\r\n(\r\nfor %%A in (%*) do @echo %%~A\r\n) > \"" + argsFile + "\"\r\n"
		require.NoError(t, os.WriteFile(script, []byte(body), 0o644))
	} else {
		script = filepath.Join(dir, "storage-cli")
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+argsFile+"\"\n"), 0o755))
	}
	t.Setenv("MOOX_STORAGE_CLI", script)

	var stdout, stderr bytes.Buffer
	require.NoError(t, runStorageMaintenanceBinaryAction(context.Background(), nil, &stdout, &stderr, "migrate-metadata", nil))
	raw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Equal(t, "migrate-metadata\n", strings.ReplaceAll(string(raw), "\r\n", "\n"))
}
