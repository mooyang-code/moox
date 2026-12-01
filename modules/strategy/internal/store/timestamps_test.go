package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

const minUnixMilli int64 = 1_000_000_000_000

// 验证策略库全部时间列在创建、更新与 SQLite DEFAULT 路径下均以整型 Unix 毫秒（>= 1e12）落盘，
// 且可空时间列（c_deleted_at、c_confirmed_at、c_closed_at、c_params_delivered_at）在未发生时严格保持 NULL。
func TestStrategyTimestampsStoredAsUnixMilliseconds(t *testing.T) {
	ctx := context.Background()
	repo := openTestStore(t)

	assertIntMilli := func(table, col, where string, args ...any) int64 {
		t.Helper()
		var row struct {
			Typ string `gorm:"column:typ"`
			Val int64  `gorm:"column:val"`
		}
		if err := repo.db.Raw("SELECT typeof("+col+") AS typ, "+col+" AS val FROM "+table+" WHERE "+where, args...).Scan(&row).Error; err != nil {
			t.Fatalf("读取 %s.%s 失败：%v", table, col, err)
		}
		if row.Typ != "integer" || row.Val < minUnixMilli {
			t.Fatalf("%s.%s 应为 >= %d 的 integer，实际 typeof=%q val=%d", table, col, minUnixMilli, row.Typ, row.Val)
		}
		return row.Val
	}
	assertNull := func(table, col, where string, args ...any) {
		t.Helper()
		var typ string
		if err := repo.db.Raw("SELECT typeof("+col+") FROM "+table+" WHERE "+where, args...).Scan(&typ).Error; err != nil {
			t.Fatalf("读取 %s.%s 失败：%v", table, col, err)
		}
		if typ != "null" {
			t.Fatalf("%s.%s 未发生时应为 NULL，实际 typeof=%q", table, col, typ)
		}
	}

	t0 := time.Date(2026, 12, 1, 8, 0, 0, 123_000_000, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	// 1. 定义与版本：创建、更新、软删除。
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s_ts", Name: "demo", DSLYaml: "name: demo", DSLHash: "sha256:ts1", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	assertNull("t_strategy_defs", "c_deleted_at", "c_strategy_id = ?", "s_ts")
	if got := assertIntMilli("t_strategy_defs", "c_ctime", "c_strategy_id = ?", "s_ts"); got != t0.UnixMilli() {
		t.Fatalf("c_ctime = %d，期望 %d", got, t0.UnixMilli())
	}
	assertIntMilli("t_strategy_def_versions", "c_ctime", "c_dsl_hash = ?", "sha256:ts1")

	if err := repo.UpdateDefinition(ctx, Definition{StrategyID: "s_ts", Name: "demo2", DSLYaml: "name: demo2", DSLHash: "sha256:ts2", UpdatedAt: t1}); err != nil {
		t.Fatal(err)
	}
	if got := assertIntMilli("t_strategy_defs", "c_mtime", "c_strategy_id = ?", "s_ts"); got != t1.UnixMilli() {
		t.Fatalf("更新后 c_mtime = %d，期望 %d", got, t1.UnixMilli())
	}

	// 另建一个可软删除的定义，验证 c_deleted_at 从 NULL 变为 Unix 毫秒整数。
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s_del", Name: "del", DSLYaml: "name: del", DSLHash: "sha256:del", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	assertNull("t_strategy_defs", "c_deleted_at", "c_strategy_id = ?", "s_del")
	if err := repo.SoftDeleteDefinition(ctx, "s_del", t2); err != nil {
		t.Fatal(err)
	}
	if got := assertIntMilli("t_strategy_defs", "c_deleted_at", "c_strategy_id = ?", "s_del"); got != t2.UnixMilli() {
		t.Fatalf("c_deleted_at = %d，期望 %d", got, t2.UnixMilli())
	}

	// 2. 实例、会话、确认实盘、状态、结果、明细、参数送达、就绪事件、关闭会话。
	acct := "acct-ts"
	if err := repo.CreateInstance(ctx, Instance{
		InstanceID: "i_ts", StrategyID: "s_ts", SpaceID: "crypto",
		FactorTasks: map[string]string{"spot": "ftask_ts"}, LogicalAccountID: &acct, CreatedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	assertNull("t_strategy_instances", "c_confirmed_at", "c_instance_id = ?", "i_ts")
	assertIntMilli("t_strategy_instances", "c_ctime", "c_instance_id = ?", "i_ts")
	assertIntMilli("t_strategy_instances", "c_mtime", "c_instance_id = ?", "i_ts")

	resolved := `{"tasks":{"spot":{"factor_task_id":"ftask_ts","dataset_id":"dataset_factor_ts"}}}`
	if err := repo.EnableInstance(ctx, Session{
		SessionID: "sess_ts", InstanceID: "i_ts", DSLHash: "sha256:ts2", ResolvedJSON: resolved, CreatedAt: t1,
	}, "name: demo2"); err != nil {
		t.Fatal(err)
	}
	assertNull("t_strategy_instances", "c_confirmed_at", "c_instance_id = ?", "i_ts")
	assertNull("t_strategy_sessions", "c_closed_at", "c_session_id = ?", "sess_ts")
	assertIntMilli("t_strategy_sessions", "c_ctime", "c_session_id = ?", "sess_ts")

	if err := repo.ConfirmInstance(ctx, "i_ts", "sess_ts", t2); err != nil {
		t.Fatal(err)
	}
	if got := assertIntMilli("t_strategy_instances", "c_confirmed_at", "c_instance_id = ?", "i_ts"); got != t2.UnixMilli() {
		t.Fatalf("c_confirmed_at = %d，期望 %d", got, t2.UnixMilli())
	}

	nextParams, err := EncodeNextParams(t2.Add(time.Hour), json.RawMessage(`{"ema__var":{"span":{"default":20}}}`))
	if err != nil {
		t.Fatal(err)
	}
	_, created, err := repo.CommitResult(ctx, CommitRequest{
		Result: Result{
			ResultID: "res_ts", InstanceID: "i_ts", SessionID: "sess_ts",
			BarEndTime: t1, ValidUntil: t2.Add(time.Hour), Status: StatusOK,
			InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
			PublishStatus: PublishPending, EventData: []byte("evt"), CreatedAt: t1,
			NextParamsJSON: nextParams,
		},
		Items: []ResultItem{{RuleID: "r1", InstrumentID: "BTC-USDT", Market: "spot", Stage: "weighted"}},
		State: json.RawMessage(`{"rules":{}}`),
		Now:   t1,
	})
	if err != nil || !created {
		t.Fatalf("CommitResult 失败：created=%v err=%v", created, err)
	}
	assertIntMilli("t_strategy_states", "c_mtime", "c_instance_id = ?", "i_ts")
	assertIntMilli("t_strategy_results", "c_ctime", "c_result_id = ?", "res_ts")
	assertNull("t_strategy_results", "c_params_delivered_at", "c_result_id = ?", "res_ts")
	assertIntMilli("t_strategy_result_items", "c_ctime", "c_result_id = ?", "res_ts")

	if err := repo.MarkParamsDelivered(ctx, "res_ts", t2); err != nil {
		t.Fatal(err)
	}
	if got := assertIntMilli("t_strategy_results", "c_params_delivered_at", "c_result_id = ?", "res_ts"); got != t2.UnixMilli() {
		t.Fatalf("c_params_delivered_at = %d，期望 %d", got, t2.UnixMilli())
	}

	if ok, err := repo.PutReadyEvent(ctx, ReadyEvent{
		InstanceID: "i_ts", SessionID: "sess_ts", DatasetID: "dataset_factor_ts",
		BarEnd: t1, EventID: "e1", Payload: []byte("p"), ArrivedAt: t1,
	}); err != nil || !ok {
		t.Fatalf("PutReadyEvent 失败：ok=%v err=%v", ok, err)
	}
	assertIntMilli("t_strategy_ready_events", "c_ctime", "c_instance_id = ? AND c_event_id = ?", "i_ts", "e1")

	if err := repo.DisableInstance(ctx, "i_ts", "sess_ts", t2); err != nil {
		t.Fatal(err)
	}
	assertNull("t_strategy_instances", "c_confirmed_at", "c_instance_id = ?", "i_ts")
	if got := assertIntMilli("t_strategy_sessions", "c_closed_at", "c_session_id = ?", "sess_ts"); got != t2.UnixMilli() {
		t.Fatalf("c_closed_at = %d，期望 %d", got, t2.UnixMilli())
	}

	// 3. 回放、年龄探针、外显设置。
	if err := repo.CreateReplay(ctx, Replay{
		ReplayID: "rep_ts", DSLYaml: "name: demo2", DSLHash: "sha256:ts2", Calendar: "crypto_24x7", Bar: "1h", SpaceID: "crypto",
		Tasks:     map[string]ReplayTask{"spot": {FactorTaskID: "ftask_ts", DatasetID: "dataset_factor_ts", ViewGeneration: "g1"}},
		StartTime: t0, EndTime: t0.Add(time.Hour), CreatedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	assertIntMilli("t_strategy_replays", "c_ctime", "c_replay_id = ?", "rep_ts")
	assertIntMilli("t_strategy_replays", "c_mtime", "c_replay_id = ?", "rep_ts")
	if _, found, err := repo.ClaimNextReplay(ctx, t1); err != nil || !found {
		t.Fatalf("ClaimNextReplay 失败：found=%v err=%v", found, err)
	}
	if got := assertIntMilli("t_strategy_replays", "c_mtime", "c_replay_id = ?", "rep_ts"); got != t1.UnixMilli() {
		t.Fatalf("ClaimNextReplay 后 c_mtime = %d，期望 %d", got, t1.UnixMilli())
	}

	if err := repo.SaveAgePassed(ctx, "crypto", "dataset_factor_ts", "idx1", 10, "spot", []string{"BTC-USDT"}, t1); err != nil {
		t.Fatal(err)
	}
	assertIntMilli("t_strategy_age_passed", "c_ctime", "c_subject_id = ?", "BTC-USDT")

	if _, err := repo.SetDisplayHidden(ctx, "i_ts", DisplayHidden{Columns: []string{"col1"}}, t1); err != nil {
		t.Fatal(err)
	}
	assertIntMilli("t_strategy_display_settings", "c_ctime", "c_instance_id = ?", "i_ts")
	assertIntMilli("t_strategy_display_settings", "c_mtime", "c_instance_id = ?", "i_ts")

	// 4. 直接 SQL 插入不填 c_ctime/c_mtime 时，SQLite DEFAULT 同样生成 >= 1e12 的整型 Unix 毫秒。
	if err := repo.db.Exec(`INSERT INTO t_strategy_defs (c_strategy_id, c_name, c_dsl_yaml, c_dsl_hash) VALUES ('s_default', 'def', 'name: def', 'sha256:def')`).Error; err != nil {
		t.Fatal(err)
	}
	assertIntMilli("t_strategy_defs", "c_ctime", "c_strategy_id = ?", "s_default")
	assertIntMilli("t_strategy_defs", "c_mtime", "c_strategy_id = ?", "s_default")
}

// 验证策略库按毫秒时间范围查询与清理（结果明细、就绪事件、历史回放）具备精确的毫秒边界。
func TestStrategyTimeRangeQueriesAndRetention(t *testing.T) {
	ctx := context.Background()
	repo := openTestStore(t)

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	before := base.Add(-time.Millisecond)
	after := base.Add(time.Millisecond)

	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s_rng", Name: "rng", DSLYaml: "name: rng", DSLHash: "sha256:rng", CreatedAt: before}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateInstance(ctx, Instance{
		InstanceID: "i_rng", StrategyID: "s_rng", SpaceID: "crypto",
		FactorTasks: map[string]string{"spot": "ftask_rng"}, CreatedAt: before,
	}); err != nil {
		t.Fatal(err)
	}
	resolved := `{"tasks":{"spot":{"factor_task_id":"ftask_rng","dataset_id":"dataset_factor_rng"}}}`
	if err := repo.EnableInstance(ctx, Session{
		SessionID: "sess_rng", InstanceID: "i_rng", DSLHash: "sha256:rng", ResolvedJSON: resolved, CreatedAt: before,
	}, "name: rng"); err != nil {
		t.Fatal(err)
	}

	// 1. 写入 3 笔跨越毫秒边界的结果明细与就绪事件。
	for i, tc := range []struct {
		id string
		at time.Time
	}{
		{"r_before", before},
		{"r_exact", base},
		{"r_after", after},
	} {
		bar := base.Add(time.Duration(i) * time.Hour)
		_, _, err := repo.CommitResult(ctx, CommitRequest{
			Result: Result{
				ResultID: tc.id, InstanceID: "i_rng", SessionID: "sess_rng",
				BarEndTime: bar, ValidUntil: bar.Add(2 * time.Hour), Status: StatusOK,
				InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
				PublishStatus: PublishNone, CreatedAt: tc.at,
			},
			Items: []ResultItem{{RuleID: "r1", InstrumentID: "BTC-USDT", Market: "spot", Stage: "weighted"}},
			Now:   tc.at,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.PutReadyEvent(ctx, ReadyEvent{
			InstanceID: "i_rng", SessionID: "sess_rng", DatasetID: "dataset_factor_rng",
			BarEnd: bar, EventID: "evt_" + tc.id, Payload: []byte("p"), ArrivedAt: tc.at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 按 [base, after] 毫秒范围查询结果，应命中 r_exact 与 r_after（不含 r_before）。
	var rangeResultIDs []string
	if err := repo.db.Raw(
		`SELECT c_result_id FROM t_strategy_results WHERE c_instance_id = ? AND c_ctime >= ? AND c_ctime <= ? ORDER BY c_ctime ASC`,
		"i_rng", base.UnixMilli(), after.UnixMilli(),
	).Scan(&rangeResultIDs).Error; err != nil {
		t.Fatal(err)
	}
	if len(rangeResultIDs) != 2 || rangeResultIDs[0] != "r_exact" || rangeResultIDs[1] != "r_after" {
		t.Fatalf("时间范围查询结果 = %v，期望 [r_exact r_after]", rangeResultIDs)
	}

	// 清理早于 base 的明细与就绪事件：只删 before（差 1ms），保留 base 与 after。
	deletedItems, err := repo.DeleteResultItemsBefore(ctx, base)
	if err != nil || deletedItems != 1 {
		t.Fatalf("DeleteResultItemsBefore = (%d, %v)，期望 (1, nil)", deletedItems, err)
	}
	deletedEvents, err := repo.DeleteReadyEventsBefore(ctx, base)
	if err != nil || deletedEvents != 1 {
		t.Fatalf("DeleteReadyEventsBefore = (%d, %v)，期望 (1, nil)", deletedEvents, err)
	}

	// 2. 写入 3 个已结束回放跨越毫秒边界，DeleteReplaysBefore(base) 仅删除 rep_before。
	for _, tc := range []struct {
		id string
		at time.Time
	}{
		{"rep_before", before},
		{"rep_exact", base},
		{"rep_after", after},
	} {
		if err := repo.CreateReplay(ctx, Replay{
			ReplayID: tc.id, DSLYaml: "name: rng", DSLHash: "sha256:rng", Calendar: "crypto_24x7", Bar: "1h", SpaceID: "crypto",
			Tasks:     map[string]ReplayTask{"spot": {FactorTaskID: "ftask_rng", DatasetID: "dataset_factor_rng", ViewGeneration: "g1"}},
			StartTime: base, EndTime: base.Add(time.Hour), CreatedAt: tc.at,
		}); err != nil {
			t.Fatal(err)
		}
		if _, found, err := repo.ClaimNextReplay(ctx, tc.at); err != nil || !found {
			t.Fatalf("ClaimNextReplay(%s) 失败：found=%v err=%v", tc.id, found, err)
		}
		if err := repo.FinishReplay(ctx, tc.id, ReplaySucceeded, json.RawMessage(`{}`), "", tc.at); err != nil {
			t.Fatal(err)
		}
	}
	deletedReplays, err := repo.DeleteReplaysBefore(ctx, base)
	if err != nil || deletedReplays != 1 {
		t.Fatalf("DeleteReplaysBefore = (%d, %v)，期望 (1, nil)", deletedReplays, err)
	}
	remaining, total, err := repo.ListReplays(ctx, "crypto", 0, 10)
	if err != nil || total != 2 || len(remaining) != 2 || remaining[0].ReplayID != "rep_after" || remaining[1].ReplayID != "rep_exact" {
		t.Fatalf("清理后剩余回放 = (%+v, total=%d, err=%v)", remaining, total, err)
	}
}

// 验证 PendingOutboxStats 在空表与有待投递行时单次查询准确返回计数与零值/最早毫秒时间（不会出现 1970 误报）。
func TestPendingOutboxStatsEmptyAndOldestMillis(t *testing.T) {
	ctx := context.Background()
	repo := openTestStore(t)

	empty, err := repo.PendingOutboxStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if empty.PendingCount != 0 || !empty.OldestPending.IsZero() {
		t.Fatalf("空待投递表应返回 0 和零值时间，实际 %+v", empty)
	}

	t0 := time.Date(2026, 12, 1, 9, 0, 0, 500_000_000, time.UTC)
	t1 := t0.Add(2 * time.Minute)
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s_ob", Name: "ob", DSLYaml: "name: ob", DSLHash: "sha256:ob", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateInstance(ctx, Instance{InstanceID: "i_ob", StrategyID: "s_ob", SpaceID: "crypto", FactorTasks: map[string]string{"spot": "ftask_ob"}, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	resolved := `{"tasks":{"spot":{"factor_task_id":"ftask_ob","dataset_id":"dataset_factor_ob"}}}`
	if err := repo.EnableInstance(ctx, Session{SessionID: "sess_ob", InstanceID: "i_ob", DSLHash: "sha256:ob", ResolvedJSON: resolved, CreatedAt: t0}, "name: ob"); err != nil {
		t.Fatal(err)
	}
	// 用两条独立周期但不同实例/或先写入不覆盖：同一实例提交新 ok 会取消旧 pending，这里验证两条时取最早、取消后归零。
	if _, _, err := repo.CommitResult(ctx, CommitRequest{
		Result: Result{
			ResultID: "r_ob1", InstanceID: "i_ob", SessionID: "sess_ob",
			BarEndTime: t0, ValidUntil: t0.Add(time.Hour), Status: StatusOK,
			InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
			PublishStatus: PublishPending, EventData: []byte("evt1"), CreatedAt: t0,
		},
		Now: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateInstance(ctx, Instance{InstanceID: "i_ob2", StrategyID: "s_ob", SpaceID: "crypto", FactorTasks: map[string]string{"spot": "ftask_ob"}, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := repo.EnableInstance(ctx, Session{SessionID: "sess_ob2", InstanceID: "i_ob2", DSLHash: "sha256:ob", ResolvedJSON: resolved, CreatedAt: t0}, "name: ob"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.CommitResult(ctx, CommitRequest{
		Result: Result{
			ResultID: "r_ob2", InstanceID: "i_ob2", SessionID: "sess_ob2",
			BarEndTime: t1, ValidUntil: t1.Add(time.Hour), Status: StatusOK,
			InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
			PublishStatus: PublishPending, EventData: []byte("evt2"), CreatedAt: t1,
		},
		Now: t1,
	}); err != nil {
		t.Fatal(err)
	}

	stats, err := repo.PendingOutboxStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PendingCount != 2 || !stats.OldestPending.Equal(t0) {
		t.Fatalf("待投递统计 = %+v，期望 count=2 oldest=%v", stats, t0)
	}

	if err := repo.TransitionPublishStatus(ctx, "r_ob1", PublishPending, PublishSent); err != nil {
		t.Fatal(err)
	}
	if err := repo.TransitionPublishStatus(ctx, "r_ob2", PublishPending, PublishSent); err != nil {
		t.Fatal(err)
	}
	drained, err := repo.PendingOutboxStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if drained.PendingCount != 0 || !drained.OldestPending.IsZero() {
		t.Fatalf("排空后应返回 0 和零值时间，实际 %+v", drained)
	}
}
