package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, root, module, body string) {
	t.Helper()
	dir := filepath.Join(root, module, "config")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trpc_go.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// registeredEverything 是注册了登记表里全部过滤器、插件和日志输出的依赖闭包。
func registeredEverything() map[string]bool {
	closure := map[string]bool{}
	for _, registration := range filterPackages {
		closure[registration.pkg] = true
	}
	for _, pkg := range pluginPackages {
		closure[pkg] = true
	}
	for _, pkg := range writerPackages {
		closure[pkg] = true
	}
	return closure
}

// testChecker 给 root 下每份配置登记入口 <模块>/cmd/server；入口的依赖闭包取 closures[模块]，没给的按全部已注册处理。
func testChecker(t *testing.T, root string, closures map[string]map[string]bool) checker {
	t.Helper()
	files, err := configFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	mains := map[string]string{}
	for _, file := range files {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			t.Fatal(err)
		}
		module, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		mains[filepath.ToSlash(rel)] = module + "/cmd/server"
	}
	return checker{mains: mains, deps: func(_ string, list []string) (map[string]map[string]bool, error) {
		out := map[string]map[string]bool{}
		for _, main := range list {
			module, _, _ := strings.Cut(main, "/")
			if closure, ok := closures[module]; ok {
				out[main] = closure
			} else {
				out[main] = registeredEverything()
			}
		}
		return out, nil
	}}
}

// requireFindings 要求问题恰好 want 条，并且每条都包含对应的片段（按顺序）。
func requireFindings(t *testing.T, findings []string, want ...string) {
	t.Helper()
	got := strings.Join(findings, "\n")
	if len(findings) != len(want) {
		t.Fatalf("应有 %d 条问题，实际 %d 条：\n%s", len(want), len(findings), got)
	}
	for i, fragment := range want {
		if !strings.Contains(findings[i], fragment) {
			t.Fatalf("第 %d 条应包含 %q，实际：\n%s", i+1, fragment, got)
		}
	}
}

const loopbackService = `  service:
    - name: trpc.test.Service
      ip: 127.0.0.1
      port: 1
      transport: go-net
`

func TestCheckAppliesTRPCDefaultsAndInheritance(t *testing.T) {
	root := t.TempDir()
	// 省略 network/protocol 时框架默认就是 tcp + trpc，仍会落到 tnet。
	writeConfig(t, root, "omitted", `server:
  service:
    - name: trpc.test.Omitted
      ip: 127.0.0.1
      port: 1
`)
	// 带引号的值与 server 级继承的 go-net 都应视为合规。
	writeConfig(t, root, "inherited", `server:
  transport: "go-net"
  service:
    - name: trpc.test.Inherited
      ip: 127.0.0.1
      port: 2
      protocol: "trpc"
`)
	// 非 trpc 协议和定时器不受 tnet 自动切换影响。
	writeConfig(t, root, "others", `server:
  service:
    - name: trpc.test.Health
      ip: 127.0.0.1
      port: 3
      protocol: http_no_protocol
    - name: trpc.test.timer
      port: 4
      network: "*/30 * * * * *"
      protocol: timer
`)
	// 显式写 tnet 也不允许。
	writeConfig(t, root, "explicit", `server:
  service:
    - name: trpc.test.Explicit
      ip: 127.0.0.1
      port: 5
      network: tcp4
      protocol: trpc
      transport: tnet
`)

	findings, err := testChecker(t, root, nil).check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings, "trpc.test.Explicit", "trpc.test.Omitted")
}

func TestCheckRejectsEmptyRoot(t *testing.T) {
	if _, err := (checker{}).check(t.TempDir()); err == nil {
		t.Fatal("没有任何配置时应报错，避免路径写错导致检查形同虚设")
	}
}

