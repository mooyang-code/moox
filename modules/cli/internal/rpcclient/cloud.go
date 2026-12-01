package rpcclient

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"google.golang.org/protobuf/proto"
)

// 云账号、代码包与云函数（CollectMgr）：Collector 直接调腾讯云，密钥本身在 Admin 的 SecretMgr，这里只登记密钥 ID。

const collectMgrService = "trpc.moox.collector.CollectMgr"

// packageUploadTimeout 是代码包上传到 COS 的超时：跨地域上传慢但正常时有余量，COS 不响应时不会无限挂住。
const packageUploadTimeout = 2 * time.Minute

var newPackageUploadHTTPClient = func() *http.Client {
	// 腾讯云 COS 偶尔在 TLS 握手时用明文 HTTP 回应 HTTP/2 请求，Go 默认传输会报
	// “server gave HTTP response to HTTPS client”。上传固定走 HTTP/1.1，地址仍是 HTTPS，证书校验不变。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	return &http.Client{Timeout: packageUploadTimeout, Transport: transport}
}

// functionPackageAvailable 是 COS 对象已核对、可以部署的代码包状态（与 Collector 的 store.FunctionPackageAvailable 一致）。
const functionPackageAvailable = "available"

// CloudFunctionDrifted 判断函数与期望不一致：没读到、云上不存在、定时器或受管环境不一致、代码包落后、计划外。
func CloudFunctionDrifted(f *collectorpb.CloudFunction) bool {
	if f == nil {
		return true
	}
	return f.GetUnplanned() || f.GetReadError() != "" || !f.GetExists() || !f.GetTimerMatches() || !f.GetPackageLatest() || !f.GetEnvironmentMatches()
}

// ListCloudAccounts 返回云账号（不含密钥明文）；provider 非空时只留这个厂商的（目前只有 tencent）。
func (c *Client) ListCloudAccounts(ctx context.Context, provider string) ([]*collectorpb.CloudAccount, error) {
	rsp := &collectorpb.ListCloudAccountsRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "ListCloudAccounts", &collectorpb.ListCloudAccountsReq{}, rsp); err != nil {
		return nil, err
	}
	provider = strings.TrimSpace(provider)
	accounts := make([]*collectorpb.CloudAccount, 0, len(rsp.GetAccounts()))
	for _, account := range rsp.GetAccounts() {
		if provider == "" || account.GetProvider() == provider {
			accounts = append(accounts, account)
		}
	}
	return accounts, nil
}

// CreateCloudAccount 登记一个腾讯云账号与代码包上传用的 COS 桶（只登记密钥 ID，不含 SecretID/SecretKey）；
// 同 ID 的账号已存在时 Collector 拒绝。
func (c *Client) CreateCloudAccount(ctx context.Context, account *collectorpb.CloudAccount) (*collectorpb.CloudAccount, error) {
	rsp := &collectorpb.CreateCloudAccountRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "CreateCloudAccount", &collectorpb.CreateCloudAccountReq{Account: account}, rsp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rsp.GetAccount().GetAccountId()) == "" {
		return nil, fmt.Errorf("CreateCloudAccount 没有返回账号")
	}
	return rsp.GetAccount(), nil
}

// ListFunctionPackages 返回全局代码包列表，按上传先后倒序。
func (c *Client) ListFunctionPackages(ctx context.Context) ([]*collectorpb.FunctionPackage, error) {
	rsp := &collectorpb.ListFunctionPackagesRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "ListFunctionPackages", &collectorpb.ListFunctionPackagesReq{}, rsp); err != nil {
		return nil, err
	}
	return rsp.GetPackages(), nil
}

// LatestPackage 返回指定名称的最新可用代码包 ID；没有则 found=false。
func (c *Client) LatestPackage(ctx context.Context, name string) (id string, found bool, err error) {
	packages, err := c.ListFunctionPackages(ctx)
	if err != nil {
		return "", false, err
	}
	for _, pkg := range packages {
		if pkg.GetPackageName() == name && pkg.GetStatus() == functionPackageAvailable && pkg.GetPackageId() != "" {
			return pkg.GetPackageId(), true, nil
		}
	}
	return "", false, nil
}

