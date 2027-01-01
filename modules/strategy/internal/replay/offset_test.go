package replay

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/sim"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"

	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// offsetFakeClient 生成 1h@15m（或任意带偏移频率）的 View：行键落在 xx:15:00Z。
type offsetFakeClient struct {
	*fakeClient
	bar    frequency.Bar
	origin time.Time
}

func newOffsetFakeClient(t *testing.T, rawBar string) *offsetFakeClient {
	t.Helper()
	parsed, err := frequency.ParseBar(rawBar)
	require.NoError(t, err)
	baseOrigin := origin.Add(parsed.Offset)
	return &offsetFakeClient{
		fakeClient: &fakeClient{
			marketType:  "spot",
			indexedFrom: baseOrigin,
			indexedTo:   baseOrigin.Add(1000 * parsed.Base.Duration()),
		},
		bar:    parsed,
		origin: baseOrigin,
	}
}

func (f *offsetFakeClient) GetView(ctx context.Context, spaceID, datasetID string) (upstream.ViewInfo, error) {
	view, err := f.fakeClient.GetView(ctx, spaceID, datasetID)
	if err != nil {
		return view, err
	}
	view.Frequency = f.bar.String()
	return view, nil
}

func (f *offsetFakeClient) GetDataset(ctx context.Context, spaceID, datasetID string) (upstream.DatasetInfo, error) {
	ds, err := f.fakeClient.GetDataset(ctx, spaceID, datasetID)
	if err != nil {
		return ds, err
	}
	ds.Frequency = f.bar.String()
	return ds, nil
}

func (f *offsetFakeClient) QueryRows(_ context.Context, _ string, query upstream.Query) ([]frame.Row, uint64, error) {
	step := f.bar.Base.Duration()
	rows := make([]frame.Row, 0)
	for at := f.bar.Floor(query.Start); at.Before(query.End); at = at.Add(step) {
		if at.Before(query.Start) {
			continue
		}
		idx := int(at.Sub(f.origin) / step)
		if idx < 0 {
			continue
		}
		for _, subject := range query.Subjects {
			value := f.priceAt(subject.SubjectID, idx)
			values := map[string]float64{"close": value, "mom": value - f.priceAt(subject.SubjectID, idx-1)}
			rows = append(rows, frame.Row{SubjectID: subject.SubjectID, DataTime: at, SeriesTag: "venue:binance", Values: values})
		}
	}
	return rows, 1, nil
}

// offsetFakeEngine 模拟支持 1h@15m 的因子引擎现算会话；misaligned 为真时故意返回整点期次验证对齐拒绝。
type offsetFakeEngine struct {
	bar        frequency.Bar
	origin     time.Time
	data       *offsetFakeClient
	misaligned bool
	openReq    *factorpb.OpenReplayReq
	periods    []int64
	closed     int
}

func (e *offsetFakeEngine) OpenReplay(_ context.Context, req *factorpb.OpenReplayReq, _ ...client.Option) (*factorpb.OpenReplayRsp, error) {
	e.openReq = req
	from, err := time.Parse(time.RFC3339, req.GetFrom())
	if err != nil {
		return nil, err
	}
	to, err := time.Parse(time.RFC3339, req.GetTo())
	if err != nil {
		return nil, err
	}
	step := e.bar.Base.Duration()
	e.periods = nil
	if e.misaligned {
		// 故意返回整点而非 xx:15，测试 computeSource.adopt 拒绝未对齐周期。
		e.periods = []int64{from.Truncate(step).Unix()}
	} else {
		for at := from; at.Before(to); at = at.Add(step) {
			e.periods = append(e.periods, at.Unix())
		}
	}
	return &factorpb.OpenReplayRsp{
		RetInfo:     &commonpb.RetInfo{},
		ReplayId:    req.GetReplayId(),
		Subjects:    []string{"A", "B", "C"},
		PeriodTimes: e.periods,
		StepSeconds: int64(step / time.Second),
		Factors:     []*factorpb.ReplayFactor{{MemberKey: "mom", FactorId: "mom", Kind: "fixed", DefinitionHash: "sha256:mom", Outputs: []string{"mom"}}},
	}, nil
}

func (e *offsetFakeEngine) StepReplay(_ context.Context, req *factorpb.StepReplayReq, _ ...client.Option) (*factorpb.StepReplayRsp, error) {
	start := slices.Index(e.periods, req.GetPeriodTime())
	if start < 0 || req.GetPeriods() < 1 {
		return &factorpb.StepReplayRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: "周期不在回放区间内"}}, nil
	}
	step := e.bar.Base.Duration()
	count := min(int(req.GetPeriods()), len(e.periods)-start)
	rsp := &factorpb.StepReplayRsp{RetInfo: &commonpb.RetInfo{}}
	for i := start; i < start+count; i++ {
		at := time.Unix(e.periods[i], 0).UTC()
		idx := int(at.Sub(e.origin) / step)
		periodPB := &factorpb.ReplayPeriod{PeriodTime: e.periods[i]}
		for _, id := range []string{"A", "B", "C"} {
			v := e.data.priceAt(id, idx)
			periodPB.Rows = append(periodPB.Rows, &factorpb.ReplayRow{
				SubjectId: id,
				SeriesTag: "venue:binance",
				Values:    map[string]float64{"close": v, "mom": v - e.data.priceAt(id, idx-1)},
				AgeBars:   100,
			})
		}
		rsp.Periods = append(rsp.Periods, periodPB)
	}
	return rsp, nil
}

