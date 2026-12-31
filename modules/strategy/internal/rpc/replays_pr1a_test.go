package rpc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/require"
	trpc "trpc.group/trpc-go/trpc-go"
)

func TestEvaluateReplaySplitRPC(t *testing.T) {
	h := newHarness(t)
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	job := store.Replay{
		ReplayID:    "rp_split_1",
		DSLYaml:     "name: test\n",
		DSLHash:     "hash1",
		Calendar:    period.DefaultCalendar,
		Bar:         "1d",
		SpaceID:     "crypto",
		Tasks:       map[string]store.ReplayTask{"spot": {FactorTaskID: "ft1", DatasetID: "ds1", ViewGeneration: "g1"}},
		Input:       store.ReplayInputView,
		FillMode:    store.ReplayFillClose,
		StartTime:   origin,
		EndTime:     origin.AddDate(0, 0, 20),
		CreatedAt:   origin,
		Factors:     map[string]string{},
		MetricsJSON: json.RawMessage(`{"initial_equity":1}`),
	}
	require.NoError(t, h.service.Store.CreateReplay(h.ctx, job))
	_, ok, err := h.service.Store.ClaimNextReplay(h.ctx, origin)
	require.NoError(t, err)
	require.True(t, ok)

	bars := make([]store.ReplayBar, 20)
	eq := 1.0
	for i := range bars {
		r := 0.01 + float64(i%3)*0.002
		if i >= 12 {
			r = 0.005 + float64(i%2)*0.003
		}
		eq *= 1 + r
		bars[i] = store.ReplayBar{
			ReplayID:      job.ReplayID,
			BarEndTime:    origin.AddDate(0, 0, i+1),
			Status:        "ok",
			TargetsJSON:   json.RawMessage(`[]`),
			PositionsJSON: json.RawMessage(`{}`),
			SummaryJSON:   json.RawMessage(`{}`),
			ParamsJSON:    json.RawMessage(`{}`),
			Return:        r,
			Equity:        eq,
			Turnover:      0.15,
		}
	}
	require.NoError(t, h.service.Store.AppendReplayChunk(h.ctx, job.ReplayID, bars, nil, origin))
	require.NoError(t, h.service.Store.FinishReplay(h.ctx, job.ReplayID, store.ReplaySucceeded, json.RawMessage(`{"initial_equity":1,"bars":20}`), "", origin))

	// 1. 正常切分：前 12 根 IS，后 8 根 OOS。
	splitAt := bars[11].BarEndTime
	rsp, err := h.service.EvaluateReplaySplit(h.ctx, &strategypb.EvaluateReplaySplitReq{
		ReplayId:  job.ReplayID,
		SplitTime: splitAt.UnixMilli(),
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, int32(12), rsp.GetInSample().GetBars())
	require.Equal(t, int32(8), rsp.GetOutOfSample().GetBars())
	require.NotNil(t, rsp.SharpeConsistency)
	require.NotNil(t, rsp.DailySharpeConsistency)
	compounded := (1+rsp.GetInSample().GetTotalReturn())*(1+rsp.GetOutOfSample().GetTotalReturn()) - 1
	require.InDelta(t, eq-1, compounded, 1e-7)

	// 2. 越界切分时刻返回 INVALID_PARAM。
	badSplit, err := h.service.EvaluateReplaySplit(h.ctx, &strategypb.EvaluateReplaySplitReq{
		ReplayId:  job.ReplayID,
		SplitTime: bars[19].BarEndTime.UnixMilli(),
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, badSplit.GetRetInfo().GetCode())

	// 3. 缺少 split_time 返回 INVALID_PARAM。
	zeroSplit, err := h.service.EvaluateReplaySplit(h.ctx, &strategypb.EvaluateReplaySplitReq{
		ReplayId: job.ReplayID,
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, zeroSplit.GetRetInfo().GetCode())

	// 4. 跨空间访问被拒绝。
	otherCtx := trpc.BackgroundContext()
	trpc.SetMetaData(otherCtx, "x-space-id", []byte("stockcn"))
	otherRsp, err := h.service.EvaluateReplaySplit(otherCtx, &strategypb.EvaluateReplaySplitReq{
		ReplayId:  job.ReplayID,
		SplitTime: splitAt.UnixMilli(),
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, otherRsp.GetRetInfo().GetCode())

	// 5. 空请求返回 INVALID_PARAM。
	nilRsp, err := h.service.EvaluateReplaySplit(h.ctx, nil)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, nilRsp.GetRetInfo().GetCode())
}
