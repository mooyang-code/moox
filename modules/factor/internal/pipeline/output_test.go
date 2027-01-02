package pipeline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"github.com/stretchr/testify/require"
)

func TestAssembleKeepsOnlyTargetRange(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	factor := testPipelineFactor("momentum", domain.FactorTypeTimeSeries, 2, false)
	plan := computePlan(target, []domain.FactorDef{factor}, []string{"BTC"})
	loaded := framesFor([]string{"BTC"}, target)
	loaded.Frames["BTC"].Rows = append(loaded.Frames["BTC"].Rows, []any{target.Add(-time.Minute), "venue:binance", int64(9)})
	computation := successfulComputation(factor, []string{"data_time", "series_tag", factor.Outputs[0]}, [][]any{
		{target.Add(-time.Minute), "venue:binance", 11.0}, {target, "venue:binance", 12.0},
	})
	rows, _, err := NewRunner(&outputStore{}, nil, periodclock.Continuous{}, Config{}).AssembleWithReport(plan, loaded, computation)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, target, rows[0].DataTime)
}

func TestAssembleCarriesSourceColumnsOnSourceTagRows(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	factor := testPipelineFactor("momentum", domain.FactorTypeTimeSeries, 2, false)
	plan := computePlan(target, []domain.FactorDef{factor}, []string{"BTC"})
	plan.CarryColumns = append(plan.CarryColumns, "volume")
	loaded := framesFor([]string{"BTC"}, target)
	loaded.Frames["BTC"].Columns = append(loaded.Frames["BTC"].Columns, "volume")
	loaded.Frames["BTC"].Rows[0] = append(loaded.Frames["BTC"].Rows[0], int64(42))
	computation := successfulComputation(factor, []string{"data_time", "series_tag", factor.Outputs[0]}, [][]any{{target, "venue:binance", 12.0}})
	rows, _, err := NewRunner(&outputStore{}, nil, periodclock.Continuous{}, Config{}).AssembleWithReport(plan, loaded, computation)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"close": 10.0, "volume": int64(42), factor.Outputs[0]: 12.0}, rows[0].Fields, "只有固定成员时不写 __params")
}

func TestAssembleDerivedTagWritesFactorColumnsOnly(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	factor := testPipelineFactor("spread", domain.FactorTypeCrossSection, 2, true)
	factor.Outputs = []string{"spread"}
	plan := computePlan(target, []domain.FactorDef{factor}, []string{"BTC"})
	loaded := framesFor([]string{"BTC"}, target)
	computation := Computation{
		Results:      map[string]map[string]ItemResult{factor.FactorID: {"": {Member: factor.FactorID, Columns: []string{"data_time", "series_tag", "subject_id", "spread"}, Rows: [][]any{{target, "binance-okx", "BTC", 1.5}}}}},
		FactorStates: map[string]storageio.FactorState{factor.FactorID: {FactorID: factor.FactorID, Status: "complete", SourceHash: factor.SpecHash}},
	}
	rows, _, err := NewRunner(&outputStore{}, nil, periodclock.Continuous{}, Config{}).AssembleWithReport(plan, loaded, computation)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	var derived storageio.ResultRow
	for _, row := range rows {
		if row.SeriesTag == "binance-okx" {
			derived = row
		}
	}
	require.Equal(t, map[string]any{"spread": 1.5}, derived.Fields)
}

func TestAssembleFailedFactorWritesNull(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	factor := testPipelineFactor("momentum", domain.FactorTypeTimeSeries, 2, false)
	plan := computePlan(target, []domain.FactorDef{factor}, []string{"BTC"})
	loaded := framesFor([]string{"BTC"}, target)
	computation := Computation{Results: map[string]map[string]ItemResult{factor.FactorID: {"BTC": {Member: factor.FactorID, Err: errors.New("compute failed")}}}, FactorStates: map[string]storageio.FactorState{factor.FactorID: {FactorID: factor.FactorID, Status: "degraded"}}}
	rows, _, err := NewRunner(&outputStore{}, nil, periodclock.Continuous{}, Config{}).AssembleWithReport(plan, loaded, computation)
	require.NoError(t, err)
	require.Contains(t, rows[0].Fields, factor.Outputs[0])
	require.Nil(t, rows[0].Fields[factor.Outputs[0]])
}

