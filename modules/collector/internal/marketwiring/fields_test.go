package marketwiring

import (
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/stretchr/testify/require"
)

// 资金费率是行情源目录里的附加字段：币安永续有来源，现货与 A 股没有；资金费率缓存在进程内只有一份，推送与拉取共用。
func TestFundingRateFieldComesFromTheSourceCatalog(t *testing.T) {
	offers := FieldOffers()
	offer, ok := offers.Find("crypto", "swap", "binance", "funding_rate")
	require.True(t, ok)
	require.Equal(t, "binance", offer.ProviderID)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, offer.Spec.Frequencies)
	countOffer, ok := offers.Find("crypto", "swap", "binance", "funding_count")
	require.True(t, ok)
	require.Equal(t, "binance", countOffer.ProviderID)
	require.Equal(t, marketdata.FieldTypeInt, countOffer.Spec.Type)
	require.Equal(t, "zero", countOffer.Spec.Fill)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, countOffer.Spec.Frequencies)
	_, ok = offers.Find("crypto", "swap", "okx", "funding_rate")
	require.False(t, ok, "币安的资金费率只给币安的任务")
	_, ok = offers.Find("crypto", "swap", "okx", "funding_count")
	require.False(t, ok, "币安的资金费结算次数只给币安的任务")
	for _, fieldID := range []string{
		"premium_index", "mark_basis",
		"open_interest", "oi_value",
		"ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio",
	} {
		bnOffer, ok := offers.Find("crypto", "swap", "binance", fieldID)
		require.True(t, ok, "币安永续应提供 %s", fieldID)
		require.Equal(t, "binance", bnOffer.ProviderID)
		require.Equal(t, marketdata.FieldTypeDouble, bnOffer.Spec.Type)
		require.Equal(t, "prev", bnOffer.Spec.Fill)
		require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, bnOffer.Spec.Frequencies)

		okxOffer, ok := offers.Find("crypto", "swap", "okx", fieldID)
		require.True(t, ok, "OKX 永续应提供 %s", fieldID)
		require.Equal(t, "okx", okxOffer.ProviderID)
		require.Equal(t, marketdata.FieldTypeDouble, okxOffer.Spec.Type)
		require.Equal(t, "prev", okxOffer.Spec.Fill)
		require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, okxOffer.Spec.Frequencies)

		_, ok = offers.Find("crypto", "spot", "binance", fieldID)
		require.False(t, ok, "币安现货不提供 %s", fieldID)
		_, ok = offers.Find("crypto", "spot", "okx", fieldID)
		require.False(t, ok, "OKX 现货不提供 %s", fieldID)
		_, ok = offers.Find("stockcn", "equity", "eastmoney-equity", fieldID)
		require.False(t, ok)
	}
	_, ok = offers.Find("crypto", "spot", "binance", "funding_rate")
	require.False(t, ok, "现货实例不提供资金费率")
	_, ok = offers.Find("crypto", "spot", "binance", "funding_count")
	require.False(t, ok, "现货实例不提供资金费结算次数")
	_, ok = offers.Find("stockcn", "equity", "eastmoney-equity", "funding_rate")
	require.False(t, ok)

	for _, takerID := range []string{"taker_buy_volume", "taker_buy_quote_volume"} {
		for _, inst := range []string{"spot", "swap"} {
			bnTaker, ok := offers.Find("crypto", inst, "binance", takerID)
			require.True(t, ok, "币安 %s 应提供 %s", inst, takerID)
			require.Equal(t, "binance", bnTaker.ProviderID)
			require.Equal(t, marketdata.FieldTypeDouble, bnTaker.Spec.Type)
			require.Equal(t, "zero", bnTaker.Spec.Fill)

			_, ok = offers.Find("crypto", inst, "okx", takerID)
			require.False(t, ok, "OKX %s 不提供币安专属字段 %s", inst, takerID)
		}
		_, ok = offers.Find("stockcn", "equity", "eastmoney-equity", takerID)
		require.False(t, ok, "股票市场不提供 %s", takerID)
	}

	swapMarket := marketfetch.PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"}
	swap := FundingCacheForMarket(swapMarket)
	require.NotNil(t, swap)
	swapMarket.SourceID = ""
	require.Same(t, swap, FundingCacheForMarket(swapMarket), "没写 source_id 时按默认来源")
	require.Nil(t, FundingCacheForMarket(marketfetch.PlanMarket{MarketID: "crypto", InstrumentType: "spot", Provider: "binance", SourceID: "spot_http", MarketType: "spot"}))

	wantCryptoExtras := []string{
		"taker_buy_volume", "taker_buy_quote_volume",
		"funding_rate", "funding_count", "premium_index", "mark_basis",
		"open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio",
	}
	swapPipeline, err := NewKlinePipeline(timerHandlerStorage{}, "crypto", marketdata.InstrumentSwap, "1m", "binance", nil, false)
	require.NoError(t, err)
	source, ok := marketdata.FindFieldSource(swapPipeline.Fields, "funding_rate")
	require.True(t, ok)
	require.Same(t, swap, source.(interface {
		FundingCache() *marketfetch.FundingCache
	}).FundingCache(), "拉取管线的资金费率来源用的是同一份缓存")
	countSource, ok := marketdata.FindFieldSource(swapPipeline.Fields, "funding_count")
	require.True(t, ok)
	require.Same(t, source, countSource, "funding_count 与 funding_rate 共用同一份缓存来源")
	premiumSource, ok := marketdata.FindFieldSource(swapPipeline.Fields, "premium_index")
	require.True(t, ok)
	require.Same(t, source, premiumSource)
	markSource, ok := marketdata.FindFieldSource(swapPipeline.Fields, "mark_basis")
	require.True(t, ok)
	require.Same(t, source, markSource)
	_, isDeriver := markSource.(marketdata.FieldDeriver)
	require.True(t, isDeriver)
	for _, oiID := range []string{"open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio"} {
		oiSource, ok := marketdata.FindFieldSource(swapPipeline.Fields, oiID)
		require.True(t, ok, "币安永续管线应挂接 %s", oiID)
		require.Same(t, source, oiSource)
	}
	require.Equal(t, wantCryptoExtras, swapPipeline.ExtraFieldIDs)

	okxSwapPipeline, err := NewKlinePipeline(timerHandlerStorage{}, "crypto", marketdata.InstrumentSwap, "1h", "okx", nil, false)
	require.NoError(t, err)
	require.Len(t, okxSwapPipeline.Fields, 1)
	okxPremium, ok := marketdata.FindFieldSource(okxSwapPipeline.Fields, "premium_index")
	require.True(t, ok)
	require.Equal(t, "okx", okxPremium.Descriptor().ID)
	_, ok = marketdata.FindFieldSource(okxSwapPipeline.Fields, "mark_basis")
	require.True(t, ok)
	for _, oiID := range []string{"open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio"} {
		okxOI, ok := marketdata.FindFieldSource(okxSwapPipeline.Fields, oiID)
		require.True(t, ok, "OKX 永续管线应挂接 %s", oiID)
		require.Same(t, okxPremium, okxOI)
	}
	_, ok = marketdata.FindFieldSource(okxSwapPipeline.Fields, "funding_rate")
	require.False(t, ok, "OKX 永续管线不绑定币安资金费来源")
	_, okxDeriver := okxPremium.(marketdata.FieldDeriver)
	require.True(t, okxDeriver)
	require.Equal(t, wantCryptoExtras, okxSwapPipeline.ExtraFieldIDs)

	spotPipeline, err := NewKlinePipeline(timerHandlerStorage{}, "crypto", marketdata.InstrumentSpot, "1m", "binance", nil, false)
	require.NoError(t, err)
	require.Len(t, spotPipeline.Fields, 1, "币安现货管线挂接内联主动买入量/额字段声明")
	_, ok = marketdata.FindFieldSource(spotPipeline.Fields, "taker_buy_volume")
	require.True(t, ok)
	_, ok = marketdata.FindFieldSource(spotPipeline.Fields, "funding_rate")
	require.False(t, ok)
	require.Equal(t, wantCryptoExtras, spotPipeline.ExtraFieldIDs, "现货管线没有合约指标来源，选了合约附加字段按配置错误处理")
}

