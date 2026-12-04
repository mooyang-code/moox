package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/config"
	"github.com/mooyang-code/moox/modules/monitor/internal/hostmetrics"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	"github.com/mooyang-code/moox/packages/timerjob"
	"trpc.group/trpc-go/trpc-database/timer"
	"trpc.group/trpc-go/trpc-go/server"
)

const monitorDataCleanupTimerService = "trpc.moox.monitor.data_cleanup.timer"

// 重要日志按日志时间保留 30 天，并且最多保留这么多行（这张表已没有写入方，随查询端一起删除）。
const (
	logRecordRetention = 30 * 24 * time.Hour
	logRecordMaxRows   = 200000
)

type monitorDataCleanupOps struct {
	// retention 是告警事件的保留期（scheduler.alert_event_retention_days）。
	retention    time.Duration
	now          func() time.Time
	deleteAlerts func(context.Context, time.Time) error
	pruneDedupe  func(context.Context, time.Time) error
	pruneSeries  func(context.Context, time.Time) error
	// pruneArrivals 按 monmetrics.BarArrivalRetention 清理数据链路逐根到达记录（按到达时间）。
	pruneArrivals func(context.Context, time.Time) error
	// pruneLogs 清理重要日志：超过保留期的，以及超出行数上限的最旧记录。
	pruneLogs func(context.Context, time.Time) error
	// pruneHostSamples 按 hostmetrics.SampleRetention 清理主机快照历史（按采样时间）。
	pruneHostSamples func(context.Context, time.Time) error
}

func runMonitorDataCleanup(ctx context.Context, ops monitorDataCleanupOps) error {
	now := time.Now().UTC()
	if ops.now != nil {
		now = ops.now().UTC()
	}
	cutoff := now.Add(-ops.retention)
	var errs []error
	if ops.deleteAlerts != nil {
		if err := ops.deleteAlerts(ctx, cutoff); err != nil {
			errs = append(errs, fmt.Errorf("delete monitor alert events: %w", err))
		}
	}
	if ops.pruneDedupe != nil {
		if err := ops.pruneDedupe(ctx, now); err != nil {
			errs = append(errs, fmt.Errorf("prune metric message dedupe: %w", err))
		}
	}
	if ops.pruneSeries != nil {
		if err := ops.pruneSeries(ctx, now); err != nil {
			errs = append(errs, fmt.Errorf("prune retired metric series: %w", err))
		}
	}
	if ops.pruneArrivals != nil {
		if err := ops.pruneArrivals(ctx, now.Add(-monmetrics.BarArrivalRetention)); err != nil {
			errs = append(errs, fmt.Errorf("prune bar arrivals: %w", err))
		}
	}
	if ops.pruneLogs != nil {
		if err := ops.pruneLogs(ctx, now); err != nil {
			errs = append(errs, fmt.Errorf("prune log records: %w", err))
		}
	}
	if ops.pruneHostSamples != nil {
		if err := ops.pruneHostSamples(ctx, now.Add(-hostmetrics.SampleRetention)); err != nil {
			errs = append(errs, fmt.Errorf("清理主机快照历史: %w", err))
		}
	}
	return errors.Join(errs...)
}

func registerMonitorDataCleanupTimer(s *server.Server, cfg *config.Config, runtime *Runtime) error {
	if s == nil {
		return fmt.Errorf("monitor data cleanup timer requires a tRPC server")
	}
	service := s.Service(monitorDataCleanupTimerService)
	if service == nil {
		return fmt.Errorf("monitor data cleanup timer service %q is not configured", monitorDataCleanupTimerService)
	}
	ops := buildMonitorDataCleanupOps(cfg, runtime)
	job, err := timerjob.New("monitor_data_cleanup", 2*time.Minute, func(ctx context.Context) error {
		return runMonitorDataCleanup(ctx, ops)
	})
	if err != nil {
		return err
	}
	timer.RegisterHandlerService(service, timerjob.KeepRunning("monitor_data_cleanup", job.Handle))
	return nil
}

// buildMonitorDataCleanupOps 按运行时里已有的存储接上各项清理。
func buildMonitorDataCleanupOps(cfg *config.Config, runtime *Runtime) monitorDataCleanupOps {
	ops := monitorDataCleanupOps{
		now: func() time.Time { return time.Now().UTC() },
	}
	if cfg != nil {
		ops.retention = time.Duration(cfg.Scheduler.AlertEventRetentionDays) * 24 * time.Hour
	}
	if runtime != nil && runtime.Store != nil && runtime.Repositories != nil && ops.retention > 0 {
		ops.deleteAlerts = func(ctx context.Context, cutoff time.Time) error {
			_, err := runtime.Repositories.Alerts.DeleteEventsOlderThan(ctx, cutoff)
			return err
		}
	}
	if runtime != nil && runtime.Repositories != nil && runtime.Repositories.Logs != nil {
		ops.pruneLogs = func(ctx context.Context, now time.Time) error {
			_, err := runtime.Repositories.Logs.Prune(ctx, now.Add(-logRecordRetention), logRecordMaxRows)
			return err
		}
	}
	if runtime != nil && runtime.HostSamples != nil {
		ops.pruneHostSamples = func(ctx context.Context, cutoff time.Time) error {
			_, err := runtime.HostSamples.DeleteBefore(ctx, cutoff)
			return err
		}
	}
	if runtime != nil && runtime.MetricStores != nil && runtime.MetricStores.Messages != nil {
		ops.pruneDedupe = func(ctx context.Context, now time.Time) error {
			_, err := runtime.MetricStores.Messages.PruneDedupe(ctx, now)
			return err
		}
		ops.pruneSeries = func(ctx context.Context, now time.Time) error {
			var registered []monmetrics.ReporterDeployment
			if runtime.Repositories != nil && runtime.Repositories.Topology != nil {
				snapshot, err := runtime.Repositories.Topology.Snapshot(ctx)
				if err != nil {
					return err
				}
				if snapshot != nil {
					registered = make([]monmetrics.ReporterDeployment, 0, len(snapshot.Deployments))
					for _, deployment := range snapshot.Deployments {
						registered = append(registered, monmetrics.ReporterDeployment{NodeID: deployment.HostID, ServiceName: deployment.ComponentID})
					}
				}
			}
			_, err := runtime.MetricStores.Messages.PruneRetiredSeries(ctx, now, registered)
			return err
		}
		ops.pruneArrivals = func(ctx context.Context, cutoff time.Time) error {
			_, err := runtime.MetricStores.Messages.PruneBarArrivals(ctx, cutoff)
			return err
		}
	}
	return ops
}
