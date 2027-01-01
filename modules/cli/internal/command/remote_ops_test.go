package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

func useMultiHostFake(t *testing.T, fake *hostFakeSSH, dialErrByHost map[string]error) *hostRemote {
	t.Helper()
	manifest := &topology.Config{
		Paths: topology.Paths{DeployRoot: "/data/moox"},
		HostCatalog: map[string]topology.HostDefinition{
			"control": {Address: "198.51.100.10", SSH: topology.SSHConfig{Port: 22, Username: "ubuntu"}},
			"storage": {Address: "198.51.100.20", SSH: topology.SSHConfig{Port: 22, Username: "ubuntu"}},
			"trading": {Address: "198.51.100.30", SSH: topology.SSHConfig{Port: 22, Username: "ubuntu"}},
			"factor":  {Address: "192.168.1.50", Reachability: "outbound", SSH: topology.SSHConfig{Port: 22, Username: "ubuntu"}},
		},
		Deployments: map[string][]string{
			"control": {"admin", "monitor", "host-gateway"},
			"storage": {"storage-primary", "eventbus", "host-gateway"},
			"trading": {"trade", "strategy", "host-gateway"},
			"factor":  {"factor-engine", "archive-worker", "host-gateway"},
		},
	}
	remote := newHostRemote(manifest, "")
	remote.dial = func(_ context.Context, host topology.Host) (setupssh.Client, error) {
		if dialErrByHost != nil {
			if err, ok := dialErrByHost[host.Name]; ok && err != nil {
				return nil, err
			}
		}
		return fake, nil
	}
	previous := openHostRemoteForCommand
	openHostRemoteForCommand = func(string) (*hostRemote, error) { return remote, nil }
	t.Cleanup(func() { openHostRemoteForCommand = previous })
	return remote
}

func execCobra(cmd *cobra.Command, args ...string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	cmd.SetContext(context.Background())
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestEventBusRotatePreviewOrderAndExecute(t *testing.T) {
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: `{"rotated":"collector","token":"DO-NOT-PRINT-ME"}`}}
	useMultiHostFake(t, fake, nil)

	// 不带 --yes 仅预览，不发 SSH，按 eventbus -> control -> 其余主机排序
	out, _, err := execCobra(newEventBusRotateCommand(), "--credential", "collector")
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	preview := parsePreview(t, out)
	assert.Equal(t, "eventbus_rotate", preview["action"])
	assert.Equal(t, "control", preview["control_host"])
	hosts := preview["fanout_hosts"].([]any)
	require.Len(t, hosts, 4)
	assert.Equal(t, "storage", hosts[0], "EventBus 所在主机必须排第一")
	assert.Equal(t, "control", hosts[1], "控制机排第二")

	// 带 --yes 执行轮换，且不把远端可能返回的令牌透传到 stdout
	out, _, err = execCobra(newEventBusRotateCommand(), "--credential", "collector", "--yes")
	require.NoError(t, err)
	require.Len(t, fake.ran, 1)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-admin-cli", "eventbus-credentials", "rotate",
		"--db-path", "/data/moox/data/admin/admin.db",
		"--encryption-key-file", "/data/moox/secrets/admin-master.key",
		"--credential", "collector",
		"--confirm",
	}, fake.ran[0])
	assert.NotContains(t, out, "DO-NOT-PRINT-ME")
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, "rotated", decoded["status"])
	assert.Len(t, decoded["next_commands"], 4)
}

func TestStrategyAndEventBusMigratePreviewAndExecute(t *testing.T) {
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: `{"status":"ok"}` + "\n"}}
	useMultiHostFake(t, fake, nil)

	// strategy migrate-db：不带 --yes 仅预览，不发 SSH
	out, _, err := execCobra(newStrategyMigrateDBCommand())
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	preview := parsePreview(t, out)
	assert.Equal(t, "strategy_migrate_db", preview["action"])
	assert.Equal(t, "trading", preview["host"])

	// strategy migrate-db --yes：走 SSH 执行远端 moox-strategy migrate-db --yes
	out, _, err = execCobra(newStrategyMigrateDBCommand(), "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, `"status":"ok"`)
	require.Len(t, fake.ran, 1)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-strategy", "migrate-db",
		"--config", "/data/moox/config/strategy/app.yaml",
		"--yes",
	}, fake.ran[0])

	// eventbus migrate-format：不带 --yes 仅预览
	fake.ran = nil
	out, _, err = execCobra(newEventBusMigrateFormatCommand())
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	preview = parsePreview(t, out)
	assert.Equal(t, "eventbus_migrate_format", preview["action"])
	assert.Equal(t, "storage", preview["host"])

	// eventbus migrate-format --yes：走 SSH 执行远端 moox-eventbus migrate-format --yes
	out, _, err = execCobra(newEventBusMigrateFormatCommand(), "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, `"status":"ok"`)
	require.Len(t, fake.ran, 1)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-eventbus", "migrate-format",
		"--config", "/data/moox/config/eventbus/app.yaml",
		"--yes",
	}, fake.ran[0])
}

