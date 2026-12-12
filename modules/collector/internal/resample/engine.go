package resample

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketstorage"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"trpc.group/trpc-go/trpc-go/log"
)

// 引擎默认值：每次执行（读源到写完）的硬超时、目标周期的迟到容忍、单次读取的键数上限。
const (
	DefaultExecTimeout = 30 * time.Second
	// TargetLatenessSeconds 是目标周期的迟到容忍：桶收盘后这么久还没有完成标记（源周期事件没来或没处理完），
	// 兜底检查按当时已有的源数据合成并上报，合不出的标的记为失败。目标数据集的 allowed_lateness_seconds 也取它。
	TargetLatenessSeconds = 120
	defaultMaxReadKeys    = 5000
)

// MarkerStorage 是目标数据集完成标记的读写：合成是目标数据集唯一的写入方，和因子一样由它上报每一期的完成。
type MarkerStorage interface {
	// GetPeriodMarker 查一期在 cause 下的完成标记；没有时 found 为 false。
	GetPeriodMarker(ctx context.Context, spaceID, datasetID, causeEventID string, periodTime int64) (marker *storagepb.DatasetPeriodCompletedMarker, found bool, err error)
	// ReportPeriodCompleted 上报完成标记；同一期同一 cause 已有内容不同的标记时返回 marketstorage.ErrPeriodMarkerConflict。
	ReportPeriodCompleted(ctx context.Context, spaceID string, marker *storagepb.DatasetPeriodCompletedMarker) error
}

// AbsenceSource 查询已确认“行情源没有”的 K 线区间。
type AbsenceSource interface {
	AbsencesIn(ctx context.Context, spaceID, datasetID, frequency string, subjects []string, from, to time.Time) ([]store.SourceAbsence, error)
}

// Task 是一个就绪合成任务的运行时视图。
type Task struct {
	Collection domain.CollectionTask
	Params     *domain.CollectParams
	Spec       TaskSpec
	Source     FixedFrequency
	Target     FixedFrequency
	Market     barclock.Market
	Clock      barclock.Clock
}

// NewTaskForSource 按源数据集元数据（alignment、calendar、活跃列）解析合成任务：
// 校验周期规则与输出列交集，并构造目标周期的时钟与归约规则表。
func NewTaskForSource(task domain.CollectionTask, sourceInfo storagesource.DatasetInfo) (*Task, error) {
	params, err := domain.ParseCollectParams(task.CollectParams, task.DataType)
	if err != nil {
		return nil, err
	}
	targetDatasetID := taskresult.PersistedResultIDs(task.TaskID, task.ResultDatasetID).DatasetID
	if err := ValidateTaskParamsForSource(sourceInfo, params, targetDatasetID); err != nil {
		return nil, err
	}
	source, _ := ParseFixedFrequency(params.SourceFrequency)
	target, _ := ParseFixedFrequency(params.TargetFrequency)
	market, err := barclock.MarketForDataset(sourceInfo.Alignment, sourceInfo.Attributes["calendar"])
	if err != nil {
		return nil, err
	}
	rules, err := ResolveTaskRules(sourceInfo.ColumnTypes, params.OutputFields)
	if err != nil {
		return nil, err
	}
	targetBar, err := target.Bar()
	if err != nil {
		return nil, err
	}
	clock, err := barclock.ClockForBar(sourceInfo.Alignment, sourceInfo.Attributes["calendar"], targetBar)
	if err != nil {
		return nil, err
	}
	return &Task{
		Collection: task, Params: params, Source: source, Target: target, Market: market, Clock: clock,
		Spec: TaskSpec{
			TaskID: task.TaskID, SpaceID: task.SpaceID, SourceDatasetID: params.SourceDatasetID, SourceFrequency: source,
			SourceSeriesTag: params.SourceSeriesTag, TargetDatasetID: targetDatasetID, TargetFrequency: target,
			OutputFields: append([]string(nil), params.OutputFields...),
			Rules:        rules,
		},
	}, nil
}

// SkippedSubject 是一个没有产出的标的及原因。
type SkippedSubject struct {
	SubjectID string
	Reason    string
}

// BucketResult 是一次按桶执行的结果。
type BucketResult struct {
	Written  int
	Skipped  []SkippedSubject
	Reported bool
}

