package storagesource

import (
	"context"
	"testing"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"
)

type fakeMetadataClient struct {
	dataset  *storagepb.Dataset
	subjects []*storagepb.Subject
	tag      *storagepb.Tag
	tagErr   error
}

func (f *fakeMetadataClient) GetDataset(_ context.Context, _ *storagepb.GetDatasetReq, _ ...client.Option) (*storagepb.GetDatasetRsp, error) {
	return &storagepb.GetDatasetRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, Dataset: f.dataset}, nil
}

func (f *fakeMetadataClient) GetTag(_ context.Context, _ *storagepb.GetTagReq, _ ...client.Option) (*storagepb.GetTagRsp, error) {
	if f.tagErr != nil {
		return nil, f.tagErr
	}
	return &storagepb.GetTagRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, Tag: f.tag}, nil
}

func (f *fakeMetadataClient) ResolveSubjects(_ context.Context, _ *storagepb.ResolveSubjectsReq, _ ...client.Option) (*storagepb.ResolveSubjectsRsp, error) {
	return &storagepb.ResolveSubjectsRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}, Subjects: f.subjects}, nil
}

func TestDatasetSourceGetDatasetReturnsTagsAndValidationContract(t *testing.T) {
	src := &DatasetSource{metadata: &fakeMetadataClient{dataset: &storagepb.Dataset{
		DataSourceId: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Frequency: "1m",
		SubjectTags: []string{"binance_spot"}, Attributes: map[string]string{"market_type": "spot"},
	}}}
	info, err := src.GetDataset(context.Background(), "crypto", "kline")
	require.NoError(t, err)
	require.Equal(t, "binance", info.DataSourceID)
	require.Equal(t, []string{"binance_spot"}, info.SubjectTags)
	require.Equal(t, "spot", info.Attributes["market_type"])
	require.Nil(t, info.ColumnTypes, "未实现 ListDatasetColumns 时保持 nil 以触发下游默认列兜底")
}

func TestDatasetSourceResolveSubjectsUsesStorageUnion(t *testing.T) {
	src := &DatasetSource{metadata: &fakeMetadataClient{subjects: []*storagepb.Subject{
		{SpaceId: "crypto", SubjectId: "BTC-USDT", Name: "BTC/USDT", Status: "active"},
		{SpaceId: "crypto", SubjectId: "ETH-USDT", Status: "active"},
	}}}
	items, err := src.ResolveSubjects(context.Background(), "crypto", []string{"binance_spot"})
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, "BTC-USDT", items[0].SubjectID)
}

func TestDatasetSourceResolveSubjectsDerivesFromTagsWithoutSymbolMapping(t *testing.T) {
	src := &DatasetSource{metadata: &fakeMetadataClient{
		dataset:  &storagepb.Dataset{SpaceId: "crypto", SubjectTags: []string{"binance_spot"}},
		subjects: []*storagepb.Subject{{SpaceId: "crypto", SubjectId: "BTC-USDT", Name: "BTC/USDT", Status: "active"}},
	}}
	items, err := src.ResolveSubjects(context.Background(), "crypto", []string{"binance_spot"})
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "BTC-USDT", items[0].SubjectID)
}

func TestDatasetSourcePreservesCancellationAndDoesNotUseDirectFallback(t *testing.T) {
	source := NewDatasetSource(&fakeMetadataClient{tagErr: context.Canceled})
	_, err := source.GetTag(context.Background(), "crypto", "binance_spot")
	require.ErrorIs(t, err, context.Canceled)
}

type fakeMetadataClientWithColumns struct {
	*fakeMetadataClient
	columns []*storagepb.DatasetColumn
}

func (f *fakeMetadataClientWithColumns) ListDatasetColumns(_ context.Context, _ *storagepb.ListDatasetColumnsReq, _ ...client.Option) (*storagepb.ListDatasetColumnsRsp, error) {
	return &storagepb.ListDatasetColumnsRsp{
		RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS},
		Columns: f.columns,
	}, nil
}

func TestDatasetSourceGetDatasetPropagatesColumnAttributes(t *testing.T) {
	srcAttrs := map[string]string{"fill": "zero"}
	src := &DatasetSource{metadata: &fakeMetadataClientWithColumns{
		fakeMetadataClient: &fakeMetadataClient{dataset: &storagepb.Dataset{
			DataSourceId: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Frequency: "15m", Alignment: "epoch_utc",
		}},
		columns: []*storagepb.DatasetColumn{
			{ColumnName: "close", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
			{ColumnName: "funding_rate", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active", Attributes: srcAttrs},
			{ColumnName: "inactive_col", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "disabled", Attributes: map[string]string{"fill": "prev"}},
		},
	}}
	info, err := src.GetDataset(context.Background(), "crypto", "swap_15m")
	require.NoError(t, err)
	require.Equal(t, []string{"close", "funding_rate"}, info.Columns)
	require.Equal(t, map[string]string{"fill": "zero"}, info.ColumnAttributes["funding_rate"])
	require.NotContains(t, info.ColumnAttributes, "close")
	require.NotContains(t, info.ColumnAttributes, "inactive_col")
	// 确认列属性已深拷贝，修改原 map 不污染结果。
	srcAttrs["fill"] = "mutated"
	require.Equal(t, "zero", info.ColumnAttributes["funding_rate"]["fill"])
}
