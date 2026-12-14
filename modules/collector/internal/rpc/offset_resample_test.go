package rpc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func swapFundingDatasetInfo(freq, retention string) storagesource.DatasetInfo {
	return storagesource.DatasetInfo{
		DataSourceID: "binance",
		DataKind:     storagepb.DataKind_DATA_KIND_TIME_SERIES,
		Status:       "active",
		Freq:         freq,
		Alignment:    "epoch_utc",
		SubjectTags:  []string{"binance_swap"},
		Retention:    retention,
		Attributes:   map[string]string{"market_type": "swap", "series_tag": "venue:binance"},
		ColumnTypes: map[string]storagepb.FieldValueType{
			"open":         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"high":         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"low":          storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"close":        storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"volume":       storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"quote_volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
			"trade_num":    storagepb.FieldValueType_FIELD_VALUE_TYPE_INT,
			"funding_rate": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		},
		ColumnAttributes: map[string]map[string]string{
			"funding_rate": {"fill": "zero"},
		},
	}
}

// 1H@15m 与 1h@15m 归一后定义哈希一致、CreateTask 去重，且支持逐级合成 1h@15m -> 4h@15m 与带 funding_rate 的合成任务。
func TestCreateTaskOffsetResampleCanonicalizationDedupAndChaining(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)

	// 1. 定义哈希去重：1H@15m 与 1h@15m、4h@120m 与 4h@2h 相同。
	upper := domain.CollectionTask{
		SpaceID: "crypto", DataType: "kline_resample", TagIDs: []string{"binance_swap"},
		CollectParams: `{"source_dataset_id":"ds_15m","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1H@15m"}`,
	}
	lower := domain.CollectionTask{
		SpaceID: "crypto", DataType: "kline_resample", TagIDs: []string{"binance_swap"},
		CollectParams: `{"source_dataset_id":"ds_15m","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
	}
	require.Equal(t, CollectionTaskDefinitionHash(upper), CollectionTaskDefinitionHash(lower))

	// 2. 准备 15m 源任务（带 funding_rate），创建 15m -> 1H@15m（含 funding_rate），验证入库规范写法与重复拒绝。
	srcIDs := taskresult.ResultIDs("src-swap-15m")
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "src-swap-15m", TaskName: "永续 15m", DataType: "kline", Ingest: domain.IngestStreaming,
		TagIDs: []string{"binance_swap"}, CollectParams: `{"frequency":"15m","output_fields":["open","high","low","close","volume","funding_rate"]}`,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: srcIDs.DatasetID,
	}))
	datasets := validationDatasetSource{
		srcIDs.DatasetID: swapFundingDatasetInfo("15m", "2520h"),
	}
	fundingOffer := marketdata.FieldOffers{{
		MarketID: "crypto", Instrument: "swap", ProviderID: "binance", ProviderName: "Binance", KlineSource: true,
		Spec: marketdata.FieldSpec{ID: "funding_rate", Name: "资金费率", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: []string{"5m", "15m", "30m", "1h", "1d"}},
	}}
	service := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		datasetSrc:  datasets,
		fieldOffers: fundingOffer,
	}

	makeParams := func(m map[string]any) *structpb.Struct {
		st, err := structpb.NewStruct(m)
		require.NoError(t, err)
		return st
	}

	// 创建 1H@15m 成功，落库归一为 1h@15m，且放行 funding_rate。
	createRsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "永续偏移 1h@15m", DataType: "kline_resample",
		CollectParams: makeParams(map[string]any{
			"source_task_id":   "src-swap-15m",
			"target_frequency": "1H@15m",
			"output_fields":    []any{"open", "high", "low", "close", "volume", "funding_rate"},
		}),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, createRsp.GetRetInfo().GetCode(), createRsp.GetRetInfo().GetMsg())
	level1Task, err := db.Tasks().GetByTaskID(ctx, "crypto", createRsp.GetTaskId())
	require.NoError(t, err)
	require.Contains(t, level1Task.CollectParams, `"target_frequency":"1h@15m"`)
	require.Contains(t, level1Task.CollectParams, `"funding_rate"`)

	// 用 1h@15m 再建同名定义任务：因定义哈希相同被去重拒绝。
	dupRsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "重复偏移任务", DataType: "kline_resample",
		CollectParams: makeParams(map[string]any{
			"source_task_id":   "src-swap-15m",
			"target_frequency": "1h@15m",
			"output_fields":    []any{"open", "high", "low", "close", "volume", "funding_rate"},
		}),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, dupRsp.GetRetInfo().GetCode())
	require.Contains(t, dupRsp.GetRetInfo().GetMsg(), "same tag")

	// 3. 逐级合成 1h@15m -> 4h@15m：注册一级目标数据集后创建二级任务。
	datasets[level1Task.ResultDatasetID] = swapFundingDatasetInfo("1h@15m", "10080h")
	level2Rsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "永续偏移 4h@15m", DataType: "kline_resample",
		CollectParams: makeParams(map[string]any{
			"source_task_id":   level1Task.TaskID,
			"target_frequency": "4h@15m",
		}),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, level2Rsp.GetRetInfo().GetCode(), level2Rsp.GetRetInfo().GetMsg())
	level2Task, err := db.Tasks().GetByTaskID(ctx, "crypto", level2Rsp.GetTaskId())
	require.NoError(t, err)
	require.Contains(t, level2Task.CollectParams, `"source_frequency":"1h@15m"`)
	require.Contains(t, level2Task.CollectParams, `"target_frequency":"4h@15m"`)

	// 4. 二级任务原 output_fields 为空（全部可合成列，含 funding_rate），更新收窄到含 funding_rate 的子集应放行。
	updateRsp, err := service.UpdateTask(ctx, &pb.UpdateTaskReq{
		SpaceId: "crypto", TaskId: level2Task.TaskID,
		Task: &pb.CollectionTask{
			SpaceId: "crypto", TaskId: level2Task.TaskID, TaskName: "永续偏移 4h@15m", DataType: "kline_resample",
			CollectParams: makeParams(map[string]any{
				"source_task_id":    level1Task.TaskID,
				"source_dataset_id": level1Task.ResultDatasetID,
				"source_frequency":  "1h@15m",
				"source_series_tag": "venue:binance",
				"target_frequency":  "4h@15m",
				"output_fields":     []any{"open", "high", "low", "close", "volume", "funding_rate"},
			}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, updateRsp.GetRetInfo().GetCode(), updateRsp.GetRetInfo().GetMsg())

	// 5. 直采任务带偏移频率必须被拒绝，提示先建直采再建合成。
	directOffsetRsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "非法直采偏移", DataType: "kline", TagIds: []string{"binance_swap"},
		CollectParams: makeParams(map[string]any{"frequency": "1h@15m"}),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, directOffsetRsp.GetRetInfo().GetCode())
	require.Contains(t, directOffsetRsp.GetRetInfo().GetMsg(), "偏移 K 线只能由合成产出，请先建直采任务，再建合成任务")
}

// 选了 funding_rate 的直采任务在 CreateTask、UpdateTask 与 SetIngestMode 均拒绝使用 scf，提示改用推送（stream）或本地拉取（local）。
func TestFundingRateRejectsSCFIngestInCreateUpdateAndSetIngestMode(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)
	metadata := &taskResultMetadataFake{datasets: map[string]*storagepb.Dataset{}}
	tags := map[string]*storagepb.Tag{
		"binance_swap": {TagId: "binance_swap", Attributes: map[string]string{"sync.source": "binance", "market_type": "swap"}},
	}
	fundingOffers := marketdata.FieldOffers{{
		MarketID: "crypto", Instrument: "swap", ProviderID: "binance", ProviderName: "Binance", KlineSource: true,
		Spec: marketdata.FieldSpec{ID: "funding_rate", Name: "资金费率", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: []string{"5m", "15m", "30m", "1h", "1d"}},
	}}
	resultMgr := taskresult.NewManagerWithAPI(metadata)
	resultMgr.SetFieldOffers(fundingOffers)
	service := &Service{
		persistence:   db,
		taskRepo:      db.Tasks(),
		resultManager: resultMgr,
		fieldOffers:   fundingOffers,
		datasetSrc:    tagValidationSource{validationDatasetSource: validationDatasetSource{}, tags: tags},
	}

	makeParams := func(freq string, fields ...any) *structpb.Struct {
		st, err := structpb.NewStruct(map[string]any{"frequency": freq, "output_fields": fields})
		require.NoError(t, err)
		return st
	}

	// 1. CreateTask：funding_rate + ingest=scf 拒绝，且不建结果数据集。
	scfRsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "永续 15m scf", DataType: "kline", Ingest: domain.IngestSCF,
		TagIds: []string{"binance_swap"}, CollectParams: makeParams("15m", "open", "high", "low", "close", "volume", "funding_rate"),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, scfRsp.GetRetInfo().GetCode())
	require.Contains(t, scfRsp.GetRetInfo().GetMsg(), "funding_rate")
	require.Contains(t, scfRsp.GetRetInfo().GetMsg(), "scf")
	require.Contains(t, scfRsp.GetRetInfo().GetMsg(), "stream")
	require.Contains(t, scfRsp.GetRetInfo().GetMsg(), "local")
	require.Empty(t, metadata.datasets)

	// 2. CreateTask：funding_rate + ingest=stream / local 放行（先给 datasetSrc 放好接受回读的适配器）。
	service.datasetSrc = acceptingKlineDatasetSourceWithTags{tags: tags, freq: "15m"}
	streamRsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "永续 15m stream", DataType: "kline", Ingest: domain.IngestStreaming,
		TagIds: []string{"binance_swap"}, CollectParams: makeParams("15m", "open", "high", "low", "close", "volume", "funding_rate"),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, streamRsp.GetRetInfo().GetCode(), streamRsp.GetRetInfo().GetMsg())
	createdTask, err := db.Tasks().GetByTaskID(ctx, "crypto", streamRsp.GetTaskId())
	require.NoError(t, err)

	// 3. SetIngestMode：按数据集与按空间切到 scf 均被拒绝。
	setOneRsp, err := service.SetIngestMode(ctx, &pb.SetIngestModeReq{
		SpaceId: "crypto", DatasetId: createdTask.ResultDatasetID, Ingest: domain.IngestSCF,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, setOneRsp.GetRetInfo().GetCode())
	require.Contains(t, setOneRsp.GetRetInfo().GetMsg(), "funding_rate")
	require.Contains(t, setOneRsp.GetRetInfo().GetMsg(), "stream")

	setAllRsp, err := service.SetIngestMode(ctx, &pb.SetIngestModeReq{SpaceId: "crypto", Ingest: domain.IngestSCF})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, setAllRsp.GetRetInfo().GetCode())
	require.Contains(t, setAllRsp.GetRetInfo().GetMsg(), "funding_rate")

	// 不含 funding_rate 的直采任务单独切到 scf 仍正常放行。
	plainRsp, err := service.CreateTask(ctx, &pb.CreateTaskReq{Task: &pb.CollectionTask{
		SpaceId: "crypto", TaskName: "永续 15m 无资金费", DataType: "kline", Ingest: domain.IngestStreaming,
		TagIds: []string{"binance_swap"}, CollectParams: makeParams("15m", "open", "close"),
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, plainRsp.GetRetInfo().GetCode(), plainRsp.GetRetInfo().GetMsg())
	plainTask, err := db.Tasks().GetByTaskID(ctx, "crypto", plainRsp.GetTaskId())
	require.NoError(t, err)
	setPlainRsp, err := service.SetIngestMode(ctx, &pb.SetIngestModeReq{
		SpaceId: "crypto", DatasetId: plainTask.ResultDatasetID, Ingest: domain.IngestSCF,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, setPlainRsp.GetRetInfo().GetCode(), setPlainRsp.GetRetInfo().GetMsg())

	// 4. UpdateTask：对已存库的 ingest=scf 且含 funding_rate 的直采任务拒绝更新。
	legacyIDs := taskresult.ResultIDs("legacy-scf-funding")
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "legacy-scf-funding", TaskName: "旧任务", DataType: "kline", Ingest: domain.IngestSCF,
		TagIDs: []string{"binance_swap"}, CollectParams: `{"frequency":"15m","output_fields":["close","funding_rate"]}`,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: legacyIDs.DatasetID,
	}))
	updRsp, err := service.UpdateTask(ctx, &pb.UpdateTaskReq{
		SpaceId: "crypto", TaskId: "legacy-scf-funding",
		Task: &pb.CollectionTask{
			SpaceId: "crypto", TaskId: "legacy-scf-funding", TaskName: "旧任务改名", DataType: "kline",
			TagIds: []string{"binance_swap"}, CollectParams: makeParams("15m", "close", "funding_rate"),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, updRsp.GetRetInfo().GetCode())
	require.Contains(t, updRsp.GetRetInfo().GetMsg(), "funding_rate")
	require.Contains(t, updRsp.GetRetInfo().GetMsg(), "scf")
}

type acceptingKlineDatasetSourceWithTags struct {
	tags map[string]*storagepb.Tag
	freq string
}

func (s acceptingKlineDatasetSourceWithTags) GetDataset(_ context.Context, _ string, _ string) (storagesource.DatasetInfo, error) {
	return swapFundingDatasetInfo(s.freq, "2520h"), nil
}

func (s acceptingKlineDatasetSourceWithTags) ResolveSubjects(context.Context, string, []string) ([]domain.Subject, error) {
	return []domain.Subject{{SubjectID: "BTC-USDT", Status: "active"}}, nil
}

func (s acceptingKlineDatasetSourceWithTags) GetTag(_ context.Context, _, tagID string) (*storagepb.Tag, error) {
	return s.tags[tagID], nil
}

// PreviewKlineResampleSource 填充 BarsPerDay、EarliestResampleAt、带偏移源的候选频率与 funding_rate 输出字段。
func TestPreviewKlineResampleSourceBarsPerDayRetentionAndOffsetCandidates(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	src15mIDs := taskresult.ResultIDs("src-15m")
	srcOffsetIDs := taskresult.ResultIDs("src-1h-off15")
	srcForeverIDs := taskresult.ResultIDs("src-1h-forever")
	srcStockIDs := taskresult.ResultIDs("src-cn-5m")

	for _, task := range []domain.CollectionTask{
		{SpaceID: "crypto", TaskID: "src-15m", TaskName: "永续 15m", DataType: "kline", Ingest: domain.IngestStreaming, TagIDs: []string{"binance_swap"}, CollectParams: `{"frequency":"15m"}`, Enabled: true, ResultDatasetID: src15mIDs.DatasetID},
		{SpaceID: "crypto", TaskID: "src-1h-off15", TaskName: "合成 1h@15m", DataType: "kline_resample", CollectParams: `{"source_dataset_id":"dataset_src_15m","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`, Enabled: true, ResultDatasetID: srcOffsetIDs.DatasetID},
		{SpaceID: "crypto", TaskID: "src-1h-forever", TaskName: "永久 1h", DataType: "kline", Ingest: domain.IngestStreaming, TagIDs: []string{"binance_swap"}, CollectParams: `{"frequency":"1h"}`, Enabled: true, ResultDatasetID: srcForeverIDs.DatasetID},
		{SpaceID: "stockcn", TaskID: "src-cn-5m", TaskName: "A股 5m", DataType: "kline", Ingest: domain.IngestLocal, TagIDs: []string{"cn_hs300"}, CollectParams: `{"frequency":"5m"}`, Enabled: true, ResultDatasetID: srcStockIDs.DatasetID},
	} {
		require.NoError(t, db.Tasks().Create(ctx, task))
	}

	service := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		now:         func() time.Time { return now },
		datasetSrc: validationDatasetSource{
			src15mIDs.DatasetID:     swapFundingDatasetInfo("15m", "2520h"), // 105d
			srcOffsetIDs.DatasetID:  swapFundingDatasetInfo("1h@15m", "10080h"),
			srcForeverIDs.DatasetID: swapFundingDatasetInfo("1h", "forever"),
			srcStockIDs.DatasetID: {
				DataSourceID: "eastmoney", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "5m",
				Alignment: "session", SubjectTags: []string{"cn_hs300"}, Retention: "",
				Attributes: map[string]string{"calendar": "cn_stock", "series_tag": "default", "market_type": "equity"},
				ColumnTypes: map[string]storagepb.FieldValueType{
					"open": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "high": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"low": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "close": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "amount": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
				},
			},
		},
	}

	// 1. 15m -> 1h@15m：BarsPerDay=24，EarliestResampleAt=now-2520h，AllowedOutputFields 包含 funding_rate。
	rsp, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "src-15m", TargetFrequency: "1H@15m",
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Empty(t, rsp.GetValidationError())
	require.EqualValues(t, 24, rsp.GetBarsPerDay())
	require.Equal(t, now.Add(-2520*time.Hour).UnixMilli(), rsp.GetEarliestResampleAt())
	var hasFunding bool
	for _, opt := range rsp.GetAllowedOutputFields() {
		if opt.GetFieldId() == "funding_rate" {
			hasFunding = true
			require.Equal(t, "资金费率", opt.GetDisplayName())
			require.Equal(t, marketdata.GroupDerivatives, opt.GetGroup())
			require.Equal(t, "double", opt.GetValueType())
		}
	}
	require.True(t, hasFunding, "源含 funding_rate 时预览可选字段应列出 funding_rate")

	// 2. 15m 不传目标频率：BarsPerDay=0，但 EarliestResampleAt 仍有值。
	noTarget, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "src-15m",
	})
	require.NoError(t, err)
	require.Zero(t, noTarget.GetBarsPerDay())
	require.Equal(t, now.Add(-2520*time.Hour).UnixMilli(), noTarget.GetEarliestResampleAt())

	// 3. 15m -> 1h@10m（偏移不是 15m 整数倍）：ValidationError 非空，BarsPerDay=0。
	badOffset, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "src-15m", TargetFrequency: "1h@10m",
	})
	require.NoError(t, err)
	require.Contains(t, badOffset.GetValidationError(), "偏移 10 分不是源周期 15m 的整数倍")
	require.Zero(t, badOffset.GetBarsPerDay())

	// 4. 源带偏移 1h@15m：候选频率列出同偏移的更长日内周期；目标 4h@15m 的 BarsPerDay=6。
	chained, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "src-1h-off15", TargetFrequency: "4h@15m",
	})
	require.NoError(t, err)
	require.Empty(t, chained.GetValidationError())
	require.Equal(t, []string{"2h@15m", "3h@15m", "4h@15m", "6h@15m", "8h@15m", "12h@15m"}, chained.GetAllowedFrequencies())
	require.EqualValues(t, 6, chained.GetBarsPerDay())
	require.Equal(t, now.Add(-10080*time.Hour).UnixMilli(), chained.GetEarliestResampleAt())

	// 5. 永久保留源：EarliestResampleAt=0；目标 1d 的 BarsPerDay=1。
	foreverRsp, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "src-1h-forever", TargetFrequency: "1d",
	})
	require.NoError(t, err)
	require.Empty(t, foreverRsp.GetValidationError())
	require.EqualValues(t, 1, foreverRsp.GetBarsPerDay())
	require.Zero(t, foreverRsp.GetEarliestResampleAt())

	// 6. A 股 session 市场：15m -> BarsPerDay=16、1d -> BarsPerDay=1、保留期未知 -> EarliestResampleAt=0；带偏移拒绝且 BarsPerDay=0。
	stock15m, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "stockcn", SourceTaskId: "src-cn-5m", TargetFrequency: "15m",
	})
	require.NoError(t, err)
	require.Empty(t, stock15m.GetValidationError())
	require.EqualValues(t, 16, stock15m.GetBarsPerDay())
	require.Zero(t, stock15m.GetEarliestResampleAt())

	stock1d, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "stockcn", SourceTaskId: "src-cn-5m", TargetFrequency: "1d",
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, stock1d.GetBarsPerDay())

	stockOff, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "stockcn", SourceTaskId: "src-cn-5m", TargetFrequency: "1h@15m",
	})
	require.NoError(t, err)
	require.Contains(t, stockOff.GetValidationError(), "交易时段市场不支持 K 线偏移")
	require.Zero(t, stockOff.GetBarsPerDay())
}

