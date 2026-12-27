package rpc

import (
	"context"
	"testing"
	"time"

	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

// 收益拆解的区间对齐到整点：起点向前取整，终点延到所在小时末（含整点终点所在的那一小时）。
func TestAlignPnlWindow(t *testing.T) {
	at := func(hour, minute int) time.Time { return time.Date(2026, 11, 22, hour, minute, 0, 0, time.UTC) }
	start, end := alignPnlWindow(at(8, 25), at(15, 40))
	require.Equal(t, at(8, 0), start)
	require.Equal(t, at(16, 0).Add(-time.Millisecond), end)
	start, end = alignPnlWindow(at(8, 0), at(15, 0))
	require.Equal(t, at(8, 0), start)
	require.Equal(t, at(16, 0).Add(-time.Millisecond), end)
}

// 成交成本随收益拆解返回：滑点保留两位，只有挂单时不传；只有生产环境的实盘 live 为真。
func TestSummarizeAccountPnlExecutionCosts(t *testing.T) {
	env := newPairEnv(t)
	env.fill("account-a", "ANUU", "BUY", "1", "40", daysAgo(1))
	env.fill("account-a", "ANT", "SELL", "1", "160", daysAgo(1))
	req := &tradepb.SummarizeAccountPnlReq{LogicalAccountId: "logical-1"}
	costs := func(statements ...string) []*tradepb.ExecutionCost {
		t.Helper()
		for _, statement := range statements {
			env.exec(statement)
		}
		rsp, err := env.server.SummarizeAccountPnl(spacecontext.WithSpaceID(context.Background(), "space-1"), req)
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
		return rsp.GetExecutionCosts()
	}
	require.Empty(t, costs(), "人工单不算")

	env.exec(`UPDATE t_trade_orders SET c_owner_type = 'TARGET', c_instance_id = 'i', c_submitted_at = ?, c_filled_quantity = '3', c_average_price = '100', c_reference_price = '99'`, daysAgo(1).UnixMilli())
	env.exec(`UPDATE t_trade_orders SET c_market_type = 'spot', c_order_type = 'LIMIT', c_limit_price = '100', c_time_in_force = 'GTC' WHERE c_side = 'SELL'`)
	paper := costs()
	require.Len(t, paper, 2)
	require.Equal(t, "spot", paper[0].GetMarketType())
	require.Nil(t, paper[0].SlippageBps)
	require.Equal(t, []string{"swap", "300.00", "0.00", "101.01"}, []string{paper[1].GetMarketType(), paper[1].GetNotional(), paper[1].GetMakerNotional(), paper[1].GetSlippageBps()})
	require.InDelta(t, daysAgo(1).UnixMilli(), paper[1].GetFirstOrderAt(), 60_000)
	require.False(t, paper[1].GetLive())

	require.False(t, costs(`UPDATE t_logical_accounts SET c_environment = 'TESTNET'`)[0].GetLive(), "测试网的盘口是假的")
	require.True(t, costs(`UPDATE t_logical_accounts SET c_environment = 'PRODUCTION'`)[0].GetLive())

	req = &tradepb.SummarizeAccountPnlReq{TradingAccountId: "account-a"}
	require.False(t, costs()[0].GetLive(), "按执行账户查时看账户自己的环境")
	live := `UPDATE t_trading_accounts SET c_execution_mode = 'LIVE', c_credential_secret_id = 'secret', c_live_environment = `
	require.False(t, costs(live + `'TESTNET'`)[0].GetLive())
	require.True(t, costs(live + `'PRODUCTION'`)[0].GetLive())
}
