package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/internal/subjectsync"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/report"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	// DefaultStreamHeartbeatTimeout 是 collector-stream 心跳的超时：超过视为离线（用于运行状态、心跳中断关注项与切换前检查）。
	DefaultStreamHeartbeatTimeout = 180 * time.Second
	// DefaultStreamCommitReserveMS 是下发给 collector-stream 的提交预留（按周期提交 K 线时预留的时间）。
	DefaultStreamCommitReserveMS = 1000
	recentStreamPeriods          = 60
)

// StreamSettings 是推送采集的 Collector 侧配置（app.yaml 的 stream 段）。
type StreamSettings struct {
	HeartbeatTimeout time.Duration
	CommitReserveMS  int
}

// StreamService 实现 StreamCollector：collector-stream 的心跳、拉计划与周期统计上报。不设租约与写授权：
// 提交是幂等的，计划里的份就是唯一的“授权”。
type StreamService struct {
	pb.UnimplementedStreamCollector
	persistence *store.Store
	settings    StreamSettings
	metrics     *fetchplan.StreamMetrics
	syncer      SubjectSyncer
	// tradingStatus 在疑似下架触发的立即同步之后，对那个市场再检测一次交易状态，让停牌分钟级生效（可为空）。
	tradingStatus TradingStatusRunner
	// attention 上报推送连续缺失（stream_periods_missing，见 stream_attention.go；可为空）。
	attention *report.Attention
	// systemPaused 判断模块是否处于暂停阶段（恢复追赶不算，那时推送采集照常跑）；为真时下发空计划。
	systemPaused func() bool
	// periodGap 在某一期没提交成功或缺了标的（不含疑似下架）时调用，立即补这一期（可为空）。
	// 不等自动补采每 5 分钟一次的扫描：链路一时超时后，这一期在几秒内就由补采补齐。
	periodGap func(spaceID, datasetID, frequency string, period time.Time)
	// fundingFix 在收到 collector-stream 上报的资金费复核更正时调用，按受影响的 K 线建强制补采作业（可为空）。
	fundingFix func(spaceID string, fixes []marketfetch.FundingFix)
	now        func() time.Time

	mu      sync.Mutex
	recent  map[string][]*pb.StreamPeriodStat
	streaks map[string]int
	syncing map[string]bool
}

// NewStreamService 构造服务；syncer 用于疑似下架时立即同步标签（可为空）。
func NewStreamService(persistence *store.Store, settings StreamSettings, metrics *fetchplan.StreamMetrics, syncer SubjectSyncer) *StreamService {
	if settings.HeartbeatTimeout <= 0 {
		settings.HeartbeatTimeout = DefaultStreamHeartbeatTimeout
	}
	if settings.CommitReserveMS <= 0 {
		settings.CommitReserveMS = DefaultStreamCommitReserveMS
	}
	return &StreamService{persistence: persistence, settings: settings, metrics: metrics, syncer: syncer, now: time.Now,
		recent: map[string][]*pb.StreamPeriodStat{}, streaks: map[string]int{}, syncing: map[string]bool{}}
}

// streamWorkerStatus 是 t_collector_stream_workers.c_status 的内容。
type streamWorkerStatus struct {
	Version       string                 `json:"version,omitempty"`
	ClockOffsetMS int64                  `json:"clock_offset_ms"`
	Conns         []*pb.StreamConnStatus `json:"conns,omitempty"`
}

func normalizeSpace(spaceID string) string { return strings.ToLower(strings.TrimSpace(spaceID)) }

// SetSystemPaused 注入模块暂停判断；暂停期间对推送采集下发空计划，恢复追赶期间照常下发。
func (s *StreamService) SetSystemPaused(fn func() bool) { s.systemPaused = fn }

// SetPeriodGapHandler 注入单期缺口的立即补采；回调必须很快返回（耗时的工作自己放到协程里）。
func (s *StreamService) SetPeriodGapHandler(fn func(spaceID, datasetID, frequency string, period time.Time)) {
	s.periodGap = fn
}

