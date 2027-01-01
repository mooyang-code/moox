package rpc

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/replay"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/trigger"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

var (
	errNilRequest              = errors.New("请求不能为空")
	errDependenciesUnavailable = errors.New("Storage 与 Factor 依赖未配置")
)

func definitionProto(value store.Definition) *strategypb.Strategy {
	return &strategypb.Strategy{StrategyId: value.StrategyID, Name: value.Name, DslYaml: value.DSLYaml, DslHash: value.DSLHash, CreatedAt: millis(value.CreatedAt), UpdatedAt: millis(value.UpdatedAt)}
}

// baseInstanceProto 只做字段搬运，不填 pending_reason（要靠 Service 才能判断）：
// 返回实例的接口都走 Service.instanceProto，免得新接口漏填。
func baseInstanceProto(value store.Instance) *strategypb.StrategyInstance {
	return &strategypb.StrategyInstance{
		InstanceId: value.InstanceID, StrategyId: value.StrategyID, StrategyName: value.StrategyName, SpaceId: value.SpaceID, FactorTasks: value.FactorTasks,
		LogicalAccountId: dereference(value.LogicalAccountID), Enabled: value.Enabled, SessionId: dereference(value.SessionID),
		ResolvedJson: string(value.ResolvedJSON), Bar: resolvedBar(value.ResolvedJSON), Health: value.Health, CreatedAt: millis(value.CreatedAt), UpdatedAt: millis(value.UpdatedAt),
		ConfirmedAt: optionalMillis(value.ConfirmedAt),
	}
}

func resolvedBar(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var resolved struct {
		Bar string `json:"bar"`
	}
	if json.Unmarshal(raw, &resolved) != nil {
		return ""
	}
	return strings.TrimSpace(resolved.Bar)
}

func resultProto(value store.Result) *strategypb.StrategyResult {
	return &strategypb.StrategyResult{
		ResultId: value.ResultID, InstanceId: value.InstanceID, SessionId: value.SessionID,
		BarEndTime: millis(value.BarEndTime), ValidUntil: millis(value.ValidUntil),
		Status: value.Status, SkipReason: value.SkipReason, DslHash: value.DSLHash,
		Targets: targetProtos(value.TargetsJSON), SummaryJson: string(value.SummaryJSON), InputJson: string(value.InputJSON),
		PublishStatus: string(value.PublishStatus), CreatedAt: millis(value.CreatedAt),
		NextParamsJson: string(value.NextParamsJSON), ParamsError: value.ParamsError, ParamsDeliveredAt: optionalMillis(value.ParamsDeliveredAt),
	}
}

// optionalMillis 把可选时刻写成 Unix 毫秒，没有写 0。
func optionalMillis(value *time.Time) int64 {
	if value == nil {
		return 0
	}
	return millis(*value)
}

func targetProtos(raw json.RawMessage) []*strategypb.InstrumentWeight {
	targets, err := trigger.DecodeTargets(raw)
	if err != nil {
		return []*strategypb.InstrumentWeight{}
	}
	out := make([]*strategypb.InstrumentWeight, 0, len(targets))
	for _, target := range targets {
		out = append(out, &strategypb.InstrumentWeight{InstrumentId: target.InstrumentID, TargetWeight: target.TargetWeight, Market: target.Market, Hold: target.Hold})
	}
	return out
}

func itemProtos(items []store.ResultItem) []*strategypb.StrategyResultItem {
	out := make([]*strategypb.StrategyResultItem, 0, len(items))
	for _, item := range items {
		row := &strategypb.StrategyResultItem{RuleId: item.RuleID, InstrumentId: item.InstrumentID, Market: item.Market, Stage: item.Stage, Reason: item.Reason, Weight: dereference(item.Weight)}
		if item.Score != nil {
			row.Score = strconv.FormatFloat(*item.Score, 'g', -1, 64)
		}
		if item.Rank != nil {
			row.Rank = int32(*item.Rank)
		}
		if item.Scale != nil {
			row.Scale = strconv.FormatFloat(*item.Scale, 'g', -1, 64)
		}
		out = append(out, row)
	}
	return out
}

