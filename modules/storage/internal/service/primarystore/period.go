package primarystore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-go/log"

	frequencypkg "github.com/mooyang-code/moox/packages/frequency"

	"github.com/mooyang-code/moox/modules/storage/internal/retinfo"
	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	metacache "github.com/mooyang-code/moox/modules/storage/internal/service/metadata/cache"
	"github.com/mooyang-code/moox/modules/storage/internal/storeerr"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/seriesset"
)

// RegisterSeriesSnapshot 登记数据集的完整标的列表与生效周期。
func (s *Service) RegisterSeriesSnapshot(ctx context.Context, req *pb.PrimaryRegisterSeriesSnapshotReq) (*pb.PrimaryRegisterSeriesSnapshotRsp, error) {
	if req == nil || len(req.GetSeries()) == 0 {
		return &pb.PrimaryRegisterSeriesSnapshotRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, errors.New("series snapshot is required"))}, nil
	}
	if strings.TrimSpace(req.GetSpaceId()) == "" || strings.TrimSpace(req.GetDatasetId()) == "" {
		return &pb.PrimaryRegisterSeriesSnapshotRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, errors.New("space_id and dataset_id are required"))}, nil
	}
	snapshot := s.datasets.Snapshot()
	scope := &pb.DatasetPeriodExpectation{SpaceId: req.GetSpaceId(), DatasetId: req.GetDatasetId(), Frequency: req.GetFrequency()}
	dataset, err := validatePeriodDataset(snapshot, scope)
	if err != nil {
		return &pb.PrimaryRegisterSeriesSnapshotRsp{RetInfo: retinfo.FromError(err)}, nil
	}
	if err := validateSnapshotAlignment(dataset, req); err != nil {
		return &pb.PrimaryRegisterSeriesSnapshotRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, err)}, nil
	}
	series := make([]seriesset.Series, len(req.GetSeries()))
	for i, entry := range req.GetSeries() {
		series[i] = seriesset.Series{SubjectID: entry.GetSubjectId(), SeriesTag: entry.GetSeriesTag()}
	}
	result, err := s.store.RegisterSeriesSnapshot(ctx, req.GetSpaceId(), req.GetDatasetId(), req.GetFrequency(), series, req.GetEffectiveFrom())
	if err != nil {
		return &pb.PrimaryRegisterSeriesSnapshotRsp{RetInfo: retinfo.FromError(err)}, nil
	}
	return &pb.PrimaryRegisterSeriesSnapshotRsp{RetInfo: retinfo.Success("success"), SeriesHash: result.SeriesHash, ExpectedCount: result.ExpectedCount, AlreadyRegistered: result.AlreadyRegistered}, nil
}

func (s *Service) CommitTimeSeriesBatch(ctx context.Context, req *pb.PrimaryCommitTimeSeriesBatchReq) (*pb.PrimaryCommitTimeSeriesBatchRsp, error) {
	if req == nil || req.GetExpectation() == nil || len(req.GetItems()) == 0 {
		return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, errors.New("expectation and items are required"))}, nil
	}
	exp := req.GetExpectation()
	if strings.TrimSpace(exp.GetSpaceId()) == "" || strings.TrimSpace(exp.GetDatasetId()) == "" {
		return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, errors.New("space_id and dataset_id are required"))}, nil
	}
	snapshot := s.datasets.Snapshot()
	dataset, err := validatePeriodDataset(snapshot, exp)
	if err != nil {
		return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.FromError(err)}, nil
	}
	rows := make([]*pb.Row, 0, len(req.GetItems()))
	for _, item := range req.GetItems() {
		if item == nil || item.GetRow() == nil {
			return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, errors.New("batch item row is required"))}, nil
		}
		row := item.GetRow()
		if row.GetKey() == nil || row.GetKey().GetSpaceId() != exp.GetSpaceId() || row.GetKey().GetDatasetId() != exp.GetDatasetId() {
			return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, errors.New("row dataset identity does not match period expectation"))}, nil
		}
		rows = append(rows, row)
	}
	if err := validateRowsSchema(snapshot, dataset, rows); err != nil {
		return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.Error(pb.ErrorCode_INVALID_PARAM, err)}, nil
	}
	// 周期提交是 Collector 每个周期写入行情的主路径：数据集的最近运行、最近成功与输出水位都要在这里记录，
	// 否则 Monitor 只能看到旧的 UpsertFields（补采、导入）留下的指标，把数据误判成“入库落后”。
	items := make([]pebble.TimeSeriesBatchItem, 0, len(rows))
	for i, row := range rows {
		items = append(items, pebble.TimeSeriesBatchItem{SeriesIndex: req.GetItems()[i].GetSeriesIndex(), Row: row})
	}
	commitExp := periodExpectation(exp)
	commitExp.AllowedLatenessSeconds = datasetAllowedLateness(ctx, dataset)
	commitExp.LockSeriesSource = datasetLocksSeriesSource(dataset)
	result, err := s.store.CommitTimeSeriesBatch(ctx, commitExp, items)
	if err != nil {
		s.observeTimeSeriesRows(ctx, rows, "error", false)
		var deadlinePassed pebble.PeriodDeadlinePassedError
		if s.rejection != nil && errors.As(err, &deadlinePassed) {
			s.rejection.ObserveDeadlineRejection(exp.GetSpaceId(), exp.GetDatasetId(), exp.GetFrequency(), time.Now())
		}
		return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.FromError(err)}, nil
	}
	s.observeTimeSeriesRows(ctx, rows, "success", true)
	return &pb.PrimaryCommitTimeSeriesBatchRsp{RetInfo: retinfo.Success("success"), PeriodStatus: result.Status, AcceptedSeriesIndexes: result.AcceptedSeriesIndexes}, nil
}

