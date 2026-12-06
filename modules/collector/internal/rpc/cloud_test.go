package rpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/cloud"
	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/stretchr/testify/require"
)

// noCredentials 是不会被用到的密钥读取（这些用例不碰 COS 与腾讯云）。
type noCredentials struct{}

func (noCredentials) Resolve(context.Context, cloud.Account) (cloud.Credential, error) {
	return cloud.Credential{}, errors.New("测试里不读密钥")
}

// testCloudAccount 是配置里那一份云配置（scf_plan.cloud_account）。
func testCloudAccount() cloud.Account {
	return cloud.Account{AccountID: "acct", CredentialSecretID: "secret-1", COSRegion: "ap-guangzhou", COSBucket: "bucket-1"}
}

func newCloudFixture(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	service, db := newReregisterFixture(t)
	service.SetCloud(CloudDeps{Packages: cloud.NewPackages(db, testCloudAccount(), noCredentials{}), Reconcilers: &fetchplan.Reconcilers{}})
	return service, db
}

// 没注入云端能力时，代码包与云函数方法都报内部错误，不 panic。
func TestCloudMethodsReportMissingDependencies(t *testing.T) {
	service := &Service{}
	ctx := context.Background()
	packages, err := service.ListFunctionPackages(ctx, &pb.ListFunctionPackagesReq{})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, packages.GetRetInfo().GetCode())
	upload, err := service.InitPackageUpload(ctx, &pb.InitPackageUploadReq{})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, upload.GetRetInfo().GetCode())
	functions, err := service.ListCloudFunctions(ctx, &pb.ListCloudFunctionsReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, functions.GetRetInfo().GetCode())
}

// 参数缺失返回 INVALID_PARAM。
func TestCloudMethodsValidateParameters(t *testing.T) {
	service, _ := newCloudFixture(t)
	ctx := context.Background()
	upload, err := service.InitPackageUpload(ctx, &pb.InitPackageUploadReq{PackageName: "collector"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, upload.GetRetInfo().GetCode())
	complete, err := service.CompletePackageUpload(ctx, &pb.CompletePackageUploadReq{PackageId: "p"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, complete.GetRetInfo().GetCode())
	removed, err := service.DeleteFunctionPackage(ctx, &pb.DeleteFunctionPackageReq{})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, removed.GetRetInfo().GetCode())
	for name, code := range map[string]pb.ErrorCode{
		"list":   mustCode(service.ListCloudFunctions(ctx, &pb.ListCloudFunctionsReq{})),
		"delete": mustCode(service.DeleteCloudFunctions(ctx, &pb.DeleteCloudFunctionsReq{})),
		"probe":  mustCode(service.ProbeFunctionEgress(ctx, &pb.ProbeFunctionEgressReq{})),
	} {
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, code, name)
	}
}

type retInfoGetter interface{ GetRetInfo() *pb.RetInfo }

func mustCode[T retInfoGetter](rsp T, err error) pb.ErrorCode {
	if err != nil {
		panic(err)
	}
	return rsp.GetRetInfo().GetCode()
}

