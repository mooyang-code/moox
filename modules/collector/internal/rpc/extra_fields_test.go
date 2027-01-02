package rpc

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	collectorschema "github.com/mooyang-code/moox/modules/collector/schema"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// testFieldOffers：funding_rate 只有币安永续有来源（K 线来源提供的字段，只给币安的任务）；basis 现货和永续都有来源，只支持 1h。
func testFieldOffers() marketdata.FieldOffers {
	funding := marketdata.FieldSpec{ID: "funding_rate", Name: "资金费率", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: []string{"1h", "1d"}}
	basis := marketdata.FieldSpec{ID: "basis", Name: "基差", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}}
	return marketdata.FieldOffers{
		{MarketID: "crypto", Instrument: "swap", ProviderID: "binance", ProviderName: "Binance", Spec: funding, KlineSource: true},
		{MarketID: "crypto", Instrument: "spot", ProviderID: "fake_basis", ProviderName: "模拟基差", Spec: basis},
		{MarketID: "crypto", Instrument: "swap", ProviderID: "fake_basis", ProviderName: "模拟基差", Spec: basis},
	}
}

// 附加字段的通用校验：任务频率要在字段适用的频率里；任务的（市场, 品种）下要有来源；重采样不能选。
func TestValidateCollectionTaskTagRoutesExtraFields(t *testing.T) {
	tags := map[string]*storagepb.Tag{
		"binance_spot": {TagId: "binance_spot", Attributes: map[string]string{"sync.source": "binance", "market_type": "spot"}},
		"binance_swap": {TagId: "binance_swap", Attributes: map[string]string{"sync.source": "binance", "market_type": "swap"}},
		"okx_swap":     {TagId: "okx_swap", Attributes: map[string]string{"sync.source": "okx", "market_type": "swap"}},
	}
	service := &Service{datasetSrc: tagValidationSource{tags: tags}, fieldOffers: testFieldOffers()}
	validate := func(frequency, fields string, tagIDs ...string) error {
		return service.validateCollectionTaskTagRoutes(context.Background(), domain.CollectionTask{SpaceID: "crypto", DataType: "kline", TagIDs: tagIDs,
			CollectParams: `{"frequency":"` + frequency + `","output_fields":[` + fields + `]}`})
	}
	require.NoError(t, validate("1h", `"close","basis"`, "binance_spot"))
	require.NoError(t, validate("1h", `"close","basis","funding_rate"`, "binance_swap"))
	// 频率不在字段适用的频率里。
	require.ErrorContains(t, validate("1d", `"close","basis"`, "binance_spot"), "输出字段 basis 只支持 1h 频率")
	require.ErrorContains(t, validate("1m", `"close","funding_rate"`, "binance_swap"), "输出字段 funding_rate 只支持 1h、1d 频率")
	// 标签的市场下没有来源。
	require.ErrorContains(t, validate("1h", `"close","basis","funding_rate"`, "binance_spot"), "输出字段 funding_rate 在标签 binance_spot 的市场 spot（数据源 binance）下没有来源")
	// 币安提供的资金费率只给币安的任务：OKX 永续选不了；不是 K 线来源提供的字段（basis）不限数据源。
	require.ErrorContains(t, validate("1h", `"close","funding_rate"`, "okx_swap"), "输出字段 funding_rate 在标签 okx_swap 的市场 swap（数据源 okx）下没有来源")
	require.NoError(t, validate("1h", `"close","basis"`, "okx_swap"))
	// 不是附加字段的输出字段不受这条规则约束。
	require.NoError(t, validate("1m", `"close","volume"`, "binance_spot"))

	// 字段只在自己的市场里是附加字段：别的空间选它不走这条规则（建列时按不认识的字段拒绝）。
	require.NoError(t, service.validateCollectionTaskTagRoutes(context.Background(), domain.CollectionTask{SpaceID: "stockcn", DataType: "kline_resample",
		CollectParams: `{"source_dataset_id":"a","source_frequency":"1m","target_frequency":"1h","source_series_tag":"default","output_fields":["close","basis"]}`}))
	// 重采样不合成非规则表附加字段（如 basis），但放行已登记归约规则的 funding_rate（源是否有该列由源数据集校验检查）。
	require.ErrorContains(t, service.validateCollectionTaskTagRoutes(context.Background(), domain.CollectionTask{SpaceID: "crypto", DataType: "kline_resample",
		CollectParams: `{"source_dataset_id":"a","source_frequency":"1m","target_frequency":"1h","source_series_tag":"venue:binance","output_fields":["close","basis"]}`}),
		"重采样不能合成附加字段 basis")
	require.NoError(t, service.validateCollectionTaskTagRoutes(context.Background(), domain.CollectionTask{SpaceID: "crypto", DataType: "kline_resample",
		CollectParams: `{"source_dataset_id":"a","source_frequency":"15m","target_frequency":"1h@15m","source_series_tag":"venue:binance","output_fields":["close","funding_rate"]}`}))

	// 云函数名按任务的空间、数据源与品种校验长度，超长时拒绝建任务。
	var checked []string
	service.checkFunctionNames = func(spaceID, provider, marketType string) error {
		checked = []string{spaceID, provider, marketType}
		return fmt.Errorf("云函数名超长")
	}
	require.EqualError(t, validate("1h", `"close"`, "okx_swap"), "云函数名超长")
	require.Equal(t, []string{"crypto", "okx", "swap"}, checked)
}

