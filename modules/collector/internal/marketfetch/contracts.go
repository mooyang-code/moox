package marketfetch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
)

const (
	DefaultConcurrency = 5
	MaxConcurrency     = 64
	// MaxRealtimeItems bounds the work accepted by one short-lived SCF. The
	// assignment planner keeps each non-stock function at or below this limit.
	MaxRealtimeItems = 40
	// MaxPlanItems 是由采集计划构造的请求的条目上限；Collector 按容量校验每函数标的数。
	MaxPlanItems = 200
	// MaxStreamPlanItems 是推送与本地执行端一份计划（一个市场的全部标的）的条目上限，不受 SCF 环境变量限制。
	MaxStreamPlanItems = 4000
	// MaxRealtimeRows is the fixed number of latest K-lines fetched for each
	// symbol in one realtime SCF request.
	MaxRealtimeRows = 10
)

// Request 是一次取数调用的负载，只有两种形状：
//   - 周期提交：BatchKind=realtime 且 RequirePeriodCommit=true，由采集计划构造，每项带 target_data_time 与绑定的 WriteTarget；
//   - 区间补写：BatchKind=backfill 且 RequirePeriodCommit=false，由补采分块构造，单标的带 start_time/bar_limit 与 WriteTarget。
type Request struct {
	BatchID             string           `json:"batch_id"`
	ScheduleID          string           `json:"schedule_id,omitempty"`
	BatchKind           domain.BatchKind `json:"batch_kind"`
	SpaceID             string           `json:"space_id"`
	MarketID            string           `json:"market_id,omitempty"`
	InstrumentType      string           `json:"instrument_type,omitempty"`
	DatasetID           string           `json:"dataset_id,omitempty"`
	Frequency           string           `json:"frequency,omitempty"`
	Provider            string           `json:"provider"`
	RouteProvider       string           `json:"route_provider,omitempty"`
	SourceID            string           `json:"source_id,omitempty"`
	MarketType          string           `json:"market_type"`
	Region              string           `json:"region"`
	NodeID              string           `json:"node_id"`
	FunctionName        string           `json:"function_name,omitempty"`
	RequestID           string           `json:"request_id,omitempty"`
	RequirePeriodCommit bool             `json:"require_period_commit,omitempty"`
	Concurrency         int              `json:"concurrency,omitempty"`
	// FetchLimits 是计划给出的限流与超时，随请求带上，不经过进程环境。
	FetchLimits *FeedLimits `json:"fetch_limits,omitempty"`
	// TimerLateMS 是函数入口时刻减去定时事件计划时间（毫秒），EntryAt 是函数入口时刻；
	// 只用于上报，定位“收盘到开始取数”这一段花在触发、启动还是等待收盘后的取数时刻上。
	TimerLateMS int                     `json:"timer_late_ms,omitempty"`
	EntryAt     time.Time               `json:"-"`
	Items       []domain.CollectionItem `json:"items"`
	// Targets 是写入目标（数据集与输出字段）；一次取数结果按它扇出到各个目标数据集。
	Targets []domain.WriteTarget `json:"targets"`
	// PlanRequest 表示由采集计划（或补采）构造的请求：标的上限为 MaxPlanItems，否则为 MaxRealtimeItems。
	PlanRequest bool `json:"plan_request,omitempty"`
	// CompleteOnly 表示只用开高低收完整的来源（KlineSpec.CompleteOHLCV），不回落到近似值的来源：强制补采（收市后整天重取、
	// 手工 --force）重写的是已经写好的行，用近似值（港股腾讯分时合成）覆盖完整来源写好的行是降级；这时分块失败、退回重试，
	// 保留原来的行。其余备源（A 股的东方财富等）照常回落。
	CompleteOnly bool `json:"complete_only,omitempty"`
}

// UsesBackfillChain 报告这次请求用不用路由的补采候选链（KlineRoute.BackfillProviders）：只有补缺口、补历史用。
// 强制重取（收市后整天重取、手工 --force，CompleteOnly）改写的是实时采集写好、策略已经用过的行，要和实时同一条链。
func (r Request) UsesBackfillChain() bool {
	return r.BatchKind == domain.BatchKindBackfill && !r.CompleteOnly
}

func bindRequestTargetPeriodIdentity(request *Request) {
	if request == nil || !request.RequirePeriodCommit || len(request.Targets) == 0 {
		return
	}
	itemByInstance := make(map[string]domain.CollectionItem, len(request.Items))
	for _, item := range request.Items {
		itemByInstance[strings.TrimSpace(item.InstanceID)] = item
	}
	for index := range request.Targets {
		target := &request.Targets[index]
		item, ok := itemByInstance[strings.TrimSpace(target.InstanceID)]
		if !ok {
			continue
		}
		if target.SpaceID == "" {
			target.SpaceID = request.SpaceID
		}
		if target.Frequency == "" {
			target.Frequency = request.Frequency
		}
		if target.TargetDataTime == "" {
			target.TargetDataTime = item.TargetDataTime
		}
	}
}

