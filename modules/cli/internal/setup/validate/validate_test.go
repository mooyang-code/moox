package validate

import (
	"context"
	"fmt"
	"sync"
	"testing"

	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/mooyang-code/moox/modules/cli/internal/tencentcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeIdentity struct {
	err   error
	calls int
}

func TestRunReportsUnknownHostFingerprint(t *testing.T) {
	snapshot := validationSnapshot(t)
	checker := &fakeSSHChecker{errs: map[string]error{
		"control": fmt.Errorf("%w: SHA256:verified-out-of-band", setupssh.ErrHostKeyUnknown),
	}}
	result, err := Run(context.Background(), snapshot, Dependencies{Identity: &fakeIdentity{}, SSH: checker})
	require.Error(t, err)
	assert.Equal(t, "host_key_unknown", result.Checks[2].Code)
	assert.Equal(t, "SHA256:verified-out-of-band", result.Checks[2].Fingerprint)
}

func (f *fakeIdentity) GetCallerIdentity(context.Context) (tencentcloud.CallerIdentity, error) {
	f.calls++
	return tencentcloud.CallerIdentity{Provider: "tencent", AccountID: "10001"}, f.err
}

type fakeSSHChecker struct {
	mu    sync.Mutex
	calls []string
	errs  map[string]error
}

func (f *fakeSSHChecker) Check(_ context.Context, host topology.Host) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, host.Name)
	return f.errs[host.Name]
}

func validationSnapshot(t *testing.T) *topology.Config {
	t.Helper()
	cfg, err := topology.Parse([]byte(`[hosts.control]
address = "eventbus.example.test"
provider = "tencent"
ssh = { port = 22, username = "ubuntu" }

[hosts.trading]
address = "192.0.2.11"
provider = "tencent"
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "collector", "factor-mgr", "archive-mgr", "storage-primary"]
trading = []
`))
	require.NoError(t, err)
	return &cfg
}

func TestRunChecksIdentityThenHosts(t *testing.T) {
	snapshot := validationSnapshot(t)
	identity := &fakeIdentity{}
	sshChecker := &fakeSSHChecker{errs: map[string]error{}}

	result, err := Run(context.Background(), snapshot, Dependencies{Identity: identity, SSH: sshChecker})
	require.NoError(t, err)
	assert.Equal(t, []Check{
		{Name: "config", Status: "valid"},
		{Name: "tencent_cloud", Status: "valid"},
		{Name: "host:control", Status: "valid"},
		{Name: "host:trading", Status: "valid"},
	}, result.Checks)
	assert.Equal(t, 1, identity.calls)
	// checkHosts 并发检查各主机，仅保证 result.Checks 输出顺序与拓扑一致，SSH 调用到达顺序不固定。
	assert.ElementsMatch(t, []string{"control", "trading"}, sshChecker.calls)
}

func TestRunStopsBeforeSSHWhenIdentityFails(t *testing.T) {
	snapshot := validationSnapshot(t)
	identity := &fakeIdentity{err: fmt.Errorf("recognizable-secret-key")}
	sshChecker := &fakeSSHChecker{errs: map[string]error{}}

	result, err := Run(context.Background(), snapshot, Dependencies{Identity: identity, SSH: sshChecker})
	require.Error(t, err)
	assert.Equal(t, []Check{
		{Name: "config", Status: "valid"},
		{Name: "tencent_cloud", Status: "invalid", Code: "tencent_auth_failed"},
	}, result.Checks)
	assert.Empty(t, sshChecker.calls)
	assert.NotContains(t, err.Error(), "recognizable-secret-key")
}

func TestRunPreservesHostOrderAndRedactsErrors(t *testing.T) {
	snapshot := validationSnapshot(t)
	identity := &fakeIdentity{}
	sshChecker := &fakeSSHChecker{errs: map[string]error{
		"trading": fmt.Errorf("recognizable-compute-password"),
	}}

	result, err := Run(context.Background(), snapshot, Dependencies{Identity: identity, SSH: sshChecker})
	require.Error(t, err)
	assert.Equal(t, []Check{
		{Name: "config", Status: "valid"},
		{Name: "tencent_cloud", Status: "valid"},
		{Name: "host:control", Status: "valid"},
		{Name: "host:trading", Status: "invalid", Code: "ssh_validation_failed"},
	}, result.Checks)
	assert.NotContains(t, err.Error(), "recognizable-compute-password")
}

// 停用的主机只写登记、可能连不上，不检查 SSH。
func TestRunSkipsDisabledHosts(t *testing.T) {
	cfg, err := topology.Parse([]byte(`[hosts.control]
address = "eventbus.example.test"
ssh = { port = 22, username = "ubuntu" }

[hosts.trading]
address = "192.0.2.11"
enabled = false
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "collector", "factor-mgr", "archive-mgr", "storage-primary"]
trading = []
`))
	require.NoError(t, err)
	sshChecker := &fakeSSHChecker{errs: map[string]error{"trading": fmt.Errorf("unreachable")}}
	_, err = Run(context.Background(), &cfg, Dependencies{Identity: &fakeIdentity{}, SSH: sshChecker})
	require.NoError(t, err)
	assert.Equal(t, []string{"control"}, sshChecker.calls)
}

func TestRunSkipsTencentCloudWithoutTencentHosts(t *testing.T) {
	cfg, err := topology.Parse([]byte(`[hosts.control]
address = "192.168.1.20"
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "collector", "factor-mgr", "archive-mgr", "storage-primary"]
`))
	require.NoError(t, err)
	sshChecker := &fakeSSHChecker{errs: map[string]error{}}

	result, err := Run(context.Background(), &cfg, Dependencies{SSH: sshChecker})
	require.NoError(t, err)
	assert.Equal(t, []Check{
		{Name: "config", Status: "valid"},
		{Name: "tencent_cloud", Status: "skipped"},
		{Name: "host:control", Status: "valid"},
	}, result.Checks)
}
