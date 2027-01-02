package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/stretchr/testify/require"
)

type ashare1hRow struct {
	ts        time.Time
	closeVal  float64
	adjFactor float64
}

type ashare1hStorage struct {
	series  map[string][]ashare1hRow
	results map[time.Time]storageio.ResultRow
}

func (s *ashare1hStorage) data() Data {
	return &frameData{read: func(ctx context.Context, plan Plan, start time.Time) (map[string]*storageio.Frame, error) {
		return s.ReadWindow(ctx, storageio.ReadRequest{Subjects: plan.Available, Start: start, End: plan.TargetEnd, Columns: plan.CarryColumns})
	}}
}

func (*ashare1hStorage) DatasetColumns(context.Context, string, string) ([]string, error) {
	return []string{"close", "adj_factor"}, nil
}

func (s *ashare1hStorage) ReadWindow(_ context.Context, req storageio.ReadRequest) (map[string]*storageio.Frame, error) {
	frames := make(map[string]*storageio.Frame, len(req.Subjects))
	for _, subject := range req.Subjects {
		frame := &storageio.Frame{SubjectID: subject, Columns: []string{"data_time", "series_tag", "close", "adj_factor"}}
		for _, bar := range s.series[subject] {
			if bar.ts.Before(req.Start) || !bar.ts.Before(req.End) {
				continue
			}
			frame.Rows = append(frame.Rows, []any{bar.ts, "venue:tdx", bar.closeVal, bar.adjFactor})
		}
		frames[subject] = frame
	}
	return frames, nil
}

func (s *ashare1hStorage) WriteRows(_ context.Context, _, _ string, rows []storageio.ResultRow) error {
	for _, row := range rows {
		s.results[row.DataTime] = row
	}
	return nil
}

func (*ashare1hStorage) ReportComputed(context.Context, storageio.PeriodMarker) error { return nil }
func (*ashare1hStorage) ComputedExists(context.Context, string, string, int64) (bool, error) {
	return false, nil
}

// 任务 4.4：A 股 1h 因子任务直接读取同数据集内的 adj_factor 列，表达式 close * adj_factor 在除权日前后连续出值。
func TestStockCN1hFactorReadsAdjFactorAcrossExDividend(t *testing.T) {
	clock, err := periodclock.ForSpace("stockcn")
	require.NoError(t, err)

	// 真实样例 002653.XSHE：2026-12-01（除权前一日）因子 3.3670497983086，收盘 60.26；
	// 2026-12-02（除权日，10 派 5.26226 元）因子 3.3967118977963，除权参考价 59.733774。
	prevFactor := 3.3670497983086
	exDivFactor := 3.3967118977963
	bars := []ashare1hRow{
		{time.Date(2026, 12, 1, 1, 30, 0, 0, time.UTC), 60.00, prevFactor},
		{time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC), 60.10, prevFactor},
		{time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC), 60.20, prevFactor},
		{time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC), 60.26, prevFactor},
		{time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC), 59.733774, exDivFactor},
		{time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC), 59.80, exDivFactor},
		{time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC), 59.90, exDivFactor},
		{time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC), 60.00, exDivFactor},
	}
	store := &ashare1hStorage{
		series:  map[string][]ashare1hRow{"002653.XSHE": bars},
		results: map[time.Time]storageio.ResultRow{},
	}
	adjCloseFactor := domain.MustDefinition("adj_close", "后复权收盘价", "output: close * adj_factor\n")
	require.ElementsMatch(t, []string{"close", "adj_factor"}, adjCloseFactor.InputColumns)

	runner := NewRunner(store, store.data(), clock, Config{ComputeWorkers: 1})
	task := domain.FactorTask{
		TaskID: "ftask_cn_1h_adj", SpaceID: "stockcn", SourceDatasetID: "dataset_cn_1h", Freq: "1h",
		ResultDatasetID: "dataset_factor_cn_1h_adj", Status: domain.TaskStatusEnabled,
	}

	// 验证除权前最后一根（12-01 06:00Z）与除权日首根（12-02 01:30Z）均可正常计算且结果连续。
	for _, target := range []time.Time{bars[3].ts, bars[4].ts} {
		plan, err := BuildLivePlan(clock, LiveInput{
			Task: task, Members: domain.AsMembers(adjCloseFactor), PeriodTime: target,
			UniverseSubjects: []string{"002653.XSHE"}, CarryColumns: []string{"close", "adj_factor"},
		})
		require.NoError(t, err, target.Format(time.RFC3339))
		outcome, err := runner.Run(context.Background(), plan)
		require.NoError(t, err, target.Format(time.RFC3339))
		require.Equal(t, "complete", outcome.Status)
		require.Equal(t, 1, outcome.RowsWritten)
	}

	prevVal := store.results[bars[3].ts].Fields["adj_close"]
	exDivVal := store.results[bars[4].ts].Fields["adj_close"]
	require.InDelta(t, 60.26*prevFactor, prevVal, 1e-6)
	require.InDelta(t, 59.733774*exDivFactor, exDivVal, 1e-6)
	require.InDelta(t, prevVal, exDivVal, 1e-4, "跨除权日 1h close * adj_factor 不跳变")
}
