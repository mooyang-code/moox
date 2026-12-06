package observability

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	commonpb "github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/client"
)

// catalogMetadata 模拟 Storage 元数据的数据集清单：datasets 是登记的数据集及其状态（不在里面的就是已删除），
// names 是登记的数据集名称，fail 为真时读取失败。
type catalogMetadata struct {
	datasets map[string]string
	names    map[string]string
	fail     bool
}

func (g *catalogMetadata) ListDatasets(_ context.Context, req *storagepb.ListDatasetsReq, _ ...client.Option) (*storagepb.ListDatasetsRsp, error) {
	if g.fail {
		return nil, context.DeadlineExceeded
	}
	rsp := &storagepb.ListDatasetsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}
	for id, status := range g.datasets {
		rsp.Datasets = append(rsp.Datasets, &storagepb.Dataset{SpaceId: req.GetSpaceId(), DatasetId: id, Name: g.names[id], Status: status})
	}
	return rsp, nil
}
func (g *catalogMetadata) ListDatasetSubjects(context.Context, *storagepb.ListDatasetSubjectsReq, ...client.Option) (*storagepb.ListDatasetSubjectsRsp, error) {
	return &storagepb.ListDatasetSubjectsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}, nil
}
func (g *catalogMetadata) ListTags(context.Context, *storagepb.ListTagsReq, ...client.Option) (*storagepb.ListTagsRsp, error) {
	return &storagepb.ListTagsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}, nil
}

// openOverviewWithStorage 打开带 Storage 元数据替身的指标查询；metadata 为 nil 表示没有配置元数据（数据集都按“还在”）。
func openOverviewWithStorage(t *testing.T, metadata monmetrics.MetadataClient, seed func(*gorm.DB)) *monmetrics.QueryService {
	t.Helper()
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Close() })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	query, err := store.WithDatabase(manager, func(db *gorm.DB) *monmetrics.QueryService {
		seed(db)
		return monmetrics.NewQueryService(monmetrics.NewMetricMessageStore(db), monmetrics.NewStorageAdapter(metadata))
	})
	require.NoError(t, err)
	return query
}

// 指向已被删除或停用的数据集的 View 留下的指标序列不再进入概览（否则一直显示“数据生产端长时间未更新”）；
// 仍存在的数据集的 View 照常显示；Storage 读取失败时按“还在”处理，不会因为 Storage 暂时不可达把 View 藏起来。
func TestOverviewHidesViewsOfDeletedDatasets(t *testing.T) {
	now := time.Date(2026, 10, 24, 2, 0, 0, 0, time.UTC)
	watermark := now.Add(-20 * time.Minute)
	gone := `{"dataset_id":"dataset_factor_gone","freq":"1m","space_id":"crypto"}`
	alive := `{"dataset_id":"dataset_factor_alive","freq":"1m","space_id":"crypto"}`
	seed := func(db *gorm.DB) {
		for id, labels := range map[string]string{"gone": gone, "alive": alive} {
			seedOverviewMetricForInstance(t, db, "wm-"+id, "storage-view", "storage-view@control", "moox_storage_view_output_watermark_timestamp_seconds", labels, float64(watermark.Unix()), now)
			seedOverviewMetricForInstance(t, db, "arr-"+id, "storage-view", "storage-view@control", "moox_storage_view_output_arrival_timestamp_seconds", labels, float64(watermark.Add(time.Minute).Unix()), now)
		}
	}
	datasets := func(query *monmetrics.QueryService) []string {
		got, err := (Builder{Metrics: query, Inventory: cryptoInventory, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).Build(t.Context(), "")
		require.NoError(t, err)
		var ids []string
		for _, item := range got.Datasets {
			ids = append(ids, item.DatasetID)
		}
		return ids
	}

	query := openOverviewWithStorage(t, &catalogMetadata{datasets: map[string]string{"dataset_factor_alive": "active"}}, seed)
	require.Equal(t, []string{"dataset_factor_alive"}, datasets(query))

	// 停用的数据集 Storage 不再导出视图水位，冻结的水位不能拿去判迟到，同样不进入概览。
	disabled := openOverviewWithStorage(t, &catalogMetadata{datasets: map[string]string{"dataset_factor_alive": "active", "dataset_factor_gone": "disabled"}}, seed)
	require.Equal(t, []string{"dataset_factor_alive"}, datasets(disabled))

	unreachable := openOverviewWithStorage(t, &catalogMetadata{fail: true}, seed)
	require.ElementsMatch(t, []string{"dataset_factor_alive", "dataset_factor_gone"}, datasets(unreachable))
}

// WB3：组装概览时就把数据集显示名填好。生产者没有随期望清单上报名称的行（Storage 入库、View 水位）取 Storage 里
// 登记的数据集名称，前端不用再自己拉全量数据集对名字；Storage 里也没有登记时留空，由调用方退回数据集 ID。
func TestOverviewFillsDatasetDisplayNameFromStorage(t *testing.T) {
	now := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	watermark := now.Add(-time.Minute)
	seed := func(db *gorm.DB) {
		for _, id := range []string{"market_kline", "nameless"} {
			labels := `{"dataset_id":"` + id + `","freq":"1m","space_id":"crypto"}`
			seedOverviewMetricForInstance(t, db, "wm-"+id, "storage-view", "storage-view@control", "moox_storage_view_output_watermark_timestamp_seconds", labels, float64(watermark.Unix()), now)
		}
	}
	query := openOverviewWithStorage(t, &catalogMetadata{
		datasets: map[string]string{"market_kline": "active", "nameless": "active"},
		names:    map[string]string{"market_kline": "现货分钟K线"},
	}, seed)
	got, err := (Builder{Metrics: query, Inventory: cryptoInventory, Now: func() time.Time { return now }, Policy: testRealtimePolicy()}).Build(t.Context(), "")
	require.NoError(t, err)
	names := map[string]string{}
	for _, item := range got.Datasets {
		names[item.DatasetID] = item.DisplayName
	}
	require.Equal(t, map[string]string{"market_kline": "现货分钟K线", "nameless": ""}, names)
}