// Engine 按“数据集 × 桶”批量合成：一次读出全部标的的源窗口，逐标的聚合，再批量写入目标数据集。
// 事件主路径用 CompleteBucket（写行后上报这一期的完成标记，0 行源数据也照常上报 degraded），
// 兜底检查复用同一套逻辑但在 0 行源数据时跳过不上报；历史作业与标记之后的补写用 RunBucket（写行并记补写通知）。
// 它不加锁，重复执行读到同一份源数据时写出同一个值。
type Engine struct {
	Primary  PrimaryStorage
	Markers  MarkerStorage
	State    *store.ResampleStateRepository
	Absences AbsenceSource
	Metrics  *Metrics

	ExecTimeout time.Duration
	MaxReadKeys int
	Now         func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Engine) execTimeout() time.Duration {
	if e.ExecTimeout > 0 {
		return e.ExecTimeout
	}
	return DefaultExecTimeout
}

// periodCauseID 是目标周期完成标记的确定性幂等键（由目标数据集与这一期唯一确定）：事件主路径、事件重投与兜底检查
// 现算同一个键，同一期只会留下一份标记。期取桶的键（目标行的 data_time），交易时段的日线是交易日零点，不是开盘时刻。
func periodCauseID(datasetID string, periodTime int64) string {
	return fmt.Sprintf("resample:%s:%d", datasetID, periodTime)
}

// RunBucket 合成一个目标桶并补写：写入 subjects 里源窗口完整的标的，记为补写通知，不碰完成标记；源窗口不完整的标的跳过（不写、不等待）。
// 完成标记已经上报之后的单桶补写走这里；历史作业走 runBucket，通知按轮合并后另记。
func (e *Engine) RunBucket(ctx context.Context, task *Task, bucket barclock.Bucket, subjects []string) (BucketResult, error) {
	return e.runBucket(ctx, task, bucket, subjects, true, e.recordNotices)
}

// noticeRecorder 处理一个桶写成功的结果：立即记补写通知，或先攒着。
type noticeRecorder func(ctx context.Context, task *Task, bucket barclock.Bucket, results []Result) error

func (e *Engine) runBucket(ctx context.Context, task *Task, bucket barclock.Bucket, subjects []string, warnEmpty bool, record noticeRecorder) (BucketResult, error) {
	if e == nil || e.Primary == nil {
		return BucketResult{}, errors.New("resample engine Primary storage is required")
	}
	if len(subjects) == 0 {
		return BucketResult{}, nil
	}
	// 每次执行（读源到写完）都有硬超时，写请求带同一个截止时间：补采触发的作业等 2×超时再开始，就不会被还没写完的旧执行覆盖。
	ctx, cancel := context.WithTimeout(ctx, e.execTimeout())
	defer cancel()
	results, skipped, err := e.compute(ctx, task, bucket, subjects, warnEmpty)
	if err != nil {
		return BucketResult{}, err
	}
	e.countSkipped(len(skipped))
	result := BucketResult{Skipped: skipped}
	if err := e.write(ctx, task, results); err != nil {
		return result, err
	}
	// 通知落库失败时整个桶算失败：事件不确认、作业不推进游标，重试时写入是幂等的，下游不会漏掉这次改写。
	if err := record(ctx, task, bucket, results); err != nil {
		e.countError()
		return result, err
	}
	result.Written = len(results)
	return result, nil
}

// CompleteBucket 合成一个已收盘的目标桶并上报这一期的完成标记。universe 是这一期的标的全集，failed 是其中源已判定失败的标的；
// 其余标的按任务的 SourceSeriesTag 读源行，不按 tag 过滤：源任务换过主来源、tag 变了的标的读不到源窗口，按“源窗口不完整”跳过。
// 先查标记：已经上报过（事件重投，或兜底检查先做了）就只补写标记里没算成功的标的（记补写通知）；否则先写入源窗口完整的标的，
// 再上报标记，失败名单是源失败的与这次合不出的标的，有失败时为 degraded。上报撞上另一路刚写下的标记时按已上报处理，这次写的行记补写通知。
func (e *Engine) CompleteBucket(ctx context.Context, task *Task, bucket barclock.Bucket, universe, failed []string) (BucketResult, error) {
	return e.completeBucket(ctx, task, bucket, universe, failed, true, true)
}

