package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestReplayFillModeCompactBarsAndPinnedRetention(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()

	// 1. FillMode / CompactBars / Pinned 持久化与默认值
	rDefault := newReplay("r_default", testNow)
	if err := repo.CreateReplay(ctx, rDefault); err != nil {
		t.Fatal(err)
	}
	gotDefault, err := repo.GetReplay(ctx, "r_default")
	if err != nil || gotDefault.FillMode != ReplayFillClose || gotDefault.CompactBars || gotDefault.Pinned {
		t.Fatalf("默认回放字段不符：%+v err=%v", gotDefault, err)
	}

	rNext := newReplay("r_next", testNow.Add(time.Minute))
	rNext.FillMode = ReplayFillNextOpen
	rNext.CompactBars = true
	if err := repo.CreateReplay(ctx, rNext); err != nil {
		t.Fatal(err)
	}
	gotNext, err := repo.GetReplay(ctx, "r_next")
	if err != nil || gotNext.FillMode != ReplayFillNextOpen || !gotNext.CompactBars || gotNext.Pinned {
		t.Fatalf("next_open/compact_bars 持久化不符：%+v err=%v", gotNext, err)
	}
	// ClaimNextReplay 也返回完整字段
	if _, _, err := repo.ClaimNextReplay(ctx, testNow); err != nil {
		t.Fatal(err)
	}
	claimedNext, found, err := repo.ClaimNextReplay(ctx, testNow.Add(time.Minute))
	if err != nil || !found || claimedNext.ReplayID != "r_next" || claimedNext.FillMode != ReplayFillNextOpen || !claimedNext.CompactBars {
		t.Fatalf("ClaimNextReplay 丢失新字段：%+v found=%v err=%v", claimedNext, found, err)
	}

	// 2. SetReplayPinned 切换与不存在报错
	if err := repo.SetReplayPinned(ctx, "missing", true, testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的回放应返回 ErrNotFound：%v", err)
	}
	if err := repo.SetReplayPinned(ctx, "r_default", true, testNow.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// ListReplays 固定回放排在最前
	listed, total, err := repo.ListReplays(ctx, "space", 0, 10)
	if err != nil || total != 2 || listed[0].ReplayID != "r_default" || !listed[0].Pinned || listed[1].ReplayID != "r_next" || listed[1].FillMode != ReplayFillNextOpen || !listed[1].CompactBars {
		t.Fatalf("ListReplays 排序或字段不符：%+v total=%d err=%v", listed, total, err)
	}
	// 取消固定后恢复按创建时间倒序
	if err := repo.SetReplayPinned(ctx, "r_default", false, testNow.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	listed, _, err = repo.ListReplays(ctx, "space", 0, 10)
	if err != nil || listed[0].ReplayID != "r_next" || listed[1].Pinned {
		t.Fatalf("取消固定后排序不符：%+v err=%v", listed, err)
	}

	// 3. 保留清理：已固定的回放免受 DeleteReplaysBefore 与 DeleteReplaysBeyond 清理，且不占用未固定回放的保留配额
	finish := func(id string, created time.Time, pinned bool) {
		r := newReplay(id, created)
		if err := repo.CreateReplay(ctx, r); err != nil {
			t.Fatal(err)
		}
		if _, found, err := repo.ClaimNextReplay(ctx, created); err != nil || !found {
			t.Fatalf("claim %s: found=%v err=%v", id, found, err)
		}
		if err := repo.FinishReplay(ctx, id, ReplaySucceeded, json.RawMessage(`{"bars":1}`), "", created); err != nil {
			t.Fatal(err)
		}
		if pinned {
			if err := repo.SetReplayPinned(ctx, id, true, created); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 先清掉前面两条运行中回放的状态，统一构造 5 条已完成回放（2 条固定 + 3 条未固定）
	if err := repo.FinishReplay(ctx, "r_default", ReplaySucceeded, json.RawMessage(`{"bars":1}`), "", testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishReplay(ctx, "r_next", ReplaySucceeded, json.RawMessage(`{"bars":1}`), "", testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetReplayPinned(ctx, "r_default", true, testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetReplayPinned(ctx, "r_next", true, testNow); err != nil {
		t.Fatal(err)
	}
	oldTime := testNow.Add(-100 * 24 * time.Hour)
	finish("pin_old", oldTime, true)
	finish("unpin_old", oldTime.Add(time.Minute), false)
	finish("unpin_mid", testNow.Add(10*time.Minute), false)
	finish("unpin_new", testNow.Add(20*time.Minute), false)
	// 新增一条创建时间最新的固定回放，锁死 DeleteReplaysBeyond 窗口函数必须先过滤 c_pinned = 0（避免最新固定回放挤占未固定配额）
	finish("pin_newest", testNow.Add(30*time.Minute), true)

	// 按时间清理：删除 90 天前的未固定回放（unpin_old），保留 pin_old
	deletedBefore, err := repo.DeleteReplaysBefore(ctx, testNow.Add(-90*24*time.Hour))
	if err != nil || deletedBefore != 1 {
		t.Fatalf("DeleteReplaysBefore 应只删 1 条未固定过期回放：deleted=%d err=%v", deletedBefore, err)
	}
	if _, err := repo.GetReplay(ctx, "pin_old"); err != nil {
		t.Fatalf("已固定的过期回放 pin_old 不应被删：%v", err)
	}
	if _, err := repo.GetReplay(ctx, "unpin_old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未固定的过期回放 unpin_old 应被删：%v", err)
	}

	// 按上限清理（keep=1）：目前有 4 条固定（r_default, r_next, pin_old, pin_newest）+ 2 条未固定（unpin_mid, unpin_new）。
	// 固定回放（即便 ctime 最新）不占配额，因此只删 1 条最旧未固定（unpin_mid），保留全部 4 条固定 + 最新 1 条未固定（unpin_new）。
	deletedBeyond, err := repo.DeleteReplaysBeyond(ctx, 1)
	if err != nil || deletedBeyond != 1 {
		t.Fatalf("DeleteReplaysBeyond(1) 应只删 1 条未固定回放：deleted=%d err=%v", deletedBeyond, err)
	}
	for _, kept := range []string{"r_default", "r_next", "pin_old", "pin_newest", "unpin_new"} {
		if _, err := repo.GetReplay(ctx, kept); err != nil {
			t.Fatalf("回放 %s 不应被清理：%v", kept, err)
		}
	}
	if _, err := repo.GetReplay(ctx, "unpin_mid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("最旧未固定回放 unpin_mid 应被清理：%v", err)
	}

	// 4. 并发竞态防护：模拟先查到待删 ID、随后在 deleteReplay 前被用户置顶，deleteReplay 必须跳过且不删任何 bar 或 event
	raceReplay := newReplay("pin_race", oldTime)
	if err := repo.CreateReplay(ctx, raceReplay); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := repo.AppendReplayChunk(ctx, "pin_race",
		[]ReplayBar{{ReplayID: "pin_race", BarEndTime: oldTime.Add(time.Hour), Status: "ok", TargetsJSON: json.RawMessage(`[]`), PositionsJSON: json.RawMessage(`{}`), SummaryJSON: json.RawMessage(`{}`)}},
		[]ReplayInstrumentEvent{{ReplayID: "pin_race", Market: "spot", InstrumentID: "BTC-USDT", BarEndTime: oldTime.Add(time.Hour), Action: EventOpenLong, Quantity: 1, Price: 100, Value: 100}},
		oldTime,
	); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishReplay(ctx, "pin_race", ReplaySucceeded, json.RawMessage(`{"bars":1}`), "", oldTime); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetReplayPinned(ctx, "pin_race", true, testNow); err != nil {
		t.Fatal(err)
	}
	removed, err := repo.deleteReplay(ctx, "pin_race")
	if err != nil || removed != 0 {
		t.Fatalf("已置顶回放在 deleteReplay 中必须跳过：removed=%d err=%v", removed, err)
	}
	if _, err := repo.GetReplay(ctx, "pin_race"); err != nil {
		t.Fatalf("并发置顶的回放主记录不应被删：%v", err)
	}
	if bars, total, err := repo.ListReplayBars(ctx, "pin_race", 0, 10, false); err != nil || total != 1 || len(bars) != 1 {
		t.Fatalf("并发置顶回放的周期记录不应被删：total=%d err=%v", total, err)
	}
	if evs, err := repo.ListReplayInstrumentEvents(ctx, "pin_race", "BTC-USDT", "spot"); err != nil || len(evs) != 1 {
		t.Fatalf("并发置顶回放的事件记录不应被删：len=%d err=%v", len(evs), err)
	}
}
