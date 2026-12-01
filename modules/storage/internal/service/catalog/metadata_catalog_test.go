package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	metacache "github.com/mooyang-code/moox/modules/storage/internal/service/metadata/cache"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type datasetMetadataStore struct {
	metadata.Store
	dataset     *pb.Dataset
	datasetErr  error
	upsertCalls int
}

type createSpaceMetadataStore struct {
	metadata.Store
	space      *pb.Space
	createCall int
	readErr    error
}

func (s *createSpaceMetadataStore) CreateSpace(_ context.Context, item *pb.Space) (*pb.Space, error) {
	s.createCall++
	s.space = item
	return item, nil
}

func (s *createSpaceMetadataStore) UpdateSpace(_ context.Context, item *pb.Space) (*pb.Space, error) {
	if s.space == nil || s.space.GetSpaceId() != item.GetSpaceId() {
		return nil, sql.ErrNoRows
	}
	s.space = item
	return item, nil
}

func (s *createSpaceMetadataStore) GetSpace(context.Context, string) (*pb.Space, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.space, nil
}

func (s *datasetMetadataStore) GetDataset(context.Context, string, string) (*pb.Dataset, error) {
	if s.datasetErr != nil {
		return nil, s.datasetErr
	}
	if s.dataset == nil {
		return nil, sql.ErrNoRows
	}
	return s.dataset, nil
}

func (s *datasetMetadataStore) UpsertDataset(_ context.Context, item *pb.Dataset, _ ...*pb.DatasetColumn) (*pb.Dataset, error) {
	s.upsertCalls++
	updated := proto.Clone(item).(*pb.Dataset)
	updated.Revision++
	s.dataset = updated
	return updated, nil
}

func newDatasetService(t *testing.T, dataset *pb.Dataset) (*Service, *datasetMetadataStore) {
	t.Helper()
	store := &datasetMetadataStore{dataset: dataset}
	svc, err := NewMetadataService(store, nil, Options{})
	require.NoError(t, err)
	return svc, store
}

func testDataset(status string) *pb.Dataset {
	return &pb.Dataset{SpaceId: "space-a", DatasetId: "dataset_a", Name: "数据集", DataKind: pb.DataKind_DATA_KIND_RECORD, Status: status, Revision: 7}
}