// A 股 1h 任务可以选 adj_factor，但不能选仅支持 1d 的行业字段；同时接受 1h 频率本身。
func TestValidateStockCN1hTaskAcceptsAdjFactorAndRejectsDailyOnlyField(t *testing.T) {
	tags := map[string]*storagepb.Tag{
		"cn_hs300": {TagId: "cn_hs300", Attributes: map[string]string{"sync.source": "eastmoney", "market_type": "equity"}},
	}
	offers := marketdata.FieldOffers{
		{MarketID: "stockcn", Instrument: "equity", ProviderID: "sinahfq", ProviderName: "新浪后复权",
			Spec: marketdata.FieldSpec{ID: "adj_factor", Name: "复权因子", Group: marketdata.GroupAdjust, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1d", "1h"}}},
		{MarketID: "stockcn", Instrument: "equity", ProviderID: "swindustry", ProviderName: "申万行业",
			Spec: marketdata.FieldSpec{ID: "sw_l1", Name: "申万一级行业", Group: marketdata.GroupIndustry, Type: marketdata.FieldTypeInt, Fill: "prev", Frequencies: []string{"1d"}}},
	}
	service := &Service{
		datasetSrc:  tagValidationSource{tags: tags},
		fieldOffers: offers,
		checkKlineFrequency: func(marketID, marketType, providerID, frequency string) error {
			if marketID == "stockcn" && marketType == "equity" && (frequency == "1m" || frequency == "5m" || frequency == "1h" || frequency == "1d") {
				return nil
			}
			return fmt.Errorf("%s/%s 不支持 %s", marketID, marketType, frequency)
		},
	}
	validate := func(frequency, fields string) error {
		return service.validateCollectionTaskTagRoutes(context.Background(), domain.CollectionTask{
			SpaceID: "stockcn", DataType: "kline", TagIDs: []string{"cn_hs300"},
			CollectParams: `{"frequency":"` + frequency + `","output_fields":[` + fields + `]}`,
		})
	}
	require.NoError(t, validate("1h", `"open","high","low","close","volume","amount","adj_factor"`))
	require.ErrorContains(t, validate("1h", `"close","adj_factor","sw_l1"`), "输出字段 sw_l1 只支持 1d 频率")
	require.Error(t, validate("15m", `"close"`), "未路由的 15m 应被频率校验拒绝")
}

// 改任务只能减少输出字段：新增基础字段或附加字段都拒绝，提示新建任务。
func TestAddedOutputFields(t *testing.T) {
	service := &Service{fieldOffers: testFieldOffers()}
	require.Empty(t, service.addedOutputFields("crypto", []string{"close", "volume", "funding_rate"}, []string{"close"}), "减少可以")
	require.Empty(t, service.addedOutputFields("crypto", []string{"close", "volume"}, []string{"volume", "close"}))
	require.Equal(t, []string{"open"}, service.addedOutputFields("crypto", []string{"close", "volume"}, []string{"close", "open"}), "新增基础字段")
	require.Equal(t, []string{"funding_rate"}, service.addedOutputFields("crypto", []string{"close"}, []string{"close", "funding_rate"}), "新增附加字段")
	// 原来没有显式选择（全部默认字段）：收窄到基础字段是减少，选附加字段是新增。
	require.Empty(t, service.addedOutputFields("crypto", nil, []string{"close", "volume"}))
	require.Equal(t, []string{"basis"}, service.addedOutputFields("crypto", nil, []string{"close", "basis"}))
}

func TestUpdateTaskRejectsAddedOutputFields(t *testing.T) {
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.ApplySchema(collectorschema.AllSQL()))
	require.NoError(t, db.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-1", TaskName: "swap 1h",
		DataType: "kline", CollectParams: `{"frequency":"1h","output_fields":["close","volume"]}`,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset-1",
	}))
	service := &Service{taskRepo: db.Tasks(), fieldOffers: testFieldOffers(), datasetSrc: validationDatasetSource{
		"dataset-1": storagesource.DatasetInfo{DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1h", SubjectTags: []string{"binance_swap"}, Attributes: map[string]string{"market_type": "swap"}},
	}}
	update := func(fields ...any) *pb.UpdateTaskRsp {
		params, structErr := structpb.NewStruct(map[string]any{"frequency": "1h", "output_fields": fields})
		require.NoError(t, structErr)
		rsp, callErr := service.UpdateTask(context.Background(), &pb.UpdateTaskReq{SpaceId: "crypto", TaskId: "task-1",
			Task: &pb.CollectionTask{SpaceId: "crypto", TaskId: "task-1", TaskName: "swap 1h", DataType: "kline", CollectParams: params}})
		require.NoError(t, callErr)
		return rsp
	}
	for _, added := range []string{"open", "funding_rate"} {
		rsp := update("close", "volume", added)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), added)
		require.Contains(t, rsp.GetRetInfo().GetMsg(), "输出字段只能减少，不能新增（"+added+"）")
		require.Contains(t, rsp.GetRetInfo().GetMsg(), "请创建新任务")
	}
	// 减少不拦：走到后面的结果数据集改列（这个测试没有配结果管理器）。
	rsp := update("close")
	require.NotContains(t, rsp.GetRetInfo().GetMsg(), "只能减少")
	require.Contains(t, rsp.GetRetInfo().GetMsg(), "没有配置任务结果管理，无法准备结果数据集")
	// 字段不变时照常更新。
	require.Equal(t, pb.ErrorCode_SUCCESS, update("volume", "close").GetRetInfo().GetCode())
}

