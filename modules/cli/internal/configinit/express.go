package configinit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/deploy"
	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/mooyang-code/moox/packages/servicecatalog"
)

// 部署模式。标准部署是多台腾讯云服务器加云函数采集；极速体验只用一台 Linux 机器，全部组件装在它上面，不需要腾讯云账号。
const (
	ModeStandard = "standard"
	ModeExpress  = "express"
)

// 极速体验的主机：ID 用 control（控制机相关逻辑都不用改），名字写“一体机”。
const (
	expressHostID    = "control"
	expressHostLabel = "一体机"
	// expressDeployRoot 与示例模板 [paths] deploy_root 一致（测试核对），检测脚本按它查可写与剩余空间。
	expressDeployRoot = "/data/moox"
)

// 一体机的建议配置：低于只提醒，不拦截。
const (
	expressMinCPU      = 4
	expressMinMemoryGB = 8
	expressMinDiskGB   = 50
)

// MarketCheck 是一个市场的行情源在这台机器上能不能连上。
type MarketCheck struct {
	Space  string `json:"space"`
	Title  string `json:"title"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// ExpressReport 是一体机的检测结果：OK 表示拦截项全部通过；Markets 只在检测了行情源时有。
type ExpressReport struct {
	OK      bool          `json:"ok"`
	Items   []CheckItem   `json:"items"`
	Markets []MarketCheck `json:"markets,omitempty"`
}

// expressMarket 是一个可勾选的市场：行情源里任一组（groups 的一项）全部连得上就算可用。
type expressMarket struct {
	space, title string
	groups       [][]string
	unreachable  string
}

// expressMarkets 按页面顺序列出四个市场。加密货币要币安与 OKX 都能连上（采集与交易都直连）；
// A 股（东方财富或通达信）和港股（东方财富或腾讯）主备源任一可用即可；
// 极速体验美股 K 线走新浪美股，且启动空间同步标普 500（us_spx）硬性依赖 jsDelivr CSV 与东方财富美股列表，三者全通才可勾选。
var expressMarkets = []expressMarket{
	{space: "stockcn", title: "A 股（沪深 300 · 5 分钟线）", groups: [][]string{{"eastmoney"}, {"tdx_cn"}},
		unreachable: "这台机器连不上东方财富和通达信"},
	{space: "stockhk", title: "港股", groups: [][]string{{"eastmoney"}, {"tencent"}},
		unreachable: "这台机器连不上东方财富和腾讯行情"},
	{space: "stockus", title: "美股", groups: [][]string{
		{"sina_us", "jsdelivr_spx", "eastmoney_list"},
		{"sina_us", "jsdelivr_spx", "eastmoney_list_backup"},
	},
		unreachable: "这台机器连不上新浪美股行情，或连不上标普 500 成分同步所需的 jsDelivr / 东方财富美股列表"},
	{space: "crypto", title: "加密货币", groups: [][]string{{"binance", "okx"}},
		unreachable: "这台机器连不上币安或 OKX，加密货币需要中国大陆以外的网络"},
}

// expressSpaces 是可勾选的空间。
func expressSpaces() []string {
	spaces := make([]string, len(expressMarkets))
	for i, market := range expressMarkets {
		spaces[i] = market.space
	}
	return spaces
}

// expressProbe 在一体机上收集系统信息、systemd 与 linger、部署根可写和剩余空间；$1 为 1 时并行测各行情源，
// 每个只请求一次、超时 8 秒，只回传状态码（HTTP）或 1/0（通达信 TCP），不回传任何响应正文。
// HTTP 优先用 Ubuntu 自带的 python3，没有时退回 curl，都没有输出 none。
const expressProbe = `root=` + expressDeployRoot + `
os=$(uname -s); echo "os=$os"; echo "arch=$(uname -m)"
echo "osname=$(. /etc/os-release 2>/dev/null; echo "$PRETTY_NAME")"; echo "cpu=$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN)"
echo "mem_kb=$(awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null)"
user=$(id -un); echo "user=$user"
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then echo systemd=1; else echo systemd=0; fi
linger=$(loginctl show-user "$user" -p Linger --value 2>/dev/null); [ -z "$linger" ] && [ -e "/var/lib/systemd/linger/$user" ] && linger=yes
echo "linger=$linger"
d=$root; while [ ! -d "$d" ]; do d=$(dirname "$d"); done
if [ -w "$d" ]; then echo root_ok=1; else echo root_ok=0; fi
echo "disk_kb=$(df -Pk "$d" | awk 'NR==2{print $4}')"
[ "$1" = 1 ] || exit 0
http() {
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import sys,urllib.request,urllib.error
headers = {"User-Agent": "Mozilla/5.0"}
if len(sys.argv) > 2 and sys.argv[2]:
    headers["Referer"] = sys.argv[2]
req = urllib.request.Request(sys.argv[1], headers=headers)
try:
    print(urllib.request.urlopen(req, timeout=8).status)
except urllib.error.HTTPError as e:
    print(e.code)
except Exception:
    print(0)' "$1" "${2:-}"
  elif command -v curl >/dev/null 2>&1; then
    if [ -n "${2:-}" ]; then
      curl -s -o /dev/null -m 8 -A Mozilla/5.0 -e "$2" -w '%{http_code}' "$1"; echo
    else
      curl -s -o /dev/null -m 8 -A Mozilla/5.0 -w '%{http_code}' "$1"; echo
    fi
  else
    echo none
  fi
}
tcp() {
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import socket,sys
try:
    socket.create_connection((sys.argv[1], int(sys.argv[2])), 8).close(); print(1)
except Exception:
    print(0)' "$1" "$2"
  elif command -v timeout >/dev/null 2>&1 && command -v bash >/dev/null 2>&1; then
    timeout 8 bash -c "</dev/tcp/$1/$2" 2>/dev/null && echo 1 || echo 0
  else
    echo none
  fi
}
echo "src_binance=$(http https://fapi.binance.com/fapi/v1/ping)" &
echo "src_okx=$(http https://openapi.okx.com/api/v5/public/time)" &
echo "src_eastmoney=$(http 'https://push2his.eastmoney.com/api/qt/stock/kline/get?secid=1.600519&klt=101&fqt=1&lmt=1&end=20500101&fields1=f1&fields2=f51')" &
echo "src_eastmoney_list=$(http 'https://push2.eastmoney.com/api/qt/clist/get?pn=1&pz=1&po=1&np=1&fltt=2&invt=2&fid=f3&fs=m:105&fields=f12')" &
echo "src_eastmoney_list_backup=$(http 'https://push2test.eastmoney.com/api/qt/clist/get?pn=1&pz=1&po=1&np=1&fltt=2&invt=2&fid=f3&fs=m:105&fields=f12')" &
echo "src_tdx_cn=$(tcp shtdx.gtjas.com 7709)" &
echo "src_tencent=$(http 'https://web.ifzq.gtimg.cn/appstock/app/fqkline/get?param=hk00700,day,,,1,qfq')" &
echo "src_sina_us=$(http 'https://stock.finance.sina.com.cn/usstock/api/jsonp_v2.php/var%20moox_mink=/US_MinKService.getMinK?symbol=AAPL&type=5' 'https://finance.sina.com.cn')" &
echo "src_jsdelivr_spx=$(http 'https://cdn.jsdelivr.net/gh/datasets/s-and-p-500-companies@main/data/constituents.csv')" &
wait
true`

// Express 用 MooX 密钥登录一体机并检测；sources 为 true 时同时测各市场的行情源。
func (systemProber) Express(ctx context.Context, target SSHTarget, sources bool) (ExpressReport, error) {
	key, err := ensureSSHKey()
	if err != nil {
		return ExpressReport{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	client, err := setupssh.Dial(ctx, sshTarget(target), "", keyOnly(key))
	switch {
	case errors.Is(err, setupssh.ErrHostKeyUnknown), errors.Is(err, setupssh.ErrAuthFailed):
		return ExpressReport{}, fmt.Errorf("还不能免密登录 %s，请先在「免密登录」一步完成授权", target.Address)
	case err != nil:
		return ExpressReport{}, connectError(target, err)
	}
	defer client.Close()
	flag := "0"
	if sources {
		flag = "1"
	}
	result, err := client.Run(ctx, []string{"sh", "-c", expressProbe, "moox-check", flag}, nil)
	if err != nil || !strings.Contains(result.Stdout, "os=") {
		return ExpressReport{}, fmt.Errorf("已登录 %s，但读取系统信息失败", target.Address)
	}
	return evaluateExpress(parseFacts(result.Stdout), sources), nil
}

// evaluateExpress 判断一体机能不能装：不是 x86_64 Linux、没有 systemd、没开 linger、部署根写不进去算拦截，
// 页面给出要执行的命令；低于建议配置只提醒。sources 为 true 时再按行情源算出各市场能不能勾。
func evaluateExpress(f facts, sources bool) ExpressReport {
	report := ExpressReport{OK: true}
	add := func(name, status, detail string) {
		report.Items = append(report.Items, CheckItem{Name: name, Status: status, Detail: detail})
		if status == CheckFail {
			report.OK = false
		}
	}
	osName := firstNonEmpty(f["osname"], f["os"], "未知系统")
	switch {
	case f["os"] != "Linux":
		add("系统", CheckFail, osName+"。极速体验只支持 Linux（建议 Ubuntu 24.04 或 26.04）")
		return report
	case f["arch"] != "x86_64" && f["arch"] != "amd64":
		add("系统", CheckFail, osName+" · "+f["arch"]+"。极速体验只支持 x86_64")
		return report
	}
	add("系统", CheckOK, osName+" · "+f["arch"])

	user := f["user"]
	if f["systemd"] == "1" {
		if f["linger"] == "yes" {
			add("systemd", CheckOK, "可以托管 MooX 的服务，登出后照常运行")
		} else {
			add("systemd", CheckFail, "没开 linger，登出后服务会被停掉。在这台机器上执行："+deploy.LingerCommand(user))
		}
	} else {
		add("systemd", CheckFail, "这台机器没有 systemd，MooX 的服务要靠它托管")
	}
	if f["root_ok"] == "1" {
		add("部署目录", CheckOK, expressDeployRoot+" 可以写入")
	} else {
		add("部署目录", CheckFail, fmt.Sprintf("用户 %s 不能写 %s。在这台机器上执行：sudo install -d -o %s -g %s %s", user, expressDeployRoot, user, user, expressDeployRoot))
	}

	if cpu := f.int("cpu"); cpu >= expressMinCPU {
		add("CPU", CheckOK, fmt.Sprintf("%d 核", cpu))
	} else if cpu > 0 {
		add("CPU", CheckWarn, fmt.Sprintf("%d 核，建议 %d 核以上", cpu, expressMinCPU))
	}
	if memoryGB := float64(f.int("mem_kb")) / (1 << 20); memoryGB >= expressMinMemoryGB-0.5 {
		add("内存", CheckOK, fmt.Sprintf("%.0f GB", memoryGB))
	} else if memoryGB > 0 {
		add("内存", CheckWarn, fmt.Sprintf("%.1f GB，建议 %d GB 以上，内存紧张时计算会变慢", memoryGB, expressMinMemoryGB))
	}
	if diskGB := float64(f.int("disk_kb")) / (1 << 20); diskGB >= expressMinDiskGB {
		add("磁盘", CheckOK, fmt.Sprintf("%s 所在分区可用 %.0f GB", expressDeployRoot, diskGB))
	} else if diskGB > 0 {
		add("磁盘", CheckWarn, fmt.Sprintf("%s 所在分区可用 %.0f GB，建议 %d GB 以上，数据存满后旧数据会更早删掉", expressDeployRoot, diskGB, expressMinDiskGB))
	}
	if !sources {
		return report
	}
	missingTool := false
	reachable := func(source string) bool {
		code := f["src_"+source]
		if code == "none" {
			missingTool = true
			return false
		}
		if source == "tdx_cn" {
			return code == "1"
		}
		// 能收到 HTTP 应答就算连得上；403、451 是按地域拒绝，算连不上。
		status := f.int("src_" + source)
		return status >= 200 && status < 500 && status != 403 && status != 451
	}
	for _, market := range expressMarkets {
		ok := slices.ContainsFunc(market.groups, func(group []string) bool {
			for _, source := range group {
				if !reachable(source) {
					return false
				}
			}
			return true
		})
		check := MarketCheck{Space: market.space, Title: market.title, OK: ok, Detail: "行情源连得上"}
		if !ok {
			check.Detail = market.unreachable
		}
		report.Markets = append(report.Markets, check)
	}
	if missingTool {
		add("检测工具", CheckWarn, "这台机器没有 python3 也没有 curl，测不了行情源；先执行 sudo apt install -y python3 再检测")
	}
	return report
}

// expressHost 把一体机换算成部署主机：全部角色的组件都装在它上面（组件清单取自示例模板各角色的部署）。
// 提交时再登录检测一次拦截项（不测行情源），免得页面上的结果过时。
func (r *Request) expressHost(ctx context.Context, env Environment) (Host, error) {
	if r.Servers.Single == nil {
		return Host{}, errors.New("请填写服务器")
	}
	target, err := r.Servers.Single.normalize("服务器")
	if err != nil {
		return Host{}, err
	}
	r.Servers.Single = &target
	roles, err := loadRoles()
	if err != nil {
		return Host{}, err
	}
	catalog, err := servicecatalog.LoadEmbedded()
	if err != nil {
		return Host{}, err
	}
	var components []string
	for _, key := range []string{RoleControl, RoleStorage, RoleTrading, RoleFactor} {
		for _, id := range roleByKey(roles, key).components {
			if component, ok := catalog.Component(id); !ok || component.Scope == servicecatalog.ScopeHost {
				return Host{}, fmt.Errorf("组件 %q 不在服务目录里，请同步模板", id)
			}
			if !slices.Contains(components, id) {
				components = append(components, id)
			}
		}
	}
	if err := env.requireLogin(ctx, "服务器", target); err != nil {
		return Host{}, err
	}
	report, err := env.Express(ctx, target)
	if err != nil {
		return Host{}, err
	}
	if !report.OK {
		for _, item := range report.Items {
			if item.Status == CheckFail {
				return Host{}, fmt.Errorf("服务器检测没有通过：%s %s", item.Name, item.Detail)
			}
		}
		return Host{}, errors.New("服务器检测没有通过")
	}
	return Host{
		ID: expressHostID, Label: expressHostLabel, Address: target.Address,
		SSHPort: target.SSHPort, SSHUser: target.SSHUser, Components: components,
	}, nil
}

// normalizeSpaces 规整勾选的市场：只认四个市场空间，去重并按页面顺序排，至少一个。
func normalizeSpaces(spaces []string) ([]string, error) {
	chosen := map[string]bool{}
	for _, space := range spaces {
		space = strings.ToLower(strings.TrimSpace(space))
		if !slices.Contains(expressSpaces(), space) {
			return nil, fmt.Errorf("不认识的市场 %q", space)
		}
		chosen[space] = true
	}
	var out []string
	for _, space := range expressSpaces() {
		if chosen[space] {
			out = append(out, space)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("至少勾选一个市场")
	}
	return out, nil
}
