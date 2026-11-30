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

// 同一 ID 新建：未删除的返回 ErrDefinitionExists；已软删除的就地重建（删除默认示例后重跑 setup start 靠它），旧版本保留。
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
