package rpc

import (
	"context"
	"fmt"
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

// exclusionEventField 返回第 index 条采集名单变化事件上某个字段的值（没有这个字段时为空）。
// 字段值按 logsink 上报时的写法取（非字符串的字段也按 fmt.Sprint 转成文本）。
func exclusionEventField(t *testing.T, logs *observer.ObservedLogs, index int, key string) string {
	t.Helper()
	var hit int
	for _, entry := range logs.All() {
		if values := tracetest.Values(entry, logsink.EventField); len(values) != 1 || values[0] != fetchplan.EventSubjectChange {
			continue
		}
		if hit == index {
			value, ok := entry.ContextMap()[key]
			if !ok {
				return ""
			}
			return fmt.Sprint(value)
		}
		hit++
	}
	t.Fatalf("没有第 %d 条采集名单变化事件", index)
	return ""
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
	// 排除行是物理删除，所以标的符号必须写进事件：去重、大写、排序后的名单。
	require.Equal(t, "BTC-USDT,ETH-USDT", exclusionEventField(t, logs, 0, "subjects"))
	require.Equal(t, "2", exclusionEventField(t, logs, 0, "requested"))
	require.Equal(t, "公告下架", exclusionEventField(t, logs, 0, "reason"))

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
	require.Equal(t, "BTC-USDT", exclusionEventField(t, logs, 1, "subjects"))
	require.Equal(t, "1", exclusionEventField(t, logs, 1, "removed"))
	listed, _ = service.ListSubjectExclusions(ctx, &pb.ListSubjectExclusionsReq{SpaceId: "crypto"})
	require.Len(t, listed.GetExclusions(), 1)

	// 没有可移除的不写事件。
	cleared, _ = service.ClearSubjectExclusions(ctx, &pb.ClearSubjectExclusionsReq{SpaceId: "crypto", SubjectIds: []string{"btc-usdt"}})
	require.Zero(t, cleared.GetRemoved())
	require.Len(t, exclusionEvents(logs), 2)
}
