package command

import (
	"context"
	"testing"
	"time"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type avoidGatewayStub struct {
	spaces    []string
	instances map[string][]*strategypb.StrategyInstance
	targets   map[string]*strategypb.ListStrategyTargetsRsp
}

func (s avoidGatewayStub) Invoke(ctx context.Context, service, method string, req, rsp any) error {
	switch service + "/" + method {
	case metadataSvc + "/ListSpaces":
		out := rsp.(*storagepb.ListSpacesRsp)
		out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		for _, id := range s.spaces {
			out.Spaces = append(out.Spaces, &storagepb.Space{SpaceId: id})
		}
		return nil
	case strategyMgr + "/ListStrategyInstances":
		_ = req.(*strategypb.ListStrategyInstancesReq)
		spaceID := gatewayclient.CallMetadataFromContext(ctx).SpaceID
		out := rsp.(*strategypb.ListStrategyInstancesRsp)
		out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		out.Instances = s.instances[spaceID]
		return nil
	case strategyMgr + "/ListStrategyTargets":
		r := req.(*strategypb.ListStrategyTargetsReq)
		out := rsp.(*strategypb.ListStrategyTargetsRsp)
		if target, ok := s.targets[r.GetInstanceId()]; ok {
			proto.Merge(out, target)
		} else {
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_NOT_FOUND, Msg: "not found"}
		}
		return nil
	default:
		panic("unexpected call: " + service + "/" + method)
	}
}

func TestRunningAvoidReadsBarFieldDirectly(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 40, 0, 0, time.UTC)
	gw := avoidGatewayStub{
		spaces: []string{"crypto"},
		instances: map[string][]*strategypb.StrategyInstance{
			"crypto": {
				{InstanceId: "inst_5m", Bar: "5m", ResolvedJson: `{"bar":"1m"}`},
				{InstanceId: "inst_only_resolved", ResolvedJson: `{"bar":"1m"}`},
				{InstanceId: "inst_stale", Bar: "1h"},
			},
		},
		targets: map[string]*strategypb.ListStrategyTargetsRsp{
			"inst_5m": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-time.Minute).UnixMilli(),
			},
			"inst_only_resolved": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-time.Minute).UnixMilli(),
			},
			"inst_stale": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-10 * 24 * time.Hour).UnixMilli(),
			},
		},
	}

	spec, running, err := runningAvoid(context.Background(), gw, now)
	require.NoError(t, err)
	require.Equal(t, "5m", spec.String())
	require.Equal(t, []string{"inst_5m@5m"}, running)
}

func TestResolveAvoidRequestSupportsOffsetFrequencies(t *testing.T) {
	req := map[string]any{"avoid": "1H@15m, 5m"}
	require.NoError(t, resolveAvoidRequest(context.Background(), rpcInvocation{}, req))
	require.Equal(t, "5m,1h@15m", req["avoid"])

	// auto 模式也能识别带偏移频率的运行中策略。
	now := time.Date(2026, 12, 1, 1, 40, 0, 0, time.UTC)
	gw := avoidGatewayStub{
		spaces: []string{"crypto"},
		instances: map[string][]*strategypb.StrategyInstance{
			"crypto": {{InstanceId: "inst_offset", Bar: "1h@15m"}},
		},
		targets: map[string]*strategypb.ListStrategyTargetsRsp{
			"inst_offset": {
				RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				BarEndTime: now.Add(-25 * time.Minute).UnixMilli(),
			},
		},
	}
	spec, running, err := runningAvoid(context.Background(), gw, now)
	require.NoError(t, err)
	require.Equal(t, "1h@15m", spec.String())
	require.Equal(t, []string{"inst_offset@1h@15m"}, running)
	blocked, until := spec.Blocked(time.Date(2026, 12, 1, 2, 14, 57, 0, time.UTC))
	require.True(t, blocked)
	require.True(t, until.Equal(time.Date(2026, 12, 1, 2, 16, 0, 0, time.UTC)))
	blocked, _ = spec.Blocked(time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
	require.False(t, blocked)
}
