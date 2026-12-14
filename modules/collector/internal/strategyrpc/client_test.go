package strategyrpc

import (
	"context"
	"testing"
	"time"

	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"google.golang.org/protobuf/proto"
)

type stubInvoker struct {
	instances map[string][]*strategypb.StrategyInstance
	targets   map[string]*strategypb.ListStrategyTargetsRsp
}

func (s stubInvoker) Invoke(ctx context.Context, service, method string, req, rsp any) error {
	if service != "trpc.moox.strategy.StrategyMgr" {
		panic("unexpected service: " + service)
	}
	switch method {
	case "ListStrategyInstances":
		_ = req.(*strategypb.ListStrategyInstancesReq)
		out := rsp.(*strategypb.ListStrategyInstancesRsp)
		out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		out.Instances = s.instances[gatewayclient.CallMetadataFromContext(ctx).SpaceID]
	case "ListStrategyTargets":
		r := req.(*strategypb.ListStrategyTargetsReq)
		out := rsp.(*strategypb.ListStrategyTargetsRsp)
		if target, ok := s.targets[r.GetInstanceId()]; ok {
			proto.Merge(out, target)
		} else {
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_NOT_FOUND, Msg: "not found"}
		}
	default:
		panic("unexpected method: " + method)
	}
	return nil
}

func TestRunningAvoidReadsBarFieldDirectly(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 40, 0, 0, time.UTC)
	client := New(stubInvoker{
		instances: map[string][]*strategypb.StrategyInstance{
			"crypto": {
				{InstanceId: "i1", Bar: "5m", ResolvedJson: `{"bar":"1m"}`},
				// 未填充 bar 的实例（即使 resolved_json 里有值）也不再解析 resolved_json，直接跳过。
				{InstanceId: "legacy_only_resolved", Bar: "", ResolvedJson: `{"bar":"1m"}`},
				{InstanceId: "no_targets", Bar: "15m"},
			},
			"stockcn": {
				{InstanceId: "i2", Bar: " 1h "},
				{InstanceId: "stale", Bar: "1d"},
			},
		},
		targets: map[string]*strategypb.ListStrategyTargetsRsp{
			"i1": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-time.Minute).UnixMilli(),
			},
			"legacy_only_resolved": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-time.Minute).UnixMilli(),
			},
			"i2": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-2 * time.Hour).UnixMilli(),
			},
			"stale": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-10 * 24 * time.Hour).UnixMilli(),
			},
		},
	})

	spec, err := client.RunningAvoid(context.Background(), []string{"crypto", "stockcn"}, now)
	if err != nil {
		t.Fatalf("RunningAvoid error = %v", err)
	}
	if got := spec.String(); got != "5m,1h" {
		t.Fatalf("RunningAvoid = %q, want %q", got, "5m,1h")
	}
}
