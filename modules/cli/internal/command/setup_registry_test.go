package command

import (
	"bytes"
	"context"
	"errors"
	"testing"

	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	"github.com/stretchr/testify/require"
)

func TestCheckSetupRegistry(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	check := func(registry *setupclient.Registry, readErr error, accept bool) (string, error) {
		deps := setupDeps{readRegistry: func(context.Context, string, string, *setupSnapshot) (*setupclient.Registry, error) {
			return registry, readErr
		}}
		var log bytes.Buffer
		err := checkSetupRegistry(context.Background(), deps, &log, "", "moox.toml", snapshot, accept)
		return log.String(), err
	}

	// 控制机没装过：没有可比的登记。
	_, err := check(nil, nil, false)
	require.NoError(t, err)

	_, err = check(nil, errors.New("网关拒绝"), false)
	require.ErrorContains(t, err, "registry_unreadable")
	log, err := check(nil, errors.New("网关拒绝"), true)
	require.NoError(t, err)
	require.Contains(t, log, "网关拒绝")

	// 线上登记是空的而配置里有主机：算差异。
	_, err = check(&setupclient.Registry{}, nil, false)
	require.ErrorContains(t, err, "registry_changed")
	require.ErrorContains(t, err, "新增主机")
	log, err = check(&setupclient.Registry{}, nil, true)
	require.NoError(t, err)
	require.Contains(t, log, "新增主机")
}