// SetFundingFixHandler 注入资金费复核更正的处理回调；回调必须很快返回（耗时的工作自己放到协程里）。
func (s *StreamService) SetFundingFixHandler(fn func(spaceID string, fixes []marketfetch.FundingFix)) {
	s.fundingFix = fn
}

// planState 返回该空间此刻要求 collector-stream 应用的计划版本与各项。
func (s *StreamService) planState(ctx context.Context, spaceID string) (int64, []fetchplan.StreamPlanItem, error) {
	plans := s.persistence.FetchPlans()
	open, err := plans.Open(ctx, spaceID)
	if err != nil {
		return 0, nil, err
	}
	applied, err := plans.LatestApplied(ctx, spaceID)
	if err != nil {
		return 0, nil, err
	}
	paused, err := plans.PausedSpaces(ctx)
	if err != nil {
		return 0, nil, err
	}
	isPaused := paused[spaceID] || (s.systemPaused != nil && s.systemPaused())
	return fetchplan.StreamPlanState(open, applied, isPaused)
}

// StreamHeartbeat 记录心跳与已应用的计划版本，返回最新版本。
func (s *StreamService) StreamHeartbeat(ctx context.Context, req *pb.StreamHeartbeatReq) (*pb.StreamHeartbeatRsp, error) {
	spaceID := normalizeSpace(req.GetSpaceId())
	if spaceID == "" || strings.TrimSpace(req.GetInstanceId()) == "" {
		return &pb.StreamHeartbeatRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "space_id 与 instance_id 必填")}, nil
	}
	now := s.now().UTC()
	offset := time.Duration(0)
	if req.GetSentAt() > 0 {
		offset = time.UnixMilli(req.GetSentAt()).Sub(now)
	}
	status := streamWorkerStatus{Version: req.GetVersion(), ClockOffsetMS: offset.Milliseconds(), Conns: req.GetConns()}
	if err := s.persistence.StreamWorkers().Heartbeat(ctx, store.StreamWorker{SpaceID: spaceID, InstanceID: req.GetInstanceId(), AppliedPlanID: req.GetAppliedPlanId(), Status: mustMarshal(status), HeartbeatAt: now}); err != nil {
		return &pb.StreamHeartbeatRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
	}
	reconnects := map[[2]string]int64{}
	for _, conn := range req.GetConns() {
		reconnects[[2]string{conn.GetMarket(), conn.GetFrequency()}] += conn.GetReconnects()
	}
	s.metrics.ObserveHeartbeat(spaceID, now, offset, reconnects)
	id, _, err := s.planState(ctx, spaceID)
	if err != nil {
		return &pb.StreamHeartbeatRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
	}
	return &pb.StreamHeartbeatRsp{RetInfo: retOK(), PlanId: id, ServerTime: now.UnixMilli(), CommitReserveMs: int32(s.settings.CommitReserveMS)}, nil
}

// PullStreamPlan 返回分给推送与本地执行端的计划项。
func (s *StreamService) PullStreamPlan(ctx context.Context, req *pb.PullStreamPlanReq) (*pb.PullStreamPlanRsp, error) {
	spaceID := normalizeSpace(req.GetSpaceId())
	if spaceID == "" {
		return &pb.PullStreamPlanRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "space_id 必填")}, nil
	}
	id, items, err := s.planState(ctx, spaceID)
	if err != nil {
		return &pb.PullStreamPlanRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
	}
	rsp := &pb.PullStreamPlanRsp{RetInfo: retOK(), PlanId: id, CommitReserveMs: int32(s.settings.CommitReserveMS)}
	market := strings.ToLower(strings.TrimSpace(req.GetMarket()))
	for _, item := range items {
		if market != "" && !strings.EqualFold(item.Market, market) {
			continue
		}
		raw, err := json.Marshal(item.Plan)
		if err != nil {
			return &pb.PullStreamPlanRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
		}
		rsp.Items = append(rsp.Items, &pb.StreamPlanItem{Name: item.Name, Executor: item.Executor, Market: item.Market, PlanJson: string(raw)})
	}
	return rsp, nil
}

