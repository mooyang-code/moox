package command

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/collectorpackager"
	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

// setupSCFPlanSummary 是 Timer 采集计划的代码包检查结果：每个空间的代码包是否是这次的版本。
type setupSCFPlanSummary struct {
	Enabled bool                      `json:"enabled"`
	Status  string                    `json:"status"`
	Spaces  []setupSCFPlanSpaceResult `json:"spaces"`
}

type setupSCFPlanSpaceResult struct {
	SpaceID     string `json:"space_id"`
	PackageName string `json:"package_name"`
	// Version 是这次要用的代码包版本（发布版本加提交号）。
	Version   string `json:"version"`
	PackageID string `json:"package_id,omitempty"`
	// Action 是 exists（最新可用包就是这次的版本，不重复上传）、uploaded（上传了这次的版本）或 failed。
	Action  string `json:"action"`
	Warning string `json:"warning,omitempty"`
}

// scfPlanPackages 是对代码包的操作，抽出来便于测试。
type scfPlanPackages interface {
	// Latest 返回指定名称的最新可用代码包（代码包全局共享，不分空间），没有时返回 nil。
	Latest(ctx context.Context, name string) (*collectorpb.FunctionPackage, error)
	// Upload 构建并上传一个代码包，返回 package_id。
	Upload(ctx context.Context, packageName, version string) (string, error)
}

// devPackageVersionPrefix 是本地构建（不是发布构建）的代码包版本前缀。
const devPackageVersionPrefix = "dev-"

// scfPackageVersion 是这个 moox-cli 对应的云函数代码包版本：发布版本加提交号（例如 v0.0.7-1d303518），
// 与部署写进各主机 version.json 的是同一对值。本地构建是 dev-<提交号>，取不到提交号时是 dev-unknown。
func scfPackageVersion() string {
	return firstNonEmpty(Version, "dev") + "-" + firstNonEmpty(GitCommit, "unknown")
}

// scfPlanPackageName 是全部空间共用的代码包名（默认 moox-collector-plan）。
func scfPlanPackageName(manifest *topology.Config) string {
	return firstNonEmpty(manifest.SCFPlan.PackageName, topology.DefaultSCFPackageName)
}

// scfPackageUploadCommand 是单独上传这次版本代码包的命令，写在保留更新的步骤里供失败后重跑。
func scfPackageUploadCommand(manifest *topology.Config) string {
	return "moox-cli collector function upload --package-name " + scfPlanPackageName(manifest) + " --version " + scfPackageVersion()
}

// scfPackageFailure 把代码包构建或上传失败转成报错，带上单独重传的命令；没开 scf_plan 或成功时返回 nil。
// 代码包这一步只有成功与失败两种结果：云账号只在 moox.toml 里配、不入库，没有"等登记"这种中间态。
// 全新安装的 setup init 与保留更新的代码包一步共用它：失败不拦的话，后面要白等采集启动、甚至假装装完。
func scfPackageFailure(summary *setupSCFPlanSummary, manifest *topology.Config) error {
	if summary == nil || summary.Status != "failed" || len(summary.Spaces) == 0 {
		return nil
	}
	return fmt.Errorf("scf_package_failed: %s；单独重传代码包：%s", summary.Spaces[0].Warning, scfPackageUploadCommand(manifest))
}

// defaultSetupEnsureSCFPlan 保证 Timer 采集用的代码包是这个版本：最新可用包的版本就是 scfPackageVersion() 时沿用，
// 不是或还没有就构建并上传。Collector 按包名取最新包，落后的函数自动换成新包，不需要改配置。
// setup init 与已装好系统的保留更新（setup install --keep 的最后一步）都调它。
// 代码包从 sourceRoot 下的 modules/collector 构建（产物包目录里按清单下载预编译的函数程序）。
// 构建或上传失败时结果记入摘要（Status 为 failed），由调用方决定是否阻断。
func defaultSetupEnsureSCFPlan(ctx context.Context, snapshot *setupSnapshot, sourceRoot string) (*setupSCFPlanSummary, error) {
	if snapshot == nil {
		return nil, fmt.Errorf("scf_plan：缺少部署配置")
	}
	if !snapshot.Manifest.SCFPlan.Enabled {
		return nil, nil
	}
	gateway, err := openCommandGateway(ctx, "", snapshot.Manifest)
	if err != nil {
		return &setupSCFPlanSummary{Enabled: true, Status: "failed", Spaces: []setupSCFPlanSpaceResult{{Action: "failed", Warning: "连接网关失败：" + err.Error()}}}, nil
	}
	defer gateway.Close()
	packages := adminSCFPlanPackages{gateway: gateway, collectorRoot: filepath.Join(sourceRoot, "modules", "collector")}
	return ensureSCFPlanPackages(ctx, snapshot.Manifest, packages, scfPackageVersion()), nil
}

