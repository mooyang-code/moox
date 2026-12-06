// trpcconfigcheck 用 tRPC 自己的配置加载检查全部 tRPC 配置（modules/*/config/trpc_go*.yaml 与子目录里的），
// 判断的是框架与插件默认值、server/client 级继承之后最终生效的值，不按文本匹配（认得 filter: [recovery] 这类写法）：
//
//  1. tcp + trpc 服务端都显式使用 go-net 传输层。Linux 下 tRPC 对未声明 transport 的 tcp + trpc 服务默认启用 tnet，
//     其空闲定时器会把每 30～60 秒才复用一次的连接提前关掉，调用方随后读到 ReadFrame EOF（171）。
//  2. 有服务端过滤器列表（server.filter 非空）的配置都列上链路号过滤器 tracectx（日志中心设计 5.7）。
//  3. 管理端口 server.admin（端口非 0 时才启动）与指标插件 plugins.metrics.prometheus 的端口只监听 127.0.0.1，
//     指标不推送：这两个端口不验签，监听网卡地址就把管理命令和 /metrics 暴露给整个网络。
//  4. 校验插件 plugins.auth.validation 不记校验失败日志（enable_error_log、logfile 都不开）：开着会把完整请求打进日志，
//     SecretMgr、MonitorMgr 这类接口里的口令、密钥、Webhook 会随之落盘。
//  5. 配置里列出的过滤器、插件和日志输出，在加载这份配置的组件入口的依赖闭包（go list）里都有注册它的包：
//     漏引时编译和单测都能过，部署后启动即失败。
//
// 用法：go run ./cmd/trpcconfigcheck <modules 目录>；有问题时逐行输出并以 1 退出。
package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/packages/healthz"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/mooyang-code/moox/packages/tracecontext"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
	prometheus "trpc.group/trpc-go/trpc-metrics-prometheus"
)

const (
	modulePath        = "github.com/mooyang-code/moox"
	loopbackIP        = "127.0.0.1"
	trpcLogPackage    = "trpc.group/trpc-go/trpc-go/log"
	validationPackage = "trpc.group/trpc-go/trpc-filter/validation"
	prometheusPackage = "trpc.group/trpc-go/trpc-metrics-prometheus"
)

// configMains 登记每份 tRPC 配置由哪个组件入口加载（路径都相对 modules 目录），注册检查按这个入口的依赖闭包判断。
// 对照取自服务目录的 config_files 与 scripts/build/build.sh 的入口；新增配置或入口时在这里补上，漏登或残留都会报出来。
var configMains = map[string]string{
	"admin/config/trpc_go.yaml":                "admin/cmd/server",
	"archive/config/trpc_go.yaml":              "archive/cmd/mgr",
	"archive/config/worker/trpc_go.yaml":       "archive/cmd/worker",
	"collector/config/trpc_go.yaml":            "collector/cmd/server",
	"collector/config/stream/trpc_go.yaml":     "collector/cmd/stream",
	"egressproxy/config/trpc_go.yaml":          "egressproxy/cmd/server",
	"eventbus/config/trpc_go.yaml":             "eventbus/cmd/server",
	"factor/config/trpc_go.yaml":               "factor/cmd/mgr",
	"factor/config/trpc_go.engine.yaml":        "factor/cmd/engine",
	"hostagent/config/trpc_go.yaml":            "hostagent/cmd/server",
	"hostgateway/config/trpc_go.yaml":          "hostgateway/cmd/server",
	"logcenter/config/trpc_go.yaml":            "logcenter/cmd/logcenter",
	"monitor/config/trpc_go.yaml":              "monitor/cmd/server",
	"storage/config/trpc_go.yaml":              "storage/cmd/server",
	"storage/config/trpc_go.primary.yaml":      "storage/cmd/server",
	"storage/config/storage_view/trpc_go.yaml": "storage/cmd/server",
	"strategy/config/trpc_go.yaml":             "strategy/cmd/server",
	"trade/config/trpc_go.yaml":                "trade/cmd/server",
}

// filterRegistration 是在 init 里注册某个过滤器的包，以及它有没有注册客户端过滤器（没有就不能写进客户端的过滤器列表）。
type filterRegistration struct {
	pkg    string
	client bool
}

