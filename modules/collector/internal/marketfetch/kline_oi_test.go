package marketfetch

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

type stubOIFieldSource struct {
	providerID string
	values     map[time.Time]map[string]marketdata.FieldValue
	err        error
	lastReq    marketdata.FieldRequest
}

func (s *stubOIFieldSource) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{ID: s.providerID, SourceID: "swap_http", DisplayName: s.providerID}
}

func (s *stubOIFieldSource) FieldSpecs() []marketdata.FieldSpec {
	return OIFieldSpecs()
}

func (s *stubOIFieldSource) FetchFields(_ context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	s.lastReq = req
	if s.err != nil {
		return nil, s.err
	}
	return s.values, nil
}

// 端到端验证 KlinePipeline 对持仓量与多空比附加字段的读写闭环：
//   - 选中的目标精确写出 5 列，未选中的目标不写；
//   - 实时批次遇 ErrNoClosedBar 时按提供方失败拒绝写库（绝不写空列行）；
//   - 历史回补早于交易所保留期返回空表时，K 线行仍正常落盘且 OI/LS 列留空；
//   - 推送提交器（KlineCommitter）防御性拦截缺失 OI/LS 列的行并提示改用 local。
func TestKlinePipelineOIFieldsEndToEndAndStreamGuard(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	now := t1.Add(time.Hour + time.Minute)
	bars := []marketdata.NormalizedKline{
		{
			SubjectID: "BTC-USDT", ProviderID: "binance", SourceID: "swap_http", ProviderSymbol: "BTCUSDT",
			Frequency: "1h", BarStart: t0, BarEnd: t1, Open: 50000, High: 50200, Low: 49900, Close: 50100,
			Volume: 100, Amount: 5000000, ProviderTimestamp: t1, FetchedAt: now, RequestID: "oi-e2e",
		},
	}

	source := &stubOIFieldSource{
		providerID: "binance",
		values: map[time.Time]map[string]marketdata.FieldValue{
			t0: {
				domain.FieldOpenInterest:       marketdata.DoubleField(95000.5),
				domain.FieldOIValue:            marketdata.DoubleField(4750025000.0),
				domain.FieldLSAccountRatio:     marketdata.DoubleField(1.65),
				domain.FieldTopLSAccountRatio:  marketdata.DoubleField(1.82),
				domain.FieldTopLSPositionRatio: marketdata.DoubleField(1.38),
			},
		},
	}
	storage := &datasetStorage{}
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(pipelineProvider{id: "binance", sourceID: "swap_http", rows: bars}))
	router, err := marketdata.NewRouter(registry, 1, pipelineClock{now}, func(time.Duration) {})
	require.NoError(t, err)
	extraIDs := []string{
		domain.FieldOpenInterest, domain.FieldOIValue,
		domain.FieldLSAccountRatio, domain.FieldTopLSAccountRatio, domain.FieldTopLSPositionRatio,
	}
	pipeline := &KlinePipeline{
		Router: router, Storage: storage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http",
		Now:           func() time.Time { return now },
		Fields:        []marketdata.FieldSource{source},
		ExtraFieldIDs: extraIDs,
	}
	rtReq := Request{
		BatchID: "oi-rt", BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true,
		SpaceID: "crypto", DatasetID: "ds_oi", Frequency: "1h",
		Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{{
			InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http",
			MarketType: "swap", DataType: "kline", DatasetID: "ds_oi", Frequency: "1h",
			TargetDataTime: t0.Format(time.RFC3339), BarLimit: 1,
		}},
		Targets: []domain.WriteTarget{
			{ID: "t-plain", SpaceID: "crypto", InstanceID: "i1", TaskID: "t0", DatasetID: "ds_plain", Frequency: "1h", TargetDataTime: t0.Format(time.RFC3339), SeriesHash: "h", ExpectedCount: 1, OutputFields: `["open","high","low","close","volume"]`},
			{ID: "t-oi", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "ds_oi", Frequency: "1h", TargetDataTime: t0.Format(time.RFC3339), SeriesHash: "h", ExpectedCount: 1, OutputFields: `["open","high","low","close","volume","open_interest","oi_value","ls_account_ratio","top_ls_account_ratio","top_ls_position_ratio"]`},
		},
	}

	completed, err := pipeline.Execute(context.Background(), rtReq)
	require.NoError(t, err)
	require.Equal(t, "succeeded", completed.Status)
	require.True(t, source.lastReq.Realtime)
	require.Len(t, storage.rows["ds_oi"], 1)
	oiRow := storage.rows["ds_oi"][0]
	require.InDelta(t, 95000.5, findField(oiRow, domain.FieldOpenInterest).GetDoubleValue(), 1e-9)
	require.InDelta(t, 4750025000.0, findField(oiRow, domain.FieldOIValue).GetDoubleValue(), 1e-6)
	require.InDelta(t, 1.65, findField(oiRow, domain.FieldLSAccountRatio).GetDoubleValue(), 1e-12)
	require.InDelta(t, 1.82, findField(oiRow, domain.FieldTopLSAccountRatio).GetDoubleValue(), 1e-12)
	require.InDelta(t, 1.38, findField(oiRow, domain.FieldTopLSPositionRatio).GetDoubleValue(), 1e-12)
	require.Nil(t, findField(storage.rows["ds_plain"][0], domain.FieldOpenInterest), "未选中的目标不得写 OI 列")

	// 实时批次来源返回 ErrNoClosedBar：ds_oi 记为可重试 provider_error 且不写半成品空列行，ds_plain 照常写。
	source.err = marketdata.ErrNoClosedBar
	storage2 := &datasetStorage{}
	pipeline.Storage = storage2
	resFail, err := pipeline.Execute(context.Background(), rtReq)
	require.NoError(t, err)
	require.Len(t, resFail.Items, 1)
	require.Equal(t, string(domain.ItemOutcomeProviderError), resFail.Items[0].Outcome)
	require.Empty(t, storage2.rows["ds_oi"], "实时未发布不得写出缺 OI 列的半成品行")
	require.Len(t, storage2.rows["ds_plain"], 1)

	// 历史回补早于保留窗口返回空表（无错）：ds_oi 正常写入基础 K 线行、OI 列留空。
	// 使用全新 bars 副本，避免复用前一轮被管线写入 Extra 的切片。
	histBars := append([]marketdata.NormalizedKline(nil), bars...)
	histBars[0].Extra = nil
	histRegistry := marketdata.NewRegistry()
	require.NoError(t, histRegistry.Register(pipelineProvider{id: "binance", sourceID: "swap_http", rows: histBars}))
	histRouter, err := marketdata.NewRouter(histRegistry, 1, pipelineClock{now}, func(time.Duration) {})
	require.NoError(t, err)
	source.err = nil
	source.values = map[time.Time]map[string]marketdata.FieldValue{}
	storage3 := &datasetStorage{}
	pipeline.Router = histRouter
	pipeline.Storage = storage3
	histCompleted, err := pipeline.Execute(context.Background(), Request{
		BatchID: "oi-hist", BatchKind: domain.BatchKindBackfill,
		SpaceID: "crypto", DatasetID: "ds_oi", Frequency: "1h",
		Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{{
			InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http",
			MarketType: "swap", DataType: "kline", DatasetID: "ds_oi", Frequency: "1h",
			StartTime: t0.Format(time.RFC3339), EndTime: t1.Format(time.RFC3339), BarLimit: 1,
		}},
		Targets: []domain.WriteTarget{
			{ID: "t-oi", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "ds_oi", Frequency: "1h", OutputFields: `["open","high","low","close","volume","open_interest"]`},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "succeeded", histCompleted.Status)
	require.Len(t, storage3.rows["ds_oi"], 1)
	require.Nil(t, findField(storage3.rows["ds_oi"][0], domain.FieldOpenInterest))

	// 推送提交器（KlineCommitter）防御性拦截缺失 open_interest 的批次并提示改用 local（不含 scf）。
	period := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	plan.Datasets[0].OutputFields = []string{"close", domain.FieldOpenInterest}
	committer := NewKlineCommitter(&capturingPeriodStorage{}, plan.Market)
	btc := testSwapBar("BTC-USDT", "", period, 1)
	eth := testSwapBar("ETH-USDT", "", period, 2)
	_, _, _, err = committer.periodRows(KlineBatch{
		SpaceID: "crypto", BatchID: "stream-oi", Market: plan.Market,
		Dataset: plan.Datasets[0], Period: period, Bars: []marketdata.NormalizedKline{btc, eth},
		Origin: KlineOriginStreaming,
	})
	require.ErrorContains(t, err, domain.FieldOpenInterest)
	require.ErrorContains(t, err, "改用 local）")

	// 组合字段（funding_rate + premium_index）：推送拦截同样精确提示“改用 local）”，而非“local 或 scf”。
	planCombo := swapTestPlan(period)
	planCombo.Datasets[0].OutputFields = []string{"close", domain.FieldFundingRate, domain.FieldPremiumIndex}
	btcWithFunding := testSwapBar("BTC-USDT", "", period, 1)
	btcWithFunding.Extra = map[string]marketdata.FieldValue{domain.FieldFundingRate: marketdata.DoubleField(0.0001)}
	ethWithFunding := testSwapBar("ETH-USDT", "", period, 2)
	ethWithFunding.Extra = map[string]marketdata.FieldValue{domain.FieldFundingRate: marketdata.DoubleField(0.0001)}
	_, _, _, err = committer.periodRows(KlineBatch{
		SpaceID: "crypto", BatchID: "stream-combo", Market: planCombo.Market,
		Dataset: planCombo.Datasets[0], Period: period, Bars: []marketdata.NormalizedKline{btcWithFunding, ethWithFunding},
		Origin: KlineOriginStreaming,
	})
	require.ErrorContains(t, err, domain.FieldPremiumIndex)
	require.ErrorContains(t, err, "改用 local）")
}

// 验证 RespectParentDeadline：
//   - SCF 默认（false）仍严格受 MOOX_FETCH_TIMEOUT_SECONDS（默认 60s）截断；
//   - 本地执行端（true）严格沿用调用方传入的周期截止时间（例如 allowed_lateness_seconds=180s 或本地补采 90s），
//     不被云函数 60 秒上限截断。
func TestHandlerRespectParentDeadlineVsSCFCap(t *testing.T) {
	t.Setenv("MOOX_FETCH_TIMEOUT_SECONDS", "")
	scheduled := time.Now().UTC().Truncate(time.Minute)
	plan := &Plan{
		V:        1,
		Executor: PlanExecutorLocal,
		Market:   PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"},
		Fetch:    PlanFetch{Concurrency: 2},
		Datasets: []PlanDataset{{
			DatasetID: "ds_oi_1m", Frequency: "1m", LatenessS: 300,
			OutputFields: []string{"close", domain.FieldOpenInterest},
			Copies: []PlanCopy{{
				From: 1000, Hash: "h", Count: 1,
				Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}},
			}},
		}},
	}
	captureBudget := func(respectParent bool) time.Duration {
		var budget time.Duration
		h := &Handler{
			SpaceID:               "crypto",
			RespectParentDeadline: respectParent,
			NewStorage:            func() (Storage, error) { return &datasetStorage{}, nil },
			Execute: func(ctx context.Context, _ Request, _ Storage) (*BatchCompleted, error) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				budget = time.Until(deadline)
				return &BatchCompleted{Status: "succeeded"}, nil
			},
		}
		rsp, err := h.RunPlan(context.Background(), plan, PlanRun{
			RequestID: "r-budget", FunctionName: "local-crypto-binance-swap",
			Scheduled: scheduled, Entry: scheduled,
		})
		require.NoError(t, err)
		require.True(t, rsp.Success)
		return budget
	}

	scfBudget := captureBudget(false)
	require.LessOrEqual(t, scfBudget, 61*time.Second, "SCF 模式必须保留 60 秒平台超时上限")
	localBudget := captureBudget(true)
	require.Greater(t, localBudget, 180*time.Second, "本地执行端必须沿用周期 StorageDeadline（300s），不得被 60 秒上限截断")
}

