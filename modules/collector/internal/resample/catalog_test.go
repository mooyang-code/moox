package resample

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/client"
)

type fakeViewState struct {
	states []*storagepb.GetViewStateRsp
	index  int
}

func (f *fakeViewState) GetViewState(context.Context, *storagepb.GetViewStateReq) (*storagepb.GetViewStateRsp, error) {
	state := f.states[f.index]
	if f.index < len(f.states)-1 {
		f.index++
	}
	return state, nil
}

type catalogMetadataFake struct {
	datasets    map[string]*storagepb.Dataset
	failAt      string
	failCleanup bool
	deleteOrder []string
	// createColumns 是随 CreateDataset 一起写入的列；upsertColumns 是单独补列的次数；updateDatasets 是更新数据集的次数。
	createColumns  []string
	upsertColumns  int
	updateDatasets int
	// datasetColumns 是各数据集的列，查询索引的列按它推出（和 Storage 一样）。
	datasetColumns map[string][]*storagepb.DatasetColumn
	// buildingPolls 是 GetViewState 先回答"索引还在建"的次数。
	buildingPolls int
}

func newCatalogMetadataFake(failAt string) *catalogMetadataFake {
	return &catalogMetadataFake{
		datasets:       make(map[string]*storagepb.Dataset),
		datasetColumns: make(map[string][]*storagepb.DatasetColumn),
		failAt:         failAt,
	}
}

func (f *catalogMetadataFake) fail(action string) error {
	if f.failAt == action {
		return errors.New(action + " failed")
	}
	return nil
}

func (f *catalogMetadataFake) GetDataset(_ context.Context, req *storagepb.GetDatasetReq, _ ...client.Option) (*storagepb.GetDatasetRsp, error) {
	if err := f.fail("get_dataset"); err != nil {
		return nil, err
	}
	dataset := f.datasets[req.GetDatasetId()]
	if dataset == nil {
		return &storagepb.GetDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_DATASET_NOT_FOUND}}, nil
	}
	return &storagepb.GetDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, Dataset: dataset}, nil
}

func (f *catalogMetadataFake) UpsertDataset(_ context.Context, req *storagepb.UpsertDatasetReq, _ ...client.Option) (*storagepb.UpsertDatasetRsp, error) {
	if _, existed := f.datasets[req.GetDataset().GetDatasetId()]; existed {
		f.updateDatasets++
		if err := f.fail("update_dataset"); err != nil {
			return nil, err
		}
		dataset := proto.Clone(req.GetDataset()).(*storagepb.Dataset)
		f.datasets[dataset.GetDatasetId()] = dataset
		return &storagepb.UpsertDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, Dataset: dataset}, nil
	}
	if err := f.fail("create_dataset"); err != nil {
		return nil, err
	}
	// 和 Storage 一样：数据集建好即启用，列随数据集一起写入。
	dataset := req.GetDataset()
	dataset.Status = "active"
	for _, column := range req.GetColumns() {
		f.createColumns = append(f.createColumns, column.GetColumnName())
	}
	f.datasetColumns[dataset.GetDatasetId()] = append([]*storagepb.DatasetColumn(nil), req.GetColumns()...)
	f.datasets[dataset.GetDatasetId()] = dataset
	return &storagepb.UpsertDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, Dataset: dataset}, nil
}

func (f *catalogMetadataFake) DeleteDataset(_ context.Context, req *storagepb.DeleteDatasetReq, _ ...client.Option) (*storagepb.DeleteDatasetRsp, error) {
	f.deleteOrder = append(f.deleteOrder, "dataset")
	if f.failCleanup {
		return &storagepb.DeleteDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_INNER_ERR, Msg: "cleanup dataset failed"}}, nil
	}
	if err := f.fail("delete_dataset"); err != nil {
		return &storagepb.DeleteDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_INNER_ERR, Msg: err.Error()}}, nil
	}
	delete(f.datasets, req.GetDatasetId())
	return &storagepb.DeleteDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}}, nil
}