func TestHostKeysListAndDeletePreview(t *testing.T) {
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: `{"status":"ok","identities":[]}` + "\n"}}
	useMultiHostFake(t, fake, nil)

	out, _, err := execCobra(newHostKeysCommand(), "list")
	require.NoError(t, err)
	assert.Contains(t, out, `"status":"ok"`)
	require.Len(t, fake.ran, 1)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-admin-cli", "keys", "list",
		"--db-path", "/data/moox/data/admin/admin.db",
	}, fake.ran[0])

	fake.ran = nil
	out, _, err = execCobra(newHostKeysCommand(), "delete", "--identity", "old-cli")
	require.NoError(t, err)
	assert.Empty(t, fake.ran, "delete 不带 --yes 仅预览")
	assert.Equal(t, "host_keys_delete", parsePreview(t, out)["action"])

	_, _, err = execCobra(newHostKeysCommand(), "delete", "--identity", "old-cli", "--yes")
	require.NoError(t, err)
	require.Len(t, fake.ran, 1)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-admin-cli", "keys", "delete",
		"--db-path", "/data/moox/data/admin/admin.db",
		"--identity", "old-cli",
	}, fake.ran[0])
}

func TestArchiveWorkerRemoteOpsAndOutboundHint(t *testing.T) {
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: "ok\n"}}
	useMultiHostFake(t, fake, nil)

	// check-objectstore --large
	out, _, err := execCobra(newArchiveWorkerCommand(), "check-objectstore", "--large")
	require.NoError(t, err)
	assert.Equal(t, "ok\n", out)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-archive-worker", "objectstore-check",
		"--config", "/data/moox/config/archive-worker/app.yaml",
		"--large",
	}, fake.ran[0])

	// --key 缺少 --sha256 拒绝
	_, _, err = execCobra(newArchiveWorkerCommand(), "check-objectstore", "--key", "a/b.csv.gz")
	require.ErrorContains(t, err, "--key 与 --sha256 必须同时提供")

	// probe
	fake.ran = nil
	_, _, err = execCobra(newArchiveWorkerCommand(), "probe", "--space", "crypto", "--dataset", "kline_1m", "--span", "30m", "--page-rows", "500", "--pages", "3")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-archive-worker", "probe",
		"--config", "/data/moox/config/archive-worker/app.yaml",
		"--space", "crypto", "--dataset", "kline_1m",
		"--span", "30m", "--page-rows", "500", "--pages", "3",
	}, fake.ran[0])

	// check-config
	fake.ran = nil
	_, _, err = execCobra(newArchiveWorkerCommand(), "check-config")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-archive-worker", "check-config",
		"--config", "/data/moox/config/archive-worker/app.yaml",
	}, fake.ran[0])

	// 只出站主机 SSH 连不上时附带局域网指引
	useMultiHostFake(t, fake, map[string]error{"factor": errors.New("connection timed out")})
	_, _, err = execCobra(newArchiveWorkerCommand(), "check-config")
	require.ErrorContains(t, err, "只能出站")
	require.ErrorContains(t, err, "局域网")
}

