package rpc

import (
	"context"
	"testing"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/modules/strategy/internal/seeding"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/report"
)

// seedLister 是 Collector 的 ListHistorySeeds 替身：只回答登记的补齐记录。
type seedLister struct {
	seeds []*collectorpb.HistorySeed
}

func (l *seedLister) ListHistorySeeds(context.Context, *collectorpb.ListHistorySeedsReq) (*collectorpb.ListHistorySeedsRsp, error) {
	return &collectorpb.ListHistorySeedsRsp{Seeds: l.seeds}, nil
}

// WA3：实例的“待生效（上游历史补齐中）”由后端算好给出，管理台不自己推导。
// 这里的实例绑的是因子结果数据集、源数据集在补齐中（合成目标就是这种形状：ListHistorySeeds 含合成目标，
// 而前端原来用的 GetCollectorStatus 不含），pending_reason 必须是 history_seeding。
func TestInstancePendingReasonFromHistorySeeding(t *testing.T) {
	h := newHarness(t)
	h.resolver.sourceDataset = "ds_kline_syn"
	lister := &seedLister{seeds: []*collectorpb.HistorySeed{
		{SpaceId: "crypto", DatasetId: "ds_kline_syn", Frequency: "1h", Status: "running"},
	}}
	tracker := seeding.New(lister, nil)
	if err := tracker.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.service.Pending = tracker.PendingReason
	h.createStrategy("s1", demoDSL)
	if rsp := h.createInstance("i1", "s1", "ftask_a", "", true); rsp.GetInstance().GetSessionId() == "" {
		t.Fatalf("实例应已启用：%+v", rsp.GetRetInfo())
	}

	listed, err := h.service.ListStrategyInstances(h.ctx, &strategypb.ListStrategyInstancesReq{})
	if err != nil || len(listed.GetInstances()) != 1 {
		t.Fatalf("列表不符：%+v err=%v", listed, err)
	}
	if got := listed.GetInstances()[0].GetPendingReason(); got != report.PauseHistorySeeding {
		t.Fatalf("列表应给出待生效原因：%q", got)
	}
	got, err := h.service.GetStrategyInstance(h.ctx, &strategypb.GetStrategyInstanceReq{InstanceId: "i1"})
	if err != nil || got.GetInstance().GetPendingReason() != report.PauseHistorySeeding {
		t.Fatalf("详情应给出待生效原因：%+v err=%v", got.GetInstance(), err)
	}

	// 补齐结束：立刻放行。
	lister.seeds = nil
	if err := tracker.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := h.service.GetStrategyInstance(h.ctx, &strategypb.GetStrategyInstanceReq{InstanceId: "i1"})
	if after.GetInstance().GetPendingReason() != "" {
		t.Fatalf("补齐结束应放行：%q", after.GetInstance().GetPendingReason())
	}

	// 停用的实例不报待生效（它本来就不求值）。
	lister.seeds = []*collectorpb.HistorySeed{{SpaceId: "crypto", DatasetId: "ds_kline_syn", Frequency: "1h", Status: "running"}}
	if err := tracker.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.setEnabled("i1", false)
	disabled, _ := h.service.GetStrategyInstance(h.ctx, &strategypb.GetStrategyInstanceReq{InstanceId: "i1"})
	if disabled.GetInstance().GetEnabled() || disabled.GetInstance().GetPendingReason() != "" {
		t.Fatalf("停用的实例不报待生效：%+v", disabled.GetInstance())
	}
}
