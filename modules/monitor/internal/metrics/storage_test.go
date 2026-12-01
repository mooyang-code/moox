package metrics

import (
	"context"
	"errors"
	"testing"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"
)

type fakeMetadata struct {
	subjects     []*storagepb.DatasetSubject
	dataset      *storagepb.Dataset
	datasetCode  commonpb.ErrorCode
	datasetErr   error
	subjectCalls int
	datasetCalls int
}

func (f *fakeMetadata) GetDataset(context.Context, *storagepb.GetDatasetReq, ...client.Option) (*storagepb.GetDatasetRsp, error) {
	f.datasetCalls++
	if f.datasetErr != nil {
		return nil, f.datasetErr
	}
	return &storagepb.GetDatasetRsp{RetInfo: &commonpb.RetInfo{Code: f.datasetCode}, Dataset: f.dataset}, nil
}
func (f *fakeMetadata) ListDatasets(context.Context, *storagepb.ListDatasetsReq, ...client.Option) (*storagepb.ListDatasetsRsp, error) {
	return &storagepb.ListDatasetsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}, nil
}
func (f *fakeMetadata) ListDatasetSubjects(context.Context, *storagepb.ListDatasetSubjectsReq, ...client.Option) (*storagepb.ListDatasetSubjectsRsp, error) {
	f.subjectCalls++
	return &storagepb.ListDatasetSubjectsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, DatasetSubjects: f.subjects}, nil
}
func (f *fakeMetadata) ListTags(context.Context, *storagepb.ListTagsReq, ...client.Option) (*storagepb.ListTagsRsp, error) {
	return &storagepb.ListTagsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}, nil
}

func TestStorageAdapterListsAndCachesActiveDatasetSubjects(t *testing.T) {
	f := &fakeMetadata{subjects: []*storagepb.DatasetSubject{
		{SubjectId: "BTC", Status: "active"},
		{SubjectId: "OLD", Status: "archived"},
		{SubjectId: "", Status: "active"},
	}}
	adapter := NewStorageAdapter(f)
	first, err := adapter.ListActiveDatasetSubjects(context.Background(), "crypto", "dataset")
	require.NoError(t, err)
	assert.Equal(t, map[string]struct{}{"BTC": {}}, first)
	second, err := adapter.ListActiveDatasetSubjects(context.Background(), "crypto", "dataset")
	require.NoError(t, err)
	assert.Equal(t, first, second)
	assert.Equal(t, 1, f.subjectCalls)
}

func TestStorageAdapterSharesGetDatasetCacheBetweenDisplayNameAndGone(t *testing.T) {
	f := &fakeMetadata{dataset: &storagepb.Dataset{Name: " 现货小时K线 ", Status: "active"}}
	adapter := NewStorageAdapter(f)
	assert.Equal(t, "现货小时K线", adapter.DatasetDisplayName(context.Background(), "crypto", "dataset"))
	assert.False(t, adapter.DatasetGone(context.Background(), "crypto", "dataset"))
	assert.Equal(t, "现货小时K线", adapter.DatasetDisplayName(context.Background(), "crypto", "dataset"))
	assert.Equal(t, 1, f.datasetCalls, "DisplayName 与 DatasetGone 共享同一份 GetDataset 缓存")
	assert.Empty(t, adapter.DatasetDisplayName(context.Background(), "crypto", " "))

	disabled := &fakeMetadata{dataset: &storagepb.Dataset{Name: "已停用因子", Status: "disabled"}}
	disabledAdapter := NewStorageAdapter(disabled)
	assert.True(t, disabledAdapter.DatasetGone(context.Background(), "crypto", "ds_disabled"))
	assert.Equal(t, "已停用因子", disabledAdapter.DatasetDisplayName(context.Background(), "crypto", "ds_disabled"))
	assert.Equal(t, 1, disabled.datasetCalls)

	missing := &fakeMetadata{datasetCode: commonpb.ErrorCode_DATASET_NOT_FOUND}
	missingAdapter := NewStorageAdapter(missing)
	assert.True(t, missingAdapter.DatasetGone(context.Background(), "crypto", "ds_deleted"))
	assert.True(t, missingAdapter.DatasetGone(context.Background(), "crypto", "ds_deleted"))
	assert.Equal(t, 1, missing.datasetCalls)

	failing := &fakeMetadata{datasetErr: errors.New("rpc timeout")}
	failingAdapter := NewStorageAdapter(failing)
	assert.False(t, failingAdapter.DatasetGone(context.Background(), "crypto", "ds_err"))
	assert.Empty(t, failingAdapter.DatasetDisplayName(context.Background(), "crypto", "ds_err"))
	assert.Equal(t, 2, failing.datasetCalls, "失败结果不写入缓存")
}

func TestStorageHelpers(t *testing.T) {
	assert.True(t, isActive(" active "))
	assert.False(t, isActive("deleted"))
	require.NoError(t, storageOK("action", &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}))
	require.Error(t, storageOK("action", &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "fail"}))
}
