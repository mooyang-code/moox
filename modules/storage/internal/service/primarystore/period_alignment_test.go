package primarystore

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestValidateSnapshotAlignmentFollowsDatasetAlignment(t *testing.T) {
	epoch := &pb.Dataset{SpaceId: "space", DatasetId: "epoch", Status: "active"}
	session := &pb.Dataset{SpaceId: "space", DatasetId: "session", Status: "active", Alignment: "session"}
	open := time.Date(2026, 10, 21, 1, 30, 0, 0, time.UTC).Unix() // 北京时间 09:30
	request := func(dataset, frequency string, at int64) *pb.PrimaryRegisterSeriesSnapshotReq {
		return &pb.PrimaryRegisterSeriesSnapshotReq{SpaceId: "space", DatasetId: dataset, Frequency: frequency, EffectiveFrom: at}
	}
	// epoch 数据集：1h 必须落在整点，09:30 开盘（01:30Z）不行。
	require.ErrorContains(t, validateSnapshotAlignment(epoch, request("epoch", "1h", open)), "aligned")
	require.NoError(t, validateSnapshotAlignment(epoch, request("epoch", "1h", open-30*60)))
	// session 数据集：桶从开盘起切分，只要求整分钟，由 DataNode 校验。
	require.NoError(t, validateSnapshotAlignment(session, request("session", "1h", open)))
	// 日线及以上的边界取决于时区，这一层不检查。
	require.NoError(t, validateSnapshotAlignment(epoch, request("epoch", "1d", open)))

	// 带偏移频率（1h@15m、4h@2h）：xx:15 对齐通过，xx:00 / xx:30 拒绝；非法/非规范频率不再静默放过。
	at0100 := time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC).Unix()
	at0115 := time.Date(2026, 10, 21, 1, 15, 0, 0, time.UTC).Unix()
	at0200 := time.Date(2026, 10, 21, 2, 0, 0, 0, time.UTC).Unix()
	at0000 := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC).Unix()
	require.NoError(t, validateSnapshotAlignment(epoch, request("epoch", "1h@15m", at0115)))
	require.ErrorContains(t, validateSnapshotAlignment(epoch, request("epoch", "1h@15m", at0100)), "aligned")
	require.ErrorContains(t, validateSnapshotAlignment(epoch, request("epoch", "1h@15m", open)), "aligned")
	require.NoError(t, validateSnapshotAlignment(epoch, request("epoch", "4h@2h", at0200)))
	require.ErrorContains(t, validateSnapshotAlignment(epoch, request("epoch", "4h@2h", at0000)), "aligned")
	require.Error(t, validateSnapshotAlignment(session, request("session", "1h@15m", at0115)))
	for _, bad := range []string{"invalid", "1H@15m", "1h@60m", "1h@0m", "1d@16h"} {
		require.Error(t, validateSnapshotAlignment(epoch, request("epoch", bad, at0115)), "freq %q must not silently pass", bad)
	}
}