// 空间没有对账器（不在管理集合里）时，云函数三个方法都报 NOT_FOUND 并说明原因。
func TestCloudFunctionMethodsNeedTheSpaceReconciler(t *testing.T) {
	service, _ := newCloudFixture(t)
	ctx := context.Background()
	list, err := service.ListCloudFunctions(ctx, &pb.ListCloudFunctionsReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, list.GetRetInfo().GetCode())
	require.Contains(t, list.GetRetInfo().GetMsg(), "对账器")
	deleted, err := service.DeleteCloudFunctions(ctx, &pb.DeleteCloudFunctionsReq{SpaceId: "crypto", Names: []string{"f"}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, deleted.GetRetInfo().GetCode())
	probe, err := service.ProbeFunctionEgress(ctx, &pb.ProbeFunctionEgressReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, probe.GetRetInfo().GetCode())
}

// 代码包列表全局返回；删除不存在的包也成功。
func TestListAndDeleteFunctionPackages(t *testing.T) {
	service, db := newCloudFixture(t)
	ctx := context.Background()
	require.NoError(t, db.FunctionPackages().Upsert(ctx, store.FunctionPackage{PackageID: "pkg-1", PackageName: "collector", Version: "v1", Status: store.FunctionPackageAvailable}))
	require.NoError(t, db.FunctionPackages().Upsert(ctx, store.FunctionPackage{PackageID: "pkg-2", PackageName: "collector", Version: "v2", Status: store.FunctionPackagePending}))
	all, err := service.ListFunctionPackages(ctx, &pb.ListFunctionPackagesReq{})
	require.NoError(t, err)
	require.Len(t, all.GetPackages(), 2)
	require.Equal(t, "pkg-2", all.GetPackages()[0].GetPackageId())
	require.Equal(t, store.FunctionPackagePending, all.GetPackages()[0].GetStatus())
	removed, err := service.DeleteFunctionPackage(ctx, &pb.DeleteFunctionPackageReq{PackageId: "absent"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, removed.GetRetInfo().GetCode())

	// 不存在的代码包调用 CompletePackageUpload 返回 NOT_FOUND（不再统一折成 INNER_ERR）。
	completeMissing, err := service.CompletePackageUpload(ctx, &pb.CompletePackageUploadReq{PackageId: "absent", FileSize: 12, FileMd5: "abcd"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, completeMissing.GetRetInfo().GetCode())

	// 数据库关闭时读列表报错返回 INNER_ERR。
	require.NoError(t, db.Close())
	listFailed, err := service.ListFunctionPackages(ctx, &pb.ListFunctionPackagesReq{})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, listFailed.GetRetInfo().GetCode())
}

// 云地域列表不依赖注入的云端能力（页面选地域用）。
func TestListCloudRegions(t *testing.T) {
	regions, err := (&Service{}).ListCloudRegions(context.Background(), &pb.ListCloudRegionsReq{})
	require.NoError(t, err)
	require.NotEmpty(t, regions.GetRegions())
}

// 运行状态里的“云上状态”：读回成功时填存在、定时器、代码包与读回时间；读回出错时只填读回时间；只读了代码包时定时器算不一致。
func TestApplyCloudReadbackFillsTheStatusColumns(t *testing.T) {
	readAt := time.Date(2026, 11, 14, 8, 0, 0, 0, time.UTC)
	timer := &cloud.TimerState{Timer: cloud.Timer{Cron: "0 * * * * * *", Enabled: true}, AvailableStatus: "Available", Qualifier: "$LATEST", Message: "market_fetch_timer_v1"}
	latest := func(id string) bool { return id == "pkg-2" }
	ok := &pb.CollectorFunctionStatus{Name: "f", Executor: "scf", Cron: "0 * * * * * *"}
	applyCloudReadback(ok, fetchplan.FunctionReadback{FunctionState: cloud.FunctionState{Exists: true, PackageID: "pkg-2", Timer: timer, ReadAt: readAt}}, latest)
	require.True(t, ok.GetCloudExists())
	require.True(t, ok.GetCloudTimerMatches())
	require.True(t, ok.GetCloudPackageLatest())
	require.Equal(t, readAt.UnixMilli(), ok.GetCloudReadAt())

	drift := &pb.CollectorFunctionStatus{Name: "f", Executor: "scf", Cron: "5 * * * * * *"}
	applyCloudReadback(drift, fetchplan.FunctionReadback{FunctionState: cloud.FunctionState{Exists: true, PackageID: "pkg-1", Timer: timer, ReadAt: readAt}}, latest)
	require.True(t, drift.GetCloudExists())
	require.False(t, drift.GetCloudTimerMatches(), "cron 与期望不同")
	require.False(t, drift.GetCloudPackageLatest(), "代码包落后")

	retired := &pb.CollectorFunctionStatus{Name: "f", Executor: "scf"}
	applyCloudReadback(retired, fetchplan.FunctionReadback{FunctionState: cloud.FunctionState{Exists: true, PackageID: "pkg-2", ReadAt: readAt}}, latest)
	require.True(t, retired.GetCloudTimerMatches(), "期望停用、云上没有定时器")

	codeOnly := &pb.CollectorFunctionStatus{Name: "f", Executor: "scf", Cron: "0 * * * * * *"}
	applyCloudReadback(codeOnly, fetchplan.FunctionReadback{FunctionState: cloud.FunctionState{Exists: true, PackageID: "pkg-2", ReadAt: readAt}, CodeOnly: true}, latest)
	require.False(t, codeOnly.GetCloudTimerMatches(), "没读定时器不能算一致")

	failed := &pb.CollectorFunctionStatus{Name: "f", Executor: "scf", Cron: "0 * * * * * *"}
	applyCloudReadback(failed, fetchplan.FunctionReadback{FunctionState: cloud.FunctionState{ReadAt: readAt}, Error: "限频"}, latest)
	require.False(t, failed.GetCloudExists())
	require.Equal(t, readAt.UnixMilli(), failed.GetCloudReadAt())
}

// 定时器一致的口径与对账器相同：可用状态、Qualifier、Message 任何一项不对都算不一致。
func TestCloudTimerMatchesChecksAvailabilityQualifierAndMessage(t *testing.T) {
	good := cloud.TimerState{Timer: cloud.Timer{Cron: "0 * * * * * *", Enabled: true}, AvailableStatus: "Available", Qualifier: "$LATEST", Message: "market_fetch_timer_v1"}
	require.True(t, fetchplan.TimerMatches(&good, "0 * * * * * *"))
	for name, change := range map[string]func(*cloud.TimerState){
		"停用":        func(t *cloud.TimerState) { t.Enabled = false },
		"不可用":       func(t *cloud.TimerState) { t.AvailableStatus = "Unavailable" },
		"Qualifier": func(t *cloud.TimerState) { t.Qualifier = "1" },
		"Message":   func(t *cloud.TimerState) { t.Message = "other" },
	} {
		timer := good
		change(&timer)
		require.False(t, fetchplan.TimerMatches(&timer, "0 * * * * * *"), name)
	}
	require.False(t, fetchplan.TimerMatches(nil, "0 * * * * * *"))
	require.True(t, fetchplan.TimerMatches(nil, ""))
	require.False(t, fetchplan.TimerMatches(&good, ""), "期望停用时云上启用算不一致")
}

// 没有对账器时运行状态不填云上状态（Collector 刚重启、空间不在管理集合里）。
func TestCollectorStatusLeavesCloudColumnsEmptyWithoutReadbacks(t *testing.T) {
	service, db := newCloudFixture(t)
	applyPlan(t, db, "crypto", `{"datasets":{},"functions":{"moox-crypto-binance-spot-nanjing-000":{"name":"moox-crypto-binance-spot-nanjing-000","executor":"scf","region":"ap-nanjing","market":"binance-spot",`+
		`"target":{"v":1,"executor":"scf","market":{"market_id":"crypto","instrument_type":"spot","provider":"binance","source_id":"binance","market_type":"spot"},"fetch":{},"datasets":[{"dataset_id":"ds","frequency":"1m","copies":[{"subjects":[{"id":"BTC-USDT","index":0}],"hash":"h","count":1}]}]}}}}`)
	rsp, err := service.GetCollectorStatus(context.Background(), &pb.GetCollectorStatusReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Len(t, rsp.GetFunctions(), 1)
	require.Equal(t, "scf", rsp.GetFunctions()[0].GetExecutor())
	require.False(t, rsp.GetFunctions()[0].GetCloudExists())
	require.Zero(t, rsp.GetFunctions()[0].GetCloudReadAt())
}
