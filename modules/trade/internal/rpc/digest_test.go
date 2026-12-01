package rpc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

type stubDigestSender struct {
	res digestapp.DeliveryResult
	err error
}

func (s *stubDigestSender) SendDigest(context.Context, string, string, string) (digestapp.DeliveryResult, error) {
	return s.res, s.err
}

func TestDigestScheduleRPCs(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	now := time.Date(2026, 11, 20, 0, 10, 0, 0, time.UTC)
	require.NoError(t, s.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "主组合",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		})
	}))

	sender := &stubDigestSender{
		res: digestapp.DeliveryResult{
			Attempted: 1, Succeeded: 1,
			Results: []digestapp.ChannelDeliveryResult{
				{ChannelID: "nc_1", ChannelType: "feishu", Success: true},
			},
		},
	}
	perfSvc := &performanceapp.Service{Store: s}
	portSvc := &portfolioapp.Service{Store: s}
	digestSvc := &digestapp.Service{
		Store: s, Performance: perfSvc, Portfolio: portSvc, Monitor: sender,
		Now: func() time.Time { return now },
	}
	console := &ConsoleServer{
		Store:       s,
		Performance: perfSvc,
		Portfolio:   portSvc,
		Digest:      digestSvc,
	}

	ctx := spacecontext.WithSpaceID(context.Background(), "crypto")
	// 1. 创建计划。
	up, err := console.UpsertDigestSchedule(ctx, &tradepb.UpsertDigestScheduleReq{
		ScopeType:    "LOGICAL_ACCOUNT",
		ScopeId:      "la-1",
		Enabled:      true,
		Timezone:     "Asia/Shanghai",
		SendTime:     "08:00",
		RedactAmount: true,
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, up.GetRetInfo().GetCode())
	schedID := up.GetSchedule().GetScheduleId()
	require.NotEmpty(t, schedID)
	require.True(t, up.GetSchedule().GetRedactAmount())

	// 2. 列表仅含当前空间。
	listed, err := console.ListDigestSchedules(ctx, &tradepb.ListDigestSchedulesReq{})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, listed.GetRetInfo().GetCode())
	require.Len(t, listed.GetSchedules(), 1)

	otherSpace, err := console.ListDigestSchedules(spacecontext.WithSpaceID(context.Background(), "stockcn"), &tradepb.ListDigestSchedulesReq{})
	require.NoError(t, err)
	require.Empty(t, otherSpace.GetSchedules())

	// 3. 立即试发成功返回标题、正文与逐渠道结果。
	trig, err := console.TriggerDigestNow(ctx, &tradepb.TriggerDigestNowReq{ScheduleId: schedID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, trig.GetRetInfo().GetCode())
	require.Contains(t, trig.GetTitle(), "主组合")
	require.Contains(t, trig.GetMarkdownBody(), "已开启金额脱敏")
	require.Equal(t, int32(1), trig.GetAttempted())
	require.Equal(t, int32(1), trig.GetSucceeded())
	require.Len(t, trig.GetResults(), 1)
	require.Equal(t, "nc_1", trig.GetResults()[0].GetTargetId())

	// 4. 无日报渠道时返回清晰中文错误，但仍返回生成的预览标题与正文。
	sender.res = digestapp.DeliveryResult{Attempted: 0, Succeeded: 0}
	noChan, err := console.TriggerDigestNow(ctx, &tradepb.TriggerDigestNowReq{ScheduleId: schedID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INNER_ERR, noChan.GetRetInfo().GetCode())
	require.Contains(t, noChan.GetRetInfo().GetMsg(), "未配置用途为日报或全部的通知渠道")
	require.NotEmpty(t, noChan.GetMarkdownBody())

	// 4b. 全部日报渠道返回英文错误时，RetInfo.Msg 必须保留失败明细（不被 userFacingLayers 剥离）。
	sender.res = digestapp.DeliveryResult{
		Attempted: 1, Succeeded: 0,
		Results: []digestapp.ChannelDeliveryResult{
			{ChannelID: "nc_bad", ChannelType: "feishu", Success: false, ErrorMessage: "notification: Feishu returned HTTP 500"},
		},
	}
	allFail, err := console.TriggerDigestNow(ctx, &tradepb.TriggerDigestNowReq{ScheduleId: schedID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INNER_ERR, allFail.GetRetInfo().GetCode())
	require.Contains(t, allFail.GetRetInfo().GetMsg(), "HTTP 500")
	require.Contains(t, allFail.GetRetInfo().GetMsg(), "nc_bad")

	// 4c. SPACE 小写 "paper" 自动归一大写 "PAPER"；非法时区与不存在目标返回具体中文诊断文案。
	spaceUp, err := console.UpsertDigestSchedule(ctx, &tradepb.UpsertDigestScheduleReq{
		ScopeType: "SPACE", ScopeId: "paper", Enabled: true, Timezone: "Asia/Shanghai", SendTime: "09:00",
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, spaceUp.GetRetInfo().GetCode())
	require.Equal(t, "PAPER", spaceUp.GetSchedule().GetScopeId())

	badTZ, err := console.UpsertDigestSchedule(ctx, &tradepb.UpsertDigestScheduleReq{
		ScopeType: "SPACE", ScopeId: "PAPER", Enabled: true, Timezone: "Local", SendTime: "09:00",
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INVALID_PARAM, badTZ.GetRetInfo().GetCode())
	require.Contains(t, badTZ.GetRetInfo().GetMsg(), "时区")

	missingTarget, err := console.UpsertDigestSchedule(ctx, &tradepb.UpsertDigestScheduleReq{
		ScopeType: "LOGICAL_ACCOUNT", ScopeId: "la-missing", Enabled: true, Timezone: "Asia/Shanghai", SendTime: "09:00",
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INVALID_PARAM, missingTarget.GetRetInfo().GetCode())
	require.Contains(t, missingTarget.GetRetInfo().GetMsg(), "la-missing")

	// 5. 删除及重复删除返回 NOT_FOUND。
	del, err := console.DeleteDigestSchedule(ctx, &tradepb.DeleteDigestScheduleReq{ScheduleId: schedID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, del.GetRetInfo().GetCode())

	delAgain, err := console.DeleteDigestSchedule(ctx, &tradepb.DeleteDigestScheduleReq{ScheduleId: schedID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_NOT_FOUND, delAgain.GetRetInfo().GetCode())
}
