package portfolio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type funcKlineClient struct {
	fn func(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error)
}

func (f funcKlineClient) FetchKlines(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
	return f.fn(ctx, q)
}

func TestPublicKlineService_CacheCoalescingFallbackEvictionAndBTCPrices(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	now := base.Add(48 * time.Hour)
	hourMS := int64(time.Hour / time.Millisecond)

	var binanceCalls atomic.Int32
	var okxCalls atomic.Int32
	gate := make(chan struct{})

	binanceClient := funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
		if q.Symbol == "OKXONLYUSDT" {
			return nil, errors.New("symbol not listed on binance")
		}
		if q.Symbol == "COALESCEUSDT" {
			<-gate
		}
		binanceCalls.Add(1)
		return []exchange.Kline{
			{OpenTime: base.UnixMilli(), CloseTime: base.UnixMilli() + hourMS - 1, Open: "50000", High: "51000", Low: "49000", Close: "50500", Volume: "100"},
			{OpenTime: base.UnixMilli() + hourMS, CloseTime: base.UnixMilli() + 2*hourMS - 1, Open: "50500", High: "52000", Low: "50000", Close: "51500", Volume: "110"},
		}, nil
	}}
	okxClient := funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
		okxCalls.Add(1)
		return []exchange.Kline{
			{OpenTime: base.UnixMilli(), CloseTime: base.UnixMilli() + hourMS - 1, Open: "10", High: "12", Low: "9", Close: "11", Volume: "50"},
		}, nil
	}}

	svc := NewPublicKlineService(binanceClient, okxClient)
	svc.MaxEntries = 2
	svc.Now = func() time.Time { return now }

	// 1. 同一小时桶、不同符号写法（BTCUSDT vs BTC-USDT-SPOT）与默认交易所（"" vs binance）共享缓存且返回副本。
	k1, err := svc.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "BTCUSDT", Interval: "1h", StartTime: base.UnixMilli() + 5_000, EndTime: base.UnixMilli() + hourMS + 10_000,
	})
	require.NoError(t, err)
	require.Len(t, k1, 2)
	k1[0].Close = "MUTATED"

	k2, err := svc.FetchKlines(context.Background(), exchange.KlineQuery{
		Exchange: exchange.ExchangeBinance, Symbol: "BTC-USDT-SPOT", Interval: "1h",
		StartTime: base.UnixMilli() + 30_000, EndTime: base.UnixMilli() + hourMS + 45_000,
	})
	require.NoError(t, err)
	require.Equal(t, "50500", k2[0].Close, "缓存应返回副本不被调用方篡改")
	require.EqualValues(t, 1, binanceCalls.Load(), "默认交易所与 binance、BTCUSDT 与 BTC-USDT-SPOT 应共享缓存")

	// 2. 主源（币安）失败时自动回退 OKX。
	fb, err := svc.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "OKXONLYUSDT", Interval: "1h", StartTime: base.UnixMilli(), EndTime: base.UnixMilli() + hourMS,
	})
	require.NoError(t, err)
	require.Equal(t, "11", fb[0].Close)
	require.EqualValues(t, 1, okxCalls.Load())

	// 3. 并发防击穿合并：5 个并发请求只发 1 次上游调用，且超过 MaxEntries=2 时触发淘汰。
	beforeCalls := binanceCalls.Load()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, callErr := svc.FetchKlines(context.Background(), exchange.KlineQuery{
				Symbol: "COALESCEUSDT", Interval: "1h", StartTime: base.UnixMilli(), EndTime: base.UnixMilli() + hourMS,
			})
			require.NoError(t, callErr)
			require.Len(t, res, 2)
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	require.Equal(t, beforeCalls+1, binanceCalls.Load(), "并发相同请求应合并为 1 次上游调用")
	require.LessOrEqual(t, len(svc.cache), 2, "缓存条目不得超过 MaxEntries")

	// 4. BTCPrices：短于 30 天用 1h；超过 30 天全程 1d，最近 30 天再换成 1h。
	// 收盘价记在收盘时刻，最前面补首根的开盘价，取“不晚于某时刻的最近价格”时不会用到未来价格。
	var seenIntervals []string
	dayMS := 24 * hourMS
	btcSvc := NewPublicKlineService(funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
		seenIntervals = append(seenIntervals, q.Interval)
		width := hourMS
		if q.Interval == "1d" {
			width = dayMS
		}
		return []exchange.Kline{
			{OpenTime: q.StartTime, Open: "59000", Close: "60000"},
			{OpenTime: q.StartTime + width, Open: "60000", Close: "61000"},
		}, nil
	}}, nil)
	btcSvc.Now = func() time.Time { return base.Add(400 * 24 * time.Hour) }
	shortStart := base.UnixMilli()
	ptsShort, err := btcSvc.BTCPrices(context.Background(), shortStart, base.Add(10*24*time.Hour).UnixMilli())
	require.NoError(t, err)
	require.Equal(t, []performanceapp.BTCPricePoint{
		{Time: shortStart, Close: 59000},
		{Time: shortStart + hourMS, Close: 60000},
		{Time: shortStart + 2*hourMS, Close: 61000},
	}, ptsShort)

	longEnd := base.Add(45 * 24 * time.Hour).UnixMilli()
	ptsLong, err := btcSvc.BTCPrices(context.Background(), shortStart, longEnd)
	require.NoError(t, err)
	require.Equal(t, []string{"1h", "1d", "1h"}, seenIntervals)
	hourlyStart := longEnd - 30*dayMS
	require.Equal(t, []performanceapp.BTCPricePoint{
		{Time: shortStart, Close: 59000},
		{Time: shortStart + dayMS, Close: 60000},
		{Time: shortStart + 2*dayMS, Close: 61000},
		{Time: hourlyStart, Close: 59000},
		{Time: hourlyStart + hourMS, Close: 60000},
		{Time: hourlyStart + 2*hourMS, Close: 61000},
	}, ptsLong)

	// 还没收盘的最后一根：收盘价是当前价，时间记为查询结束时刻与当前时间中较早的一个。
	liveNow := base.Add(90 * time.Minute)
	btcSvc.Now = func() time.Time { return liveNow }
	ptsLive, err := btcSvc.BTCPrices(context.Background(), shortStart, liveNow.UnixMilli())
	require.NoError(t, err)
	require.Equal(t, liveNow.UnixMilli(), ptsLive[len(ptsLive)-1].Time)
	require.Equal(t, 61000.0, ptsLive[len(ptsLive)-1].Close)

	// 5. 拒绝负时间与反转时间范围，不得静默篡改入缓存。
	_, err = svc.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h", StartTime: -1})
	require.Error(t, err)
	_, err = svc.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h", StartTime: base.UnixMilli() + hourMS, EndTime: base.UnixMilli()})
	require.Error(t, err)
}

