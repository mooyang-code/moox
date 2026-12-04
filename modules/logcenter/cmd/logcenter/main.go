// moox-logcenter 是日志中心：收各组件上报的日志写进本地存储，给管理台与 moox-cli 检索。
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/mooyang-code/moox/modules/logcenter/internal/bootstrap"
	_ "github.com/mooyang-code/moox/packages/healthz/trpcrecovery"
	"github.com/mooyang-code/moox/packages/report/logsink"
	// logcenter 不引入 logship，自己注册服务端过滤器 tracectx（trpc_go.yaml 列着它）。
	_ "github.com/mooyang-code/moox/packages/tracecontext"
	_ "trpc.group/trpc-go/trpc-filter/recovery"
	trpc "trpc.group/trpc-go/trpc-go"
	_ "trpc.group/trpc-go/trpc-metrics-prometheus"
)

// 构建时由 scripts/build/build.sh 注入。
var Version = "dev"
var BuildTime, GitCommit string

// memoryLimit 是进程内存软上限（设计 6.1）：仓库里没有按组件设 GOMEMLIMIT 的机制，写在代码里。
const memoryLimit = 512 << 20

func init() {
	// 接管默认日志的装配，加上 logsink 的输出；logcenter 不引入 logship，自己的日志经它直接写本地存储，不走网络。
	logsink.InstallDefaultFactory()
}

func main() {
	path := flag.String("config", "config/app.yaml", "日志中心业务配置")
	framework := flag.String("conf", "config/trpc_go.yaml", "tRPC 框架配置")
	flag.Parse()
	trpc.ServerConfigPath = *framework
	debug.SetMemoryLimit(memoryLimit)
	cfg, err := bootstrap.LoadConfig(*path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "logcenter: %v\n", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(trpc.BackgroundContext(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := bootstrap.Run(ctx, cfg, bootstrap.BuildInfo{Version: Version, GitCommit: GitCommit}); err != nil {
		fmt.Fprintf(os.Stderr, "logcenter: %v\n", err)
		stop()
		os.Exit(1)
	}
}