// UploadPackage 两步上传：InitPackageUpload 取预签名地址 → PUT 到 COS → CompletePackageUpload 核对大小与 MD5。
func (c *Client) UploadPackage(ctx context.Context, req *collectorpb.InitPackageUploadReq, data []byte) (*collectorpb.FunctionPackage, error) {
	init := proto.Clone(req).(*collectorpb.InitPackageUploadReq)
	initRsp := &collectorpb.InitPackageUploadRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "InitPackageUpload", init, initRsp); err != nil {
		return nil, err
	}
	if initRsp.GetPackage().GetPackageId() == "" || initRsp.GetUploadUrl() == "" {
		return nil, fmt.Errorf("InitPackageUpload 没有返回 package_id 或上传地址")
	}

	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, initRsp.GetUploadUrl(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	putResp, err := newPackageUploadHTTPClient().Do(putReq)
	if err != nil {
		return nil, fmt.Errorf("上传到 COS 失败：%w", err)
	}
	defer putResp.Body.Close()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(putResp.Body, 512))
		return nil, fmt.Errorf("上传到 COS 失败：状态码 %d：%s", putResp.StatusCode, string(body))
	}

	sum := md5.Sum(data)
	completeRsp := &collectorpb.CompletePackageUploadRsp{}
	complete := &collectorpb.CompletePackageUploadReq{
		PackageId: initRsp.GetPackage().GetPackageId(), FileMd5: hex.EncodeToString(sum[:]), FileSize: int64(len(data)),
	}
	if err := c.InvokeChecked(ctx, collectMgrService, "CompletePackageUpload", complete, completeRsp); err != nil {
		return nil, err
	}
	if completeRsp.GetPackage() != nil {
		return completeRsp.GetPackage(), nil
	}
	return initRsp.GetPackage(), nil
}

// ListCloudFunctions 读回 Client.SpaceID 空间计划里的函数与计划外的同前缀函数（Collector 现场调腾讯云读回）。
func (c *Client) ListCloudFunctions(ctx context.Context) ([]*collectorpb.CloudFunction, error) {
	rsp := &collectorpb.ListCloudFunctionsRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "ListCloudFunctions", &collectorpb.ListCloudFunctionsReq{SpaceId: c.SpaceID}, rsp); err != nil {
		return nil, err
	}
	return rsp.GetFunctions(), nil
}

// DeleteCloudFunctions 按名字或前缀删 Client.SpaceID 空间的云函数（DryRun 时只预览）；计划里的函数删掉后，下一轮对账重建。
func (c *Client) DeleteCloudFunctions(ctx context.Context, req *collectorpb.DeleteCloudFunctionsReq) ([]*collectorpb.CloudFunctionDeletion, error) {
	cloned := &collectorpb.DeleteCloudFunctionsReq{}
	if req != nil {
		cloned = proto.Clone(req).(*collectorpb.DeleteCloudFunctionsReq)
	}
	if cloned.GetSpaceId() == "" {
		cloned.SpaceId = c.SpaceID
	}
	rsp := &collectorpb.DeleteCloudFunctionsRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "DeleteCloudFunctions", cloned, rsp); err != nil {
		return nil, err
	}
	return rsp.GetResults(), nil
}

// ProbeFunctionEgress 取 Client.SpaceID 空间已生效计划里各采集函数此刻的公网出口 IP；names 为空时探测全部。
func (c *Client) ProbeFunctionEgress(ctx context.Context, names []string) ([]*collectorpb.FunctionEgress, error) {
	rsp := &collectorpb.ProbeFunctionEgressRsp{}
	if err := c.InvokeChecked(ctx, collectMgrService, "ProbeFunctionEgress", &collectorpb.ProbeFunctionEgressReq{SpaceId: c.SpaceID, Names: names}, rsp); err != nil {
		return nil, err
	}
	return rsp.GetProbes(), nil
}