// GetDataTypeConfigs 一次返回所有任务类型的频率选项、基础输出字段与附加字段。
func TestGetDataTypeConfigsListsFrequencyAndFields(t *testing.T) {
	find := func(configs []*pb.DataTypeConfig, dataType string) *pb.DataTypeConfig {
		for _, cfg := range configs {
			if cfg.GetDataType() == dataType {
				return cfg
			}
		}
		return nil
	}
	service := &Service{fieldOffers: testFieldOffers()}
	rsp, err := service.GetDataTypeConfigs(context.Background(), &pb.GetDataTypeConfigsReq{})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	kline := find(rsp.GetConfigs(), "kline")
	require.NotNil(t, kline)
	require.NotEmpty(t, kline.GetFrequencyOptions())
	options := kline.GetExtraFields()
	require.Len(t, options, 3)
	require.Equal(t, "funding_rate", options[0].GetFieldId())
	require.Equal(t, "crypto", options[0].GetMarketId())
	require.Equal(t, "swap", options[0].GetInstrumentType())
	require.Equal(t, []string{"1h", "1d"}, options[0].GetFrequencies())
	require.Equal(t, "binance", options[0].GetProviderId())
	require.Equal(t, "Binance", options[0].GetProviderName())
	require.Equal(t, "模拟基差", options[1].GetProviderName())
	// 显示名、分组、值类型与填充策略取自字段规格。
	require.Equal(t, "资金费率", options[0].GetDisplayName())
	require.Equal(t, marketdata.GroupDerivatives, options[0].GetGroup())
	require.Equal(t, "double", options[0].GetValueType())
	require.Equal(t, "zero", options[0].GetFill())
	require.Equal(t, "double", options[1].GetValueType())
	require.Equal(t, "prev", options[1].GetFill())

	// 验证整型字段与空填充策略原样透传。
	intService := &Service{fieldOffers: marketdata.FieldOffers{
		{MarketID: "stockcn", Instrument: "equity", ProviderID: "swsresearch", Spec: marketdata.FieldSpec{
			ID: "sw_l1_code", Name: "申万一级代码", Group: marketdata.GroupIndustry, Type: marketdata.FieldTypeInt, Fill: "", Frequencies: []string{"1d"},
		}},
	}}
	intRsp, err := intService.GetDataTypeConfigs(context.Background(), &pb.GetDataTypeConfigsReq{})
	require.NoError(t, err)
	intOptions := find(intRsp.GetConfigs(), "kline").GetExtraFields()
	require.Len(t, intOptions, 1)
	require.Equal(t, "int", intOptions[0].GetValueType())
	require.Empty(t, intOptions[0].GetFill())

	// 基础输出字段与建结果数据集列是同一份定义，管理台不另抄。
	base := kline.GetBaseOutputFields()
	require.Len(t, base, len(taskresult.KlineOutputFields))
	require.Equal(t, "open", base[0].GetFieldId())
	require.Equal(t, "开盘价", base[0].GetDisplayName())
	require.Equal(t, taskresult.GroupQuote, base[0].GetGroup())
	require.Equal(t, "double", base[0].GetValueType())
	for _, field := range base {
		require.NotEmpty(t, field.GetDisplayName(), field.GetFieldId())
		require.NotEmpty(t, field.GetGroup(), field.GetFieldId())
		require.NotEmpty(t, field.GetValueType(), field.GetFieldId())
	}
	ids := make([]string, 0, len(base))
	for _, field := range base {
		ids = append(ids, field.GetFieldId())
	}
	require.Contains(t, ids, "amount_quality")
	require.NotContains(t, ids, "funding_rate", "附加字段不在基础字段里")

	resample := find(rsp.GetConfigs(), "kline_resample")
	require.NotNil(t, resample)
	require.Empty(t, resample.GetFrequencyOptions(), "重采样的目标频率由源数据集预览接口动态决定")
	require.Empty(t, resample.GetExtraFields(), "重采样没有附加字段")
	resampleBase := resample.GetBaseOutputFields()
	require.NotEmpty(t, resampleBase, "重采样必须返回可合成的基础输出字段供管理台选择")
	resampleIDs := make([]string, 0, len(resampleBase))
	for _, field := range resampleBase {
		require.NotEmpty(t, field.GetDisplayName(), field.GetFieldId())
		require.NotEmpty(t, field.GetGroup(), field.GetFieldId())
		require.NotEmpty(t, field.GetValueType(), field.GetFieldId())
		resampleIDs = append(resampleIDs, field.GetFieldId())
	}
	require.Equal(t, []string{
		"open", "high", "low", "close", "volume", "quote_volume", "trade_num",
		"taker_buy_volume", "taker_buy_quote_volume", "amount",
		"funding_rate", "funding_count", "premium_index", "mark_basis",
		"open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio",
	}, resampleIDs)
	require.NotContains(t, ids, "taker_buy_volume", "币安专属附加字段绝不加进全市场通用的 KlineOutputFields")
	require.NotContains(t, ids, "taker_buy_quote_volume", "币安专属附加字段绝不加进全市场通用的 KlineOutputFields")
	require.NotContains(t, resampleIDs, "close_time", "重采样基础字段不含原始采集元信息列")
	require.NotContains(t, resampleIDs, "amount_quality")
	byID := map[string]*pb.OutputFieldOption{}
	for _, opt := range resampleBase {
		byID[opt.GetFieldId()] = opt
	}
	for _, want := range []struct {
		id, name, valType string
	}{
		{"funding_rate", "资金费率", "double"},
		{"funding_count", "资金费结算次数", "int"},
		{"premium_index", "永续溢价指数", "double"},
		{"mark_basis", "标记基差", "double"},
		{"open_interest", "持仓量（币）", "double"},
		{"oi_value", "持仓价值（USD）", "double"},
		{"ls_account_ratio", "全市场多空人数比", "double"},
		{"top_ls_account_ratio", "大户多空人数比", "double"},
		{"top_ls_position_ratio", "大户多空持仓比", "double"},
	} {
		opt := byID[want.id]
		require.NotNil(t, opt, want.id)
		require.Equal(t, want.name, opt.GetDisplayName(), want.id)
		require.Equal(t, marketdata.GroupDerivatives, opt.GetGroup(), want.id)
		require.Equal(t, want.valType, opt.GetValueType(), want.id)
	}
}

