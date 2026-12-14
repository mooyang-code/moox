package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/schema"
)

// 启用在同一个事务里核对会话与实例：会话固化的因子任务与实例不一致、解析之后定义被修改，都整体拒绝，不留下会话。
func TestEnableInstanceComparesSessionWithInstance(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s1", Name: "demo", DSLYaml: "name: demo", DSLHash: testHash, CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateInstance(ctx, Instance{InstanceID: "i1", StrategyID: "s1", SpaceID: "space", FactorTasks: map[string]string{"spot": "ftask_i1"}, CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	enable := func(sessionID, hash, task string) error {
		return repo.EnableInstance(ctx, Session{SessionID: sessionID, InstanceID: "i1", DSLHash: hash, ResolvedJSON: fmt.Sprintf(`{"tasks":{"spot":{"factor_task_id":%q}}}`, task), CreatedAt: testNow}, "name: demo")
	}
	// 会话固化的因子任务与实例的不一致。
	if err := enable("s-task", testHash, "ftask_other"); err == nil || !strings.Contains(err.Error(), "被修改") {
		t.Fatalf("因子任务不一致的会话不应启用：%v", err)
	}
	// 解析之后定义被修改。
	if err := repo.UpdateDefinition(ctx, Definition{StrategyID: "s1", Name: "demo", DSLYaml: "name: demo2", DSLHash: "sha256:def2", UpdatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	if err := enable("s-def", testHash, "ftask_i1"); err == nil || !strings.Contains(err.Error(), "被修改") {
		t.Fatalf("定义修改后不应用旧版本的会话启用：%v", err)
	}
	if sessions, err := repo.ListSessions(ctx, "i1"); err != nil || len(sessions) != 0 {
		t.Fatalf("被拒绝的启用不应留下会话：%+v err=%v", sessions, err)
	}
	if instance, err := repo.GetInstance(ctx, "i1"); err != nil || instance.Enabled || instance.SessionID != nil {
		t.Fatalf("实例应保持停用：%+v err=%v", instance, err)
	}
	// 一致的会话可以启用。
	if err := enable("s-ok", "sha256:def2", "ftask_i1"); err != nil {
		t.Fatal(err)
	}
	if instance, err := repo.GetInstance(ctx, "i1"); err != nil || !instance.Enabled || *instance.SessionID != "s-ok" {
		t.Fatalf("实例应以新会话启用：%+v err=%v", instance, err)
	}
}

// 按个数清理只在已结束的回放里排名次：最新的几个还在排队时，已结束的仍保留 keep 个。
func TestDeleteReplaysBeyondRanksOnlyFinished(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := repo.CreateReplay(ctx, Replay{ReplayID: fmt.Sprintf("p%d", i), DSLYaml: "name: demo", DSLHash: testHash, Calendar: "crypto_24x7", Bar: "1h", SpaceID: "space", Tasks: map[string]ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: testNow, EndTime: testNow.Add(time.Hour), CreatedAt: testNow.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	// 最早的 3 个结束，最新的 2 个仍在排队。
	for i := 0; i < 3; i++ {
		claimed, found, err := repo.ClaimNextReplay(ctx, testNow)
		if err != nil || !found {
			t.Fatalf("认领失败：found=%v err=%v", found, err)
		}
		if err := repo.FinishReplay(ctx, claimed.ReplayID, ReplaySucceeded, []byte(`{}`), "", testNow); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := repo.DeleteReplaysBeyond(ctx, 2)
	if err != nil || deleted != 1 {
		t.Fatalf("应只删除最早的一个已结束回放：deleted=%d err=%v", deleted, err)
	}
	if _, err := repo.GetReplay(ctx, "p0"); err == nil {
		t.Fatal("p0 应被删除")
	}
	for _, id := range []string{"p1", "p2", "p3", "p4"} {
		if _, err := repo.GetReplay(ctx, id); err != nil {
			t.Fatalf("%s 应保留：%v", id, err)
		}
	}
}

// 每个空间同时排队与运行的回放有上限；其他空间不受影响，结束一个后可以再发起。
func TestCreateReplayLimitsActivePerSpace(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	replay := func(id, space string) Replay {
		return Replay{ReplayID: id, DSLYaml: "name: demo", DSLHash: testHash, Calendar: "crypto_24x7", Bar: "1h", SpaceID: space, Tasks: map[string]ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: testNow, EndTime: testNow.Add(time.Hour), CreatedAt: testNow}
	}
	for i := 0; i < MaxActiveReplays; i++ {
		if err := repo.CreateReplay(ctx, replay(fmt.Sprintf("a%d", i), "a")); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.CreateReplay(ctx, replay("a-over", "a")); err == nil || !strings.Contains(err.Error(), "排队或运行中") {
		t.Fatalf("超过上限应拒绝：%v", err)
	}
	if err := repo.CreateReplay(ctx, replay("b0", "b")); err != nil {
		t.Fatalf("其他空间不受影响：%v", err)
	}
	if err := repo.CancelReplay(ctx, "a0", testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateReplay(ctx, replay("a-next", "a")); err != nil {
		t.Fatalf("取消一个后应可再发起：%v", err)
	}
}

// 列表不读取 DSL 全文，但带版本哈希；详情带 DSL 与提交时校验区间所用的活动索引。
func TestReplayListOmitsDSLButKeepsHash(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, Replay{ReplayID: "p1", DSLYaml: "name: demo", DSLHash: testHash, Calendar: "crypto_24x7", Bar: "1h", SpaceID: "space", Tasks: map[string]ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx_a@b1"}}, StartTime: testNow, EndTime: testNow.Add(time.Hour), CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	listed, _, err := repo.ListReplays(ctx, "space", 0, 10)
	if err != nil || len(listed) != 1 || listed[0].DSLYaml != "" || listed[0].DSLHash != testHash {
		t.Fatalf("列表不应带 DSL 全文、应带哈希：%+v err=%v", listed, err)
	}
	full, err := repo.GetReplay(ctx, "p1")
	if err != nil || full.DSLYaml != "name: demo" || full.DSLHash != testHash || full.Tasks["spot"].ViewGeneration != "idx_a@b1" {
		t.Fatalf("详情不符：%+v err=%v", full, err)
	}
}

// 启动校验只比较规范化后的建表语句：按 AGENTS.md 调整排版（缩进、括号与逗号两侧的空格、关键字大小写、注释）
// 的库照常通过，语义变化（默认值不同）被拒绝；建表在一个事务里，中途失败不留下残缺的 schema。
func TestApplySchemaToleratesFormattingAndIsAtomic(t *testing.T) {
	formatted := strings.NewReplacer("    ", "\t", ", ", ",", "PRIMARY KEY (", "primary key(", "CREATE TABLE IF NOT EXISTS", "-- 排版不同\ncreate table if not exists").Replace(schema.AllSQL())
	if formatted == schema.AllSQL() {
		t.Fatal("测试未能改写排版")
	}
	formattedPath := filepath.Join(t.TempDir(), "formatted.sqlite")
	repo, err := Open(formattedPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err := repo.ApplySchema(formatted); err != nil {
		t.Fatalf("纯排版差异不应被拒绝：%v", err)
	}
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatalf("用标准 schema 重新校验纯排版库不应被拒绝：%v", err)
	}

	changed, err := Open(filepath.Join(t.TempDir(), "changed.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = changed.Close() })
	semantic := strings.Replace(schema.AllSQL(), "c_error TEXT NOT NULL DEFAULT ''", "c_error TEXT NOT NULL DEFAULT 'x'", 1)
	if semantic == schema.AllSQL() {
		t.Fatal("测试未能改写默认值")
	}
	if err := changed.ExecForTest(semantic); err != nil {
		t.Fatal(err)
	}
	if err := changed.ApplySchema(schema.AllSQL()); err == nil || !strings.Contains(err.Error(), "t_strategy_replays") {
		t.Fatalf("默认值不同应被拒绝：%v", err)
	}

	broken, err := Open(filepath.Join(t.TempDir(), "broken.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broken.Close() })
	if err := broken.ApplySchema(schema.AllSQL() + "\nCREATE TABLE t_strategy_broken (;\n"); err == nil {
		t.Fatal("有语法错误的 schema 应失败")
	}
	var tables int64
	if err := broken.db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 't_strategy_%'`).Scan(&tables).Error; err != nil || tables != 0 {
		t.Fatalf("建表失败不应留下残缺的 schema：tables=%d err=%v", tables, err)
	}
	if err := broken.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatalf("失败后应能重新建表：%v", err)
	}
}

// 取消与超时只替换错误链里的英文原文，保留前面的中文上下文（例如停用已落库但 Trade 未确认关闭会话）。
func TestFriendlyMessageKeepsContext(t *testing.T) {
	message, replaced := FriendlyMessage(fmt.Errorf("实例已停用，但读取会话失败：%w", context.DeadlineExceeded))
	if !replaced || message != "实例已停用，但读取会话失败：请求超时" {
		t.Fatalf("应保留上下文：%q replaced=%v", message, replaced)
	}
	if message, replaced := FriendlyMessage(context.Canceled); !replaced || message != "请求已取消" {
		t.Fatalf("单独的取消应替换为中文：%q", message)
	}
}
