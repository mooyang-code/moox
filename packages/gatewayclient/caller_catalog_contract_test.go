package gatewayclient

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/stretchr/testify/require"
)

type internalGatewayCall struct {
	caller  string
	service string
	method  string
	source  string
}

type gatewayCallSiteSpec struct {
	// caller 为空时由 custom 提取器按方法精确分配（例如多组件共用的 storageio 适配器）。
	caller string
	// wrapperFunc 声明文件内部转发给 gateway.Invoke / Forward 的包装函数名及其参数下标。
	wrapperFunc   string
	servicePrefix string
	serviceFixed  string
	serviceArgIdx int // <0 表示使用 serviceFixed
	methodArgIdx  int
	// methodCallers 用于同一文件被多个内部组件共用且各自调用不同子集时，按方法名映射调用方组件列表。
	methodCallers map[string][]string
}

// TestInternalGatewayCallersAreAllowedInCatalog 静态枚举全仓所有经 gatewayclient 发起 RPC 调用的代码点，
// 对照 packages/servicecatalog/catalog.yaml 双向核对：每一条 (caller, service, method) 都已放行（防漏登记在运行时被拒），
// 目录里写给内部组件与外部身份的 callers 都能在代码里找到对应调用（防多余权限）。
func TestInternalGatewayCallersAreAllowedInCatalog(t *testing.T) {
	catalog, err := servicecatalog.LoadEmbedded()
	require.NoError(t, err)

	repoRoot, err := filepath.Abs("../..")
	require.NoError(t, err)

	// 1. 完整性守卫：扫描全仓所有非测试、非生成 Go 文件，确保没有遗漏任何使用 gatewayclient 发起 Invoke/Forward 的内部调用点。
	ignoredCallFiles := map[string]bool{
		// gatewayclient 自身实现
		"packages/gatewayclient/client.go": true,
		"packages/gatewayclient/trpc.go":   true,
		// 仅由 moox-cli（Tunnel 模式）使用，cli 自身已有 rpc_specs_test.go 校验
		"packages/lifecycle/rpc.go": true,
		// 控制台 HTTP 代理，已在入口通过 Catalog.ConsoleService 动态校验 console 权限
		"modules/admin/internal/console/console.go": true,
		// 主机网关自身转发与控制面客户端
		"modules/hostgateway/cmd/e2e-helper/main.go":        true,
		"modules/hostgateway/internal/controlplane/trpc.go": true,
		"modules/hostgateway/internal/router/external.go":   true,
		"modules/hostgateway/internal/router/service.go":    true,
		"modules/hostgateway/internal/router/upstream.go":   true,
		"modules/hostgateway/internal/testrpc/rpc.go":       true,
		// SCF 云函数调用器（非 gatewayclient.Invoker）
		"modules/collector/internal/fetchplan/plan_cloud.go": true,
		"modules/collector/internal/klinecheck/backfill.go":  true,
	}

	// logship 由全部常驻组件空白引入（scripts/check/check-logship.sh 检查），调用方随所在组件变化：
	// 除 logcenter 外的全部组件（logcenter 自己的日志直接写本地存储，不引入 logship）。
	var logshipCallers []string
	for _, component := range catalog.Components {
		if component.ID != "logcenter" {
			logshipCallers = append(logshipCallers, component.ID)
		}
	}

	// packages/report 是各组件的指标上报，调用方随所在组件变化：除 host-agent（主机快照走 SyncHostAgent）、
	// 因子引擎与归档 worker（由管理端代报）外的全部组件；logcenter 不引入 logship，自己建网关客户端交给它。
	var reportCallers []string
	for _, component := range catalog.Components {
		if !slices.Contains([]string{"host-agent", "factor-engine", "archive-worker"}, component.ID) {
			reportCallers = append(reportCallers, component.ID)
		}
	}

	// 每个内部调用文件的提取规则：文件内直接调 gateway.Invoke / Forward 或经本地辅助函数调 Invoke / Forward。
	specs := map[string]gatewayCallSiteSpec{
		"packages/logship/logship.go": {
			methodCallers: map[string][]string{"Ingest": logshipCallers},
		},
		"packages/report/handler.go": {
			methodCallers: map[string][]string{"ReportMetrics": reportCallers},
		},
		"modules/archive/internal/bootstrap/datasets.go": {
			caller: "archive-mgr",
		},
		"modules/archive/internal/worker/manager/manager.go": {
			caller:        "archive-worker",
			wrapperFunc:   "call",
			serviceFixed:  "trpc.moox.archive.ArchiveWorker",
			serviceArgIdx: -1,
			methodArgIdx:  2,
		},
		"modules/archive/internal/worker/source/source.go": {
			caller: "archive-worker",
		},
		"modules/collector/internal/cloud/credential.go": {
			caller: "collector",
		},
		"modules/collector/internal/fetchplan/local_executor_client.go": {
			caller: "collector",
		},
		"modules/collector/internal/httpclient/egress_transport.go": {
			caller: "collector",
		},
		// 云函数以外部身份 scf-collector 调日志中心的 Ingest。
		"modules/collector/internal/serverless/market_data/runlog.go": {
			caller: "scf-collector",
		},
		"modules/collector/internal/storageio/gateway.go": {
			// collector 主进程做计划、标签同步与 K 线合成（合成是目标数据集唯一的写入方，所以也上报、读取完成标记），不直采行情；
			// 直采走 marketfetch.NewMarketStorage -> marketstorage.storageWriter：collector-stream 在本机执行，
			// 云函数以外部身份 scf-collector 执行，都调 PrimaryStore.{UpsertFields, CommitTimeSeriesBatch}
			// 以及股票行标的名称查询 Metadata.ListSubjects。
			wrapperFunc:   "invoke",
			serviceArgIdx: 2,
			methodArgIdx:  3,
			methodCallers: map[string][]string{
				"ListSpaces":                   {"collector"},
				"GetTag":                       {"collector"},
				"GetDataset":                   {"collector"},
				"UpsertDataset":                {"collector"},
				"DeleteDataset":                {"collector"},
				"UpsertDatasetColumn":          {"collector"},
				"ResolveSubjects":              {"collector"},
				"ListDatasetColumns":           {"collector"},
				"ListTags":                     {"collector"},
				"ApplyTagSnapshot":             {"collector"},
				"UpdateSubjectAttributes":      {"collector"},
				"ListTagMembers":               {"collector"},
				"SetTagMemberTradingStatus":    {"collector"},
				"ListSubjects":                 {"collector-stream", "scf-collector"},
				"RegisterSeriesSnapshot":       {"collector"},
				"CountTimeSeriesRows":          {"collector"},
				"ReadTimeSeriesRows":           {"collector"},
				"CommitTimeSeriesBatch":        {"collector-stream", "scf-collector"},
				"UpsertFields":                 {"collector", "collector-stream", "scf-collector"},
				"ReadRows":                     {"collector"},
				"ReportDatasetPeriodCompleted": {"collector"},
				"GetDatasetPeriodCompleted":    {"collector"},
				"GetViewState":                 {"collector"},
			},
		},
		"modules/collector/internal/strategyrpc/client.go": {
			caller:        "collector",
			wrapperFunc:   "invoke",
			serviceFixed:  "trpc.moox.strategy.StrategyMgr",
			serviceArgIdx: -1,
			methodArgIdx:  2,
		},
		"modules/collector/internal/stream/planclient.go": {
			caller:        "collector-stream",
			wrapperFunc:   "call",
			serviceFixed:  "trpc.moox.collector.StreamCollector",
			serviceArgIdx: -1,
			methodArgIdx:  1,
		},
		"modules/collector/internal/tradingstatus/delist/secretkey.go": {
			caller: "collector",
		},
		"modules/factor/internal/bootstrap/history_seeds.go": {
			caller: "factor-mgr",
		},
		"modules/factor/internal/engine/managerclient.go": {
			caller:        "factor-engine",
			wrapperFunc:   "call",
			serviceFixed:  "trpc.moox.factor.FactorEngine",
			serviceArgIdx: -1,
			methodArgIdx:  1,
		},
		"modules/factor/internal/storageio/gateway.go": {
			// factor-mgr 负责结果数据集元数据维护与试算读取（试算不写结果）；factor-engine 负责源数据读取、变更日志跟随、结果写入与周期完成标记。
			wrapperFunc:   "invokeStorage",
			servicePrefix: "trpc.moox.storage.",
			serviceArgIdx: 2,
			methodArgIdx:  3,
			methodCallers: map[string][]string{
				"ReadTimeSeriesRows":           {"factor-mgr", "factor-engine"},
				"ReadDatasetChanges":           {"factor-engine"},
				"UpsertFields":                 {"factor-engine"},
				"ReportDatasetPeriodCompleted": {"factor-engine"},
				"GetDatasetPeriodCompleted":    {"factor-engine"},
				"GetDataset":                   {"factor-mgr", "factor-engine"},
				"ListDatasetColumns":           {"factor-mgr", "factor-engine"},
				"UpsertDataset":                {"factor-mgr"},
				"UpsertDatasetColumn":          {"factor-mgr"},
				"DeleteDataset":                {"factor-mgr"},
				"ListDatasetSubjects":          {"factor-mgr", "factor-engine"},
			},
		},
		"modules/hostagent/cmd/server/main.go": {
			caller: "host-agent",
		},
		"modules/monitor/internal/deployment/source.go": {
			caller:        "monitor",
			wrapperFunc:   "invoke",
			serviceFixed:  "trpc.moox.ops.SysDeploy",
			serviceArgIdx: -1,
			methodArgIdx:  1,
		},
		"modules/monitor/internal/kline/collector_inventory_gateway.go": {
			caller: "monitor",
		},
		"modules/monitor/internal/storagegateway/client.go": {
			caller:        "monitor",
			wrapperFunc:   "invoke",
			servicePrefix: "trpc.moox.storage.",
			serviceArgIdx: 2,
			methodArgIdx:  3,
		},
		"modules/strategy/internal/seeding/seeding.go": {
			caller: "strategy",
		},
		"modules/strategy/internal/tradeowner/gateway.go": {
			caller:        "strategy",
			wrapperFunc:   "invoke",
			serviceFixed:  "trpc.moox.trade.TradeConsoleService",
			serviceArgIdx: -1,
			methodArgIdx:  1,
		},
		"modules/strategy/internal/upstream/gateway.go": {
			caller:        "strategy",
			wrapperFunc:   "invokeGateway",
			serviceArgIdx: 3,
			methodArgIdx:  4,
		},
		"modules/trade/internal/application/digest/client.go": {
			caller: "trade",
		},
		"modules/trade/internal/exchange/stockfeed/members.go": {
			caller: "trade",
		},
		"modules/trade/internal/secretclient/client.go": {
			caller:        "trade",
			wrapperFunc:   "post",
			serviceFixed:  "trpc.moox.ops.SecretMgr",
			serviceArgIdx: -1,
			methodArgIdx:  1,
		},
	}

	// 同包内调用 wrapperFunc 的额外文件（例如 engine/params.go 调用 managerclient.go 的 c.call，upstream/engine.go 调用 gateway.go 的 invokeGateway）。
	extraWrapperFiles := map[string]string{
		"modules/factor/internal/engine/params.go":     "modules/factor/internal/engine/managerclient.go",
		"modules/strategy/internal/upstream/engine.go": "modules/strategy/internal/upstream/gateway.go",
	}

	discoveredInvokeFiles := map[string]bool{}
	for _, root := range []string{"modules", "packages"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, root), func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == ".git" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
				strings.HasSuffix(path, ".trpc.go") || strings.HasSuffix(path, ".pb.go") {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			require.NoError(t, err)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "modules/cli/") {
				return nil
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, 0)
			require.NoError(t, err)
			if fileHasGatewayInvokeOrForward(file) {
				discoveredInvokeFiles[rel] = true
			}
			return nil
		})
		require.NoError(t, err)
	}

	for rel := range discoveredInvokeFiles {
		if ignoredCallFiles[rel] {
			continue
		}
		if _, ok := specs[rel]; !ok {
			t.Errorf("发现未纳入服务目录审计的内部 gatewayclient 调用文件：%s（请补充到 caller_catalog_contract_test.go 并核对 catalog.yaml 权限）", rel)
		}
	}
	for rel := range specs {
		require.True(t, discoveredInvokeFiles[rel], "审计规则中登记的文件 %s 不再包含 Invoke/Forward 调用，请清理或更新规则", rel)
	}

	// 2. 逐文件 AST 提取所有 (caller, service, method) 并校验 catalog.Allowed。
	var allCalls []internalGatewayCall
	filesBySpec := map[string][]string{}
	for rel := range specs {
		filesBySpec[rel] = []string{rel}
	}
	for extraRel, specRel := range extraWrapperFiles {
		filesBySpec[specRel] = append(filesBySpec[specRel], extraRel)
	}

	for specRel, spec := range specs {
		pkgDir := filepath.Dir(filepath.Join(repoRoot, specRel))
		pkgConsts := loadPackageStringConsts(t, pkgDir)
		var extracted []internalGatewayCall
		for _, rel := range filesBySpec[specRel] {
			calls := extractGatewayCalls(t, filepath.Join(repoRoot, rel), rel, spec, pkgConsts)
			extracted = append(extracted, calls...)
		}
		require.NotEmpty(t, extracted, "未能从 %s 提取到任何内部 RPC 调用，请检查提取规则", specRel)
		if spec.methodCallers != nil {
			seenMethods := map[string]bool{}
			for _, c := range extracted {
				seenMethods[c.method] = true
			}
			for m := range spec.methodCallers {
				require.True(t, seenMethods[m], "%s 的 methodCallers 包含未提取到的方法 %q", specRel, m)
			}
		}
		allCalls = append(allCalls, extracted...)
	}

	// 3. 核对全部调用方都至少提取出一条调用；外部身份按 PrincipalAllowed 判断。
	auditedCallers := []string{
		"archive-mgr", "archive-worker", "collector", "collector-stream",
		"factor-mgr", "factor-engine", "host-agent", "monitor", "strategy", "trade",
		"scf-collector",
	}
	seenCallers := map[string]int{}
	seenCalls := map[internalGatewayCall]bool{}
	for _, call := range allCalls {
		seenCallers[call.caller]++
		seenCalls[internalGatewayCall{caller: call.caller, service: call.service, method: call.method}] = true
		allowed := catalog.Allowed(call.caller, call.service, call.method)
		if catalog.ExternalIdentity(call.caller) {
			allowed = catalog.PrincipalAllowed(call.caller, call.service, call.method)
		}
		if !allowed {
			t.Errorf("调用未在 servicecatalog/catalog.yaml 中放行：caller=%q service=%q method=%q (at %s)",
				call.caller, call.service, call.method, call.source)
		}
	}
	for _, caller := range auditedCallers {
		require.Greater(t, seenCallers[caller], 0, "未枚举到调用方 %q 的任何 gatewayclient 调用", caller)
	}
	// 4. 反向核对：目录里写给上面这些调用方的 callers，代码里都要有对应调用。
	// 多组件共用的适配器按 methodCallers 手写分配，反向核对的精度以这张表为准。
	for _, component := range catalog.Components {
		for _, service := range component.Services {
			for _, method := range service.Methods {
				for _, caller := range method.Callers {
					if !slices.Contains(auditedCallers, caller) {
						continue
					}
					if !seenCalls[internalGatewayCall{caller: caller, service: service.Path, method: method.Name}] {
						t.Errorf("servicecatalog/catalog.yaml 给 %q 开了 %s/%s，但代码里没有这条调用，请删掉多余的 callers", caller, service.Path, method.Name)
					}
				}
			}
		}
	}
	// 全部常驻组件（含 host-gateway、host-agent）都在 LogCenter.Ingest 的调用方里，logcenter 自己不在（设计 5.6）。
	require.Contains(t, logshipCallers, "host-gateway")
	require.Contains(t, logshipCallers, "host-agent")
	for _, caller := range logshipCallers {
		require.True(t, catalog.Allowed(caller, "trpc.moox.logcenter.LogCenter", "Ingest"), "常驻组件 %q 不在 Ingest 的调用方里", caller)
	}
	require.False(t, catalog.Allowed("logcenter", "trpc.moox.logcenter.LogCenter", "Ingest"))
}