// server.filter 非空的配置都要列上 tracectx：块写法与 [a, b] 写法都按 tRPC 加载后的结果判断，没有过滤器列表的不查。
func TestCheckRequiresTraceFilter(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, "listed", "server:\n  filter: [recovery, tracectx]\n"+loopbackService)
	writeConfig(t, root, "block", "server:\n  filter:\n    - recovery\n    - validation\n"+loopbackService)
	writeConfig(t, root, "inline", "server:\n  filter: [recovery]\n"+loopbackService)
	writeConfig(t, root, "none", "server:\n"+loopbackService)

	findings, err := testChecker(t, root, nil).check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings, "block/config/trpc_go.yaml: server.filter [recovery validation] 缺少链路号过滤器 tracectx",
		"inline/config/trpc_go.yaml: server.filter [recovery] 缺少链路号过滤器 tracectx")
}

// 管理端口与指标端口按生效值判断：指标插件在库的默认值（127.0.0.1、不推送）上解码，所以没写 ip 不算问题，
// 显式写成空串或 0.0.0.0 才监听网卡；管理端口没写 ip 时取第一个服务的 IP，端口为 0 时不启动、不查。
func TestCheckListenersStayLoopback(t *testing.T) {
	root := t.TempDir()
	metrics := func(body string) string {
		return "server:\n" + loopbackService + "plugins:\n  metrics:\n    prometheus:\n" + body
	}
	writeConfig(t, root, "metricsdefault", metrics("      port: 12900\n"))
	writeConfig(t, root, "metricsempty", metrics("      ip: \"\"\n      port: 12901\n"))
	writeConfig(t, root, "metricswildcard", metrics("      ip: 0.0.0.0\n      port: 12902\n"))
	writeConfig(t, root, "metricspush", metrics("      ip: 127.0.0.1\n      port: 12903\n      enablepush: true\n"))
	writeConfig(t, root, "admininherit", "server:\n  admin:\n    port: 11900\n"+loopbackService)
	writeConfig(t, root, "adminwildcard", "server:\n  admin:\n    ip: 0.0.0.0\n    port: 11901\n"+loopbackService)
	writeConfig(t, root, "adminoff", "server:\n  admin:\n    ip: 0.0.0.0\n    port: 0\n"+loopbackService)

	findings, err := testChecker(t, root, nil).check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings,
		"adminwildcard/config/trpc_go.yaml: server.admin 监听 0.0.0.0:11901",
		"metricsempty/config/trpc_go.yaml: plugins.metrics.prometheus 监听 :12901",
		"metricspush/config/trpc_go.yaml: plugins.metrics.prometheus 开了推送",
		"metricswildcard/config/trpc_go.yaml: plugins.metrics.prometheus 监听 0.0.0.0:12902")
}

// 校验插件默认不记失败日志；enable_error_log 打开，或 logfile 第一项为 true（插件 Setup 会据此打开）都要报出来。
func TestCheckValidationDoesNotLogRequests(t *testing.T) {
	root := t.TempDir()
	validation := func(body string) string {
		return "server:\n" + loopbackService + "plugins:\n  auth:\n    validation:\n" + body
	}
	writeConfig(t, root, "quiet", validation("      enable_error_log: false\n      server_validate_err_code: 100101\n"))
	writeConfig(t, root, "omitted", validation("      server_validate_err_code: 100101\n"))
	writeConfig(t, root, "enabled", validation("      enable_error_log: true\n"))
	writeConfig(t, root, "logfile", validation("      logfile: [true]\n"))

	findings, err := testChecker(t, root, nil).check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings,
		"enabled/config/trpc_go.yaml: plugins.auth.validation 开了校验失败日志",
		"logfile/config/trpc_go.yaml: plugins.auth.validation 开了校验失败日志")
}

const fullConfig = `server:
  filter: [recovery, tracectx, validation, prometheus]
` + loopbackService + `client:
  filter: [validation]
plugins:
  metrics:
    prometheus:
      ip: 127.0.0.1
  auth:
    validation:
      enable_error_log: false
  log:
    default:
      - writer: file
`

