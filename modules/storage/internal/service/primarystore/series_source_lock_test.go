package primarystore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

func testKlineColumns(spaceID, datasetID string) []*pb.DatasetColumn {
	return []*pb.DatasetColumn{
		{SpaceId: spaceID, DatasetId: datasetID, ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
		{SpaceId: spaceID, DatasetId: datasetID, ColumnName: "volume", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
		{SpaceId: spaceID, DatasetId: datasetID, ColumnName: "source_id", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING, Status: "active"},
	}
}

func testKlineRow(spaceID, datasetID, subjectID, freq, dataTime, seriesTag, sourceID string, closeVal, vol float64) *pb.Row {
	fields := []*pb.FieldValue{
		{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: closeVal}}},
		{FieldId: "volume", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: vol}}},
	}
	if sourceID != "" {
		fields = append(fields, &pb.FieldValue{
			FieldId: "source_id",
			Value:   &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: sourceID}},
		})
	}
	return &pb.Row{
		Key: &pb.RowKey{
			SpaceId:   spaceID,
			DatasetId: datasetID,
			Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
				SubjectId: subjectID,
				Frequency: freq,
				DataTime:  dataTime,
				SeriesTag: seriesTag,
			}},
		},
		Fields: fields,
	}
}

// 美股数据集（lock_series_source=true）首次写入后按（数据集，序列标签）持久化锁定 source_id：
//   - 同源续写（周期提交与补采 UpsertFields）均通过，且重启 Pebble 后锁定仍持久化生效；
//   - 切换另一 source_id（CNBC <-> 新浪）或缺少 source_id 写入均被明确拒绝，返回清晰的中文提示且不写入脏行；
//   - 清空重建（DeleteDatasetRows）后可重新绑定新数据源；
//   - 未开启 lock_series_source 的 A 股/港股数据集在同一 series_tag: default 下多源主备切换不受任何限制。
func TestDatasetSeriesSourcePersistentLockAndMultiSourceFreedom(t *testing.T) {
	ctx := context.Background()
	pebblePath := filepath.Join(t.TempDir(), "pebble")
	now := time.Date(2026, 12, 23, 14, 35, 10, 0, time.UTC)

	openSvc := func() (*pebble.Store, *Service) {
		store, err := pebble.Open(pebble.Options{
			Path:              pebblePath,
			DisableSyncWrites: true,
			PeriodNow:         func() time.Time { return now },
		})
		require.NoError(t, err)
		datasets := []*pb.Dataset{
			{
				SpaceId:                "stockus",
				DatasetId:              "dataset_us_5m",
				DataKind:               pb.DataKind_DATA_KIND_TIME_SERIES,
				Frequency:              "5m",
				Alignment:              "session",
				AllowedLatenessSeconds: 30,
				Status:                 "active",
				Attributes:             map[string]string{"owner_module": "collector", "dataset_role": "raw_collection", "lock_series_source": "true"},
			},
			{
				SpaceId:                "stockcn",
				DatasetId:              "dataset_cn_5m",
				DataKind:               pb.DataKind_DATA_KIND_TIME_SERIES,
				Frequency:              "5m",
				Alignment:              "session",
				AllowedLatenessSeconds: 90,
				Status:                 "active",
				Attributes:             map[string]string{"owner_module": "collector", "dataset_role": "raw_collection"},
			},
			{
				SpaceId:                "stockhk",
				DatasetId:              "dataset_hk_5m",
				DataKind:               pb.DataKind_DATA_KIND_TIME_SERIES,
				Frequency:              "5m",
				Alignment:              "session",
				AllowedLatenessSeconds: 30,
				Status:                 "active",
				Attributes:             map[string]string{"owner_module": "collector", "dataset_role": "raw_collection"},
			},
		}
		var columns []*pb.DatasetColumn
		columns = append(columns, testKlineColumns("stockus", "dataset_us_5m")...)
		columns = append(columns, testKlineColumns("stockcn", "dataset_cn_5m")...)
		columns = append(columns, testKlineColumns("stockhk", "dataset_hk_5m")...)
		cache := newTestDatasetCache(t, datasets, columns)
		svc, err := New(Options{Store: store, Datasets: cache})
		require.NoError(t, err)
		return store, svc
	}

	store, svc := openSvc()
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = store.Close()
		}
	})

	period0 := time.Date(2026, 12, 23, 14, 30, 0, 0, time.UTC)
	period1 := time.Date(2026, 12, 23, 14, 35, 0, 0, time.UTC)

	// 登记美股序列快照并首次通过周期提交写入 CNBC（stockus_cnbc_http），触发落盘锁源。
	regRsp, err := svc.RegisterSeriesSnapshot(ctx, &pb.PrimaryRegisterSeriesSnapshotReq{
		SpaceId:       "stockus",
		DatasetId:     "dataset_us_5m",
		Frequency:     "5m",
		EffectiveFrom: period0.Add(10 * time.Minute).Unix(),
		Series:        []*pb.SeriesSnapshotEntry{{SubjectId: "AAPL.XNAS", SeriesTag: "default"}},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, regRsp.GetRetInfo().GetCode(), regRsp.GetRetInfo().GetMsg())

	// 缺 source_id 的时序写入直接拒绝，不允许绕过锁源。
	missingSrcRsp, err := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
		SpaceId:   "stockus",
		DatasetId: "dataset_us_5m",
		Rows:      []*pb.Row{testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period0.Format(time.RFC3339Nano), "default", "", 342.48, 800000)},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, missingSrcRsp.GetRetInfo().GetCode())
	require.Contains(t, missingSrcRsp.GetRetInfo().GetMsg(), "必须携带非空 source_id")

	// 首次成功写入 CNBC -> 锁定 stockus_cnbc_http。
	firstUpsert, err := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
		SpaceId:   "stockus",
		DatasetId: "dataset_us_5m",
		Rows:      []*pb.Row{testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period0.Format(time.RFC3339Nano), "default", "stockus_cnbc_http", 342.48, 800000)},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, firstUpsert.GetRetInfo().GetCode(), firstUpsert.GetRetInfo().GetMsg())

	// 关闭并重新打开 Pebble 库：验证锁定持久化在磁盘上，不是进程内存态。
	require.NoError(t, store.Close())
	closed = true
	now = period0.Add(15*time.Minute + 6*time.Second)
	store, svc = openSvc()
	closed = false

	// 同源续写（UpsertFields 与 CommitTimeSeriesBatch）均正常放行。
	sameUpsert, err := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
		SpaceId:   "stockus",
		DatasetId: "dataset_us_5m",
		Rows:      []*pb.Row{testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period1.Format(time.RFC3339Nano), "default", "stockus_cnbc_http", 342.90, 820000)},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, sameUpsert.GetRetInfo().GetCode(), sameUpsert.GetRetInfo().GetMsg())

	period2 := period0.Add(10 * time.Minute)
	sameCommit, err := svc.CommitTimeSeriesBatch(ctx, &pb.PrimaryCommitTimeSeriesBatchReq{
		Expectation: &pb.DatasetPeriodExpectation{
			SpaceId:       "stockus",
			DatasetId:     "dataset_us_5m",
			Frequency:     "5m",
			PeriodTime:    period2.Unix(),
			SeriesHash:    regRsp.GetSeriesHash(),
			ExpectedCount: 1,
		},
		Items: []*pb.TimeSeriesBatchRow{{
			SeriesIndex: 0,
			Row:         testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period2.Format(time.RFC3339Nano), "default", "stockus_cnbc_http", 343.10, 830000),
		}},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, sameCommit.GetRetInfo().GetCode(), sameCommit.GetRetInfo().GetMsg())

	// 切换为新浪（stockus_sina_http）试图混写同一 (dataset_us_5m, default)：UpsertFields 与 CommitTimeSeriesBatch 均拒绝并返回清晰中文提示。
	period3 := period0.Add(15 * time.Minute)
	now = period3.Add(5*time.Minute + 6*time.Second)
	conflictUpsert, err := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
		SpaceId:   "stockus",
		DatasetId: "dataset_us_5m",
		Rows:      []*pb.Row{testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period3.Format(time.RFC3339Nano), "default", "stockus_sina_http", 343.50, 980000)},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_CONFLICT, conflictUpsert.GetRetInfo().GetCode())
	require.Contains(t, conflictUpsert.GetRetInfo().GetMsg(), `已锁定数据源 "stockus_cnbc_http"`)
	require.Contains(t, conflictUpsert.GetRetInfo().GetMsg(), `拒绝混写另一数据源 "stockus_sina_http"`)
	require.Contains(t, conflictUpsert.GetRetInfo().GetMsg(), "新建独立数据集或清空重建")

	conflictCommit, err := svc.CommitTimeSeriesBatch(ctx, &pb.PrimaryCommitTimeSeriesBatchReq{
		Expectation: &pb.DatasetPeriodExpectation{
			SpaceId:       "stockus",
			DatasetId:     "dataset_us_5m",
			Frequency:     "5m",
			PeriodTime:    period3.Unix(),
			SeriesHash:    regRsp.GetSeriesHash(),
			ExpectedCount: 1,
		},
		Items: []*pb.TimeSeriesBatchRow{{
			SeriesIndex: 0,
			Row:         testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period3.Format(time.RFC3339Nano), "default", "stockus_sina_http", 343.50, 980000),
		}},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_CONFLICT, conflictCommit.GetRetInfo().GetCode())
	require.Contains(t, conflictCommit.GetRetInfo().GetMsg(), `已锁定数据源 "stockus_cnbc_http"`)
	require.Contains(t, conflictCommit.GetRetInfo().GetMsg(), `拒绝混写另一数据源 "stockus_sina_http"`)

	// 确认被拒绝的跨源行完全没有落盘。
	readAfterReject, err := svc.ReadRows(ctx, &pb.PrimaryReadRowsReq{
		Keys: []*pb.RowKey{{
			SpaceId:   "stockus",
			DatasetId: "dataset_us_5m",
			Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
				SubjectId: "AAPL.XNAS", Frequency: "5m", DataTime: period3.Format(time.RFC3339Nano), SeriesTag: "default",
			}},
		}},
		ColumnNames: []string{"close", "source_id"},
	})
	require.NoError(t, err)
	require.Empty(t, readAfterReject.GetRows(), "被拒绝的混写行不得污染存储")

	// 清空重建数据集后，重新用新浪（stockus_sina_http）写入成功，随后反向拒绝 CNBC 混写。
	_, err = store.DeleteDatasetRows(ctx, "stockus", "dataset_us_5m")
	require.NoError(t, err)
	sinaFirst, err := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
		SpaceId:   "stockus",
		DatasetId: "dataset_us_5m",
		Rows:      []*pb.Row{testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period0.Format(time.RFC3339Nano), "default", "stockus_sina_http", 342.48, 957873)},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, sinaFirst.GetRetInfo().GetCode(), sinaFirst.GetRetInfo().GetMsg())

	reverseConflict, err := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
		SpaceId:   "stockus",
		DatasetId: "dataset_us_5m",
		Rows:      []*pb.Row{testKlineRow("stockus", "dataset_us_5m", "AAPL.XNAS", "5m", period1.Format(time.RFC3339Nano), "default", "stockus_cnbc_http", 342.90, 820000)},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_CONFLICT, reverseConflict.GetRetInfo().GetCode())
	require.Contains(t, reverseConflict.GetRetInfo().GetMsg(), `已锁定数据源 "stockus_sina_http"`)
	require.Contains(t, reverseConflict.GetRetInfo().GetMsg(), `拒绝混写另一数据源 "stockus_cnbc_http"`)

	// A 股与港股（未开启 lock_series_source）：同一 series_tag: default 下多源主备故障切换不受影响。
	for i, src := range []string{"normal_7709", "stockcn_http", "stockcn_minute_http"} {
		at := period0.Add(time.Duration(i) * 5 * time.Minute).Format(time.RFC3339Nano)
		rsp, upsertErr := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
			SpaceId:   "stockcn",
			DatasetId: "dataset_cn_5m",
			Rows:      []*pb.Row{testKlineRow("stockcn", "dataset_cn_5m", "600000.XSHG", "5m", at, "default", src, 10.5+float64(i)*0.1, 10000)},
		})
		require.NoError(t, upsertErr)
		require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), "A 股多源切换 %s 不得被误锁：%s", src, rsp.GetRetInfo().GetMsg())
	}
	for i, src := range []string{"stockhk_http", "stockhk_tdx_mac", "stockhk_minute_http"} {
		at := period0.Add(time.Duration(i) * 5 * time.Minute).Format(time.RFC3339Nano)
		rsp, upsertErr := svc.UpsertFields(ctx, &pb.PrimaryUpsertFieldsReq{
			SpaceId:   "stockhk",
			DatasetId: "dataset_hk_5m",
			Rows:      []*pb.Row{testKlineRow("stockhk", "dataset_hk_5m", "00700.XHKG", "5m", at, "default", src, 380.0+float64(i), 50000)},
		})
		require.NoError(t, upsertErr)
		require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), "港股多源切换 %s 不得被误锁：%s", src, rsp.GetRetInfo().GetMsg())
	}
}
