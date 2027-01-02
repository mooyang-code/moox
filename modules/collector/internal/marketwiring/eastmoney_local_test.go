package marketwiring

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/eastmoneykline"
	cneastmoney "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/eastmoney"
	cnsina "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/sina"
	cntdx "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/tdx"
	cntencent "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/tencent"
	hkeastmoney "github.com/mooyang-code/moox/modules/collector/internal/sources/stockhk/eastmoney"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

type localCapturedStorage struct {
	rows []*storagepb.Row
}

func (s *localCapturedStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	s.rows = append(s.rows, rows...)
	return nil
}

func (s *localCapturedStorage) CommitTimeSeriesBatch(_ context.Context, _ *storagepb.DatasetPeriodExpectation, batch []*storagepb.TimeSeriesBatchRow) error {
	for _, item := range batch {
		if item.GetRow() != nil {
			s.rows = append(s.rows, item.GetRow())
		}
	}
	return nil
}

// 验证 LocalRuntime 读取 eastmoney.yaml 的 local_rate_limit（及 MOOX_MARKET_CONFIG_DIR 覆盖），
// 并在多次流水线装配之间共享同一个独立东财限流器实例，而无状态 SCF NewKlinePipeline 保持原配置互不干扰。
func TestLocalRuntimeLoadsEastMoneyLocalRateLimitAndSharesLimiterAcrossBatches(t *testing.T) {
	localRuntime := NewLocalRuntime()
	first, err := localRuntime.NewKlinePipeline(timerHandlerStorage{}, "stockcn", marketdata.InstrumentEquity, "5m", "", nil, false)
	require.NoError(t, err)
	second, err := localRuntime.NewKlinePipeline(timerHandlerStorage{}, "stockcn", marketdata.InstrumentEquity, "5m", "", nil, false)
	require.NoError(t, err)

	em1, err := first.Router.Provider("eastmoney")
	require.NoError(t, err)
	em2, err := second.Router.Provider("eastmoney")
	require.NoError(t, err)
	p1 := em1.(*cneastmoney.Provider)
	p2 := em2.(*cneastmoney.Provider)
	require.NotNil(t, p1.KlineLimiter(), "local 模式必须注入独立的东财 K 线限流器")
	require.Same(t, p1.KlineLimiter(), p2.KlineLimiter(), "同一常驻 LocalRuntime 跨批次必须复用同一个限流器实例")

	cfg := p1.KlineLimiter().Config()
	require.Equal(t, 12.0, cfg.RequestsPerSecond)
	require.Equal(t, 8, cfg.Burst)
	require.Equal(t, 4, cfg.MaxConcurrent)
	require.Equal(t, 6, cfg.CooldownFailures)
	require.Equal(t, 30*time.Second, cfg.CooldownInitial)
	require.Equal(t, 10*time.Minute, cfg.CooldownMax)

	spec, err := first.Router.NewSession().KlineSpec("eastmoney")
	require.NoError(t, err)
	require.True(t, spec.SelfManagedCooldown)
	require.Equal(t, 12.0, spec.RateLimit.RequestsPerSecond)
	require.Equal(t, 4, spec.RateLimit.MaxConcurrent)

	// SCF 无状态装配保持 50 RPS / 16 并发且不挂载常驻 Limiter。
	scfPipeline, err := NewKlinePipeline(timerHandlerStorage{}, "stockcn", marketdata.InstrumentEquity, "5m", "", nil, false)
	require.NoError(t, err)
	scfEM, err := scfPipeline.Router.Provider("eastmoney")
	require.NoError(t, err)
	require.Nil(t, scfEM.(*cneastmoney.Provider).KlineLimiter())
	scfSpec, err := scfPipeline.Router.NewSession().KlineSpec("eastmoney")
	require.NoError(t, err)
	require.False(t, scfSpec.SelfManagedCooldown)
	require.Equal(t, 50.0, scfSpec.RateLimit.RequestsPerSecond)
	require.Equal(t, 16, scfSpec.RateLimit.MaxConcurrent)

	// 通过 MOOX_MARKET_CONFIG_DIR 覆盖自定义 local_rate_limit 参数立即生效。
	overrideDir := t.TempDir()
	customYAML := `provider:
  id: eastmoney
  market: stockcn
  enabled_feeds: [kline, instrument]
  hosts: [push2.eastmoney.com, push2his.eastmoney.com]
  kline:
    endpoint: /api/qt/stock/kline/get
    max_bars_per_request: 1205
  rate_limit:
    scope: egress_ip
    requests_per_second: 50
    burst: 20
    max_concurrent: 16
    cooldown: 1s
    request_timeout: 5s
  local_rate_limit:
    requests_per_second: 18
    burst: 10
    max_concurrent: 6
    cooldown_failures: 4
    cooldown_initial: 15s
    cooldown_max: 5m
    request_timeout: 4s
`
	customPath := filepath.Join(overrideDir, "stockcn", "sources", "eastmoney.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(customPath), 0o755))
	require.NoError(t, os.WriteFile(customPath, []byte(customYAML), 0o600))
	t.Setenv(marketfetch.MarketConfigDirEnv, overrideDir)

	customRuntime := NewLocalRuntime()
	customPipeline, err := customRuntime.NewKlinePipeline(timerHandlerStorage{}, "stockcn", marketdata.InstrumentEquity, "5m", "", nil, false)
	require.NoError(t, err)
	customEM, err := customPipeline.Router.Provider("eastmoney")
	require.NoError(t, err)
	customLim := customEM.(*cneastmoney.Provider).KlineLimiter()
	require.NotNil(t, customLim)
	require.Equal(t, 18.0, customLim.Config().RequestsPerSecond)
	require.Equal(t, 10, customLim.Config().Burst)
	require.Equal(t, 6, customLim.Config().MaxConcurrent)
	require.Equal(t, 4, customLim.Config().CooldownFailures)
	require.Equal(t, 15*time.Second, customLim.Config().CooldownInitial)
	require.Equal(t, 5*time.Minute, customLim.Config().CooldownMax)
}

// 多源路由切换联动测试：
// A 股 5m 路由下分配到东财主源的标的（600519.XSHG、000001.XSHE、601318.XSHG），当东财触发 429 或连续断连进入冷却窗口后，
// 冷却期内后续标的与下一批次（新建 Pipeline 共享同一常驻 Limiter）对东财 0 次额外网络请求、零阻塞快速返回分类错误，
// 自动切换到备源（TDX / 新浪 / 腾讯）成功采集写入；冷却窗口过期后单路探测恢复回东财主源。
func TestEastMoneyLocalCooldownFastFailsOverToBackupSourcesAcrossBatches(t *testing.T) {
	sh := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 11, 4, 10, 5, 5, 0, sh)
	targetStart := time.Date(2026, 11, 4, 10, 0, 0, 0, sh).UTC()
	targetCloseLabel := "2026-11-04 10:05"

	clockNow := now.UTC()
	limiter, err := eastmoneykline.NewLimiterWithClock(eastmoneykline.LimiterConfig{
		RequestsPerSecond: 50,
		Burst:             20,
		MaxConcurrent:     4,
		CooldownFailures:  2,
		CooldownInitial:   30 * time.Second,
		CooldownMax:       5 * time.Minute,
	}, func() time.Time { return clockNow }, func(_ context.Context, d time.Duration) error {
		clockNow = clockNow.Add(d)
		return nil
	})
	require.NoError(t, err)

	var emCalls, tdxCalls, sinaCalls, tencentCalls atomic.Int32
	var emMode atomic.Int32 // 0=OK, 1=429, 2=EOF
	var tdxFail, sinaFail atomic.Bool

	emServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		emCalls.Add(1)
		switch emMode.Load() {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			conn, _, hijackErr := w.(http.Hijacker).Hijack()
			if hijackErr == nil {
				_ = conn.Close()
			}
		default:
			_, _ = io.WriteString(w, `{"data":{"klines":["`+targetCloseLabel+`,1470.0,1475.0,1480.0,1468.0,100,14750000.0"]}}`)
		}
	}))
	defer emServer.Close()

	sinaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sinaCalls.Add(1)
		if sinaFail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `[{"day":"2026-11-04 10:05:00","open":"1470.0","high":"1480.0","low":"1468.0","close":"1475.0","volume":"10000","amount":"14750000"}]`)
	}))
	defer sinaServer.Close()

	tencentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tencentCalls.Add(1)
		sym := r.URL.Query().Get("param")
		for idx, ch := range sym {
			if ch == ',' {
				sym = sym[:idx]
				break
			}
		}
		_, _ = io.WriteString(w, `{"code":0,"msg":"","data":{"`+sym+`":{"m5":[["202611041005","1470.0","1475.0","1480.0","1468.0","100.0"]]}}}`)
	}))
	defer tencentServer.Close()

	route, found, err := marketfetch.RouteFor("stockcn", marketdata.InstrumentEquity)
	require.NoError(t, err)
	require.True(t, found)
	klineRoute, err := route.Kline("5m")
	require.NoError(t, err)

	// 构建与 local 模式一致的多源 Pipeline（每次调用模拟一个新批次的新 Pipeline，但共享常驻 limiter）。
	buildPipeline := func(storage marketfetch.Storage) *marketfetch.KlinePipeline {
		reg := marketdata.NewRegistry()
		emProvider := cneastmoney.New(cneastmoney.Config{
			KlineBaseURL: emServer.URL,
			HTTPClient:   emServer.Client(),
			Now:          func() time.Time { return now },
			KlineLimiter: limiter,
		})
		tdxProvider := cntdx.New(cntdx.Config{
			Now: func() time.Time { return now },
			RateLimit: marketdata.RateLimitPolicy{
				RequestsPerSecond: 60, Burst: 16, MaxConcurrent: 16, Cooldown: time.Millisecond, RequestTimeout: 2 * time.Second,
			},
		})
		// 通过反射不到的包外测试：给 TDX 配一个立即按 tdxFail 决定成功或断连的 Dial / 或注册一个真实包装的 TDX KlineFetcher。
		require.NoError(t, reg.Register(emProvider))
		require.NoError(t, reg.Register(&controllableTDXFetcher{
			base: tdxProvider,
			call: func() ([]marketdata.NormalizedKline, error) {
				tdxCalls.Add(1)
				if tdxFail.Load() {
					return nil, marketdata.ErrTCP
				}
				return []marketdata.NormalizedKline{{
					SubjectID:         "", // 按请求填回
					ProviderID:        "tdx",
					SourceID:          "normal_7709",
					Frequency:         "5m",
					BarStart:          targetStart,
					BarEnd:            targetStart.Add(5 * time.Minute),
					Open:              1470,
					High:              1480,
					Low:               1468,
					Close:             1475,
					Volume:            10000,
					Amount:            14750000,
					ProviderTimestamp: targetStart.Add(5 * time.Minute),
					FetchedAt:         now.UTC(),
				}}, nil
			},
		}))
		require.NoError(t, reg.Register(cnsina.New(cnsina.Config{
			BaseURL:    sinaServer.URL,
			HTTPClient: sinaServer.Client(),
			Now:        func() time.Time { return now },
			RateLimit:  marketdata.RateLimitPolicy{RequestsPerSecond: 50, Burst: 20, MaxConcurrent: 16, Cooldown: time.Millisecond, RequestTimeout: 2 * time.Second},
		})))
		require.NoError(t, reg.Register(cntencent.New(cntencent.Config{
			BaseURL:    tencentServer.URL,
			HTTPClient: tencentServer.Client(),
			Now:        func() time.Time { return now },
			RateLimit:  marketdata.RateLimitPolicy{RequestsPerSecond: 50, Burst: 20, MaxConcurrent: 8, Cooldown: time.Millisecond, RequestTimeout: 2 * time.Second},
		})))
		router, routerErr := marketdata.NewRouter(reg, 12, nil, nil)
		require.NoError(t, routerErr)
		return &marketfetch.KlinePipeline{
			Router:         router,
			Storage:        storage,
			CandidateChain: klineRoute.ProviderChain(),
			AutoBindSource: true,
			RouteID:        klineRoute.RouteID(),
			PrimarySources: klineRoute.PrimarySources(),
			SpaceID:        "stockcn",
			MarketID:       "stockcn",
			InstrumentType: marketdata.InstrumentEquity,
			DatasetID:      "dataset_cn_5m",
			SettleDelay:    route.SettleDelay(),
			Now:            func() time.Time { return now },
		}
	}

	// 这 3 只标的在 stockcn_equity_kline_5m 路由下固定哈希分配到主源 eastmoney（见 route_test.go TestStockCNSubjectsKeepTheirPrimarySource）。
	emSubjects := []string{"600519.XSHG", "000001.XSHE", "601318.XSHG"}
	makeBatchRequest := func(batchID string) marketfetch.Request {
		targetText := targetStart.Format(time.RFC3339Nano)
		items := make([]domain.CollectionItem, 0, len(emSubjects))
		targets := make([]domain.WriteTarget, 0, len(emSubjects))
		for i, subj := range emSubjects {
			inst := "5m|" + subj
			items = append(items, domain.CollectionItem{
				InstanceID: inst, SubjectID: subj, TargetDataTime: targetText, BarLimit: 1,
				MarketID: "stockcn", InstrumentType: "equity", MarketType: "equity", DataType: "kline",
				DatasetID: "dataset_cn_5m", Frequency: "5m",
			})
			targets = append(targets, domain.WriteTarget{
				ID: "dataset_cn_5m|5m|" + subj, SpaceID: "stockcn", InstanceID: inst, TaskID: "dataset_cn_5m",
				DatasetID: "dataset_cn_5m", Frequency: "5m", TargetDataTime: targetText,
				SeriesIndex: uint32(i), SeriesHash: "hash-em", ExpectedCount: uint32(len(emSubjects)),
			})
		}
		return marketfetch.Request{
			BatchID: batchID, BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true,
			SpaceID: "stockcn", MarketID: "stockcn", InstrumentType: "equity",
			DatasetID: "dataset_cn_5m", Frequency: "5m", MarketType: "equity",
			RequestID: batchID, Concurrency: 1, Items: items, Targets: targets,
		}
	}

	// 阶段 1：东财返回 429 -> 仅发出 1 次 HTTP 请求即进入冷却；同批 3 只标的立即回落到 TDX 成功落库！
	emMode.Store(1)
	storage1 := &localCapturedStorage{}
	started := time.Now()
	res1, err := buildPipeline(storage1).Execute(context.Background(), makeBatchRequest("batch-429"))
	elapsed := time.Since(started)
	require.NoError(t, err)
	require.Equal(t, "succeeded", res1.Status, res1.ErrorSummary)
	require.Less(t, elapsed, 800*time.Millisecond, "冷却快拒切换备源不得在 FeedGuard 内原地睡眠 1s")
	require.EqualValues(t, 1, emCalls.Load(), "首只标的第 1 次收到 429 后立即冷却，后续重试与同批其余标的 0 次东财请求")
	require.EqualValues(t, 3, tdxCalls.Load())
	require.Len(t, storage1.rows, 3)
	for _, row := range storage1.rows {
		fields := rowFields(row)
		require.Equal(t, "tdx", fields["source_provider"].GetStringValue())
		require.Equal(t, "fallback", fields["quality_status"].GetStringValue())
	}

	// 阶段 2：跨批次（新建 Pipeline，模拟拆批或下一轮请求），冷却期内对东财 0 次请求；
	//         令 TDX 也故障 -> 自动继续回落到新浪（sina）；再令新浪也故障 -> 自动继续回落到腾讯（tencent）！
	tdxFail.Store(true)
	storage2 := &localCapturedStorage{}
	res2, err := buildPipeline(storage2).Execute(context.Background(), makeBatchRequest("batch-cooling-sina"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", res2.Status, res2.ErrorSummary)
	require.EqualValues(t, 1, emCalls.Load(), "跨批次新建 Pipeline 仍共享冷却状态，0 次东财请求")
	require.EqualValues(t, 3, sinaCalls.Load())
	for _, row := range storage2.rows {
		require.Equal(t, "sina", rowFields(row)["source_provider"].GetStringValue())
	}

	sinaFail.Store(true)
	storage3 := &localCapturedStorage{}
	res3, err := buildPipeline(storage3).Execute(context.Background(), makeBatchRequest("batch-cooling-tencent"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", res3.Status, res3.ErrorSummary)
	require.EqualValues(t, 1, emCalls.Load(), "冷却期内依然 0 次东财请求")
	require.EqualValues(t, 3, tencentCalls.Load())
	for _, row := range storage3.rows {
		require.Equal(t, "tencent", rowFields(row)["source_provider"].GetStringValue())
	}

	// 阶段 3：推进时钟 31 秒跨过冷却期，东财恢复正常 -> 单路探测成功后全部回到东财主源！
	clockNow = clockNow.Add(31 * time.Second)
	emMode.Store(0)
	tdxFail.Store(false)
	sinaFail.Store(false)
	storage4 := &localCapturedStorage{}
	res4, err := buildPipeline(storage4).Execute(context.Background(), makeBatchRequest("batch-recovered"))
	require.NoError(t, err)
	require.Equal(t, "succeeded", res4.Status, res4.ErrorSummary)
	require.EqualValues(t, 1+3, emCalls.Load(), "探测恢复后 3 只标的全部由东财主源处理")
	for _, row := range storage4.rows {
		fields := rowFields(row)
		require.Equal(t, "eastmoney", fields["source_provider"].GetStringValue())
		require.Equal(t, "accepted", fields["quality_status"].GetStringValue())
	}
}

type controllableTDXFetcher struct {
	base *cntdx.Provider
	call func() ([]marketdata.NormalizedKline, error)
}

func (f *controllableTDXFetcher) Descriptor() marketdata.ProviderDescriptor {
	return f.base.Descriptor()
}

func (f *controllableTDXFetcher) KlineSpec() marketdata.KlineSpec {
	return f.base.KlineSpec()
}

func (f *controllableTDXFetcher) FetchKlines(_ context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	rows, err := f.call()
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].SubjectID = req.SubjectID
		rows[i].ProviderSymbol = req.ProviderSymbol
		rows[i].RequestID = req.RequestID
	}
	return rows, nil
}

// 回归单测 [P1-1]：
// 真实 12 RPS / Burst 8 / MaxConcurrent 4 配置下，构造 75 只哈希分配到东财主源的标的（分 3 个补采批次执行，Adaptive: true），
// 断言东财冷却期内：
//  1. 0 次东财网络请求，外层 FeedGuard.wait 不做重复令牌排队睡眠，单标的遇冷却快拒直接跳出 3 次重试循环切备源，
//     75 只标的整批回落总耗时远低于令牌桶排队阈值（< 600ms，若排队至少需数秒）；
//  2. 内存冷却快拒不污染进程级 AdaptiveRate（预冷却时保持满速 12.0 RPS；真实触发 1 次 429 后仅减半一次至 6.0 RPS，绝不被冷却快拒砸至 1.2 RPS 地板）。
func TestEastMoneyLocalCooldownLargeBatchZeroQueueSleepAndPreservesAdaptiveRate(t *testing.T) {
	marketdata.ResetSharedAdaptiveRate("eastmoney")
	t.Cleanup(func() { marketdata.ResetSharedAdaptiveRate("eastmoney") })

	sh := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 11, 4, 10, 5, 5, 0, sh)
	targetStart := time.Date(2026, 11, 4, 10, 0, 0, 0, sh).UTC()
	clockNow := time.Now().UTC()

	// 使用真实的 local 默认速率 12 RPS / Burst 8 / MaxConcurrent 4（不伪造睡眠函数，用真实 sleep 验证绝无令牌桶阻塞睡眠）。
	limiter, err := eastmoneykline.NewLimiterWithClock(eastmoneykline.DefaultLocalLimiterConfig(), func() time.Time { return clockNow }, nil)
	require.NoError(t, err)

	var emCalls, tdxCalls atomic.Int32
	emServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		emCalls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer emServer.Close()

	route, found, err := marketfetch.RouteFor("stockcn", marketdata.InstrumentEquity)
	require.NoError(t, err)
	require.True(t, found)
	klineRoute, err := route.Kline("5m")
	require.NoError(t, err)
	primaries := klineRoute.PrimarySources()
	routeID := klineRoute.RouteID()

	// 筛选出 75 只在 stockcn_equity_kline_5m 下真实哈希分配到 eastmoney 主源的 A 股标的。
	emSubjects := make([]string, 0, 75)
	for code := 600000; len(emSubjects) < 75 && code < 605000; code++ {
		subj := fmt.Sprintf("%06d.XSHG", code)
		if sel, ok := marketfetch.AssignedSource(primaries, routeID, subj); ok && sel.Provider == "eastmoney" {
			emSubjects = append(emSubjects, subj)
		}
	}
	require.Len(t, emSubjects, 75)

	buildPipeline := func(storage marketfetch.Storage) *marketfetch.KlinePipeline {
		reg := marketdata.NewRegistry()
		emProvider := cneastmoney.New(cneastmoney.Config{
			KlineBaseURL: emServer.URL,
			HTTPClient:   emServer.Client(),
			Now:          func() time.Time { return now },
			KlineLimiter: limiter,
		})
		tdxBase := cntdx.New(cntdx.Config{
			Now:       func() time.Time { return now },
			RateLimit: marketdata.RateLimitPolicy{RequestsPerSecond: 500, Burst: 100, MaxConcurrent: 32, Cooldown: time.Millisecond, RequestTimeout: 2 * time.Second},
		})
		require.NoError(t, reg.Register(emProvider))
		require.NoError(t, reg.Register(&controllableTDXFetcher{
			base: tdxBase,
			call: func() ([]marketdata.NormalizedKline, error) {
				tdxCalls.Add(1)
				return []marketdata.NormalizedKline{{
					ProviderID: "tdx", SourceID: "normal_7709", Frequency: "5m",
					BarStart: targetStart, BarEnd: targetStart.Add(5 * time.Minute),
					Open: 10, High: 11, Low: 9, Close: 10.5, Volume: 1000, Amount: 10500,
					ProviderTimestamp: targetStart.Add(5 * time.Minute), FetchedAt: now.UTC(),
				}}, nil
			},
		}))
		require.NoError(t, reg.Register(cnsina.New(cnsina.Config{
			Now:       func() time.Time { return now },
			RateLimit: marketdata.RateLimitPolicy{RequestsPerSecond: 100, Burst: 50, MaxConcurrent: 16, Cooldown: time.Millisecond, RequestTimeout: 2 * time.Second},
		})))
		require.NoError(t, reg.Register(cntencent.New(cntencent.Config{
			Now:       func() time.Time { return now },
			RateLimit: marketdata.RateLimitPolicy{RequestsPerSecond: 100, Burst: 50, MaxConcurrent: 16, Cooldown: time.Millisecond, RequestTimeout: 2 * time.Second},
		})))
		router, routerErr := marketdata.NewRouter(reg, 12, nil, nil)
		require.NoError(t, routerErr)
		return &marketfetch.KlinePipeline{
			Router: router, Storage: storage, CandidateChain: klineRoute.ProviderChain(),
			AutoBindSource: true, RouteID: routeID, PrimarySources: primaries,
			SpaceID: "stockcn", MarketID: "stockcn", InstrumentType: marketdata.InstrumentEquity,
			DatasetID: "dataset_cn_5m", SettleDelay: route.SettleDelay(), Now: func() time.Time { return now },
		}
	}

	makeRealtimeBatchReq := func(batchID string, subjects []string) marketfetch.Request {
		targetText := targetStart.Format(time.RFC3339Nano)
		items := make([]domain.CollectionItem, 0, len(subjects))
		targets := make([]domain.WriteTarget, 0, len(subjects))
		for i, subj := range subjects {
			inst := "5m|" + subj
			items = append(items, domain.CollectionItem{
				InstanceID: inst, SubjectID: subj, TargetDataTime: targetText, BarLimit: 1,
				MarketID: "stockcn", InstrumentType: "equity", MarketType: "equity", DataType: "kline",
				DatasetID: "dataset_cn_5m", Frequency: "5m",
			})
			targets = append(targets, domain.WriteTarget{
				ID: "dataset_cn_5m|" + inst, SpaceID: "stockcn", InstanceID: inst, TaskID: "dataset_cn_5m",
				DatasetID: "dataset_cn_5m", Frequency: "5m", TargetDataTime: targetText,
				SeriesIndex: uint32(i), SeriesHash: "hash-em-large", ExpectedCount: uint32(len(subjects)),
			})
		}
		return marketfetch.Request{
			BatchID: batchID, BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true,
			SpaceID: "stockcn", MarketID: "stockcn", InstrumentType: "equity",
			DatasetID: "dataset_cn_5m", Frequency: "5m", MarketType: "equity",
			RequestID: batchID, Concurrency: 8, Items: items, Targets: targets,
		}
	}

	makeBackfillChunkReq := func(chunkID, subj string) marketfetch.Request {
		startText := targetStart.Format(time.RFC3339)
		endText := targetStart.Add(5 * time.Minute).Format(time.RFC3339)
		inst := "bf|" + subj
		return marketfetch.Request{
			BatchID: chunkID, BatchKind: domain.BatchKindBackfill, // Adaptive: true（补采每块 1 只标的，不靠同批熔断屏蔽后续分块）
			SpaceID: "stockcn", MarketID: "stockcn", InstrumentType: "equity",
			DatasetID: "dataset_cn_5m", Frequency: "5m", MarketType: "equity",
			RequestID: chunkID, Concurrency: 1,
			Items: []domain.CollectionItem{{
				InstanceID: inst, SubjectID: subj, StartTime: startText, EndTime: endText, BarLimit: 1,
				MarketID: "stockcn", InstrumentType: "equity", MarketType: "equity", DataType: "kline",
				DatasetID: "dataset_cn_5m", Frequency: "5m",
			}},
			Targets: []domain.WriteTarget{{
				ID: "dataset_cn_5m|" + inst, SpaceID: "stockcn", InstanceID: inst, TaskID: "dataset_cn_5m",
				DatasetID: "dataset_cn_5m", Frequency: "5m",
			}},
		}
	}

	// 先在进入自适应流水线前把 emServer 主机预先打入冷却，这样 AdaptiveRate 初始应保持满值 12.0 RPS。
	emDirect := cneastmoney.New(cneastmoney.Config{
		KlineBaseURL: emServer.URL, HTTPClient: emServer.Client(), Now: func() time.Time { return now }, KlineLimiter: limiter,
	})
	_, preErr := emDirect.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID: "stockcn", ExchangeID: "XSHG", InstrumentType: marketdata.InstrumentEquity,
		SubjectID: "600519.XSHG", ProviderSymbol: "600519", Frequency: "5m", Limit: 1,
		StartTime: targetStart, EndTime: targetStart.Add(5 * time.Minute), Now: now.UTC(), RequestID: "precool",
	})
	require.ErrorIs(t, preErr, marketdata.ErrRateLimited)
	require.EqualValues(t, 1, emCalls.Load())

	// 阶段 1A：75 只东财主源标的的大批量实时请求（12 RPS / Burst 8）：零睡眠切换备源，InvocationBreaker 正常计入冷却失败。
	rtStorage := &localCapturedStorage{}
	rtStarted := time.Now()
	rtRes, rtErr := buildPipeline(rtStorage).Execute(context.Background(), makeRealtimeBatchReq("rt-75", emSubjects))
	rtElapsed := time.Since(rtStarted)
	require.NoError(t, rtErr)
	require.Equal(t, "succeeded", rtRes.Status, rtRes.ErrorSummary)
	require.EqualValues(t, 1, emCalls.Load(), "冷却期大子批实时请求 0 东财发包")
	require.Len(t, rtStorage.rows, 75)
	require.Less(t, rtElapsed, 600*time.Millisecond, "75 只标的实时大子批切备源耗时 %s，不得排队睡眠", rtElapsed)

	// 阶段 1B：75 个独立的补采分块请求（BatchKindBackfill => Adaptive: true，每块独立 RouterSession，不依赖批次熔断兜底）：
	// 若外层 FeedGuard.wait 仍在做 12 RPS / Burst 8 排队睡眠，75 块（3 次重试即 225 次）至少睡眠数秒至数十秒！
	storage := &localCapturedStorage{}
	bfPipeline := buildPipeline(storage)
	started := time.Now()
	for i, subj := range emSubjects {
		res, execErr := bfPipeline.Execute(context.Background(), makeBackfillChunkReq(fmt.Sprintf("bf-%d", i), subj))
		require.NoError(t, execErr)
		require.Equal(t, "succeeded", res.Status, res.ErrorSummary)
	}
	elapsed := time.Since(started)

	require.EqualValues(t, 1, emCalls.Load(), "冷却期内 75 个补采分块不得向东财发出任何网络请求")
	require.EqualValues(t, 75+75, tdxCalls.Load(), "实时 75 只 + 补采 75 块全部零等待回落到 TDX 成功")
	require.Len(t, storage.rows, 75)
	require.Less(t, elapsed, 800*time.Millisecond, "冷却期 75 个自适应补采分块切备源耗时 %s，不得在 FeedGuard.wait 中排队睡眠", elapsed)

	rate, ok := marketdata.SharedAdaptiveRateSnapshot("eastmoney")
	require.True(t, ok)
	require.Equal(t, 12.0, rate, "0 网络请求的冷却内存快拒不得污染或降低进程级 AdaptiveRate")

	// 阶段 2：冷却过期后在自适应补采管线内真实命中 1 次 HTTP 429 重新进入冷却，随后其余 74 个补采分块快速切备源：
	// AdaptiveRate 仅因那 1 次真实 429 减半一次（12.0 -> 6.0），绝不会被后续 74 次冷却快拒继续砸向 1.2 RPS 地板。
	clockNow = clockNow.Add(31 * time.Second)
	storage2 := &localCapturedStorage{}
	bfPipeline2 := buildPipeline(storage2)
	started2 := time.Now()
	for i, subj := range emSubjects {
		res, execErr := bfPipeline2.Execute(context.Background(), makeBackfillChunkReq(fmt.Sprintf("bf-live429-%d", i), subj))
		require.NoError(t, execErr)
		require.Equal(t, "succeeded", res.Status, res.ErrorSummary)
	}
	elapsed2 := time.Since(started2)
	require.EqualValues(t, 2, emCalls.Load(), "探测仅发出 1 次真实请求收到 429 即重新冷却，其余 74 块 0 东财请求")
	require.Len(t, storage2.rows, 75)
	require.Less(t, elapsed2, 800*time.Millisecond)

	rateAfterLive429, ok := marketdata.SharedAdaptiveRateSnapshot("eastmoney")
	require.True(t, ok)
	require.Equal(t, 6.0, rateAfterLive429, "仅真实 429 减半一次至 6.0 RPS，冷却快拒不得将其砸穿至 1.2 RPS 地板")
}