func TestPublicKlineService_LeaderCancelPrimaryTimeoutFallbackPanicAndErrorSanitization(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hourMS := int64(time.Hour / time.Millisecond)

	// 1. 主源超时时备源仍有独立超时预算并成功回退。
	slowBinance := funcKlineClient{fn: func(ctx context.Context, _ exchange.KlineQuery) ([]exchange.Kline, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	fastOKX := funcKlineClient{fn: func(_ context.Context, _ exchange.KlineQuery) ([]exchange.Kline, error) {
		return []exchange.Kline{{OpenTime: base, CloseTime: base + hourMS - 1, Close: "60000"}}, nil
	}}
	svcTimeout := NewPublicKlineService(slowBinance, fastOKX)
	svcTimeout.PerSourceTimeout = 40 * time.Millisecond
	klines, err := svcTimeout.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "BTCUSDT", Interval: "1h", StartTime: base, EndTime: base,
	})
	require.NoError(t, err)
	require.Len(t, klines, 1)
	require.Equal(t, "60000", klines[0].Close)

	// 2. 领头调用方提前取消时立即返回 ctx.Err()，不被慢上游阻塞。
	svcCancel := NewPublicKlineService(slowBinance, nil)
	svcCancel.PerSourceTimeout = 2 * time.Second
	cancelCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = svcCancel.FetchKlines(cancelCtx, exchange.KlineQuery{
		Symbol: "ETHUSDT", Interval: "1h", StartTime: base, EndTime: base,
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 500*time.Millisecond, "领头方必须及时响应取消而非被慢上游卡死")

	// 3. 上游发生 panic 时自动恢复并唤醒等待方，不得永久死锁 inflight。
	panicClient := funcKlineClient{fn: func(context.Context, exchange.KlineQuery) ([]exchange.Kline, error) {
		panic("unexpected exchange decode boom")
	}}
	svcPanic := NewPublicKlineService(panicClient, nil)
	_, err = svcPanic.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "SOLUSDT", Interval: "1h", StartTime: base, EndTime: base,
	})
	require.ErrorIs(t, err, ErrPublicKlineUnavailable)
	// 二次调用不会卡死。
	_, err = svcPanic.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "SOLUSDT", Interval: "1h", StartTime: base, EndTime: base,
	})
	require.ErrorIs(t, err, ErrPublicKlineUnavailable)

	// 4. 全部上游失败时对外错误不含交易所 JSON/URL 原文，且含中文标识以便 RPC 保留。
	leakyErr := errors.New(`https://api.binance.com/api/v3/klines failed: {"code":-1121,"msg":"Invalid symbol."}`)
	svcLeaky := NewPublicKlineService(
		funcKlineClient{fn: func(context.Context, exchange.KlineQuery) ([]exchange.Kline, error) { return nil, leakyErr }},
		funcKlineClient{fn: func(context.Context, exchange.KlineQuery) ([]exchange.Kline, error) { return nil, leakyErr }},
	)
	_, err = svcLeaky.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "BADUSDT", Interval: "1h", StartTime: base, EndTime: base,
	})
	require.ErrorIs(t, err, ErrPublicKlineUnavailable)
	require.NotContains(t, err.Error(), "api.binance.com")
	require.NotContains(t, err.Error(), "-1121")
	require.Contains(t, err.Error(), "标的 BADUSDT")

	// 5. 真 LRU 淘汰：热点键被命中刷新后不被淘汰，未再次命中的旧键被淘汰。
	var lruCalls atomic.Int32
	svcLRU := NewPublicKlineService(funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
		lruCalls.Add(1)
		return []exchange.Kline{{OpenTime: base, CloseTime: base + hourMS - 1, Close: "100"}}, nil
	}}, nil)
	svcLRU.MaxEntries = 2
	_, err = svcLRU.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "AAAUSDT", Interval: "1h", StartTime: base, EndTime: base})
	require.NoError(t, err)
	_, err = svcLRU.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BBBUSDT", Interval: "1h", StartTime: base, EndTime: base})
	require.NoError(t, err)
	// 再次命中 AAAUSDT 刷新其 LRU 序号。
	_, err = svcLRU.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "AAAUSDT", Interval: "1h", StartTime: base, EndTime: base})
	require.NoError(t, err)
	require.EqualValues(t, 2, lruCalls.Load())
	// 插入 CCCUSDT 应淘汰 BBBUSDT 而保留 AAAUSDT。
	_, err = svcLRU.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "CCCUSDT", Interval: "1h", StartTime: base, EndTime: base})
	require.NoError(t, err)
	require.EqualValues(t, 3, lruCalls.Load())
	_, err = svcLRU.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "AAAUSDT", Interval: "1h", StartTime: base, EndTime: base})
	require.NoError(t, err)
	require.EqualValues(t, 3, lruCalls.Load(), "热读的 AAAUSDT 应仍留在缓存中")

	// 6. Exchange 大小写归一（"OKX" -> okx）、含 "-" 非常规计价对（ETH-BTC-SPOT -> ETH-BTC）保留分隔符、以及非法参数返回 ErrInvalidRecord。
	var seenOKXSymbol string
	svcSym := NewPublicKlineService(
		funcKlineClient{fn: func(_ context.Context, _ exchange.KlineQuery) ([]exchange.Kline, error) {
			return nil, errors.New("should route to okx first")
		}},
		funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
			seenOKXSymbol = q.Symbol
			return []exchange.Kline{{OpenTime: base, CloseTime: base + hourMS - 1, Close: "0.05"}}, nil
		}},
	)
	_, err = svcSym.FetchKlines(context.Background(), exchange.KlineQuery{
		Exchange: " OKX ", MarketType: " SPOT ", Symbol: "ETH-BTC-SPOT", Interval: "1h", StartTime: base, EndTime: base,
	})
	require.NoError(t, err)
	require.Equal(t, "ETH-BTC", seenOKXSymbol, "含连字符的非常规计价对必须保留 BASE-QUOTE 传给 OKX")

	for _, bad := range []exchange.KlineQuery{
		{Symbol: "-SPOT", Interval: "1h"},
		{Symbol: "-SWAP", Interval: "1h"},
		{Symbol: "-", Interval: "1h"},
		{Symbol: "-USDT", Interval: "1h"},
		{Symbol: "BTC-USDT-SWAP-SPOT", Interval: "1h"},
		{MarketType: "equity", Symbol: "BTCUSDT", Interval: "1h"},
		{Symbol: "BTCUSDT", Interval: "7m"},
		{Symbol: "BTCUSDT", Interval: "1h", StartTime: -1},
		{Symbol: "BTCUSDT", Interval: "1h", StartTime: base + hourMS, EndTime: base},
	} {
		_, err = svcSym.FetchKlines(context.Background(), bad)
		require.ErrorIsf(t, err, store.ErrInvalidRecord, "非法参数 %+v 应返回 ErrInvalidRecord", bad)
	}
}