func TestFactorEngineRemoteOpsPreviewAndExecute(t *testing.T) {
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: "done\n"}}
	useMultiHostFake(t, fake, nil)

	// tune（只读直接执行）
	out, _, err := execCobra(newFactorEngineTuneCommand(), "--memory-gib", "64", "--tasks", "6", "--series", "1000")
	require.NoError(t, err)
	assert.Equal(t, "done\n", out)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-factor-engine", "tune",
		"--config", "/data/moox/config/factor-engine/engine.yaml",
		"--memory-gib", "64", "--tasks", "6", "--series", "1000",
	}, fake.ran[0])

	// reconcile：无 --yes 预览并提示停引擎
	fake.ran = nil
	out, _, err = execCobra(newFactorEngineReconcileCommand(), "--task", "ft_1", "--subject", "BTC-USDT,ETH-USDT")
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	preview := parsePreview(t, out)
	assert.Equal(t, "factor_engine_reconcile", preview["action"])
	assert.Contains(t, preview["note"], "setup stop --host factor --component factor-engine --yes")
	assert.Contains(t, preview["note"], "setup start-component --host factor --component factor-engine --yes")

	// reconcile --yes 执行
	_, _, err = execCobra(newFactorEngineReconcileCommand(), "--task", "ft_1", "--subject", "BTC-USDT,ETH-USDT", "--yes")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-factor-engine", "reconcile",
		"--config", "/data/moox/config/factor-engine/engine.yaml",
		"--task", "ft_1", "--subject", "BTC-USDT", "--subject", "ETH-USDT",
	}, fake.ran[0])

	// reset-gap-ledger：无 --yes 预览；--yes 传递 --yes 给远端
	fake.ran = nil
	out, _, err = execCobra(newFactorEngineResetGapLedgerCommand())
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	assert.Equal(t, "factor_engine_reset_gap_ledger", parsePreview(t, out)["action"])

	_, _, err = execCobra(newFactorEngineResetGapLedgerCommand(), "--yes")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-factor-engine", "reset-gap-ledger",
		"--config", "/data/moox/config/factor-engine/engine.yaml",
		"--yes",
	}, fake.ran[0])

	// reset-local-state：无 --yes 预览；--yes 传递 --yes 给远端
	fake.ran = nil
	out, _, err = execCobra(newFactorEngineResetLocalStateCommand())
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	assert.Equal(t, "factor_engine_reset_local_state", parsePreview(t, out)["action"])

	_, _, err = execCobra(newFactorEngineResetLocalStateCommand(), "--yes")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-factor-engine", "reset-local-state",
		"--config", "/data/moox/config/factor-engine/engine.yaml",
		"--yes",
	}, fake.ran[0])

	// backfill：无 --yes 预览；--yes 执行
	fake.ran = nil
	out, _, err = execCobra(newFactorEngineBackfillCommand(), "--task", "ft_1", "--bars", "2000", "--subject", "BTC-USDT")
	require.NoError(t, err)
	assert.Empty(t, fake.ran)
	assert.Equal(t, "factor_engine_backfill", parsePreview(t, out)["action"])

	_, _, err = execCobra(newFactorEngineBackfillCommand(), "--task", "ft_1", "--bars", "2000", "--subject", "BTC-USDT", "--yes")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-factor-engine", "backfill",
		"--config", "/data/moox/config/factor-engine/engine.yaml",
		"--task", "ft_1", "--bars", "2000", "--subject", "BTC-USDT",
	}, fake.ran[0])
}

func TestHostGatewayRemoteOps(t *testing.T) {
	fake := &hostFakeSSH{result: setupssh.Result{Stdout: "ready\n"}}
	useMultiHostFake(t, fake, nil)

	_, _, err := execCobra(newHostGatewayCommand(), "routes", "--host", "trading")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-host-gateway-cli", "routes",
		"--config", "/data/moox/config/host-gateway/app.yaml",
	}, fake.ran[0])

	fake.ran = nil
	_, _, err = execCobra(newHostGatewayCommand(), "check-config", "--host", "trading")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-host-gateway-cli", "check-config",
		"--config", "/data/moox/config/host-gateway/app.yaml",
	}, fake.ran[0])

	fake.ran = nil
	_, _, err = execCobra(newHostGatewayCommand(), "health", "--host", "trading", "--url", "http://127.0.0.1:11005/readyz")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/data/moox/bin/moox-host-gateway-cli", "health",
		"--config", "/data/moox/config/host-gateway/app.yaml",
		"--url", "http://127.0.0.1:11005/readyz",
	}, fake.ran[0])

	// 缺少 --host 报错
	_, _, err = execCobra(newHostGatewayCommand(), "routes")
	require.ErrorContains(t, err, `required flag(s) "host" not set`)
}