func TestAssembleNaNAndInfBecomeNull(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	factor := testPipelineFactor("momentum", domain.FactorTypeTimeSeries, 2, false)
	plan := computePlan(target, []domain.FactorDef{factor}, []string{"BTC"})
	loaded := framesFor([]string{"BTC"}, target)
	computation := successfulComputation(factor, []string{"data_time", "series_tag", factor.Outputs[0]}, [][]any{{target, "venue:binance", math.NaN()}})
	rows, _, err := NewRunner(&outputStore{}, nil, periodclock.Continuous{}, Config{}).AssembleWithReport(plan, loaded, computation)
	require.NoError(t, err)
	require.Nil(t, rows[0].Fields[factor.Outputs[0]])
}

func TestAssembleRecalcWritesOnlySelectedFactors(t *testing.T) {
	target := time.Date(2026, 10, 4, 0, 10, 0, 0, time.UTC)
	selected := testPipelineFactor("selected", domain.FactorTypeTimeSeries, 2, false)
	unselected := testPipelineFactor("unselected", domain.FactorTypeTimeSeries, 2, false)
	plan := computePlan(target, []domain.FactorDef{selected}, []string{"BTC"})
	plan.Mode = ModeRecalc
	loaded := framesFor([]string{"BTC"}, target)
	computation := successfulComputation(selected, []string{"data_time", "series_tag", selected.Outputs[0]}, [][]any{{target, "venue:binance", 1.0}})
	computation.FactorStates[unselected.FactorID] = storageio.FactorState{MemberKey: unselected.FactorID, FactorID: unselected.FactorID, Status: "complete"}
	rows, _, err := NewRunner(&outputStore{}, nil, periodclock.Continuous{}, Config{}).AssembleWithReport(plan, loaded, computation)
	require.NoError(t, err)
	require.NotContains(t, rows[0].Fields, unselected.Outputs[0])
}

func TestWriteBatchesRows(t *testing.T) {
	store := &outputStore{}
	rows := make([]storageio.ResultRow, 2500)
	for i := range rows {
		rows[i] = storageio.ResultRow{SubjectID: "BTC", DataTime: time.Unix(int64(i+1), 0).UTC(), Fields: map[string]any{"close": i}}
	}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	require.NoError(t, runner.Write(context.Background(), Plan{Task: domain.FactorTask{TaskID: "set", SpaceID: "crypto", ResultDatasetID: "dataset_factor_bars"}}, time.Unix(10000, 0), rows, 1000))
	require.Len(t, store.writeCalls, 3)
	require.Len(t, store.writeCalls[0].rows, 1000)
	require.Len(t, store.writeCalls[2].rows, 500)
}

func TestWriteRetriesTransientThenReturnsErrInfra(t *testing.T) {
	store := &outputStore{writeErr: fmt.Errorf("%w: write unavailable", storageio.ErrInfra)}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	err := runner.Write(context.Background(), Plan{Task: domain.FactorTask{TaskID: "set", SpaceID: "crypto", ResultDatasetID: "dataset_factor_bars"}}, time.Unix(10000, 0), []storageio.ResultRow{{SubjectID: "BTC", DataTime: time.Unix(10000, 0), Fields: map[string]any{"close": 1}}}, 1000)
	require.ErrorIs(t, err, storageio.ErrInfra)
	require.Len(t, store.writeCalls, 3)
}

func TestWritePermanentErrorIsNotRetriedNorInfra(t *testing.T) {
	store := &outputStore{writeErr: errors.New("column circulating_supply is not defined")}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	err := runner.Write(context.Background(), Plan{Task: domain.FactorTask{TaskID: "set", SpaceID: "crypto", ResultDatasetID: "dataset_factor_bars"}}, time.Unix(10000, 0), []storageio.ResultRow{{SubjectID: "BTC", DataTime: time.Unix(10000, 0), Fields: map[string]any{"close": 1}}}, 1000)
	require.Error(t, err)
	require.False(t, errors.Is(err, storageio.ErrInfra))
	require.Len(t, store.writeCalls, 1)
}