func (e *offsetFakeEngine) CloseReplay(_ context.Context, _ *factorpb.CloseReplayReq, _ ...client.Option) (*factorpb.CloseReplayRsp, error) {
	e.closed++
	return &factorpb.CloseReplayRsp{RetInfo: &commonpb.RetInfo{}, Closed: true}, nil
}

const offsetReplayDSL = `name: offset_replay_demo
bar: 1h@15m
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

// T7：View 来源回放与“因子现算”回放在 1h@15m 下每期 bar_end 都在 xx:15（含跨日 23:15 → 次日 00:15）。
func TestOffsetViewAndComputeReplayBarEndAtXX15(t *testing.T) {
	ctx := context.Background()
	start := origin.Add(22*time.Hour + 15*time.Minute) // 2026-09-01 22:15
	end := origin.Add(26*time.Hour + 15*time.Minute)   // 2026-09-02 02:15（共 4 根：22:15, 23:15, 00:15, 01:15）
	wantEnds := []time.Time{
		origin.Add(23*time.Hour + 15*time.Minute),
		origin.Add(24*time.Hour + 15*time.Minute),
		origin.Add(25*time.Hour + 15*time.Minute),
		origin.Add(26*time.Hour + 15*time.Minute),
	}

	// 1) View 来源回放
	viewClient := newOffsetFakeClient(t, "1h@15m")
	viewRepo := openStore(t)
	viewJob := store.Replay{
		ReplayID:  "replay-offset-view",
		DSLYaml:   offsetReplayDSL,
		DSLHash:   dsl.Hash([]byte(offsetReplayDSL)),
		Calendar:  period.DefaultCalendar,
		Bar:       "1h@15m",
		SpaceID:   "crypto",
		Tasks:     map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}},
		Input:     store.ReplayInputView,
		StartTime: start,
		EndTime:   end,
		Factors:   map[string]string{"mom": "sha256:mom|fixed"},
		CreatedAt: origin,
	}
	require.NoError(t, viewRepo.CreateReplay(ctx, viewJob))
	claimed, ok, err := viewRepo.ClaimNextReplay(ctx, origin)
	require.NoError(t, err)
	require.True(t, ok)

	viewRunner := &Runner{Store: viewRepo, Client: viewClient, Now: func() time.Time { return origin.Add(1000 * time.Hour) }}
	viewRunner.Execute(ctx, claimed)

	finished, err := viewRepo.GetReplay(ctx, viewJob.ReplayID)
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, finished.Status, "err=%s", finished.Error)
	var viewMetrics sim.Metrics
	require.NoError(t, json.Unmarshal(finished.MetricsJSON, &viewMetrics))
	require.Equal(t, 4, viewMetrics.OKBars)
	require.Equal(t, wantEnds[0], viewMetrics.FirstBarEnd)
	require.Equal(t, wantEnds[len(wantEnds)-1], viewMetrics.LastBarEnd)

	viewBars, total, err := viewRepo.ListReplayBars(ctx, viewJob.ReplayID, 0, 20, false)
	require.NoError(t, err)
	require.Equal(t, int64(4), total)
	for i, bar := range viewBars {
		require.Equal(t, store.StatusOK, bar.Status)
		require.Equal(t, wantEnds[i], bar.BarEndTime)
		require.Equal(t, 15, bar.BarEndTime.Minute())
	}

	// 2) 因子现算回放（input=compute）
	computeClient := newOffsetFakeClient(t, "1h@15m")
	computeEngine := &offsetFakeEngine{bar: computeClient.bar, origin: computeClient.origin, data: computeClient}
	computeRepo := openStore(t)
	computeJob := viewJob
	computeJob.ReplayID = "replay-offset-compute"
	computeJob.Input = store.ReplayInputCompute
	require.NoError(t, computeRepo.CreateReplay(ctx, computeJob))
	claimedCompute, ok, err := computeRepo.ClaimNextReplay(ctx, origin)
	require.NoError(t, err)
	require.True(t, ok)

	computeRunner := &Runner{Store: computeRepo, Client: computeClient, Engine: computeEngine, Now: func() time.Time { return origin.Add(1000 * time.Hour) }}
	computeRunner.Execute(ctx, claimedCompute)

	finishedCompute, err := computeRepo.GetReplay(ctx, computeJob.ReplayID)
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, finishedCompute.Status, "err=%s", finishedCompute.Error)
	require.NotNil(t, computeEngine.openReq)
	require.Equal(t, start.UTC().Format(time.RFC3339), computeEngine.openReq.GetFrom())
	require.Equal(t, end.UTC().Format(time.RFC3339), computeEngine.openReq.GetTo())
	require.Equal(t, 1, computeEngine.closed)

	computeBars, total, err := computeRepo.ListReplayBars(ctx, computeJob.ReplayID, 0, 20, false)
	require.NoError(t, err)
	require.Equal(t, int64(4), total)
	for i, bar := range computeBars {
		require.Equal(t, store.StatusOK, bar.Status)
		require.Equal(t, wantEnds[i], bar.BarEndTime)
		require.Equal(t, 15, bar.BarEndTime.Minute())
	}

	// 3) 因子现算引擎误返回整点期次时，必须按 1h@15m 对齐校验报错拒绝。
	badEngine := &offsetFakeEngine{bar: computeClient.bar, origin: computeClient.origin, data: computeClient, misaligned: true}
	badJob := computeJob
	badJob.ReplayID = "replay-offset-compute-misaligned"
	require.NoError(t, computeRepo.CreateReplay(ctx, badJob))
	claimedBad, ok, err := computeRepo.ClaimNextReplay(ctx, origin)
	require.NoError(t, err)
	require.True(t, ok)
	badRunner := &Runner{Store: computeRepo, Client: computeClient, Engine: badEngine, Now: func() time.Time { return origin.Add(1000 * time.Hour) }}
	badRunner.Execute(ctx, claimedBad)
	failedBad, err := computeRepo.GetReplay(ctx, badJob.ReplayID)
	require.NoError(t, err)
	require.Equal(t, store.ReplayFailed, failedBad.Status)
	require.Contains(t, failedBad.Error, "没有按 1h@15m 对齐")
}

// T7：策略池漂移回放（1h@15m + start/anchor 在 02:15）走 replay/pool.go 的 ParseBar，每期 bar_end 都在 xx:15。
func TestOffsetDriftPoolReplayBarEndAtXX15(t *testing.T) {
	ctx := context.Background()
	client := newOffsetFakeClient(t, "1h@15m")
	memberRaw := `name: a
