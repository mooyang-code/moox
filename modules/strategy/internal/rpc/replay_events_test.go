package rpc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
)

func TestListReplayInstrumentEventsValidationAndBarStartMapping(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)

	// 1. 单市场加密 1h 回放：省略 market 自动回落 spot，频率由 frequency 或 DSL.bar 精确换算 bar_start_time
	started, _ := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		StrategyId:  "s1",
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   ms("2026-09-02"),
		EndTime:     ms("2026-09-03"),
	})
	requireOK(t, int32(started.GetRetInfo().GetCode()), started.GetRetInfo().GetMsg())
	replayID := started.GetReplay().GetReplayId()

	bar1End := time.Date(2026, 9, 2, 1, 0, 0, 0, time.UTC)
	bar2End := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	if err := h.service.Store.AppendReplayBar(h.ctx, store.ReplayBar{
		ReplayID:      replayID,
		BarEndTime:    bar1End,
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{"cash":0.5,"positions":{"BTC-USDT|spot":{"quantity":0.01,"last_price":50,"value":0.5}}}`),
		SummaryJSON:   json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.service.Store.AppendReplayBar(h.ctx, store.ReplayBar{
		ReplayID:      replayID,
		BarEndTime:    bar2End,
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{"cash":1,"positions":{}}`),
		SummaryJSON:   json.RawMessage(`{"ledger":{"liquidated":["BTC-USDT|spot"]}}`),
	}); err != nil {
		t.Fatal(err)
	}

	// 参数校验
	noInst, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{ReplayId: replayID})
	requireFail(t, int32(noInst.GetRetInfo().GetCode()), noInst.GetRetInfo().GetMsg(), "instrument_id 不能为空")

	badMarket, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{ReplayId: replayID, InstrumentId: "BTC-USDT", Market: "futures"})
	requireFail(t, int32(badMarket.GetRetInfo().GetCode()), badMarket.GetRetInfo().GetMsg(), "无效")

	badFreq, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{ReplayId: replayID, InstrumentId: "BTC-USDT", Frequency: "bad"})
	requireFail(t, int32(badFreq.GetRetInfo().GetCode()), badFreq.GetRetInfo().GetMsg(), "不受支持")

	// 正常查询（未声明 DSL.bar 且省略 frequency 时 bar_start_time 为 0；传入 frequency 或 DSL 含 bar 时精确换算 bar_start_time）
	rspNoFreq, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{
		ReplayId:     replayID,
		InstrumentId: "BTC-USDT",
	})
	requireOK(t, int32(rspNoFreq.GetRetInfo().GetCode()), rspNoFreq.GetRetInfo().GetMsg())
	if len(rspNoFreq.GetEvents()) != 2 || rspNoFreq.GetEvents()[0].GetBarStartTime() != 0 {
		t.Fatalf("无频率且 DSL 无 bar 时 bar_start_time 应为 0：%+v", rspNoFreq.GetEvents())
	}

	rsp, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{
		ReplayId:     replayID,
		InstrumentId: "BTC-USDT",
		Frequency:    "1h",
	})
	requireOK(t, int32(rsp.GetRetInfo().GetCode()), rsp.GetRetInfo().GetMsg())
	if len(rsp.GetEvents()) != 2 {
		t.Fatalf("应返回 2 条事件，实际 %d：%+v", len(rsp.GetEvents()), rsp.GetEvents())
	}
	ev0, ev1 := rsp.GetEvents()[0], rsp.GetEvents()[1]
	if ev0.GetAction() != store.EventOpenLong || ev0.GetBarEndTime() != bar1End.UnixMilli() || ev0.GetBarStartTime() != bar1End.Add(-time.Hour).UnixMilli() {
		t.Fatalf("第 1 条事件不符：%+v", ev0)
	}
	if ev1.GetAction() != store.EventLiquidated || ev1.GetBarEndTime() != bar2End.UnixMilli() || ev1.GetBarStartTime() != bar2End.Add(-time.Hour).UnixMilli() || ev1.GetPrice() != 50 {
		t.Fatalf("第 2 条事件不符：%+v", ev1)
	}

	// DSL 声明 bar: 1h 时省略 frequency 也能换算 bar_start_time
	barDSL := "bar: 1h\n" + demoDSL
	withBar, _ := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		DslYaml:     barDSL,
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   ms("2026-09-02"),
		EndTime:     ms("2026-09-03"),
	})
	requireOK(t, int32(withBar.GetRetInfo().GetCode()), withBar.GetRetInfo().GetMsg())
	withBarID := withBar.GetReplay().GetReplayId()
	if err := h.service.Store.AppendReplayBar(h.ctx, store.ReplayBar{
		ReplayID:      withBarID,
		BarEndTime:    bar1End,
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{"cash":0.5,"positions":{"BTC-USDT|spot":{"quantity":0.01,"last_price":50,"value":0.5}}}`),
		SummaryJSON:   json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	rspFromDSL, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{
		ReplayId:     withBarID,
		InstrumentId: "BTC-USDT",
	})
	requireOK(t, int32(rspFromDSL.GetRetInfo().GetCode()), rspFromDSL.GetRetInfo().GetMsg())
	if len(rspFromDSL.GetEvents()) != 1 || rspFromDSL.GetEvents()[0].GetBarStartTime() != bar1End.Add(-time.Hour).UnixMilli() {
		t.Fatalf("DSL 声明 bar 时省略 frequency 也应换算 bar_start_time：%+v", rspFromDSL.GetEvents())
	}

	// 2. 多市场回放（spot + swap）：省略 market 必须拒绝，指定 market 时隔离现货与永续
	dual, _ := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		StrategyId:  "s1",
		FactorTasks: map[string]string{"spot": "ftask_a", "swap": "ftask_swap"},
		StartTime:   ms("2026-09-02"),
		EndTime:     ms("2026-09-03"),
	})
	requireOK(t, int32(dual.GetRetInfo().GetCode()), dual.GetRetInfo().GetMsg())
	dualID := dual.GetReplay().GetReplayId()
	if err := h.service.Store.AppendReplayBar(h.ctx, store.ReplayBar{
		ReplayID:      dualID,
		BarEndTime:    bar1End,
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{"cash":0.5,"positions":{"BTC-USDT|spot":{"quantity":1,"last_price":100,"value":100},"BTC-USDT|swap":{"quantity":-2,"last_price":100,"value":-200}}}`),
		SummaryJSON:   json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	missingMarket, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{ReplayId: dualID, InstrumentId: "BTC-USDT"})
	requireFail(t, int32(missingMarket.GetRetInfo().GetCode()), missingMarket.GetRetInfo().GetMsg(), "必须指定 market")

	swapOnly, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{ReplayId: dualID, InstrumentId: "BTC-USDT", Market: "swap", Frequency: "1h"})
	requireOK(t, int32(swapOnly.GetRetInfo().GetCode()), swapOnly.GetRetInfo().GetMsg())
	if len(swapOnly.GetEvents()) != 1 || swapOnly.GetEvents()[0].GetAction() != store.EventOpenShort || swapOnly.GetEvents()[0].GetQuantity() != -2 {
		t.Fatalf("永续信号隔离不符：%+v", swapOnly.GetEvents())
	}

	// 3. A 股日线（cn_stock, 1d）：真实 equity 单市场回放省略 market 自动推导为 equity，上海 15:00 收盘（UTC 07:00）映射回 UTC 00:00 日期键
	cnID := "replay-cn-daily"
	if err := h.service.Store.CreateReplay(h.ctx, store.Replay{
		ReplayID:  cnID,
		DSLYaml:   demoDSL,
		DSLHash:   "sha256:cn",
		Calendar:  "cn_stock",
		SpaceID:   "crypto",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_cn", ViewGeneration: "idx@b1"}},
		Input:     store.ReplayInputView,
		StartTime: time.Date(2026, 8, 31, 16, 0, 0, 0, time.UTC),
		EndTime:   time.Date(2026, 9, 9, 16, 0, 0, 0, time.UTC),
		CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	// 2026-09-02 是周三（A 股交易日），收盘为上海 15:00 = UTC 07:00，Storage 日期键为 2026-09-02T00:00:00Z
	cnBarEnd := time.Date(2026, 9, 2, 7, 0, 0, 0, time.UTC)
	cnExpectedStart := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	if err := h.service.Store.AppendReplayBar(h.ctx, store.ReplayBar{
		ReplayID:      cnID,
		BarEndTime:    cnBarEnd,
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{"cash":0,"positions":{"000001.SZ|equity":{"quantity":100,"last_price":12.3,"value":1230}}}`),
		SummaryJSON:   json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	cnEvents, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{
		ReplayId:     cnID,
		InstrumentId: "000001.SZ",
		Frequency:    "1d",
	})
	requireOK(t, int32(cnEvents.GetRetInfo().GetCode()), cnEvents.GetRetInfo().GetMsg())
	if len(cnEvents.GetEvents()) != 1 || cnEvents.GetEvents()[0].GetBarStartTime() != cnExpectedStart.UnixMilli() {
		t.Fatalf("A 股日线省略 market 自动推导 equity 与 bar_start_time 换算不符：got=%+v wantStart=%d", cnEvents.GetEvents(), cnExpectedStart.UnixMilli())
	}

	// 4. A 股日内（cn_stock, 5m）：午后开盘首根 13:00-13:05（上海）= 05:00-05:05（UTC）精确换算
	cn5mID := "replay-cn-5m"
	if err := h.service.Store.CreateReplay(h.ctx, store.Replay{
		ReplayID:  cn5mID,
		DSLYaml:   demoDSL,
		DSLHash:   "sha256:cn5m",
		Calendar:  "cn_stock",
		SpaceID:   "crypto",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn_5m", DatasetID: "dataset_cn_5m", ViewGeneration: "idx@b1"}},
		Input:     store.ReplayInputView,
		StartTime: time.Date(2026, 9, 2, 1, 30, 0, 0, time.UTC),
		EndTime:   time.Date(2026, 9, 2, 7, 0, 0, 0, time.UTC),
		CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	cn5mEnd := time.Date(2026, 9, 2, 5, 5, 0, 0, time.UTC)
	cn5mExpectedStart := time.Date(2026, 9, 2, 5, 0, 0, 0, time.UTC)
	if err := h.service.Store.AppendReplayBar(h.ctx, store.ReplayBar{
		ReplayID:      cn5mID,
		BarEndTime:    cn5mEnd,
		Status:        "ok",
		TargetsJSON:   json.RawMessage(`[]`),
		PositionsJSON: json.RawMessage(`{"cash":0,"positions":{"000001.SZ|equity":{"quantity":200,"last_price":12.5,"value":2500}}}`),
		SummaryJSON:   json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	cn5mEvents, _ := h.service.ListReplayInstrumentEvents(h.ctx, &strategypb.ListReplayInstrumentEventsReq{
		ReplayId:     cn5mID,
		InstrumentId: "000001.SZ",
		Frequency:    "5m",
	})
	requireOK(t, int32(cn5mEvents.GetRetInfo().GetCode()), cn5mEvents.GetRetInfo().GetMsg())
	if len(cn5mEvents.GetEvents()) != 1 || cn5mEvents.GetEvents()[0].GetBarStartTime() != cn5mExpectedStart.UnixMilli() {
		t.Fatalf("A 股 5m 日内 bar_start_time 换算不符：got=%+v wantStart=%d", cn5mEvents.GetEvents(), cn5mExpectedStart.UnixMilli())
	}
}
