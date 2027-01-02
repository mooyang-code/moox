package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func totalEvent(id, spaceID, environment, settlementAsset, rule, action string, triggeredAt int64) RiskTotalEventRecord {
	return RiskTotalEventRecord{
		EventID: id, SpaceID: spaceID, Environment: environment, SettlementAsset: settlementAsset,
		Rule: rule, Action: action,
		Limit: "0.05", Observed: "0.06", BaseTime: 60_000, BaseEquity: "100", NetCashflow: "0", Equity: "94",
		TriggeredAt: triggeredAt,
	}
}

func TestRiskTotalSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	_, found, err := s.GetRiskTotalSettings(ctx, "crypto", "PAPER", "USDT")
	require.NoError(t, err)
	require.False(t, found)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "crypto", Environment: "PAPER", SettlementAsset: "USDT", RulesJSON: `{}`}))
		require.NoError(t, tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "crypto", Environment: "PAPER", SettlementAsset: "USDC", RulesJSON: `{"u":1}`}))
		require.NoError(t, tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "stockcn", Environment: "PAPER", SettlementAsset: "CNY", RulesJSON: `{"a":1}`}))
		return tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "crypto", Environment: "PAPER", SettlementAsset: "USDT", RulesJSON: `{"b":2}`})
	}))
	record, found, err := s.GetRiskTotalSettings(ctx, "crypto", "PAPER", "USDT")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, `{"b":2}`, record.RulesJSON, "同一空间、环境、结算币覆盖写")
	require.Equal(t, "USDT", record.SettlementAsset)

	usdcRecord, found, err := s.GetRiskTotalSettings(ctx, "crypto", "PAPER", "USDC")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, `{"u":1}`, usdcRecord.RulesJSON, "不同结算币独立存储")

	list, err := s.ListRiskTotalSettings(ctx, "crypto", "PAPER")
	require.NoError(t, err)
	require.Len(t, list, 2)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error { return tx.DeleteRiskTotalSettings("crypto", "PAPER", "USDT") }))
	_, found, err = s.GetRiskTotalSettings(ctx, "crypto", "PAPER", "USDT")
	require.NoError(t, err)
	require.False(t, found)
	usdcRecord, found, err = s.GetRiskTotalSettings(ctx, "crypto", "PAPER", "USDC")
	require.NoError(t, err)
	require.True(t, found, "删除 USDT 设置不影响同空间同环境的 USDC 设置")
	require.Equal(t, `{"u":1}`, usdcRecord.RulesJSON)
	record, found, err = s.GetRiskTotalSettings(ctx, "stockcn", "PAPER", "CNY")
	require.NoError(t, err)
	require.True(t, found, "别的空间不受影响")
	require.Equal(t, `{"a":1}`, record.RulesJSON)
}

// 全部组合触发时按（空间，环境，结算币）整批暂停仍在自动执行的策略组合：
// 已经暂停的、自主下单的、其他结算币、其他空间和环境的不动。
func TestPauseActiveStrategyLogicalAccountsByScope(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "running-usdt", "USDT运行中", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "running-usdc", "USDC运行中", "PAPER", "USDC")
	seedPortfolioLogicalAccount(t, s, "crypto", "paused-usdt", "已暂停", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "stockcn", "other", "A股组合", "PAPER", "CNY")
	seedPortfolioLogicalAccount(t, s, "crypto", "live", "实盘", "PRODUCTION", "USDT")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.ResumeLogicalAccount("crypto", "running-usdt"))
		require.NoError(t, tx.ResumeLogicalAccount("crypto", "running-usdc"))
		require.NoError(t, tx.ResumeLogicalAccount("stockcn", "other"))
		require.NoError(t, tx.ResumeLogicalAccount("crypto", "live"))
		require.NoError(t, tx.CreateLogicalAccount(LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "manual", Name: "自主下单", ControlMode: string(ControlManual),
			Environment: "PAPER", SettlementAsset: "USDT",
		}))
		return tx.PauseActiveStrategyLogicalAccounts("crypto", "PAPER", "USDC", RiskPause("USDC超限"))
	}))
	reason := func(space, id string) string {
		record, err := s.GetLogicalAccount(ctx, space, id)
		require.NoError(t, err)
		return record.PauseReason
	}
	require.Equal(t, RiskPause("USDC超限").Reason, reason("crypto", "running-usdc"))
	require.Empty(t, reason("crypto", "running-usdt"), "USDC 总风控暂停不得误停同空间同环境的 USDT 组合")
	require.Equal(t, "测试", reason("crypto", "paused-usdt"))
	require.Empty(t, reason("crypto", "manual"))
	require.Empty(t, reason("stockcn", "other"))
	require.Empty(t, reason("crypto", "live"))

	// 反向验证：暂停 USDT 分桶时仅暂停 USDT 策略组合。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.ResumeLogicalAccount("crypto", "running-usdc"))
		return tx.PauseActiveStrategyLogicalAccounts("crypto", "PAPER", "USDT", RiskPause("USDT超限"))
	}))
	require.Equal(t, RiskPause("USDT超限").Reason, reason("crypto", "running-usdt"))
	require.Empty(t, reason("crypto", "running-usdc"), "USDT 总风控暂停不得误停 USDC 组合")
}

