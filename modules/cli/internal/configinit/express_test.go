package configinit

import (
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
)

// expressRequest 是极速体验：一台局域网机器、勾了 A 股和美股，不填腾讯云密钥。
func expressRequest() Request {
	var request Request
	request.Mode = ModeExpress
	request.Admin.Username = "admin"
	request.Admin.Password = "Adm1n-P@ss"
	request.Servers.Single = &SSHTarget{Address: "192.168.1.20", SSHUser: "moox"}
	request.Spaces = []string{"stockus", "stockcn", "stockcn"}
	return request
}

// 极速体验渲染出一台叫“一体机”的 control 主机，装全部组件；不写腾讯云相关字段、不开云函数采集，CLI 校验通过且不要求腾讯云密钥。
func TestRenderExpressPutsEverythingOnOneHost(t *testing.T) {
	cloud := newFakeCloud()
	prober := &fakeProber{}
	request := expressRequest()
	rendered, err := Render(t.Context(), &request, testEnv(cloud, prober))
	require.NoError(t, err)
	manifest := parseRendered(t, rendered)
	require.Zero(t, cloud.count(), "极速体验不调腾讯云接口")
	require.Equal(t, []bool{false}, prober.expressSources, "提交时只复查拦截项，不测行情源")

	hosts := manifest.Hosts()
	require.Len(t, hosts, 1)
	host := hosts[0]
	require.Equal(t, "control", host.Name)
	require.Equal(t, "一体机", host.Label)
	require.Empty(t, host.Provider)
	require.Empty(t, host.Region)
	require.False(t, host.ExternalEntry)
	require.False(t, manifest.NeedsTencentCloud())
	require.False(t, manifest.SCFEnabled())
	require.Empty(t, manifest.TencentCloud.SecretID)
	for _, id := range []string{"admin", "collector", "storage-primary", "eventbus", "trade", "collector-stream", "factor-engine", "archive-worker"} {
		require.Contains(t, manifest.Deployments["control"], id)
	}
	require.Equal(t, []string{"stockcn", "stockus"}, request.Spaces, "按页面顺序去重")
	require.NotContains(t, string(rendered.Config), "\n[scf_plan.", "不生成云函数计划")
}

// 极速体验要勾市场、要服务器，检测拦截项没通过时不生成配置。
func TestRenderExpressRejects(t *testing.T) {
	request := expressRequest()
	request.Spaces = nil
	require.ErrorContains(t, renderErr(request, nil), "至少勾选一个市场")

	request = expressRequest()
	request.Spaces = []string{"stockcn", "forex"}
	require.ErrorContains(t, renderErr(request, nil), "不认识的市场")

	request = expressRequest()
	request.Servers.Single = nil
	require.ErrorContains(t, renderErr(request, nil), "请填写服务器")

	request = expressRequest()
	failing := &fakeProber{express: &ExpressReport{Items: []CheckItem{{Name: "部署目录", Status: CheckFail, Detail: "不能写"}}}}
	require.ErrorContains(t, renderErr(request, failing), "部署目录 不能写")

	request = expressRequest()
	request.Mode = "cloud"
	require.ErrorContains(t, renderErr(request, nil), "不认识的部署模式")
}

// 检测脚本查的部署根要和示例模板一致。
func TestExpressDeployRootMatchesTemplate(t *testing.T) {
	var example struct {
		Paths struct {
			DeployRoot string `toml:"deploy_root"`
		} `toml:"paths"`
	}
	_, err := toml.Decode(exampleTemplate, &example)
	require.NoError(t, err)
	require.Equal(t, example.Paths.DeployRoot, expressDeployRoot)
	require.Contains(t, expressProbe, "root="+expressDeployRoot)
}

func TestEvaluateExpress(t *testing.T) {
	healthy := facts{"os": "Linux", "arch": "x86_64", "osname": "Ubuntu 26.04 LTS", "cpu": "8", "mem_kb": "16303000",
		"user": "moox", "systemd": "1", "linger": "yes", "root_ok": "1", "disk_kb": "209715200"}
	report := evaluateExpress(healthy, false)
	require.True(t, report.OK)
	require.Empty(t, report.Markets, "不测行情源时不给市场")
	for _, item := range report.Items {
		require.Equal(t, CheckOK, item.Status, item.Name)
	}

	small := cloneFacts(healthy, map[string]string{"cpu": "2", "mem_kb": "4000000", "disk_kb": "10485760"})
	report = evaluateExpress(small, false)
	require.True(t, report.OK, "低于建议配置只提醒")
	require.Equal(t, 3, countStatus(report, CheckWarn))

	blocked := cloneFacts(healthy, map[string]string{"linger": "no", "root_ok": "0"})
	report = evaluateExpress(blocked, false)
	require.False(t, report.OK)
	details := itemDetails(report)
	require.Contains(t, details, "sudo loginctl enable-linger moox")
	require.Contains(t, details, "sudo install -d -o moox -g moox /data/moox")

	require.False(t, evaluateExpress(cloneFacts(healthy, map[string]string{"arch": "aarch64"}), false).OK)
	require.False(t, evaluateExpress(cloneFacts(healthy, map[string]string{"os": "Darwin"}), false).OK)
	require.False(t, evaluateExpress(cloneFacts(healthy, map[string]string{"systemd": "0"}), false).OK)
}

// 大陆机器：币安 451 时加密货币不能勾；A 股东方财富断开但通达信能连时仍可勾；没有检测工具时提醒。
func TestEvaluateExpressMarkets(t *testing.T) {
	base := facts{"os": "Linux", "arch": "x86_64", "systemd": "1", "linger": "yes", "root_ok": "1", "user": "moox"}
	sources := cloneFacts(base, map[string]string{"src_binance": "451", "src_okx": "200", "src_eastmoney": "0",
		"src_tdx_cn": "1", "src_tencent": "200", "src_cnbc": "404"})
	report := evaluateExpress(sources, true)
	require.True(t, report.OK)
	ok := map[string]bool{}
	for _, market := range report.Markets {
		ok[market.Space] = market.OK
	}
	require.Equal(t, map[string]bool{"stockcn": true, "stockhk": true, "stockus": true, "crypto": false}, ok)
	require.Contains(t, report.Markets[3].Detail, "中国大陆以外")

	noTools := cloneFacts(base, map[string]string{"src_binance": "none", "src_okx": "none", "src_eastmoney": "none",
		"src_tdx_cn": "none", "src_tencent": "none", "src_cnbc": "none"})
	report = evaluateExpress(noTools, true)
	require.Equal(t, 1, countStatus(report, CheckWarn))
	require.Contains(t, itemDetails(report), "python3")
	require.False(t, slices.ContainsFunc(report.Markets, func(m MarketCheck) bool { return m.OK }))
}

func cloneFacts(base facts, changes map[string]string) facts {
	out := facts{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

func countStatus(report ExpressReport, status string) int {
	n := 0
	for _, item := range report.Items {
		if item.Status == status {
			n++
		}
	}
	return n
}

func itemDetails(report ExpressReport) string {
	var details []string
	for _, item := range report.Items {
		details = append(details, item.Detail)
	}
	return strings.Join(details, "\n")
}
