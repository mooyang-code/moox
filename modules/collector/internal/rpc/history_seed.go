package rpc

import (
	"context"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/klinecheck"
	collectorresample "github.com/mooyang-code/moox/modules/collector/internal/resample"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"trpc.group/trpc-go/trpc-go/log"
)

func historySeedsToPB(views []klinecheck.SeedView) []*pb.HistorySeed {
	out := make([]*pb.HistorySeed, 0, len(views))
	for _, view := range views {
		// 拼作业（preparing）对下游就是补齐中：下游只按 running 判断补齐中，对外的状态是 running、done、skipped、failed。
		status := view.Status
		if status == store.SeedPreparing {
			status = store.SeedRunning
		}
		item := &pb.HistorySeed{
			SpaceId: view.SpaceID, DatasetId: view.DatasetID, Frequency: view.Frequency, Status: status,
			TargetFrom: view.TargetFrom.Format(time.RFC3339), EffectiveFrom: view.EffectiveFrom.Format(time.RFC3339),
			TotalChunks: int32(view.TotalChunks), DoneChunks: int32(view.DoneChunks), FailedChunks: int32(view.FailedChunks),
			EtaSeconds: int64(view.ETA / time.Second), Note: view.Note,
			ReleaseTotalChunks: int32(view.ReleaseTotalChunks), ReleaseDoneChunks: int32(view.ReleaseDoneChunks), ReleasedBars: int32(view.ReleasedBars),
		}
		if view.ReleasedAt != nil {
			item.ReleasedAt = view.ReleasedAt.UnixMilli()
		}
		if !view.StartedAt.IsZero() {
			item.StartedAt = view.StartedAt.UnixMilli()
		}
		if view.FinishedAt != nil && !view.FinishedAt.IsZero() {
			item.FinishedAt = view.FinishedAt.UnixMilli()
		}
		out = append(out, item)
	}
	return out
}

// ListHistorySeeds 返回历史补齐记录；space_id 为空返回全部空间，only_running 只返回补齐中的。
func (s *Service) ListHistorySeeds(ctx context.Context, req *pb.ListHistorySeedsReq) (*pb.ListHistorySeedsRsp, error) {
	if s.klineOps == nil {
		return &pb.ListHistorySeedsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "补采未配置")}, nil
	}
	views, err := s.klineOps.SeedViews(ctx, strings.TrimSpace(req.GetSpaceId()), req.GetOnlyRunning())
	if err != nil {
		log.ErrorContextf(ctx, "list history seeds failed space=%s: %v", req.GetSpaceId(), err)
		return &pb.ListHistorySeedsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
	}
	seeds := historySeedsToPB(views)
	if req.GetOnlyRunning() {
		// 放行段已补完的记录对下游是 backfilling；补齐记录列表（全量）照旧是 running，另带 released_at。
		for i, view := range views {
			if view.Released() {
				seeds[i].Status = seedBackfilling
			}
		}
		targets, err := s.resampleSeeds(ctx, strings.TrimSpace(req.GetSpaceId()))
		if err != nil {
			log.ErrorContextf(ctx, "list history seeds: resample targets failed: %v", err)
			return &pb.ListHistorySeedsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
		}
		seeds = append(seeds, targets...)
	}
	return &pb.ListHistorySeedsRsp{RetInfo: retOK(), Seeds: seeds}, nil
}

// seedBackfilling 是放行段已补完、更早历史仍在后台补的对外状态。
const seedBackfilling = "backfilling"

// resampleSeeds 把跟随源补历史的合成目标也列出来：读目标的因子任务、策略和直接读源的一样要等（或只能先用放行段）。
// 合成任务关闭时没有人提交合成作业，目标不列出。只在 only_running 时补上，补齐记录列表照旧只显示真实的补齐。
func (s *Service) resampleSeeds(ctx context.Context, spaceID string) ([]*pb.HistorySeed, error) {
	if s.taskRepo == nil || s.persistence == nil || !s.resampleEnabled {
		return nil, nil
	}
	tasks, err := s.taskRepo.ListEnabledResample(ctx)
	if err != nil || len(tasks) == 0 {
		return nil, err
	}
	records, releasedBars, err := s.klineOps.SeedRecords(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	jobs, err := s.persistence.Resample().SeedJobs(ctx)
	if err != nil {
		return nil, err
	}
	return resampleSeedsOf(collectorresample.TargetSeeds(tasks, records, jobs, releasedBars)), nil
}

// resampleSeedsOf 把还没完成的合成目标转成对外的补齐条目。
func resampleSeedsOf(targets []collectorresample.TargetSeed) []*pb.HistorySeed {
	var out []*pb.HistorySeed
	for _, target := range targets {
		if target.State == collectorresample.TargetComplete {
			continue
		}
		item := &pb.HistorySeed{
			SpaceId: target.Task.SpaceID, DatasetId: target.Task.ResultDatasetID, Frequency: target.Frequency, Status: store.SeedRunning,
			TotalChunks: int32(target.Total), DoneChunks: int32(target.Done),
			ReleaseTotalChunks: int32(target.ReleaseTotal), ReleaseDoneChunks: int32(target.ReleaseDone),
			Note: "源数据集 " + target.SourceID + " 补历史中，合成结果随之待生效",
		}
		if target.State == collectorresample.TargetReleased {
			item.Status, item.ReleasedBars = seedBackfilling, int32(target.ReleasedBars)
			item.Note = "近期历史已合成可用，更早部分后台补齐中"
		}
		out = append(out, item)
	}
	return out
}

// SkipHistorySeed 手动放行补齐中的数据集：取消剩余分块，已补进去的数据保留。
func (s *Service) SkipHistorySeed(ctx context.Context, req *pb.SkipHistorySeedReq) (*pb.SkipHistorySeedRsp, error) {
	if s.klineOps == nil {
		return &pb.SkipHistorySeedRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, "补采未配置")}, nil
	}
	spaceID := strings.TrimSpace(req.GetSpaceId())
	if spaceID == "" {
		return &pb.SkipHistorySeedRsp{RetInfo: retErr(pb.ErrorCode_INVALID_PARAM, "space_id 不能为空")}, nil
	}
	skipped, err := s.klineOps.SkipSeeds(ctx, spaceID, strings.TrimSpace(req.GetDatasetId()))
	if err != nil {
		log.ErrorContextf(ctx, "skip history seed failed space=%s dataset=%s: %v", spaceID, req.GetDatasetId(), err)
		return &pb.SkipHistorySeedRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
	}
	return &pb.SkipHistorySeedRsp{RetInfo: retOK(), Skipped: int32(skipped)}, nil
}