func (f *catalogMetadataFake) UpsertDatasetColumn(_ context.Context, req *storagepb.UpsertDatasetColumnReq, _ ...client.Option) (*storagepb.UpsertDatasetColumnRsp, error) {
	f.upsertColumns++
	if err := f.fail("dataset_column"); err != nil {
		return &storagepb.UpsertDatasetColumnRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_INNER_ERR, Msg: err.Error()}}, nil
	}
	column := req.GetColumn()
	existing := f.datasetColumns[column.GetDatasetId()]
	found := false
	for _, current := range existing {
		found = found || current.GetColumnName() == column.GetColumnName()
	}
	if !found {
		f.datasetColumns[column.GetDatasetId()] = append(existing, column)
	}
	return &storagepb.UpsertDatasetColumnRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}}, nil
}

// indexedColumns 返回数据集查询索引已建的列：和 Storage 一样，等于数据集的列。
func (f *catalogMetadataFake) indexedColumns(datasetID string) []*storagepb.ResultColumn {
	var out []*storagepb.ResultColumn
	for _, column := range f.datasetColumns[datasetID] {
		out = append(out, &storagepb.ResultColumn{ColumnName: column.GetColumnName(), ValueType: column.GetValueType(), DisplayName: column.GetDisplayName()})
	}
	return out
}

// catalogViewStateFake 按元数据假实现里的数据集回答索引状态：数据集不存在时是 VIEW_NOT_FOUND；
// 先按 buildingPolls 回答几次"索引还在建"，之后索引建好、已建列就是数据集的列。
type catalogViewStateFake struct {
	metadata *catalogMetadataFake
}

func (f catalogViewStateFake) GetViewState(_ context.Context, req *storagepb.GetViewStateReq) (*storagepb.GetViewStateRsp, error) {
	if err := f.metadata.fail("view_state"); err != nil {
		return nil, err
	}
	if f.metadata.datasets[req.GetDatasetId()] == nil {
		return &storagepb.GetViewStateRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_VIEW_NOT_FOUND}}, nil
	}
	if f.metadata.buildingPolls > 0 {
		f.metadata.buildingPolls--
		return &storagepb.GetViewStateRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}}, nil
	}
	return &storagepb.GetViewStateRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, IndexId: "idx", Columns: f.metadata.indexedColumns(req.GetDatasetId())}, nil
}

func cryptoColumnTypes() map[string]storagepb.FieldValueType {
	return map[string]storagepb.FieldValueType{
		"open":         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":          storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":        storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":       storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"quote_volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"trade_num":    storagepb.FieldValueType_FIELD_VALUE_TYPE_INT,
	}
}

