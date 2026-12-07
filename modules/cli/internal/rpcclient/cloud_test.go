package rpcclient

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"

	"github.com/mooyang-code/moox/modules/cli/internal/testfixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func spaceTestClient(server *httptest.Server, spaceID string) *Client {
	return &Client{Gateway: testfixture.HandlerGateway{Handler: server.Config.Handler}, SpaceID: spaceID}
}

// 返回码非 0 或缺 ret_info 都是错误，消息里带上 Collector 给的原因。
func TestCollectorCloudCallsRejectFailedOrIncompleteResponses(t *testing.T) {
	for response, want := range map[string]string{
		`{"ret_info":{"code":409,"msg":"代码包 pkg-1 不在等待上传"}}`: "不在等待上传",
		`{"packages":[]}`: "ret_info",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(response)) }))
		_, err := collectorTestClient(server).ListFunctionPackages(context.Background())
		server.Close()
		require.ErrorContains(t, err, want)
	}
}

// 最新代码包：全局按名称完全相同、状态可用的第一条（Collector 按上传先后倒序返回）。
func TestLatestPackagePicksTheNewestAvailablePackageWithTheExactName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/admin/collector/ListFunctionPackages", r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.NotContains(t, body, "space_id")
		_, _ = w.Write([]byte(`{"ret_info":{"code":0},"packages":[
			{"package_id":"pending-1","package_name":"moox-collector-plan","status":"pending"},
			{"package_id":"other-1","package_name":"moox-collector-plan-experimental","status":"available"},
			{"package_id":"exact-1","package_name":"moox-collector-plan","version":"v0.0.7-1d303518","status":"available"},
			{"package_id":"exact-0","package_name":"moox-collector-plan","version":"v0.0.6-0a1b2c3d","status":"available"}]}`))
	}))
	defer server.Close()
	client := collectorTestClient(server)
	pkg, err := client.LatestPackage(context.Background(), "moox-collector-plan")
	require.NoError(t, err)
	require.NotNil(t, pkg)
	assert.Equal(t, "exact-1", pkg.GetPackageId())
	assert.Equal(t, "v0.0.7-1d303518", pkg.GetVersion())
	pkg, err = client.LatestPackage(context.Background(), "moox-collector-missing")
	require.NoError(t, err)
	assert.Nil(t, pkg)
}

// 上传：Init 拿地址 → PUT 到 COS → Complete 核对大小与 MD5；代码包全局共享，不带 space_id 或 cloud_account_id。
func TestUploadPackageInitPutsAndCompletes(t *testing.T) {
	data := []byte("zip-bytes")
	sum := md5.Sum(data)
	cos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		raw, _ := io.ReadAll(r.Body)
		assert.Equal(t, data, raw)
	}))
	defer cos.Close()
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.NotContains(t, body, "space_id")
		assert.NotContains(t, body, "cloud_account_id")
		switch r.URL.Path {
		case "/api/admin/collector/InitPackageUpload":
			assert.Equal(t, "moox-collector-plan", body["package_name"])
			_, _ = w.Write([]byte(`{"ret_info":{"code":0},"package":{"package_id":"pkg-1","status":"pending"},"upload_url":"` + cos.URL + `/pkg.zip"}`))
		case "/api/admin/collector/CompletePackageUpload":
			assert.Equal(t, "pkg-1", body["package_id"])
			assert.Equal(t, hex.EncodeToString(sum[:]), body["file_md5"])
			// proto JSON 把 int64 写成字符串。
			assert.Equal(t, strconv.Itoa(len(data)), body["file_size"])
			_, _ = w.Write([]byte(`{"ret_info":{"code":0},"package":{"package_id":"pkg-1","status":"available"}}`))
		default:
			t.Fatalf("意外的请求 %s", r.URL.Path)
		}
	}))
	defer server.Close()
	pkg, err := collectorTestClient(server).UploadPackage(context.Background(), &collectorpb.InitPackageUploadReq{
		PackageName: "moox-collector-plan", Version: "v1", Runtime: "Go1", Filename: "pkg.zip",
	}, data)
	require.NoError(t, err)
	assert.Equal(t, "pkg-1", pkg.GetPackageId())
	assert.Equal(t, "available", pkg.GetStatus())
	assert.Equal(t, []string{"/api/admin/collector/InitPackageUpload", "/api/admin/collector/CompletePackageUpload"}, methods)
}

func TestPackageUploadClientHasBoundedTimeout(t *testing.T) {
	assert.Equal(t, packageUploadTimeout, newPackageUploadHTTPClient().Timeout)
}

// 上传直连 COS，不看 HTTP(S)_PROXY：本机代理多半是为访问境外服务设的，经它转发 MB 级的 PUT 会一直卡到超时。
// 不能靠“设环境变量再上传”来测：Go 对回环地址不走代理，读环境变量的结果也只缓存一次，那样的测试不修也能过。
func TestPackageUploadClientIgnoresEnvProxy(t *testing.T) {
	transport, ok := newPackageUploadHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy)
}