bar: 1h@15m
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`
	memberStrategy, err := dsl.Parse([]byte(memberRaw))
	require.NoError(t, err)
	members := []input.PoolMemberDef{{ID: "a", StrategyID: "s_a", DSLYaml: memberRaw, DSLHash: dsl.Hash([]byte(memberRaw)), Strategy: memberStrategy}}

	start := origin.Add(2*time.Hour + 15*time.Minute) // 02:15
	poolRaw := `name: pool_offset
bar: 1h@15m
strategy_pool:
  members:
    - {id: a, strategy: s_a}
  allocation:
    method: drift
    ratios: {a: 1}
    start: "` + start.UTC().Format(time.RFC3339) + `"
    sides:
      long: {rebalance: periodic, period_bars: 2, anchor: "` + start.UTC().Format(time.RFC3339) + `"}
portfolio:
  leverage: 1
`
	poolStrategy, err := dsl.Parse([]byte(poolRaw))
	require.NoError(t, err)
	pooled, err := input.ResolvePool(ctx, client, "crypto", []string{"ftask_a"}, poolStrategy, members)
	require.NoError(t, err)
	membersJSON, err := pooled.MembersJSON()
	require.NoError(t, err)

	repo := openStore(t)
	job := store.Replay{
		ReplayID:    "replay-offset-pool",
		DSLYaml:     poolRaw,
		DSLHash:     dsl.Hash([]byte(poolRaw)),
		Calendar:    pooled.Resolved.Calendar,
		Bar:         pooled.Resolved.Bar,
		SpaceID:     "crypto",
		Tasks:       map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}},
		StartTime:   start,
		EndTime:     start.Add(3 * time.Hour),
		MembersJSON: membersJSON,
		Factors:     pooled.Resolved.Factors,
		CreatedAt:   origin,
	}
	require.NoError(t, repo.CreateReplay(ctx, job))
	claimed, ok, err := repo.ClaimNextReplay(ctx, origin)
	require.NoError(t, err)
	require.True(t, ok)

	runner := &Runner{Store: repo, Client: client, Now: func() time.Time { return origin.Add(1000 * time.Hour) }}
	runner.Execute(ctx, claimed)

	finished, err := repo.GetReplay(ctx, job.ReplayID)
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, finished.Status, "err=%s", finished.Error)
	bars, total, err := repo.ListReplayBars(ctx, job.ReplayID, 0, 20, false)
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	for i, bar := range bars {
		wantEnd := start.Add(time.Duration(i+1) * time.Hour)
		require.Equal(t, store.StatusOK, bar.Status)
		require.Equal(t, wantEnd, bar.BarEndTime)
		require.Equal(t, 15, bar.BarEndTime.Minute())
	}
	// 确认回放记录保存的 bar 是规范偏移写法。
	require.Equal(t, "1h@15m", finished.Bar)
}