// stockColumnTypes 与默认建出的股票 K 线数据集一致：列里有 quote_volume、trade_num，但股票行只写 amount。
func stockColumnTypes() map[string]storagepb.FieldValueType {
	return map[string]storagepb.FieldValueType{
		"open":         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":          storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":        storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":       storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"quote_volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"trade_num":    storagepb.FieldValueType_FIELD_VALUE_TYPE_INT,
		"amount":       storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
}

// stockSelectedColumnTypes 是采集任务显式只选了 OHLCV 与 amount 时建出的股票数据集：没有 quote_volume、trade_num 两列。
func stockSelectedColumnTypes() map[string]storagepb.FieldValueType {
	columns := stockColumnTypes()
	delete(columns, "quote_volume")
	delete(columns, "trade_num")
	return columns
}

func ohlcvColumnTypes() map[string]storagepb.FieldValueType {
	return map[string]storagepb.FieldValueType{
		"open":   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
}

func newPrepareTargetFixture(failAt string) (*catalogMetadataFake, *Catalog, domain.CollectionTask, *domain.CollectParams, storagesource.DatasetInfo) {
	metadata := newCatalogMetadataFake(failAt)
	catalog := &Catalog{Metadata: metadata, View: catalogViewStateFake{metadata: metadata}}
	rule := domain.CollectionTask{SpaceID: "crypto", TaskID: "task-resample", DataType: "kline_resample"}
	params := &domain.CollectParams{
		SourceDatasetID: "source-bars", SourceFrequency: "1m", SourceSeriesTag: "venue:binance",
		TargetFrequency: "5m",
	}
	source := storagesource.DatasetInfo{DataSourceID: "crypto", Alignment: "epoch_utc", ColumnTypes: cryptoColumnTypes()}
	return metadata, catalog, rule, params, source
}

// 新建目标数据集时列随 CreateDataset 一次写入；已有的目标数据集按同一份列定义补列，不再新建。
func TestPrepareTargetCreatesDatasetWithColumnsInOneCall(t *testing.T) {
	metadata, catalog, rule, params, source := newPrepareTargetFixture("")

	require.NoError(t, catalog.PrepareTarget(context.Background(), rule, params, source))
	want := []string{"open", "high", "low", "close", "volume", "quote_volume", "trade_num"}
	require.Equal(t, want, metadata.createColumns)
	require.Zero(t, metadata.upsertColumns)

	require.NoError(t, catalog.PrepareTarget(context.Background(), rule, params, source))
	require.Equal(t, want, metadata.createColumns, "已有的目标数据集不再新建")
	require.Equal(t, len(want), metadata.upsertColumns)
}

// 合成任务不另起名字：目标列的显示名、分组与类型按字段名取自采集结果的基础字段。
func TestTargetDatasetColumnsTakeNamesFromKlineOutputFields(t *testing.T) {
	for _, colTypes := range []map[string]storagepb.FieldValueType{cryptoColumnTypes(), stockColumnTypes(), ohlcvColumnTypes()} {
		rules, err := ResolveTaskRules(colTypes, nil)
		require.NoError(t, err)
		for _, column := range targetDatasetColumns(rules, nil) {
			field, ok := taskresult.KlineOutputField(column.GetColumnName())
			require.True(t, ok, column.GetColumnName())
			assert.Equal(t, field.DisplayName, column.GetDisplayName())
			assert.Equal(t, field.Group, column.GetGroup())
			assert.Equal(t, field.Kind, column.GetValueType())
		}
	}
	quoteRules, err := ResolveTaskRules(cryptoColumnTypes(), []string{"quote_volume"})
	require.NoError(t, err)
	quote := targetDatasetColumns(quoteRules, nil)
	require.Len(t, quote, 1)
	assert.Equal(t, "计价币成交额", quote[0].GetDisplayName())
	assert.Equal(t, "成交估值", quote[0].GetGroup())
}

// 查询索引的列就是目标数据集的列，准备目标时等这些列都建进索引才放行。
func TestPrepareTargetWaitsUntilDatasetColumnsAreIndexed(t *testing.T) {
	metadata, catalog, rule, params, source := newPrepareTargetFixture("")
	metadata.buildingPolls = 2

	require.NoError(t, catalog.PrepareTarget(context.Background(), rule, params, source))
	require.Zero(t, metadata.buildingPolls, "索引建好之前一直在等")
	ids := taskresult.ResultIDs(rule.TaskID)
	declared := metadata.datasetColumns[ids.DatasetID]
	require.Len(t, declared, 7)

	// 索引已建好但还缺一列时不放行。
	state := &storagepb.GetViewStateRsp{IndexId: "idx", Columns: metadata.indexedColumns(ids.DatasetID)[:6]}
	assert.False(t, targetViewColumnsReady(state, declared))
}

func TestPrepareTargetCompensatesCreatedDatasetAfterLaterFailure(t *testing.T) {
	metadata, catalog, rule, params, source := newPrepareTargetFixture("view_state")

	err := catalog.PrepareTarget(context.Background(), rule, params, source)
	require.Error(t, err)
	require.Empty(t, metadata.datasets)
	require.Equal(t, []string{"dataset"}, metadata.deleteOrder)
}

func TestPrepareTargetNeverDeletesExistingResourcesOnFailure(t *testing.T) {
	metadata, catalog, rule, params, source := newPrepareTargetFixture("view_state")
	ids := taskresult.ResultIDs(rule.TaskID)
	metadata.datasets[ids.DatasetID] = &storagepb.Dataset{
		SpaceId: rule.SpaceID, DatasetId: ids.DatasetID, DataSourceId: source.DataSourceID,
		DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "5m", Status: "active", Alignment: "epoch_utc",
		Attributes: map[string]string{
			"owner_module": "collector", "managed_by": "collector", "collector_task_id": rule.TaskID,
			"storage_model": "wide_common_metrics", "dataset_role": "kline_resample_result",
			"source_dataset_id": params.SourceDatasetID, "source_freq": params.SourceFrequency,
			"source_series_tag": params.SourceSeriesTag, "target_freq": "5m",
		},
	}

	err := catalog.PrepareTarget(context.Background(), rule, params, source)
	require.Error(t, err)
	require.Empty(t, metadata.deleteOrder)
	require.Contains(t, metadata.datasets, ids.DatasetID)
}

func TestPrepareTargetMergesOriginalAndCompensationErrors(t *testing.T) {
	metadata, catalog, rule, params, source := newPrepareTargetFixture("view_state")
	metadata.failCleanup = true

	err := catalog.PrepareTarget(context.Background(), rule, params, source)
	require.Error(t, err)
	require.ErrorContains(t, err, "get target View state")
	require.ErrorContains(t, err, "cleanup dataset failed")
	require.Equal(t, []string{"dataset"}, metadata.deleteOrder)
}

func TestTargetViewColumnsReadyRequiresActiveIndexAndColumns(t *testing.T) {
	declared := []*storagepb.DatasetColumn{{ColumnName: "open"}, {ColumnName: "close"}}
	built := []*storagepb.ResultColumn{{ColumnName: "open"}, {ColumnName: "close"}, {ColumnName: "volume"}}
	assert.False(t, targetViewColumnsReady(&storagepb.GetViewStateRsp{IndexId: "idx", Columns: built[:1]}, declared), "还有列没建进索引")
	assert.False(t, targetViewColumnsReady(&storagepb.GetViewStateRsp{Columns: built}, declared), "索引还没建成")
	assert.True(t, targetViewColumnsReady(&storagepb.GetViewStateRsp{IndexId: "idx", Columns: built}, declared))
}

// 查询索引还没开始建（VIEW_NOT_FOUND）、还在建（index_id 为空）都继续等，直到列建好。
func TestWaitTargetViewColumnsRetriesUntilColumnsAreBuilt(t *testing.T) {
	success := &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}
	state := &fakeViewState{states: []*storagepb.GetViewStateRsp{
		{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_VIEW_NOT_FOUND}},
		{RetInfo: success},
		{RetInfo: success, IndexId: "idx"},
		{RetInfo: success, IndexId: "idx", Columns: []*storagepb.ResultColumn{{ColumnName: "close"}}},
	}}
	require.NoError(t, waitTargetViewColumns(context.Background(), state, "crypto", "dataset", []*storagepb.DatasetColumn{{ColumnName: "close"}}, 2*time.Second))
	assert.Equal(t, 3, state.index)
}

