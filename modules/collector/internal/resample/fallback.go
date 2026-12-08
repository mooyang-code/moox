package resample

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"trpc.group/trpc-go/trpc-go/log"
)

// FallbackConfig 是兜底检查的参数。
type FallbackConfig struct {
	SpaceID string
	// LookbackBars 是检查最近多少根已收盘的目标 K 线。
	LookbackBars int
	// Grace 是收盘后给事件主路径留出的时间：只看收盘至少这么久的桶，减少与事件主路径的重复劳动，不是正确性的前提。
	// 还没有完成标记的桶另要等过迟到容忍（TargetLatenessSeconds）才由兜底检查合成并上报。
	Grace time.Duration
	// MaxBucketsPerTick 限制一次检查最多补多少个桶。
	MaxBucketsPerTick int
}

func (c FallbackConfig) withDefaults() FallbackConfig {
	if c.LookbackBars <= 0 {
		c.LookbackBars = 3
	}
	if c.Grace <= 0 {
		c.Grace = time.Minute
	}
	if c.MaxBucketsPerTick <= 0 {
		c.MaxBucketsPerTick = 200
	}
	return c
}

// Fallback 是兜底检查：每分钟检查每个已就绪合成任务最近 N 根已收盘的目标 K 线。已有完成标记的桶只补 Storage 里还缺行的标的
// （记为补写通知）；过了迟到容忍还没有标记的桶（源周期事件没来或没处理完）由它按源数据集当前的标的合成，
// 至少合成出 1 个标的时才写行并上报完成标记，0 行源数据可合成时跳过不上报。
// 模块全局暂停（SystemPaused）或空间处于手工暂停（PausedSpaces）时跳过检查。
// 它不保存任何状态，“该合成没合成”只看目标数据集里有没有行与有没有标记；事件主路径正常时它几乎什么都不用做。
type Fallback struct {
	Tasks  *store.TaskRepository
	Source subjectSource
	// Exclusions 是采集名单排除（store.SubjectExclusionRepository）：自建全集时扣掉，与实时采集计划同口径；为空表示没有排除。
	Exclusions exclusionSource
	// SystemPaused 报告模块是否处于全局暂停阶段（StagePaused）；为真时整轮跳过。为空表示不按系统暂停过滤。
	SystemPaused func() bool
	// PausedSpaces 返回当前处于手工暂停状态的空间集合（键为小写 space_id）；集合中的空间跳过检查。为空表示没有空间暂停。
	PausedSpaces func(context.Context) (map[string]bool, error)
	Engine       *Engine
	Config       FallbackConfig
	Metrics      *Metrics

	mu sync.Mutex
}

