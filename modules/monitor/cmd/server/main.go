package main

import (
	"flag"

	"github.com/mooyang-code/moox/modules/monitor/internal/bootstrap"
	"github.com/mooyang-code/moox/packages/healthz/trpclog"
	_ "github.com/mooyang-code/moox/packages/healthz/trpcrecovery"
	// 装配 moox 日志输出：Info 及以上的日志发往日志中心。
	_ "github.com/mooyang-code/moox/packages/logship"
	_ "trpc.group/trpc-go/trpc-filter/recovery"
	_ "trpc.group/trpc-go/trpc-filter/validation"
	"trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
	_ "trpc.group/trpc-go/trpc-metrics-prometheus"
)

func main() {
	// 业务配置的位置；要在 trpc.NewServer 解析命令行之前定义。
	configPath := flag.String("config", "config/app.yaml", "monitor 业务配置")
	ctx := trpc.BackgroundContext()
	s := trpc.NewServer()
	trpclog.InstallServiceName("monitor")
	server, err := bootstrap.Initialize(ctx, s, *configPath)
	if err != nil {
		// Fatalf 写完会先把日志发出去再退出；Errorf 之后直接退出的话，这最后一条来不及送到 Monitor。
		log.Fatalf("monitor bootstrap failed: %v", err)
	}
	if err := server.Serve(); err != nil {
		// Fatalf 写完会先把日志发出去再退出；Errorf 之后直接退出的话，这最后一条来不及送到 Monitor。
		log.Fatalf("monitor server failed: %v", err)
	}
}