// UpdateTask 更新重采样任务时必须校验重采样参数与输出字段，防止写入 close_time 或跨市场字段把任务打进 error。
func TestUpdateTaskValidatesResampleParamsAndOutputFields(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)

	cryptoIDs := taskresult.ResultIDs("resample-crypto")
	stockIDs := taskresult.ResultIDs("resample-stock")
	cryptoCollectParams := `{"source_dataset_id":"dataset_src_crypto","source_frequency":"1m","source_series_tag":"venue:binance","target_frequency":"5m"}`
	stockCollectParams := `{"source_dataset_id":"dataset_src_stock","source_frequency":"1m","source_series_tag":"default","target_frequency":"5m"}`

	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "resample-crypto", TaskName: "crypto 5m", DataType: "kline_resample",
		TagIDs: []string{"binance_spot"}, CollectParams: cryptoCollectParams,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: cryptoIDs.DatasetID,
	}))
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "stockcn", TaskID: "resample-stock", TaskName: "stockcn 5m", DataType: "kline_resample",
		TagIDs: []string{"stockcn_all"}, CollectParams: stockCollectParams,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: stockIDs.DatasetID,
	}))

	metadata := &taskResultMetadataFake{datasets: map[string]*storagepb.Dataset{
		cryptoIDs.DatasetID: newTaskResultMetadataFake(cryptoIDs, "resample-crypto").datasets[cryptoIDs.DatasetID],
		stockIDs.DatasetID:  newTaskResultMetadataFake(stockIDs, "resample-stock").datasets[stockIDs.DatasetID],
	}}
	service := &Service{
		persistence:   db,
		taskRepo:      db.Tasks(),
		resultManager: taskresult.NewManagerWithAPI(metadata),
		datasetSrc: validationDatasetSource{
			"dataset_src_crypto": storagesource.DatasetInfo{
				DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1m",
				Alignment: "epoch_utc", SubjectTags: []string{"binance_spot"}, Attributes: map[string]string{"market_type": "spot"},
				ColumnTypes: map[string]storagepb.FieldValueType{
					"open": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "high": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"low": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "close": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "quote_volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"trade_num": storagepb.FieldValueType_FIELD_VALUE_TYPE_INT,
				},
			},
			"dataset_src_stock": storagesource.DatasetInfo{
				DataSourceID: "stockcn", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1m",
				Alignment: "session", SubjectTags: []string{"stockcn_all"}, Attributes: map[string]string{"market_type": "equity", "calendar": "cn_stock"},
				ColumnTypes: map[string]storagepb.FieldValueType{
					"open": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "high": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"low": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "close": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "amount": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
				},
			},
		},
	}

	updateResample := func(spaceID, taskID, taskName, sourceDataset, seriesTag string, outputFields []any) *pb.UpdateTaskRsp {
		body := map[string]any{
			"source_dataset_id": sourceDataset, "source_frequency": "1m", "source_series_tag": seriesTag,
			"target_frequency": "5m", "output_fields": outputFields,
		}
		params, err := structpb.NewStruct(body)
		require.NoError(t, err)
		rsp, err := service.UpdateTask(ctx, &pb.UpdateTaskReq{
			SpaceId: spaceID, TaskId: taskID,
			Task: &pb.CollectionTask{SpaceId: spaceID, TaskId: taskID, TaskName: taskName, DataType: "kline_resample", CollectParams: params},
		})
		require.NoError(t, err)
		return rsp
	}

	// crypto 合成任务拒绝 close_time、A 股专属字段 amount 与 funding_rate。
	for _, bad := range []string{"close_time", "amount", "funding_rate"} {
		rsp := updateResample("crypto", "resample-crypto", "crypto 5m", "dataset_src_crypto", "venue:binance", []any{"close", bad})
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "crypto 应拒绝 %s", bad)
		require.Contains(t, rsp.GetRetInfo().GetMsg(), bad)
	}
	// stockcn 合成任务拒绝 close_time 与 crypto 专属字段 quote_volume / trade_num。
	for _, bad := range []string{"close_time", "quote_volume", "trade_num"} {
		rsp := updateResample("stockcn", "resample-stock", "stockcn 5m", "dataset_src_stock", "default", []any{"close", bad})
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), "stockcn 应拒绝 %s", bad)
		require.Contains(t, rsp.GetRetInfo().GetMsg(), bad)
	}

	// 被拒绝的更新不能修改数据库记录，也不能破坏 PrepareStateReady。
	storedCrypto, err := db.Tasks().GetByTaskID(ctx, "crypto", "resample-crypto")
	require.NoError(t, err)
	require.Equal(t, domain.PrepareStateReady, storedCrypto.PrepareState)
	require.NotContains(t, storedCrypto.CollectParams, "close_time")

	// 合法缩减到当前源数据集可合成字段子集时更新成功。
	rsp := updateResample("crypto", "resample-crypto", "crypto 5m", "dataset_src_crypto", "venue:binance", []any{"open", "close", "quote_volume"})
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	updatedCrypto, err := db.Tasks().GetByTaskID(ctx, "crypto", "resample-crypto")
	require.NoError(t, err)
	require.NotContains(t, updatedCrypto.CollectParams, `"provider"`)
	require.NotContains(t, updatedCrypto.CollectParams, `"market_type"`)
	require.NotContains(t, updatedCrypto.CollectParams, `"alignment"`)

	rsp = updateResample("stockcn", "resample-stock", "stockcn 5m", "dataset_src_stock", "default", []any{"open", "close", "amount"})
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
}

