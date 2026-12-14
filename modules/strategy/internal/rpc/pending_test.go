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
	created := h.createInstance("i1", "s1", "ftask_a", "", true)
	if created.GetInstance().GetSessionId() == "" {
		t.Fatalf("实例应已启用：%+v", created.GetRetInfo())
	}
	// 创建（带启用）、启停、确认返回的实例与查询接口同一个口径：都带上待生效原因。
	if got := created.GetInstance().GetPendingReason(); got != report.PauseHistorySeeding {
		t.Fatalf("创建并启用的返回应给出待生效原因：%q", got)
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

	// 停用的实例不报待生效（它本来就不求值），重新启用后又报。
	lister.seeds = []*collectorpb.HistorySeed{{SpaceId: "crypto", DatasetId: "ds_kline_syn", Frequency: "1h", Status: "running"}}
	if err := tracker.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rsp := h.setEnabled("i1", false); rsp.GetInstance().GetEnabled() || rsp.GetInstance().GetPendingReason() != "" {
		t.Fatalf("停用的返回不报待生效：%+v", rsp.GetInstance())
	}
	disabled, _ := h.service.GetStrategyInstance(h.ctx, &strategypb.GetStrategyInstanceReq{InstanceId: "i1"})
	if disabled.GetInstance().GetEnabled() || disabled.GetInstance().GetPendingReason() != "" {
		t.Fatalf("停用的实例不报待生效：%+v", disabled.GetInstance())
	}
	if rsp := h.setEnabled("i1", true); rsp.GetInstance().GetPendingReason() != report.PauseHistorySeeding {
		t.Fatalf("重新启用的返回应给出待生效原因：%+v", rsp.GetInstance())
	}

	// 确认实盘返回的实例也带待生效原因。
	account := h.createInstance("i2", "s1", "ftask_b", "acct-1", true)
	confirmed := h.confirm("i2", account.GetInstance().GetSessionId())
	if confirmed.GetInstance().GetPendingReason() != report.PauseHistorySeeding {
		t.Fatalf("确认实盘的返回应给出待生效原因：%+v", confirmed.GetInstance())
	}
}
