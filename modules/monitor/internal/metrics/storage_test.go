package metrics

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"
)

// fakeMetadata 是 Storage 元数据的替身：datasets 按空间登记数据集；blackhole 为真时每次读取都等到期限（模拟存储机无应答）。
type fakeMetadata struct {
	mu           sync.Mutex
	subjects     []*storagepb.DatasetSubject
	subjectErr   error
	subjectCode  map[string]commonpb.ErrorCode // 按数据集 ID 让 Storage 应答失败
	datasets     map[string][]*storagepb.Dataset
	datasetErr   error
	datasetCode  commonpb.ErrorCode
	blackhole    bool
	subjectCalls int
	datasetCalls int
	tagCalls     int
}

func (f *fakeMetadata) wait(ctx context.Context) error {
	f.mu.Lock()
	blackhole := f.blackhole
	f.mu.Unlock()
	if blackhole {
		<-ctx.Done()
		return ctx.Err()
	}
	return ctx.Err()
}

func (f *fakeMetadata) ListDatasets(ctx context.Context, req *storagepb.ListDatasetsReq, _ ...client.Option) (*storagepb.ListDatasetsRsp, error) {
	f.mu.Lock()
	f.datasetCalls++
	f.mu.Unlock()
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	if f.datasetErr != nil {
		return nil, f.datasetErr
	}
	return &storagepb.ListDatasetsRsp{RetInfo: &commonpb.RetInfo{Code: f.datasetCode}, Datasets: f.datasets[req.GetSpaceId()]}, nil
}
func (f *fakeMetadata) ListDatasetSubjects(ctx context.Context, req *storagepb.ListDatasetSubjectsReq, _ ...client.Option) (*storagepb.ListDatasetSubjectsRsp, error) {
	f.mu.Lock()
	f.subjectCalls++
	f.mu.Unlock()
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	if f.subjectErr != nil {
		return nil, f.subjectErr
	}
	if code, ok := f.subjectCode[req.GetDatasetId()]; ok {
		return &storagepb.ListDatasetSubjectsRsp{RetInfo: &commonpb.RetInfo{Code: code, Msg: "rejected"}}, nil
	}
	return &storagepb.ListDatasetSubjectsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, DatasetSubjects: f.subjects}, nil
}
func (f *fakeMetadata) ListTags(ctx context.Context, _ *storagepb.ListTagsReq, _ ...client.Option) (*storagepb.ListTagsRsp, error) {
	f.mu.Lock()
	f.tagCalls++
	f.mu.Unlock()
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	return &storagepb.ListTagsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}, nil
}

func (f *fakeMetadata) setBlackhole(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blackhole = on
}

func (f *fakeMetadata) calls() (datasets, subjects, tags int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.datasetCalls, f.subjectCalls, f.tagCalls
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

// 名称与存活状态都来自按空间列出的数据集清单：一个空间一个缓存周期只调一次 ListDatasets。
func TestStorageAdapterServesNamesAndGoneFromSpaceCatalog(t *testing.T) {
	ctx := context.Background()
	f := &fakeMetadata{datasets: map[string][]*storagepb.Dataset{
		"crypto": {
			{DatasetId: "dataset", Name: " 现货小时K线 ", Status: "active"},
			{DatasetId: "ds_disabled", Name: "已停用因子", Status: "disabled"},
		},
		"stockcn": {{DatasetId: "dataset", Name: "A股5分钟K线", Status: "active"}},
	}}
	adapter := NewStorageAdapter(f)
	assert.Equal(t, "现货小时K线", adapter.DatasetDisplayName(ctx, "crypto", "dataset"))
	assert.False(t, adapter.DatasetGone(ctx, "crypto", "dataset"))
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "ds_disabled"), "停用的数据集按已停用处理")
	assert.Equal(t, "已停用因子", adapter.DatasetDisplayName(ctx, "crypto", "ds_disabled"))
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "ds_deleted"), "完整清单里没有的数据集按已删除处理")
	assert.Empty(t, adapter.DatasetDisplayName(ctx, "crypto", "ds_deleted"))
	assert.Equal(t, 1, f.datasetCalls, "同一空间共用一份清单")

	assert.Equal(t, "A股5分钟K线", adapter.DatasetDisplayName(ctx, "stockcn", "dataset"))
	assert.Equal(t, 2, f.datasetCalls, "每个空间各列一次")

	assert.Empty(t, adapter.DatasetDisplayName(ctx, "crypto", " "))
	assert.False(t, adapter.DatasetGone(ctx, " ", "dataset"))
	assert.Equal(t, 2, f.datasetCalls, "空间或数据集为空时不读 Storage")
}