// completeBucket 执行按桶合成与完成标记上报。reportEmpty 为 false（兜底检查）时，若 0 行源数据可合成则直接跳过，
// 不写入也不上报不可变的 100% 失败完成标记，避免暂停期间或新计划生效点前的空桶误阻断下游因子水位。
func (e *Engine) completeBucket(ctx context.Context, task *Task, bucket barclock.Bucket, universe, failed []string, reportEmpty, warnEmpty bool) (BucketResult, error) {
	if e == nil || e.Primary == nil || e.Markers == nil {
		return BucketResult{}, errors.New("合成引擎缺少主库读写或完成标记存储")
	}
	ctx, cancel := context.WithTimeout(ctx, e.execTimeout())
	defer cancel()
	universe = uniqueSorted(universe)
	eligible := subtract(universe, failed)
	marker, found, err := e.PeriodMarker(ctx, task, bucket)
	if err != nil {
		return BucketResult{}, err
	}
	if found {
		return e.runBucket(ctx, task, bucket, subtract(eligible, succeededSubjects(marker)), warnEmpty, e.recordNotices)
	}
	results, skipped, err := e.compute(ctx, task, bucket, eligible, warnEmpty)
	if err != nil {
		return BucketResult{}, err
	}
	result := BucketResult{Skipped: skipped}
	if len(results) == 0 && !reportEmpty {
		return result, nil
	}
	e.countSkipped(len(skipped))
	if err := e.write(ctx, task, results); err != nil {
		return result, err
	}
	result.Written = len(results)
	failedAll := append(append([]string(nil), failed...), skippedIDs(skipped)...)
	reportErr := e.Markers.ReportPeriodCompleted(ctx, task.Spec.SpaceID, periodMarker(task, bucket, universe, failedAll, e.now()))
	switch {
	case reportErr == nil:
		result.Reported = true
		return result, nil
	case errors.Is(reportErr, marketstorage.ErrPeriodMarkerConflict):
		// 另一路已经上报了这一期：按已上报处理，这次写的行落在它之后，记为补写通知，下游据此重算。
		if err := e.recordNotices(ctx, task, bucket, results); err != nil {
			e.countError()
			return result, err
		}
		return result, nil
	default:
		e.countError()
		return result, fmt.Errorf("上报合成目标 %s 第 %d 期的完成标记：%w", task.Spec.TargetDatasetID, bucket.Key.Unix(), reportErr)
	}
}

// PeriodMarker 查目标桶这一期的完成标记；没有时 found 为 false。
func (e *Engine) PeriodMarker(ctx context.Context, task *Task, bucket barclock.Bucket) (*storagepb.DatasetPeriodCompletedMarker, bool, error) {
	if e == nil || e.Markers == nil {
		return nil, false, errors.New("合成引擎缺少完成标记存储")
	}
	period := bucket.Key.Unix()
	marker, found, err := e.Markers.GetPeriodMarker(ctx, task.Spec.SpaceID, task.Spec.TargetDatasetID, periodCauseID(task.Spec.TargetDatasetID, period), period)
	if err != nil {
		return nil, false, fmt.Errorf("查询合成目标 %s 第 %d 期的完成标记：%w", task.Spec.TargetDatasetID, period, err)
	}
	return marker, found, nil
}

// periodMarker 组装目标桶这一期的完成标记：失败名单只留全集里的标的，有失败时为 degraded。
func periodMarker(task *Task, bucket barclock.Bucket, universe, failed []string, completedAt time.Time) *storagepb.DatasetPeriodCompletedMarker {
	inUniverse := make(map[string]struct{}, len(universe))
	for _, subject := range universe {
		inUniverse[subject] = struct{}{}
	}
	failedInUniverse := make([]string, 0, len(failed))
	for _, subject := range uniqueSorted(failed) {
		if _, ok := inUniverse[subject]; ok {
			failedInUniverse = append(failedInUniverse, subject)
		}
	}
	status := "complete"
	if len(failedInUniverse) > 0 {
		status = "degraded"
	}
	period := bucket.Key.Unix()
	return &storagepb.DatasetPeriodCompletedMarker{
		DatasetId: task.Spec.TargetDatasetID, Frequency: task.Spec.TargetFrequency.Storage, PeriodTime: period, Status: status,
		UniverseSubjectIds: universe, FailedSubjects: failedInUniverse,
		CauseEventId: periodCauseID(task.Spec.TargetDatasetID, period), CompletedAt: completedAt.UnixMilli(),
	}
}