func ensureSCFPlanPackages(ctx context.Context, manifest *topology.Config, packages scfPlanPackages, version string) *setupSCFPlanSummary {
	summary := &setupSCFPlanSummary{Enabled: true, Status: "ready"}
	if len(manifest.SCFPlan.Spaces) == 0 {
		return summary
	}
	// 所有空间共享同一个全局代码包名，只查询和上传一次。
	packageName := scfPlanPackageName(manifest)
	pkgCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	action, packageID, warning := ensureSharedSCFPackage(pkgCtx, packages, packageName, version)
	cancel()
	if action == "failed" {
		summary.Status = action
	}
	for _, space := range manifest.SCFPlan.Spaces {
		summary.Spaces = append(summary.Spaces, setupSCFPlanSpaceResult{
			SpaceID:     space.SpaceID,
			PackageName: packageName,
			Version:     version,
			PackageID:   packageID,
			Action:      action,
			Warning:     warning,
		})
	}
	return summary
}

// ensureSharedSCFPackage 检查并按需上传全部空间共用的代码包，返回 Action、package_id 与警告。
// 云账号只在 moox.toml 的 [scf_plan.cloud_account] 里配，不入库，所以这里不需要核对登记状态。
// 本地构建（版本号以 dev- 开头）凭版本号看不出代码变没变（未提交的改动、取不到提交号时都是同一个版本号），每次都重新上传。
func ensureSharedSCFPackage(ctx context.Context, packages scfPlanPackages, packageName, version string) (action, packageID, warning string) {
	latest, err := packages.Latest(ctx, packageName)
	if err != nil {
		return "failed", "", "查询代码包失败：" + err.Error()
	}
	if latest != nil && latest.GetVersion() == version && !strings.HasPrefix(version, devPackageVersionPrefix) {
		return "exists", latest.GetPackageId(), ""
	}
	uploaded, err := packages.Upload(ctx, packageName, version)
	if err != nil {
		return "failed", "", "构建或上传代码包失败：" + err.Error()
	}
	return "uploaded", uploaded, ""
}

type adminSCFPlanPackages struct {
	gateway gatewayclient.Invoker
	// collectorRoot 是构建代码包用的 Collector 模块目录，取自这次安装的源目录，不看当前目录。
	collectorRoot string
}

func (a adminSCFPlanPackages) client() *rpcclient.Client {
	return &rpcclient.Client{Gateway: a.gateway}
}

func (a adminSCFPlanPackages) Latest(ctx context.Context, name string) (*collectorpb.FunctionPackage, error) {
	return a.client().LatestPackage(ctx, name)
}

func (a adminSCFPlanPackages) Upload(ctx context.Context, packageName, version string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "moox-scf-plan-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	outPath := filepath.Join(tmpDir, fmt.Sprintf("collector-scf-%s.zip", defaultFlag(strings.TrimSpace(version), "dev")))
	result, err := packageCollectorFunction(ctx, collectorPackageOptions{
		CollectorRoot: a.collectorRoot,
		Version:       version,
		Out:           outPath,
	})
	if err != nil {
		return "", err
	}
	if err := collectorpackager.ValidateSCFPackageZip(result.Path); err != nil {
		return "", err
	}
	data, err := os.ReadFile(result.Path)
	if err != nil {
		return "", err
	}
	pkg, err := a.client().UploadPackage(ctx, &collectorpb.InitPackageUploadReq{
		PackageName: packageName, Version: version, Runtime: collectorFunctionRuntime,
		Filename: filepath.Base(result.Path),
	}, data)
	if err != nil {
		return "", err
	}
	return pkg.GetPackageId(), nil
}
