package digest

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	"github.com/mooyang-code/moox/modules/trade/internal/application/position"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"trpc.group/trpc-go/trpc-go/codec"
)

type stubPositions struct {
	byLogical map[string][]position.Position
}

func (s stubPositions) List(_ context.Context, req position.ListRequest) ([]position.Position, error) {
	return append([]position.Position(nil), s.byLogical[req.LogicalAccountID]...), nil
}

type stubMonitorSender struct {
	fn    func(ctx context.Context, spaceID, title, body string) (DeliveryResult, error)
	calls int
}

func (s *stubMonitorSender) SendDigest(ctx context.Context, spaceID, title, body string) (DeliveryResult, error) {
	s.calls++
	return s.fn(ctx, spaceID, title, body)
}

type stubGateway func(ctx context.Context, service, method string, serialization int, body []byte) ([]byte, error)

func (g stubGateway) Forward(ctx context.Context, service, method string, serialization int, body []byte) ([]byte, error) {
	return g(ctx, service, method, serialization, body)
}

func openDigestTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func TestDigestBuildRenderThresholdsAndStrictRedaction(t *testing.T) {
	ctx := context.Background()
	s := openDigestTestStore(t)
	now := time.Date(2026, 11, 20, 0, 5, 0, 0, time.UTC) // Asia/Shanghai 2026-11-20 08:05
	dayMS := int64(24 * time.Hour / time.Millisecond)

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "多头主组合",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", Name: "模拟主户",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			Environment: "PAPER", SettlementAsset: "USDT", Status: "ENABLED",
			PaperConfig: &store.PaperAccountConfigRecord{
				SpaceID: "crypto", TradingAccountID: "ta-1",
				InitialBalance: "100000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 5,
			},
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-1", Enabled: true, Priority: 1,
		}))
		require.NoError(t, tx.UpdateTradingAccountSnapshot("crypto", "ta-1", store.TradingAccountSnapshot{
			// 结算币余额与快照权益一致：日报里的总权益按余额用统一公式重算。
			Balances: []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Total: "96000", Available: "56000"}},
			Equity:   "96000", AvailableFunds: "56000", UsedMargin: "40000", MaintenanceMargin: "0", UnrealizedPnL: "0",
			ExchangeUpdatedAt: now.UnixMilli(),
		}))

		// 构造 32 天权益曲线：第 10 天冲高 120000 -> 当前回落至 96000（当前回撤 20.00%，超过 15% 阈值）。
		for d := 32; d >= 0; d-- {
			eq := "100000"
			switch {
			case d == 20:
				eq = "120000"
			case d == 7:
				eq = "100000"
			case d == 1:
				eq = "100000"
			case d == 0:
				eq = "96000"
			}
			ts := now.UnixMilli() - int64(d)*dayMS
			require.NoError(t, tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: ts, SourceTime: ts, Equity: eq,
			}))
		}
		// 写入 2 笔待核对现金流。
		for _, id := range []string{"cf-p1", "cf-p2"} {
			require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
				SpaceID: "crypto", CashflowID: id, LogicalAccountID: "la-1",
				Source: store.CashflowSourceJumpSuspect, Asset: "USDT", Amount: "1234", Value: "1234",
				ValuationSource: store.ValuationManualInput, OccurredAt: now.UnixMilli() - time.Hour.Milliseconds(),
				Status: store.CashflowStatusPendingReview, Note: "疑似跳变",
			}))
		}
		// 建一个含该组合的标签与一个空标签。
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{
			SpaceID: "crypto", TagID: "tag-main", Name: "主趋势组",
		}))
		require.NoError(t, tx.SetPortfolioTagMembers("crypto", "tag-main", []string{"la-1"}))
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{
			SpaceID: "crypto", TagID: "tag-empty", Name: "空标签",
		}))
		return nil
	}))

	perfSvc := &performanceapp.Service{
		Store:                    s,
		DrawdownWarningThreshold: 0.15,
	}
	portSvc := &portfolioapp.Service{
		Store:  s,
		Equity: &equityapp.Service{Store: s, Now: func() time.Time { return now }},
		Positions: stubPositions{byLogical: map[string][]position.Position{
			"la-1": {
				// BTC 净多头 40000 USDT，占总权益 96000 的 41.67%（超过 30% 集中度阈值）。
				{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT", Asset: "BTC", SignedQuantity: "0.8", MarkPrice: "50000"},
				// ETH 净空头 -9600 USDT，占 10.00%（不超阈值）。
				{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "ETH-USDT-SWAP", ExchangeSymbol: "ETHUSDT", Asset: "ETH", SignedQuantity: "-3.2", MarkPrice: "3000"},
			},
		}},
		ConcentrationWarningThreshold: 0.30,
	}
	svc := &Service{
		Store:       s,
		Performance: perfSvc,
		Portfolio:   portSvc,
		Now:         func() time.Time { return now },
	}

	// 1. 非脱敏模式：含总权益、1日/7日/30日收益与盈亏、回撤警告、敞口金额与集中度警告、待核对条数。
	schedFull := store.DigestScheduleRecord{
		SpaceID: "crypto", ScheduleID: "ds-1", ScopeType: store.DigestScopeLogicalAccount, ScopeID: "la-1",
		Enabled: true, Timezone: "Asia/Shanghai", SendTime: "08:00", RedactAmount: false,
	}
	title, body, err := svc.BuildDigest(ctx, schedFull, now)
	require.NoError(t, err)
	require.Contains(t, title, "MooX 资产日报")
	require.Contains(t, title, "加密货币")
	require.Contains(t, title, "多头主组合")
	require.Contains(t, title, "2026-11-20")

	require.Contains(t, body, "总权益：96,000.00 USDT")
	require.Contains(t, body, "1日收益：-4.00%（剔除出入金盈亏 -4,000.00 USDT）")
	require.Contains(t, body, "7日收益：-4.00%")
	require.Contains(t, body, "30日收益：-4.00%")
	require.Contains(t, body, "当前回撤：20.00% [警告：超过回撤阈值 15.00%]")
	require.Contains(t, body, "待核对现金流：2 笔")
	require.Contains(t, body, "BTC（多）：净敞口 +40,000.00 USDT，占权益 41.67% [警告：超过集中度阈值 30.00%]")
	require.Contains(t, body, "ETH（空）：净敞口 -9,600.00 USDT，占权益 10.00%")

	// 2. 脱敏模式：严格禁止出现任何金额、盈亏数字、敞口名义值或结算币金额，仅保留比例、警告标记与待核对笔数。
	schedRedacted := schedFull
	schedRedacted.RedactAmount = true
	_, redactedBody, err := svc.BuildDigest(ctx, schedRedacted, now)
	require.NoError(t, err)
	require.Contains(t, redactedBody, "已开启金额脱敏")
	require.Contains(t, redactedBody, "1日收益：-4.00%")
	require.Contains(t, redactedBody, "当前回撤：20.00% [警告：超过回撤阈值 15.00%]")
	require.Contains(t, redactedBody, "BTC（多）：占权益 41.67% [警告：超过集中度阈值 30.00%]")
	require.Contains(t, redactedBody, "ETH（空）：占权益 10.00%")
	require.Contains(t, redactedBody, "待核对现金流：2 笔")
	for _, forbidden := range []string{"总权益", "96,000", "96000", "4,000", "4000", "40,000", "40000", "9,600", "9600", "0.8", "3.2", "USDT", "剔除出入金盈亏"} {
		require.NotContainsf(t, redactedBody, forbidden, "脱敏日报不得泄露金额或数量片段 %q", forbidden)
	}

	// 3. SPACE 范围与 TAG（含空标签）范围均可正常渲染。
	_, spaceBody, err := svc.BuildDigest(ctx, store.DigestScheduleRecord{
		SpaceID: "crypto", ScopeType: store.DigestScopeSpace, ScopeID: "PAPER", Timezone: "Asia/Shanghai",
	}, now)
	require.NoError(t, err)
	require.Contains(t, spaceBody, "总权益：96,000.00 USDT")

	_, tagBody, err := svc.BuildDigest(ctx, store.DigestScheduleRecord{
		SpaceID: "crypto", ScopeType: store.DigestScopeTag, ScopeID: "tag-main", Timezone: "Asia/Shanghai",
	}, now)
	require.NoError(t, err)
	require.Contains(t, tagBody, "总权益：96,000.00 USDT")

	_, emptyTagBody, err := svc.BuildDigest(ctx, store.DigestScheduleRecord{
		SpaceID: "crypto", ScopeType: store.DigestScopeTag, ScopeID: "tag-empty", Timezone: "Asia/Shanghai",
	}, now)
	require.NoError(t, err)
	require.Contains(t, emptyTagBody, "当前范围内暂无组合账户")

	// 4. 无净值点数据的组合：当前回撤必须显示“暂无”而非 0.00%；超长组合名标题截断至 <=100 runes；超长中文正文按 UTF-8 字节截断至 <=3400 字节。
	longName := strings.Repeat("多策略量化组合名称", 30) // 270 runes
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-no-points", Name: longName,
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		})
	}))
	longTitle, noPtsBody, err := svc.BuildDigest(ctx, store.DigestScheduleRecord{
		SpaceID: "crypto", ScopeType: store.DigestScopeLogicalAccount, ScopeID: "la-no-points", Timezone: "Asia/Shanghai",
	}, now)
	require.NoError(t, err)
	require.LessOrEqual(t, utf8.RuneCountInString(longTitle), digestMaxTitleRunes)
	require.Contains(t, noPtsBody, "当前回撤：暂无")
	// 没有启用成员的组合：总权益是“没有”，不能显示成 0。
	require.Contains(t, noPtsBody, "总权益：暂无（没有启用成员，或有成员还没同步出有效权益）")
	require.NotContains(t, noPtsBody, "当前回撤：0.00%")

	longChinese := strings.Repeat("中文资产日报超长内容测试", 500) // 18000 UTF-8 字节
	truncated := truncateDigestBody(longChinese)
	require.True(t, utf8.ValidString(truncated))
	require.LessOrEqual(t, len(truncated), digestMaxBodyBytes, "必须按 UTF-8 字节截断满足企业微信 4096 字节上限")
	require.Contains(t, truncated, "内容过长已截断")
}