// succeededSubjects 返回标记里算成功的标的：全集减去失败名单。
func succeededSubjects(marker *storagepb.DatasetPeriodCompletedMarker) []string {
	return subtract(marker.GetUniverseSubjectIds(), marker.GetFailedSubjects())
}

func skippedIDs(skipped []SkippedSubject) []string {
	ids := make([]string, len(skipped))
	for i, item := range skipped {
		ids[i] = item.SubjectID
	}
	return ids
}

// subtract 返回 values 里不在 drop 中的值（去重、升序）。
func subtract(values, drop []string) []string {
	dropped := make(map[string]struct{}, len(drop))
	for _, value := range drop {
		dropped[value] = struct{}{}
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := dropped[value]; !ok {
			out = append(out, value)
		}
	}
	return uniqueSorted(out)
}

// compute 读源并逐标的聚合：返回可写的目标 K 线与没有产出的标的（源窗口不完整、无法解析、整个桶都已确认行情源没有）。
func (e *Engine) compute(ctx context.Context, task *Task, bucket barclock.Bucket, subjects []string, warnEmpty bool) ([]Result, []SkippedSubject, error) {
	if len(subjects) == 0 {
		return nil, nil, nil
	}
	expected, err := task.Clock.SourceTimes(bucket, task.Source.Duration)
	if err != nil {
		return nil, nil, err
	}
	if len(expected) == 0 {
		return nil, nil, fmt.Errorf("bucket %s has no source bars", bucket.Key.Format(time.RFC3339))
	}
	readTimes := expected
	if delta := task.Spec.ShiftDelta(); delta > 0 {
		readTimes = unionSortedTimes(expected, shiftedWindowTimes(bucket, task.Source.Duration, delta))
	}
	rows, decodeErrs, err := e.readSource(ctx, task, readTimes, subjects, warnEmpty)
	if err != nil {
		return nil, nil, err
	}
	pending := make([]string, 0)
	for _, subject := range subjects {
		if !hasAllTimes(rows[subject], expected) {
			pending = append(pending, subject)
		}
	}
	absent, err := e.absentTimes(ctx, task, bucket, pending)
	if err != nil {
		return nil, nil, err
	}
	var (
		aggregated []Result
		skipped    []SkippedSubject
	)
	for _, subject := range subjects {
		want := expected
		if skip := absent[subject]; len(skip) > 0 {
			want = withoutTimes(expected, skip)
			if len(want) == 0 {
				skipped = append(skipped, SkippedSubject{SubjectID: subject, Reason: "整个桶的源 K 线都已确认行情源没有"})
				continue
			}
		}
		if decodeErr := decodeErrs[subject]; decodeErr != nil {
			skipped = append(skipped, SkippedSubject{SubjectID: subject, Reason: "源 K 线无法解析：" + decodeErr.Error()})
			continue
		}
		aggregate, aggErr := Aggregate(task.Spec, subject, bucket, want, rows[subject])
		if aggErr != nil {
			skipped = append(skipped, SkippedSubject{SubjectID: subject, Reason: aggErr.Error()})
			continue
		}
		aggregated = append(aggregated, aggregate)
	}
	return aggregated, skipped, nil
}

// withoutTimes 返回 expected 去掉 skip 里时刻之后的列表。
func withoutTimes(expected, skip []time.Time) []time.Time {
	drop := make(map[int64]struct{}, len(skip))
	for _, at := range skip {
		drop[at.UTC().Unix()] = struct{}{}
	}
	out := make([]time.Time, 0, len(expected))
	for _, at := range expected {
		if _, ok := drop[at.UTC().Unix()]; !ok {
			out = append(out, at)
		}
	}
	return out
}

