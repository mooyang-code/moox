package marketfetch

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/model"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

// PlanRunResult 是一个频率一次执行的结果摘要。
type PlanRunResult struct {
	Frequency string `json:"frequency"`
	Period    string `json:"period"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
}

// HandlePlanTimer 处理定时触发：按环境里的采集计划与事件计划时间，对到期的频率各执行一次，
// 把结果直接提交给 Storage。不向 Collector 领取批次，不发布完成事件，不登记周期。
// scheduled 必须是事件携带的计划时间，调用方已拒绝缺失或非法的时间。
func (h *Handler) HandlePlanTimer(ctx context.Context, requestID, functionName string, scheduled time.Time) (*model.Response, error) {
	if h == nil {
		return nil, fmt.Errorf("market fetch handler is nil")
	}
	entry := time.Now()
	if h.Now != nil {
		entry = h.Now()
	}
	respond := func(message string) (*model.Response, error) {
		return &model.Response{Success: false, Message: message, RequestID: requestID, Timestamp: time.Now().UTC()}, nil
	}
	if scheduled.IsZero() {
		return respond("timer scheduled time is required")
	}
	plan, err := DecodePlan(os.Getenv(PlanEnvName))
	if err != nil {
		return respond(err.Error())
	}
	return h.RunPlan(ctx, plan, PlanRun{RequestID: requestID, FunctionName: functionName, Scheduled: scheduled, Entry: entry})
}

// PlanRun 是一次按计划执行的触发信息。
type PlanRun struct {
	RequestID    string
	FunctionName string
	Scheduled    time.Time
	Entry        time.Time
}

// RunPlan 按计划与触发时间对到期的频率各执行一次（SCF 定时器与本地执行端共用），不读写进程环境。
func (h *Handler) RunPlan(ctx context.Context, plan *Plan, run PlanRun) (*model.Response, error) {
	requestID, functionName, scheduled, entry := run.RequestID, run.FunctionName, run.Scheduled, run.Entry
	respond := func(success bool, message string, results []PlanRunResult) (*model.Response, error) {
		return &model.Response{Success: success, Message: message, Data: results, RequestID: requestID, Timestamp: time.Now().UTC()}, nil
	}
	if tracecontext.FromContext(ctx) == "" {
		// 链路号：上下文已有就沿用（本地执行端已用同一个 RequestID 设过）；云函数入口没有，用触发的 RequestID。
		ctx = tracecontext.Start(ctx, requestID)
	}
	spaceID := h.spaceID()
	if spaceID == "" {
		return respond(false, "MOOX_SPACE_ID is required", nil)
	}
	if entry.IsZero() {
		entry = time.Now()
	}
	planned, err := plan.BuildRequests(spaceID, functionName, requestID, scheduled)
	if err != nil {
		return respond(false, err.Error(), nil)
	}
	planned = splitPlannedRequests(planned, MaxPlanItems)
	if h.PlanPeriodValid != nil {
		kept := planned[:0]
		for _, item := range planned {
			if h.PlanPeriodValid(plan.Market, item.Frequency, item.Period) {
				kept = append(kept, item)
			}
		}
		planned = kept
	}
	if len(planned) == 0 {
		return respond(true, "no_work", nil)
	}
	for index := range planned {
		planned[index].Request.FetchLimits = plan.Fetch.Limits()
	}
	planStart := time.Time{}
	if plan.Fetch.NotBeforeMS > 0 {
		planStart = scheduled.UTC().Truncate(time.Minute).Add(time.Duration(plan.Fetch.NotBeforeMS) * time.Millisecond)
	}
	effectiveStart := func(item PlannedRequest) time.Time {
		if item.EarliestStart.After(planStart) {
			return item.EarliestStart
		}
		return planStart
	}
	// 最早可取数时刻靠前的先执行（普通 K 线不被需定稿等待的 OKX 持仓量/多空比阻塞）；
	// 起取时刻相同时，普通 K 线批次一律先于持仓量/多空比批次（避免币安同刻 5m OI 挤掉 1h 普通 K 线），
	// 其次截止时间最近的先执行（短周期不被长周期占去预算），再按周期短优先。
	sort.SliceStable(planned, func(i, j int) bool {
		si, sj := effectiveStart(planned[i]), effectiveStart(planned[j])
		if !si.Equal(sj) {
			return si.Before(sj)
		}
		if planned[i].IsOI != planned[j].IsOI {
			return !planned[i].IsOI
		}
		if !planned[i].StorageDeadline.Equal(planned[j].StorageDeadline) {
			return planned[i].StorageDeadline.Before(planned[j].StorageDeadline)
		}
		return frequencyDuration(planned[i].Frequency) < frequencyDuration(planned[j].Frequency)
	})
	invocationHandler, gateway, closeGateway, err := h.prepareInvocation()
	if err != nil {
		return respond(false, err.Error(), nil)
	}
	// 关闭客户端的 defer 写在发送日志的 defer 之前：后者先执行，发送时客户端还在。
	defer closeGateway()
	defer h.sendLogsOnReturn(ctx, gateway)()
	for index := range planned {
		planned[index].Request.TimerLateMS = int(entry.Sub(scheduled).Milliseconds())
		planned[index].Request.EntryAt = entry
	}
	ctx = gatewayclient.WithCallMetadata(ctx, gatewayclient.CallMetadata{SpaceID: spaceID})
	results := make([]PlanRunResult, 0, len(planned))
	allSucceeded := true
	for index, item := range planned {
		result := PlanRunResult{Frequency: item.Frequency, Period: item.Period.Format(time.RFC3339)}
		now := time.Now()
		if h.Now != nil {
			now = h.Now()
		}
		if startAt := effectiveStart(item); !startAt.IsZero() {
			ref := now
			if index == 0 && h.Now == nil && entry.After(now) {
				ref = entry
			}
			if delay := startAt.Sub(ref); delay > 0 {
				if !startAt.Before(item.StorageDeadline) {
					result.Status, result.Message = "expired", "earliest start is not before the period deadline"
					results = append(results, result)
					allSucceeded = false
					continue
				}
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return respond(false, ctx.Err().Error(), results)
				}
				now = time.Now()
				if h.Now != nil {
					now = h.Now()
				}
			}
		}
		if !now.Before(item.StorageDeadline) {
			// 事件迟到到周期截止之后：Storage 会拒绝，数据交给补采，这里不再抓取。
			result.Status, result.Message = "expired", "event arrived after the period deadline"
			results = append(results, result)
			allSucceeded = false
			continue
		}
		runCtx, cancel := context.WithDeadline(ctx, item.StorageDeadline)
		closeAt := item.Period.Add(frequencyDuration(item.Frequency))
		runStarted := now
		response, runErr := invocationHandler.handleRequest(runCtx, item.Request)
		cancel()
		// 记录相对收盘时间的起止与截止，便于看出行情源延迟尖峰是否吃光了窗口。
		finished := time.Now()
		if h.Now != nil {
			finished = h.Now()
		}
		timing := fmt.Sprintf(" (start=%+dms end=%+dms deadline=%+dms after close)", runStarted.Sub(closeAt).Milliseconds(), finished.Sub(closeAt).Milliseconds(), item.StorageDeadline.Sub(closeAt).Milliseconds())
		switch {
		case runErr != nil:
			result.Status, result.Message = "failed", runErr.Error()
			allSucceeded = false
		case response == nil || !response.Success:
			result.Status = "failed"
			if response != nil {
				result.Message = response.Message + summarizeBatchFailures(response.Data) + timing
			}
			allSucceeded = false
		default:
			result.Status, result.Message = "succeeded", response.Message+summarizeBatchFailures(response.Data)+timing
			if response.Message == "partial_failed" {
				result.Status = "partial_failed"
				allSucceeded = false
			}
		}
		log.InfoContextf(ctx, "market_fetch_plan_run function=%s frequency=%s period=%s status=%s items=%d targets=%d message=%s",
			functionName, result.Frequency, result.Period, result.Status, len(item.Request.Items), len(item.Request.Targets), result.Message)
		results = append(results, result)
	}
	message := "succeeded"
	if !allSucceeded {
		message = "partial_failed"
	}
	return respond(allSucceeded, message, results)
}

// splitPlannedRequests 把条目超过 limit 的请求按条目切开（目标随条目走）：本地执行端一份计划包含一个市场的全部标的，
// 而单次请求的条目有上限；同一周期分几次部分提交，Storage 会把成功位图合并。
func splitPlannedRequests(planned []PlannedRequest, limit int) []PlannedRequest {
	var result []PlannedRequest
	for _, item := range planned {
		if len(item.Request.Items) <= limit {
			result = append(result, item)
			continue
		}
		for start := 0; start < len(item.Request.Items); start += limit {
			part := item
			part.Request.Items = append([]domain.CollectionItem(nil), item.Request.Items[start:min(start+limit, len(item.Request.Items))]...)
			instances := make(map[string]struct{}, len(part.Request.Items))
			for _, collection := range part.Request.Items {
				instances[collection.InstanceID] = struct{}{}
			}
			part.Request.Targets = nil
			for _, target := range item.Request.Targets {
				if _, ok := instances[target.InstanceID]; ok {
					part.Request.Targets = append(part.Request.Targets, target)
				}
			}
			part.Request.BatchID = fmt.Sprintf("%s#%d", item.Request.BatchID, start/limit)
			result = append(result, part)
		}
	}
	return result
}

// summarizeBatchFailures 把批次里失败条目的错误按（类型、摘要）归并，取出现最多的几类，
// 写进返回值与日志，方便从一次调用的结果直接看出失败原因。没有失败时返回空串。
func summarizeBatchFailures(data any) string {
	payload, ok := data.(*BatchCompleted)
	if !ok || payload == nil {
		return ""
	}
	counts := map[string]int{}
	for _, item := range payload.Items {
		if item.Outcome == string(domain.ItemOutcomeSuccess) {
			continue
		}
		summary := domain.TruncateText(item.ErrorSummary, 120)
		counts[item.Outcome+"/"+item.ErrorType+": "+summary]++
	}
	if len(counts) == 0 {
		return ""
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	if len(keys) > 3 {
		keys = keys[:3]
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s ×%d", key, counts[key]))
	}
	return " [" + strings.Join(parts, "; ") + "]"
}

// frequencyDuration 返回频率的名义时长，仅用于诊断信息里的相对时间。
func frequencyDuration(name string) time.Duration {
	frequency, err := marketdata.ParseFrequency(name)
	if err != nil {
		return 0
	}
	return frequency.NominalDuration()
}
