package command

import (
	"context"
	"errors"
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
	// unregistered 为 true 时云账号还没登记；accountErr 是查询云账号的错误。
	unregistered bool
	accountErr   error
	accountCalls []string
	latest       *collectorpb.FunctionPackage
	latestCalls  []string
	uploadCalls  []string
	uploadErr    error
}

func (s *stubSCFPlanPackages) AccountRegistered(_ context.Context, accountID string) (bool, error) {
	s.accountCalls = append(s.accountCalls, accountID)
	return !s.unregistered, s.accountErr
}

func (s *stubSCFPlanPackages) Latest(_ context.Context, name string) (*collectorpb.FunctionPackage, error) {
	s.latestCalls = append(s.latestCalls, name)
	return s.latest, nil
}

func (s *stubSCFPlanPackages) Upload(_ context.Context, name, version string) (string, error) {
	s.uploadCalls = append(s.uploadCalls, name+"@"+version)
	if s.uploadErr != nil {
		return "", s.uploadErr
	}
	return "pkg-" + version, nil
}

func threeSpaceSCFManifest() *topology.Config {
	manifest := &topology.Config{
		SCFPlan: topology.SCFPlan{
			Enabled:      true,
			CloudAccount: topology.SCFCloudAccountConfig{AccountID: "tencent-main"},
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
	require.Equal(t, []string{"tencent-main"}, stub.accountCalls, "先核对 scf_plan 的云账号已登记")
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

// 本地构建的版本号（dev-<提交号>、dev-unknown）说明不了代码变没变，最新包版本相同也重新上传。
func TestEnsureSCFPlanPackagesAlwaysUploadsDevBuilds(t *testing.T) {
	for _, version := range []string{"dev-unknown", "dev-1d303518"} {
		stub := &stubSCFPlanPackages{latest: &collectorpb.FunctionPackage{PackageId: "pkg-old", Version: version}}
		summary := ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, version)
		require.Equal(t, "ready", summary.Status)
		require.Equal(t, []string{topology.DefaultSCFPackageName + "@" + version}, stub.uploadCalls)
		require.Equal(t, "uploaded", summary.Spaces[0].Action)
	}
}

// 云账号还没登记进 Collector（新开云函数采集或换了云账号后先跑保留更新）时跳过上传，提示先跑 setup init，不查也不传代码包。
func TestEnsureSCFPlanPackagesSkipsWhenCloudAccountUnregistered(t *testing.T) {
	stub := &stubSCFPlanPackages{unregistered: true}
	summary := ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, "v0.0.7-1d303518")
	require.Equal(t, "skipped", summary.Status)
	require.Empty(t, stub.latestCalls)
	require.Empty(t, stub.uploadCalls)
	require.Len(t, summary.Spaces, 3)
	require.Equal(t, "skipped", summary.Spaces[0].Action)
	require.Contains(t, summary.Spaces[0].Warning, "云账号 tencent-main 还没登记")
	require.Contains(t, summary.Spaces[0].Warning, "moox-cli setup init")
}

// 查询云账号、构建或上传失败时记为 failed，警告是中文并带上原始错误。
func TestEnsureSCFPlanPackagesReportsFailuresWithCause(t *testing.T) {
	stub := &stubSCFPlanPackages{accountErr: errors.New("collector down")}
	summary := ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, "v0.0.7-1d303518")
	require.Equal(t, "failed", summary.Status)
	require.Equal(t, "查询云账号失败：collector down", summary.Spaces[0].Warning)

	stub = &stubSCFPlanPackages{uploadErr: errors.New("cos timeout")}
	summary = ensureSCFPlanPackages(context.Background(), threeSpaceSCFManifest(), stub, "v0.0.7-1d303518")
	require.Equal(t, "failed", summary.Status)
	require.Equal(t, "构建或上传代码包失败：cos timeout", summary.Spaces[0].Warning)
}

func TestSCFPackageVersionIsReleaseAndCommit(t *testing.T) {
	oldVersion, oldCommit := Version, GitCommit
	t.Cleanup(func() { Version, GitCommit = oldVersion, oldCommit })
	Version, GitCommit = "v0.0.7", "1d303518"
	require.Equal(t, "v0.0.7-1d303518", scfPackageVersion())
	Version, GitCommit = "", ""
	require.Equal(t, "dev-unknown", scfPackageVersion())
}