func replayProto(value store.Replay) *strategypb.Replay {
	fillMode := value.FillMode
	if fillMode == "" {
		fillMode = store.ReplayFillClose
	}
	replay := &strategypb.Replay{
		ReplayId: value.ReplayID, StrategyId: dereference(value.StrategyID), DslYaml: value.DSLYaml, SpaceId: value.SpaceID,
		StartTime: millis(value.StartTime), EndTime: millis(value.EndTime), SpotFeeBps: value.SpotFeeBps, SwapFeeBps: value.SwapFeeBps, SlippageBps: value.SlippageBps, RebalanceThreshold: value.RebalanceThreshold, FundingColumn: value.FundingColumn, Status: value.Status,
		MetricsJson: string(value.MetricsJSON), Error: value.Error, CreatedAt: millis(value.CreatedAt), UpdatedAt: millis(value.UpdatedAt),
		DslHash: value.DSLHash, InstanceId: dereference(value.InstanceID), SessionId: dereference(value.SessionID), Calendar: value.Calendar, Input: value.Input, ProgressTime: optionalMillis(value.ProgressTime),
		FillMode: fillMode, CompactBars: value.CompactBars, Pinned: value.Pinned,
	}
	if len(value.Tasks) > 0 {
		replay.Tasks = make(map[string]*strategypb.ReplayTask, len(value.Tasks))
		for market, task := range value.Tasks {
			replay.Tasks[market] = &strategypb.ReplayTask{FactorTaskId: task.FactorTaskID, DatasetId: task.DatasetID}
		}
	}
	return replay
}

func replayBarProto(value store.ReplayBar) *strategypb.ReplayBar {
	return &strategypb.ReplayBar{
		BarEndTime: millis(value.BarEndTime), Status: value.Status, Targets: targetProtos(value.TargetsJSON), PositionsJson: string(value.PositionsJSON), SummaryJson: string(value.SummaryJSON), ParamsJson: string(value.ParamsJSON),
		BarReturn: value.Return, Equity: value.Equity, Turnover: value.Turnover, Fee: value.Fee, SpotValue: value.SpotValue, SwapValue: value.SwapValue, SwapGrossValue: value.SwapGrossValue,
		Holdings: int32(value.Holdings), Frozen: int32(value.Frozen), SkipReason: value.SkipReason, Unfilled: int32(value.Unfilled), Liquidated: int32(value.Liquidated),
	}
}

// pageValues 返回页码与页大小（默认 1 / 20，上限 500）。
func pageValues(value *commonpb.Page) (int, int) {
	page, size := 1, 20
	if value != nil {
		if value.GetPage() > 0 {
			page = int(value.GetPage())
		}
		if value.GetSize() > 0 {
			size = int(value.GetSize())
		}
	}
	if size > 500 {
		size = 500
	}
	return page, size
}

// pageBounds 对内存中的列表分页。
func pageBounds(value *commonpb.Page, total int) (int, int, int, int) {
	page, size := pageValues(value)
	start := (page - 1) * size
	if start > total {
		start = total
	}
	end := min(start+size, total)
	return page, size, start, end
}

// pageResult 构造全仓统一的精确分页结果。
func pageResult(page, size int, total int64) *commonpb.PageResult {
	if total < 0 {
		total = 0
	}
	return &commonpb.PageResult{
		Page:       uint32(page),
		Size:       uint32(size),
		Total:      uint32(total),
		HasMore:    int64(page)*int64(size) < total,
		TotalState: commonpb.TotalState_EXACT,
	}
}

