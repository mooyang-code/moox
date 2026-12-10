package doctor

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
)

// 自检报告的金样：锁住逐项的状态、摘要、dependency_context 与结论（退出码只看结论）。
// 改了自检的执行顺序或某一项的结论后，用 MOOX_UPDATE_GOLDEN=1 重新生成并逐行看一遍。
func TestRunBootstrapReportGolden(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("远端脚本只在 Linux 主机上运行")
	}
	manifest, err := LoadEmbeddedManifest()
	require.NoError(t, err)
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }

	// 选中两个组件的全部检查：host-gateway（装了）与 monitor（没装），再加上节点的严重告警。
	checkIDs := []string{
		"bootstrap.service_identity:host-gateway@node-a",
		"bootstrap.network:host-gateway@node-a",
		"bootstrap.path_permissions:host-gateway@node-a",
		"bootstrap.service_autostart:host-gateway@node-a",
		"service.health:host-gateway@node-a",
		"monitor.component:host-gateway@node-a",
		"monitor.component:monitor@node-a",
		"monitor.alerts:node-a",
	}
	rows := []Deployment{
		{ComponentID: "host-gateway", HostID: "node-a", Status: "enabled"},
		{ComponentID: "host-agent", HostID: "node-a", Status: "enabled"},
	}
	overview := &monitorpb.HealthOverview{
		TopologyKnown: true,
		Components: []*monitorpb.HealthComponent{
			{HostId: "node-a", ComponentId: "host-gateway", Status: "degraded", Readiness: "ready", Reason: "队列积压"},
		},
	}

	for _, tt := range []struct {
		name   string
		golden string
		mutate func(*BootstrapOptions)
	}{
		{
			// 全部上游都通过：逐项给出真实结论（身份探测失败、就绪端口无法判断、Monitor 记为降级）。
			name:   "各项都跑到",
			golden: "testdata/bootstrap.golden.json",
		},
		{
			// 部署记录读不到：主机清单与下游全部记为「上游未通过」，只有发布契约是根因。
			name:   "发布契约不通过",
			golden: "testdata/bootstrap-release-fail.golden.json",
			mutate: func(options *BootstrapOptions) { options.DeployRoot = "/moox-doctor-golden-missing" },
		},
		{
			// Monitor 客户端不可用：概览无法判断，Monitor 相关的几项记为「上游未通过」。
			name:   "Monitor 概览无法判断",
			golden: "testdata/bootstrap-monitor-unknown.golden.json",
			mutate: func(options *BootstrapOptions) { options.MonitorClient = nil },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeVersion(t, root, manifest.Checksum)
			options := BootstrapOptions{
				NodeID:        "node-a",
				LocalNodeID:   "node-a",
				DeployRoot:    root,
				CheckIDs:      checkIDs,
				Now:           now,
				Client:        deploymentClientStub{rows: rows},
				MonitorClient: overviewClientStub{overview: overview},
				Probe: func(_ context.Context, _ string, _ int, path string) (ProbeResult, error) {
					switch path {
					case "/readyz":
						return ProbeResult{}, ErrNodeUnreachable
					default:
						return ProbeResult{StatusCode: 200, ObservedAt: at}, nil
					}
				},
				ProbeWritable: func(context.Context, string, string) error { return errors.New("只读文件系统") },
				Systemd: func(context.Context, string, string) (SystemdState, error) {
					return SystemdState{Enabled: true, Active: true, Linger: true}, nil
				},
			}
			if tt.mutate != nil {
				tt.mutate(&options)
			}
			report, err := RunBootstrap(context.Background(), options)
			require.NoError(t, err)
			report.RunID = "run-golden"
			got, err := report.MarshalJSONBounded()
			require.NoError(t, err)
			checkDoctorGolden(t, tt.golden, got)
		})
	}
}

func checkDoctorGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	if os.Getenv("MOOX_UPDATE_GOLDEN") == "1" {
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got), "%s 与金样不一致（确认改动无误后用 MOOX_UPDATE_GOLDEN=1 重新生成）", path)
}