// 存储机无应答或 Storage 应答失败时沿用上次的清单；从没读到过就按“还在、名称未知”处理。缓存时间取读取结束的时刻。
func TestStorageAdapterKeepsLastDatasetCatalogWhenStorageFails(t *testing.T) {
	ctx := context.Background()
	f := &fakeMetadata{datasets: map[string][]*storagepb.Dataset{"crypto": {{DatasetId: "ds_disabled", Name: "已停用因子", Status: "disabled"}}}}
	adapter := NewStorageAdapter(f)
	require.True(t, adapter.DatasetGone(ctx, "crypto", "ds_disabled"))
	expireCaches(adapter)

	f.datasetErr = errors.New("rpc timeout")
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "ds_disabled"), "读取失败沿用上次的“已停用”")
	assert.Equal(t, "已停用因子", adapter.DatasetDisplayName(ctx, "crypto", "ds_disabled"))
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "ds_deleted"), "沿用的清单里没有的仍按已删除处理")
	assert.Equal(t, 2, f.datasetCalls, "失败后写回的清单带新的缓存时间")

	expireCaches(adapter)
	f.datasetErr = nil
	f.datasetCode = commonpb.ErrorCode_INNER_ERR
	assert.True(t, adapter.DatasetGone(ctx, "crypto", "ds_disabled"), "Storage 应答失败同样沿用上次的清单")
	assert.Equal(t, 3, f.datasetCalls)

	// 从没读到过清单：所有数据集按“还在、名称未知”，记进缓存，缓存期内不再请求 Storage。
	assert.False(t, adapter.DatasetGone(ctx, "hk", "ds_any"))
	assert.Empty(t, adapter.DatasetDisplayName(ctx, "hk", "ds_any"))
	assert.Equal(t, 4, f.datasetCalls)

	// 一个缓存周期后 Storage 恢复：名称与状态重新读到，不会把“名称未知”留 10 分钟。
	expireCaches(adapter)
	f.datasetCode = commonpb.ErrorCode_SUCCESS
	f.datasets["hk"] = []*storagepb.Dataset{{DatasetId: "ds_any", Name: "港股5分钟K线", Status: "active"}}
	assert.Equal(t, "港股5分钟K线", adapter.DatasetDisplayName(ctx, "hk", "ds_any"))
	assert.Equal(t, 5, f.datasetCalls)
}

func TestStorageAdapterKeepsLastSubjectCatalogWhenStorageFails(t *testing.T) {
	ctx := context.Background()
	f := &fakeMetadata{subjects: []*storagepb.DatasetSubject{{SubjectId: "BTC", Status: "active"}}}
	adapter := NewStorageAdapter(f)
	_, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "dataset")
	require.NoError(t, err)
	expireCaches(adapter)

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

	expireCaches(adapter)
	f.subjectErr = nil
	ids, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "fresh")
	require.NoError(t, err, "缓存过期后重新读取")
	assert.Equal(t, map[string]struct{}{"BTC": {}}, ids)
}