func TestDigestSchedulerRetryIdempotencyAndTriggerNow(t *testing.T) {
	ctx := context.Background()
	s := openDigestTestStore(t)
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)

	curTime := time.Date(2026, 11, 20, 7, 59, 0, 0, shanghai)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合A",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		})
	}))

	var mode string
	monitorStub := &stubMonitorSender{fn: func(_ context.Context, _, _, _ string) (DeliveryResult, error) {
		switch mode {
		case "rpc_error":
			return DeliveryResult{}, errors.New("monitor unreachable")
		case "no_channels":
			return DeliveryResult{Attempted: 0, Succeeded: 0}, nil
		case "all_failed":
			return DeliveryResult{
				Attempted: 2, Succeeded: 0,
				Results: []ChannelDeliveryResult{
					{ChannelID: "c1", ChannelType: "feishu", Success: false, ErrorMessage: "HTTP 500"},
					{ChannelID: "c2", ChannelType: "wecom", Success: false, ErrorMessage: "timeout"},
				},
			}, nil
		default:
			return DeliveryResult{
				Attempted: 2, Succeeded: 1,
				Results: []ChannelDeliveryResult{
					{ChannelID: "c1", ChannelType: "feishu", Success: true},
					{ChannelID: "c2", ChannelType: "wecom", Success: false, ErrorMessage: "HTTP 500"},
				},
			}, nil
		}
	}}

	svc := &Service{
		Store:       s,
		Performance: &performanceapp.Service{Store: s},
		Portfolio:   &portfolioapp.Service{Store: s, Positions: stubPositions{}},
		Monitor:     monitorStub,
		Now:         func() time.Time { return curTime },
	}

	sched, err := svc.UpsertSchedule(ctx, UpsertScheduleCommand{
		SpaceID: "crypto", ScopeType: store.DigestScopeLogicalAccount, ScopeID: "la-1",
		Enabled: true, Timezone: "Asia/Shanghai", SendTime: "08:00", RedactAmount: true,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(sched.ScheduleID, "ds_"))

	// 1. 07:59 未到发送时刻，跳过。
	require.NoError(t, svc.RunTick(ctx))
	require.Zero(t, monitorStub.calls)

	// 2. 08:00 RPC 失败 -> 写 last_error，不写 last_sent_date，等待下一分钟重试。
	curTime = time.Date(2026, 11, 20, 8, 0, 0, 0, shanghai)
	mode = "rpc_error"
	require.NoError(t, svc.RunTick(ctx))
	require.Equal(t, 1, monitorStub.calls)
	rec, err := s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Empty(t, rec.LastSentDate)
	require.Contains(t, rec.LastError, "monitor unreachable")

	// 3. 08:01 无日报渠道 -> 仍记错重试。
	curTime = time.Date(2026, 11, 20, 8, 1, 0, 0, shanghai)
	mode = "no_channels"
	require.NoError(t, svc.RunTick(ctx))
	rec, err = s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Empty(t, rec.LastSentDate)
	require.Contains(t, rec.LastError, ErrNoDigestChannels.Error())

	// 4. 08:02 全部渠道发送失败 -> 仍记错重试。
	curTime = time.Date(2026, 11, 20, 8, 2, 0, 0, shanghai)
	mode = "all_failed"
	require.NoError(t, svc.RunTick(ctx))
	rec, err = s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Empty(t, rec.LastSentDate)
	require.Contains(t, rec.LastError, "HTTP 500")

	// 5. 08:03 至少一个渠道送达 -> 写入当日日期并清错；08:04 不再重复发送。
	curTime = time.Date(2026, 11, 20, 8, 3, 0, 0, shanghai)
	mode = "ok"
	require.NoError(t, svc.RunTick(ctx))
	rec, err = s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, "2026-11-20", rec.LastSentDate)
	require.Empty(t, rec.LastError)

	callsBefore := monitorStub.calls
	curTime = time.Date(2026, 11, 20, 8, 4, 0, 0, shanghai)
	require.NoError(t, svc.RunTick(ctx))
	require.Equal(t, callsBefore, monitorStub.calls, "同一天成功发送后不得重复推送")

	// 6. 次日 07:30 手动试发 TriggerNow 不修改 last_sent_date，次日 08:00 定时任务照常触发。
	curTime = time.Date(2026, 11, 21, 7, 30, 0, 0, shanghai)
	trig, err := svc.TriggerNow(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, int32(2), trig.Delivery.Attempted)
	require.Equal(t, int32(1), trig.Delivery.Succeeded)
	rec, err = s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, "2026-11-20", rec.LastSentDate, "手动试发不得覆盖定时发送日期")

	curTime = time.Date(2026, 11, 21, 8, 0, 0, 0, shanghai)
	require.NoError(t, svc.RunTick(ctx))
	rec, err = s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, "2026-11-21", rec.LastSentDate)
}

