package marketstorage

import (
	"context"
	"testing"
	"time"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type storageGatewayFunc func(context.Context, string, string, any, any) error

func (f storageGatewayFunc) Invoke(ctx context.Context, service, method string, request, response any) error {
	return f(ctx, service, method, request, response)
}

// 写入请求原样发给 Storage 的 PrimaryStore，不需要任何存储口令配置。
func TestGatewayWriterCommitsPeriodWithoutStorageCredentials(t *testing.T) {
	calls := 0
	gateway := storageGatewayFunc(func(_ context.Context, service, method string, request, response any) error {
		calls++
		require.Equal(t, "trpc.moox.storage.PrimaryStore", service)
		require.Equal(t, "CommitTimeSeriesBatch", method)
		require.Equal(t, "bars", request.(*storagepb.PrimaryCommitTimeSeriesBatchReq).GetExpectation().GetDatasetId())
		proto.Merge(response.(proto.Message), &storagepb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: storageSuccess(), AcceptedSeriesIndexes: []uint32{0}})
		return nil
	})
	writer, err := NewGatewayBatchStorage(gateway)
	require.NoError(t, err)
	expectation := validStorageExpectation(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	require.NoError(t, writer.CommitTimeSeriesBatch(context.Background(), expectation, []*storagepb.TimeSeriesBatchRow{{SeriesIndex: 0}}))
	require.Equal(t, 1, calls)

	_, err = NewGatewayBatchStorage(nil)
	require.Error(t, err)
}

func TestInternalGatewayWriterDoesNotRepeatFailedCalls(t *testing.T) {
	expectation := validStorageExpectation(time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC))
	for _, operation := range []struct {
		name string
		call func(BatchStorage) error
	}{
		{"CommitTimeSeriesBatch", func(w BatchStorage) error {
			return w.CommitTimeSeriesBatch(t.Context(), expectation, []*storagepb.TimeSeriesBatchRow{{SeriesIndex: 0}})
		}},
		{"UpsertFields", func(w BatchStorage) error {
			row := &storagepb.Row{Key: &storagepb.RowKey{SpaceId: "crypto", DatasetId: "dataset"}}
			return w.UpsertFields(t.Context(), []*storagepb.Row{row})
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			calls := 0
			gateway := storageGatewayFunc(func(_ context.Context, service, method string, request, response any) error {
				calls++
				require.Equal(t, "trpc.moox.storage.PrimaryStore", service)
				require.Equal(t, operation.name, method)
				return context.DeadlineExceeded
			})
			writer, err := NewGatewayBatchStorage(gateway)
			require.NoError(t, err)
			require.ErrorIs(t, operation.call(writer), context.DeadlineExceeded)
			require.Equal(t, 1, calls)
		})
	}
}

// 完成标记的读写适配：只有 SUCCESS 且 found=false 才算“没有标记”；目标数据集不在 Storage 元数据里的 NOT_FOUND 必须报错，
// 不能当成没有标记吞掉；内容不同的重报（CONFLICT）要能被 errors.Is 认成 ErrPeriodMarkerConflict，合成据此按“已上报”处理。
func TestResampleStoragePeriodMarker(t *testing.T) {
	marker := &storagepb.DatasetPeriodCompletedMarker{
		DatasetId: "bars_15m", Frequency: "15m", PeriodTime: 1792576800, Status: "complete",
		UniverseSubjectIds: []string{"BTC"}, CauseEventId: "resample:bars_15m:1792576800", CompletedAt: 1792577000000,
	}
	newStorage := func(t *testing.T, wantMethod string, rsp proto.Message) ResampleStorage {
		t.Helper()
		gateway := storageGatewayFunc(func(_ context.Context, service, method string, request, response any) error {
			require.Equal(t, "trpc.moox.storage.PrimaryStore", service)
			require.Equal(t, wantMethod, method)
			if req, ok := request.(*storagepb.GetDatasetPeriodCompletedReq); ok {
				require.Equal(t, "crypto", req.GetSpaceId())
				require.Equal(t, "bars_15m", req.GetDatasetId())
				require.Equal(t, marker.GetCauseEventId(), req.GetCauseEventId())
				require.Equal(t, marker.GetPeriodTime(), req.GetPeriodTime())
			}
			proto.Merge(response.(proto.Message), rsp)
			return nil
		})
		storage, err := NewGatewayResampleStorage(gateway)
		require.NoError(t, err)
		return storage
	}
	get := func(storage ResampleStorage) (*storagepb.DatasetPeriodCompletedMarker, bool, error) {
		return storage.GetPeriodMarker(t.Context(), "crypto", "bars_15m", marker.GetCauseEventId(), marker.GetPeriodTime())
	}

	t.Run("没有标记", func(t *testing.T) {
		got, found, err := get(newStorage(t, "GetDatasetPeriodCompleted", &storagepb.GetDatasetPeriodCompletedRsp{RetInfo: storageSuccess()}))
		require.NoError(t, err)
		require.False(t, found)
		require.Nil(t, got)
	})
	t.Run("已有标记", func(t *testing.T) {
		got, found, err := get(newStorage(t, "GetDatasetPeriodCompleted", &storagepb.GetDatasetPeriodCompletedRsp{RetInfo: storageSuccess(), Found: true, Marker: marker}))
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, proto.Equal(marker, got))
	})
	t.Run("目标数据集不存在时报错", func(t *testing.T) {
		rsp := &storagepb.GetDatasetPeriodCompletedRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_NOT_FOUND, Msg: "dataset crypto/bars_15m not found"}}
		got, found, err := get(newStorage(t, "GetDatasetPeriodCompleted", rsp))
		require.ErrorContains(t, err, "dataset crypto/bars_15m not found")
		require.False(t, found)
		require.Nil(t, got)
	})
	t.Run("内容不同的重报映射成冲突", func(t *testing.T) {
		rsp := &storagepb.ReportDatasetPeriodCompletedRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_CONFLICT, Msg: "marker already exists with different content"}}
		err := newStorage(t, "ReportDatasetPeriodCompleted", rsp).ReportPeriodCompleted(t.Context(), "crypto", marker)
		require.ErrorIs(t, err, ErrPeriodMarkerConflict)
		require.ErrorContains(t, err, "marker already exists with different content")
	})
	t.Run("其他失败不算冲突", func(t *testing.T) {
		rsp := &storagepb.ReportDatasetPeriodCompletedRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_INNER_ERR, Msg: "pebble write failed"}}
		err := newStorage(t, "ReportDatasetPeriodCompleted", rsp).ReportPeriodCompleted(t.Context(), "crypto", marker)
		require.ErrorContains(t, err, "pebble write failed")
		require.NotErrorIs(t, err, ErrPeriodMarkerConflict)
	})
	t.Run("上报成功", func(t *testing.T) {
		rsp := &storagepb.ReportDatasetPeriodCompletedRsp{RetInfo: storageSuccess(), EventId: "storage-marker-1"}
		require.NoError(t, newStorage(t, "ReportDatasetPeriodCompleted", rsp).ReportPeriodCompleted(t.Context(), "crypto", marker))
	})
}
