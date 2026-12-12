package storageio

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

// axisBackend 记下换算边界发给 Storage 的参数，按真实时间返回数据。
type axisBackend struct {
	Backend
	datasetFreqs map[string]string
	read         ReadRequest
	changes      Changes
	earliest     time.Time
	written      []ResultRow
	reported     PeriodMarker
	existsAt     int64
	universeAt   int64
	datasetGets  int
}

func (b *axisBackend) GetDataset(_ context.Context, spaceID, datasetID string) (DatasetInfo, error) {
	b.datasetGets++
	freq := "5m"
	if b.datasetFreqs != nil {
		if f, ok := b.datasetFreqs[spaceID+"/"+datasetID]; ok {
			freq = f
		}
	}
	return DatasetInfo{SpaceID: spaceID, DatasetID: datasetID, Freq: freq}, nil
}

func (b *axisBackend) ReadWindow(_ context.Context, req ReadRequest) (map[string]*Frame, error) {
	b.read = req
	return map[string]*Frame{"A": {SubjectID: "A", Columns: []string{"data_time", "series_tag"}, Rows: [][]any{{req.Start, ""}}}}, nil
}

func (b *axisBackend) ReadDatasetChanges(context.Context, string, string, *ChangeCursor, bool, int) (Changes, error) {
	return b.changes, nil
}

func (b *axisBackend) EarliestPeriod(context.Context, string, string, string, []string, []string) (time.Time, bool, error) {
	if b.earliest.IsZero() {
		return time.Time{}, false, nil
	}
	return b.earliest, true, nil
}

func (b *axisBackend) WriteRows(_ context.Context, _, _ string, rows []ResultRow) error {
	b.written = append([]ResultRow(nil), rows...)
	return nil
}

func (b *axisBackend) ReportComputed(_ context.Context, marker PeriodMarker) error {
	b.reported = marker
	return nil
}

func (b *axisBackend) ComputedExists(_ context.Context, _, _ string, periodTime int64) (bool, error) {
	b.existsAt = periodTime
	return true, nil
}

func (b *axisBackend) ComputedUniverse(_ context.Context, _, _ string, periodTime int64) (Universe, bool, error) {
	b.universeAt = periodTime
	return Universe{Subjects: []string{"A"}}, true, nil
}

func cn(value string) time.Time {
	parsed, _ := time.ParseInLocation("2006-01-02 15:04", value, time.FixedZone("CST", 8*3600))
	return parsed.UTC()
}

func TestAxisConvertsStockCNBoundaries(t *testing.T) {
	axis, err := periodclock.AxisFor("stockcn", "5m")
	require.NoError(t, err)
	toAxis := func(value string) time.Time {
		x, err := axis.ToAxis(cn(value))
		require.NoError(t, err)
		return x
	}
	inner := &axisBackend{changes: Changes{Changes: []Change{{Ranges: []ChangeRange{{Subject: "A", Freq: "5m", Start: cn("2026-10-09 14:55"), End: cn("2026-10-12 09:30")}}}}}}
	store := NewAxis(inner)
	ctx := context.Background()

	// 读取区间 [11:25, 13:05) 在轴上是两根：真实的终点是 13:00 那根的收盘时刻。
	frames, err := store.ReadWindow(ctx, ReadRequest{SpaceID: "stockcn", DatasetID: "bars", Freq: "5m", Subjects: []string{"A"},
		Start: toAxis("2026-10-08 11:25"), End: toAxis("2026-10-08 13:05")})
	require.NoError(t, err)
	require.Equal(t, cn("2026-10-08 11:25"), inner.read.Start)
	require.Equal(t, cn("2026-10-08 13:05"), inner.read.End)
	require.Equal(t, toAxis("2026-10-08 11:25"), frames["A"].Rows[0][0], "读回的 data_time 换到轴上")

	// 变更区间两端都是闭区间：周五最后一根到周一第一根，在轴上相邻。
	changes, err := store.ReadDatasetChanges(ctx, "stockcn", "bars", nil, false, 0)
	require.NoError(t, err)
	r := changes.Changes[0].Ranges[0]
	require.Equal(t, 5*time.Minute, r.End.Sub(r.Start))

	// 不带频率的接口按数据集频率换算，频率只查一次。
	for range 2 {
		exists, err := store.ComputedExists(ctx, "stockcn", "factor", toAxis("2026-10-08 13:00").Unix())
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, cn("2026-10-08 13:00").Unix(), inner.existsAt)
	}
	require.Equal(t, 1, inner.datasetGets)
}

// 无偏移的 7×24 市场原样透传；不带频率的接口查一次数据集频率后缓存。
func TestAxisPassesCryptoThrough(t *testing.T) {
	inner := &axisBackend{}
	store := NewAxis(inner)
	period := time.Date(2026, 10, 8, 3, 25, 0, 0, time.UTC)
	for range 2 {
		_, err := store.ComputedExists(context.Background(), "crypto", "factor", period.Unix())
		require.NoError(t, err)
		require.Equal(t, period.Unix(), inner.existsAt)
	}
	require.Equal(t, 1, inner.datasetGets, "不带频率的接口需查一次数据集频率确认是否带偏移")
	_, err := store.ReadWindow(context.Background(), ReadRequest{SpaceID: "crypto", DatasetID: "bars", Freq: "5m", Subjects: []string{"A"}, Start: period, End: period.Add(time.Hour)})
	require.NoError(t, err)
	require.Equal(t, period.Add(time.Hour), inner.read.End)
}