// GetTaskResultInventory 支持偏移合成任务频率规范化与 ClockForBar 校验。
func TestGetTaskResultInventoryHandlesOffsetResampleFrequency(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)
	ids := taskresult.ResultIDs("task-rs-off")
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-rs-off", TaskName: "offset 1h@15m", DataType: "kline_resample",
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: ids.DatasetID,
		CollectParams: `{"source_dataset_id":"src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1H@15m"}`,
	}))
	metadata := newTaskResultMetadataFake(ids, "task-rs-off")
	metadata.datasets[ids.DatasetID].Alignment = "epoch_utc"
	metadata.datasets[ids.DatasetID].Frequency = "1h@15m"
	service := &Service{persistence: db, taskRepo: db.Tasks(), resultManager: taskresult.NewManagerWithAPI(metadata)}

	rsp, err := service.GetTaskResultInventory(ctx, &pb.GetTaskResultInventoryReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Len(t, rsp.GetEntries(), 1)
	require.Equal(t, "1h@15m", rsp.GetEntries()[0].GetFrequency())
	require.Equal(t, "UTC", rsp.GetEntries()[0].GetTimezone())
	require.Empty(t, rsp.GetEntries()[0].GetCalendarId())

	// session 市场错误入库了偏移频率时，清单构建必须报错而非静默输出。
	badIDs := taskresult.ResultIDs("task-bad-session-off")
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "stockcn", TaskID: "task-bad-session-off", TaskName: "bad session offset", DataType: "kline_resample",
		Enabled: false, PrepareState: domain.PrepareStatePending, ResultDatasetID: badIDs.DatasetID,
		CollectParams: `{"source_dataset_id":"src","source_frequency":"15m","source_series_tag":"default","target_frequency":"1h@15m"}`,
	}))
	badRsp, err := service.GetTaskResultInventory(ctx, &pb.GetTaskResultInventoryReq{SpaceId: "stockcn"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, badRsp.GetRetInfo().GetCode())
	require.Contains(t, badRsp.GetRetInfo().GetMsg(), "交易时段市场不支持 K 线偏移")
}

