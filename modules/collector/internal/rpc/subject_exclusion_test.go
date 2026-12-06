package rpc

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest/observer"
)

// exclusionEvents 返回观察到的采集名单变化事件（消息，按写出顺序）。
func exclusionEvents(logs *observer.ObservedLogs) []string {
	var messages []string
	for _, entry := range logs.All() {
		if values := tracetest.Values(entry, logsink.EventField); len(values) == 1 && values[0] == fetchplan.EventSubjectChange {
			messages = append(messages, entry.Message)
		}
	}
	return messages
}

func TestSubjectExclusionsSetListClearAndWriteKeyEvents(t *testing.T) {
	service, _ := newReregisterFixture(t)
	logs := tracetest.Observe(t)
	ctx := context.Background()

	for _, bad := range []*pb.SetSubjectExclusionsReq{
		{SubjectIds: []string{"BTC-USDT"}, Reason: "x"},
		{SpaceId: "crypto", Reason: "x"},
		{SpaceId: "crypto", SubjectIds: []string{"BTC-USDT"}},
		{SpaceId: "crypto", SubjectIds: []string{"BTC-USDT"}, Reason: "x", ExpiresAt: time.Now().Add(-time.Minute).UnixMilli()},
	} {
		rsp, err := service.SetSubjectExclusions(ctx, bad)
		require.NoError(t, err)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), bad.String())
	}

	expires := time.Now().Add(time.Hour).UnixMilli()
	rsp, err := service.SetSubjectExclusions(ctx, &pb.SetSubjectExclusionsReq{SpaceId: "Crypto", SubjectIds: []string{"btc-usdt", "ETH-USDT", "btc-usdt"}, MarketType: "swap", Reason: "公告下架", Operator: "moox-cli", ExpiresAt: expires})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Len(t, rsp.GetExclusions(), 2)
	require.Equal(t, "BTC-USDT", rsp.GetExclusions()[0].GetSubjectId())
	require.Equal(t, "swap", rsp.GetExclusions()[0].GetMarketType())
	require.Equal(t, "moox-cli", rsp.GetExclusions()[0].GetOperator())
	require.Equal(t, expires, rsp.GetExclusions()[0].GetExpiresAt())
	events := exclusionEvents(logs)
	require.Len(t, events, 1)
	require.Contains(t, events[0], "排除 2 个标的")

	listed, err := service.ListSubjectExclusions(ctx, &pb.ListSubjectExclusionsReq{SpaceId: "crypto"})
	require.NoError(t, err)
	require.Len(t, listed.GetExclusions(), 2)

	cleared, err := service.ClearSubjectExclusions(ctx, &pb.ClearSubjectExclusionsReq{SpaceId: "crypto", SubjectIds: []string{"btc-usdt"}, Operator: "moox-cli"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, cleared.GetRetInfo().GetCode())
	require.EqualValues(t, 1, cleared.GetRemoved())
	events = exclusionEvents(logs)
	require.Len(t, events, 2)
	require.Contains(t, events[1], "解除排除")
	listed, _ = service.ListSubjectExclusions(ctx, &pb.ListSubjectExclusionsReq{SpaceId: "crypto"})
	require.Len(t, listed.GetExclusions(), 1)

	// 没有可移除的不写事件。
	cleared, _ = service.ClearSubjectExclusions(ctx, &pb.ClearSubjectExclusionsReq{SpaceId: "crypto", SubjectIds: []string{"btc-usdt"}})
	require.Zero(t, cleared.GetRemoved())
	require.Len(t, exclusionEvents(logs), 2)
}
