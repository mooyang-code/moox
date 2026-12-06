package command

import (
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"

	"github.com/stretchr/testify/require"
)

func TestDefaultSetupEnsureSCFPlanIsANoopWhenDisabled(t *testing.T) {
	summary, err := defaultSetupEnsureSCFPlan(context.Background(), &setupSnapshot{Manifest: &topology.Config{}}, "")
	require.NoError(t, err)
	require.Nil(t, summary)
}

type stubSCFPlanPackages struct {
	latest      *collectorpb.FunctionPackage
	latestCalls []string
	uploadCalls []string
}

func (s *stubSCFPlanPackages) Latest(_ context.Context, name string) (*collectorpb.FunctionPackage, error) {
	s.latestCalls = append(s.latestCalls, name)
	return s.latest, nil
}

func (s *stubSCFPlanPackages) Upload(_ context.Context, name, version string) (string, error) {
	s.uploadCalls = append(s.uploadCalls, name+"@"+version)
	return "pkg-" + version, nil
}

func threeSpaceSCFManifest() *topology.Config {
	manifest := &topology.Config{
		SCFPlan: topology.SCFPlan{
			Enabled: true,
			Spaces: []topology.SCFPlanSpace{
				{SpaceID: "crypto"},
				{SpaceID: "stockcn"},
				{SpaceID: "stockhk"},
			},
		},
	}
	manifest.SCFPlan.Normalize()
	return manifest
}

// 所有空间共享同一个全局代码包名：还没有代码包时只查询和上传一次，版本是这次的发布版本加提交号。
func TestEnsureSCFPlanPackagesUploadsSharedPackageOnce(t *testing.T) {
	stub := &stubSCFPlanPackages{}
	summary := ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, "v0.0.7-1d303518")
	require.Equal(t, "ready", summary.Status)
	require.Equal(t, []string{topology.DefaultSCFPackageName}, stub.latestCalls)
	require.Equal(t, []string{topology.DefaultSCFPackageName + "@v0.0.7-1d303518"}, stub.uploadCalls)
	require.Len(t, summary.Spaces, 3)
	for _, space := range summary.Spaces {
		require.Equal(t, topology.DefaultSCFPackageName, space.PackageName)
		require.Equal(t, "v0.0.7-1d303518", space.Version)
		require.Equal(t, "pkg-v0.0.7-1d303518", space.PackageID)
		require.Equal(t, "uploaded", space.Action)
	}
}

// 判断条件是“最新包是不是这次的版本”：是就沿用；不是就上传，退回旧版本时同样上传。
func TestEnsureSCFPlanPackagesUploadsUnlessLatestIsThisVersion(t *testing.T) {
	stub := &stubSCFPlanPackages{latest: &collectorpb.FunctionPackage{PackageId: "pkg-old", Version: "v0.0.7-1d303518"}}
	summary := ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, "v0.0.7-1d303518")
	require.Equal(t, "ready", summary.Status)
	require.Empty(t, stub.uploadCalls, "最新包就是这次的版本时不重复上传")
	require.Equal(t, "exists", summary.Spaces[0].Action)
	require.Equal(t, "pkg-old", summary.Spaces[0].PackageID)

	for _, version := range []string{"v0.0.8-2e414629", "v0.0.6-0a1b2c3d"} {
		stub.uploadCalls = nil
		summary = ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, version)
		require.Equal(t, []string{topology.DefaultSCFPackageName + "@" + version}, stub.uploadCalls)
		require.Equal(t, "uploaded", summary.Spaces[0].Action)
		require.Equal(t, "pkg-"+version, summary.Spaces[0].PackageID)
	}
}

func TestSCFPackageVersionIsReleaseAndCommit(t *testing.T) {
	oldVersion, oldCommit := Version, GitCommit
	t.Cleanup(func() { Version, GitCommit = oldVersion, oldCommit })
	Version, GitCommit = "v0.0.7", "1d303518"
	require.Equal(t, "v0.0.7-1d303518", scfPackageVersion())
	Version, GitCommit = "", ""
	require.Equal(t, "dev-unknown", scfPackageVersion())
}