// 多级串联合成（15m -> 1h@15m -> 4h@15m）下，PreviewKlineResampleSource 与 SubmitKlineResampleJob 沿
// Attributes["source_dataset_id"] 追溯整条合成链最短有限保留期（含防环与 8 跳上限），且提交时按向外对齐后的首桶起点校验。
func TestMultiLevelResampleRetentionPreviewSubmitCycleAndHopLimit(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	ds15m := "dataset_src_15m"
	ds1hOff := "dataset_rs_1h_off15"
	ds4hOff := "dataset_rs_4h_off15"
	dsForeverMid := "dataset_rs_forever_mid"
	dsCycleA := "dataset_cycle_a"
	dsCycleB := "dataset_cycle_b"

	withUpstream := func(freq, retention, upstreamID string) storagesource.DatasetInfo {
		info := swapFundingDatasetInfo(freq, retention)
		if upstreamID != "" {
			info.Attributes["source_dataset_id"] = upstreamID
		}
		return info
	}

	for _, task := range []domain.CollectionTask{
		{
			SpaceID: "crypto", TaskID: "t-15m", TaskName: "直采 15m", DataType: "kline", Ingest: domain.IngestStreaming,
			TagIDs: []string{"binance_swap"}, CollectParams: `{"frequency":"15m"}`, Enabled: true, PrepareState: domain.PrepareStateReady,
			ResultDatasetID: ds15m,
		},
		{
			SpaceID: "crypto", TaskID: "t-1h-off15", TaskName: "一级合成 1h@15m", DataType: "kline_resample",
			CollectParams: `{"source_dataset_id":"dataset_src_15m","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
			Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: ds1hOff,
		},
		{
			SpaceID: "crypto", TaskID: "t-4h-off15", TaskName: "二级合成 4h@15m", DataType: "kline_resample",
			CollectParams: `{"source_dataset_id":"dataset_rs_1h_off15","source_frequency":"1h@15m","source_series_tag":"venue:binance","target_frequency":"4h@15m"}`,
			Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: ds4hOff,
		},
		{
			SpaceID: "crypto", TaskID: "t-forever-mid", TaskName: "永久中继 1h@15m", DataType: "kline_resample",
			CollectParams: `{"source_dataset_id":"dataset_src_15m","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
			Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: dsForeverMid,
		},
		{
			SpaceID: "crypto", TaskID: "t-cycle-a", TaskName: "环路测试", DataType: "kline_resample",
			CollectParams: `{"source_dataset_id":"dataset_cycle_b","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
			Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: dsCycleA,
		},
	} {
		require.NoError(t, db.Tasks().Create(ctx, task))
	}

	// 15m 仅保留 24h，1h@15m 自身保留 10080h（420 天）。
	datasets := validationDatasetSource{
		ds15m:        withUpstream("15m", "24h", ""),
		ds1hOff:      withUpstream("1h@15m", "10080h", ds15m),
		ds4hOff:      withUpstream("4h@15m", "10080h", ds1hOff),
		dsForeverMid: withUpstream("1h@15m", "forever", ds15m),
		dsCycleA:     withUpstream("1h@15m", "72h", dsCycleB),
		dsCycleB:     withUpstream("15m", "48h", dsCycleA),
	}
	service := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		now:         func() time.Time { return now },
		datasetSrc:  datasets,
	}

	// 1. 预览 1h@15m -> 4h@15m：EarliestResampleAt 必须受上游 15m 的 24h 约束，而非直接源 1h@15m 的 10080h。
	preview, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "t-1h-off15", TargetFrequency: "4h@15m",
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, preview.GetRetInfo().GetCode())
	require.Empty(t, preview.GetValidationError())
	require.Equal(t, now.Add(-24*time.Hour).UnixMilli(), preview.GetEarliestResampleAt())

	// 2. 直接源保留期为 forever，但上游 15m 为 24h：仍取上游有限保留期 24h。
	foreverPreview, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "t-forever-mid", TargetFrequency: "4h@15m",
	})
	require.NoError(t, err)
	require.Equal(t, now.Add(-24*time.Hour).UnixMilli(), foreverPreview.GetEarliestResampleAt())

	// 3. 环路保护（cycleA -> cycleB -> cycleA）：不死循环，取环上最短有限保留期 48h。
	cyclePreview, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "crypto", SourceTaskId: "t-cycle-a", TargetFrequency: "4h@15m",
	})
	require.NoError(t, err)
	require.Equal(t, now.Add(-48*time.Hour).UnixMilli(), cyclePreview.GetEarliestResampleAt())

	// 4. 跳数上限保护（超过 8 跳的上游不再继续查询）：前 8 跳均 100h，第 9 跳为 12h 应被截断。
	hopDatasets := validationDatasetSource{}
	for i := 0; i <= maxResampleRetentionHops+2; i++ {
		id := fmt.Sprintf("ds_hop_%d", i)
		upstreamID := ""
		if i < maxResampleRetentionHops+2 {
			upstreamID = fmt.Sprintf("ds_hop_%d", i+1)
		}
		ret := "100h"
		if i == maxResampleRetentionHops+1 {
			ret = "12h"
		}
		hopDatasets[id] = withUpstream("1h@15m", ret, upstreamID)
	}
	hopSvc := &Service{datasetSrc: hopDatasets}
	win, label, bounded := hopSvc.effectiveSourceRetention(ctx, "crypto", "ds_hop_0", hopDatasets["ds_hop_0"])
	require.True(t, bounded)
	require.Equal(t, 100*time.Hour, win)
	require.Equal(t, "100h", label)

	// 5. SubmitKlineResampleJob（二级任务 t-4h-off15）：
	//    5a) start 落在上游 15m 的 24h 之前（但仍在直接源 1h@15m 的 10080h 之内）-> 拒绝，报 24h。
	tooOld, err := service.SubmitKlineResampleJob(ctx, &pb.SubmitKlineResampleJobReq{
		SpaceId: "crypto", TaskId: "t-4h-off15", RequestId: "req-too-old",
		Start: now.Add(-30 * time.Hour).Format(time.RFC3339), End: now.Add(-20 * time.Hour).Format(time.RFC3339),
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, tooOld.GetRetInfo().GetCode())
	require.Contains(t, tooOld.GetRetInfo().GetMsg(), "older than source Dataset retention 24h")

	//    5b) 原始 req.Start == now-24h (12-11T08:00Z) 未早于 24h，但 4h@15m 向外对齐后的首桶起点是 12-11T04:15Z < 12-11T08:00Z -> 必须拒绝！
	alignedTooOld, err := service.SubmitKlineResampleJob(ctx, &pb.SubmitKlineResampleJobReq{
		SpaceId: "crypto", TaskId: "t-4h-off15", RequestId: "req-aligned-old",
		Start: "2026-12-11T08:00:00Z", End: "2026-12-11T12:15:00Z",
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, alignedTooOld.GetRetInfo().GetCode())
	require.Contains(t, alignedTooOld.GetRetInfo().GetMsg(), "older than source Dataset retention 24h")

	//    5c) 向外对齐后的首桶起点为 12-11T08:15Z >= 12-11T08:00Z -> 通过并按首桶起点落库。
	okRsp, err := service.SubmitKlineResampleJob(ctx, &pb.SubmitKlineResampleJobReq{
		SpaceId: "crypto", TaskId: "t-4h-off15", RequestId: "req-aligned-ok",
		Start: "2026-12-11T08:30:00Z", End: "2026-12-11T16:15:00Z",
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, okRsp.GetRetInfo().GetCode(), okRsp.GetRetInfo().GetMsg())
	require.True(t, okRsp.GetCreated())
	require.Equal(t, "2026-12-11T08:15:00Z", okRsp.GetJob().GetStart())
	require.Equal(t, "2026-12-11T16:15:00Z", okRsp.GetJob().GetEnd())
}
