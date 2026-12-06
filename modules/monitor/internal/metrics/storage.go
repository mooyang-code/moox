package metrics

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	commonpb "github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/factorname"
	"trpc.group/trpc-go/trpc-go/client"
)

// MetadataClient 是 Monitor 读取 Storage 元数据所需的最小接口。服务指标只保存最新值（SQLite），
// 不再写入 Storage 历史，因此这里没有任何写方法。
type MetadataClient interface {
	GetDataset(context.Context, *storagepb.GetDatasetReq, ...client.Option) (*storagepb.GetDatasetRsp, error)
	ListDatasetSubjects(context.Context, *storagepb.ListDatasetSubjectsReq, ...client.Option) (*storagepb.ListDatasetSubjectsRsp, error)
	ListDatasets(context.Context, *storagepb.ListDatasetsReq, ...client.Option) (*storagepb.ListDatasetsRsp, error)
	ListTags(context.Context, *storagepb.ListTagsReq, ...client.Option) (*storagepb.ListTagsRsp, error)
}

// StorageAdapter 只读 Storage 元数据：数据集的有效标的、展示名称、存活状态和标签，带短期缓存。
type StorageAdapter struct {
	metadata         MetadataClient
	subjectMu        sync.Mutex
	subjectRefreshMu sync.Mutex
	subjects         map[string]cachedSubjectCatalog
	datasetMu        sync.Mutex
	datasets         map[string]cachedDataset
}

// cachedDataset 合并缓存 GetDataset 返回的展示名称与存活状态（已删除或已停用）。
type cachedDataset struct {
	loadedAt time.Time
	name     string
	gone     bool
}

const (
	datasetSubjectPageSize = 1000
	maxDatasetSubjects     = 100000
	subjectCatalogTTL      = time.Minute
	datasetInfoTTL         = 10 * time.Minute
	datasetGoneTTL         = time.Minute
)

// cachedSubjectCatalog 是一次读取清单的结论：读到的有效标的，或者读不到时的错误。
type cachedSubjectCatalog struct {
	loadedAt time.Time
	ids      map[string]struct{}
	err      error
}

func NewStorageAdapter(metadata MetadataClient) *StorageAdapter {
	return &StorageAdapter{metadata: metadata, subjects: make(map[string]cachedSubjectCatalog), datasets: make(map[string]cachedDataset)}
}

func isActive(status string) bool { return strings.EqualFold(strings.TrimSpace(status), "active") }
func storageOK(action string, ret *commonpb.RetInfo) error {
	if ret == nil {
		return fmt.Errorf("%s: empty ret_info", action)
	}
	if ret.GetCode() != commonpb.ErrorCode_SUCCESS {
		return fmt.Errorf("%s: %s", action, ret.GetMsg())
	}
	return nil
}

// ListActiveDatasetSubjects 返回受监控数据集的有效标的清单，Monitor 用它忽略已下架标的留下的指标序列，
// 不把它们的旧水位当成故障。结论缓存 subjectCatalogTTL，30 秒一轮的评估不会把元数据变成又一个高频依赖。
// 读取失败时把上次读到的清单连同这次的时间写回缓存；没有上次的清单就把这次的失败记进缓存，调用方照旧按“清单读不到”处理。
// 存储机无应答时，每个数据集一个缓存周期内只等一次超时，不会一轮里逐个等超时把整轮评估拖过期限。
func (a *StorageAdapter) ListActiveDatasetSubjects(ctx context.Context, spaceID, datasetID string) (map[string]struct{}, error) {
	if a == nil || a.metadata == nil {
		return nil, errors.New("metrics storage metadata client is not initialized")
	}
	key := strings.TrimSpace(spaceID) + "\x00" + strings.TrimSpace(datasetID)
	now := time.Now().UTC()
	a.subjectRefreshMu.Lock()
	defer a.subjectRefreshMu.Unlock()
	a.subjectMu.Lock()
	cached, ok := a.subjects[key]
	a.subjectMu.Unlock()
	if !ok || now.Sub(cached.loadedAt) >= subjectCatalogTTL {
		ids, err := a.loadActiveDatasetSubjects(ctx, spaceID, datasetID)
		if err != nil && ok && cached.err == nil {
			ids, err = cached.ids, nil
		}
		cached = cachedSubjectCatalog{loadedAt: now, ids: ids, err: err}
		a.subjectMu.Lock()
		a.subjects[key] = cached
		a.subjectMu.Unlock()
	}
	if cached.err != nil {
		return nil, cached.err
	}
	return cloneSubjectSet(cached.ids), nil
}

