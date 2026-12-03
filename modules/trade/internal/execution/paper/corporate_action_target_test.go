package paper

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type caHolding = struct {
	qty   string
	price string
	at    time.Time
}

func caSplitMarket() *fakeCorporateActionMarket {
	return &fakeCorporateActionMarket{
		snapshots: map[string]execution.CorporateActionSnapshot{
			"301688.XSHE": {PrevClose: shared.MustDecimal("20.00"), QuoteTime: beijingTime("2026-12-02 09:15:03")},
		},
		prevCloses: map[string]execution.PrevDailyClose{
			"301688.XSHE": {TradeDate: "2026-12-01", Price: shared.MustDecimal("40.00")},
		},
	}
}

// 重启（新 Adapter、内存进度清空）后再跑一次：不重复调整持仓，也不重复放大目标。
func TestPaperCorporateActionsRestartDoesNotRescaleTarget(t *testing.T) {
	db, account := seedASharePaperAccount(t, map[string]caHolding{"301688.XSHE": {qty: "500", price: "40", at: beijingTime("2026-12-01 10:00:00")}})
	seedCorporateActionTarget(t, db, []string{account.TradingAccountID}, []store.InstrumentQuantity{{InstrumentID: "301688.XSHE", Quantity: "1500"}}, map[string]string{"301688.XSHE": "40"})
	now := beijingTime("2026-12-02 09:18:00")
	market := caSplitMarket()
	a1 := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	n, err := a1.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, map[string]string{"301688.XSHE": "3000"}, currentTargetQuantities(t, db))
	// 同一会话下一分钟重跑
	now = now.Add(time.Minute)
	n, err = a1.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, n)
	// 进程重启：内存进度清空
	a2 := &Adapter{Account: account, Store: db, MarketData: market, Now: func() time.Time { return now }}
	n, err = a2.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, n)
	require.Equal(t, map[string]string{"301688.XSHE": "3000"}, currentTargetQuantities(t, db))
	// 绕过内存进度直接再调一次存储层：已调交易日与调整记录主键防重，目标也不再放大
	_, applied, err := db.ApplyPaperCorporateAction(context.Background(), store.PaperCorporateActionApply{
		SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID, InstrumentID: "301688.XSHE",
		TradeDate: "2026-12-02", PrevCloseDate: "2026-12-01", PrevClose: shared.MustDecimal("40"), ExRefPrice: shared.MustDecimal("20"),
		AdjustedAt: now,
	})
	require.NoError(t, err)
	require.False(t, applied)
	require.Equal(t, map[string]string{"301688.XSHE": "3000"}, currentTargetQuantities(t, db))
}

// 已过有效期或已过期的目标不改；已收敛、已阻塞的目标被唤醒时会重新收敛，照样放大。
func TestPaperCorporateActionsScalesOnlyUnexpiredTargets(t *testing.T) {
	cases := []struct {
		name, sql string
		want      string
	}{
		{"valid_until 已过", "UPDATE t_logical_account_targets SET c_valid_until = ?", "1500"},
		{"EXPIRED", "UPDATE t_logical_account_targets SET c_status = 'EXPIRED'", "1500"},
		{"CONVERGED", "UPDATE t_logical_account_targets SET c_status = 'CONVERGED'", "3000"},
		{"BLOCKED", "UPDATE t_logical_account_targets SET c_status = 'BLOCKED'", "3000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, account := seedASharePaperAccount(t, map[string]caHolding{"301688.XSHE": {qty: "500", price: "40", at: beijingTime("2026-12-01 10:00:00")}})
			seedCorporateActionTarget(t, db, []string{account.TradingAccountID}, []store.InstrumentQuantity{{InstrumentID: "301688.XSHE", Quantity: "1500"}}, map[string]string{"301688.XSHE": "40"})
			if tc.name == "valid_until 已过" {
				require.NoError(t, db.DBForTest().Exec(tc.sql, beijingTime("2026-12-02 09:00:00").UnixMilli()).Error)
			} else {
				require.NoError(t, db.DBForTest().Exec(tc.sql).Error)
			}
			now := beijingTime("2026-12-02 09:18:00")
			a := &Adapter{Account: account, Store: db, MarketData: caSplitMarket(), Now: func() time.Time { return now }}
			n, err := a.AdjustCorporateActions(context.Background())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Equal(t, map[string]string{"301688.XSHE": tc.want}, currentTargetQuantities(t, db))
		})
	}
}

// 目标历史的参考价不是对象形状（解析不了）：跳过这个目标，不能把持仓调整一起回滚。
func TestPaperCorporateActionsSkipsTargetWithUnreadableHistory(t *testing.T) {
	db, account := seedASharePaperAccount(t, map[string]caHolding{"301688.XSHE": {qty: "500", price: "40", at: beijingTime("2026-12-01 10:00:00")}})
	seedCorporateActionTarget(t, db, []string{account.TradingAccountID}, []store.InstrumentQuantity{{InstrumentID: "301688.XSHE", Quantity: "1500"}}, map[string]string{"301688.XSHE": "40"})
	require.NoError(t, db.DBForTest().Exec(`UPDATE t_logical_account_target_history SET c_reference_prices_json = '{"301688.XSHE":"40"}'`).Error)
	now := beijingTime("2026-12-02 09:18:00")
	a := &Adapter{Account: account, Store: db, MarketData: caSplitMarket(), Now: func() time.Time { return now }}
	n, err := a.AdjustCorporateActions(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n, "目标历史解析不了只跳过放大目标，持仓照常调整")
	bal, err := db.GetPaperBalanceSnapshot(context.Background(), account.SpaceID, account.TradingAccountID)
	require.NoError(t, err)
	require.Equal(t, "1000", bal.Totals["301688.XSHE"].String())
	require.Equal(t, map[string]string{"301688.XSHE": "1500"}, currentTargetQuantities(t, db))
}
