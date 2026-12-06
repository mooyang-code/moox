package rpc

import (
	"context"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/healthview"
	"github.com/mooyang-code/moox/modules/monitor/internal/hostmetrics"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/mooyang-code/moox/packages/notification"
)

// Options contains only dependencies required by the public Monitor RPCs.
// Checks, raw metric catalogs, webhook CRUD and custom rule engines are
// intentionally absent: those are internal implementation details now.
type Options struct {
	// StartedAt 是 Monitor 进程的启动时间，随 SyncHostAgent 下发：各主机采集器按它的变化发现 Monitor 反复重启。
	StartedAt  time.Time
	HostStore  *hostmetrics.Store
	HealthView *healthview.Builder
	// Lifecycle 返回 Monitor 的生命周期控制器（健康检查注册时才创建，之前为 nil）：告警屏蔽复用它的暂停。
	Lifecycle func() *lifecycle.Controller
	// EvaluationStale 返回检查评估停滞的原因（最近 3 分钟没有一次完整成功的评估），正常时为空；为 nil 时不判断。
	// 停滞时 SyncHostAgent 返回失败，由各主机 HostAgent 的“连续 3 次同步失败”直推告警。
	EvaluationStale func() string
	// HostReports 处理 HostAgent 随 SyncHostAgent 带来的主机快照；为 nil 时丢弃快照。
	HostReports func(context.Context, *monitorpb.HostReport) error
	// MetricReports 处理各组件经 ReportMetrics 送来的指标上报，不合法的上报返回包着 ErrInvalidReport 的错误；为 nil 时丢弃上报。
	MetricReports func(context.Context, *metricspb.MetricReport) error
	// DigestSenderFactory 构造日报渠道发送器；为空时默认使用 notification.NewSender（单测可注入桩发送器）。
	DigestSenderFactory func(notification.ChannelConfig) (notification.Sender, error)
}

type Service struct {
	alerts              *store.AlertRepository
	notifications       *store.NotificationRepository
	startedAt           time.Time
	hostStore           *hostmetrics.Store
	healthView          *healthview.Builder
	lifecycle           func() *lifecycle.Controller
	evalStale           func() string
	hostReports         func(context.Context, *monitorpb.HostReport) error
	metricReports       func(context.Context, *metricspb.MetricReport) error
	digestSenderFactory func(notification.ChannelConfig) (notification.Sender, error)
}

func New(repos *store.Repositories, opts Options) *Service {
	if repos == nil {
		repos = store.NewRepositories(nil)
	}
	return &Service{
		alerts:              repos.Alerts,
		notifications:       repos.Notifications,
		startedAt:           opts.StartedAt,
		hostStore:           opts.HostStore,
		healthView:          opts.HealthView,
		lifecycle:           opts.Lifecycle,
		evalStale:           opts.EvaluationStale,
		hostReports:         opts.HostReports,
		metricReports:       opts.MetricReports,
		digestSenderFactory: opts.DigestSenderFactory,
	}
}
