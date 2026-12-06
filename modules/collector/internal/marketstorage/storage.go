package marketstorage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/storageio"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"trpc.group/trpc-go/trpc-go/client"
)

const datasetSubjectPageSize = 1000

var ErrDatasetPeriodWriteUnconfirmed = errors.New("dataset period write was not confirmed")

type BatchStorage interface {
	UpsertFields(context.Context, []*storagepb.Row) error
	CommitTimeSeriesBatch(context.Context, *storagepb.DatasetPeriodExpectation, []*storagepb.TimeSeriesBatchRow) error
}

type periodStorageAccess interface {
	CommitTimeSeriesBatch(context.Context, *storagepb.PrimaryCommitTimeSeriesBatchReq, ...client.Option) (*storagepb.PrimaryCommitTimeSeriesBatchRsp, error)
}

// ErrPeriodMarkerConflict 表示这一期在同一 cause 下已有内容不同的完成标记（另一路先上报了），按“已上报”处理。
var ErrPeriodMarkerConflict = errors.New("dataset period marker conflict")

// ResampleStorage is the narrow exact-read/write surface used by the local
// derived-kline worker. It lives beside the common market writer so resampling
// does not need to import a particular exchange package.
type ResampleStorage interface {
	ReadRows(context.Context, []*storagepb.RowKey, []string) ([]*storagepb.Row, error)
	UpsertFields(context.Context, []*storagepb.Row) error
	GetPeriodMarker(ctx context.Context, spaceID, datasetID, causeEventID string, periodTime int64) (*storagepb.DatasetPeriodCompletedMarker, bool, error)
	ReportPeriodCompleted(ctx context.Context, spaceID string, marker *storagepb.DatasetPeriodCompletedMarker) error
}

type ResampleMetadataClient struct {
	Client storageio.Metadata
	// View 读 storage-view 里 View 的已建状态（任务结果的覆盖范围取自这里）。
	View storageio.View
}

type storageWriter struct {
	access   storageio.Primary
	view     storageio.View
	period   periodStorageAccess
	metadata storageio.Metadata
}

func newGatewayWriter(gateway gatewayclient.Invoker) (*storageWriter, error) {
	if gateway == nil {
		return nil, fmt.Errorf("collector gateway client is required")
	}
	adapter := storageio.NewGatewayClient(gateway)
	return &storageWriter{access: adapter, view: adapter, period: adapter, metadata: adapter}, nil
}

func NewGatewayBatchStorage(gateway gatewayclient.Invoker) (BatchStorage, error) {
	return newGatewayWriter(gateway)
}

func NewGatewayResampleStorage(gateway gatewayclient.Invoker) (ResampleStorage, error) {
	return newGatewayWriter(gateway)
}

func NewGatewayResampleMetadataClient(gateway gatewayclient.Invoker) (*ResampleMetadataClient, error) {
	writer, err := newGatewayWriter(gateway)
	if err != nil {
		return nil, err
	}
	return &ResampleMetadataClient{Client: writer.metadata, View: writer.view}, nil
}

func (w *storageWriter) runRPC(ctx context.Context, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return operation()
}

// UpsertFields 写入一个数据集的行：Storage 要求一次请求只写一个数据集，数据集取自第一行，其余行必须一致。
func (w *storageWriter) UpsertFields(ctx context.Context, rows []*storagepb.Row) error {
	if len(rows) == 0 || rows[0].GetKey() == nil {
		return fmt.Errorf("write time-series rows: rows are required")
	}
	spaceID, datasetID := rows[0].GetKey().GetSpaceId(), rows[0].GetKey().GetDatasetId()
	for _, row := range rows {
		if row.GetKey().GetSpaceId() != spaceID || row.GetKey().GetDatasetId() != datasetID {
			return fmt.Errorf("write time-series rows: rows span more than one dataset")
		}
	}
	return w.runRPC(ctx, func() error {
		response, err := w.access.UpsertFields(ctx, &storagepb.PrimaryUpsertFieldsReq{SpaceId: spaceID, DatasetId: datasetID, Rows: rows})
		if err != nil {
			return fmt.Errorf("write time-series rows: %w", err)
		}
		return ensureStorageOK("write time-series rows", response.GetRetInfo())
	})
}