func TestGatewayMonitorClientSendDigestRoundTrip(t *testing.T) {
	ctx := context.Background()
	var gotService, gotMethod string
	var gotReq monitorpb.SendDigestReq

	gw := stubGateway(func(_ context.Context, service, method string, serialization int, body []byte) ([]byte, error) {
		gotService = service
		gotMethod = method
		require.Equal(t, codec.SerializationTypeJSON, serialization)
		require.NoError(t, protojson.Unmarshal(body, &gotReq))
		rsp := &monitorpb.SendDigestRsp{
			RetInfo:   &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Attempted: 2,
			Succeeded: 2,
			Results: []*monitorpb.DigestChannelResult{
				{ChannelId: "nc_1", ChannelType: "feishu", Success: true},
				{ChannelId: "nc_2", ChannelType: "wecom", Success: true},
			},
		}
		// 使用 trpc-go 真实注册的 JSONPBSerialization 编码响应，锁死线协议往返兼容性。
		return codec.GetSerializer(codec.SerializationTypeJSON).Marshal(rsp)
	})

	client := NewGatewayMonitorClient(gw)
	res, err := client.SendDigest(ctx, "crypto", "MooX 日报", "正文内容")
	require.NoError(t, err)
	require.Equal(t, monitorServiceName, gotService)
	require.Equal(t, sendDigestMethod, gotMethod)
	require.Equal(t, "crypto", gotReq.GetSpaceId())
	require.Equal(t, "MooX 日报", gotReq.GetTitle())
	require.Equal(t, "正文内容", gotReq.GetMarkdownBody())
	require.Equal(t, int32(2), res.Attempted)
	require.Equal(t, int32(2), res.Succeeded)
	require.Len(t, res.Results, 2)
	require.Equal(t, "nc_1", res.Results[0].ChannelID)

	// Monitor 返回业务失败码时返回清晰错误。
	failClient := NewGatewayMonitorClient(stubGateway(func(_ context.Context, _, _ string, _ int, _ []byte) ([]byte, error) {
		rsp := &monitorpb.SendDigestRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: "日报标题不能为空"},
		}
		return codec.GetSerializer(codec.SerializationTypeJSON).Marshal(rsp)
	}))
	_, err = failClient.SendDigest(ctx, "crypto", "", "正文")
	require.ErrorContains(t, err, "日报标题不能为空")
}

