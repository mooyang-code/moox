package bootstrap

import (
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/subjectsync"
	"github.com/mooyang-code/moox/modules/collector/internal/tradingstatus"
	"github.com/stretchr/testify/require"
)

type stubLister []marketdata.Instrument

func (l stubLister) List(context.Context) ([]marketdata.Instrument, error) { return l, nil }

// 按各市场 market.yaml 组装交易状态任务：股票三个市场走腾讯；crypto 的现货、永续按币安、OKX 各一组，
// 只判定自己来源的标签，只在开关打开时装。
func TestTradingStatusJobsFollowMarketConfigs(t *testing.T) {
	listers := subjectsync.Listers{}
	runner, err := newTradingStatusRunner(nil, listers, nil, false)
	require.NoError(t, err)
	jobs := map[string]tradingstatus.Job{}
	for _, job := range runner.Jobs {
		jobs[job.SpaceID+"/"+job.MarketType] = job
	}
	require.Len(t, jobs, 3, "crypto 关掉时只有股票")
	require.Equal(t, "5 9,12 * * 1-5", jobs["stockcn/equity"].Cron)
	require.Equal(t, "Asia/Shanghai", jobs["stockcn/equity"].Timezone)
	require.Equal(t, tradingstatus.TencentSource{Client: jobs["stockcn/equity"].Source.(tradingstatus.TencentSource).Client, Market: tradingstatus.MarketCN}, jobs["stockcn/equity"].Source)
	require.Equal(t, tradingstatus.MarketHK, jobs["stockhk/equity"].Source.(tradingstatus.TencentSource).Market)
	require.Equal(t, "America/New_York", jobs["stockus/equity"].Timezone)

	_, err = newTradingStatusRunner(nil, listers, nil, true)
	require.ErrorContains(t, err, "没有 binance spot 的标的列表", "开着 crypto 却没有交易所 lister 要报错")

	for _, marketType := range []string{"spot", "swap"} {
		listers[subjectsync.ListerKey{MarketID: "crypto", Source: "binance", InstrumentType: marketType}] = stubLister{
			{SubjectID: "BTCUSDT", TradingStatus: marketdata.InstrumentTrading},
		}
		listers[subjectsync.ListerKey{MarketID: "crypto", Source: "okx", InstrumentType: marketType}] = stubLister{
			{SubjectID: "BTC-USDT", TradingStatus: marketdata.InstrumentTrading}, {SubjectID: "SUS-USDT", TradingStatus: "suspend"},
		}
	}
	runner, err = newTradingStatusRunner(nil, listers, nil, true)
	require.NoError(t, err)
	crypto := map[string]tradingstatus.Job{}
	for _, job := range runner.Jobs {
		if job.SpaceID == "crypto" {
			crypto[job.TagSource+"-"+job.MarketType] = job
		}
	}
	require.Len(t, crypto, 4)
	require.Equal(t, "25 * * * *", crypto["binance-spot"].Cron)
	require.IsType(t, tradingstatus.BinanceSource{}, crypto["binance-swap"].Source)
	require.Equal(t, "27 * * * *", crypto["okx-swap"].Cron, "与币安的第 25 分错开")
	okx, ok := crypto["okx-spot"].Source.(tradingstatus.OKXSource)
	require.True(t, ok)
	out, err := okx.Check(context.Background(), []string{"BTC-USDT", "SUS-USDT", "BTCUSDT"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"BTC-USDT": tradingstatus.Trading, "SUS-USDT": tradingstatus.Suspended}, out, "OKX 的任务读 OKX 的 lister，币安的标的不在其中")
}