func TestWaitTargetViewColumnsReturnsNotReadyWhenTimeoutExpires(t *testing.T) {
	state := &fakeViewState{states: []*storagepb.GetViewStateRsp{{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_VIEW_NOT_FOUND}}}}
	err := waitTargetViewColumns(context.Background(), state, "crypto", "dataset", []*storagepb.DatasetColumn{{ColumnName: "close"}}, 50*time.Millisecond)
	assert.ErrorIs(t, err, ErrTargetViewNotReady)
}

func TestWaitTargetViewColumnsFailsOnOtherErrors(t *testing.T) {
	state := &fakeViewState{states: []*storagepb.GetViewStateRsp{{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_NO_PERMISSION, Msg: "无权限"}}}}
	err := waitTargetViewColumns(context.Background(), state, "crypto", "dataset", []*storagepb.DatasetColumn{{ColumnName: "close"}}, time.Second)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTargetViewNotReady)
}

func TestValidateTargetDatasetChecksImmutableLineage(t *testing.T) {
	want := map[string]string{
		"owner_module":      "collector",
		"managed_by":        "collector",
		"collector_task_id": "rule-5m",
		"market_type":       "spot",
		"storage_model":     "wide_common_metrics",
		"dataset_role":      "kline_resample_result",
		"source_dataset_id": "dataset_binance_kline_1m",
		"source_freq":       "1m",
		"source_series_tag": "venue:binance",
		"target_freq":       "5m",
	}
	dataset := &storagepb.Dataset{
		DataKind:     storagepb.DataKind_DATA_KIND_TIME_SERIES,
		DataSourceId: "binance",
		Frequency:    "5m",
		Attributes:   maps.Clone(want),
	}
	require.NoError(t, validateTargetDataset(dataset, "binance", want, "5m"))

	for key, value := range want {
		t.Run("attribute/"+key, func(t *testing.T) {
			copy := proto.Clone(dataset).(*storagepb.Dataset)
			copy.Attributes = maps.Clone(dataset.Attributes)
			copy.Attributes[key] = value + "-drift"
			require.ErrorContains(t, validateTargetDataset(copy, "binance", want, "5m"), "immutable lineage attribute")
		})
	}
	require.ErrorContains(t, validateTargetDataset(dataset, "okx", want, "5m"), "数据来源")
	monthly := proto.Clone(dataset).(*storagepb.Dataset)
	monthly.Frequency = "1mo"
	require.ErrorContains(t, validateTargetDataset(monthly, "binance", want, "5m"), `freq is "1mo", not 5m`)
}

