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
	subjectErr   error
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
	if f.subjectErr != nil {
		return nil, f.subjectErr
	}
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
	assert.Equal(t, 1, failing.datasetCalls, "没有旧结论时记“未删除”并写入缓存，缓存期内不再请求 Storage")
}

// 存储机无应答时沿用上次的结论并刷新缓存时间：缓存期内不再请求 Storage，一轮评估不会逐个等超时。
func TestStorageAdapterKeepsLastDatasetConclusionWhenStorageFails(t *testing.T) {
	ctx := context.Background()
	f := &fakeMetadata{dataset: &storagepb.Dataset{Name: "已停用因子", Status: "disabled"}}
	adapter := NewStorageAdapter(f)
	require.True(t, adapter.DatasetGone(ctx, "crypto", "dataset"))
	expireDatasetCache(adapter)

	f.datasetErr = errors.New("rpc timeout")
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "dataset"), "读取失败沿用上次的“已停用”")
	assert.Equal(t, "已停用因子", adapter.DatasetDisplayName(ctx, "crypto", "dataset"))
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "dataset"))
	assert.Equal(t, 2, f.datasetCalls, "失败后写回的结论带新的缓存时间")

	expireDatasetCache(adapter)
	f.datasetErr = nil
	f.datasetCode = commonpb.ErrorCode_INNER_ERR
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "dataset"), "Storage 返回其他错误同样沿用上次的结论")
	assert.Equal(t, 3, f.datasetCalls)
}

func TestStorageAdapterKeepsLastSubjectCatalogWhenStorageFails(t *testing.T) {
	ctx := context.Background()
	f := &fakeMetadata{subjects: []*storagepb.DatasetSubject{{SubjectId: "BTC", Status: "active"}}}
	adapter := NewStorageAdapter(f)
	_, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "dataset")
	require.NoError(t, err)
	expireSubjectCache(adapter)

	f.subjectErr = errors.New("rpc timeout")
	for range 2 {
		ids, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "dataset")
		require.NoError(t, err, "读取失败沿用上次的清单")
		assert.Equal(t, map[string]struct{}{"BTC": {}}, ids)
	}
	assert.Equal(t, 2, f.subjectCalls, "失败后写回的清单带新的缓存时间")

	// 没有上次的清单：把失败记进缓存，调用方照旧按“清单读不到”处理，缓存期内不再请求 Storage。
	for range 2 {
		_, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "fresh")
		require.ErrorContains(t, err, "rpc timeout")
	}
	assert.Equal(t, 3, f.subjectCalls)

	expireSubjectCache(adapter)
	f.subjectErr = nil
	ids, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "fresh")
	require.NoError(t, err, "缓存过期后重新读取")
	assert.Equal(t, map[string]struct{}{"BTC": {}}, ids)
}

func expireDatasetCache(adapter *StorageAdapter) {
	adapter.datasetMu.Lock()
	defer adapter.datasetMu.Unlock()
	for key, entry := range adapter.datasets {
		entry.loadedAt = entry.loadedAt.Add(-datasetInfoTTL)
		adapter.datasets[key] = entry
	}
}

func expireSubjectCache(adapter *StorageAdapter) {
	adapter.subjectMu.Lock()
	defer adapter.subjectMu.Unlock()
	for key, entry := range adapter.subjects {
		entry.loadedAt = entry.loadedAt.Add(-subjectCatalogTTL)
		adapter.subjects[key] = entry
	}
}

func TestStorageHelpers(t *testing.T) {
	assert.True(t, isActive(" active "))
	assert.False(t, isActive("deleted"))
	require.NoError(t, storageOK("action", &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}))
	require.Error(t, storageOK("action", &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "fail"}))
}
