package main

import (
	"flag"
	_ "github.com/mooyang-code/moox/packages/healthz/trpcrecovery"
	// 装配 moox 日志输出：Info 及以上的日志发往日志中心。
	_ "github.com/mooyang-code/moox/packages/logship"
	_ "github.com/mooyang-code/moox/packages/spacecontext"
	_ "trpc.group/trpc-go/trpc-filter/recovery"
	_ "trpc.group/trpc-go/trpc-filter/validation"
	_ "trpc.group/trpc-go/trpc-metrics-prometheus"

	"github.com/mooyang-code/moox/modules/trade/internal/bootstrap"
	"github.com/mooyang-code/moox/packages/healthz/trpclog"
	"trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
)

func main() {
	// 业务配置的位置；要在 trpc.NewServer 解析命令行之前定义。
	configPath := flag.String("config", "config/app.yaml", "trade 业务配置")
	ctx := trpc.BackgroundContext()
	s := trpc.NewServer()
	trpclog.InstallServiceName("trade")

	server, err := bootstrap.Initialize(ctx, s, *configPath)
	if err != nil {
		log.Fatalf("moox-trade 初始化失败: %v", err)
	}

	log.Info("启动 moox-trade TradeConsoleService...")
	if err := server.Serve(); err != nil {
		log.Fatalf("moox-trade 服务器出错: %v", err)
	}
}
