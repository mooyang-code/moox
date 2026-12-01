package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func newReplay(id string, created time.Time) Replay {
	return Replay{ReplayID: id, DSLYaml: "name: demo", DSLHash: testHash, Calendar: "crypto_24x7", SpaceID: "space", Tasks: map[string]ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: testNow, EndTime: testNow.Add(24 * time.Hour), SpotFeeBps: 10, CreatedAt: created}
}

func TestReplayLifecycle(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, newReplay("p1", testNow)); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateReplay(ctx, newReplay("p2", testNow.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetReplay(ctx, "p1")
	if err != nil || got.Status != ReplayQueued || got.SpotFeeBps != 10 || got.ProgressTime != nil || string(got.MetricsJSON) != "{}" {
		t.Fatalf("回放不符：%+v err=%v", got, err)
	}
	claimed, found, err := repo.ClaimNextReplay(ctx, testNow)
	if err != nil || !found || claimed.ReplayID != "p1" || claimed.Status != ReplayRunning {
		t.Fatalf("应认领最早的 pending 回放：%+v found=%v err=%v", claimed, found, err)
	}
	if err := repo.UpdateReplayProgress(ctx, "p1", testNow.Add(time.Hour), testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendReplayBar(ctx, ReplayBar{ReplayID: "p1", BarEndTime: testNow.Add(time.Hour), Status: "ok", TargetsJSON: json.RawMessage(`[]`), PositionsJSON: json.RawMessage(`{}`), SummaryJSON: json.RawMessage(`{}`), Equity: 100, SpotValue: 40, SwapValue: -10, SwapGrossValue: 110}); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishReplay(ctx, "p1", ReplaySucceeded, json.RawMessage(`{"total_return":0.1}`), "", testNow); err != nil {
		t.Fatal(err)
	}
	done, err := repo.GetReplay(ctx, "p1")
	if err != nil || done.Status != ReplaySucceeded || string(done.MetricsJSON) != `{"total_return":0.1}` || done.ProgressTime == nil {
		t.Fatalf("完成状态不符：%+v err=%v", done, err)
	}
	bars, total, err := repo.ListReplayBars(ctx, "p1", 0, 10, false)
	if err != nil || total != 1 || len(bars) != 1 || bars[0].Equity != 100 || bars[0].SwapGrossValue != 110 {
		t.Fatalf("回放周期不符：%+v total=%d err=%v", bars, total, err)
	}
	briefBars, briefTotal, err := repo.ListReplayBars(ctx, "p1", 0, 10, true)
	if err != nil || briefTotal != 1 || len(briefBars) != 1 || briefBars[0].SwapGrossValue != 110 {
		t.Fatalf("brief 回放周期不符：%+v total=%d err=%v", briefBars, briefTotal, err)
	}
	if err := repo.CancelReplay(ctx, "p2", testNow); err != nil {
		t.Fatal(err)
	}
	if status, err := repo.ReplayStatus(ctx, "p2"); err != nil || status != ReplayCancelled {
		t.Fatalf("取消状态不符：%s err=%v", status, err)
	}
	if err := repo.CancelReplay(ctx, "p2", testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("已取消的回放不应再次取消：%v", err)
	}
	listed, total, err := repo.ListReplays(ctx, "space", 0, 10)
	if err != nil || total != 2 || len(listed) != 2 || listed[0].ReplayID != "p2" {
		t.Fatalf("列表不符：%+v total=%d err=%v", listed, total, err)
	}
	if _, found, err := repo.ClaimNextReplay(ctx, testNow); err != nil || found {
		t.Fatalf("没有 pending 回放时不应认领：found=%v err=%v", found, err)
	}
}

// S24（存储部分）：进程重启把遗留的 running 回放标记为 failed(interrupted)，已写入的 bars 保留。
func TestMarkRunningReplaysInterruptedKeepsBars(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, newReplay("p1", testNow)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendReplayBar(ctx, ReplayBar{ReplayID: "p1", BarEndTime: testNow.Add(time.Hour), Status: "ok", TargetsJSON: json.RawMessage(`[]`), PositionsJSON: json.RawMessage(`{}`), SummaryJSON: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	affected, err := repo.MarkRunningReplaysInterrupted(ctx, testNow.Add(time.Hour))
	if err != nil || affected != 1 {
		t.Fatalf("应标记 1 个回放：affected=%d err=%v", affected, err)
	}
	interrupted, err := repo.GetReplay(ctx, "p1")
	if err != nil || interrupted.Status != ReplayFailed || interrupted.Error != "interrupted" {
		t.Fatalf("状态不符：%+v err=%v", interrupted, err)
	}
	if _, total, err := repo.ListReplayBars(ctx, "p1", 0, 10, false); err != nil || total != 1 {
		t.Fatalf("已写入的周期应保留：total=%d err=%v", total, err)
	}
}

func TestRetentionDeletesOldItemsAndReplays(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	seedEnabledInstance(t, repo, "i1", "session-1", nil)
	mustCommit(t, repo, okResult("r1", "i1", "session-1", 1, PublishNone), []ResultItem{{RuleID: "r", InstrumentID: "BTC-USDT", Stage: "weighted"}}, testNow)
	mustCommit(t, repo, okResult("r2", "i1", "session-1", 2, PublishNone), []ResultItem{{RuleID: "r", InstrumentID: "BTC-USDT", Stage: "weighted"}}, testNow)
	deleted, err := repo.DeleteResultItemsBefore(ctx, testNow.Add(90*time.Minute))
	if err != nil || deleted != 1 {
		t.Fatalf("应删除 1 条明细：deleted=%d err=%v", deleted, err)
	}
	if items, err := repo.ListResultItems(ctx, "r1"); err != nil || len(items) != 0 {
		t.Fatalf("旧结果的明细应被清理：%+v err=%v", items, err)
	}
	if got, err := repo.GetResult(ctx, "r1"); err != nil || got.ResultID != "r1" {
		t.Fatalf("结果主表应保留：%+v err=%v", got, err)
	}
	if err := repo.CreateReplay(ctx, newReplay("p1", testNow)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	if removed, err := repo.DeleteReplaysBefore(ctx, testNow.Add(time.Hour)); err != nil || removed != 0 {
		t.Fatalf("运行中的回放不应被清理：removed=%d err=%v", removed, err)
	}
	if err := repo.FinishReplay(ctx, "p1", ReplayFailed, nil, "boom", testNow); err != nil {
		t.Fatal(err)
	}
	if removed, err := repo.DeleteReplaysBefore(ctx, testNow.Add(time.Hour)); err != nil || removed != 1 {
		t.Fatalf("已结束的旧回放应被清理：removed=%d err=%v", removed, err)
	}
}

// 明细按自身的 c_ctime 分批删除，直到没有过期行。
func TestRetentionDeletesItemsInBatches(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	seedEnabledInstance(t, repo, "i1", "session-1", nil)
	items := []ResultItem{
		{RuleID: "r", InstrumentID: "A", Stage: "weighted"}, {RuleID: "r", InstrumentID: "B", Stage: "scored"},
		{RuleID: "r", InstrumentID: "C", Stage: "scored"}, {RuleID: "r", InstrumentID: "D", Stage: "missing"}, {RuleID: "r", InstrumentID: "E", Stage: "filtered"},
	}
	mustCommit(t, repo, okResult("r1", "i1", "session-1", 1, PublishNone), items, testNow)
	mustCommit(t, repo, okResult("r2", "i1", "session-1", 3, PublishNone), items[:1], testNow)
	previous := retentionBatch
	retentionBatch = 2
	t.Cleanup(func() { retentionBatch = previous })
	deleted, err := repo.DeleteResultItemsBefore(ctx, testNow.Add(2*time.Hour))
	if err != nil || deleted != 5 {
		t.Fatalf("应分批删除 5 条明细：deleted=%d err=%v", deleted, err)
	}
	if kept, err := repo.ListResultItems(ctx, "r2"); err != nil || len(kept) != 1 {
		t.Fatalf("未过期的明细应保留：%+v err=%v", kept, err)
	}
}

// 过期回放逐个分批删除周期记录后再删任务本身。
func TestRetentionDeletesReplaysInBatches(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, newReplay("p1", testNow)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	for bar := 1; bar <= 5; bar++ {
		if err := repo.AppendReplayBar(ctx, ReplayBar{ReplayID: "p1", BarEndTime: testNow.Add(time.Duration(bar) * time.Hour), Status: "ok", TargetsJSON: []byte(`[]`), PositionsJSON: []byte(`{}`), SummaryJSON: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.FinishReplay(ctx, "p1", ReplaySucceeded, nil, "", testNow); err != nil {
		t.Fatal(err)
	}
	previous := retentionBatch
	retentionBatch = 2
	t.Cleanup(func() { retentionBatch = previous })
	deleted, err := repo.DeleteReplaysBefore(ctx, testNow.Add(time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("应删除 1 个回放：deleted=%d err=%v", deleted, err)
	}
	if _, total, err := repo.ListReplayBars(ctx, "p1", 0, 10, false); err != nil || total != 0 {
		t.Fatalf("周期记录应全部删除：total=%d err=%v", total, err)
	}
}

func TestListReplayInstrumentEventsLifecycleAndMarketIsolation(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	r := newReplay("ev1", testNow)
	r.Tasks["swap"] = ReplayTask{FactorTaskID: "ftask_swap", DatasetID: "dataset_factor_swap", ViewGeneration: "idx"}
	if err := repo.CreateReplay(ctx, r); err != nil {
		t.Fatal(err)
	}
	bars := []struct {
		hour      int
		positions string
		summary   string
	}{
		// bar 1: spot 开多 1.0 @ 100；swap 开空 -2.0 @ 101
		{1, `{"cash":100,"positions":{"BTC-USDT|spot":{"quantity":1,"last_price":100,"value":100},"BTC-USDT|swap":{"quantity":-2,"last_price":101,"value":-202}}}`, `{}`},
		// bar 2: spot 持仓不变（不应出事件）；swap 加空至 -3.0 @ 102
		{2, `{"cash":100,"positions":{"BTC-USDT|spot":{"quantity":1,"last_price":105,"value":105},"BTC-USDT|swap":{"quantity":-3,"last_price":102,"value":-306}}}`, `{}`},
		// bar 3: spot 加多至 1.5 @ 110；swap 减空至 -1.0 @ 103
		{3, `{"cash":50,"positions":{"BTC-USDT|spot":{"quantity":1.5,"last_price":110,"value":165},"BTC-USDT|swap":{"quantity":-1,"last_price":103,"value":-103}}}`, `{}`},
		// bar 4: spot 减多至 0.5 @ 120；swap 反手做多 +2.0 @ 104
		{4, `{"cash":170,"positions":{"BTC-USDT|spot":{"quantity":0.5,"last_price":120,"value":60},"BTC-USDT|swap":{"quantity":2,"last_price":104,"value":208}}}`, `{}`},
		// bar 5: spot 平多；swap 反手做空 -1.5 @ 105
		{5, `{"cash":230,"positions":{"BTC-USDT|swap":{"quantity":-1.5,"last_price":105,"value":-157.5}}}`, `{}`},
		// bar 6: spot 再次开多 0.8 @ 130（用裸键测试非 swap 兼容）；swap 平空
		{6, `{"cash":126,"positions":{"BTC-USDT":{"quantity":0.8,"last_price":130,"value":104}}}`, `{}`},
		// bar 7: spot 缺价清算（summary.ledger.liquidated 含 BTC-USDT）
		{7, `{"cash":230,"positions":{}}`, `{"ledger":{"liquidated":["BTC-USDT"]}}`},
		// bar 8: 空仓保持（不应出事件）
		{8, `{"cash":230,"positions":{}}`, `{}`},
	}
	for _, b := range bars {
		if err := repo.AppendReplayBar(ctx, ReplayBar{
			ReplayID:      "ev1",
			BarEndTime:    testNow.Add(time.Duration(b.hour) * time.Hour),
			Status:        "ok",
			TargetsJSON:   json.RawMessage(`[]`),
			PositionsJSON: json.RawMessage(b.positions),
			SummaryJSON:   json.RawMessage(b.summary),
		}); err != nil {
			t.Fatal(err)
		}
	}

	spotEvents, err := repo.ListReplayInstrumentEvents(ctx, "ev1", "BTC-USDT", "spot")
	if err != nil {
		t.Fatal(err)
	}
	wantSpot := []struct {
		hour    int
		action  string
		prevQty float64
		qty     float64
		price   float64
	}{
		{1, EventOpenLong, 0, 1, 100},
		{3, EventAddLong, 1, 1.5, 110},
		{4, EventReduceLong, 1.5, 0.5, 120},
		{5, EventCloseLong, 0.5, 0, 120},
		{6, EventOpenLong, 0, 0.8, 130},
		{7, EventLiquidated, 0.8, 0, 130},
	}
	if len(spotEvents) != len(wantSpot) {
		t.Fatalf("spot 事件数不符：got=%d want=%d (%+v)", len(spotEvents), len(wantSpot), spotEvents)
	}
	for i, w := range wantSpot {
		got := spotEvents[i]
		if !got.BarEndTime.Equal(testNow.Add(time.Duration(w.hour)*time.Hour)) || got.Action != w.action || got.PrevQuantity != w.prevQty || got.Quantity != w.qty || got.Price != w.price {
			t.Fatalf("spot 第 %d 条事件不符：got=%+v want=%+v", i, got, w)
		}
	}

	swapEvents, err := repo.ListReplayInstrumentEvents(ctx, "ev1", "BTC-USDT", "swap")
	if err != nil {
		t.Fatal(err)
	}
	wantSwap := []struct {
		hour    int
		action  string
		prevQty float64
		qty     float64
		price   float64
	}{
		{1, EventOpenShort, 0, -2, 101},
		{2, EventAddShort, -2, -3, 102},
		{3, EventReduceShort, -3, -1, 103},
		{4, EventReverseShortToLong, -1, 2, 104},
		{5, EventReverseLongToShort, 2, -1.5, 105},
		{6, EventCloseShort, -1.5, 0, 105},
	}
	if len(swapEvents) != len(wantSwap) {
		t.Fatalf("swap 事件数不符（不得串入裸键 spot 持仓）：got=%d want=%d (%+v)", len(swapEvents), len(wantSwap), swapEvents)
	}
	for i, w := range wantSwap {
		got := swapEvents[i]
		if !got.BarEndTime.Equal(testNow.Add(time.Duration(w.hour)*time.Hour)) || got.Action != w.action || got.PrevQuantity != w.prevQty || got.Quantity != w.qty || got.Price != w.price {
			t.Fatalf("swap 第 %d 条事件不符：got=%+v want=%+v", i, got, w)
		}
	}

	emptyEvents, err := repo.ListReplayInstrumentEvents(ctx, "ev1", "ETH-USDT", "spot")
	if err != nil || len(emptyEvents) != 0 {
		t.Fatalf("未持有标的应返回空事件列表：got=%+v err=%v", emptyEvents, err)
	}
}
