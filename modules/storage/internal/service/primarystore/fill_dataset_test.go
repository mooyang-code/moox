package primarystore

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	"github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	metacache "github.com/mooyang-code/moox/modules/storage/internal/service/metadata/cache"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/seriesset"
)

// fillDataset 让只关心行的测试请求带上顶层数据集：空着时取第一行的 space_id、dataset_id。
func fillDataset(req *pb.PrimaryUpsertFieldsReq) *pb.PrimaryUpsertFieldsReq {
	if req.GetSpaceId() == "" && req.GetDatasetId() == "" && len(req.GetRows()) > 0 && req.GetRows()[0].GetKey() != nil {
		req.SpaceId, req.DatasetId = req.GetRows()[0].GetKey().GetSpaceId(), req.GetRows()[0].GetKey().GetDatasetId()
	}
	return req
}

// testDatasetSource 是测试用的内存元数据来源，供构造真实的 DatasetCache。
type testDatasetSource struct {
	mu       sync.Mutex
	datasets []*pb.Dataset
	columns  []*pb.DatasetColumn
}

func (s *testDatasetSource) ListDatasets(context.Context, metadata.DatasetQuery) ([]*pb.Dataset, *pb.PageResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.datasets, &pb.PageResult{Total: uint32(len(s.datasets))}, nil
}

func (s *testDatasetSource) ListDatasetColumns(context.Context, string, string, *pb.Page) ([]*pb.DatasetColumn, *pb.PageResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.columns, &pb.PageResult{Total: uint32(len(s.columns))}, nil
}

func (s *testDatasetSource) set(datasets []*pb.Dataset, columns []*pb.DatasetColumn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.datasets = datasets
	s.columns = columns
}

func newTestDatasetCache(t testing.TB, datasets []*pb.Dataset, columns []*pb.DatasetColumn) *metacache.DatasetCache {
	t.Helper()
	cache, _ := newMutableDatasetCache(t, datasets, columns)
	return cache
}

func newMutableDatasetCache(t testing.TB, datasets []*pb.Dataset, columns []*pb.DatasetColumn) (*metacache.DatasetCache, *testDatasetSource) {
	t.Helper()
	source := &testDatasetSource{datasets: datasets, columns: columns}
	cache, err := metacache.NewDatasetCache(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache, source
}

// openTestStore 打开一个临时 Pebble 库，测试结束时关闭。
func openTestStore(t *testing.T) *pebble.Store {
	t.Helper()
	store, err := pebble.Open(pebble.Options{Path: filepath.Join(t.TempDir(), "pebble")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// hookStore 在真实 Pebble 库上按需替换个别方法，用于注入失败或记录调用。
type hookStore struct {
	*pebble.Store
	upsert           func(ctx context.Context, spaceID, datasetID string, rows []*pb.Row) error
	readRows         func(ctx context.Context, keys []*pb.RowKey, columns []string) ([]*pb.Row, error)
	readSeries       func(ctx context.Context, req *pb.ReadTimeSeriesRowsReq) (*pb.ReadTimeSeriesRowsRsp, error)
	countSeries      func(ctx context.Context, req *pb.CountTimeSeriesRowsReq) ([]*pb.SubjectRowCount, error)
	readChanges      func(ctx context.Context, req *pb.ReadDatasetChangesReq) (*pb.ReadDatasetChangesRsp, error)
	registerSnapshot func(ctx context.Context, spaceID, datasetID, frequency string, series []seriesset.Series, effectiveFrom int64) (pebble.RegisterSnapshotResult, error)
	commit           func(ctx context.Context, exp pebble.DatasetPeriodExpectation, items []pebble.TimeSeriesBatchItem) (pebble.DatasetPeriodResult, error)
	appendMarker     func(ctx context.Context, raw []byte) (string, error)
}

func (s *hookStore) UpsertFields(ctx context.Context, spaceID, datasetID string, rows []*pb.Row) error {
	if s.upsert != nil {
		return s.upsert(ctx, spaceID, datasetID, rows)
	}
	return s.Store.UpsertFields(ctx, spaceID, datasetID, rows)
}

func (s *hookStore) UpsertFieldsWithSourceLock(ctx context.Context, spaceID, datasetID string, rows []*pb.Row, lockSeriesSource bool) error {
	if s.upsert != nil {
		return s.upsert(ctx, spaceID, datasetID, rows)
	}
	return s.Store.UpsertFieldsWithSourceLock(ctx, spaceID, datasetID, rows, lockSeriesSource)
}

func (s *hookStore) ReadRows(ctx context.Context, keys []*pb.RowKey, columns []string) ([]*pb.Row, error) {
	if s.readRows != nil {
		return s.readRows(ctx, keys, columns)
	}
	return s.Store.ReadRows(ctx, keys, columns)
}

func (s *hookStore) ReadTimeSeriesRows(ctx context.Context, req *pb.ReadTimeSeriesRowsReq) (*pb.ReadTimeSeriesRowsRsp, error) {
	if s.readSeries != nil {
		return s.readSeries(ctx, req)
	}
	return s.Store.ReadTimeSeriesRows(ctx, req)
}

func (s *hookStore) CountTimeSeriesRows(ctx context.Context, req *pb.CountTimeSeriesRowsReq) ([]*pb.SubjectRowCount, error) {
	if s.countSeries != nil {
		return s.countSeries(ctx, req)
	}
	return s.Store.CountTimeSeriesRows(ctx, req)
}

func (s *hookStore) ReadDatasetChanges(ctx context.Context, req *pb.ReadDatasetChangesReq) (*pb.ReadDatasetChangesRsp, error) {
	if s.readChanges != nil {
		return s.readChanges(ctx, req)
	}
	return s.Store.ReadDatasetChanges(ctx, req)
}

func (s *hookStore) RegisterSeriesSnapshot(ctx context.Context, spaceID, datasetID, frequency string, series []seriesset.Series, effectiveFrom int64) (pebble.RegisterSnapshotResult, error) {
	if s.registerSnapshot != nil {
		return s.registerSnapshot(ctx, spaceID, datasetID, frequency, series, effectiveFrom)
	}
	return s.Store.RegisterSeriesSnapshot(ctx, spaceID, datasetID, frequency, series, effectiveFrom)
}

func (s *hookStore) CommitTimeSeriesBatch(ctx context.Context, exp pebble.DatasetPeriodExpectation, items []pebble.TimeSeriesBatchItem) (pebble.DatasetPeriodResult, error) {
	if s.commit != nil {
		return s.commit(ctx, exp, items)
	}
	return s.Store.CommitTimeSeriesBatch(ctx, exp, items)
}

func (s *hookStore) AppendDatasetMarker(ctx context.Context, raw []byte) (string, error) {
	if s.appendMarker != nil {
		return s.appendMarker(ctx, raw)
	}
	return s.Store.AppendDatasetMarker(ctx, raw)
}

func newHookStore(t *testing.T) *hookStore {
	return &hookStore{Store: openTestStore(t)}
}