// ReportStreamPeriods 把周期统计记进指标与最近记录（不落库）；带疑似下架的标的时立即同步相应市场的自动标签。
func (s *StreamService) ReportStreamPeriods(ctx context.Context, req *pb.ReportStreamPeriodsReq) (*pb.ReportStreamPeriodsRsp, error) {
	spaceID := normalizeSpace(req.GetSpaceId())
	if spaceID == "" {
		return &pb.ReportStreamPeriodsRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "space_id 必填")}, nil
	}
	var gaps []*pb.StreamPeriodStat
	s.mu.Lock()
	for _, period := range req.GetPeriods() {
		key := strings.Join([]string{spaceID, period.GetMarket(), period.GetFrequency(), period.GetDatasetId()}, "|")
		if period.GetMissing()-period.GetSuspected() > 0 || !period.GetCommitted() {
			s.streaks[key]++
			gaps = append(gaps, period)
		} else {
			s.streaks[key] = 0
		}
		s.metrics.ObservePeriod(spaceID, fetchplan.StreamPeriodObservation{
			Market: period.GetMarket(), DatasetID: period.GetDatasetId(), Frequency: period.GetFrequency(), Expected: int(period.GetExpected()), Arrived: int(period.GetArrived()),
			Missing: int(period.GetMissing()), Suspected: int(period.GetSuspected()), Committed: period.GetCommitted(),
			CommitDone: time.Duration(period.GetCommitDoneMs()) * time.Millisecond,
		})
		recent := append(s.recent[spaceID], period)
		if len(recent) > recentStreamPeriods {
			recent = recent[len(recent)-recentStreamPeriods:]
		}
		s.recent[spaceID] = recent
	}
	s.publishMissingLocked()
	markets := map[string][]string{}
	for _, suspect := range req.GetSuspects() {
		markets[suspect.GetMarket()] = append(markets[suspect.GetMarket()], suspect.GetSubjectId()+"（"+suspect.GetReason()+"）")
	}
	s.mu.Unlock()
	if s.periodGap != nil {
		for _, period := range gaps {
			s.periodGap(spaceID, period.GetDatasetId(), period.GetFrequency(), time.Unix(period.GetPeriod(), 0).UTC())
		}
	}
	for market, subjects := range markets {
		log.WarnContextf(ctx, "collector-stream suspects delisted subjects space=%s market=%s subjects=%s", spaceID, market, strings.Join(subjects, ","))
		s.syncMarket(spaceID, market)
	}
	if len(req.GetFundingFixes()) > 0 {
		fixes := make([]marketfetch.FundingFix, 0, len(req.GetFundingFixes()))
		byMarket := map[string]int{}
		for _, item := range req.GetFundingFixes() {
			market := strings.ToLower(strings.TrimSpace(item.GetMarket()))
			symbol := strings.ToUpper(strings.TrimSpace(item.GetProviderSymbol()))
			if market == "" || symbol == "" || item.GetHour() <= 0 || item.GetUpdatedAt() <= 0 {
				log.WarnContextf(ctx, "collector-stream ignored invalid funding fix space=%s market=%q symbol=%q hour=%d updated_at=%d",
					spaceID, item.GetMarket(), item.GetProviderSymbol(), item.GetHour(), item.GetUpdatedAt())
				continue
			}
			fix := marketfetch.FundingFix{
				Market:         market,
				ProviderSymbol: symbol,
				Hour:           time.UnixMilli(item.GetHour()).UTC(),
				UpdatedAt:      time.UnixMilli(item.GetUpdatedAt()).UTC(),
				OldValue:       item.GetOldValue(),
				NewValue:       item.GetNewValue(),
				OldCount:       item.GetOldCount(),
				NewCount:       item.GetNewCount(),
			}
			fixes = append(fixes, fix)
			byMarket[market]++
			log.InfoContextf(ctx, "collector-stream funding fix received space=%s market=%s symbol=%s hour=%s old=%.12g new=%.12g old_count=%d new_count=%d",
				spaceID, fix.Market, fix.ProviderSymbol, fix.Hour.Format(time.RFC3339), fix.OldValue, fix.NewValue, fix.OldCount, fix.NewCount)
		}
		for market, count := range byMarket {
			s.metrics.ObserveFundingFixes(spaceID, market, count)
		}
		if s.fundingFix != nil && len(fixes) > 0 {
			s.fundingFix(spaceID, fixes)
		}
	}
	return &pb.ReportStreamPeriodsRsp{RetInfo: retOK()}, nil
}

