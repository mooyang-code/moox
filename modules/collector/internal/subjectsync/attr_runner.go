package subjectsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/robfig/cron"
	"trpc.group/trpc-go/trpc-go/log"
)

type AttributeStore interface {
	UpdateSubjectAttributes(context.Context, string, []*pb.SubjectAttributes) (int, int, error)
}

type AttributeRunner struct {
	Store        AttributeStore
	Listers      Listers
	Jobs         []AttributeJob
	FetchTimeout time.Duration
	Now          func() time.Time
	Metrics      *Metrics
}

// Current 返回调度判断使用的当前时间。
func (r *AttributeRunner) Current() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *AttributeRunner) RunOnce(ctx context.Context) error {
	return r.RunOnceAt(ctx, r.Current())
}

// RunOnceAt 以给定的触发时间判断任务是否到期。定时回调应在等待共享同步锁之前固定触发时间，
// 否则锁被手动同步占用跨过计划分钟时，获得锁后再取时间会让当次任务落在窗口之外被跳过。
func (r *AttributeRunner) RunOnceAt(ctx context.Context, now time.Time) error {
	now = now.UTC()
	var failures error
	for _, job := range r.Jobs {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		due, err := attributeDue(job, now)
		if err != nil {
			log.ErrorContextf(ctx, "%v", err)
			failures = errors.Join(failures, err)
			continue
		}
		if !due {
			continue
		}
		failures = errors.Join(failures, r.runJob(ctx, job))
	}
	return failures
}

// attributeDue 报告任务在触发时刻 now 是否到期。相邻两次触发的窗口（now − 1 分钟, now] 不重叠；按任务自己的时区算，与进程启动多久无关。
func attributeDue(job AttributeJob, now time.Time) (bool, error) {
	schedule, err := cron.ParseStandard(job.Cron)
	if err != nil {
		return false, fmt.Errorf("属性任务 %s 的 cron 无效：%w", job.SpaceID, err)
	}
	loc, err := time.LoadLocation(job.Timezone)
	if err != nil {
		return false, fmt.Errorf("属性任务 %s 的时区无效：%w", job.SpaceID, err)
	}
	next := schedule.Next(now.Add(-time.Minute).In(loc))
	if next.IsZero() {
		return false, fmt.Errorf("属性任务 %s 的 cron 没有任何触发时间", job.SpaceID)
	}
	return !next.After(now), nil
}

// AnyDueAt 报告触发时刻有没有任务要处理（到期，或配置有错要报出来）。
func (r *AttributeRunner) AnyDueAt(now time.Time) bool {
	for _, job := range r.Jobs {
		if due, err := attributeDue(job, now.UTC()); due || err != nil {
			return true
		}
	}
	return false
}

func (r *AttributeRunner) runJob(ctx context.Context, job AttributeJob) error {
	// 标的规则给出没写品种时的默认品种，以及写入的标的属性；快照新建标的与这里更新已有标的用同一套规则，写出的键一致。
	rules, err := markets.RulesFor(job.SpaceID)
	if err != nil {
		return fmt.Errorf("attribute job %s: %w", job.SpaceID, err)
	}
	instrumentType := job.InstrumentType
	if instrumentType == "" {
		instrumentType = string(rules.DefaultInstrumentType(""))
	}
	timeout := r.FetchTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	instruments, err := FetchSnapshot(fetchCtx, r.Listers, job.SpaceID, job.Sources, instrumentType)
	if err != nil {
		log.WarnContextf(ctx, "attribute job %s failed: %v", job.SpaceID, err)
		if r.Metrics != nil {
			r.Metrics.observeAttributeFailure(job.SpaceID)
		}
		return err
	}
	items := make([]*pb.SubjectAttributes, 0, len(instruments))
	for _, instrument := range instruments {
		items = append(items, &pb.SubjectAttributes{SubjectId: instrument.SubjectID, Name: instrument.Name, Attributes: rules.SubjectAttributes(instrument)})
	}
	if _, _, err := r.Store.UpdateSubjectAttributes(ctx, job.SpaceID, items); err != nil {
		log.WarnContextf(ctx, "update subject attributes %s failed: %v", job.SpaceID, err)
		if r.Metrics != nil {
			r.Metrics.observeAttributeFailure(job.SpaceID)
		}
		return fmt.Errorf("update subject attributes %s: %w", job.SpaceID, err)
	}
	return nil
}

// SyncAttributes refreshes the matching attribute jobs right now, ignoring
// their cron windows. An empty filter space matches every job.
func (r *AttributeRunner) SyncAttributes(ctx context.Context, filter Filter) []AttributeResult {
	var results []AttributeResult
	for _, job := range r.Jobs {
		if filter.SpaceID != "" && filter.SpaceID != job.SpaceID {
			continue
		}
		result := AttributeResult{SpaceID: job.SpaceID, Status: StatusSuccess}
		if err := ctx.Err(); err != nil {
			result.Status, result.Message = StatusFailed, err.Error()
		} else if err := r.runJob(ctx, job); err != nil {
			result.Status, result.Message = StatusFailed, err.Error()
		}
		results = append(results, result)
	}
	return results
}
