package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// S6：到达事件表清理只删除早于 cutoff 且已产出结果（或同会话已推进到更晚一期、会话已关闭、预热终点已覆盖）的记录，
// 避免误删活跃会话中尚未完成结算的等待期次。
func TestDeleteReadyEventsBeforeOnlyDeletesSettledOrClosedOrWarmed(t *testing.T) {
	ctx := context.Background()
	repo := openTestStore(t)

	cutoff := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	oldArrived := cutoff.Add(-2 * time.Hour)
	recentArrived := cutoff.Add(2 * time.Hour)
	bar := func(n int) time.Time { return cutoff.Add(-10 * time.Hour).Add(time.Duration(n) * time.Hour) }

	putEvent := func(instanceID, sessionID, datasetID string, barEnd, arrivedAt time.Time) {
		t.Helper()
		ok, err := repo.PutReadyEvent(ctx, ReadyEvent{
			InstanceID: instanceID, SessionID: sessionID, DatasetID: datasetID,
			BarEnd: barEnd, EventID: fmt.Sprintf("evt-%s-%d", instanceID, barEnd.Unix()), Payload: []byte("p"), ArrivedAt: arrivedAt,
		})
		if err != nil || !ok {
			t.Fatalf("PutReadyEvent(%s, %v) 失败：ok=%v err=%v", instanceID, barEnd, ok, err)
		}
	}
	commitBar := func(resultID, instanceID, sessionID, status, skipReason string, barEnd, at time.Time) {
		t.Helper()
		_, created, err := repo.CommitResult(ctx, CommitRequest{
			Result: Result{
				ResultID: resultID, InstanceID: instanceID, SessionID: sessionID,
				BarEndTime: barEnd, ValidUntil: at.Add(2 * time.Hour), Status: status, SkipReason: skipReason,
				InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
				PublishStatus: PublishNone, CreatedAt: at,
			},
			Now: at,
		})
		if err != nil || !created {
			t.Fatalf("CommitResult(%s) 失败：created=%v err=%v", resultID, created, err)
		}
	}
	hasEvent := func(instanceID, sessionID string, barEnd time.Time) bool {
		t.Helper()
		events, err := repo.ReadyEventsAt(ctx, instanceID, sessionID, barEnd)
		if err != nil {
			t.Fatal(err)
		}
		return len(events) > 0
	}

	// 1. 活跃会话：bar1(ok)、bar2(skipped) 均早于 cutoff 且已出结果 -> 删除；bar3 早于 cutoff 但未出结果 -> 保留。
	seedEnabledInstance(t, repo, "i_active", "s_active", nil)
	putEvent("i_active", "s_active", "ds_a", bar(1), oldArrived)
	putEvent("i_active", "s_active", "ds_a", bar(2), oldArrived)
	putEvent("i_active", "s_active", "ds_a", bar(3), oldArrived)
	commitBar("r_a1", "i_active", "s_active", StatusOK, "", bar(1), oldArrived)
	commitBar("r_a2", "i_active", "s_active", StatusSkipped, SkipMarketMissing, bar(2), oldArrived)

	// 2. 未超过 cutoff 的已出结果记录（等于 cutoff 与晚于 cutoff）-> 保留。
	seedEnabledInstance(t, repo, "i_recent", "s_recent", nil)
	putEvent("i_recent", "s_recent", "ds_a", bar(1), cutoff)
	putEvent("i_recent", "s_recent", "ds_a", bar(2), recentArrived)
	commitBar("r_r1", "i_recent", "s_recent", StatusOK, "", bar(1), cutoff)
	commitBar("r_r2", "i_recent", "s_recent", StatusOK, "", bar(2), recentArrived)

	// 3. 活跃会话中 bar1 自身没出结果，但同会话已推进到更晚的 bar2（有结果）-> bar1、bar2 均不再需要，皆删除。
	seedEnabledInstance(t, repo, "i_adv", "s_adv", nil)
	putEvent("i_adv", "s_adv", "ds_a", bar(1), oldArrived)
	putEvent("i_adv", "s_adv", "ds_a", bar(2), oldArrived)
	commitBar("r_adv2", "i_adv", "s_adv", StatusOK, "", bar(2), oldArrived)

	// 4. 已关闭会话：即使没有结果，早于 cutoff 的记录也删除；晚于 cutoff 的保留。
	seedEnabledInstance(t, repo, "i_closed", "s_closed", nil)
	putEvent("i_closed", "s_closed", "ds_a", bar(1), oldArrived)
	putEvent("i_closed", "s_closed", "ds_a", bar(2), recentArrived)
	if err := repo.DisableInstance(ctx, "i_closed", "s_closed", oldArrived); err != nil {
		t.Fatal(err)
	}

	// 5. 策略池会话：预热终点以内的期（bar1、bar2）永远不再写结果 -> 删除；晚于预热终点且未出结果的 bar3 -> 保留。
	if err := repo.CreateInstance(ctx, Instance{InstanceID: "i_pool", StrategyID: "s1", SpaceID: "space", FactorTasks: map[string]string{"spot": "ftask_a"}, CreatedAt: testNow, UpdatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	resolved := `{"market":{"select":"spot","prefer":"spot"},"tasks":{"spot":{"dataset_id":"dataset_factor_a","factor_task_id":"ftask_a"}}}`
	if err := repo.EnableInstance(ctx, Session{SessionID: "s_pool", InstanceID: "i_pool", DSLHash: testHash, ResolvedJSON: resolved, MembersJSON: poolMembersJSON, CreatedAt: testNow}, "name: demo"); err != nil {
		t.Fatal(err)
	}
	if written, err := repo.SetSessionWarmed(ctx, "s_pool", `{}`, bar(2), oldArrived); err != nil || !written {
		t.Fatalf("SetSessionWarmed 失败：written=%v err=%v", written, err)
	}
	putEvent("i_pool", "s_pool", "ds_a", bar(1), oldArrived)
	putEvent("i_pool", "s_pool", "ds_a", bar(2), oldArrived)
	putEvent("i_pool", "s_pool", "ds_a", bar(3), oldArrived)

	deleted, err := repo.DeleteReadyEventsBefore(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	// 预期删除 7 条：i_active(bar1, bar2) + i_adv(bar1, bar2) + i_closed(bar1) + i_pool(bar1, bar2)。
	if deleted != 7 {
		t.Fatalf("DeleteReadyEventsBefore 删除 %d 条，期望 7 条", deleted)
	}

	// 校验保留项。
	if !hasEvent("i_active", "s_active", bar(3)) {
		t.Fatal("活跃会话中尚未出结果的期次不应被清理")
	}
	if !hasEvent("i_recent", "s_recent", bar(1)) || !hasEvent("i_recent", "s_recent", bar(2)) {
		t.Fatal("未早于 cutoff 的记录不应被清理")
	}
	if !hasEvent("i_closed", "s_closed", bar(2)) {
		t.Fatal("已关闭会话但晚于 cutoff 的记录不应被清理")
	}
	if !hasEvent("i_pool", "s_pool", bar(3)) {
		t.Fatal("晚于预热终点且尚未出结果的期次不应被清理")
	}

	// 校验已删项。
	for _, gone := range []struct {
		instanceID, sessionID string
		barEnd                time.Time
	}{
		{"i_active", "s_active", bar(1)},
		{"i_active", "s_active", bar(2)},
		{"i_adv", "s_adv", bar(1)},
		{"i_adv", "s_adv", bar(2)},
		{"i_closed", "s_closed", bar(1)},
		{"i_pool", "s_pool", bar(1)},
		{"i_pool", "s_pool", bar(2)},
	} {
		if hasEvent(gone.instanceID, gone.sessionID, gone.barEnd) {
			t.Fatalf("(%s, %s, %v) 应已被清理", gone.instanceID, gone.sessionID, gone.barEnd)
		}
	}
}

// 分批清理在最老的若干记录不可删（仍在等待结算）时，必须越过它们删完后续全部可删记录，且不会死循环。
func TestDeleteReadyEventsBeforeBatchesPastUnsettledRows(t *testing.T) {
	previous := retentionBatch
	retentionBatch = 2
	t.Cleanup(func() { retentionBatch = previous })

	ctx := context.Background()
	repo := openTestStore(t)
	cutoff := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	// 3 条最早到达但尚未出结果的记录（排在 c_ctime 索引最前面）。
	for i := 1; i <= 3; i++ {
		inst := fmt.Sprintf("i_wait_%d", i)
		sess := fmt.Sprintf("s_wait_%d", i)
		seedEnabledInstance(t, repo, inst, sess, nil)
		arrived := cutoff.Add(-time.Duration(20-i) * time.Hour)
		if _, err := repo.PutReadyEvent(ctx, ReadyEvent{
			InstanceID: inst, SessionID: sess, DatasetID: "ds_a",
			BarEnd: arrived, EventID: "evt_wait", Payload: []byte("p"), ArrivedAt: arrived,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 5 条稍晚到达（仍早于 cutoff）且已产出结果的记录，跨 3 个批次（2+2+1）。
	seedEnabledInstance(t, repo, "i_done", "s_done", nil)
	for i := 1; i <= 5; i++ {
		arrived := cutoff.Add(-time.Duration(10-i) * time.Hour)
		barEnd := cutoff.Add(-time.Duration(10-i) * time.Hour)
		if _, err := repo.PutReadyEvent(ctx, ReadyEvent{
			InstanceID: "i_done", SessionID: "s_done", DatasetID: "ds_a",
			BarEnd: barEnd, EventID: fmt.Sprintf("evt_done_%d", i), Payload: []byte("p"), ArrivedAt: arrived,
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := repo.CommitResult(ctx, CommitRequest{
			Result: Result{
				ResultID: fmt.Sprintf("r_done_%d", i), InstanceID: "i_done", SessionID: "s_done",
				BarEndTime: barEnd, ValidUntil: barEnd.Add(2 * time.Hour), Status: StatusOK,
				InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
				PublishStatus: PublishNone, CreatedAt: arrived,
			},
			Now: arrived,
		}); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := repo.DeleteReadyEventsBefore(ctx, cutoff)
	if err != nil || deleted != 5 {
		t.Fatalf("DeleteReadyEventsBefore = (%d, %v)，期望 (5, nil)", deleted, err)
	}
	// 再次执行应删除 0 条，3 条等待期记录仍在。
	again, err := repo.DeleteReadyEventsBefore(ctx, cutoff)
	if err != nil || again != 0 {
		t.Fatalf("二次清理 = (%d, %v)，期望 (0, nil)", again, err)
	}
	var remaining int64
	if err := repo.db.Raw(`SELECT COUNT(*) FROM t_strategy_ready_events`).Scan(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 3 {
		t.Fatalf("剩余未出结果记录 %d 条，期望 3 条", remaining)
	}
}