// 回归单测 [P1-3]：
// 验证超界 local_rate_limit YAML 在 LoadSourceRuntime 阶段直接报错拒绝，且东财 Provider 构造链路不静默吞错降级。
func TestLocalRateLimitRejectsOutOfBoundsYAMLAndInvalidProviderConfig(t *testing.T) {
	badCases := []struct {
		name string
		body string
	}{
		{
			name: "rps_above_500",
			body: "    requests_per_second: 501\n    burst: 8\n    max_concurrent: 4\n    cooldown_failures: 6\n    cooldown_initial: 30s\n    cooldown_max: 10m\n",
		},
		{
			name: "burst_above_500",
			body: "    requests_per_second: 12\n    burst: 501\n    max_concurrent: 4\n    cooldown_failures: 6\n    cooldown_initial: 30s\n    cooldown_max: 10m\n",
		},
		{
			name: "concurrent_above_64",
			body: "    requests_per_second: 12\n    burst: 8\n    max_concurrent: 65\n    cooldown_failures: 6\n    cooldown_initial: 30s\n    cooldown_max: 10m\n",
		},
		{
			name: "failures_above_100",
			body: "    requests_per_second: 12\n    burst: 8\n    max_concurrent: 4\n    cooldown_failures: 101\n    cooldown_initial: 30s\n    cooldown_max: 10m\n",
		},
		{
			name: "cooldown_max_above_24h",
			body: "    requests_per_second: 12\n    burst: 8\n    max_concurrent: 4\n    cooldown_failures: 6\n    cooldown_initial: 30s\n    cooldown_max: 25h\n",
		},
	}

	header := `provider:
  id: eastmoney
  market: stockcn
  enabled_feeds: [kline, instrument]
  hosts: [push2.eastmoney.com, push2his.eastmoney.com]
  kline:
    endpoint: /api/qt/stock/kline/get
    max_bars_per_request: 1205
  rate_limit:
    scope: egress_ip
    requests_per_second: 50
    burst: 20
    max_concurrent: 16
    cooldown: 1s
    request_timeout: 5s
  local_rate_limit:
`
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "stockcn", "sources", "eastmoney.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(header+tc.body), 0o600))
			t.Setenv(marketfetch.MarketConfigDirEnv, dir)

			_, _, err := marketfetch.LoadSourceRuntime("stockcn", "eastmoney")
			require.Error(t, err)
			_, err = NewLocalRuntime().NewKlinePipeline(timerHandlerStorage{}, "stockcn", marketdata.InstrumentEquity, "5m", "", nil, false)
			require.Error(t, err)
		})
	}

	// 直接向 Provider 构造传入非法 LocalRateLimit 时必须显式报错（NewProvider 返回 error，New 触发 panic），绝不静默降级为 nil limiter。
	badPolicy := &marketdata.LocalRateLimitPolicy{RequestsPerSecond: 999}
	_, err := cneastmoney.NewProvider(cneastmoney.Config{Local: marketdata.NewLocalState(), LocalRateLimit: badPolicy})
	require.Error(t, err)
	require.Panics(t, func() {
		_ = cneastmoney.New(cneastmoney.Config{Local: marketdata.NewLocalState(), LocalRateLimit: badPolicy})
	})
	_, err = hkeastmoney.NewProvider(hkeastmoney.Config{Local: marketdata.NewLocalState(), LocalRateLimit: badPolicy})
	require.Error(t, err)
	require.Panics(t, func() {
		_ = hkeastmoney.New(hkeastmoney.Config{Local: marketdata.NewLocalState(), LocalRateLimit: badPolicy})
	})
}