// 目标沿用源数据集的数据来源：逐级合成时源是上一级合成结果，它同样带着原始 K 线的来源，因子任务能以任一级为源。
// 已有目标的数据来源与源数据集不一致时按血缘冲突拒绝。
func TestPrepareTargetInheritsSourceDataSourceForChainedResample(t *testing.T) {
	metadata, catalog, rule, params, _ := newPrepareTargetFixture("")
	source := storagesource.DatasetInfo{
		DataSourceID: "binance",
		Alignment:    "epoch_utc",
		ColumnTypes:  cryptoColumnTypes(),
		Attributes:   map[string]string{"dataset_role": "kline_resample_result"},
	}

	require.NoError(t, catalog.PrepareTarget(context.Background(), rule, params, source))
	ids := taskresult.ResultIDs(rule.TaskID)
	require.Equal(t, "binance", metadata.datasets[ids.DatasetID].GetDataSourceId())
	require.NotContains(t, metadata.datasets[ids.DatasetID].GetAttributes(), "source_data_source_id")

	source.DataSourceID = "okx"
	require.ErrorContains(t, catalog.PrepareTarget(context.Background(), rule, params, source), "数据来源")
}

// PrepareTarget 直接从源数据集的 alignment + Attributes["calendar"] 派生并透传至目标数据集（与 space_id 无关）：
// 交易时段源数据集（即使在自定义空间）必须写入对应 calendar 属性；
// 连续交易源数据集（如 5 列外部导入 OHLCV）不写 calendar 属性且只建源数据集实际具备的 5 列；
// calendar 与其他血缘属性一样：已有目标数据集缺了它或与源不一致都按血缘冲突拒绝，不改写已有的数据集。
func TestPrepareTargetInheritsAlignmentCalendarAndColumnsFromSourceDataset(t *testing.T) {
	cases := []struct {
		name         string
		spaceID      string
		sourceAlign  string
		sourceCal    string
		sourceCols   map[string]storagepb.FieldValueType
		wantCalendar string
		wantAlign    string
		wantCols     []string
	}{
		{
			name: "session cn_stock", spaceID: "stockcn", sourceAlign: "session", sourceCal: "cn_stock",
			sourceCols: stockColumnTypes(), wantCalendar: "cn_stock", wantAlign: "session",
			wantCols: []string{"open", "high", "low", "close", "volume", "quote_volume", "trade_num", "amount"},
		},
		{
			name: "epoch crypto", spaceID: "crypto", sourceAlign: "epoch_utc", sourceCal: "",
			sourceCols: cryptoColumnTypes(), wantCalendar: "", wantAlign: "epoch_utc",
			wantCols: []string{"open", "high", "low", "close", "volume", "quote_volume", "trade_num"},
		},
		{
			name: "custom space 5-col OHLCV", spaceID: "sandbox", sourceAlign: "", sourceCal: "",
			sourceCols: ohlcvColumnTypes(), wantCalendar: "", wantAlign: "epoch_utc",
			wantCols: []string{"open", "high", "low", "close", "volume"},
		},
		{
			name: "custom space with hk_stock calendar", spaceID: "sandbox_hk", sourceAlign: "session", sourceCal: "hk_stock",
			sourceCols: ohlcvColumnTypes(), wantCalendar: "hk_stock", wantAlign: "session",
			wantCols: []string{"open", "high", "low", "close", "volume"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metadata, catalog, rule, params, source := newPrepareTargetFixture("")
			rule.SpaceID = tc.spaceID
			source.DataSourceID = tc.spaceID
			source.Alignment = tc.sourceAlign
			source.ColumnTypes = tc.sourceCols
			if tc.sourceCal != "" {
				source.Attributes = map[string]string{"calendar": tc.sourceCal}
			}

			require.NoError(t, catalog.PrepareTarget(context.Background(), rule, params, source))
			ids := taskresult.ResultIDs(rule.TaskID)
			dataset := metadata.datasets[ids.DatasetID]
			require.NotNil(t, dataset)
			require.Equal(t, tc.wantAlign, dataset.GetAlignment())
			require.Equal(t, tc.wantCols, metadata.createColumns)
			require.Zero(t, metadata.updateDatasets, "新建数据集时无需 UpdateDataset")
			if tc.wantCalendar == "" {
				_, exists := dataset.GetAttributes()["calendar"]
				require.False(t, exists, "连续交易源数据集不写 calendar 属性")
			} else {
				require.Equal(t, tc.wantCalendar, dataset.GetAttributes()["calendar"])

				// 已有目标数据集缺了 calendar 或与源不一致：都按血缘冲突拒绝，不改写已有的数据集。
				for _, calendar := range []string{"", "us_stock"} {
					metadata.datasets[ids.DatasetID].Attributes["calendar"] = calendar
					err := catalog.PrepareTarget(context.Background(), rule, params, source)
					require.ErrorContains(t, err, "immutable lineage attribute calendar", "calendar=%q", calendar)
				}
				require.Zero(t, metadata.updateDatasets, "血缘冲突不得改写已有的数据集")
			}
		})
	}
}