// A 股股票的附加字段来自九个只提供字段的来源（复权、行业、财务、换手率、股本、大盘资金流、宏观货币、个股资金流、公司公告），除 adj_factor 同时适用于 1d 与 1h 外其余只适用于日线；它们的运行参数能从数据源配置文件加载。
func TestStockFieldSourcesComeFromTheSourceCatalog(t *testing.T) {
	sources, err := FieldSources("stockcn", marketdata.InstrumentEquity, "eastmoney-equity")
	require.NoError(t, err)
	providers := make([]string, 0, len(sources))
	for _, source := range sources {
		providers = append(providers, source.Descriptor().ID)
		_, found, err := marketfetch.LoadSourceRuntime("stockcn", source.Descriptor().ID)
		require.NoError(t, err)
		require.True(t, found, "%s 要有数据源配置文件", source.Descriptor().ID)
	}
	require.Equal(t, []string{
		"sina_hfq", "swsresearch", "sina_finance", "eastmoney_select",
		"eastmoney_fund_flow", "eastmoney_macro_money", "sina_money_flow", "cninfo_notice",
	}, providers)

	// 全市场一份的来源（行业分类、大盘资金流、宏观货币、巨潮对照表）要在真实装配出来的实例上认得出
	// marketdata.BatchFieldSource，否则管线不会在批次开始时取、每只标的都取不到值；按标的取的来源不能实现它。
	batchSources := map[string]bool{"swsresearch": true, "eastmoney_fund_flow": true, "eastmoney_macro_money": true, "cninfo_notice": true}
	for _, source := range sources {
		_, isBatch := source.(marketdata.BatchFieldSource)
		require.Equal(t, batchSources[source.Descriptor().ID], isBatch, source.Descriptor().ID)
	}

	offers := FieldOffers()
	specs := offers.Specs("stockcn")
	require.Len(t, specs, 118)
	zeroFill := map[string]bool{
		"turnover_rate": true,
		"ff_net":        true, "ff_r0_net": true, "ff_r1_net": true, "ff_r2_net": true, "ff_r3_net": true,
		"notice_count": true, "notice_g1": true, "notice_g2": true, "notice_g3": true, "notice_g4": true,
	}
	for _, spec := range specs {
		wantFreqs := []string{"1d"}
		if spec.ID == "adj_factor" {
			wantFreqs = []string{"1d", "1h"}
		}
		require.Equal(t, wantFreqs, spec.Frequencies, spec.ID)
		// 换手率、个股资金流与公告计数在停牌日补出的行上是 0，其余字段沿用前值。
		want := "prev"
		if zeroFill[spec.ID] {
			want = "zero"
		}
		require.Equal(t, want, spec.Fill, spec.ID)
	}
	for id, provider := range map[string]string{
		"adj_factor": "sina_hfq", "sw_l1": "swsresearch", "sw_l3": "swsresearch",
		"fin_report_period": "sina_finance", "fin_net_profit_parent_ttm": "sina_finance",
		"fin_capex": "sina_finance", "fin_capex_q": "sina_finance", "fin_capex_q_yoy_prev": "sina_finance",
		"fin_net_profit_parent_ttm_yoy": "sina_finance", "fin_preferred_stock": "sina_finance",
		"turnover_rate": "eastmoney_select", "total_shares": "eastmoney_select", "float_shares": "eastmoney_select", "dividend_per_share": "eastmoney_select", "is_st": "eastmoney_select", "limit_pct": "eastmoney_select",
		"mkt_main_net_inflow": "eastmoney_fund_flow", "mkt_main_net_inflow_ratio": "eastmoney_fund_flow", "mkt_retail_net_inflow_ratio": "eastmoney_fund_flow",
		"cn_money_report_month": "eastmoney_macro_money", "cn_m2_yoy": "eastmoney_macro_money", "cn_m1_yoy": "eastmoney_macro_money", "cn_m0_yoy": "eastmoney_macro_money",
		"ff_net": "sina_money_flow", "ff_r0_net": "sina_money_flow", "ff_r3_net": "sina_money_flow",
		"notice_count": "cninfo_notice", "notice_g1": "cninfo_notice", "notice_g4": "cninfo_notice",
	} {
		offer, ok := offers.Find("stockcn", "equity", "eastmoney-equity", id)
		require.True(t, ok, id)
		require.Equal(t, provider, offer.ProviderID, id)
		_, ok = offers.Find("stockcn", "index", "eastmoney-index", id)
		require.False(t, ok, "指数没有 %s", id)
		_, ok = offers.Find("crypto", "swap", "binance", id)
		require.False(t, ok)
	}
}