func TestCreateSpaceDoesNotRefreshDatasetCache(t *testing.T) {
	store := &createSpaceMetadataStore{}
	service, err := NewMetadataService(store, &metacache.DatasetCache{}, Options{})
	require.NoError(t, err)
	refreshCalls := 0
	service.refreshOverride = func(context.Context) error {
		refreshCalls++
		return errors.New("unexpected refresh")
	}

	rsp, err := service.CreateSpace(context.Background(), &pb.CreateSpaceReq{Space: &pb.Space{
		SpaceId: "space-create", Name: "Create", Owner: "test",
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, 1, store.createCall)
	require.Equal(t, 0, refreshCalls, "CreateSpace 不涉及数据集定义，不应触发 DatasetCache 刷新")
	require.Equal(t, "space-create", rsp.GetSpace().GetSpaceId())
}

func TestGetSpaceDistinguishesMissingFromStoreFailure(t *testing.T) {
	store := &createSpaceMetadataStore{readErr: errors.New("sqlite read failed")}
	service, err := NewMetadataService(store, nil, Options{})
	require.NoError(t, err)

	failed, err := service.GetSpace(context.Background(), &pb.GetSpaceReq{SpaceId: "space"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, failed.GetRetInfo().GetCode())

	store.readErr = fmt.Errorf("missing: %w", sql.ErrNoRows)
	missing, err := service.GetSpace(context.Background(), &pb.GetSpaceReq{SpaceId: "space"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SPACE_NOT_FOUND, missing.GetRetInfo().GetCode())
}

func TestReservedTimeSeriesSystemColumnNamesAreRejected(t *testing.T) {
	svc := &Service{}
	for _, name := range []string{
		"subject_id", "freq", "data_time", "series_tag",
		"Subject_ID", "FREQ", "Data_Time", "Series_Tag",
	} {
		t.Run("column/"+name, func(t *testing.T) {
			column := &pb.DatasetColumn{SpaceId: "space", DatasetId: "dataset_x", ColumnName: name, DisplayName: name}
			rsp, err := svc.UpsertDatasetColumn(context.Background(), &pb.UpsertDatasetColumnReq{Column: column})
			require.NoError(t, err)
			require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())
			require.Contains(t, rsp.GetRetInfo().GetMsg(), "reserved system column")
		})
	}
}

func TestDatasetMetadataHasNoSeriesTagRegistry(t *testing.T) {
	fields := (&pb.Dataset{}).ProtoReflect().Descriptor().Fields()
	for _, forbidden := range []string{"series_tag_" + "name", "series_tag_allowed_values", "series_tag_registry"} {
		require.Nil(t, fields.ByName(protoreflect.Name(forbidden)), forbidden)
	}
}

type deleteDatasetMetadataStore struct {
	metadata.Store
	dataset *pb.Dataset
	deleted int
}

func (s *deleteDatasetMetadataStore) GetDataset(context.Context, string, string) (*pb.Dataset, error) {
	if s.dataset == nil {
		return nil, sql.ErrNoRows
	}
	return s.dataset, nil
}

func (s *deleteDatasetMetadataStore) DeleteDataset(context.Context, string, string) error {
	if s.dataset == nil {
		return sql.ErrNoRows
	}
	s.deleted++
	s.dataset = nil
	return nil
}

// recordingRows 记录删行请求，并记下删行时元数据里是否还有这个数据集。
type recordingRows struct {
	store       *deleteDatasetMetadataStore
	deleted     []string
	sawMetadata []bool
}

func (r *recordingRows) DeleteDatasetRows(_ context.Context, spaceID, datasetID string) (uint64, error) {
	r.deleted = append(r.deleted, spaceID+"/"+datasetID)
	r.sawMetadata = append(r.sawMetadata, r.store.dataset != nil)
	return 1, nil
}

// 删除数据集先删元数据、再删行；元数据已经不在时照样删行，返回“不存在”。
func TestDeleteDatasetRemovesMetadataThenRows(t *testing.T) {
	store := &deleteDatasetMetadataStore{dataset: &pb.Dataset{SpaceId: "crypto", DatasetId: "ordinary", DataSourceId: "binance"}}
	rows := &recordingRows{store: store}
	svc, err := NewMetadataService(store, nil, Options{Rows: rows})
	require.NoError(t, err)
	rsp, err := svc.DeleteDataset(context.Background(), &pb.DeleteDatasetReq{SpaceId: "crypto", DatasetId: "ordinary"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, 1, store.deleted)
	require.Equal(t, []string{"crypto/ordinary"}, rows.deleted)
	require.Equal(t, []bool{false}, rows.sawMetadata, "删行时元数据必须已经删掉")

	retry, err := svc.DeleteDataset(context.Background(), &pb.DeleteDatasetReq{SpaceId: "crypto", DatasetId: "ordinary"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, retry.GetRetInfo().GetCode())
	require.Len(t, rows.deleted, 2, "重试删除仍要删行")
}

type deleteSpaceMetadataStore struct {
	metadata.Store
	datasets []*pb.Dataset
	deleted  bool
}

func (s *deleteSpaceMetadataStore) ListDatasets(_ context.Context, query metadata.DatasetQuery) ([]*pb.Dataset, *pb.PageResult, error) {
	if s.deleted || query.SpaceID != "crypto" {
		return nil, &pb.PageResult{}, nil
	}
	return s.datasets, &pb.PageResult{Total: uint32(len(s.datasets))}, nil
}

func (s *deleteSpaceMetadataStore) DeleteSpace(context.Context, string) error {
	s.deleted = true
	return nil
}

type spaceRows struct {
	store   *deleteSpaceMetadataStore
	deleted []string
}

func (r *spaceRows) DeleteDatasetRows(_ context.Context, spaceID, datasetID string) (uint64, error) {
	if !r.store.deleted {
		return 0, errors.New("删行时空间元数据必须已经删掉")
	}
	r.deleted = append(r.deleted, spaceID+"/"+datasetID)
	return 1, nil
}

// 删除空间先删元数据（级联删数据集），再逐个删掉这些数据集的行。
func TestDeleteSpaceRemovesMetadataThenRowsOfEveryDataset(t *testing.T) {
	store := &deleteSpaceMetadataStore{datasets: []*pb.Dataset{{SpaceId: "crypto", DatasetId: "a"}, {SpaceId: "crypto", DatasetId: "b"}}}
	rows := &spaceRows{store: store}
	svc, err := NewMetadataService(store, nil, Options{Rows: rows})
	require.NoError(t, err)
	rsp, err := svc.DeleteSpace(context.Background(), &pb.DeleteSpaceReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.True(t, store.deleted)
	require.Equal(t, []string{"crypto/a", "crypto/b"}, rows.deleted)
}

// GetDataset 只在数据集确实不存在时返回 DATASET_NOT_FOUND：读取出错是内部错误，调用方不能把它当成“已经删掉”。
func TestGetDatasetDistinguishesMissingFromReadErrors(t *testing.T) {
	svc, store := newDatasetService(t, testDataset("active"))
	store.datasetErr = errors.New("sqlite: database is locked")
	rsp, err := svc.GetDataset(context.Background(), &pb.GetDatasetReq{SpaceId: "space-a", DatasetId: "dataset_a"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INNER_ERR, rsp.GetRetInfo().GetCode())
	require.NotContains(t, rsp.GetRetInfo().GetMsg(), "sqlite")

	store.datasetErr = fmt.Errorf("metadata row not found: %w", sql.ErrNoRows)
	rsp, err = svc.GetDataset(context.Background(), &pb.GetDatasetReq{SpaceId: "space-a", DatasetId: "dataset_a"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_DATASET_NOT_FOUND, rsp.GetRetInfo().GetCode())
}

func TestUpdateSpaceRejectsMissingSpace(t *testing.T) {
	store := &createSpaceMetadataStore{}
	service, err := NewMetadataService(store, nil, Options{})
	require.NoError(t, err)

	rsp, err := service.UpdateSpace(context.Background(), &pb.UpdateSpaceReq{Space: &pb.Space{
		SpaceId: "missing", Name: "Missing",
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_NOT_FOUND, rsp.GetRetInfo().GetCode())
	require.Nil(t, store.space)

	store.space = &pb.Space{SpaceId: "crypto", Name: "Old"}
	rsp, err = service.UpdateSpace(context.Background(), &pb.UpdateSpaceReq{Space: &pb.Space{
		SpaceId: "crypto", Name: "New", Timezone: "UTC",
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, "New", rsp.GetSpace().GetName())
}