// S5：PrepareTarget 在源数据集 Attributes["market_type"] 非空时透传写入目标数据集，支持二级及多级串联合成；
// 源数据集无 market_type 时不写该属性。
func TestPrepareTargetPropagatesMarketTypeAcrossChainedResample(t *testing.T) {
	ctx := context.Background()

	// 1. 一级合成（1m -> 5m）透传 spot；二级串联（5m -> 15m）继续透传 spot。
	metadata, catalog, level1Rule, level1Params, rawSource := newPrepareTargetFixture("")
	rawSource.Attributes = map[string]string{"market_type": "spot"}
	require.NoError(t, catalog.PrepareTarget(ctx, level1Rule, level1Params, rawSource))

	level1ID := taskresult.ResultIDs(level1Rule.TaskID).DatasetID
	level1Dataset := metadata.datasets[level1ID]
	require.NotNil(t, level1Dataset)
	require.Equal(t, "spot", level1Dataset.GetAttributes()["market_type"])

	level2Rule := domain.CollectionTask{SpaceID: "crypto", TaskID: "task-resample-15m", DataType: "kline_resample"}
	level2Params := &domain.CollectParams{
		SourceDatasetID: level1ID, SourceFrequency: "5m", SourceSeriesTag: "venue:binance", TargetFrequency: "15m",
	}
	level1AsSource := storagesource.DatasetInfo{
		DataSourceID: level1Dataset.GetDataSourceId(),
		Alignment:    level1Dataset.GetAlignment(),
		ColumnTypes:  cryptoColumnTypes(),
		Attributes:   maps.Clone(level1Dataset.GetAttributes()),
	}
	require.NoError(t, catalog.PrepareTarget(ctx, level2Rule, level2Params, level1AsSource))
	level2ID := taskresult.ResultIDs(level2Rule.TaskID).DatasetID
	require.Equal(t, "spot", metadata.datasets[level2ID].GetAttributes()["market_type"])

	// 2. 源数据集无 market_type（空串或未设置）时，目标数据集不写入 market_type。
	noMarketMeta, noMarketCatalog, noMarketRule, noMarketParams, noMarketSource := newPrepareTargetFixture("")
	noMarketSource.Attributes = map[string]string{"market_type": "  "}
	require.NoError(t, noMarketCatalog.PrepareTarget(ctx, noMarketRule, noMarketParams, noMarketSource))
	noMarketID := taskresult.ResultIDs(noMarketRule.TaskID).DatasetID
	_, exists := noMarketMeta.datasets[noMarketID].GetAttributes()["market_type"]
	require.False(t, exists, "源数据集无 market_type 时不写该属性")
}