// periodExpectation 把请求里的周期期望转成存储层的结构。
func periodExpectation(in *pb.DatasetPeriodExpectation) pebble.DatasetPeriodExpectation {
	return pebble.DatasetPeriodExpectation{
		SpaceID: in.GetSpaceId(), DatasetID: in.GetDatasetId(), Frequency: in.GetFrequency(), PeriodTime: in.GetPeriodTime(),
		SeriesHash: in.GetSeriesHash(), ExpectedCount: in.GetExpectedCount(),
	}
}

// validateSnapshotAlignment 检查快照生效点与频率边界对齐：epoch 数据集的日内周期按 Bar.Aligned 对齐（含偏移）；
// session 数据集（A 股等）的桶从各交易时段开盘起切分，不在 epoch 边界上，存储层只要求整分钟，不支持偏移频率。
func validateSnapshotAlignment(dataset *pb.Dataset, req *pb.PrimaryRegisterSeriesSnapshotReq) error {
	bar, err := frequencypkg.ParseBar(req.GetFrequency())
	if err != nil {
		return fmt.Errorf("frequency %q is invalid: %w", req.GetFrequency(), err)
	}
	if bar.String() != req.GetFrequency() {
		return fmt.Errorf("frequency %q must be canonical", req.GetFrequency())
	}
	if strings.TrimSpace(dataset.GetAlignment()) == "session" {
		if bar.Offset != 0 {
			return errors.New("session dataset does not support offset frequency")
		}
		return nil
	}
	if !bar.Base.IsIntraday() {
		return nil // 日、周、月的边界取决于市场时区，存储层只要求整分钟
	}
	if at := req.GetEffectiveFrom(); at > 0 && !bar.Aligned(time.Unix(at, 0).UTC()) {
		return errors.New("effective_from must be aligned to the frequency boundary")
	}
	return nil
}

// validatePeriodDataset 检查周期提交与快照登记的目标：数据集在快照中存在且启用、是时序数据且频率与声明一致。
// 返回带 storeerr 类别的错误，由 retinfo.FromError 映射为准确的 INVALID_PARAM / NOT_FOUND / INNER_ERR。
func validatePeriodDataset(snapshot *metacache.DatasetSnapshot, expectation *pb.DatasetPeriodExpectation) (*pb.Dataset, error) {
	if expectation == nil || strings.TrimSpace(expectation.GetSpaceId()) == "" || strings.TrimSpace(expectation.GetDatasetId()) == "" {
		return nil, storeerr.Invalidf("period expectation requires space_id and dataset_id")
	}
	dataset, err := activeDataset(snapshot, expectation.GetSpaceId(), expectation.GetDatasetId())
	if err != nil {
		return nil, err
	}
	if dataset.GetDataKind() != pb.DataKind_DATA_KIND_TIME_SERIES {
		return nil, storeerr.Invalidf("period Dataset must be time_series")
	}
	frequency := expectation.GetFrequency()
	if !frequencypkg.IsCanonicalBar(frequency) {
		return nil, storeerr.Invalidf("period frequency is invalid")
	}
	if dataset.GetFrequency() != frequency {
		return nil, storeerr.Invalidf("period frequency does not match the Dataset declaration")
	}
	return dataset, nil
}

// datasetAllowedLateness 读取数据集的 allowed_lateness_seconds；没有设置时返回 0，由存储层采用默认值。
func datasetAllowedLateness(ctx context.Context, dataset *pb.Dataset) int64 {
	if dataset == nil {
		return 0
	}
	if dataset.GetAllowedLatenessSeconds() == 0 {
		log.WarnContextf(ctx, "dataset %s/%s has no allowed_lateness_seconds; the store falls back to its default", dataset.GetSpaceId(), dataset.GetDatasetId())
	}
	return int64(dataset.GetAllowedLatenessSeconds())
}