// SetTradingStatus 注入交易状态检测。
func (s *StreamService) SetTradingStatus(runner TradingStatusRunner) { s.tradingStatus = runner }

// syncMarket 在后台立即同步一个行情市场（市场键 <数据源>-<品种>）的自动标签（等同 SyncSubjects，不等 cron），
// 之后再检测一次它的交易状态；只动这一家数据源的标签。同一市场同一时间只跑一次。
func (s *StreamService) syncMarket(spaceID, market string) {
	source, marketType, ok := marketfetch.ParseMarketKey(market)
	if s.syncer == nil || !ok {
		return
	}
	key := spaceID + "|" + market
	s.mu.Lock()
	if s.syncing[key] {
		s.mu.Unlock()
		return
	}
	s.syncing[key] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.syncing, key)
			s.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), subjectSyncTimeout)
		defer cancel()
		// 标签同步失败或正忙（ErrBusy）时也要检测：用 defer 放在任何 return 之后执行。
		defer func() {
			if s.tradingStatus == nil {
				return
			}
			if err := s.tradingStatus.Run(ctx, spaceID, source, marketType); err != nil {
				log.WarnContextf(ctx, "collector-stream suspect triggered trading status space=%s market=%s: %v", spaceID, market, err)
			}
		}()
		report, err := s.syncer.SyncNow(ctx, subjectsync.Filter{SpaceID: spaceID, MarketType: marketType, Source: source}, false)
		if err != nil {
			log.WarnContextf(ctx, "collector-stream suspect triggered subject sync failed space=%s market=%s: %v", spaceID, market, err)
			return
		}
		for _, tag := range report.Tags {
			log.InfoContextf(ctx, "collector-stream suspect triggered subject sync space=%s tag=%s status=%s subjects=%d %s", spaceID, tag.TagID, tag.Status, tag.Subjects, tag.Message)
		}
	}()
}

// WorkerStatus 返回该空间 collector-stream 实例的状态；没有实例时返回 nil。
func (s *StreamService) WorkerStatus(ctx context.Context, spaceID string) (*pb.StreamWorkerStatus, error) {
	spaceID = normalizeSpace(spaceID)
	worker, err := s.persistence.StreamWorkers().Get(ctx, spaceID)
	if err != nil || worker == nil {
		return nil, err
	}
	online := s.now().Sub(worker.HeartbeatAt) <= s.settings.HeartbeatTimeout
	var status streamWorkerStatus
	_ = json.Unmarshal([]byte(worker.Status), &status)
	result := &pb.StreamWorkerStatus{InstanceId: worker.InstanceID, Online: online, HeartbeatAt: unixMillis(worker.HeartbeatAt), AppliedPlanId: worker.AppliedPlanID,
		Conns: status.Conns, ClockOffsetMs: status.ClockOffsetMS, Version: status.Version}
	s.mu.Lock()
	recent := append([]*pb.StreamPeriodStat(nil), s.recent[spaceID]...)
	s.mu.Unlock()
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].GetPeriod() > recent[j].GetPeriod() })
	if len(recent) > 20 {
		recent = recent[:20]
	}
	result.Recent = recent
	return result, nil
}

// Online 判断该空间的 collector-stream 心跳在超时之内。
func (s *StreamService) Online(ctx context.Context, spaceID string) (bool, error) {
	status, err := s.WorkerStatus(ctx, spaceID)
	if err != nil {
		return false, err
	}
	return status != nil && status.GetOnline(), nil
}

func mustMarshal(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("marshal %T: %v", value, err))
	}
	return string(raw)
}
