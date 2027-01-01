package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/mooyang-code/moox/modules/strategy/internal/bootstrap"
	_ "github.com/mooyang-code/moox/packages/healthz/trpcrecovery"

	// 装配 moox 日志输出：Info 及以上的日志发往日志中心。
	_ "trpc.group/trpc-go/trpc-filter/recovery"
	_ "trpc.group/trpc-go/trpc-filter/validation"
	"trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
	_ "trpc.group/trpc-go/trpc-metrics-prometheus"

	_ "github.com/mooyang-code/moox/packages/logship"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-db" {
		if err := runMigrateDB(os.Args[2:], os.Stdout); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "策略库迁移失败：%v\n", err)
			os.Exit(1)
		}
		return
	}
	// 业务配置的位置；要在 trpc.NewServer 解析命令行之前定义。
	configPath := flag.String("config", "config/app.yaml", "strategy 业务配置")
	ctx := trpc.BackgroundContext()
	s := trpc.NewServer()
	cfg, err := bootstrap.Load(*configPath)
	if err != nil {
		log.Fatalf("加载策略配置失败：%v", err)
	}
	server, closeFn, err := bootstrap.Initialize(ctx, s, cfg)
	if err != nil {
		log.Fatalf("初始化策略模块失败：%v", err)
	}
	defer closeFn()
	if err := server.Serve(); err != nil {
		log.Fatalf("策略服务运行失败：%v", err)
	}
}