// S5：validateTargetDataset 与 PrepareTarget 兼容未写 market_type 的存量目标数据集，以及已写且一致的新目标数据集；
// 若目标数据集已写 market_type 但与源冲突，仍按血缘冲突拒绝且不改写数据集。
func TestValidateTargetDatasetHandlesLegacyAndPropagatedMarketType(t *testing.T) {
	ctx := context.Background()
	metadata, catalog, rule, params, source := newPrepareTargetFixture("")
	source.Attributes = map[string]string{"market_type": "spot"}
	ids := taskresult.ResultIDs(rule.TaskID)

	// 1. 存量目标数据集未写入 market_type（键缺失与空串两种情形）均兼容放行，不改写数据集。
	baseAttrs := map[string]string{
		"owner_module": "collector", "managed_by": "collector", "collector_task_id": rule.TaskID,
		"storage_model": "wide_common_metrics", "dataset_role": "kline_resample_result",
		"source_dataset_id": params.SourceDatasetID, "source_freq": params.SourceFrequency,
		"source_series_tag": params.SourceSeriesTag, "target_freq": "5m",
	}
	metadata.datasets[ids.DatasetID] = &storagepb.Dataset{
		SpaceId: rule.SpaceID, DatasetId: ids.DatasetID, DataSourceId: source.DataSourceID,
		DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "5m", Status: "active", Alignment: "epoch_utc",
		Attributes: maps.Clone(baseAttrs),
	}
	require.NoError(t, catalog.PrepareTarget(ctx, rule, params, source), "未写 market_type 的存量目标数据集应兼容通过")
	require.Zero(t, metadata.updateDatasets)

	metadata.datasets[ids.DatasetID].Attributes["market_type"] = ""
	require.NoError(t, catalog.PrepareTarget(ctx, rule, params, source), "market_type 为空串的存量目标数据集应兼容通过")

	// 2. 目标数据集已写且与源一致：通过。
	metadata.datasets[ids.DatasetID].Attributes["market_type"] = "spot"
	require.NoError(t, catalog.PrepareTarget(ctx, rule, params, source))

	// 3. 目标数据集已写但与源冲突：按血缘冲突拒绝。
	metadata.datasets[ids.DatasetID].Attributes["market_type"] = "swap"
	require.ErrorContains(t, catalog.PrepareTarget(ctx, rule, params, source), "immutable lineage attribute market_type")
	require.Zero(t, metadata.updateDatasets, "血缘冲突不得改写已有数据集")

	// 4. 源数据集不含 market_type 时，无论目标数据集有或无 market_type 均通过。
	source.Attributes = nil
	require.NoError(t, catalog.PrepareTarget(ctx, rule, params, source))
	delete(metadata.datasets[ids.DatasetID].Attributes, "market_type")
	require.NoError(t, catalog.PrepareTarget(ctx, rule, params, source))
}