// 保存计划时已过当天发送时刻：从明天开始发，不会在一分钟内补发一份；持续失败时同样的原因只记一次。
func TestDigestScheduleSavedAfterSendTimeStartsTomorrowAndErrorDedup(t *testing.T) {
	ctx := context.Background()
	s := openDigestTestStore(t)
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合A",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		})
	}))

	curTime := time.Date(2026, 11, 20, 20, 0, 0, 0, shanghai)
	noChannels := true
	monitorStub := &stubMonitorSender{fn: func(_ context.Context, _, _, _ string) (DeliveryResult, error) {
		if noChannels {
			return DeliveryResult{}, nil
		}
		return DeliveryResult{Attempted: 1, Succeeded: 1, Results: []ChannelDeliveryResult{{ChannelID: "c1", Success: true}}}, nil
	}}
	svc := &Service{
		Store:       s,
		Performance: &performanceapp.Service{Store: s},
		Portfolio:   &portfolioapp.Service{Store: s, Positions: stubPositions{}},
		Monitor:     monitorStub,
		Now:         func() time.Time { return curTime },
	}

	// 20:00 新建一条 08:00 的计划：今天记为已发，不补发。
	sched, err := svc.UpsertSchedule(ctx, UpsertScheduleCommand{
		SpaceID: "crypto", ScopeType: store.DigestScopeLogicalAccount, ScopeID: "la-1",
		Enabled: true, Timezone: "Asia/Shanghai", SendTime: "08:00",
	})
	require.NoError(t, err)
	require.Equal(t, "2026-11-20", sched.LastSentDate)
	require.NoError(t, svc.RunTick(ctx))
	require.Zero(t, monitorStub.calls)

	// 停用的计划保存时不动发送日期；之后在发送时刻之后重新启用，同样从明天开始。
	curTime = time.Date(2026, 11, 21, 7, 0, 0, 0, shanghai)
	sched, err = svc.UpsertSchedule(ctx, UpsertScheduleCommand{
		SpaceID: "crypto", ScheduleID: sched.ScheduleID, ScopeType: store.DigestScopeLogicalAccount, ScopeID: "la-1",
		Enabled: false, Timezone: "Asia/Shanghai", SendTime: "08:00",
	})
	require.NoError(t, err)
	require.Equal(t, "2026-11-20", sched.LastSentDate)
	curTime = time.Date(2026, 11, 21, 9, 0, 0, 0, shanghai)
	sched, err = svc.UpsertSchedule(ctx, UpsertScheduleCommand{
		SpaceID: "crypto", ScheduleID: sched.ScheduleID, ScopeType: store.DigestScopeLogicalAccount, ScopeID: "la-1",
		Enabled: true, Timezone: "Asia/Shanghai", SendTime: "08:00",
	})
	require.NoError(t, err)
	require.Equal(t, "2026-11-21", sched.LastSentDate)

	// 第三天 08:00 没有日报渠道：每分钟都会重试，但同样的原因只写一次库。
	curTime = time.Date(2026, 11, 22, 8, 0, 0, 0, shanghai)
	require.NoError(t, svc.RunTick(ctx))
	first, err := s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, ErrNoDigestChannels.Error(), first.LastError)
	curTime = time.Date(2026, 11, 22, 8, 1, 0, 0, shanghai)
	require.NoError(t, svc.RunTick(ctx))
	second, err := s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, 2, monitorStub.calls)
	require.Equal(t, first.UpdatedAt, second.UpdatedAt)

	// 渠道配好后当天照常发出。
	noChannels = false
	curTime = time.Date(2026, 11, 22, 8, 2, 0, 0, shanghai)
	require.NoError(t, svc.RunTick(ctx))
	sent, err := s.ReadOnly().GetDigestSchedule(ctx, "crypto", sched.ScheduleID)
	require.NoError(t, err)
	require.Equal(t, "2026-11-22", sent.LastSentDate)
	require.Empty(t, sent.LastError)
}
