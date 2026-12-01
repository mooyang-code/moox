package command

import (
	"testing"

	doctorcli "github.com/mooyang-code/moox/modules/cli/internal/doctor"
	"github.com/stretchr/testify/require"
)

func TestDoctorRegistersOnlyBootstrapAndAlerts(t *testing.T) {
	cmd := newDoctorCommand(doctorCommandDeps{})
	names := []string{}
	for _, child := range cmd.Commands() {
		names = append(names, child.Name())
	}
	require.Equal(t, []string{"alerts", "bootstrap"}, names)
	for _, forbidden := range []string{"diagnose", "full", "get", "list", "cancel", "rerun"} {
		found, _, err := cmd.Find([]string{forbidden})
		require.Error(t, err)
		require.NotEqual(t, forbidden, found.Name())
	}
}

func TestValidateDoctorFlagsAndExitCodes(t *testing.T) {
	require.Error(t, validateDoctorFlags("yaml", "", nil))
	require.Error(t, validateDoctorFlags("json", "", []string{"same", "same"}))
	require.Equal(t, 0, doctorExitCode(doctorcli.ConclusionHealthy))
	require.Equal(t, 1, doctorExitCode(doctorcli.ConclusionDegraded))
	require.Equal(t, 2, doctorExitCode(doctorcli.ConclusionUnhealthy))
	require.Equal(t, 3, doctorExitCode(doctorcli.ConclusionInconclusive))
}

func TestResolveDoctorEnvUsesEnvironmentOverrides(t *testing.T) {
	t.Setenv("MOOX_NODE_ID", "factor")
	t.Setenv("MOOX_DEPLOY_ROOT", "/srv/moox")
	env := resolveDoctorEnv()
	require.Equal(t, "factor", env.nodeID)
	require.Equal(t, "/srv/moox", env.deployRoot)
}
