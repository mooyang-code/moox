package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDefinitionLifecycleAndVersions(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s1", Name: "momentum", DSLYaml: "name: momentum", DSLHash: "h1", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetDefinition(ctx, "s1")
	if err != nil || got.Name != "momentum" || got.DSLHash != "h1" || got.DeletedAt != nil || !got.CreatedAt.Equal(testNow) {
		t.Fatalf("定义不符：%+v err=%v", got, err)
	}
	if version, err := repo.GetDefinitionVersion(ctx, "h1"); err != nil || version.DSLYaml != "name: momentum" {
		t.Fatalf("版本应已登记：%+v err=%v", version, err)
	}
	if err := repo.UpdateDefinition(ctx, Definition{StrategyID: "s1", Name: "momentum2", DSLYaml: "name: momentum2", DSLHash: "h2", UpdatedAt: testNow.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if version, err := repo.GetDefinitionVersion(ctx, "h2"); err != nil || version.DSLYaml != "name: momentum2" {
		t.Fatalf("新版本应已登记：%+v err=%v", version, err)
	}
	if version, err := repo.GetDefinitionVersion(ctx, "h1"); err != nil || version.DSLYaml != "name: momentum" {
		t.Fatalf("旧版本应保留：%+v err=%v", version, err)
	}
	defs, err := repo.ListDefinitions(ctx)
	if err != nil || len(defs) != 1 || defs[0].Name != "momentum2" {
		t.Fatalf("列表不符：%+v err=%v", defs, err)
	}
	if _, err := repo.GetDefinition(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的定义应返回 ErrNotFound：%v", err)
	}
}

func TestUpdateDefinitionRequiresDisabledInstances(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	seedEnabledInstance(t, repo, "i1", "session-1", nil)
	err := repo.UpdateDefinition(ctx, Definition{StrategyID: "s1", Name: "new", DSLYaml: "name: new", DSLHash: "h-new", UpdatedAt: testNow})
	if err == nil || !strings.Contains(err.Error(), "启用") {
		t.Fatalf("启用实例应阻止修改定义：%v", err)
	}
	if err := repo.DisableInstance(ctx, "i1", "session-1", testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateDefinition(ctx, Definition{StrategyID: "s1", Name: "new", DSLYaml: "name: new", DSLHash: "h-new", UpdatedAt: testNow}); err != nil {
		t.Fatalf("停用后应可修改：%v", err)
	}
}

// 被实例引用的定义不能删除（实例永久存在）；没有实例引用的定义可软删除，删除后 Get 仍可读、List 不再出现。
func TestSoftDeleteDefinitionRequiresNoInstances(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	seedEnabledInstance(t, repo, "i1", "session-1", nil)
	if err := repo.DisableInstance(ctx, "i1", "session-1", testNow); err != nil {
		t.Fatal(err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "s1", testNow); err == nil || !strings.Contains(err.Error(), "引用") {
		t.Fatalf("被引用的定义应拒绝删除：%v", err)
	}
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s2", Name: "spare", DSLYaml: "name: spare", DSLHash: "h-spare", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "s2", testNow); err != nil {
		t.Fatal(err)
	}
	deleted, err := repo.GetDefinition(ctx, "s2")
	if err != nil || deleted.DeletedAt == nil {
		t.Fatalf("已删除定义仍应可读且带删除时间：%+v err=%v", deleted, err)
	}
	if defs, err := repo.ListDefinitions(ctx); err != nil || len(defs) != 1 || defs[0].StrategyID != "s1" {
		t.Fatalf("列表不应出现已删除定义：%+v err=%v", defs, err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "s2", testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound：%v", err)
	}
	if err := repo.UpdateDefinition(ctx, Definition{StrategyID: "s2", Name: "x", DSLYaml: "name: x", DSLHash: "hx", UpdatedAt: testNow}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("已删除定义不应可修改：%v", err)
	}
}

// 同一 ID 新建：未删除的返回 ErrDefinitionExists；已软删除的就地重建（删除默认示例后重跑 setup start-space 靠它），旧版本保留。
func TestCreateDefinitionRevivesSoftDeletedID(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s1", Name: "old", DSLYaml: "name: old", DSLHash: "h1", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s1", Name: "dup", DSLYaml: "name: dup", DSLHash: "h9", CreatedAt: testNow}); !errors.Is(err, ErrDefinitionExists) {
		t.Fatalf("未删除的定义重复新建应返回 ErrDefinitionExists：%v", err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "s1", testNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s1", Name: "new", DSLYaml: "name: new", DSLHash: "h2", CreatedAt: testNow.Add(2 * time.Minute)}); err != nil {
		t.Fatalf("软删除的定义应能就地重建：%v", err)
	}
	got, err := repo.GetDefinition(ctx, "s1")
	if err != nil || got.Name != "new" || got.DSLHash != "h2" || got.DeletedAt != nil {
		t.Fatalf("重建后的定义不符：%+v err=%v", got, err)
	}
	if version, err := repo.GetDefinitionVersion(ctx, "h1"); err != nil || version.DSLYaml != "name: old" {
		t.Fatalf("旧版本应保留：%+v err=%v", version, err)
	}
}

// 仍被未删除的策略池成员引用的策略不能删除（返回 ErrInvalid 并列出策略池 ID）；
// 策略池软删除后，成员策略即可正常软删除。
func TestSoftDeleteDefinitionRejectedWhileReferencedByLivePool(t *testing.T) {
	repo := openTestStore(t)
	ctx := context.Background()
	memberDSL := "name: member\nbar: 1h\nmarket: {select: spot}\nrules:\n  - {id: r, type: rank, score: close, select: {top: 1}, weight: 1}\n"
	poolDSL := "name: pool\nbar: 1h\nstrategy_pool:\n  members:\n    - {id: a, strategy: member_a}\n  allocation: {method: fixed, ratios: {a: 1}}\n"
	for _, def := range []Definition{
		{StrategyID: "member_a", Name: "member_a", DSLYaml: memberDSL, DSLHash: "ha", CreatedAt: testNow},
		{StrategyID: "member_b", Name: "member_b", DSLYaml: memberDSL, DSLHash: "hb", CreatedAt: testNow},
		{StrategyID: "pool_1", Name: "pool_1", DSLYaml: poolDSL, DSLHash: "hp", CreatedAt: testNow},
	} {
		if err := repo.CreateDefinition(ctx, def); err != nil {
			t.Fatal(err)
		}
	}
	err := repo.SoftDeleteDefinition(ctx, "member_a", testNow.Add(time.Minute))
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "pool_1") {
		t.Fatalf("被未删除策略池引用的成员应返回 ErrInvalid 并列出池 ID：%v", err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "member_b", testNow.Add(time.Minute)); err != nil {
		t.Fatalf("未被策略池引用的策略应可删除：%v", err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "pool_1", testNow.Add(2*time.Minute)); err != nil {
		t.Fatalf("删除策略池本身应成功：%v", err)
	}
	if err := repo.SoftDeleteDefinition(ctx, "member_a", testNow.Add(3*time.Minute)); err != nil {
		t.Fatalf("策略池已软删除后应允许删除成员策略：%v", err)
	}
}