// 带分钟偏移的 7×24 市场（如 1h@15m）：Storage 读写、变更日志、最早一期与周期完成标记全部经偏移轴换算，频率字符串保持完整写法。
func TestAxisConvertsCryptoOffsetBoundaries(t *testing.T) {
	ctx := context.Background()
	axis0700 := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)
	axis0800 := time.Date(2026, 10, 8, 8, 0, 0, 0, time.UTC)
	axis0900 := time.Date(2026, 10, 8, 9, 0, 0, 0, time.UTC)
	real0715 := time.Date(2026, 10, 8, 7, 15, 0, 0, time.UTC)
	real0815 := time.Date(2026, 10, 8, 8, 15, 0, 0, time.UTC)
	real0915 := time.Date(2026, 10, 8, 9, 15, 0, 0, time.UTC)

	inner := &axisBackend{
		datasetFreqs: map[string]string{
			"crypto/dataset_factor_off": "1h@15m",
		},
		earliest: real0715,
		changes: Changes{Changes: []Change{{
			Sequence:  7,
			DatasetID: "dataset_kline_off",
			Ranges: []ChangeRange{{
				Subject: "BTC",
				Freq:    "1h@15m",
				Start:   real0715,
				End:     real0815,
			}},
		}}},
	}
	store := NewAxis(inner)

	// ReadWindow：轴上 [07:00, 09:00) -> 真实 [07:15, 09:15)，读回行 data_time 07:15 -> 轴上 07:00，Freq 保留 1h@15m。
	frames, err := store.ReadWindow(ctx, ReadRequest{
		SpaceID: "crypto", DatasetID: "dataset_kline_off", Freq: "1h@15m",
		Subjects: []string{"A"}, Start: axis0700, End: axis0900,
	})
	require.NoError(t, err)
	require.Equal(t, "1h@15m", inner.read.Freq)
	require.Equal(t, real0715, inner.read.Start)
	require.Equal(t, real0915, inner.read.End)
	require.Equal(t, axis0700, frames["A"].Rows[0][0])

	// ReadDatasetChanges：真实 [07:15, 08:15] -> 轴上 [07:00, 08:00]，r.Freq 保留完整 "1h@15m"。
	changes, err := store.ReadDatasetChanges(ctx, "crypto", "dataset_kline_off", nil, false, 0)
	require.NoError(t, err)
	r := changes.Changes[0].Ranges[0]
	require.Equal(t, "1h@15m", r.Freq)
	require.Equal(t, axis0700, r.Start)
	require.Equal(t, axis0800, r.End)

	// EarliestPeriod：真实 07:15 -> 轴上 07:00。
	earliest, found, err := store.EarliestPeriod(ctx, "crypto", "dataset_kline_off", "1h@15m", []string{"BTC"}, []string{"close"})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, axis0700, earliest)

	// WriteRows：轴上 07:00 -> 真实 07:15。
	err = store.WriteRows(ctx, "crypto", "dataset_factor_off", []ResultRow{{
		SubjectID: "BTC", DataTime: axis0700, Fields: map[string]any{"ma": 100.0},
	}})
	require.NoError(t, err)
	require.Len(t, inner.written, 1)
	require.Equal(t, real0715, inner.written[0].DataTime)

	// ReportComputed：轴上 07:00 -> 真实 07:15，Frequency 保留 "1h@15m"。
	err = store.ReportComputed(ctx, PeriodMarker{
		SpaceID: "crypto", ResultDatasetID: "dataset_factor_off", SourceDatasetID: "dataset_kline_off",
		Frequency: "1h@15m", PeriodTime: axis0700.Unix(), Status: "complete",
	})
	require.NoError(t, err)
	require.Equal(t, real0715.Unix(), inner.reported.PeriodTime)
	require.Equal(t, "1h@15m", inner.reported.Frequency)

	// ComputedExists & ComputedUniverse：轴上 07:00 -> 真实 07:15，且数据集频率只查一次（含 WriteRows）。
	exists, err := store.ComputedExists(ctx, "crypto", "dataset_factor_off", axis0700.Unix())
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, real0715.Unix(), inner.existsAt)

	_, ok, err := store.ComputedUniverse(ctx, "crypto", "dataset_factor_off", axis0800.Unix())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, real0815.Unix(), inner.universeAt)
	require.Equal(t, 1, inner.datasetGets)

	// 交易时段空间带偏移频率直接报错。
	_, err = store.ReadWindow(ctx, ReadRequest{
		SpaceID: "stockcn", DatasetID: "bars", Freq: "1h@15m",
		Subjects: []string{"A"}, Start: axis0700, End: axis0900,
	})
	require.ErrorIs(t, err, barclock.ErrOffsetNotSupported)
}
