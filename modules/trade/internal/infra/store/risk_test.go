package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRiskSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	_, found, err := s.GetRiskSettings(ctx, "crypto", "")
	require.NoError(t, err)
	require.False(t, found)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.PutRiskSettings(RiskSettingsRecord{SpaceID: "crypto", RulesJSON: `{"drawdown":{"enabled":false}}`}))
		require.NoError(t, tx.PutRiskSettings(RiskSettingsRecord{SpaceID: "crypto", RulesJSON: `{}`}))
		return tx.PutRiskSettings(RiskSettingsRecord{SpaceID: "crypto", LogicalAccountID: "la-1", RulesJSON: `{}`})
	}))
	record, found, err := s.GetRiskSettings(ctx, "crypto", "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, `{}`, record.RulesJSON, "同一行覆盖写")
	records, err := s.ListRiskSettings(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, records, 2)
	all, err := s.ListRiskSettings(ctx, "")
	require.NoError(t, err)
	require.Len(t, all, 2)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error { return tx.DeleteRiskSettings("crypto", "la-1") }))
	_, found, err = s.GetRiskSettings(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.False(t, found)
}

func riskEvent(id, rule, action string, triggeredAt int64) RiskEventRecord {
	return RiskEventRecord{
		SpaceID: "crypto", EventID: id, LogicalAccountID: "la-1", Rule: rule, Action: action,
		Limit: "0.05", Observed: "0.06", BaseTime: 60_000, BaseEquity: "100", NetCashflow: "0", Equity: "94",
		TriggeredAt: triggeredAt,
	}
}

func TestRiskEventsRestrictionAndRelease(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskEvent(riskEvent("e-alert", "daily_loss_ratio", "ALERT", 100))
	}))
	restricted, err := s.HasRiskRestriction(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.False(t, restricted, "只告警不限制开仓")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskEvent(riskEvent("e-pause", "drawdown", "PAUSE", 200))
	}))
	restricted, err = s.HasRiskRestriction(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.True(t, restricted)

	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertRiskEvent(riskEvent("e-dup", "drawdown", "ALERT", 300))
	})
	require.ErrorIs(t, err, ErrConflict)

	events, err := s.ListRiskEvents(ctx, RiskEventQuery{SpaceID: "crypto", ActiveOnly: true})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "e-pause", events[0].EventID, "新的在前")
	require.True(t, events[0].Restricting())
	require.False(t, events[1].Restricting())

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		released, err := tx.ReleaseRiskEvents("crypto", "la-1", []string{"e-pause", "e-pause", "missing"}, RiskReleaseUser, " 已处理 ", 400)
		require.NoError(t, err)
		require.Equal(t, int64(1), released)
		released, err = tx.ReleaseRiskEvents("crypto", "la-1", []string{"e-pause"}, RiskReleaseUser, "", 500)
		require.NoError(t, err)
		require.Zero(t, released, "已解除的不重复解除")
		released, err = tx.ReleaseRiskEvents("crypto", "la-1", []string{"e-alert"}, RiskReleaseDayRoll, "", 450)
		require.NoError(t, err)
		require.Equal(t, int64(1), released)
		return nil
	}))
	record, err := s.GetRiskEvent(ctx, "crypto", "e-pause")
	require.NoError(t, err)
	require.Equal(t, int64(400), record.ReleasedAt)
	require.Equal(t, RiskReleaseUser, record.ReleaseSource)
	require.Equal(t, "已处理", record.ReleaseNote)

	restricted, err = s.HasRiskRestriction(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.False(t, restricted)

	times, err := s.LastRiskReleaseTimes(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"drawdown": 400}, times, "只有人工解除改变起算点")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		_, err := tx.ReleaseRiskEvents("crypto", "la-1", []string{"x"}, "OTHER", "", 1)
		require.ErrorIs(t, err, ErrInvalidRecord)
		return nil
	}))
}

func TestLatestManualCashflowAt(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	latest, err := s.LatestManualCashflowAt(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Zero(t, latest)

	insert := func(id, source string) {
		require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
			return tx.InsertCashflow(CashflowRecord{
				SpaceID: "crypto", CashflowID: id, LogicalAccountID: "la-1", Source: source,
				Asset: "USDT", Amount: "10", Value: "10", ValuationSource: ValuationManualInput, OccurredAt: 60_000,
			})
		}))
	}
	insert("cf-join", CashflowSourceMemberJoin)
	latest, err = s.LatestManualCashflowAt(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Zero(t, latest, "结构性现金流不算手工")

	before := time.Now().UnixMilli()
	insert("cf-manual", CashflowSourceManual)
	latest, err = s.LatestManualCashflowAt(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, latest, before-1000)

	// 人工改过状态的结构性现金流也算：它改变了净值。
	// 把两行的时间都拨回过去：同一毫秒内插入又更新的话，修改时间会和创建时间相同。
	require.NoError(t, s.db.Exec(`UPDATE t_cashflows SET c_ctime = 1, c_mtime = 2 WHERE c_cashflow_id = 'cf-manual'`).Error)
	require.NoError(t, s.db.Exec(`UPDATE t_cashflows SET c_ctime = 1, c_mtime = 1 WHERE c_cashflow_id = 'cf-join'`).Error)
	ignored := CashflowStatusIgnored
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		_, err := tx.UpdateCashflow("crypto", "cf-join", &ignored, nil)
		return err
	}))
	updated, err := s.LatestManualCashflowAt(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, updated, before-1000)
}

func TestEquityPointDegradedFlagAndLatestAtOrBefore(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	put := func(bucket int64, equity string, degraded bool) {
		require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
			return tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
				SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: bucket, Equity: equity,
				AvailableFunds: "0", UsedMargin: "0", SourceTime: bucket, Degraded: degraded,
			})
		}))
	}
	put(60_000, "100", true)
	put(120_000, "101", false)
	put(180_000, "102", true)
	point, found, err := s.LatestEquityPointAtOrBefore(ctx, "crypto", "la-1", 150_000)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(120_000), point.BucketTime)
	require.False(t, point.Degraded)
	_, found, err = s.LatestEquityPointAtOrBefore(ctx, "crypto", "la-1", 30_000)
	require.NoError(t, err)
	require.False(t, found)
	latest, err := s.ListLogicalAccountEquityPointsLatest(ctx, "crypto", "la-1", 0, 2)
	require.NoError(t, err)
	require.Len(t, latest, 2)
	require.Equal(t, "102", latest[0].Equity)
	require.True(t, latest[0].Degraded)

	// 降采样只删行，留下的点保留自己的降级标记。
	_, err = s.DownsampleEquityPoints(ctx, time.UnixMilli(180_000).Add(8*24*time.Hour), 100)
	require.NoError(t, err)
	points, err := s.ListLogicalAccountEquityPoints(ctx, "crypto", "la-1", 0, 0)
	require.NoError(t, err)
	require.Len(t, points, 1)
	require.True(t, points[0].Degraded)
}