// PreviewKlineResampleSource 从源数据集元数据派生 alignment/calendar_id/allowed_output_fields，
// 优先读源数据集属性中的序列标签，并支持自定义空间下的 5 列 OHLCV 数据集。
func TestPreviewKlineResampleSourceUsesDatasetMetadataAndColumns(t *testing.T) {
	ctx := context.Background()
	db := openCollectorTestStore(t)
	srcIDs := taskresult.ResultIDs("src-custom")
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "sandbox", TaskID: "src-custom", TaskName: "外部导入 5m", DataType: "kline", Ingest: domain.IngestLocal,
		TagIDs: []string{"ext_tag"}, CollectParams: `{"frequency":"5m"}`, Enabled: true, ResultDatasetID: srcIDs.DatasetID,
	}))
	service := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		datasetSrc: validationDatasetSource{
			srcIDs.DatasetID: storagesource.DatasetInfo{
				DataSourceID: "external_csv", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "5m",
				Alignment: "session", SubjectTags: []string{"ext_tag"},
				Attributes: map[string]string{"calendar": "cn_stock", "series_tag": "ext:csv"},
				ColumnTypes: map[string]storagepb.FieldValueType{
					"open": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "high": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"low": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "close": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
					"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
				},
			},
		},
	}

	rsp, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "sandbox", SourceTaskId: "src-custom", TargetFrequency: "15m",
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, "ext:csv", rsp.GetSourceSeriesTag())
	require.Equal(t, "session", rsp.GetAlignment())
	require.Equal(t, "cn_stock", rsp.GetCalendarId())
	require.Empty(t, rsp.GetValidationError())
	var fieldIDs []string
	for _, f := range rsp.GetAllowedOutputFields() {
		fieldIDs = append(fieldIDs, f.GetFieldId())
	}
	require.Equal(t, []string{"open", "high", "low", "close", "volume"}, fieldIDs)

	// 45m 不能整除 cn_stock 交易时段，预览报错。
	badRsp, err := service.PreviewKlineResampleSource(ctx, &pb.PreviewKlineResampleSourceReq{
		SpaceId: "sandbox", SourceTaskId: "src-custom", TargetFrequency: "45m",
	})
	require.NoError(t, err)
	require.Contains(t, badRsp.GetValidationError(), "不能整除")
}

