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
	ListDatasetSubjects(context.Context, *storagepb.ListDatasetSubjectsReq, ...client.Option) (*storagepb.ListDatasetSubjectsRsp, error)
	ListDatasets(context.Context, *storagepb.ListDatasetsReq, ...client.Option) (*storagepb.ListDatasetsRsp, error)
	ListTags(context.Context, *storagepb.ListTagsReq, ...client.Option) (*storagepb.ListTagsRsp, error)
}

// StorageAdapter 只读 Storage 元数据：数据集的有效标的、展示名称、存活状态和标签，带短期缓存。
// 控制台的健康概览与后台定时检查共用同一个实例，所以调用方自己取消时不写缓存。
type StorageAdapter struct {
	metadata MetadataClient
	// readTimeout 是单次元数据读取的时限，见 metadataReadTimeout。
	readTimeout time.Duration
	// subjectMu 与 catalogMu 各自保护一份缓存，并在刷新期间一直持有：同一时刻只有一个读取在路上，
	// 等锁的调用方拿到的是刚刷新的结论。
	subjectMu sync.Mutex
	subjects  map[string]cachedSubjectCatalog
	catalogMu sync.Mutex
	catalogs  map[string]cachedDatasetCatalog
}

const (
	datasetSubjectPageSize = 1000
	maxDatasetSubjects     = 100000
	subjectCatalogTTL      = time.Minute
	datasetCatalogTTL      = time.Minute
	datasetPageSize        = 200
	maxDatasetPages        = 50
	// metadataReadTimeout 是单次元数据读取（一页）的时限。服务目录给这几个方法的超时是 5 秒，检查定时器一轮共用 30 秒：
	// 存储机无应答时不能让一次读取占掉一轮的六分之一。
	metadataReadTimeout = 1500 * time.Millisecond
)

// errStorageUnreachable 标记读取本身失败（超时、断网、Storage 没有应答），区别于 Storage 应答了但 ret_info 不成功。
var errStorageUnreachable = errors.New("storage metadata unreachable")

// cachedSubjectCatalog 是一次读取清单的结论：读到的有效标的，或者读不到时的错误。
type cachedSubjectCatalog struct {
	loadedAt time.Time
	ids      map[string]struct{}
	err      error
}

// cachedDatasetCatalog 是一次按空间列出数据集的结论。known 为假表示还没完整读到过这个空间的清单，
// 这时所有数据集都按“还在、名称未知”处理。
type cachedDatasetCatalog struct {
	loadedAt time.Time
	known    bool
	datasets map[string]catalogDataset
}

type catalogDataset struct {
	name     string
	disabled bool
}