func fileHasGatewayInvokeOrForward(file *ast.File) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if (sel.Sel.Name == "Invoke" || sel.Sel.Name == "Forward") && len(call.Args) >= 5 {
			found = true
			return false
		}
		return true
	})
	return found
}

func loadPackageStringConsts(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	consts := map[string]string{}
	fset := token.NewFileSet()
	for _, path := range entries {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if val, ok := evalStringExpr(vs.Values[i], consts); ok {
						consts[name.Name] = val
					}
				}
			}
		}
	}
	return consts
}

func extractGatewayCalls(t *testing.T, absPath, relPath string, spec gatewayCallSiteSpec, consts map[string]string) []internalGatewayCall {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, absPath, nil, 0)
	require.NoError(t, err)

	var calls []internalGatewayCall
	record := func(pos token.Pos, service, method string) {
		var callers []string
		if spec.methodCallers != nil {
			var ok bool
			callers, ok = spec.methodCallers[method]
			require.True(t, ok, "%s:%d 提取到未分配调用方的方法 %s/%s，请更新 methodCallers", relPath, fset.Position(pos).Line, service, method)
		} else {
			callers = []string{spec.caller}
		}
		loc := relPath + ":" + strconv.Itoa(fset.Position(pos).Line)
		for _, caller := range callers {
			calls = append(calls, internalGatewayCall{caller: caller, service: service, method: method, source: loc})
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name := callName(call.Fun)
		if spec.wrapperFunc == "" {
			if (name == "Invoke" || name == "Forward") && len(call.Args) >= 5 {
				svc, okSvc := evalStringExpr(call.Args[1], consts)
				method, okMethod := evalStringExpr(call.Args[2], consts)
				require.True(t, okSvc && okMethod, "%s:%d 无法静态解析 Invoke/Forward 的 service 或 method", relPath, fset.Position(call.Pos()).Line)
				record(call.Pos(), svc, method)
			}
			return true
		}
		if name != spec.wrapperFunc {
			return true
		}
		require.Greater(t, len(call.Args), spec.methodArgIdx, "%s:%d 包装调用 %s 参数数量不足", relPath, fset.Position(call.Pos()).Line, name)
		method, okMethod := evalStringExpr(call.Args[spec.methodArgIdx], consts)
		require.True(t, okMethod, "%s:%d 无法静态解析 %s 的 method 参数", relPath, fset.Position(call.Pos()).Line, name)
		service := spec.serviceFixed
		if spec.serviceArgIdx >= 0 {
			require.Greater(t, len(call.Args), spec.serviceArgIdx, "%s:%d 包装调用 %s 缺少 service 参数", relPath, fset.Position(call.Pos()).Line, name)
			rawSvc, okSvc := evalStringExpr(call.Args[spec.serviceArgIdx], consts)
			require.True(t, okSvc, "%s:%d 无法静态解析 %s 的 service 参数", relPath, fset.Position(call.Pos()).Line, name)
			service = spec.servicePrefix + rawSvc
		}
		record(call.Pos(), service, method)
		return true
	})

	slices.SortFunc(calls, func(a, b internalGatewayCall) int {
		if a.caller != b.caller {
			return strings.Compare(a.caller, b.caller)
		}
		if a.service != b.service {
			return strings.Compare(a.service, b.service)
		}
		return strings.Compare(a.method, b.method)
	})
	return calls
}

func callName(fun ast.Expr) string {
	switch fn := fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	case *ast.IndexExpr:
		return callName(fn.X)
	case *ast.IndexListExpr:
		return callName(fn.X)
	default:
		return ""
	}
}

func evalStringExpr(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(e.Value)
		return v, err == nil
	case *ast.Ident:
		v, ok := consts[e.Name]
		return v, ok
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, okL := evalStringExpr(e.X, consts)
		right, okR := evalStringExpr(e.Y, consts)
		if !okL || !okR {
			return "", false
		}
		return left + right, true
	default:
		return "", false
	}
}