// 控制台与后台检查共用缓存：调用方自己取消（例如浏览器断开）不说明 Storage 有问题，不能把失败写进缓存。
func TestStorageAdapterDoesNotCacheCallerCancellation(t *testing.T) {
	f := &fakeMetadata{
		subjects: []*storagepb.DatasetSubject{{SubjectId: "BTC", Status: "active"}},
		datasets: map[string][]*storagepb.Dataset{"crypto": {{DatasetId: "dataset", Name: "现货小时K线", Status: "active"}}},
	}
	adapter := NewStorageAdapter(f)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := adapter.ListActiveDatasetSubjects(cancelled, "crypto", "dataset")
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, adapter.DatasetGone(cancelled, "crypto", "dataset"))
	assert.Empty(t, adapter.DatasetDisplayName(cancelled, "crypto", "dataset"))
	assert.Empty(t, adapter.subjects, "取消不写缓存")
	assert.Empty(t, adapter.catalogs, "取消不写缓存")

	ctx := context.Background()
	ids, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", "dataset")
	require.NoError(t, err, "下一次正常调用照常读到")
	assert.Equal(t, map[string]struct{}{"BTC": {}}, ids)
	assert.Equal(t, "现货小时K线", adapter.DatasetDisplayName(ctx, "crypto", "dataset"))

	// 已有结论过期后被取消：返回上次的结论，缓存时间不变，下一次正常调用照常刷新。
	expireCaches(adapter)
	ids, err = adapter.ListActiveDatasetSubjects(cancelled, "crypto", "dataset")
	require.NoError(t, err)
	assert.Equal(t, map[string]struct{}{"BTC": {}}, ids)
	assert.Equal(t, "现货小时K线", adapter.DatasetDisplayName(cancelled, "crypto", "dataset"))
	datasetsBefore, subjectsBefore, _ := f.calls()
	_, err = adapter.ListActiveDatasetSubjects(ctx, "crypto", "dataset")
	require.NoError(t, err)
	adapter.DatasetDisplayName(ctx, "crypto", "dataset")
	datasetsAfter, subjectsAfter, _ := f.calls()
	assert.Equal(t, subjectsBefore+1, subjectsAfter, "取消没有刷新缓存时间")
	assert.Equal(t, datasetsBefore+1, datasetsAfter, "取消没有刷新缓存时间")
}

// Storage 应答了但拒绝某一个数据集（ret_info 不成功）时只记这一条：不能顺带推迟其他数据集的刷新，
// 否则一个一直被拒的数据集会让其余清单永远不刷新。
func TestStorageAdapterRejectedReadDoesNotDelayOtherEntries(t *testing.T) {
	ctx := context.Background()
	f := &fakeMetadata{subjects: []*storagepb.DatasetSubject{{SubjectId: "BTC", Status: "active"}}}
	adapter := NewStorageAdapter(f)
	for _, id := range []string{"rejected", "a", "b"} {
		_, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", id)
		require.NoError(t, err)
	}
	expireCaches(adapter)
	f.subjectCode = map[string]commonpb.ErrorCode{"rejected": commonpb.ErrorCode_DATASET_NOT_FOUND}
	for _, id := range []string{"rejected", "a", "b"} {
		_, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", id)
		require.NoError(t, err)
	}
	assert.Equal(t, 6, f.subjectCalls, "被拒的那一条不推迟其余数据集的刷新")
}