func NewStorageAdapter(metadata MetadataClient) *StorageAdapter {
	return &StorageAdapter{
		metadata:    metadata,
		readTimeout: metadataReadTimeout,
		subjects:    make(map[string]cachedSubjectCatalog),
		catalogs:    make(map[string]cachedDatasetCatalog),
	}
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

// readMetadata 给单次元数据读取套上 readTimeout，不拿调用方整轮的期限直接发一次 5 秒的调用；
// 调用本身出错时包上 errStorageUnreachable。
func readMetadata[Req, Rsp any](ctx context.Context, timeout time.Duration, call func(context.Context, Req, ...client.Option) (Rsp, error), req Req) (Rsp, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rsp, err := call(callCtx, req)
	if err != nil {
		return rsp, fmt.Errorf("%w: %w", errStorageUnreachable, err)
	}
	return rsp, nil
}

// ListActiveDatasetSubjects 返回受监控数据集的有效标的清单，Monitor 用它忽略已下架标的留下的指标序列，
// 不把它们的旧水位当成故障。结论缓存 subjectCatalogTTL，30 秒一轮的评估不会把元数据变成又一个高频依赖。
// 读取失败时沿用上次读到的清单（没有就把这次的失败记进缓存，调用方照旧按“清单读不到”处理），缓存时间取读取结束的时刻；
// Storage 没有应答时把全部数据集的缓存时间一并刷新，存储机无应答时一个缓存周期只等一次超时，不会逐个等超时把整轮评估拖过期限。
// 调用方自己取消或整轮到期时不写缓存：有上次的清单就返回它，否则返回这次的错误。
func (a *StorageAdapter) ListActiveDatasetSubjects(ctx context.Context, spaceID, datasetID string) (map[string]struct{}, error) {
	if a == nil || a.metadata == nil {
		return nil, errors.New("metrics storage metadata client is not initialized")
	}
	key := strings.TrimSpace(spaceID) + "\x00" + strings.TrimSpace(datasetID)
	a.subjectMu.Lock()
	defer a.subjectMu.Unlock()
	cached, ok := a.subjects[key]
	if !ok || time.Since(cached.loadedAt) >= subjectCatalogTTL {
		ids, err := a.loadActiveDatasetSubjects(ctx, spaceID, datasetID)
		switch {
		case err == nil:
			cached = cachedSubjectCatalog{loadedAt: time.Now(), ids: ids}
			a.subjects[key] = cached
		case ctx.Err() != nil:
			if !ok || cached.err != nil {
				return nil, err
			}
		default:
			now := time.Now()
			if errors.Is(err, errStorageUnreachable) {
				for other, entry := range a.subjects {
					entry.loadedAt = now
					a.subjects[other] = entry
				}
			}
			if !ok || cached.err != nil {
				cached = cachedSubjectCatalog{err: err}
			}
			cached.loadedAt = now
			a.subjects[key] = cached
		}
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
		rsp, err := readMetadata(ctx, a.readTimeout, a.metadata.ListDatasetSubjects, &storagepb.ListDatasetSubjectsReq{SpaceId: spaceID, DatasetId: datasetID,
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

// DatasetDisplayName 返回数据集在 Storage 里登记的名称（例如“现货小时K线”），供告警文案使用；不知道时返回 ""。
func (a *StorageAdapter) DatasetDisplayName(ctx context.Context, spaceID, datasetID string) string {
	datasetID = strings.TrimSpace(datasetID)
	if datasetID == "" {
		return ""
	}
	return a.datasetCatalog(ctx, spaceID).datasets[datasetID].name
}

// DatasetGone 报告数据集在 Storage 里已经不存在（被删除）或已停用：停用的数据集 Storage 不再导出它的视图水位，
// 冻结的水位不能拿去判迟到。只有完整读到的空间清单里没有它、或者它的状态是 disabled 才为真：
// 从没读到过清单或没有配置元数据时按“还在”处理，不会因为 Storage 暂时不可达就把数据集从监控里藏起来。
// 清单缓存 datasetCatalogTTL，所以刚建的数据集最多有 1 分钟按“已删除”处理（已知差别）。
func (a *StorageAdapter) DatasetGone(ctx context.Context, spaceID, datasetID string) bool {
	datasetID = strings.TrimSpace(datasetID)
	if datasetID == "" {
		return false
	}
	catalog := a.datasetCatalog(ctx, spaceID)
	if !catalog.known {
		return false
	}
	entry, ok := catalog.datasets[datasetID]
	return !ok || entry.disabled
}

// datasetCatalog 返回空间的数据集清单（名称与是否停用），缓存 datasetCatalogTTL：概览逐条 View 序列判存活、
// 告警文案取名称都读它，每个空间一个缓存周期只调一次 ListDatasets。失败时的处理与 ListActiveDatasetSubjects 相同：
// 沿用上次的清单（没有就记“清单未知”），Storage 没有应答时把全部空间的缓存时间一并刷新；调用方自己取消时不写缓存。
func (a *StorageAdapter) datasetCatalog(ctx context.Context, spaceID string) cachedDatasetCatalog {
	spaceID = strings.TrimSpace(spaceID)
	if a == nil || a.metadata == nil || spaceID == "" {
		return cachedDatasetCatalog{}
	}
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	cached, ok := a.catalogs[spaceID]
	if ok && time.Since(cached.loadedAt) < datasetCatalogTTL {
		return cached
	}
	datasets, err := a.loadDatasetCatalog(ctx, spaceID)
	switch {
	case err == nil:
		cached = cachedDatasetCatalog{loadedAt: time.Now(), known: true, datasets: datasets}
		a.catalogs[spaceID] = cached
	case ctx.Err() != nil:
	default:
		now := time.Now()
		if errors.Is(err, errStorageUnreachable) {
			for other, entry := range a.catalogs {
				entry.loadedAt = now
				a.catalogs[other] = entry
			}
		}
		cached.loadedAt = now
		a.catalogs[spaceID] = cached
	}
	return cached
}

// loadDatasetCatalog 分页列出空间的全部数据集；只有完整读完才算读到清单。
func (a *StorageAdapter) loadDatasetCatalog(ctx context.Context, spaceID string) (map[string]catalogDataset, error) {
	datasets := make(map[string]catalogDataset)
	for page := uint32(1); page <= maxDatasetPages; page++ {
		rsp, err := readMetadata(ctx, a.readTimeout, a.metadata.ListDatasets, &storagepb.ListDatasetsReq{SpaceId: spaceID,
			Page: &commonpb.Page{Page: page, Size: datasetPageSize},
		})
		if err != nil {
			return nil, fmt.Errorf("list monitored datasets: %w", err)
		}
		if err := storageOK("list monitored datasets", rsp.GetRetInfo()); err != nil {
			return nil, err
		}
		for _, dataset := range rsp.GetDatasets() {
			id := strings.TrimSpace(dataset.GetDatasetId())
			if id == "" {
				continue
			}
			datasets[id] = catalogDataset{name: strings.TrimSpace(dataset.GetName()), disabled: dataset.GetStatus() == "disabled"}
		}
		if rsp.GetPageResult() == nil || !rsp.GetPageResult().GetHasMore() {
			return datasets, nil
		}
		if len(rsp.GetDatasets()) == 0 {
			return nil, errors.New("monitored dataset catalog pagination did not advance")
		}
	}
	return nil, fmt.Errorf("monitored dataset catalog exceeds %d pages", maxDatasetPages)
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
		rsp, err := readMetadata(ctx, a.readTimeout, a.metadata.ListTags, &storagepb.ListTagsReq{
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

const factorResultRole = "factor_result"

// ListFactorResultDatasets 列出源数据集 + 周期上的全部因子任务（按结果数据集的 dataset_role=factor_result 与 source_dataset_id
// 属性筛选），按任务 ID 排序。任务 ID 不能从数据集 ID 反解的数据集（不是任务建出来的）忽略。
func (a *StorageAdapter) ListFactorResultDatasets(ctx context.Context, spaceID, sourceDatasetID, freq string) ([]FactorResultDataset, error) {
	if a == nil || a.metadata == nil {
		return nil, errors.New("metrics storage metadata client is not initialized")
	}
	var out []FactorResultDataset
	for page := uint32(1); page <= maxDatasetPages; page++ {
		rsp, err := readMetadata(ctx, a.readTimeout, a.metadata.ListDatasets, &storagepb.ListDatasetsReq{SpaceId: spaceID, Frequency: freq,
			Page: &commonpb.Page{Page: page, Size: datasetPageSize},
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
	return nil, fmt.Errorf("factor result dataset catalog exceeds %d pages", maxDatasetPages)
}
