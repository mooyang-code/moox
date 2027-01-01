package bootstrap

import (
	"context"
	"errors"

	"trpc.group/trpc-go/trpc-database/timer"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/server"

	"github.com/mooyang-code/moox/packages/report"
	"github.com/mooyang-code/moox/packages/timerjob"
)

const metricsTimerService = "trpc.moox.strategy.metrics.timer"

// registerMetricsReporter 每个定时周期先刷新实例的期望数据集清单，再把指标快照发给 Monitor。
// 返回的处理器在健康检查与生命周期建好之后接上就绪判断与生命周期（见 Initialize）。
func registerMetricsReporter(s *server.Server, observer *instanceObserver) (*report.Handler, error) {
	if s == nil {
		return nil, errors.New("策略指标上报需要 tRPC 服务")
	}
	service := s.Service(metricsTimerService)
	if service == nil {
		return nil, errors.New("策略指标定时服务 " + metricsTimerService + " 未配置")
	}
	handler, err := report.NewHandler(report.DefaultConfig("strategy", "strategy"))
	if err != nil {
		return nil, err
	}
	// 策略结果的输出水位在每期运行完成时前进：立刻补报，Monitor 约 1 秒内看到，不等 30 秒定时上报。
	handler.FlushOnOutputAdvance()
	timer.RegisterHandlerService(service, timerjob.KeepRunning("strategy_metrics", func(ctx context.Context) error {
		if observer != nil {
			if err := observer.refresh(ctx); err != nil {
				log.WarnContextf(ctx, "策略实例的期望数据集未刷新：%v", err)
			}
		}
		return handler.Handle(ctx)
	}))
	return handler, nil
}