func TestRiskTotalEventsRestrictSameSpaceEnvironmentAndSettlementAsset(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "USDT组合一", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-2", "USDT组合二", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-usdc", "USDC组合", "PAPER", "USDC")
	seedPortfolioLogicalAccount(t, s, "stockcn", "la-3", "A股组合", "PAPER", "CNY")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-4", "实盘组合", "PRODUCTION", "USDT")
	restricted := func(space, id string) bool {
		value, err := s.HasRiskRestriction(ctx, space, id)
		require.NoError(t, err)
		return value
	}

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskTotalEvent(totalEvent("t-alert", "crypto", "PAPER", "USDT", "daily_loss_amount", "ALERT", 100))
	}))
	require.False(t, restricted("crypto", "la-1"), "只告警不限制开仓")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskTotalEvent(totalEvent("t-pause", "crypto", "PAPER", "USDT", "daily_loss_ratio", "PAUSE", 200))
	}))
	require.True(t, restricted("crypto", "la-1"))
	require.True(t, restricted("crypto", "la-2"), "同一空间、环境、结算币一起限制")
	require.False(t, restricted("crypto", "la-usdc"), "同空间同环境不同结算币不受影响")
	require.False(t, restricted("stockcn", "la-3"), "别的空间不受影响")
	require.False(t, restricted("crypto", "la-4"), "别的环境不受影响")

	err := s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskTotalEvent(totalEvent("t-dup", "crypto", "PAPER", "USDT", "daily_loss_ratio", "ALERT", 300))
	})
	require.ErrorIs(t, err, ErrConflict, "同一空间、环境、结算币、规则只能有一条未解除记录")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.InsertRiskTotalEvent(totalEvent("t-usdc", "crypto", "PAPER", "USDC", "daily_loss_ratio", "PAUSE", 300)))
		require.NoError(t, tx.InsertRiskTotalEvent(totalEvent("t-prod", "crypto", "PRODUCTION", "USDT", "daily_loss_ratio", "ALERT", 300)))
		return tx.InsertRiskTotalEvent(totalEvent("t-cn", "stockcn", "PAPER", "CNY", "daily_loss_ratio", "ALERT", 300))
	}), "不同结算币、别的环境、别的空间可以有同一规则")
	require.True(t, restricted("crypto", "la-usdc"))

	events, err := s.ListRiskTotalEvents(ctx, RiskTotalEventQuery{SpaceID: "crypto", Environment: "PAPER", SettlementAsset: "USDT", ActiveOnly: true})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "t-pause", events[0].EventID, "新的在前")
	require.Equal(t, "USDT", events[0].SettlementAsset)
	all, err := s.CountRiskTotalEvents(ctx, RiskTotalEventQuery{})
	require.NoError(t, err)
	require.EqualValues(t, 5, all)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		released, err := tx.ReleaseRiskTotalEvents("crypto", "PAPER", "USDC", []string{"t-pause"}, RiskReleaseUser, "别的结算币", 400)
		require.NoError(t, err)
		require.Zero(t, released, "只解除本结算币分桶的记录")
		released, err = tx.ReleaseRiskTotalEvents("crypto", "PRODUCTION", "USDT", []string{"t-pause"}, RiskReleaseUser, "别的环境", 400)
		require.NoError(t, err)
		require.Zero(t, released, "只解除本环境的记录")
		released, err = tx.ReleaseRiskTotalEvents("stockcn", "PAPER", "CNY", []string{"t-pause"}, RiskReleaseUser, "别的空间", 400)
		require.NoError(t, err)
		require.Zero(t, released, "只解除本空间的记录")
		released, err = tx.ReleaseRiskTotalEvents("crypto", "PAPER", "USDT", []string{"t-pause", "t-pause"}, RiskReleaseUser, " 已处理 ", 500)
		require.NoError(t, err)
		require.EqualValues(t, 1, released)
		released, err = tx.ReleaseRiskTotalEvents("crypto", "PAPER", "USDT", []string{"t-alert"}, RiskReleaseDayRoll, "跨日自动结束", 600)
		require.NoError(t, err)
		require.EqualValues(t, 1, released)
		return nil
	}))
	require.False(t, restricted("crypto", "la-1"))
	require.True(t, restricted("crypto", "la-usdc"), "解除 USDT 不影响 USDC 限制")
	times, err := s.LastRiskTotalReleaseTimes(ctx, "crypto", "PAPER", "USDT")
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"daily_loss_ratio": 500}, times, "只有人工解除改变起算点")
	usdcTimes, err := s.LastRiskTotalReleaseTimes(ctx, "crypto", "PAPER", "USDC")
	require.NoError(t, err)
	require.Empty(t, usdcTimes, "不同结算币起算点独立")
	other, err := s.LastRiskTotalReleaseTimes(ctx, "stockcn", "PAPER", "CNY")
	require.NoError(t, err)
	require.Empty(t, other)
}

func TestLatestManualCashflowAtByBucket(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-usdt", "USDT组合", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-usdc", "USDC组合", "PAPER", "USDC")
	seedPortfolioLogicalAccount(t, s, "stockcn", "la-cn", "A股组合", "PAPER", "CNY")
	latest, err := s.LatestManualCashflowAtByBucket(ctx, "crypto", "PAPER", "USDC")
	require.NoError(t, err)
	require.Zero(t, latest)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "c1", LogicalAccountID: "la-usdc", Source: CashflowSourceManual,
			Asset: "USDC", Amount: "100", Value: "100", ValuationSource: ValuationManualInput, OccurredAt: 1000,
		})
	}))
	latest, err = s.LatestManualCashflowAtByBucket(ctx, "crypto", "PAPER", "USDC")
	require.NoError(t, err)
	require.Positive(t, latest)
	for _, scope := range [][3]string{
		{"crypto", "PAPER", "USDT"},
		{"crypto", "PRODUCTION", "USDC"},
		{"stockcn", "PAPER", "CNY"},
	} {
		other, err := s.LatestManualCashflowAtByBucket(ctx, scope[0], scope[1], scope[2])
		require.NoError(t, err)
		require.Zero(t, other, scope)
	}
}