// 1D-7：写入前、避让窗口等待期间或重试退避期间收到 ctx 取消，绝不能包成 storageio.ErrInfra（否则触发补算分块退避重试）。
func TestWriteCancellationIsNotWrappedAsErrInfra(t *testing.T) {
	plan := Plan{Task: domain.FactorTask{TaskID: "set", SpaceID: "crypto", ResultDatasetID: "dataset_factor_bars"}}
	rows := []storageio.ResultRow{{SubjectID: "BTC", DataTime: time.Unix(10000, 0), Fields: map[string]any{"close": 1}}}

	// 1. 进入前已取消。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	store := &outputStore{}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	err := runner.Write(canceled, plan, time.Unix(10000, 0), rows, 1000)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, errors.Is(err, storageio.ErrInfra), "取消错误绝不能包成 ErrInfra")
	require.Empty(t, store.writeCalls)

	// 2. 避让窗口（avoidwindow.WaitContext）等待期间被取消。
	spec, err := avoidwindow.Parse("1m")
	require.NoError(t, err)
	avoidCtx, cancelAvoid := context.WithCancel(avoidwindow.WithSpec(context.Background(), spec))
	cancelAvoid()
	err = runner.Write(avoidCtx, plan, time.Unix(10000, 0), rows, 1000)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, errors.Is(err, storageio.ErrInfra))
	require.Empty(t, store.writeCalls)

	// 3. 重试退避等待期间被取消。
	retryStore := &outputStore{writeErr: fmt.Errorf("%w: temporary", storageio.ErrInfra)}
	slowRunner := NewRunner(retryStore, nil, periodclock.Continuous{}, Config{WriteRetries: 3, WriteRetryBackoff: 5 * time.Second})
	retryCtx, cancelRetry := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancelRetry()
	}()
	started := time.Now()
	err = slowRunner.Write(retryCtx, plan, time.Unix(10000, 0), rows, 1000)
	require.Less(t, time.Since(started), time.Second)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, errors.Is(err, storageio.ErrInfra))
	require.Len(t, retryStore.writeCalls, 1)
}

func TestOutcomeStatusDegradedWhenAnyFactorFailed(t *testing.T) {
	factor := domain.FactorDef{FactorID: "bad"}
	outcome := outcomeFor(Plan{Members: domain.AsMembers(factor)}, LoadResult{}, Computation{FactorStates: map[string]storageio.FactorState{"bad": {MemberKey: "bad", FactorID: "bad", Status: "degraded"}}})
	require.Equal(t, "degraded", outcome.Status)
}

func TestReportOnlyInLiveMode(t *testing.T) {
	store := &outputStore{}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	plan := Plan{Mode: ModeRecalc, Task: domain.FactorTask{SpaceID: "crypto", ResultDatasetID: "dataset_factor_bars", SourceDatasetID: "dataset_bars", Freq: "1m"}}
	require.NoError(t, runner.Report(context.Background(), plan, Outcome{Status: "complete"}))
	require.Empty(t, store.markers)
	plan.Mode = ModeLive
	plan.TargetEnd = time.Date(2026, 10, 4, 0, 11, 0, 0, time.UTC)
	require.NoError(t, runner.Report(context.Background(), plan, Outcome{Status: "complete"}))
	require.Len(t, store.markers, 1)
}

func TestNoEnabledFactorsStillReportsComplete(t *testing.T) {
	store := &outputStore{}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	plan := Plan{Mode: ModeLive, Task: domain.FactorTask{SpaceID: "crypto", SourceDatasetID: "dataset_bars", ResultDatasetID: "dataset_factor_bars", Freq: "1m"}, TargetEnd: time.Date(2026, 10, 4, 0, 11, 0, 0, time.UTC), Expected: []string{"BTC"}}
	outcome, err := runner.Run(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, "complete", outcome.Status)
	require.Empty(t, outcome.Factors)
	require.Len(t, store.markers, 1)
	require.Empty(t, store.writeCalls)
}

