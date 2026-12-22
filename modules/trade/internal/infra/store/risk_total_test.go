package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func totalEvent(id, spaceID, environment, rule, action string, triggeredAt int64) RiskTotalEventRecord {
	return RiskTotalEventRecord{
		EventID: id, SpaceID: spaceID, Environment: environment, Rule: rule, Action: action,
		Limit: "0.05", Observed: "0.06", BaseTime: 60_000, BaseEquity: "100", NetCashflow: "0", Equity: "94",
		TriggeredAt: triggeredAt,
	}
}

func TestRiskTotalSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	_, found, err := s.GetRiskTotalSettings(ctx, "crypto", "PAPER")
	require.NoError(t, err)
	require.False(t, found)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "crypto", Environment: "PAPER", RulesJSON: `{}`}))
		require.NoError(t, tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "stockcn", Environment: "PAPER", RulesJSON: `{"a":1}`}))
		return tx.PutRiskTotalSettings(RiskTotalSettingsRecord{SpaceID: "crypto", Environment: "PAPER", RulesJSON: `{"b":2}`})
	}))
	record, found, err := s.GetRiskTotalSettings(ctx, "crypto", "PAPER")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, `{"b":2}`, record.RulesJSON, "同一空间、环境覆盖写")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error { return tx.DeleteRiskTotalSettings("crypto", "PAPER") }))
	_, found, err = s.GetRiskTotalSettings(ctx, "crypto", "PAPER")
	require.NoError(t, err)
	require.False(t, found)
	record, found, err = s.GetRiskTotalSettings(ctx, "stockcn", "PAPER")
	require.NoError(t, err)
	require.True(t, found, "别的空间不受影响")
	require.Equal(t, `{"a":1}`, record.RulesJSON)
}

// 全部组合触发时按空间、环境整批暂停仍在自动执行的策略组合：已经暂停的、自主下单的、其他空间和环境的不动。
func TestPauseActiveStrategyLogicalAccountsByScope(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "running", "运行中", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "paused", "已暂停", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "stockcn", "other", "A股组合", "PAPER", "CNY")
	seedPortfolioLogicalAccount(t, s, "crypto", "live", "实盘", "PRODUCTION", "USDT")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.ResumeLogicalAccount("crypto", "running"))
		require.NoError(t, tx.ResumeLogicalAccount("stockcn", "other"))
		require.NoError(t, tx.ResumeLogicalAccount("crypto", "live"))
		require.NoError(t, tx.CreateLogicalAccount(LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "manual", Name: "自主下单", ControlMode: string(ControlManual),
			Environment: "PAPER", SettlementAsset: "USDT",
		}))
		return tx.PauseActiveStrategyLogicalAccounts("crypto", "PAPER", RiskPause("测试"))
	}))
	reason := func(space, id string) string {
		record, err := s.GetLogicalAccount(ctx, space, id)
		require.NoError(t, err)
		return record.PauseReason
	}
	require.Equal(t, RiskPause("测试").Reason, reason("crypto", "running"))
	require.Equal(t, "测试", reason("crypto", "paused"))
	require.Empty(t, reason("crypto", "manual"))
	require.Empty(t, reason("stockcn", "other"))
	require.Empty(t, reason("crypto", "live"))
}