// 注册按入口的依赖闭包判断：只引官方 recovery 不算注册了 recovery（要 trpcrecovery）；
// 像 logcenter 那样不经 logship、自己引入 tracecontext 的入口照样合格，不需要豁免。
func TestCheckRegistrationFollowsDependencyClosure(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, "officialrecovery", fullConfig)
	writeConfig(t, root, "logcenter", "server:\n  filter: [recovery, tracectx, prometheus]\n"+loopbackService)
	writeConfig(t, root, "missingvalidation", fullConfig)

	officialRecovery := registeredEverything()
	delete(officialRecovery, modulePath+"/packages/healthz/trpcrecovery")
	officialRecovery["trpc.group/trpc-go/trpc-filter/recovery"] = true
	missingValidation := registeredEverything()
	delete(missingValidation, validationPackage)
	closures := map[string]map[string]bool{
		"officialrecovery": officialRecovery,
		"logcenter": {
			modulePath + "/packages/healthz/trpcrecovery": true,
			modulePath + "/packages/tracecontext":         true,
			prometheusPackage:                             true,
		},
		"missingvalidation": missingValidation,
	}

	findings, err := testChecker(t, root, closures).check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings,
		`missingvalidation/config/trpc_go.yaml: 配了服务端过滤器 "validation"，但入口 missingvalidation/cmd/server 的依赖闭包里没有注册它的包 `+validationPackage,
		`missingvalidation/config/trpc_go.yaml: 配了客户端过滤器 "validation"`,
		`missingvalidation/config/trpc_go.yaml: 配了插件 plugins.auth.validation`,
		`officialrecovery/config/trpc_go.yaml: 配了服务端过滤器 "recovery"，但入口 officialrecovery/cmd/server 的依赖闭包里没有注册它的包 `+modulePath+"/packages/healthz/trpcrecovery")
}

// 不在登记表里的过滤器、插件层级和日志输出直接报出来；只注册了服务端的过滤器不能写进客户端列表。
func TestCheckRejectsUnregisteredNames(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, "names", `server:
  filter: [recovery, tracectx]
`+loopbackService+`client:
  service:
    - name: trpc.test.Backend
      filter: [baggage, tracectx]
plugins:
  prometheus:
    port: 12900
  log:
    default:
      - writer: cls
`)

	findings, err := testChecker(t, root, nil).check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings,
		`客户端过滤器 "baggage" 不在 filterPackages 登记表里`,
		`过滤器 "tracectx" 只注册了服务端`,
		`plugins.log.default 的输出 "cls" 不在 writerPackages 登记表里`,
		`插件 plugins.prometheus.port 不在 pluginPackages 登记表里`)
}

// 配置到入口的对照表漏登与残留都要报出来，否则新配置的注册检查会悄悄跳过。
func TestCheckMainsTableMatchesConfigs(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, "listed", "server:\n"+loopbackService)
	writeConfig(t, root, "unlisted", "server:\n"+loopbackService)
	c := testChecker(t, root, nil)
	delete(c.mains, "unlisted/config/trpc_go.yaml")
	c.mains["removed/config/trpc_go.yaml"] = "removed/cmd/server"

	findings, err := c.check(root)
	if err != nil {
		t.Fatal(err)
	}
	requireFindings(t, findings,
		"unlisted/config/trpc_go.yaml: configMains 里没有登记哪个组件入口加载这份配置",
		"configMains 登记的配置 removed/config/trpc_go.yaml 已经不存在")
}

// goListDeps 用真实的 go list：闭包里有入口自己、直接引入的包和间接引入的包。
func TestGoListDepsReturnsTransitiveImports(t *testing.T) {
	closures, err := goListDeps(filepath.Join("..", ".."), []string{"cmd/trpcconfigcheck"})
	if err != nil {
		t.Fatal(err)
	}
	closure := closures["cmd/trpcconfigcheck"]
	for _, pkg := range []string{
		modulePath + "/packages/healthz/cmd/trpcconfigcheck",
		modulePath + "/packages/tracecontext",
		trpcLogPackage,
	} {
		if !closure[pkg] {
			t.Fatalf("依赖闭包里应有 %s", pkg)
		}
	}
}
