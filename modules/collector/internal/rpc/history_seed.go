package rpc

import (
	"context"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/klinecheck"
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
	if req.GetOnlyRunning() && s.taskRepo != nil {
		resamples, err := s.taskRepo.ListEnabledResample(ctx)
		if err != nil {
			log.ErrorContextf(ctx, "list history seeds: list resample tasks failed: %v", err)
			return &pb.ListHistorySeedsRsp{RetInfo: retErr(pb.ErrorCode_INNER_ERR, err.Error())}, nil
		}
		seeds = append(seeds, resampleSeedsOf(seeds, resamples, strings.TrimSpace(req.GetSpaceId()))...)
	}
	return &pb.ListHistorySeedsRsp{RetInfo: retOK(), Seeds: seeds}, nil
}

// resampleSeedsOf 把补齐中的数据集合成出来的目标（可逐级）也算作补齐中：补齐把更早的源 K 线写进来，合成跟着补出更早的目标 K 线，
// 读目标的因子任务、策略和直接读源的一样要等补齐结束（下游只认 only_running 的结果），否则因子引擎边追历史边停算实时期数，
// Monitor 一路告警（2026-11-30 全新安装：合约 1m 补历史期间合约 5m 因子、模拟盘停算一个多小时）。只在 only_running 时补上，
// collector status 与补齐记录列表照旧只显示真实的补齐。
func resampleSeedsOf(running []*pb.HistorySeed, resamples []domain.CollectionTask, spaceID string) []*pb.HistorySeed {
	type key struct{ space, dataset, freq string }
	seeding := map[key]bool{}
	for _, seed := range running {
		seeding[key{seed.GetSpaceId(), seed.GetDatasetId(), seed.GetFrequency()}] = true
	}
	var out []*pb.HistorySeed
	for changed := true; changed; {
		changed = false
		for _, task := range resamples {
			if spaceID != "" && task.SpaceID != spaceID {
				continue
			}
			params, err := domain.ParseCollectParams(task.CollectParams, task.DataType)
			if err != nil || task.ResultDatasetID == "" {
				continue
			}
			source := key{task.SpaceID, params.SourceDatasetID, params.SourceFrequency}
			target := key{task.SpaceID, task.ResultDatasetID, params.TargetFrequency}
			if !seeding[source] || seeding[target] {
				continue
			}
			seeding[target], changed = true, true
			out = append(out, &pb.HistorySeed{SpaceId: target.space, DatasetId: target.dataset, Frequency: target.freq, Status: store.SeedRunning,
				Note: "源数据集 " + params.SourceDatasetID + " 补历史中，合成结果随之待生效"})
		}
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