// filterPackages 登记配置里能列的过滤器；表外的名字一律报出来（例如跨模块透传任意 W3C baggage 的过滤器不登记，
// Factor 到 Storage 不传 baggage）。recovery 登记的是 trpcrecovery：它引入官方 recovery（所以官方的 init 先执行）
// 再用同名注册覆盖；只引官方包时进程照常启动，但处理函数 panic 的原文会拼进返回给调用方的错误。
var filterPackages = map[string]filterRegistration{
	"recovery":                       {pkg: modulePath + "/packages/healthz/trpcrecovery"},
	tracecontext.FilterName:          {pkg: modulePath + "/packages/tracecontext"},
	spacecontext.SpaceFilterName:     {pkg: modulePath + "/packages/spacecontext"},
	healthz.RequestMetricsFilterName: {pkg: modulePath + "/packages/healthz", client: true},
	"validation":                     {pkg: validationPackage, client: true},
	"prometheus":                     {pkg: prometheusPackage, client: true},
}

// pluginPackages 登记配置里能写的插件（类型/名字）由哪个包注册；层级写错（例如 prometheus 直接写在 plugins 下）会落到表外。
var pluginPackages = map[string]string{
	"metrics/prometheus": prometheusPackage,
	"auth/validation":    validationPackage,
	"log/default":        trpcLogPackage,
}

// writerPackages 登记日志插件里能写的输出由哪个包注册。
var writerPackages = map[string]string{
	log.OutputConsole:  trpcLogPackage,
	log.OutputFile:     trpcLogPackage,
	logsink.WriterName: modulePath + "/packages/report/logsink",
}

// validationLogOptions 是 trpc-filter/validation 插件配置里决定记不记校验失败日志的两项（库里的结构不导出）。
// 两项默认都关；插件的 Setup 在 enable_error_log 没开、logfile 第一项为 true 时也会打开。
type validationLogOptions struct {
	LogFile        []bool `yaml:"logfile"`
	EnableErrorLog bool   `yaml:"enable_error_log"`
}

func (o validationLogOptions) logsRequests() bool {
	return o.EnableErrorLog || (len(o.LogFile) > 0 && o.LogFile[0])
}

// requirement 是一份配置要求它的组件入口注册的一个包。
type requirement struct {
	what string // 配置里写了什么，例如：服务端过滤器 "recovery"
	pkg  string
}

// checker 的入口对照与依赖闭包都可以替换：测试里的临时配置没有真实入口，也不跑 go list。
type checker struct {
	mains map[string]string
	deps  func(root string, mains []string) (map[string]map[string]bool, error)
}

