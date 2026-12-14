package main

import (
	"flag"
	"os/signal"
	"syscall"

	"github.com/mooyang-code/moox/modules/hostgateway/internal/bootstrap"
	"github.com/mooyang-code/moox/modules/hostgateway/internal/config"
	// 装配 moox 日志输出：Info 及以上的日志发往日志中心。
	_ "github.com/mooyang-code/moox/packages/logship"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
)

var Version = "dev"
var BuildTime, GitCommit string

func main() {
	configPath := flag.String("config", "config/app.yaml", "gateway application configuration file")
	frameworkConfigPath := flag.String("conf", "config/trpc_go.yaml", "tRPC framework configuration file")
	flag.Parse()
	trpc.ServerConfigPath = *frameworkConfigPath
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load gateway configuration: %v", err)
	}
	ctx, stop := signal.NotifyContext(trpc.BackgroundContext(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := bootstrap.Run(ctx, cfg, Version); err != nil {
		log.Fatalf("run gateway: %v", err)
	}
}
