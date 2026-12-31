package rpc

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/require"
)

func seedCompareReplay(t *testing.T, repo *store.Store, spaceID, id string, start time.Time, dailyRets []float64) {
	t.Helper()
	ctx := context.Background()
	end := start.AddDate(0, 0, len(dailyRets)+1)
	job := store.Replay{
		ReplayID:    id,
		DSLYaml:     "name: demo\nrules:\n  - id: r\n    type: rank\n    score: close\n    select: {top: 1}\n    weight: {total: 1}\n",
		DSLHash:     "sha256:" + id,
		Calendar:    period.DefaultCalendar,
		Bar:         "1d",
		SpaceID:     spaceID,
		Tasks:       map[string]store.ReplayTask{"spot": {FactorTaskID: "ft_1", DatasetID: "ds_1", ViewGeneration: "g1"}},
		Input:       store.ReplayInputView,
		FillMode:    store.ReplayFillClose,
		StartTime:   start,
		EndTime:     end,
		CreatedAt:   start,
		MetricsJSON: json.RawMessage(`{"initial_equity":100}`),
	}
	require.NoError(t, repo.CreateReplay(ctx, job))
	bars := make([]store.ReplayBar, len(dailyRets)+1)
	eq := 100.0
	bars[0] = store.ReplayBar{
		ReplayID:      id,
		BarEndTime:    start.Add(24 * time.Hour),
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{}`),
		SummaryJSON:   json.RawMessage(`{}`),
		ParamsJSON:    json.RawMessage(`{}`),
		Equity:        eq,
	}
	for i, r := range dailyRets {
		eq *= 1 + r
		bars[i+1] = store.ReplayBar{
			ReplayID:      id,
			BarEndTime:    start.AddDate(0, 0, i+2),
			Status:        "ok",
			TargetsJSON:   json.RawMessage(`[]`),
			PositionsJSON: json.RawMessage(`{}`),
			SummaryJSON:   json.RawMessage(`{}`),
			ParamsJSON:    json.RawMessage(`{}`),
			Return:        r,
			Equity:        eq,
		}
	}
	require.NoError(t, repo.AppendReplayChunk(ctx, id, bars, nil, end))
}

func TestCompareReplaysRPCFullFlowAndSpaceIsolation(t *testing.T) {
	h := newHarness(t)
	ctx := h.ctx
	repo := h.service.Store
	service := h.service
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	days := 65
	benchR := make([]float64, days)
	stratA := make([]float64, days)
	stratB := make([]float64, days)
	for i := 0; i < days; i++ {
		b := math.Sin(float64(i+1)*0.4) * 0.02
		if i%3 == 0 {
			b = -math.Abs(b) - 0.004
		}
		benchR[i] = b
		stratA[i] = b + 0.002 + 0.001*math.Cos(float64(i+1))
		stratB[i] = 0.0025 - 0.5*b
	}

	seedCompareReplay(t, repo, "crypto", "r_bench", start, benchR)
	seedCompareReplay(t, repo, "crypto", "r_a", start, stratA)
	seedCompareReplay(t, repo, "crypto", "r_b", start, stratB)
	seedCompareReplay(t, repo, "other_space", "r_foreign", start, stratA)

	// 1. 正常调用：逐字段核对共同区间、锚点时刻、双相关矩阵区分度、基准超额与跟踪误差/IR、以及边际贡献 Before vs After。
	rsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{
		ReplayIds:       []string{"r_a", "r_b", "r_bench"},
		BenchmarkId:     "r_bench",
		BaseWeights:     map[string]float64{"r_a": 3, "r_bench": 1},
		CandidateId:     "r_b",
		CandidateWeight: 0.25,
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, period.DefaultCalendar, rsp.GetCalendar())
	require.Equal(t, "r_bench", rsp.GetBenchmarkId())
	require.Equal(t, int32(days), rsp.GetOverlapDays())
	require.Equal(t, int32(365), rsp.GetAnnualizationDays())
	require.Len(t, rsp.GetCurveTimes(), days+1)
	require.Equal(t, rsp.GetOverlapStartTime(), rsp.GetCurveTimes()[0], "曲线首项必须对齐共同起点锚点时刻")
	require.Equal(t, rsp.GetOverlapEndTime(), rsp.GetCurveTimes()[days])
	require.Len(t, rsp.GetItems(), 3)
	require.False(t, rsp.GetItems()[0].GetBankruptInOverlap())

	// 核对 TrackingError 与 InformationRatio 均已正确透传且不互换（TrackingError 约数个百分点，IR > 1）。
	require.NotNil(t, rsp.GetItems()[0].TrackingError)
	require.NotNil(t, rsp.GetItems()[0].InformationRatio)
	require.Less(t, rsp.GetItems()[0].GetTrackingError(), 0.5)
	require.Greater(t, rsp.GetItems()[0].GetInformationRatio(), 1.0)
	require.NotNil(t, rsp.GetItems()[0].ExcessTotalReturn)
	require.NotNil(t, rsp.GetItems()[0].ExcessAnnualizedReturn)
	require.NotNil(t, rsp.GetItems()[2].TrackingError)
	require.Zero(t, rsp.GetItems()[2].GetTrackingError())
	require.Nil(t, rsp.GetItems()[2].InformationRatio)

	// 核对全样本与下跌日相关矩阵样本数不同（拦住 convert.go 错把全样本赋给下跌日）。
	require.False(t, rsp.GetFullCorrelation().GetInsufficientSample())
	require.Equal(t, int32(days), rsp.GetFullCorrelation().GetSamples())
	require.Equal(t, 1.0, rsp.GetFullCorrelation().GetRows()[0].GetCells()[0].GetValue())
	require.False(t, rsp.GetDownsideCorrelation().GetInsufficientSample())
	require.Less(t, rsp.GetDownsideCorrelation().GetSamples(), rsp.GetFullCorrelation().GetSamples())

	// 核对边际贡献：NormalizedBaseWeights 为 0.75/0.25，Before != After，Delta 严格等于 After - Before。
	mc := rsp.GetMarginal()
	require.NotNil(t, mc)
	require.Equal(t, "r_b", mc.GetCandidateId())
	require.InDelta(t, 0.25, mc.GetCandidateWeight(), 1e-8)
	require.InDelta(t, 0.75, mc.GetNormalizedBaseWeights()["r_a"], 1e-8)
	require.InDelta(t, 0.25, mc.GetNormalizedBaseWeights()["r_bench"], 1e-8)
	require.NotEqual(t, mc.GetBefore().GetTotalReturn(), mc.GetAfter().GetTotalReturn())
	require.InDelta(t, mc.GetAfter().GetTotalReturn()-mc.GetBefore().GetTotalReturn(), mc.GetDeltaTotalReturn(), 1e-7)
	require.NotNil(t, mc.DeltaDailySharpeRatio)
	require.InDelta(t, mc.GetAfter().GetDailySharpeRatio()-mc.GetBefore().GetDailySharpeRatio(), mc.GetDeltaDailySharpeRatio(), 2e-4)
	require.NotNil(t, mc.CandidateBaseCorrelation)
	require.NotNil(t, mc.CandidateBaseDownsideCorrelation)
	require.Greater(t, mc.GetBaseDownsideSamples(), int32(0))

	// 1b. 共同区间内爆仓：验证 BankruptInOverlap=true 正确透传到 RPC 响应。
	bkRets := make([]float64, 15)
	copy(bkRets, stratA[:14])
	bkRets[14] = -1.05
	seedCompareReplay(t, repo, "crypto", "r_bk", start, bkRets)
	bkRsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{ReplayIds: []string{"r_a", "r_bk"}})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, bkRsp.GetRetInfo().GetCode(), bkRsp.GetRetInfo().GetMsg())
	require.False(t, bkRsp.GetItems()[0].GetBankruptInOverlap())
	require.True(t, bkRsp.GetItems()[1].GetBankruptInOverlap())
	require.Nil(t, bkRsp.GetItems()[1].AnnualizedReturn)

	// 2. 跨空间隔离与不存在 ID：必须返回 INVALID_PARAM。
	foreignRsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{
		ReplayIds: []string{"r_a", "r_foreign"},
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, foreignRsp.GetRetInfo().GetCode())
	require.Contains(t, foreignRsp.GetRetInfo().GetMsg(), "不在当前空间")

	missingRsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{
		ReplayIds: []string{"r_a", "r_nonexistent"},
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_NOT_FOUND, missingRsp.GetRetInfo().GetCode())

	// 3. 参数校验：少于 2 条、超过 10 条、重复 ID 返回 INVALID_PARAM。
	shortRsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{ReplayIds: []string{"r_a"}})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, shortRsp.GetRetInfo().GetCode())

	tooMany := make([]string, 11)
	for i := range tooMany {
		tooMany[i] = "r_" + string(rune('a'+i))
	}
	overRsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{ReplayIds: tooMany})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, overRsp.GetRetInfo().GetCode())
	require.Contains(t, overRsp.GetRetInfo().GetMsg(), "最多支持对比 10 条")

	dupRsp, err := service.CompareReplays(ctx, &strategypb.CompareReplaysReq{ReplayIds: []string{"r_a", "r_a"}})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, dupRsp.GetRetInfo().GetCode())
}
