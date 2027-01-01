package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/mooyang-code/moox/modules/strategy/schema"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "strategy.sqlite")
	repo, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatal(err)
	}
	return repo
}

var (
	testNow  = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	testHash = "sha256:def"
)

func ptr[T any](value T) *T { return &value }

// seedEnabledInstance 建立定义、实例与会话，并把实例启用到该会话。
func seedEnabledInstance(t *testing.T, repo *Store, instanceID, sessionID string, account *string) {
	t.Helper()
	ctx := context.Background()
	if _, err := repo.GetDefinition(ctx, "s1"); err != nil {
		if err := repo.CreateDefinition(ctx, Definition{StrategyID: "s1", Name: "demo", DSLYaml: "name: demo", DSLHash: testHash, CreatedAt: testNow, UpdatedAt: testNow}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.CreateInstance(ctx, Instance{InstanceID: instanceID, StrategyID: "s1", SpaceID: "space", FactorTasks: map[string]string{"spot": "ftask_a"}, LogicalAccountID: account, CreatedAt: testNow, UpdatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	if err := repo.EnableInstance(ctx, Session{SessionID: sessionID, InstanceID: instanceID, DSLHash: testHash, ResolvedJSON: `{"market":{"select":"spot","prefer":"spot"},"tasks":{"spot":{"dataset_id":"dataset_factor_a","factor_task_id":"ftask_a"}}}`, CreatedAt: testNow}, "name: demo"); err != nil {
		t.Fatal(err)
	}
}

func TestOpenApplySchemaAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strategy.sqlite")
	repo, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatal(err)
	}
	rec, err := dataformat.ReadFile(filepath.Join(filepath.Dir(path), dataformat.FileName))
	if err != nil {
		t.Fatalf("ApplySchema 应写入数据格式文件：%v", err)
	}
	if rec.Component != "strategy" || rec.Parts[dataformat.PartSQLiteSchema] == "" || rec.Parts[dataformat.PartLifecycle] == "" {
		t.Fatalf("格式记录异常：%+v", rec)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRejectsOldStrategyTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strategy.sqlite")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE t_strategies (strategy_id TEXT PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); !errors.Is(err, sqlitedb.ErrIncompatibleSchema) {
		t.Fatalf("旧库应被拒绝：%v", err)
	}
}

func TestApplySchemaRejectsMissingRequiredIndex(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	withoutIndex := strings.Replace(schema.AllSQL(), "CREATE INDEX IF NOT EXISTS idx_t_strategy_results_pending\nON t_strategy_results (c_ctime, c_result_id)\nWHERE c_publish_status = 'pending';", "", 1)
	if withoutIndex == schema.AllSQL() {
		t.Fatal("测试未能移除索引语句")
	}
	if err := db.Exec(withoutIndex).Error; err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.ValidateGORM(db, "strategy", schema.AllSQL(), false); !errors.Is(err, sqlitedb.ErrIncompatibleSchema) {
		t.Fatalf("缺少必需索引的 schema 应被拒绝：%v", err)
	}
}

// 策略库与其余 SQLite 模块保持一致：空库时允许覆盖残留的旧格式文件，已有数据时则按格式文件拒绝不兼容启动。
func TestApplySchemaMatchesUnifiedSQLiteFormatPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "strategy.sqlite")
	stale, err := dataformat.Build("strategy", map[string]string{
		dataformat.PartSQLiteSchema: "sha256:stale",
		dataformat.PartLifecycle:    "999",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dataformat.WriteDir(dir, stale); err != nil {
		t.Fatal(err)
	}

	// 空库尚无数据：应正常建表并覆盖残留格式文件。
	repo, err := Open(path)
	if err != nil {
		t.Fatalf("空库打开失败：%v", err)
	}
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		_ = repo.Close()
		t.Fatalf("空库应覆盖残留格式文件：%v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	// 已有数据后若磁盘格式文件与当前版本不符：必须在建表前拒绝启动。
	if err := dataformat.WriteDir(dir, stale); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("已有同结构库打开失败：%v", err)
	}
	defer func() { _ = reopened.Close() }()
	if err := reopened.ApplySchema(schema.AllSQL()); !errors.Is(err, dataformat.ErrIncompatibleFormat) {
		t.Fatalf("已有数据且格式不符时应拒绝启动，实际：%v", err)
	}
}
