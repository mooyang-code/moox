package primarystore

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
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