// loadActiveDatasetSubjects 分页读取数据集的全部有效标的。
func (a *StorageAdapter) loadActiveDatasetSubjects(ctx context.Context, spaceID, datasetID string) (map[string]struct{}, error) {
	ids := make(map[string]struct{})
	rowCount := 0
	for page := uint32(1); ; page++ {
		rsp, err := a.metadata.ListDatasetSubjects(ctx, &storagepb.ListDatasetSubjectsReq{SpaceId: spaceID, DatasetId: datasetID,
			Page: &commonpb.Page{Page: page, Size: datasetSubjectPageSize},
		})
		if err != nil {
			return nil, fmt.Errorf("list monitored dataset subjects: %w", err)
		}
		if err := storageOK("list monitored dataset subjects", rsp.GetRetInfo()); err != nil {
			return nil, err
		}
		pageSubjects := rsp.GetDatasetSubjects()
		rowCount += len(pageSubjects)
		if rowCount > maxDatasetSubjects*2 {
			return nil, fmt.Errorf("monitored dataset subject catalog exceeds %d rows", maxDatasetSubjects*2)
		}
		for _, subject := range pageSubjects {
			if subject == nil || !isActive(subject.GetStatus()) || strings.TrimSpace(subject.GetSubjectId()) == "" {
				continue
			}
			if len(ids) >= maxDatasetSubjects {
				return nil, fmt.Errorf("monitored dataset subject catalog exceeds %d subjects", maxDatasetSubjects)
			}
			ids[strings.TrimSpace(subject.GetSubjectId())] = struct{}{}
		}
		if rsp.GetPageResult() == nil || !rsp.GetPageResult().GetHasMore() {
			break
		}
		if len(pageSubjects) == 0 {
			return nil, errors.New("monitored dataset subject catalog pagination did not advance")
		}
	}
	return ids, nil
}

// DatasetDisplayName returns the name people gave a dataset, such as
// "现货小时K线", for alert text. It returns "" when the name is unknown.
func (a *StorageAdapter) DatasetDisplayName(ctx context.Context, spaceID, datasetID string) string {
	return a.datasetMeta(ctx, spaceID, datasetID, datasetInfoTTL).name
}

// DatasetGone 报告数据集在 Storage 里已经不存在（被删除）或已停用：停用的数据集 Storage 不再导出它的视图水位，
// 冻结的水位不能拿去判迟到。只有 Storage 明确回答“数据集不存在”或返回的状态是 disabled 才为真：
// 读取失败、超时时沿用上次的结论，从没读到过或没有配置元数据时按“还在”处理，不会因为 Storage 暂时不可达就把数据集从监控里藏起来。
// 结果缓存 datasetGoneTTL。
func (a *StorageAdapter) DatasetGone(ctx context.Context, spaceID, datasetID string) bool {
	return a.datasetMeta(ctx, spaceID, datasetID, datasetGoneTTL).gone
}

// datasetMeta 统一查询并缓存 GetDataset 结果，共享单份缓存以减少重复元数据 RPC：
// 展示名称按 datasetInfoTTL 复用，存活状态按 datasetGoneTTL 刷新。读取失败（网络异常、超时、Storage 返回其他错误）时
// 把上次的结论连同这次的时间写回缓存，没有上次的结论就记“名称未知、未删除”：存储机无应答时，每个数据集一个缓存周期内
// 只等一次超时，不会一轮里逐个等超时把整轮评估拖过期限。
func (a *StorageAdapter) datasetMeta(ctx context.Context, spaceID, datasetID string, ttl time.Duration) cachedDataset {
	if a == nil || a.metadata == nil || strings.TrimSpace(datasetID) == "" {
		return cachedDataset{}
	}
	key := strings.TrimSpace(spaceID) + "\x00" + strings.TrimSpace(datasetID)
	now := time.Now()
	a.datasetMu.Lock()
	cached, ok := a.datasets[key]
	a.datasetMu.Unlock()
	if ok && now.Sub(cached.loadedAt) < ttl {
		return cached
	}
	entry := cachedDataset{loadedAt: now, name: cached.name, gone: cached.gone}
	rsp, err := a.metadata.GetDataset(ctx, &storagepb.GetDatasetReq{SpaceId: spaceID, DatasetId: datasetID})
	if err == nil && rsp.GetRetInfo() != nil {
		switch rsp.GetRetInfo().GetCode() {
		case commonpb.ErrorCode_NOT_FOUND, commonpb.ErrorCode_DATASET_NOT_FOUND:
			entry.gone = true
		case commonpb.ErrorCode_SUCCESS:
			entry.name = strings.TrimSpace(rsp.GetDataset().GetName())
			entry.gone = rsp.GetDataset() != nil && rsp.GetDataset().GetStatus() == "disabled"
		}
	}
	a.datasetMu.Lock()
	a.datasets[key] = entry
	a.datasetMu.Unlock()
	return entry
}