// uploadPackageTo 让 Init 返回指定的上传地址，再走一遍 UploadPackage（Init 之后的失败不会走到 Complete）。
func uploadPackageTo(t *testing.T, uploadURL string) error {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"ret_info":   map[string]any{"code": 0},
		"package":    map[string]any{"package_id": "pkg-1", "status": "pending"},
		"upload_url": uploadURL,
	})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/admin/collector/InitPackageUpload", r.URL.Path)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	_, err = collectorTestClient(server).UploadPackage(context.Background(), &collectorpb.InitPackageUploadReq{
		PackageName: "moox-collector-plan", Version: "v1", Runtime: "Go1", Filename: "pkg.zip",
	}, []byte("zip-bytes"))
	return err
}

// 上传失败的报错不能带出预签名地址的查询串：q-ak 是腾讯云 SecretId，q-signature 是签名，
// 报错会进终端、Agent 上下文和日志。只保留主机与路径；错误码、超时原因照常保留，错误链也不断。
func TestUploadPackageErrorsDoNotLeakPresignedQuery(t *testing.T) {
	const query = "?q-sign-algorithm=sha1&q-ak=AKIDTESTSECRETID&q-sign-time=1700000000;1700003600" +
		"&q-key-time=1700000000;1700003600&q-header-list=host&q-url-param-list=&q-signature=0123456789abcdef"

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>SignatureDoesNotMatch</Code></Error>"))
	}))
	defer forbidden.Close()
	refused := httptest.NewServer(http.NotFoundHandler())
	refusedURL := refused.URL
	refused.Close()

	cases := []struct {
		name      string
		uploadURL string
		// timeout 非 0 时把上传客户端的总超时改成它，用来稳定地构造“等响应头超时”。
		timeout time.Duration
		want    []string
	}{
		{"连接被拒", refusedURL + "/pkg.zip" + query, 0, []string{"上传到 COS 失败", refusedURL + "/pkg.zip", "connection refused"}},
		{"总超时", slow.URL + "/pkg.zip" + query, 200 * time.Millisecond, []string{"上传到 COS 失败", slow.URL + "/pkg.zip", "Client.Timeout exceeded"}},
		{"状态码错误", forbidden.URL + "/pkg.zip" + query, 0, []string{"上传到 COS 失败", "状态码 403", "SignatureDoesNotMatch"}},
		{"地址无法解析", "http://[::1/pkg.zip" + query, 0, []string{"上传到 COS 失败", "http://[::1/pkg.zip", "missing ']' in host"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.timeout > 0 {
				original := newPackageUploadHTTPClient
				newPackageUploadHTTPClient = func() *http.Client { return &http.Client{Timeout: tc.timeout} }
				t.Cleanup(func() { newPackageUploadHTTPClient = original })
			}
			err := uploadPackageTo(t, tc.uploadURL)
			require.Error(t, err)
			for _, leaked := range []string{"q-ak=", "q-signature=", "q-sign-algorithm=", "q-sign-time=", "AKIDTESTSECRETID", "0123456789abcdef"} {
				assert.NotContains(t, err.Error(), leaked)
			}
			for _, want := range tc.want {
				assert.ErrorContains(t, err, want)
			}
			if tc.name == "总超时" {
				assert.True(t, errors.Is(err, context.DeadlineExceeded), "去掉签名参数后错误链要还能认出超时：%v", err)
			}
		})
	}
}

// 删除结果带命名空间：同名函数在两个命名空间里的副本是两条结果。
func TestDeleteCloudFunctionsDecodesTheNamespaceOfEachResult(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/admin/collector/DeleteCloudFunctions", r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "crypto", body["space_id"])
		assert.Equal(t, []any{"f-000"}, body["names"])
		assert.Equal(t, "legacy", body["namespace"])
		assert.Equal(t, "ap-nanjing", body["region"])
		assert.Equal(t, true, body["dry_run"])
		_, _ = w.Write([]byte(`{"ret_info":{"code":0},"results":[
			{"name":"f-000","region":"ap-nanjing","namespace":"default","done":true},
			{"name":"f-000","region":"ap-nanjing","namespace":"legacy","done":true}]}`))
	}))
	defer server.Close()
	results, err := spaceTestClient(server, "crypto").DeleteCloudFunctions(context.Background(), &collectorpb.DeleteCloudFunctionsReq{Names: []string{"f-000"}, Namespace: "legacy", Region: "ap-nanjing", DryRun: true})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, "default", results[0].GetNamespace())
	assert.Equal(t, "legacy", results[1].GetNamespace())
}

func TestCloudFunctionDrifted(t *testing.T) {
	base := func() *collectorpb.CloudFunction {
		return &collectorpb.CloudFunction{Exists: true, TimerMatches: true, PackageLatest: true, EnvironmentMatches: true}
	}
	assert.False(t, CloudFunctionDrifted(base()))
	assert.True(t, CloudFunctionDrifted(nil))
	for name, change := range map[string]func(*collectorpb.CloudFunction){
		"不存在":    func(f *collectorpb.CloudFunction) { f.Exists = false },
		"没读到":    func(f *collectorpb.CloudFunction) { f.ReadError = "限频" },
		"定时器":    func(f *collectorpb.CloudFunction) { f.TimerMatches = false },
		"代码包":    func(f *collectorpb.CloudFunction) { f.PackageLatest = false },
		"环境":     func(f *collectorpb.CloudFunction) { f.EnvironmentMatches = false },
		"计划外的函数": func(f *collectorpb.CloudFunction) { f.Unplanned = true },
	} {
		function := base()
		change(function)
		assert.True(t, CloudFunctionDrifted(function), name)
	}
}
