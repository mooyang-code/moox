package metrics

import (
	"context"
	"errors"
	"time"
)

var ErrMetricsStoreUnavailable = errors.New("metrics store is unavailable")

// ReportSnapshotGrace 是上报快照可以代表“此刻”的最长时间：生产者每 30 秒上报一次，超过它还没有新快照（漏报、
// 停止上报，或重启后某个视图一直没有新写入、不再产生摘要）就不能再按快照时刻判断，否则停更会一直被当作没逾期。
const ReportSnapshotGrace = time.Minute

// SnapshotTime 返回判逾期用的观测时刻：快照在 ReportSnapshotGrace 之内用快照时刻（之后才收线、可能已写完但还没上报的根
// 不算逾期）；没有快照、快照太旧或晚于 now（生产者时钟偏快）时用 now。
func SnapshotTime(at, now time.Time) time.Time {
	if at.IsZero() || at.After(now) || now.Sub(at) > ReportSnapshotGrace {
		return now
	}
	return at
}

type QueryService struct {
	catalog      *MetricCatalog
	storage      *StorageAdapter
	messageStore *MetricMessageStore
	noDataAfter  time.Duration
}

// ListBarArrivals 读取一条数据链路在 [from, to) 内开盘的逐根到达记录。
func (q *QueryService) ListBarArrivals(ctx context.Context, chain BarArrivalChain, from, to time.Time) ([]BarArrival, bool, error) {
	if q == nil {
		return nil, false, ErrMetricsStoreUnavailable
	}
	return q.messageStore.ListBarArrivals(ctx, chain, from, to)
}

func NewQueryService(messageStore *MetricMessageStore, storage *StorageAdapter) *QueryService {
	return &QueryService{messageStore: messageStore, catalog: NewCatalog(messageStore), storage: storage, noDataAfter: 2 * time.Minute}
}
func (q *QueryService) Catalog() *MetricCatalog {
	if q == nil {
		return nil
	}
	return q.catalog
}
func (q *QueryService) SetNoDataAfter(d time.Duration) {
	if q != nil && d > 0 {
		q.noDataAfter = d
	}
}

func (q *QueryService) Latest(ctx context.Context, seriesID string) (*MetricSeries, error) {
	if q == nil || q.messageStore == nil {
		return nil, ErrMetricsStoreUnavailable
	}
	return q.messageStore.GetLatest(ctx, seriesID)
}

func (q *QueryService) ListLatestByMetricNames(ctx context.Context, names []string, limit int) ([]MetricSeries, error) {
	if q == nil || q.messageStore == nil {
		return nil, ErrMetricsStoreUnavailable
	}
	return q.messageStore.ListLatestByMetricNames(ctx, names, limit)
}

func (q *QueryService) ListLatestByViewScopes(ctx context.Context, metricName string, scopes []ViewMetricScope, limit int) ([]MetricSeries, error) {
	if q == nil || q.messageStore == nil {
		return nil, ErrMetricsStoreUnavailable
	}
	return q.messageStore.ListLatestByViewScopes(ctx, metricName, scopes, limit)
}

func (q *QueryService) ActiveDatasetSubjects(ctx context.Context, spaceID, datasetID string) (map[string]struct{}, error) {
	if q == nil || q.storage == nil {
		// Unit-level metric evaluation can operate on its explicit observations;
		// the production monitor wires the Storage metadata adapter here and gets
		// authoritative lifecycle filtering.
		return nil, nil
	}
	return q.storage.ListActiveDatasetSubjects(ctx, spaceID, datasetID)
}

// DatasetDisplayName returns a dataset's human name, or "" when unknown.
func (q *QueryService) DatasetDisplayName(ctx context.Context, spaceID, datasetID string) string {
	if q == nil || q.storage == nil {
		return ""
	}
	return q.storage.DatasetDisplayName(ctx, spaceID, datasetID)
}

// DatasetMarketType 返回数据集的品种属性（spot、swap、equity……）；没有配置元数据或读不到时为空。
func (q *QueryService) DatasetMarketType(ctx context.Context, spaceID, datasetID string) string {
	if q == nil || q.storage == nil {
		return ""
	}
	return q.storage.DatasetMarketType(ctx, spaceID, datasetID)
}

// ListFactorResultDatasets 列出源数据集 + 周期上的全部因子任务；没有配置元数据时没有任务。
func (q *QueryService) ListFactorResultDatasets(ctx context.Context, spaceID, sourceDatasetID, freq string) ([]FactorResultDataset, error) {
	if q == nil || q.storage == nil {
		return nil, nil
	}
	return q.storage.ListFactorResultDatasets(ctx, spaceID, sourceDatasetID, freq)
}

// DatasetGone 报告数据集已在 Storage 里被删除或停用（见 StorageAdapter.DatasetGone）；没有配置元数据时恒为假。
func (q *QueryService) DatasetGone(ctx context.Context, spaceID, datasetID string) bool {
	if q == nil || q.storage == nil {
		return false
	}
	return q.storage.DatasetGone(ctx, spaceID, datasetID)
}

// SeriesLimitStatus 返回新序列限额的使用情况，供健康概览判断指标目录是否在失控增长。
func (q *QueryService) SeriesLimitStatus(ctx context.Context, now time.Time) (SeriesLimitStatus, error) {
	if q == nil || q.messageStore == nil {
		return SeriesLimitStatus{}, ErrMetricsStoreUnavailable
	}
	return q.messageStore.SeriesLimitStatus(ctx, now)
}

// IngestRejects 返回各服务最近被拒收的快照及原因，供 Doctor 诊断。
func (q *QueryService) IngestRejects() []IngestReject {
	if q == nil {
		return nil
	}
	return q.messageStore.IngestRejects()
}