// ListTags returns the tag definitions and live member counters used by the
// subject tag inspection. Tags are deliberately read through Metadata rather than
// inferred from collector configuration so Monitor observes the same state as
// the collector and the management UI.
func (a *StorageAdapter) ListTags(ctx context.Context, spaceID string) ([]*storagepb.Tag, error) {
	if a == nil || a.metadata == nil {
		return nil, errors.New("metrics storage metadata client is not initialized")
	}
	items := make([]*storagepb.Tag, 0)
	for page := uint32(1); ; page++ {
		rsp, err := a.metadata.ListTags(ctx, &storagepb.ListTagsReq{
			SpaceId: strings.TrimSpace(spaceID),
			Page:    &commonpb.Page{Page: page, Size: datasetSubjectPageSize},
		})
		if err != nil {
			return nil, fmt.Errorf("list monitored tags: %w", err)
		}
		if err := storageOK("list monitored tags", rsp.GetRetInfo()); err != nil {
			return nil, err
		}
		items = append(items, rsp.GetTags()...)
		if rsp.GetPageResult() == nil || !rsp.GetPageResult().GetHasMore() {
			return items, nil
		}
		if len(rsp.GetTags()) == 0 {
			return nil, errors.New("monitored tag pagination did not advance")
		}
	}
}

func cloneSubjectSet(input map[string]struct{}) map[string]struct{} {
	if input == nil {
		return nil
	}
	output := make(map[string]struct{}, len(input))
	for id := range input {
		output[id] = struct{}{}
	}
	return output
}

// FactorResultDataset 是源数据集上一个因子任务的结果数据集：任务 ID 由数据集 ID 反解，名称就是数据集名称（与任务名相同）。
type FactorResultDataset struct {
	TaskID, Name, DatasetID string
}

const (
	factorResultRole     = "factor_result"
	factorResultPageSize = 200
	maxFactorResultScans = 50
)

// ListFactorResultDatasets 列出源数据集 + 周期上的全部因子任务（按结果数据集的 dataset_role=factor_result 与 source_dataset_id
// 属性筛选），按任务 ID 排序。任务 ID 不能从数据集 ID 反解的数据集（不是任务建出来的）忽略。
func (a *StorageAdapter) ListFactorResultDatasets(ctx context.Context, spaceID, sourceDatasetID, freq string) ([]FactorResultDataset, error) {
	if a == nil || a.metadata == nil {
		return nil, errors.New("metrics storage metadata client is not initialized")
	}
	var out []FactorResultDataset
	for page := uint32(1); page <= maxFactorResultScans; page++ {
		rsp, err := a.metadata.ListDatasets(ctx, &storagepb.ListDatasetsReq{SpaceId: spaceID, Frequency: freq,
			Page: &commonpb.Page{Page: page, Size: factorResultPageSize},
		})
		if err != nil {
			return nil, fmt.Errorf("list factor result datasets: %w", err)
		}
		if err := storageOK("list factor result datasets", rsp.GetRetInfo()); err != nil {
			return nil, err
		}
		for _, dataset := range rsp.GetDatasets() {
			if dataset == nil || dataset.GetAttributes()["dataset_role"] != factorResultRole || dataset.GetAttributes()["source_dataset_id"] != sourceDatasetID {
				continue
			}
			suffix, err := factorname.ParseResultDatasetID(dataset.GetDatasetId())
			if err != nil {
				continue
			}
			taskID, err := factorname.TaskID(suffix)
			if err != nil {
				continue
			}
			out = append(out, FactorResultDataset{TaskID: taskID, Name: dataset.GetName(), DatasetID: dataset.GetDatasetId()})
		}
		if rsp.GetPageResult() == nil || !rsp.GetPageResult().GetHasMore() {
			sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
			return out, nil
		}
	}
	return nil, fmt.Errorf("factor result dataset catalog exceeds %d pages", maxFactorResultScans)
}
