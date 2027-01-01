package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/mooyang-code/moox/modules/eventbus/internal/bootstrap"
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
	if len(os.Args) > 1 && os.Args[1] == "migrate-format" {
		if err := runMigrateFormat(os.Args[2:], os.Stdout); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "EventBus 格式迁移失败：%v\n", err)
			os.Exit(1)
		}
		return
	}
	// 业务配置的位置；要在 trpc.NewServer 解析命令行之前定义。
	configPath := flag.String("config", "config/app.yaml", "eventbus 业务配置")
	ctx := trpc.BackgroundContext()
	s := trpc.NewServer()
	server, err := bootstrap.Initialize(ctx, s, *configPath)
	if err != nil {
		// Fatalf 写完会先把日志队列发完再退出。EventBus 自己起不来时这一条发不到 Monitor，只在本机文件里。
		log.Fatalf("eventbus bootstrap failed: %v", err)
	}
	if err := server.Serve(); err != nil {
		// Fatalf 写完会先把日志队列发完再退出。EventBus 自己起不来时这一条发不到 Monitor，只在本机文件里。
		log.Fatalf("eventbus server failed: %v", err)
	}
}