func main() {
	root := "modules"
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	findings, err := checker{mains: configMains, deps: goListDeps}.check(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for _, finding := range findings {
		fmt.Println(finding)
	}
	if len(findings) > 0 {
		os.Exit(1)
	}
}

func (c checker) check(root string) ([]string, error) {
	files, err := configFiles(root)
	if err != nil {
		return nil, err
	}
	var findings []string
	needs := make(map[string][]requirement, len(files))
	for _, file := range files {
		cfg, err := trpc.LoadConfig(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		values, err := checkValues(file, cfg)
		if err != nil {
			return nil, err
		}
		reqs, unknown, err := requirements(file, cfg)
		if err != nil {
			return nil, err
		}
		findings = append(findings, values...)
		findings = append(findings, unknown...)
		needs[file] = reqs
	}
	registration, err := c.checkRegistration(root, files, needs)
	if err != nil {
		return nil, err
	}
	return append(findings, registration...), nil
}

func configFiles(root string) ([]string, error) {
	var files []string
	for _, pattern := range []string{"*/config/trpc_go*.yaml", "*/config/*/trpc_go*.yaml"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	if len(files) == 0 {
		return nil, errors.New("未找到任何 tRPC 配置：" + root)
	}
	slices.Sort(files)
	return files, nil
}

// checkValues 查第 1～4 条，都只看这份配置自己的生效值。
func checkValues(file string, cfg *trpc.Config) ([]string, error) {
	var findings []string
	for _, service := range cfg.Server.Service {
		if defaultsToTNet(service) {
			findings = append(findings, fmt.Sprintf("%s: %s 使用 transport %q，tcp + trpc 服务端必须显式声明 transport: go-net",
				file, service.Name, service.Transport))
		}
	}
	if len(cfg.Server.Filter) > 0 && !slices.Contains(cfg.Server.Filter, tracecontext.FilterName) {
		findings = append(findings, fmt.Sprintf("%s: server.filter %v 缺少链路号过滤器 %s", file, cfg.Server.Filter, tracecontext.FilterName))
	}
	// LoadConfig 已把管理端口的 IP 补成生效值：没写时取 global.local_ip（它没写时是第一个服务的 IP，再没有就是 0.0.0.0）。
	if admin := cfg.Server.Admin; admin.Port > 0 && admin.IP != loopbackIP {
		findings = append(findings, fmt.Sprintf("%s: server.admin 监听 %s:%d，管理端口只能监听 %s", file, admin.IP, admin.Port, loopbackIP))
	}
	if node, ok := cfg.Plugins["metrics"]["prometheus"]; ok {
		// 与插件的 Setup 一样在库的默认值上解码：没写 ip 时是 127.0.0.1，写成空串或 0.0.0.0 才监听网卡。
		metrics := prometheus.Config{}.Default()
		if err := node.Decode(metrics); err != nil {
			return nil, fmt.Errorf("%s: plugins.metrics.prometheus: %w", file, err)
		}
		if metrics.IP != loopbackIP {
			findings = append(findings, fmt.Sprintf("%s: plugins.metrics.prometheus 监听 %s:%d，指标端口只能监听 %s",
				file, metrics.IP, metrics.Port, loopbackIP))
		}
		if metrics.EnablePush {
			findings = append(findings, fmt.Sprintf("%s: plugins.metrics.prometheus 开了推送（enablepush），指标只给本机拉取", file))
		}
	}
	if node, ok := cfg.Plugins["auth"]["validation"]; ok {
		var options validationLogOptions
		if err := node.Decode(&options); err != nil {
			return nil, fmt.Errorf("%s: plugins.auth.validation: %w", file, err)
		}
		if options.logsRequests() {
			findings = append(findings, fmt.Sprintf("%s: plugins.auth.validation 开了校验失败日志（enable_error_log 或 logfile），会把完整请求打进日志", file))
		}
	}
	return findings, nil
}

// defaultsToTNet 对应 tRPC 在 Linux 上自动切换 tnet 的条件：tcp/tcp4/tcp6 + trpc。显式写成别的传输层也不允许。
func defaultsToTNet(service *trpc.ServiceConfig) bool {
	switch service.Network {
	case "tcp", "tcp4", "tcp6":
	default:
		return false
	}
	return service.Protocol == "trpc" && service.Transport != "go-net"
}

// requirements 列出配置里的过滤器、插件和日志输出各要哪个包注册；不在登记表里的名字直接作为问题返回。
// stream_filter 与同一侧的 filter 按同一张表查：仓库里没有流式过滤器，不再细分。
func requirements(file string, cfg *trpc.Config) ([]requirement, []string, error) {
	var (
		reqs     []requirement
		findings []string
	)
	server := [][]string{cfg.Server.Filter, cfg.Server.StreamFilter}
	for _, service := range cfg.Server.Service {
		server = append(server, service.Filter, service.StreamFilter)
	}
	client := [][]string{cfg.Client.Filter, cfg.Client.StreamFilter}
	for _, backend := range cfg.Client.Service {
		client = append(client, backend.Filter, backend.StreamFilter)
	}
	for _, name := range distinct(server) {
		registration, ok := filterPackages[name]
		if !ok {
			findings = append(findings, fmt.Sprintf("%s: 服务端过滤器 %q 不在 filterPackages 登记表里，确认不了有包注册它", file, name))
			continue
		}
		reqs = append(reqs, requirement{what: fmt.Sprintf("服务端过滤器 %q", name), pkg: registration.pkg})
	}
	for _, name := range distinct(client) {
		registration, ok := filterPackages[name]
		switch {
		case !ok:
			findings = append(findings, fmt.Sprintf("%s: 客户端过滤器 %q 不在 filterPackages 登记表里，确认不了有包注册它", file, name))
		case !registration.client:
			findings = append(findings, fmt.Sprintf("%s: 过滤器 %q 只注册了服务端，写进客户端过滤器列表会让客户端配置加载失败", file, name))
		default:
			reqs = append(reqs, requirement{what: fmt.Sprintf("客户端过滤器 %q", name), pkg: registration.pkg})
		}
	}
	for _, typ := range slices.Sorted(maps.Keys(cfg.Plugins)) {
		for _, name := range slices.Sorted(maps.Keys(cfg.Plugins[typ])) {
			pkg, ok := pluginPackages[typ+"/"+name]
			if !ok {
				findings = append(findings, fmt.Sprintf("%s: 插件 plugins.%s.%s 不在 pluginPackages 登记表里（层级写错，或插件已经不用）", file, typ, name))
				continue
			}
			reqs = append(reqs, requirement{what: fmt.Sprintf("插件 plugins.%s.%s", typ, name), pkg: pkg})
			if typ != "log" {
				continue
			}
			node := cfg.Plugins[typ][name]
			var outputs log.Config
			if err := node.Decode(&outputs); err != nil {
				return nil, nil, fmt.Errorf("%s: plugins.log.%s: %w", file, name, err)
			}
			for _, output := range outputs {
				pkg, ok := writerPackages[output.Writer]
				if !ok {
					findings = append(findings, fmt.Sprintf("%s: plugins.log.%s 的输出 %q 不在 writerPackages 登记表里，确认不了有包注册它", file, name, output.Writer))
					continue
				}
				reqs = append(reqs, requirement{what: fmt.Sprintf("日志输出 %q", output.Writer), pkg: pkg})
			}
		}
	}
	return reqs, findings, nil
}

// distinct 按首次出现的顺序合并去重。
func distinct(lists [][]string) []string {
	var names []string
	for _, list := range lists {
		for _, name := range list {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// checkRegistration 查第 5 条：每份配置要求的包都在加载它的组件入口的依赖闭包里。
func (c checker) checkRegistration(root string, files []string, needs map[string][]requirement) ([]string, error) {
	var findings []string
	mainOf := make(map[string]string, len(files))
	listed := make(map[string]bool, len(files))
	for _, file := range files {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		listed[rel] = true
		main, ok := c.mains[rel]
		if !ok {
			findings = append(findings, fmt.Sprintf("%s: configMains 里没有登记哪个组件入口加载这份配置", file))
			continue
		}
		mainOf[file] = main
	}
	for _, rel := range slices.Sorted(maps.Keys(c.mains)) {
		if !listed[rel] {
			findings = append(findings, fmt.Sprintf("configMains 登记的配置 %s 已经不存在", rel))
		}
	}
	mains := slices.Compact(slices.Sorted(maps.Values(mainOf)))
	if len(mains) == 0 {
		return findings, nil
	}
	closures, err := c.deps(root, mains)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		main, ok := mainOf[file]
		if !ok {
			continue
		}
		for _, need := range needs[file] {
			if !closures[main][need.pkg] {
				findings = append(findings, fmt.Sprintf("%s: 配了%s，但入口 %s 的依赖闭包里没有注册它的包 %s", file, need.what, main, need.pkg))
			}
		}
	}
	return findings, nil
}

// goListDeps 用一次 go list 取各入口的依赖闭包：.Deps 是传递引入的全部包（不含测试依赖），另加入口自己。
// 不带 -e：入口或依赖加载出错时整体失败，残缺的闭包不会被当成结论。
func goListDeps(root string, mains []string) (map[string]map[string]bool, error) {
	byDir := make(map[string]string, len(mains))
	args := []string{"list", "-f", `{{.Dir}}{{"\t"}}{{.ImportPath}} {{join .Deps " "}}`}
	for _, main := range mains {
		dir, err := realPath(filepath.Join(root, filepath.FromSlash(main)))
		if err != nil {
			return nil, fmt.Errorf("组件入口 %s：%w", main, err)
		}
		byDir[dir] = main
		args = append(args, "./"+main)
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list 取组件入口的依赖失败：%w\n%s", err, stderr.String())
	}
	closures := make(map[string]map[string]bool, len(mains))
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		dir, packages, _ := strings.Cut(line, "\t")
		real, err := realPath(dir)
		if err != nil {
			return nil, err
		}
		main, ok := byDir[real]
		if !ok {
			return nil, fmt.Errorf("go list 返回了没有请求的目录 %s", dir)
		}
		closure := make(map[string]bool)
		for _, pkg := range strings.Fields(packages) {
			closure[pkg] = true
		}
		closures[main] = closure
	}
	for _, main := range mains {
		if closures[main] == nil {
			return nil, fmt.Errorf("go list 没有返回入口 %s", main)
		}
	}
	return closures, nil
}

// realPath 把目录换成解析过符号链接的绝对路径，go list 给的目录和这里拼出来的目录才能对上。
func realPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}