func (r *Request) validate() error {
	if r == nil {
		return fmt.Errorf("request is required")
	}
	if strings.TrimSpace(r.BatchID) == "" || strings.TrimSpace(r.SpaceID) == "" {
		return fmt.Errorf("batch_id and space_id are required")
	}
	if len(r.Items) == 0 {
		return fmt.Errorf("items must not be empty")
	}
	if r.BatchKind == "" {
		r.BatchKind = domain.BatchKindRealtime
	}
	switch r.BatchKind {
	case domain.BatchKindRealtime:
		if !r.RequirePeriodCommit {
			return fmt.Errorf("realtime request requires period commit")
		}
	case domain.BatchKindBackfill:
		if r.RequirePeriodCommit {
			return fmt.Errorf("backfill request must not require period commit")
		}
	default:
		return fmt.Errorf("unsupported batch_kind %q", r.BatchKind)
	}
	r.DatasetID = strings.TrimSpace(r.DatasetID)
	if len(r.Targets) == 0 {
		return fmt.Errorf("targets must not be empty")
	}
	seen := make(map[string]struct{}, len(r.Targets))
	for i := range r.Targets {
		r.Targets[i].DatasetID = strings.TrimSpace(r.Targets[i].DatasetID)
		if r.Targets[i].DatasetID == "" {
			return fmt.Errorf("targets[%d].dataset_id is required", i)
		}
		identity := r.Targets[i].InstanceID + "\x00" + r.Targets[i].TaskID + "\x00" + r.Targets[i].DatasetID
		if _, ok := seen[identity]; ok {
			return fmt.Errorf("targets[%d] target is duplicated", i)
		}
		seen[identity] = struct{}{}
		if r.Targets[i].OutputFields != "" {
			var fields []string
			if err := json.Unmarshal([]byte(r.Targets[i].OutputFields), &fields); err != nil {
				return fmt.Errorf("targets[%d].output_fields_json is invalid: %w", i, err)
			}
		}
		if _, err := domain.ValidateNoticeGroups(r.Targets[i].NoticeGroups); err != nil {
			return fmt.Errorf("targets[%d].notice_groups is invalid: %w", i, err)
		}
	}
	if r.DatasetID == "" {
		r.DatasetID = r.Targets[0].DatasetID
	}
	if r.RequirePeriodCommit {
		if _, err := marketdata.ParseFrequency(r.Frequency); err != nil {
			return fmt.Errorf("period commit frequency is required and must be valid: %w", err)
		}
		itemByID := make(map[string]domain.CollectionItem, len(r.Items))
		periods := make(map[string]time.Time, len(r.Items))
		for index, item := range r.Items {
			instanceID := strings.TrimSpace(item.InstanceID)
			if instanceID == "" {
				return fmt.Errorf("items[%d] instance_id is required for period commit", index)
			}
			target, err := parseRequestTime(item.TargetDataTime)
			if err != nil || target.IsZero() {
				return fmt.Errorf("items[%d] target_data_time is required for period commit", index)
			}
			itemByID[instanceID] = item
			periods[instanceID] = target.UTC()
		}
		boundInstances := make(map[string]struct{}, len(r.Items))
		for index, target := range r.Targets {
			instanceID := strings.TrimSpace(target.InstanceID)
			_, ok := itemByID[instanceID]
			if !ok || strings.TrimSpace(target.ID) == "" || strings.TrimSpace(target.TaskID) == "" || strings.TrimSpace(target.DatasetID) == "" {
				return fmt.Errorf("targets[%d] write target identity is required for period commit", index)
			}
			if strings.TrimSpace(target.SpaceID) != strings.TrimSpace(r.SpaceID) {
				return fmt.Errorf("targets[%d] space_id differs from period request", index)
			}
			// 序号、hash、总数属于各个写入目标（数据集）：同一标的写入不同数据集时各自编号。
			if strings.TrimSpace(target.SeriesHash) == "" || target.ExpectedCount == 0 || target.SeriesIndex >= target.ExpectedCount {
				return fmt.Errorf("targets[%d] series index/hash/count are required for period commit", index)
			}
			if strings.TrimSpace(target.Frequency) != strings.TrimSpace(r.Frequency) {
				return fmt.Errorf("targets[%d] frequency differs from period request", index)
			}
			targetTime, err := parseRequestTime(target.TargetDataTime)
			if err != nil || targetTime.IsZero() || !targetTime.UTC().Equal(periods[instanceID]) {
				return fmt.Errorf("targets[%d] target_data_time is required and must match its item", index)
			}
			boundInstances[instanceID] = struct{}{}
		}
		for instanceID := range itemByID {
			if _, ok := boundInstances[instanceID]; !ok {
				return fmt.Errorf("period item %s has no bound write target", instanceID)
			}
		}
	}
	maxItems := MaxRealtimeItems
	if r.PlanRequest {
		maxItems = MaxPlanItems
	}
	if r.BatchKind == domain.BatchKindBackfill {
		maxItems = 1
	}
	if len(r.Items) > maxItems && !(r.BatchKind == domain.BatchKindRealtime && realtimeBatchNoCap(r.SpaceID)) {
		return fmt.Errorf("items exceed maximum batch size %d for %s", maxItems, r.BatchKind)
	}
	seenInstanceIDs := make(map[string]struct{}, len(r.Items))
	for index, item := range r.Items {
		if strings.TrimSpace(item.SubjectID) == "" {
			return fmt.Errorf("items[%d] subject_id is required", index)
		}
		if provider := strings.TrimSpace(r.Provider); provider != "" && strings.TrimSpace(item.Provider) != "" && !strings.EqualFold(provider, strings.TrimSpace(item.Provider)) {
			return fmt.Errorf("items[%d] source binding provider %q differs from batch provider %q", index, item.Provider, provider)
		}
		if sourceID := strings.TrimSpace(r.SourceID); sourceID != "" && strings.TrimSpace(item.SourceID) != "" && !strings.EqualFold(sourceID, strings.TrimSpace(item.SourceID)) {
			return fmt.Errorf("items[%d] source binding source_id %q differs from batch source_id %q", index, item.SourceID, sourceID)
		}
		if strings.TrimSpace(item.InstanceID) != "" {
			if _, exists := seenInstanceIDs[item.InstanceID]; exists {
				return fmt.Errorf("items[%d] instance_id %q is duplicated", index, item.InstanceID)
			}
			seenInstanceIDs[item.InstanceID] = struct{}{}
		}
		start, startErr := parseRequestTime(item.StartTime)
		if startErr != nil {
			return fmt.Errorf("items[%d] start_time is invalid: %w", index, startErr)
		}
		end, endErr := parseRequestTime(item.EndTime)
		if endErr != nil {
			return fmt.Errorf("items[%d] end_time is invalid: %w", index, endErr)
		}
		if !start.IsZero() && !end.IsZero() && !end.After(start) {
			return fmt.Errorf("items[%d] end_time must be after start_time", index)
		}
		if item.CandidateIndex < 0 {
			return fmt.Errorf("items[%d] candidate_index must not be negative", index)
		}
		if _, err := domain.ValidateNoticeGroups(item.NoticeGroups); err != nil {
			return fmt.Errorf("items[%d] notice_groups is invalid: %w", index, err)
		}
		if isHistoricalBatchKind(r.BatchKind) {
			if strings.TrimSpace(item.StartTime) == "" || item.BarLimit <= 0 || item.BarLimit > 1000 {
				return fmt.Errorf("historical item requires start_time and bar_limit 1..1000")
			}
		} else if item.BarLimit > MaxRealtimeRows {
			return fmt.Errorf("realtime bar_limit must be between 1 and %d", MaxRealtimeRows)
		}
	}
	if r.Concurrency < 0 || r.Concurrency > MaxConcurrency {
		return fmt.Errorf("concurrency must be between 0 and %d", MaxConcurrency)
	}
	return nil
}

func parseRequestTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("must be RFC3339Nano: %w", err)
	}
	return parsed, nil
}

// Storage is the write boundary shared by the market pipelines.
type Storage interface {
	UpsertFields(context.Context, []*storagepb.Row) error
}

type periodStorage interface {
	CommitTimeSeriesBatch(context.Context, *storagepb.DatasetPeriodExpectation, []*storagepb.TimeSeriesBatchRow) error
}

// ItemReporter 收这次调用的运行记录（批次摘要、失败项、慢项、提交，以及 panic 那一条），调用结束前由 Flush 一次发往日志中心。
// 只有云函数入口装（serverless/market_data 的实例级缓冲），collector-stream 与本地执行端不装。
type ItemReporter interface {
	// Report 收一条记录，可以并发调用（取数协程各自上报失败项）。
	Report(*logshippb.LogRecord)
	// Flush 经这次调用的入口网关客户端把攒下的记录发出去（一次 Ingest）；invoker 为空时不发、记录留到下一次。
	Flush(ctx context.Context, invoker gatewayclient.Invoker) error
}