// 验证持仓量/多空比拆批与 OKX 4 分钟定稿等待：
//   - 同市场同频率下普通数据集（LatenessS=25）与 OI 数据集（LatenessS=480）自动拆成两个 PlannedRequest，互不拉低截止；
//   - OKX OI 请求自动设置 EarliestStart = barEnd + 4m，Binance OI 不设额外定稿等待；
//   - RunPlan 先执行立即就绪的普通数据集，再等待 OKX OI 的 EarliestStart（若等待期 ctx 取消不会提前发请求）。
func TestPlanBuildRequestsIsolatesOIAndDelaysOKXSettle(t *testing.T) {
	scheduled := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	okxPlan := &Plan{
		V:        1,
		Executor: PlanExecutorLocal,
		Market:   PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "okx", SourceID: "okx", MarketType: "swap"},
		Fetch:    PlanFetch{Concurrency: 2},
		Datasets: []PlanDataset{
			{
				DatasetID: "ds_plain_1h", Frequency: "1h", LatenessS: 25,
				OutputFields: []string{"close"},
				Copies:       []PlanCopy{{From: 1000, Hash: "h1", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
			},
			{
				DatasetID: "ds_oi_1h", Frequency: "1h", LatenessS: OKXRubikDefaultLatenessSeconds,
				OutputFields: []string{"close", domain.FieldOpenInterest},
				Copies:       []PlanCopy{{From: 1000, Hash: "h2", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
			},
		},
	}
	planned, err := okxPlan.BuildRequests("crypto", "local-crypto-okx-swap", "req-1", scheduled)
	require.NoError(t, err)
	require.Len(t, planned, 2, "同频率的普通数据集与 OI 数据集必须拆成两个独立请求")
	require.Equal(t, "ds_plain_1h", planned[0].Request.DatasetID)
	require.Equal(t, scheduled.Add(25*time.Second), planned[0].StorageDeadline)
	require.True(t, planned[0].EarliestStart.IsZero())
	require.Equal(t, "ds_oi_1h", planned[1].Request.DatasetID)
	require.Equal(t, scheduled.Add(time.Duration(OKXRubikDefaultLatenessSeconds)*time.Second), planned[1].StorageDeadline)
	require.Equal(t, scheduled.Add(OKXRubikSettleDelay), planned[1].EarliestStart, "OKX OI 必须推迟到收盘后 4 分钟定稿再起取")

	// Binance 同样拆批避免低延迟普通任务拉低 OI 截止，但不强加 OKX 4 分钟定稿等待。
	binancePlan := *okxPlan
	binancePlan.Market.Provider = "binance"
	binancePlan.Market.SourceID = "swap_http"
	bPlanned, err := binancePlan.BuildRequests("crypto", "local-crypto-binance-swap", "req-2", scheduled)
	require.NoError(t, err)
	require.Len(t, bPlanned, 2)
	require.Equal(t, scheduled.Add(25*time.Second), bPlanned[0].StorageDeadline)
	require.Equal(t, scheduled.Add(time.Duration(OKXRubikDefaultLatenessSeconds)*time.Second), bPlanned[1].StorageDeadline)
	require.True(t, bPlanned[1].EarliestStart.IsZero(), "币安 OI 不应附带 OKX 4 分钟定稿等待")

	// RunPlan 在收盘瞬间触发：ds_plain_1h 立即执行完成，随后阻塞等待 ds_oi_1h 的 EarliestStart，ctx 取消后不会提前拉取 ds_oi_1h。
	var executed []string
	h := &Handler{
		SpaceID:               "crypto",
		RespectParentDeadline: true,
		Now:                   func() time.Time { return scheduled.Add(6 * time.Second) },
		NewStorage:            func() (Storage, error) { return &datasetStorage{}, nil },
		Execute: func(_ context.Context, req Request, _ Storage) (*BatchCompleted, error) {
			executed = append(executed, req.DatasetID)
			return &BatchCompleted{Status: "succeeded"}, nil
		},
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	rsp, err := h.RunPlan(runCtx, okxPlan, PlanRun{
		RequestID: "req-run", FunctionName: "local-crypto-okx-swap",
		Scheduled: scheduled, Entry: scheduled.Add(6 * time.Second),
	})
	require.NoError(t, err)
	require.False(t, rsp.Success)
	require.Equal(t, []string{"ds_plain_1h"}, executed, "普通数据集应先完成，OKX OI 必须等到收盘+4m，绝不能提前执行")

	// R2-2 回归：币安整点同时到期 [oi_5m, plain_1h, plain_5m]（故意逆序排列且全部 20s 截止），
	// RunPlan 必须先执行全部普通 K 线（plain_5m -> plain_1h），最后才执行 oi_5m，绝不让 5m OI 挤掉 1h 普通 K 线。
	binanceMulti := &Plan{
		V:        1,
		Executor: PlanExecutorLocal,
		Market:   PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"},
		Fetch:    PlanFetch{Concurrency: 2, NotBeforeMS: 8000},
		Datasets: []PlanDataset{
			{
				DatasetID: "ds_oi_5m", Frequency: "5m", LatenessS: 20,
				OutputFields: []string{"close", domain.FieldOpenInterest},
				Copies:       []PlanCopy{{From: 1000, Hash: "ho", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
			},
			{
				DatasetID: "ds_plain_1h", Frequency: "1h", LatenessS: 20,
				OutputFields: []string{"close"},
				Copies:       []PlanCopy{{From: 1000, Hash: "h1", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
			},
			{
				DatasetID: "ds_plain_5m", Frequency: "5m", LatenessS: 20,
				OutputFields: []string{"close"},
				Copies:       []PlanCopy{{From: 1000, Hash: "h5", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
			},
		},
	}
	var order []string
	hOrder := &Handler{
		SpaceID:               "crypto",
		RespectParentDeadline: true,
		Now:                   func() time.Time { return scheduled.Add(8 * time.Second) },
		NewStorage:            func() (Storage, error) { return &datasetStorage{}, nil },
		Execute: func(_ context.Context, req Request, _ Storage) (*BatchCompleted, error) {
			order = append(order, req.DatasetID)
			return &BatchCompleted{Status: "succeeded"}, nil
		},
	}
	orderRsp, err := hOrder.RunPlan(context.Background(), binanceMulti, PlanRun{
		RequestID: "req-order", FunctionName: "local-crypto-binance-swap",
		Scheduled: scheduled, Entry: scheduled.Add(8 * time.Second),
	})
	require.NoError(t, err)
	require.True(t, orderRsp.Success)
	require.Equal(t, []string{"ds_plain_5m", "ds_plain_1h", "ds_oi_5m"}, order, "同起取时刻下普通周期必须全部先于 OI 执行")

	// 逆序摆放的 OKX 计划（[ds_oi_1h, ds_plain_1h]）同样先执行 ds_plain_1h，验证 effectiveStart 排序生效。
	okxReverse := &Plan{
		V: 1, Executor: PlanExecutorLocal,
		Market:   okxPlan.Market,
		Fetch:    okxPlan.Fetch,
		Datasets: []PlanDataset{okxPlan.Datasets[1], okxPlan.Datasets[0]},
	}
	var okxRevExec []string
	hRev := &Handler{
		SpaceID: "crypto", RespectParentDeadline: true,
		Now:        func() time.Time { return scheduled.Add(6 * time.Second) },
		NewStorage: func() (Storage, error) { return &datasetStorage{}, nil },
		Execute: func(_ context.Context, req Request, _ Storage) (*BatchCompleted, error) {
			okxRevExec = append(okxRevExec, req.DatasetID)
			return &BatchCompleted{Status: "succeeded"}, nil
		},
	}
	revCtx, revCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer revCancel()
	_, err = hRev.RunPlan(revCtx, okxReverse, PlanRun{
		RequestID: "req-rev", FunctionName: "local-crypto-okx-swap",
		Scheduled: scheduled, Entry: scheduled.Add(6 * time.Second),
	})
	require.NoError(t, err)
	require.Equal(t, []string{"ds_plain_1h"}, okxRevExec, "逆序 OKX 计划仍须先执行普通 K 线再等待 OI 定稿")

	// EarliestStart >= StorageDeadline 时直接判 expired（不白等 4 分钟、不调 Execute）。
	expiredOKX := &Plan{
		V: 1, Executor: PlanExecutorLocal,
		Market: okxPlan.Market,
		Fetch:  okxPlan.Fetch,
		Datasets: []PlanDataset{{
			DatasetID: "ds_okx_too_tight", Frequency: "1h", LatenessS: 180, // < 240s EarliestStart
			OutputFields: []string{"close", domain.FieldOpenInterest},
			Copies:       []PlanCopy{{From: 1000, Hash: "ht", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}}},
		}},
	}
	called := false
	hExp := &Handler{
		SpaceID: "crypto", RespectParentDeadline: true,
		Now:        func() time.Time { return scheduled.Add(6 * time.Second) },
		NewStorage: func() (Storage, error) { return &datasetStorage{}, nil },
		Execute: func(_ context.Context, _ Request, _ Storage) (*BatchCompleted, error) {
			called = true
			return &BatchCompleted{Status: "succeeded"}, nil
		},
	}
	started := time.Now()
	expRsp, err := hExp.RunPlan(context.Background(), expiredOKX, PlanRun{
		RequestID: "req-exp", FunctionName: "local-crypto-okx-swap",
		Scheduled: scheduled, Entry: scheduled.Add(6 * time.Second),
	})
	require.NoError(t, err)
	require.False(t, expRsp.Success)
	require.False(t, called, "起取时刻不早于截止时间时不得调用 Execute")
	require.Less(t, time.Since(started), 100*time.Millisecond, "应立即判过期，不能白等 4 分钟")
	results, ok := expRsp.Data.([]PlanRunResult)
	require.True(t, ok)
	require.Len(t, results, 1)
	require.Equal(t, "expired", results[0].Status)
}