func (w *storageWriter) CommitTimeSeriesBatch(ctx context.Context, expectation *storagepb.DatasetPeriodExpectation, items []*storagepb.TimeSeriesBatchRow) error {
	if expectation == nil || len(items) == 0 {
		return fmt.Errorf("commit time-series batch: expectation and items are required")
	}
	return w.runRPC(ctx, func() error {
		response, err := w.period.CommitTimeSeriesBatch(ctx, &storagepb.PrimaryCommitTimeSeriesBatchReq{Expectation: expectation, Items: items})
		if err != nil {
			return fmt.Errorf("commit time-series batch: %w", err)
		}
		if response == nil {
			return fmt.Errorf("commit time-series batch: empty response")
		}
		if err := ensureStorageOK("commit time-series batch", response.GetRetInfo()); err != nil {
			return err
		}
		if err := validateAcceptedSeriesIndexes(items, response.GetAcceptedSeriesIndexes()); err != nil {
			return fmt.Errorf("%w: %v", ErrDatasetPeriodWriteUnconfirmed, err)
		}
		return nil
	})
}

// GetPeriodMarker 读一期的写入方完成标记；没有时 found 为 false。
func (w *storageWriter) GetPeriodMarker(ctx context.Context, spaceID, datasetID, causeEventID string, periodTime int64) (*storagepb.DatasetPeriodCompletedMarker, bool, error) {
	var response *storagepb.GetDatasetPeriodCompletedRsp
	err := w.runRPC(ctx, func() error {
		var err error
		response, err = w.access.GetDatasetPeriodCompleted(ctx, &storagepb.GetDatasetPeriodCompletedReq{
			SpaceId: spaceID, DatasetId: datasetID, CauseEventId: causeEventID, PeriodTime: periodTime,
		})
		if err != nil {
			return fmt.Errorf("get dataset period marker: %w", err)
		}
		if ret := response.GetRetInfo(); ret.GetCode() == storagepb.ErrorCode_NOT_FOUND {
			response = nil
			return nil
		}
		return ensureStorageOK("get dataset period marker", response.GetRetInfo())
	})
	if err != nil || response == nil || !response.GetFound() {
		return nil, false, err
	}
	return response.GetMarker(), true, nil
}

// ReportPeriodCompleted 上报写入方的周期完成标记；内容与已有标记不一致（CONFLICT）时返回 ErrPeriodMarkerConflict。
func (w *storageWriter) ReportPeriodCompleted(ctx context.Context, spaceID string, marker *storagepb.DatasetPeriodCompletedMarker) error {
	if marker == nil {
		return fmt.Errorf("report dataset period completed: marker is required")
	}
	return w.runRPC(ctx, func() error {
		response, err := w.access.ReportDatasetPeriodCompleted(ctx, &storagepb.ReportDatasetPeriodCompletedReq{SpaceId: spaceID, Marker: marker})
		if err != nil {
			return fmt.Errorf("report dataset period completed: %w", err)
		}
		if ret := response.GetRetInfo(); ret.GetCode() == storagepb.ErrorCode_CONFLICT {
			return fmt.Errorf("%w: %s", ErrPeriodMarkerConflict, ret.GetMsg())
		}
		return ensureStorageOK("report dataset period completed", response.GetRetInfo())
	})
}

func (w *storageWriter) ReadRows(ctx context.Context, keys []*storagepb.RowKey, fieldIDs []string) ([]*storagepb.Row, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("read fields: keys are required")
	}
	fieldIDs = expandResampleFieldIDs(keys, fieldIDs)
	var response *storagepb.PrimaryReadRowsRsp
	err := w.runRPC(ctx, func() error {
		var err error
		response, err = w.access.ReadRows(ctx, &storagepb.PrimaryReadRowsReq{Keys: keys, ColumnNames: fieldIDs})
		if err != nil {
			return fmt.Errorf("read fields: %w", err)
		}
		return ensureStorageOK("read fields", response.GetRetInfo())
	})
	if err != nil {
		return nil, err
	}
	return response.GetRows(), nil
}