// hasAllTimes 逐个核对 bars 是否覆盖主窗口全部应有时刻，不依赖条数比较（读并集时 bars 可能包含平移窗口的额外行）。
func hasAllTimes(bars []SourceBar, expected []time.Time) bool {
	if len(bars) < len(expected) {
		return false
	}
	present := make(map[int64]struct{}, len(bars))
	for i := range bars {
		present[bars[i].DataTime.UTC().UnixNano()] = struct{}{}
	}
	for _, at := range expected {
		if _, ok := present[at.UTC().UnixNano()]; !ok {
			return false
		}
	}
	return true
}

// unionSortedTimes 合并两组时刻（转 UTC、升序、按时间戳去重），供主窗口与平移窗口一次合并读取。
func unionSortedTimes(a, b []time.Time) []time.Time {
	seen := make(map[int64]struct{}, len(a)+len(b))
	out := make([]time.Time, 0, len(a)+len(b))
	for _, group := range [][]time.Time{a, b} {
		for _, at := range group {
			u := at.UTC()
			ts := u.UnixNano()
			if _, ok := seen[ts]; ok {
				continue
			}
			seen[ts] = struct{}{}
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// absentTimes 返回每个标的在桶内已确认行情源没有的 K 线时刻（只对源窗口不完整的标的查询）。
func (e *Engine) absentTimes(ctx context.Context, task *Task, bucket barclock.Bucket, subjects []string) (map[string][]time.Time, error) {
	out := map[string][]time.Time{}
	if e.Absences == nil || len(subjects) == 0 {
		return out, nil
	}
	absences, err := e.Absences.AbsencesIn(ctx, task.Spec.SpaceID, task.Spec.SourceDatasetID, task.Source.Storage, subjects, bucket.Start, bucket.End)
	if err != nil {
		return nil, fmt.Errorf("read source absences: %w", err)
	}
	for _, absence := range absences {
		times, timesErr := task.Clock.SourceTimes(barclock.Bucket{Key: bucket.Key, Start: maxTime(bucket.Start, absence.From), End: minTime(bucket.End, absence.To)}, task.Source.Duration)
		if timesErr != nil {
			continue
		}
		out[absence.SubjectID] = append(out[absence.SubjectID], times...)
	}
	return out, nil
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// readSource 批量读出全部标的的源窗口；返回按标的分组且升序的源 K 线。无法解析的行记入 decodeErrs，不进入分组。
func (e *Engine) readSource(ctx context.Context, task *Task, expected []time.Time, subjects []string, warnEmpty bool) (map[string][]SourceBar, map[string]error, error) {
	keys := make([]*storagepb.RowKey, 0, len(subjects)*len(expected))
	for _, subject := range subjects {
		for _, at := range expected {
			keys = append(keys, rowKey(task.Spec.SpaceID, task.Spec.SourceDatasetID, subject, task.Source.Storage, at, task.Spec.SourceSeriesTag))
		}
	}
	limit := e.MaxReadKeys
	if limit <= 0 {
		limit = defaultMaxReadKeys
	}
	fields := sourceFields(task.Spec.Rules)
	groups := make(map[string][]SourceBar, len(subjects))
	decodeErrs := map[string]error{}
	for start := 0; start < len(keys); start += limit {
		chunk := keys[start:min(start+limit, len(keys))]
		rows, err := e.Primary.ReadRows(ctx, chunk, fields)
		if err != nil {
			return nil, nil, fmt.Errorf("read source rows: %w", err)
		}
		for _, row := range rows {
			bar, decodeErr := decodeSourceBar(row, task.Spec.Rules)
			if decodeErr != nil {
				if series := row.GetKey().GetTimeSeries(); series != nil {
					decodeErrs[series.GetSubjectId()] = decodeErr
				}
				continue
			}
			groups[bar.SubjectID] = append(groups[bar.SubjectID], bar)
		}
	}
	if len(groups) == 0 && len(decodeErrs) == 0 && len(keys) > 0 {
		// 整批一行都没读到：事件主路径或历史作业多半是源数据集、频率或序列标签不一致，打 Warn；兜底检查遇到空桶属常态，打 Debug 避免每分钟告警噪声。
		first := keys[0].GetTimeSeries()
		if warnEmpty {
			log.WarnContextf(ctx, "[Collector] resample source read returned no rows task=%s dataset=%s subject=%s freq=%s data_time=%s series_tag=%q keys=%d",
				task.Spec.TaskID, keys[0].GetDatasetId(), first.GetSubjectId(), first.GetFrequency(), first.GetDataTime(), first.GetSeriesTag(), len(keys))
		} else {
			log.DebugContextf(ctx, "[Collector] resample source read returned no rows task=%s dataset=%s subject=%s freq=%s data_time=%s series_tag=%q keys=%d",
				task.Spec.TaskID, keys[0].GetDatasetId(), first.GetSubjectId(), first.GetFrequency(), first.GetDataTime(), first.GetSeriesTag(), len(keys))
		}
	}
	for subject := range groups {
		sort.Slice(groups[subject], func(i, j int) bool { return groups[subject][i].DataTime.Before(groups[subject][j].DataTime) })
	}
	return groups, decodeErrs, nil
}

// write 把一个桶的结果写入目标数据集。
func (e *Engine) write(ctx context.Context, task *Task, results []Result) error {
	if len(results) == 0 {
		return nil
	}
	rows := make([]*storagepb.Row, len(results))
	for i, result := range results {
		rows[i] = resultRowWithSpec(result, task.Spec)
	}
	if err := e.Primary.UpsertFields(ctx, rows); err != nil {
		e.countError()
		return fmt.Errorf("write resample rows: %w", err)
	}
	if e.Metrics != nil {
		e.Metrics.Buckets.Inc()
		e.Metrics.Writes.Add(float64(len(results)))
	}
	return nil
}

func (e *Engine) countError() {
	if e.Metrics != nil {
		e.Metrics.Errors.Inc()
	}
}

func (e *Engine) countSkipped(n int) {
	if e.Metrics != nil && n > 0 {
		e.Metrics.Skipped.Add(float64(n))
	}
}

// recordNotices 把一个桶的补写记为补写通知，通知下游（因子等）这些标的在这个桶上被改写过。
func (e *Engine) recordNotices(ctx context.Context, task *Task, bucket barclock.Bucket, results []Result) error {
	if e.State == nil || len(results) == 0 {
		return nil
	}
	spans := &noticeSpans{}
	if err := spans.add(ctx, task, bucket, results); err != nil {
		return err
	}
	if err := e.State.AddNotices(ctx, spans.notices("")); err != nil {
		return fmt.Errorf("record resample notices: %w", err)
	}
	return nil
}

// noticeSpans 把多个桶的补写按标的合并成一条 [最早, 最晚) 通知。
type noticeSpans struct {
	bySubject map[string]store.BackfillNotice
}

// add 记入一个桶的写入结果。范围从桶的键算起（与完成标记的期、直采补写的 [Key, Key+周期) 同一口径）：
// 交易时段市场的日线桶键是交易日零点，真实开收盘时刻（bucket.Start/End）不在因子时间轴的格点上，用它会被下游判为非法范围丢掉。
func (s *noticeSpans) add(_ context.Context, task *Task, bucket barclock.Bucket, results []Result) error {
	if s.bySubject == nil {
		s.bySubject = map[string]store.BackfillNotice{}
	}
	end := maxTime(bucket.End, bucket.Key.Add(task.Spec.TargetFrequency.Duration))
	for _, result := range results {
		notice, ok := s.bySubject[result.SubjectID]
		if !ok {
			notice = store.BackfillNotice{
				SpaceID: task.Spec.SpaceID, DatasetID: task.Spec.TargetDatasetID, Frequency: task.Spec.TargetFrequency.Storage,
				SubjectID: result.SubjectID, Start: bucket.Key, End: end, Origin: store.NoticeOriginResample,
			}
		}
		if bucket.Key.Before(notice.Start) {
			notice.Start = bucket.Key
		}
		notice.End = maxTime(notice.End, end)
		s.bySubject[result.SubjectID] = notice
	}
	return nil
}

// notices 按标的顺序返回合并后的通知；jobID 非空表示来自历史作业。
func (s *noticeSpans) notices(jobID string) []store.BackfillNotice {
	out := make([]store.BackfillNotice, 0, len(s.bySubject))
	for _, notice := range s.bySubject {
		notice.JobID = jobID
		out = append(out, notice)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubjectID < out[j].SubjectID })
	return out
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