func TestNoEnabledFactorsWithUpstreamFailureReportsDegraded(t *testing.T) {
	store := &outputStore{}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{})
	plan := Plan{Mode: ModeLive, Task: domain.FactorTask{SpaceID: "crypto", SourceDatasetID: "dataset_bars", ResultDatasetID: "dataset_factor_bars", Freq: "1m"}, TargetEnd: time.Date(2026, 10, 4, 0, 11, 0, 0, time.UTC), Expected: []string{"BTC", "ETH"}, UpstreamFailed: []string{"ETH"}}
	outcome, err := runner.Run(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, "degraded", outcome.Status)
	require.Equal(t, []string{"ETH"}, outcome.FailedSubjects)
	require.Len(t, store.markers, 1)
	require.Equal(t, "degraded", store.markers[0].Status)
	require.Equal(t, []string{"ETH"}, store.markers[0].FailedSubjects)
}

func successfulComputation(factor domain.FactorDef, columns []string, rows [][]any) Computation {
	return Computation{
		Results:      map[string]map[string]ItemResult{factor.FactorID: {"BTC": {Member: factor.FactorID, Columns: columns, Rows: rows}}},
		FactorStates: map[string]storageio.FactorState{factor.FactorID: {FactorID: factor.FactorID, Status: "complete", SourceHash: factor.SpecHash}},
	}
}

type outputStore struct {
	writeErr   error
	writeCalls []struct {
		spaceID, datasetID string
		rows               []storageio.ResultRow
	}
	markers []storageio.PeriodMarker
}

func (*outputStore) DatasetColumns(context.Context, string, string) ([]string, error) {
	return nil, nil
}
func (*outputStore) ReadWindow(context.Context, storageio.ReadRequest) (map[string]*storageio.Frame, error) {
	return nil, nil
}
func (s *outputStore) WriteRows(_ context.Context, spaceID, datasetID string, rows []storageio.ResultRow) error {
	s.writeCalls = append(s.writeCalls, struct {
		spaceID, datasetID string
		rows               []storageio.ResultRow
	}{spaceID, datasetID, append([]storageio.ResultRow(nil), rows...)})
	return s.writeErr
}
func (s *outputStore) ReportComputed(_ context.Context, marker storageio.PeriodMarker) error {
	s.markers = append(s.markers, marker)
	return nil
}
func (*outputStore) ComputedExists(context.Context, string, string, int64) (bool, error) {
	return false, nil
}

// orderSink 记下 PeriodReported 被调用时 marker 是否已经写好。
type orderSink struct {
	store          *outputStore
	markersAtKick  []int
	recordedGapCnt int
}

func (s *orderSink) RecordGaps(_ context.Context, entries []GapEntry) error {
	s.recordedGapCnt += len(entries)
	return nil
}

func (s *orderSink) PeriodReported() { s.markersAtKick = append(s.markersAtKick, len(s.store.markers)) }

// 缺口日志在结果和 marker 之前记账，恢复要读 marker；marker 写完后要通知缺口日志的使用方（只在实时模式，marker 写失败不通知）。
func TestReportNotifiesSinkAfterMarkerWritten(t *testing.T) {
	store := &outputStore{}
	sink := &orderSink{store: store}
	runner := NewRunner(store, nil, periodclock.Continuous{}, Config{GapSink: sink})
	plan := Plan{Mode: ModeLive, Task: domain.FactorTask{SpaceID: "crypto", ResultDatasetID: "dataset_factor_bars", SourceDatasetID: "dataset_bars", Freq: "1m"},
		TargetEnd: time.Date(2026, 10, 4, 0, 11, 0, 0, time.UTC)}
	require.NoError(t, runner.Report(context.Background(), plan, Outcome{Status: "complete"}))
	require.Equal(t, []int{1}, sink.markersAtKick, "通知发生在 marker 写完之后")

	plan.Mode = ModeRecalc
	require.NoError(t, runner.Report(context.Background(), plan, Outcome{Status: "complete"}))
	require.Equal(t, []int{1}, sink.markersAtKick, "补算不写 marker，也不通知")
}