// ListInstrumentNames resolves the canonical Subject names needed when a
// market-data row is projected into a user-facing K-line View. It uses the
// exact subject-id filter so a Timer invocation does not scan the catalogue.
func (w *storageWriter) ListInstrumentNames(ctx context.Context, spaceID string, subjectIDs []string) (map[string]string, error) {
	result := make(map[string]string, len(subjectIDs))
	unique := make([]string, 0, len(subjectIDs))
	seen := make(map[string]struct{}, len(subjectIDs))
	for _, subjectID := range subjectIDs {
		subjectID = strings.TrimSpace(subjectID)
		if subjectID == "" {
			continue
		}
		if _, exists := seen[subjectID]; exists {
			continue
		}
		seen[subjectID] = struct{}{}
		unique = append(unique, subjectID)
	}
	for start := 0; start < len(unique); start += datasetSubjectPageSize {
		end := start + datasetSubjectPageSize
		if end > len(unique) {
			end = len(unique)
		}
		var response *storagepb.ListSubjectsRsp
		err := w.runRPC(ctx, func() error {
			var err error
			response, err = w.metadata.ListSubjects(ctx, &storagepb.ListSubjectsReq{SpaceId: strings.TrimSpace(spaceID), SubjectIds: unique[start:end], Page: &storagepb.Page{Page: 1, Size: uint32(end - start)}})
			if err != nil {
				return fmt.Errorf("list instrument names: %w", err)
			}
			return ensureStorageOK("list instrument names", response.GetRetInfo())
		})
		if err != nil {
			return nil, err
		}
		for _, subject := range response.GetSubjects() {
			if subject == nil || strings.TrimSpace(subject.GetSubjectId()) == "" {
				continue
			}
			result[subject.GetSubjectId()] = strings.TrimSpace(subject.GetName())
		}
	}
	return result, nil
}

func expandResampleFieldIDs(keys []*storagepb.RowKey, fieldIDs []string) []string {
	if len(fieldIDs) == 0 || len(keys) == 0 || keys[0] == nil {
		return fieldIDs
	}
	datasetID := strings.TrimSpace(keys[0].GetDatasetId())
	if datasetID == "" {
		return fieldIDs
	}
	qualified := make([]string, 0, len(fieldIDs)*2)
	seen := make(map[string]struct{}, len(fieldIDs)*2)
	for _, fieldID := range fieldIDs {
		fieldID = strings.TrimSpace(fieldID)
		candidates := []string{fieldID}
		if fieldID != "" && !strings.Contains(fieldID, ".") {
			candidates = append(candidates, datasetID+"."+fieldID)
		}
		for _, candidate := range candidates {
			if _, ok := seen[candidate]; ok {
				continue
			}
			seen[candidate] = struct{}{}
			qualified = append(qualified, candidate)
		}
	}
	return qualified
}

// GetViewState 查询数据集查询索引的状态（合成建目标时等索引的列建好）。
func (w *storageWriter) GetViewState(ctx context.Context, req *storagepb.GetViewStateReq) (*storagepb.GetViewStateRsp, error) {
	if req == nil {
		return nil, fmt.Errorf("查询索引状态：请求不能为空")
	}
	return w.view.GetViewState(ctx, req)
}

type storageResponseError struct{ message string }

func (e *storageResponseError) Error() string { return e.message }

func ensureStorageOK(action string, ret *storagepb.RetInfo) error {
	if ret == nil {
		return &storageResponseError{message: fmt.Sprintf("%s: empty ret_info", action)}
	}
	if ret.GetCode() != storagepb.ErrorCode_SUCCESS {
		return &storageResponseError{message: fmt.Sprintf("%s: %s", action, ret.GetMsg())}
	}
	return nil
}

func validateAcceptedSeriesIndexes(items []*storagepb.TimeSeriesBatchRow, accepted []uint32) error {
	expected := make(map[uint32]struct{}, len(items))
	for _, item := range items {
		if item == nil {
			return fmt.Errorf("request contains a nil row")
		}
		expected[item.GetSeriesIndex()] = struct{}{}
	}
	seen := make(map[uint32]struct{}, len(accepted))
	for _, index := range accepted {
		if _, duplicate := seen[index]; duplicate {
			return fmt.Errorf("Storage returned duplicate accepted series index %d", index)
		}
		seen[index] = struct{}{}
		if _, exists := expected[index]; !exists {
			return fmt.Errorf("Storage accepted unexpected series index %d", index)
		}
	}
	if len(seen) != len(expected) {
		return fmt.Errorf("Storage accepted %d unique series indexes, want %d", len(seen), len(expected))
	}
	return nil
}