// 目标数据集写规范偏移频率、逐级偏移合成（1h@15m -> 4h@15m）通过校验，且复制源列属性（如 funding_rate 的 fill=zero）。
func TestPrepareTargetPropagatesColumnAttributesAndSupportsChainedOffset(t *testing.T) {
	ctx := context.Background()
	metadata := newCatalogMetadataFake("")
	catalog := &Catalog{Metadata: metadata, View: catalogViewStateFake{metadata: metadata}}

	srcCols := cryptoColumnTypes()
	srcCols["funding_rate"] = storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE
	rawSource := storagesource.DatasetInfo{
		DataSourceID:     "binance",
		Alignment:        "epoch_utc",
		ColumnTypes:      srcCols,
		ColumnAttributes: map[string]map[string]string{"funding_rate": {"fill": "zero"}},
		Attributes:       map[string]string{"market_type": "swap"},
		SubjectTags:      []string{"binance_swap"},
	}

	level1Task := domain.CollectionTask{SpaceID: "crypto", TaskID: "task-1h-off15", DataType: "kline_resample"}
	level1Params := &domain.CollectParams{
		SourceDatasetID: "dataset_src_15m", SourceFrequency: "15m", SourceSeriesTag: "venue:binance", TargetFrequency: "1H@15m",
	}
	require.NoError(t, catalog.PrepareTarget(ctx, level1Task, level1Params, rawSource))
	level1ID := taskresult.ResultIDs(level1Task.TaskID).DatasetID
	level1DS := metadata.datasets[level1ID]
	require.NotNil(t, level1DS)
	require.Equal(t, "1h@15m", level1DS.GetFrequency())
	require.Equal(t, "epoch_utc", level1DS.GetAlignment())
	require.Equal(t, "1h@15m", level1DS.GetAttributes()["target_freq"])

	var fundingCol *storagepb.DatasetColumn
	for _, col := range metadata.datasetColumns[level1ID] {
		if col.GetColumnName() == "funding_rate" {
			fundingCol = col
		}
	}
	require.NotNil(t, fundingCol, "目标数据集应建出 funding_rate 列")
	require.Equal(t, "资金费率", fundingCol.GetDisplayName())
	require.Equal(t, "合约指标", fundingCol.GetGroup())
	require.False(t, fundingCol.GetRequired())
	require.Equal(t, map[string]string{"fill": "zero"}, fundingCol.GetAttributes(), "目标列必须复制源列的 fill=zero 属性")

	// 再次准备幂等（validateTargetDataset 使用 ParseBar 校验偏移频率）。
	require.NoError(t, catalog.PrepareTarget(ctx, level1Task, level1Params, rawSource))

	// 逐级合成 1h@15m -> 4h@15m，继续透传 fill=zero。
	level2Task := domain.CollectionTask{SpaceID: "crypto", TaskID: "task-4h-off15", DataType: "kline_resample"}
	level2Params := &domain.CollectParams{
		SourceDatasetID: level1ID, SourceFrequency: "1h@15m", SourceSeriesTag: "venue:binance", TargetFrequency: "4h@15m",
	}
	level1AsSource := storagesource.DatasetInfo{
		DataSourceID:     level1DS.GetDataSourceId(),
		Alignment:        level1DS.GetAlignment(),
		ColumnTypes:      srcCols,
		ColumnAttributes: map[string]map[string]string{"funding_rate": maps.Clone(fundingCol.GetAttributes())},
		Attributes:       maps.Clone(level1DS.GetAttributes()),
		SubjectTags:      level1DS.GetSubjectTags(),
	}
	require.NoError(t, catalog.PrepareTarget(ctx, level2Task, level2Params, level1AsSource))
	level2ID := taskresult.ResultIDs(level2Task.TaskID).DatasetID
	require.Equal(t, "4h@15m", metadata.datasets[level2ID].GetFrequency())
	require.Equal(t, "1h@15m", metadata.datasets[level2ID].GetAttributes()["source_freq"])
	var level2Funding *storagepb.DatasetColumn
	for _, col := range metadata.datasetColumns[level2ID] {
		if col.GetColumnName() == "funding_rate" {
			level2Funding = col
		}
	}
	require.NotNil(t, level2Funding)
	require.Equal(t, map[string]string{"fill": "zero"}, level2Funding.GetAttributes())
}