func dereference(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// replayInstrumentEventProto 把单标的仓位变动事件转为 RPC 消息。
func replayInstrumentEventProto(ev store.ReplayInstrumentEvent, barStart time.Time) *strategypb.ReplayInstrumentEvent {
	return &strategypb.ReplayInstrumentEvent{
		BarEndTime:   millis(ev.BarEndTime),
		BarStartTime: millis(barStart),
		Action:       ev.Action,
		PrevQuantity: ev.PrevQuantity,
		Quantity:     ev.Quantity,
		Price:        ev.Price,
		Value:        ev.Value,
	}
}

// replaySplitSegmentProto 把样本内/样本外单段绩效摘要转为 RPC 消息。
func replaySplitSegmentProto(seg sim.SplitSegment) *strategypb.ReplaySplitSegment {
	return &strategypb.ReplaySplitSegment{
		Bars:             int32(seg.Bars),
		OkBars:           int32(seg.OKBars),
		FirstBarEnd:      millis(seg.FirstBarEnd),
		LastBarEnd:       millis(seg.LastBarEnd),
		TotalReturn:      seg.TotalReturn,
		AnnualizedReturn: seg.AnnualizedReturn,
		MaxDrawdown:      seg.MaxDrawdown,
		SharpeRatio:      seg.SharpeRatio,
		DailySharpeRatio: seg.DailySharpeRatio,
		AverageTurnover:  seg.AverageTurnover,
	}
}

func compareCorrelationMatrixProto(mat replay.CompareCorrelationMatrix) *strategypb.CorrelationMatrix {
	rows := make([]*strategypb.CorrelationMatrixRow, len(mat.Rows))
	for i, row := range mat.Rows {
		cells := make([]*strategypb.CorrelationCell, len(row.Values))
		for j, v := range row.Values {
			cells[j] = &strategypb.CorrelationCell{Value: v}
		}
		rows[i] = &strategypb.CorrelationMatrixRow{
			ReplayId: row.ReplayID,
			Cells:    cells,
		}
	}
	return &strategypb.CorrelationMatrix{
		Samples:            int32(mat.Samples),
		MinSamples:         int32(mat.MinSamples),
		InsufficientSample: mat.InsufficientSample,
		Rows:               rows,
	}
}

func comparePortfolioStatsProto(st replay.ComparePortfolioStats) *strategypb.PortfolioComparisonStats {
	return &strategypb.PortfolioComparisonStats{
		TotalReturn:          st.TotalReturn,
		AnnualizedReturn:     st.AnnualizedReturn,
		AnnualizedVolatility: st.AnnualizedVolatility,
		DailySharpeRatio:     st.DailySharpeRatio,
		MaxDrawdown:          st.MaxDrawdown,
	}
}

func compareReplaysRspProto(res replay.CompareResult) *strategypb.CompareReplaysRsp {
	curveTimes := make([]int64, len(res.CurveTimes))
	for i, t := range res.CurveTimes {
		curveTimes[i] = millis(t)
	}
	items := make([]*strategypb.ReplayCompareSeries, len(res.Items))
	for i, item := range res.Items {
		items[i] = &strategypb.ReplayCompareSeries{
			ReplayId:               item.ReplayID,
			TotalReturn:            item.TotalReturn,
			AnnualizedReturn:       item.AnnualizedReturn,
			AnnualizedVolatility:   item.AnnualizedVolatility,
			DailySharpeRatio:       item.DailySharpeRatio,
			MaxDrawdown:            item.MaxDrawdown,
			CalmarRatio:            item.CalmarRatio,
			ExcessTotalReturn:      item.ExcessTotalReturn,
			ExcessAnnualizedReturn: item.ExcessAnnualizedReturn,
			TrackingError:          item.TrackingError,
			InformationRatio:       item.InformationRatio,
			CumulativeReturns:      item.CumulativeReturns,
			BankruptInOverlap:      item.BankruptInOverlap,
		}
	}
	var marginal *strategypb.MarginalContribution
	if res.Marginal != nil {
		marginal = &strategypb.MarginalContribution{
			NormalizedBaseWeights:            res.Marginal.NormalizedBaseWeights,
			CandidateId:                      res.Marginal.CandidateID,
			CandidateWeight:                  res.Marginal.CandidateWeight,
			Before:                           comparePortfolioStatsProto(res.Marginal.Before),
			After:                            comparePortfolioStatsProto(res.Marginal.After),
			DeltaTotalReturn:                 res.Marginal.DeltaTotalReturn,
			DeltaAnnualizedReturn:            res.Marginal.DeltaAnnualizedReturn,
			DeltaAnnualizedVolatility:        res.Marginal.DeltaAnnualizedVolatility,
			DeltaDailySharpeRatio:            res.Marginal.DeltaDailySharpeRatio,
			DeltaMaxDrawdown:                 res.Marginal.DeltaMaxDrawdown,
			CandidateBaseCorrelation:         res.Marginal.CandidateBaseCorrelation,
			CandidateBaseDownsideCorrelation: res.Marginal.CandidateBaseDownsideCorrelation,
			BaseDownsideSamples:              int32(res.Marginal.BaseDownsideSamples),
			Note:                             res.Marginal.Note,
		}
	}
	return &strategypb.CompareReplaysRsp{
		RetInfo:             success(),
		Calendar:            res.Calendar,
		AnnualizationDays:   int32(res.AnnualizationDays),
		OverlapDays:         int32(res.OverlapDays),
		OverlapStartTime:    millis(res.OverlapStartTime),
		OverlapEndTime:      millis(res.OverlapEndTime),
		CurveTimes:          curveTimes,
		Items:               items,
		FullCorrelation:     compareCorrelationMatrixProto(res.FullCorrelation),
		DownsideCorrelation: compareCorrelationMatrixProto(res.DownsideCorrelation),
		BenchmarkId:         res.BenchmarkID,
		Marginal:            marginal,
		Note:                res.Note,
	}
}

// millis 把时刻写成 RPC 里的 Unix 毫秒，零时间写 0。
func millis(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixMilli()
}