// 永续溢价/基差（premium_index、mark_basis）的采集方式约束：
//   - 拒绝 stream 推送采集（CreateTask / UpdateTask / SetIngestMode）；
//   - 单选溢价/基差支持 local 与 scf；
//   - 同时选 funding_rate 与 premium_index/mark_basis 只支持 local（同时拒绝 stream 与 scf）。
func TestStreamExtraFieldsIngestValidation(t *testing.T) {
	require.NoError(t, checkStreamExtraFields(domain.IngestLocal, []string{"close", domain.FieldPremiumIndex, domain.FieldMarkBasis}))
	require.NoError(t, checkStreamExtraFields(domain.IngestSCF, []string{"close", domain.FieldPremiumIndex, domain.FieldMarkBasis}))
	require.NoError(t, checkStreamExtraFields(domain.IngestStreaming, []string{"close", domain.FieldFundingRate}))

	err := checkStreamExtraFields(domain.IngestStreaming, []string{"close", domain.FieldPremiumIndex})
	require.ErrorContains(t, err, domain.FieldPremiumIndex)
	require.ErrorContains(t, err, "local")
	require.ErrorContains(t, err, "scf")

	err = checkStreamExtraFields(domain.IngestStreaming, []string{"close", domain.FieldMarkBasis, domain.FieldFundingRate})
	require.ErrorContains(t, err, domain.FieldMarkBasis)
	require.ErrorContains(t, err, "local")
	require.ErrorContains(t, err, "scf 不支持的附加字段")

	// validateCollectionTask：组合校验拒绝 stream 和 scf，仅放行 local。
	baseTask := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "t1", TaskName: "永续含溢价", DataType: domain.DataTypeKline,
		TagIDs: []string{"binance_swap"},
	}
	premiumOnly := baseTask
	premiumOnly.CollectParams = `{"frequency":"1h","output_fields":["close","premium_index","mark_basis"]}`
	premiumOnly.Ingest = domain.IngestStreaming
	require.ErrorContains(t, validateCollectionTask(premiumOnly), "premium_index")
	premiumOnly.Ingest = domain.IngestLocal
	require.NoError(t, validateCollectionTask(premiumOnly))
	premiumOnly.Ingest = domain.IngestSCF
	require.NoError(t, validateCollectionTask(premiumOnly))

	bothFundingAndBasis := baseTask
	bothFundingAndBasis.CollectParams = `{"frequency":"1h","output_fields":["close","funding_rate","premium_index"]}`
	bothFundingAndBasis.Ingest = domain.IngestStreaming
	require.ErrorContains(t, validateCollectionTask(bothFundingAndBasis), "不支持推送采集")
	bothFundingAndBasis.Ingest = domain.IngestSCF
	require.ErrorContains(t, validateCollectionTask(bothFundingAndBasis), "不支持 scf")
	bothFundingAndBasis.Ingest = domain.IngestLocal
	require.NoError(t, validateCollectionTask(bothFundingAndBasis))

	// SetIngestMode：已有 local 任务含 premium_index 时，禁止切到 stream。
	ctx := context.Background()
	db := openCollectorTestStore(t)
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "basis-task", TaskName: "永续溢价 1h", DataType: domain.DataTypeKline,
		Ingest: domain.IngestLocal, TagIDs: []string{"binance_swap"},
		CollectParams: `{"frequency":"1h","output_fields":["open","high","low","close","volume","premium_index"]}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_basis_1h",
	}))
	streamSvc := NewStreamService(db, StreamSettings{}, fetchplan.NewStreamMetrics(prometheus.NewRegistry()), nil)
	hbRsp, hbErr := streamSvc.StreamHeartbeat(ctx, &pb.StreamHeartbeatReq{SpaceId: "crypto", InstanceId: "hk-1", SentAt: time.Now().UnixMilli()})
	require.NoError(t, hbErr)
	require.Equal(t, pb.ErrorCode_SUCCESS, hbRsp.GetRetInfo().GetCode())
	svc := &Service{persistence: db, taskRepo: db.Tasks(), stream: streamSvc}
	rsp, callErr := svc.SetIngestMode(ctx, &pb.SetIngestModeReq{
		SpaceId: "crypto", DatasetId: "dataset_basis_1h", Ingest: domain.IngestStreaming,
	})
	require.NoError(t, callErr)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())
	require.Contains(t, rsp.GetRetInfo().GetMsg(), "premium_index")

	// 切到 scf 允许（不含资金费字段）。
	scfRsp, callErr := svc.SetIngestMode(ctx, &pb.SetIngestModeReq{
		SpaceId: "crypto", DatasetId: "dataset_basis_1h", Ingest: domain.IngestSCF,
	})
	require.NoError(t, callErr)
	require.Equal(t, pb.ErrorCode_SUCCESS, scfRsp.GetRetInfo().GetCode(), scfRsp.GetRetInfo().GetMsg())

	// UpdateTask 完整 RPC 路径：若存量 stream 任务带有 premium_index / mark_basis（例如异常配置或构造请求），UpdateTask 必须拒绝。
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "legacy-stream-basis", TaskName: "异常流式溢价", DataType: domain.DataTypeKline,
		Ingest: domain.IngestStreaming, TagIDs: []string{"binance_swap"},
		CollectParams: `{"frequency":"1h","output_fields":["close","premium_index"]}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_legacy_stream_basis",
	}))
	updateSvc := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		datasetSrc: validationDatasetSource{
			"dataset_legacy_stream_basis": storagesource.DatasetInfo{
				DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1h",
				SubjectTags: []string{"binance_swap"}, Attributes: map[string]string{"market_type": "swap"},
			},
		},
	}
	updateParams, structErr := structpb.NewStruct(map[string]any{"frequency": "1h", "output_fields": []any{"close", domain.FieldPremiumIndex}})
	require.NoError(t, structErr)
	updRsp, updErr := updateSvc.UpdateTask(ctx, &pb.UpdateTaskReq{
		SpaceId: "crypto", TaskId: "legacy-stream-basis",
		Task: &pb.CollectionTask{
			SpaceId: "crypto", TaskId: "legacy-stream-basis", TaskName: "异常流式溢价",
			DataType: domain.DataTypeKline, CollectParams: updateParams,
		},
	})
	require.NoError(t, updErr)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, updRsp.GetRetInfo().GetCode())
	require.Contains(t, updRsp.GetRetInfo().GetMsg(), domain.FieldPremiumIndex)
	require.Contains(t, updRsp.GetRetInfo().GetMsg(), "不支持推送采集")

	// CreateTask 完整 RPC 路径：试图在 output_fields 传入内部派生输入键 __mark_close 时，建列校验必须直接拒绝。
	meta := &taskResultMetadataFake{datasets: map[string]*storagepb.Dataset{}}
	resultMgr := taskresult.NewManagerWithAPI(meta)
	resultMgr.SetFieldOffers(marketdata.FieldOffers{
		{
			MarketID: "crypto", Instrument: "swap", ProviderID: "binance", ProviderName: "Binance", KlineSource: true,
			Spec: marketdata.FieldSpec{ID: domain.FieldMarkBasis, Name: "标记基差", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}},
		},
	})
	createSvc := &Service{
		persistence:   db,
		taskRepo:      db.Tasks(),
		resultManager: resultMgr,
		fieldOffers: marketdata.FieldOffers{
			{
				MarketID: "crypto", Instrument: "swap", ProviderID: "binance", ProviderName: "Binance", KlineSource: true,
				Spec: marketdata.FieldSpec{ID: domain.FieldMarkBasis, Name: "标记基差", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}},
			},
		},
		datasetSrc: tagValidationSource{tags: map[string]*storagepb.Tag{
			"binance_swap": {TagId: "binance_swap", Attributes: map[string]string{"sync.source": "binance", "market_type": "swap"}},
		}},
	}
	maliciousParams, structErr := structpb.NewStruct(map[string]any{"frequency": "1h", "output_fields": []any{"close", domain.FieldMarkBasis, "__mark_close"}})
	require.NoError(t, structErr)
	createRsp, createErr := createSvc.CreateTask(ctx, &pb.CreateTaskReq{
		Task: &pb.CollectionTask{
			SpaceId: "crypto", TaskName: "恶意内部键", DataType: domain.DataTypeKline,
			Ingest: domain.IngestLocal, TagIds: []string{"binance_swap"}, CollectParams: maliciousParams,
		},
	})
	require.NoError(t, createErr)
	require.NotEqual(t, pb.ErrorCode_SUCCESS, createRsp.GetRetInfo().GetCode())
	require.Contains(t, createRsp.GetRetInfo().GetMsg(), "__mark_close")

	// 持仓量与多空比（open_interest / oi_value / *ls_*_ratio）：同时拒绝 stream 与 scf，仅放行 local（CreateTask / SetIngestMode / UpdateTask）。
	for _, field := range []string{
		domain.FieldOpenInterest, domain.FieldOIValue,
		domain.FieldLSAccountRatio, domain.FieldTopLSAccountRatio, domain.FieldTopLSPositionRatio,
	} {
		oiTask := baseTask
		oiTask.CollectParams = fmt.Sprintf(`{"frequency":"1h","output_fields":["close",%q]}`, field)
		oiTask.Ingest = domain.IngestStreaming
		require.ErrorContains(t, validateCollectionTask(oiTask), field)
		oiTask.Ingest = domain.IngestSCF
		require.ErrorContains(t, validateCollectionTask(oiTask), field)
		oiTask.Ingest = domain.IngestLocal
		require.NoError(t, validateCollectionTask(oiTask))
	}

	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "oi-task", TaskName: "永续持仓 1h", DataType: domain.DataTypeKline,
		Ingest: domain.IngestLocal, TagIDs: []string{"binance_swap"},
		CollectParams: `{"frequency":"1h","output_fields":["open","high","low","close","volume","open_interest","ls_account_ratio"]}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_oi_1h",
	}))
	oiStreamRsp, callErr := svc.SetIngestMode(ctx, &pb.SetIngestModeReq{
		SpaceId: "crypto", DatasetId: "dataset_oi_1h", Ingest: domain.IngestStreaming,
	})
	require.NoError(t, callErr)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, oiStreamRsp.GetRetInfo().GetCode())
	require.Contains(t, oiStreamRsp.GetRetInfo().GetMsg(), domain.FieldOpenInterest)

	oiSCFRsp, callErr := svc.SetIngestMode(ctx, &pb.SetIngestModeReq{
		SpaceId: "crypto", DatasetId: "dataset_oi_1h", Ingest: domain.IngestSCF,
	})
	require.NoError(t, callErr)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, oiSCFRsp.GetRetInfo().GetCode())
	require.Contains(t, oiSCFRsp.GetRetInfo().GetMsg(), domain.FieldOpenInterest)

	// 存量异常任务（scf + open_interest）在 UpdateTask 路径同样必须被拒绝。
	require.NoError(t, db.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "legacy-scf-oi", TaskName: "异常 SCF 持仓", DataType: domain.DataTypeKline,
		Ingest: domain.IngestSCF, TagIDs: []string{"binance_swap"},
		CollectParams: `{"frequency":"1h","output_fields":["close","open_interest"]}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_legacy_scf_oi",
	}))
	oiUpdateSvc := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		datasetSrc: validationDatasetSource{
			"dataset_legacy_scf_oi": storagesource.DatasetInfo{
				DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1h",
				SubjectTags: []string{"binance_swap"}, Attributes: map[string]string{"market_type": "swap"},
			},
		},
	}
	oiUpdateParams, structErr := structpb.NewStruct(map[string]any{"frequency": "1h", "output_fields": []any{"close", domain.FieldOpenInterest}})
	require.NoError(t, structErr)
	oiUpdRsp, oiUpdErr := oiUpdateSvc.UpdateTask(ctx, &pb.UpdateTaskReq{
		SpaceId: "crypto", TaskId: "legacy-scf-oi",
		Task: &pb.CollectionTask{
			SpaceId: "crypto", TaskId: "legacy-scf-oi", TaskName: "异常 SCF 持仓",
			DataType: domain.DataTypeKline, CollectParams: oiUpdateParams,
		},
	})
	require.NoError(t, oiUpdErr)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, oiUpdRsp.GetRetInfo().GetCode())
	require.Contains(t, oiUpdRsp.GetRetInfo().GetMsg(), domain.FieldOpenInterest)
	require.Contains(t, oiUpdRsp.GetRetInfo().GetMsg(), "不支持 scf")

	// OKX 永续选了持仓量/多空比时：allowed_lateness_seconds 留空（0，计划默认 480s）或 >= 270s 放行，显式 < 270s 拒绝。
	okxLatenessSvc := &Service{
		persistence: db,
		taskRepo:    db.Tasks(),
		fieldOffers: marketdata.FieldOffers{
			{
				MarketID: "crypto", Instrument: "swap", ProviderID: "okx", ProviderName: "OKX", KlineSource: true,
				Spec: marketdata.FieldSpec{ID: domain.FieldOpenInterest, Name: "持仓量（币）", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}},
			},
		},
		datasetSrc: tagValidationSource{tags: map[string]*storagepb.Tag{
			"okx_swap": {TagId: "okx_swap", Attributes: map[string]string{"sync.source": "okx", "market_type": "swap"}},
		}},
	}
	okxOITask := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "okx-oi-lateness", TaskName: "OKX 持仓 1h",
		DataType: domain.DataTypeKline, Ingest: domain.IngestLocal, TagIDs: []string{"okx_swap"},
	}
	okxOITask.CollectParams = `{"frequency":"1h","output_fields":["close","open_interest"],"allowed_lateness_seconds":120}`
	require.ErrorContains(t, okxLatenessSvc.validateCollectionTaskTagRoutes(ctx, okxOITask), "不得小于 270 秒")
	okxOITask.CollectParams = `{"frequency":"1h","output_fields":["close","open_interest"]}`
	require.NoError(t, okxLatenessSvc.validateCollectionTaskTagRoutes(ctx, okxOITask), "留空允许由计划默认采用 480 秒")
	okxOITask.CollectParams = `{"frequency":"1h","output_fields":["close","open_interest"],"allowed_lateness_seconds":480}`
	require.NoError(t, okxLatenessSvc.validateCollectionTaskTagRoutes(ctx, okxOITask))
}