// 存储机黑洞时一轮评估仍在预算内完成：模拟检查定时器一轮里对元数据的全部读取（标签巡检一次、概览逐条 View 判存活、
// K 线逐个数据集读有效标的、告警文案逐个取名称），三个空间 45 个 View、17 个采集数据集。缓存到期后每份缓存只等一次超时，
// 不随数据集个数增长；到期的结论沿用上次的。
func TestStorageAdapterRoundStaysWithinBudgetWhenStorageIsBlackHole(t *testing.T) {
	const views, klineDatasets = 45, 17
	spaces := []string{"crypto", "stockcn", "hk"}
	f := &fakeMetadata{subjects: []*storagepb.DatasetSubject{{SubjectId: "BTC", Status: "active"}}, datasets: map[string][]*storagepb.Dataset{}}
	for i := range views {
		space := spaces[i%len(spaces)]
		f.datasets[space] = append(f.datasets[space], &storagepb.Dataset{DatasetId: fmt.Sprintf("view_%02d", i), Name: fmt.Sprintf("视图%02d", i), Status: "active"})
	}
	adapter := NewStorageAdapter(f)
	adapter.readTimeout = 50 * time.Millisecond
	// 生产上一轮 30 秒、单次读取 1.5 秒，预算相当于 20 次超时。
	budget := 20 * adapter.readTimeout

	round := func(t *testing.T) time.Duration {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		started := time.Now()
		_, _ = adapter.ListTags(ctx, "")
		for i := range views {
			space, id := spaces[i%len(spaces)], fmt.Sprintf("view_%02d", i)
			assert.False(t, adapter.DatasetGone(ctx, space, id), id)
		}
		for i := range klineDatasets {
			space, id := spaces[i%len(spaces)], fmt.Sprintf("kline_%02d", i)
			ids, err := adapter.ListActiveDatasetSubjects(ctx, space, id)
			require.NoError(t, err, id)
			assert.Equal(t, map[string]struct{}{"BTC": {}}, ids)
		}
		for i := range views {
			space, id := spaces[i%len(spaces)], fmt.Sprintf("view_%02d", i)
			assert.Equal(t, fmt.Sprintf("视图%02d", i), adapter.DatasetDisplayName(ctx, space, id))
		}
		require.NoError(t, ctx.Err(), "一轮评估超出预算")
		return time.Since(started)
	}

	round(t)
	datasetCalls, subjectCalls, tagCalls := f.calls()
	require.Equal(t, []int{3, klineDatasets, 1}, []int{datasetCalls, subjectCalls, tagCalls})

	// 存储机变成黑洞，缓存全部到期：标签巡检、数据集清单、有效标的清单各等一次超时。
	f.setBlackhole(true)
	expireCaches(adapter)
	elapsed := round(t)
	datasetCalls, subjectCalls, tagCalls = f.calls()
	assert.Equal(t, []int{4, klineDatasets + 1, 2}, []int{datasetCalls, subjectCalls, tagCalls}, "每份缓存只读一次")
	assert.Less(t, elapsed, 6*adapter.readTimeout, "耗时不随数据集个数增长")

	// 下一轮：缓存期内只剩标签巡检本身的一次超时。
	elapsed = round(t)
	datasetCalls, subjectCalls, tagCalls = f.calls()
	assert.Equal(t, []int{4, klineDatasets + 1, 3}, []int{datasetCalls, subjectCalls, tagCalls})
	assert.Less(t, elapsed, 3*adapter.readTimeout)
}

// 冷启动（从没读到过）时存储机已是黑洞：第一轮每个数据集的有效标的清单各等一次超时（已知代价），
// 失败结论都记进缓存，下一轮起每份缓存只等一次超时。
func TestStorageAdapterColdStartWithBlackHoleConvergesNextRound(t *testing.T) {
	const klineDatasets = 17
	f := &fakeMetadata{blackhole: true}
	adapter := NewStorageAdapter(f)
	adapter.readTimeout = 20 * time.Millisecond
	ctx := context.Background()
	round := func() {
		for i := range klineDatasets {
			_, err := adapter.ListActiveDatasetSubjects(ctx, "crypto", fmt.Sprintf("kline_%02d", i))
			require.ErrorIs(t, err, errStorageUnreachable)
		}
		assert.False(t, adapter.DatasetGone(ctx, "crypto", "view"))
		assert.Empty(t, adapter.DatasetDisplayName(ctx, "crypto", "view"))
	}
	round()
	datasetCalls, subjectCalls, _ := f.calls()
	assert.Equal(t, []int{1, klineDatasets}, []int{datasetCalls, subjectCalls})
	round()
	datasetCalls, subjectCalls, _ = f.calls()
	assert.Equal(t, []int{1, klineDatasets}, []int{datasetCalls, subjectCalls}, "失败结论在缓存期内不再请求 Storage")
	expireCaches(adapter)
	round()
	datasetCalls, subjectCalls, _ = f.calls()
	assert.Equal(t, []int{2, klineDatasets + 1}, []int{datasetCalls, subjectCalls}, "缓存到期后每份缓存只等一次超时")
}

func expireCaches(adapter *StorageAdapter) {
	adapter.subjectMu.Lock()
	for key, entry := range adapter.subjects {
		entry.loadedAt = entry.loadedAt.Add(-subjectCatalogTTL)
		adapter.subjects[key] = entry
	}
	adapter.subjectMu.Unlock()
	adapter.catalogMu.Lock()
	for key, entry := range adapter.catalogs {
		entry.loadedAt = entry.loadedAt.Add(-datasetCatalogTTL)
		adapter.catalogs[key] = entry
	}
	adapter.catalogMu.Unlock()
}

func TestStorageHelpers(t *testing.T) {
	assert.True(t, isActive(" active "))
	assert.False(t, isActive("deleted"))
	require.NoError(t, storageOK("action", &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}))
	require.Error(t, storageOK("action", &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "fail"}))
}