func TestRiskTotalEventsRestrictSameSpaceAndEnvironment(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-2", "组合二", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "stockcn", "la-3", "A股组合", "PAPER", "CNY")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-4", "实盘组合", "PRODUCTION", "USDT")
	restricted := func(space, id string) bool {
		value, err := s.HasRiskRestriction(ctx, space, id)
		require.NoError(t, err)
		return value
	}

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskTotalEvent(totalEvent("t-alert", "crypto", "PAPER", "daily_loss_amount", "ALERT", 100))
	}))
	require.False(t, restricted("crypto", "la-1"), "只告警不限制开仓")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskTotalEvent(totalEvent("t-pause", "crypto", "PAPER", "daily_loss_ratio", "PAUSE", 200))
	}))
	require.True(t, restricted("crypto", "la-1"))
	require.True(t, restricted("crypto", "la-2"), "同一空间、环境一起限制")
	require.False(t, restricted("stockcn", "la-3"), "别的空间不受影响")
	require.False(t, restricted("crypto", "la-4"), "别的环境不受影响")

	err := s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskTotalEvent(totalEvent("t-dup", "crypto", "PAPER", "daily_loss_ratio", "ALERT", 300))
	})
	require.ErrorIs(t, err, ErrConflict, "同一空间、环境、规则只能有一条未解除记录")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.InsertRiskTotalEvent(totalEvent("t-prod", "crypto", "PRODUCTION", "daily_loss_ratio", "ALERT", 300)))
		return tx.InsertRiskTotalEvent(totalEvent("t-cn", "stockcn", "PAPER", "daily_loss_ratio", "ALERT", 300))
	}), "别的环境、别的空间可以有同一规则")

	events, err := s.ListRiskTotalEvents(ctx, RiskTotalEventQuery{SpaceID: "crypto", Environment: "PAPER", ActiveOnly: true})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "t-pause", events[0].EventID, "新的在前")
	require.Equal(t, "crypto", events[0].SpaceID)
	all, err := s.CountRiskTotalEvents(ctx, RiskTotalEventQuery{})
	require.NoError(t, err)
	require.EqualValues(t, 4, all)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		released, err := tx.ReleaseRiskTotalEvents("crypto", "PRODUCTION", []string{"t-pause"}, RiskReleaseUser, "别的环境", 400)
		require.NoError(t, err)
		require.Zero(t, released, "只解除本环境的记录")
		released, err = tx.ReleaseRiskTotalEvents("stockcn", "PAPER", []string{"t-pause"}, RiskReleaseUser, "别的空间", 400)
		require.NoError(t, err)
		require.Zero(t, released, "只解除本空间的记录")
		released, err = tx.ReleaseRiskTotalEvents("crypto", "PAPER", []string{"t-pause", "t-pause"}, RiskReleaseUser, " 已处理 ", 500)
		require.NoError(t, err)
		require.EqualValues(t, 1, released)
		released, err = tx.ReleaseRiskTotalEvents("crypto", "PAPER", []string{"t-alert"}, RiskReleaseDayRoll, "跨日自动结束", 600)
		require.NoError(t, err)
		require.EqualValues(t, 1, released)
		return nil
	}))
	require.False(t, restricted("crypto", "la-1"))
	times, err := s.LastRiskTotalReleaseTimes(ctx, "crypto", "PAPER")
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"daily_loss_ratio": 500}, times, "只有人工解除改变起算点")
	other, err := s.LastRiskTotalReleaseTimes(ctx, "stockcn", "PAPER")
	require.NoError(t, err)
	require.Empty(t, other)
}

func TestLatestManualCashflowAtByEnvironment(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "stockcn", "la-2", "A股组合", "PAPER", "CNY")
	latest, err := s.LatestManualCashflowAtByEnvironment(ctx, "stockcn", "PAPER")
	require.NoError(t, err)
	require.Zero(t, latest)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertCashflow(CashflowRecord{
			SpaceID: "stockcn", CashflowID: "c1", LogicalAccountID: "la-2", Source: CashflowSourceManual,
			Asset: "CNY", Amount: "100", Value: "100", ValuationSource: ValuationManualInput, OccurredAt: 1000,
		})
	}))
	latest, err = s.LatestManualCashflowAtByEnvironment(ctx, "stockcn", "PAPER")
	require.NoError(t, err)
	require.Positive(t, latest)
	for _, scope := range [][2]string{{"stockcn", "PRODUCTION"}, {"crypto", "PAPER"}} {
		other, err := s.LatestManualCashflowAtByEnvironment(ctx, scope[0], scope[1])
		require.NoError(t, err)
		require.Zero(t, other, scope)
	}
}