// Tick 做一次兜底检查。上一次检查还没结束、或模块全局暂停时直接跳过，不排队。
func (f *Fallback) Tick(ctx context.Context, now time.Time) error {
	if f == nil || f.Tasks == nil || f.Source == nil || f.Engine == nil {
		return fmt.Errorf("resample fallback dependencies are required")
	}
	if !f.mu.TryLock() {
		return nil
	}
	defer f.mu.Unlock()
	if f.SystemPaused != nil && f.SystemPaused() {
		return nil
	}
	var (
		pausedSpaces map[string]bool
		err          error
	)
	if f.PausedSpaces != nil {
		pausedSpaces, err = f.PausedSpaces(ctx)
		if err != nil {
			return fmt.Errorf("read paused spaces: %w", err)
		}
	}
	cfg := f.Config.withDefaults()
	if strings.TrimSpace(cfg.SpaceID) != "" && isSpacePaused(pausedSpaces, cfg.SpaceID) {
		return nil
	}
	var tasks []domain.CollectionTask
	if strings.TrimSpace(cfg.SpaceID) == "" {
		tasks, err = f.Tasks.ListEnabledResample(ctx)
	} else {
		tasks, err = f.Tasks.ListEnabled(ctx, cfg.SpaceID)
	}
	if err != nil {
		return err
	}
	budget := cfg.MaxBucketsPerTick
	var firstErr error
	for _, collection := range tasks {
		if budget <= 0 || ctx.Err() != nil {
			break
		}
		if !strings.EqualFold(collection.DataType, "kline_resample") || collection.PrepareState != domain.PrepareStateReady {
			continue
		}
		if isSpacePaused(pausedSpaces, collection.SpaceID) {
			continue
		}
		used, err := f.checkTask(ctx, collection, now, cfg, budget)
		budget -= used
		if err != nil {
			log.WarnContextf(ctx, "[Collector] resample fallback check failed space=%s task=%s: %v", collection.SpaceID, collection.TaskID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func isSpacePaused(paused map[string]bool, spaceID string) bool {
	if len(paused) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(spaceID)
	return paused[trimmed] || paused[strings.ToLower(trimmed)]
}

// checkTask 检查并补齐一个任务；返回用掉的桶数。
func (f *Fallback) checkTask(ctx context.Context, collection domain.CollectionTask, now time.Time, cfg FallbackConfig, budget int) (int, error) {
	params, err := domain.ParseCollectParams(collection.CollectParams, collection.DataType)
	if err != nil {
		return 0, err
	}
	sourceInfo, err := f.Source.GetDataset(ctx, collection.SpaceID, params.SourceDatasetID)
	if err != nil {
		return 0, fmt.Errorf("get resample source Dataset: %w", err)
	}
	task, err := NewTaskForSource(collection, sourceInfo)
	if err != nil {
		return 0, err
	}
	subjects, err := resolveSubjectIDs(ctx, f.Source, task.Spec.SpaceID, sourceInfo.SubjectTags)
	if err != nil {
		return 0, err
	}
	if subjects, err = f.withoutExcluded(ctx, task.Spec.SpaceID, sourceInfo.Attributes["market_type"], subjects, now); err != nil || len(subjects) == 0 {
		return 0, err
	}
	buckets, err := task.Clock.ClosedBefore(now.Add(-cfg.Grace), cfg.LookbackBars)
	if err != nil {
		return 0, err
	}
	missing, err := f.missing(ctx, task, buckets, subjects)
	if err != nil {
		return 0, err
	}
	lateness := time.Duration(TargetLatenessSeconds) * time.Second
	used := 0
	for _, bucket := range buckets {
		if used >= budget {
			break
		}
		_, found, err := f.Engine.PeriodMarker(ctx, task, bucket)
		if err != nil {
			return used, err
		}
		var result BucketResult
		switch {
		case found:
			list := missing[bucket.Key.Unix()]
			if len(list) == 0 {
				continue
			}
			used++
			result, err = f.Engine.runBucket(ctx, task, bucket, list, false, f.Engine.recordNotices)
		case now.Before(bucket.End.Add(lateness)):
			continue // 还在迟到容忍内：留给事件主路径上报
		default:
			// 过了迟到容忍还没有标记：按源数据集当前的标的合成，至少合成出 1 个标的时才写行并上报完成标记；
			// 0 行源数据可合成时直接跳过不上报 100% 失败标记，避免暂停/空桶误阻断下游因子水位。
			used++
			result, err = f.Engine.completeBucket(ctx, task, bucket, subjects, nil, false, false)
		}
		if err != nil {
			return used, err
		}
		if result.Written == 0 && !result.Reported {
			if !found {
				log.DebugContextf(ctx, "[Collector] 合成兜底检查跳过空桶 task=%s bucket=%s skipped=%d",
					task.Spec.TaskID, bucket.Key.Format(time.RFC3339), len(result.Skipped))
			}
			continue
		}
		if f.Metrics != nil {
			f.Metrics.Fallbacks.Inc()
		}
		log.InfoContextf(ctx, "[Collector] 合成兜底检查补了一个桶 task=%s bucket=%s 写入=%d 跳过=%d 上报完成标记=%t",
			task.Spec.TaskID, bucket.Key.Format(time.RFC3339), result.Written, len(result.Skipped), result.Reported)
	}
	return used, nil
}

// exclusionSource 读取生效中的采集名单排除。
type exclusionSource interface {
	Active(context.Context, string, time.Time) ([]store.SubjectExclusion, error)
}

// withoutExcluded 去掉采集名单排除里的标的（按源数据集的市场类型匹配，与采集计划的 excludeSubjects 同口径）：
// 被排除的标的实时不采，兜底自建全集时不能把它们算进失败名单。
func (f *Fallback) withoutExcluded(ctx context.Context, spaceID, marketType string, subjects []string, now time.Time) ([]string, error) {
	if f.Exclusions == nil {
		return subjects, nil
	}
	exclusions, err := f.Exclusions.Active(ctx, spaceID, now)
	if err != nil {
		return nil, fmt.Errorf("read subject exclusions: %w", err)
	}
	excluded := map[string]bool{}
	for _, exclusion := range exclusions {
		if exclusion.Excludes(marketType) {
			excluded[exclusion.SubjectID] = true
		}
	}
	if len(excluded) == 0 {
		return subjects, nil
	}
	kept := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		if !excluded[strings.ToUpper(subject)] {
			kept = append(kept, subject)
		}
	}
	return kept, nil
}

// missing 读目标数据集，返回每个桶（以键的 Unix 秒索引）里还没有行的标的。
func (f *Fallback) missing(ctx context.Context, task *Task, buckets []barclock.Bucket, subjects []string) (map[int64][]string, error) {
	out := map[int64][]string{}
	if len(buckets) == 0 {
		return out, nil
	}
	keys := make([]*storagepb.RowKey, 0, len(buckets)*len(subjects))
	for _, bucket := range buckets {
		for _, subject := range subjects {
			keys = append(keys, rowKey(task.Spec.SpaceID, task.Spec.TargetDatasetID, subject, task.Spec.TargetFrequency.Storage, bucket.Key, task.Spec.SourceSeriesTag))
		}
	}
	present := map[string]struct{}{}
	limit := f.Engine.MaxReadKeys
	if limit <= 0 {
		limit = defaultMaxReadKeys
	}
	probeField := fieldClose
	if len(task.Spec.Rules) > 0 {
		probeField = task.Spec.Rules[0].Name
	}
	for start := 0; start < len(keys); start += limit {
		rows, err := f.Engine.Primary.ReadRows(ctx, keys[start:min(start+limit, len(keys))], []string{probeField})
		if err != nil {
			return nil, fmt.Errorf("read target rows: %w", err)
		}
		for _, row := range rows {
			if key := row.GetKey().GetTimeSeries(); key != nil {
				if at, parseErr := time.Parse(time.RFC3339Nano, key.GetDataTime()); parseErr == nil {
					present[fmt.Sprintf("%s\x00%d", key.GetSubjectId(), at.Unix())] = struct{}{}
				}
			}
		}
	}
	for _, bucket := range buckets {
		for _, subject := range subjects {
			if _, ok := present[fmt.Sprintf("%s\x00%d", subject, bucket.Key.Unix())]; !ok {
				out[bucket.Key.Unix()] = append(out[bucket.Key.Unix()], subject)
			}
		}
	}
	return out, nil
}