// 1h@15m 偏移数据集的快照对齐与周期定稿：xx:00 被拒绝，xx:15 登记快照并提交后成功定稿并产出完成标记。
func TestOffsetBarPeriodSnapshotAlignmentAndFinalization(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	datasets := newTestDatasetCache(t,
		[]*pb.Dataset{{
			SpaceId: "crypto", DatasetId: "kline_1h_15m", Status: "active",
			DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1h@15m", Alignment: "epoch_utc",
			AllowedLatenessSeconds: 60,
		}},
		[]*pb.DatasetColumn{{
			SpaceId: "crypto", DatasetId: "kline_1h_15m", ColumnName: "close",
			ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active",
		}},
	)
	svc, err := New(Options{Store: store, Datasets: datasets})
	require.NoError(t, err)

	// 选未来一个 xx:15 桶与同小时 xx:00 整点。
	periodAt15 := time.Now().UTC().Truncate(time.Hour).Add(2*time.Hour + 15*time.Minute)
	periodAt00 := periodAt15.Add(-15 * time.Minute)
	series := []*pb.SeriesSnapshotEntry{{SubjectId: "BTC-USDT", SeriesTag: "default"}}

	// xx:00 对 1h@15m 被拒绝。
	badAlign, err := svc.RegisterSeriesSnapshot(ctx, &pb.PrimaryRegisterSeriesSnapshotReq{
		SpaceId: "crypto", DatasetId: "kline_1h_15m", Frequency: "1h@15m",
		Series: series, EffectiveFrom: periodAt00.Unix(),
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, badAlign.GetRetInfo().GetCode())
	require.Contains(t, badAlign.GetRetInfo().GetMsg(), "aligned")

	// 非规范写法 1H@15m 在 validatePeriodDataset 被拒绝。
	badFreq, err := svc.RegisterSeriesSnapshot(ctx, &pb.PrimaryRegisterSeriesSnapshotReq{
		SpaceId: "crypto", DatasetId: "kline_1h_15m", Frequency: "1H@15m",
		Series: series, EffectiveFrom: periodAt15.Unix(),
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, badFreq.GetRetInfo().GetCode())

	// xx:15 登记快照成功。
	reg, err := svc.RegisterSeriesSnapshot(ctx, &pb.PrimaryRegisterSeriesSnapshotReq{
		SpaceId: "crypto", DatasetId: "kline_1h_15m", Frequency: "1h@15m",
		Series: series, EffectiveFrom: periodAt15.Unix(),
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, reg.GetRetInfo().GetCode(), reg.GetRetInfo().GetMsg())

	// 提交 xx:15 周期后立即定稿为 complete，并产出 frequency=1h@15m、period_time=xx:15 的完成标记。
	commit, err := svc.CommitTimeSeriesBatch(ctx, &pb.PrimaryCommitTimeSeriesBatchReq{
		Expectation: &pb.DatasetPeriodExpectation{
			SpaceId: "crypto", DatasetId: "kline_1h_15m", Frequency: "1h@15m",
			PeriodTime: periodAt15.Unix(), SeriesHash: reg.GetSeriesHash(), ExpectedCount: reg.GetExpectedCount(),
		},
		Items: []*pb.TimeSeriesBatchRow{{
			SeriesIndex: 0,
			Row: &pb.Row{
				Key: &pb.RowKey{
					SpaceId: "crypto", DatasetId: "kline_1h_15m",
					Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
						SubjectId: "BTC-USDT", Frequency: "1h@15m",
						DataTime: periodAt15.Format(time.RFC3339Nano), SeriesTag: "default",
					}},
				},
				Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 100000}}}},
			},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, commit.GetRetInfo().GetCode(), commit.GetRetInfo().GetMsg())
	require.Equal(t, "complete", commit.GetPeriodStatus())

	page, err := store.ReadMarkerChanges(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Markers, 1)
	envelope := &eventpb.EventMessage{}
	require.NoError(t, proto.Unmarshal(page.Markers[0].Data, envelope))
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	subject, err := registry.RenderSubject(events.DatasetPeriodCompleted, "crypto", "kline_1h_15m")
	require.NoError(t, err)
	_, payload, err := events.DecodeDatasetPeriodCompleted(registry, page.Markers[0].Data, subject, envelope.GetEventId())
	require.NoError(t, err)
	require.Equal(t, "1h@15m", payload.GetFrequency())
	require.Equal(t, periodAt15.Unix(), payload.GetPeriodTime())
	require.Equal(t, "complete", payload.GetStatus())
}

// 周期提交把数据集的 allowed_lateness_seconds 带给存储层：周期由首个有效批次懒建，截止时间按它算。
func TestCommitTimeSeriesBatchPassesDatasetAllowedLateness(t *testing.T) {
	periodDay := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	var captured pebble.DatasetPeriodExpectation
	store := &commitCaptureStore{
		commitBatchFn: func(_ context.Context, exp pebble.DatasetPeriodExpectation, _ []pebble.TimeSeriesBatchItem) (pebble.DatasetPeriodResult, error) {
			captured = exp
			return pebble.DatasetPeriodResult{Status: "waiting", AcceptedSeriesIndexes: []uint32{0}}, nil
		},
	}
	datasets := newTestDatasetCache(t,
		[]*pb.Dataset{{
			SpaceId: "stockcn", DatasetId: "dataset_kline_1d", Status: "active",
			DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1d",
			Alignment: "session", AllowedLatenessSeconds: 300,
			Attributes: map[string]string{"calendar": "cn_stock"},
		}},
		[]*pb.DatasetColumn{{
			SpaceId: "stockcn", DatasetId: "dataset_kline_1d", ColumnName: "close",
			ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active",
		}},
	)
	svc, err := New(Options{Store: store, Datasets: datasets})
	require.NoError(t, err)

	rsp, err := svc.CommitTimeSeriesBatch(context.Background(), &pb.PrimaryCommitTimeSeriesBatchReq{
		Expectation: &pb.DatasetPeriodExpectation{
			SpaceId: "stockcn", DatasetId: "dataset_kline_1d", Frequency: "1d",
			PeriodTime: periodDay.Unix(), SeriesHash: "h1", ExpectedCount: 2,
		},
		Items: []*pb.TimeSeriesBatchRow{{
			SeriesIndex: 0,
			Row: &pb.Row{
				Key: &pb.RowKey{
					SpaceId: "stockcn", DatasetId: "dataset_kline_1d",
					Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
						SubjectId: "SH600519", Frequency: "1d", DataTime: periodDay.Format(time.RFC3339Nano), SeriesTag: "default",
					}},
				},
				Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1500}}}},
			},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, int64(300), captured.AllowedLatenessSeconds)
	require.Equal(t, periodDay.Unix(), captured.PeriodTime)
}

type commitCaptureStore struct {
	Store
	commitBatchFn func(context.Context, pebble.DatasetPeriodExpectation, []pebble.TimeSeriesBatchItem) (pebble.DatasetPeriodResult, error)
}

func (s *commitCaptureStore) CommitTimeSeriesBatch(ctx context.Context, exp pebble.DatasetPeriodExpectation, items []pebble.TimeSeriesBatchItem) (pebble.DatasetPeriodResult, error) {
	return s.commitBatchFn(ctx, exp, items)
}
