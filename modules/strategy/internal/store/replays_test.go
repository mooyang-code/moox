package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func newReplay(id string, created time.Time) Replay {
	return Replay{
		ReplayID:           id,
		DSLYaml:            "name: demo",
		DSLHash:            testHash,
		Calendar:           "crypto_24x7",
		Bar:                "1h",
		SpaceID:            "space",
		Tasks:              map[string]ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}},
		StartTime:          testNow,
		EndTime:            testNow.Add(24 * time.Hour),
		SpotFeeBps:         10,
		RebalanceThreshold: 0.05,
		CreatedAt:          created,
	}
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
	if err != nil || got.Status != ReplayQueued || got.Bar != "1h" || got.SpotFeeBps != 10 || got.ProgressTime != nil || string(got.MetricsJSON) != "{}" {
		t.Fatalf("回放不符：%+v err=%v", got, err)
	}
	claimed, found, err := repo.ClaimNextReplay(ctx, testNow)
	if err != nil || !found || claimed.ReplayID != "p1" || claimed.Status != ReplayRunning || claimed.Bar != "1h" || claimed.RebalanceThreshold != 0.05 {
		t.Fatalf("应认领最早的 pending 回放：%+v found=%v err=%v", claimed, found, err)
	}
	bar1End := testNow.Add(time.Hour)
	if err := repo.AppendReplayChunk(ctx, "p1",
		[]ReplayBar{{
			ReplayID: "p1", BarEndTime: bar1End, Status: "ok",
			TargetsJSON: json.RawMessage(`[]`), PositionsJSON: json.RawMessage(`{}`), SummaryJSON: json.RawMessage(`{}`),
			Equity: 100, SpotValue: 40, SwapValue: -10, SwapGrossValue: 110,
		}},
		[]ReplayInstrumentEvent{{
			ReplayID: "p1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: bar1End,
			Action: EventOpenLong, PrevQuantity: 0, Quantity: 0.4, Price: 100, Value: 40,
		}},
		testNow,
	); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishReplay(ctx, "p1", ReplaySucceeded, json.RawMessage(`{"total_return":0.1}`), "", testNow); err != nil {
		t.Fatal(err)
	}
	done, err := repo.GetReplay(ctx, "p1")
	if err != nil || done.Status != ReplaySucceeded || string(done.MetricsJSON) != `{"total_return":0.1}` || done.ProgressTime == nil || !done.ProgressTime.Equal(bar1End) {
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
	events, err := repo.ListReplayInstrumentEvents(ctx, "p1", "BTC-USDT", "spot")
	if err != nil || len(events) != 1 || events[0].Action != EventOpenLong || events[0].Price != 100 {
		t.Fatalf("回放事件不符：%+v err=%v", events, err)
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
	if err != nil || total != 2 || len(listed) != 2 || listed[0].ReplayID != "p2" || listed[0].Bar != "1h" || listed[0].RebalanceThreshold != 0.05 {
		t.Fatalf("列表不符：%+v total=%d err=%v", listed, total, err)
	}
	if _, found, err := repo.ClaimNextReplay(ctx, testNow); err != nil || found {
		t.Fatalf("没有 pending 回放时不应认领：found=%v err=%v", found, err)
	}
}

// S24（存储部分）：进程重启把遗留的 running 回放标记为 failed(interrupted)，已写入的 bars 与 events 保留。
func TestMarkRunningReplaysInterruptedKeepsBars(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, newReplay("p1", testNow)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	barEnd := testNow.Add(time.Hour)
	if err := repo.AppendReplayChunk(ctx, "p1",
		[]ReplayBar{{ReplayID: "p1", BarEndTime: barEnd, Status: "ok", TargetsJSON: json.RawMessage(`[]`), PositionsJSON: json.RawMessage(`{}`), SummaryJSON: json.RawMessage(`{}`)}},
		[]ReplayInstrumentEvent{{ReplayID: "p1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: barEnd, Action: EventOpenLong, Quantity: 1, Price: 100, Value: 100}},
		testNow,
	); err != nil {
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
	if evs, err := repo.ListReplayInstrumentEvents(ctx, "p1", "BTC-USDT", "spot"); err != nil || len(evs) != 1 {
		t.Fatalf("已写入的事件应保留：%+v err=%v", evs, err)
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

// 结果按收线时间清理：每个实例最近一条 ok 及其之后的、还没投递完的都保留；从来没有 ok 的实例留最近一条。
func TestRetentionDeletesOldResults(t *testing.T) {
	previous := retentionBatch
	retentionBatch = 1
	t.Cleanup(func() { retentionBatch = previous })
	repo := openTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"i1", "i2", "i3"} {
		seedEnabledInstance(t, repo, id, "session-"+id, nil)
	}
	for bar := 1; bar <= 3; bar++ {
		mustCommit(t, repo, okResult(fmt.Sprintf("a%d", bar), "i1", "session-i1", bar, PublishNone), nil, testNow)
	}
	mustCommit(t, repo, skippedResult("a4", "i1", "session-i1", 4, "no_data"), nil, testNow)
	for bar := 1; bar <= 3; bar++ {
		mustCommit(t, repo, skippedResult(fmt.Sprintf("b%d", bar), "i2", "session-i2", bar, "no_data"), nil, testNow)
	}
	mustCommit(t, repo, okResult("c1", "i3", "session-i3", 1, PublishNone), nil, testNow)
	mustCommit(t, repo, okResult("c2", "i3", "session-i3", 2, PublishNone), nil, testNow)
	mustCommit(t, repo, okResult("c10", "i3", "session-i3", 10, PublishNone), nil, testNow)
	deleted, err := repo.DeleteResultsBefore(ctx, testNow.Add(9*time.Hour))
	if err != nil || deleted != 6 {
		t.Fatalf("应删除 6 条：%d %v", deleted, err)
	}
	var left []string
	if err := repo.db.Raw(`SELECT c_result_id FROM t_strategy_results ORDER BY c_result_id`).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(left, ","); got != "a3,a4,b3,c10" {
		t.Fatalf("留下的结果不符：%s", got)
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

// 过期回放逐个先分批删除事件索引、再分批删除周期记录、最后删任务本身（不依赖外键级联一次删光），且不影响保留回放的事件。
func TestRetentionDeletesReplaysAndEventsInBatches(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, newReplay("p1", testNow)); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateReplay(ctx, newReplay("p2", testNow.Add(2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p1", "p2"} {
		if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
			t.Fatal(err)
		}
		bars := make([]ReplayBar, 0, 5)
		events := make([]ReplayInstrumentEvent, 0, 5)
		for bar := 1; bar <= 5; bar++ {
			barEnd := testNow.Add(time.Duration(bar) * time.Hour)
			bars = append(bars, ReplayBar{
				ReplayID: id, BarEndTime: barEnd, Status: "ok",
				TargetsJSON: []byte(`[]`), PositionsJSON: []byte(`{}`), SummaryJSON: []byte(`{}`),
			})
			action := EventOpenLong
			prevQty, qty := 0.0, 1.0
			if bar%2 == 0 {
				action = EventCloseLong
				prevQty, qty = 1.0, 0.0
			}
			events = append(events, ReplayInstrumentEvent{
				ReplayID: id, Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: barEnd,
				Action: action, PrevQuantity: prevQty, Quantity: qty, Price: 100 + float64(bar), Value: qty * (100 + float64(bar)),
			})
		}
		if err := repo.AppendReplayChunk(ctx, id, bars, events, testNow); err != nil {
			t.Fatal(err)
		}
		if err := repo.FinishReplay(ctx, id, ReplaySucceeded, nil, "", testNow); err != nil {
			t.Fatal(err)
		}
	}
	// 用触发器断言：删除 t_strategy_replays 主记录之前，事件表与周期表必须已由分批语句清空，不能靠外键级联删除。
	if err := repo.ExecForTest(`
		CREATE TRIGGER trg_test_replay_children_cleared
		BEFORE DELETE ON t_strategy_replays
		WHEN EXISTS (SELECT 1 FROM t_strategy_replay_events WHERE c_replay_id = OLD.c_replay_id)
		  OR EXISTS (SELECT 1 FROM t_strategy_replay_bars WHERE c_replay_id = OLD.c_replay_id)
		BEGIN
			SELECT RAISE(ABORT, 'children must be batch-deleted before replay');
		END;
	`); err != nil {
		t.Fatal(err)
	}
	previous := retentionBatch
	retentionBatch = 2
	t.Cleanup(func() { retentionBatch = previous })
	deleted, err := repo.DeleteReplaysBefore(ctx, testNow.Add(time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("应分批删除 1 个过期回放：deleted=%d err=%v", deleted, err)
	}
	if _, total, err := repo.ListReplayBars(ctx, "p1", 0, 10, false); err != nil || total != 0 {
		t.Fatalf("过期回放的周期记录应全部删除：total=%d err=%v", total, err)
	}
	var p1Events int64
	if err := repo.DBForTest().Raw(`SELECT COUNT(*) FROM t_strategy_replay_events WHERE c_replay_id = ?`, "p1").Scan(&p1Events).Error; err != nil || p1Events != 0 {
		t.Fatalf("过期回放的事件记录应全部删除：count=%d err=%v", p1Events, err)
	}
	p2Events, err := repo.ListReplayInstrumentEvents(ctx, "p2", "BTC-USDT", "spot")
	if err != nil || len(p2Events) != 5 {
		t.Fatalf("未过期回放的事件应完整保留：len=%d err=%v", len(p2Events), err)
	}
}

func TestListReplayInstrumentEventsIndexLookupAndChunkAtomicity(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	r := newReplay("ev1", testNow)
	r.Tasks["swap"] = ReplayTask{FactorTaskID: "ftask_swap", DatasetID: "dataset_factor_swap", ViewGeneration: "idx"}
	if err := repo.CreateReplay(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
		t.Fatal(err)
	}

	bar := func(h int) ReplayBar {
		return ReplayBar{
			ReplayID: "ev1", BarEndTime: testNow.Add(time.Duration(h) * time.Hour), Status: "ok",
			TargetsJSON: json.RawMessage(`[]`), PositionsJSON: json.RawMessage(`{}`), SummaryJSON: json.RawMessage(`{}`),
		}
	}
	chunk1Bars := []ReplayBar{bar(1), bar(2), bar(3), bar(4)}
	chunk1Events := []ReplayInstrumentEvent{
		{ReplayID: "ev1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(1 * time.Hour), Action: EventOpenLong, PrevQuantity: 0, Quantity: 1, Price: 100, Value: 100},
		{ReplayID: "ev1", Market: "swap", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(1 * time.Hour), Action: EventOpenShort, PrevQuantity: 0, Quantity: -2, Price: 101, Value: -202},
		{ReplayID: "ev1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(2 * time.Hour), Action: EventCloseLong, PrevQuantity: 1, Quantity: 0, Price: 125, Value: 0},
		{ReplayID: "ev1", Market: "swap", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(2 * time.Hour), Action: EventReverseShortToLong, PrevQuantity: -2, Quantity: 1.5, Price: 104, Value: 156},
		{ReplayID: "ev1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(3 * time.Hour), Action: EventOpenLong, PrevQuantity: 0, Quantity: 0.8, Price: 130, Value: 104},
		{ReplayID: "ev1", Market: "swap", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(3 * time.Hour), Action: EventReverseLongToShort, PrevQuantity: 1.5, Quantity: -1.2, Price: 105, Value: -126},
		{ReplayID: "ev1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(4 * time.Hour), Action: EventLiquidated, PrevQuantity: 0.8, Quantity: 0, Price: 130, Value: 0},
		{ReplayID: "ev1", Market: "swap", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(4 * time.Hour), Action: EventCloseShort, PrevQuantity: -1.2, Quantity: 0, Price: 99, Value: 0},
	}
	if err := repo.AppendReplayChunk(ctx, "ev1", chunk1Bars, chunk1Events, testNow); err != nil {
		t.Fatal(err)
	}

	// 验证非状态变化动作（如已删除的 add_long）被拒绝
	if err := repo.AppendReplayChunk(ctx, "ev1", []ReplayBar{bar(5)}, []ReplayInstrumentEvent{
		{ReplayID: "ev1", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: testNow.Add(5 * time.Hour), Action: "add_long", PrevQuantity: 1, Quantity: 2, Price: 100, Value: 200},
	}, testNow); err == nil || !strings.Contains(err.Error(), "无效") {
		t.Fatalf("非法 action 应被拒绝：%v", err)
	}

	// 验证分块事务原子性：后一条主键冲突时整段回滚，不残留新周期与新事件
	if err := repo.AppendReplayChunk(ctx, "ev1", []ReplayBar{bar(5), bar(4)}, []ReplayInstrumentEvent{
		{ReplayID: "ev1", Market: "spot", InstrumentID: "ETH-USDT", BarEndTime: testNow.Add(5 * time.Hour), Action: EventOpenLong, PrevQuantity: 0, Quantity: 1, Price: 200, Value: 200},
	}, testNow); err == nil {
		t.Fatal("主键冲突的分块事务应失败")
	}
	if _, total, err := repo.ListReplayBars(ctx, "ev1", 0, 10, false); err != nil || total != 4 {
		t.Fatalf("事务回滚后周期数应仍为 4：total=%d err=%v", total, err)
	}
	if ethEvents, err := repo.ListReplayInstrumentEvents(ctx, "ev1", "ETH-USDT", "spot"); err != nil || len(ethEvents) != 0 {
		t.Fatalf("事务回滚后不应残留 ETH 事件：%+v err=%v", ethEvents, err)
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
		{2, EventCloseLong, 1, 0, 125},
		{3, EventOpenLong, 0, 0.8, 130},
		{4, EventLiquidated, 0.8, 0, 130},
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
		{2, EventReverseShortToLong, -2, 1.5, 104},
		{3, EventReverseLongToShort, 1.5, -1.2, 105},
		{4, EventCloseShort, -1.2, 0, 99},
	}
	if len(swapEvents) != len(wantSwap) {
		t.Fatalf("swap 事件数不符：got=%d want=%d (%+v)", len(swapEvents), len(wantSwap), swapEvents)
	}
	for i, w := range wantSwap {
		got := swapEvents[i]
		if !got.BarEndTime.Equal(testNow.Add(time.Duration(w.hour)*time.Hour)) || got.Action != w.action || got.PrevQuantity != w.prevQty || got.Quantity != w.qty || got.Price != w.price {
			t.Fatalf("swap 第 %d 条事件不符：got=%+v want=%+v", i, got, w)
		}
	}
}
