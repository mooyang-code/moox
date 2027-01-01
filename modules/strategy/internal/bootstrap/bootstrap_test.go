package bootstrap

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	_ "trpc.group/trpc-go/trpc-filter/recovery"
	_ "trpc.group/trpc-go/trpc-filter/validation"
	trpc "trpc.group/trpc-go/trpc-go"
	_ "trpc.group/trpc-go/trpc-metrics-prometheus"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/schema"
	_ "github.com/mooyang-code/moox/packages/tracecontext"
)

// 没有接线 Factor 与 Storage 的进程也能启动（只管理定义），并把遗留的 running 回放标记为 failed(interrupted)。
func TestInitializeMarksInterruptedReplays(t *testing.T) {
	t.Setenv("MOOX_INSTANCE_ID", "strategy-test")
	t.Setenv("MOOX_NODE_ID", "strategy-node")
	t.Setenv("MOOX_BOOT_ID", "strategy-boot")
	// 进程级默认注册表在多次初始化之间需要干净。
	previous := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	t.Cleanup(func() { prometheus.DefaultRegisterer = previous })
	database := filepath.Join(t.TempDir(), "strategy.sqlite")
	repo, err := store.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// 创建时间用当前时间：Initialize 会启动保留清理，写死的日期超过保留天数后，回放会在断言前被删掉。
	now := time.Now().UTC()
	if err := repo.CreateReplay(ctx, store.Replay{ReplayID: "p1", DSLYaml: "name: demo", DSLHash: "sha256:demo", Calendar: "crypto_24x7", Bar: "1h", SpaceID: "crypto", Tasks: map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: seedTime, EndTime: seedTime.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ClaimNextReplay(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件")
	}
	trpcConfig, err := trpc.LoadConfig(filepath.Join(filepath.Dir(testFile), "../../config/trpc_go.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// 网关是必需依赖：用网关桩的配置装配，数据库换成上面预置了遗留回放的那个。
	cfg, _ := strategyGatewayFixture(t, "")
	cfg.Database.Path = database
	server, closeFn, err := Initialize(ctx, trpc.NewServerWithConfig(trpcConfig), cfg)
	if err != nil {
		t.Fatalf("Initialize() 失败：%v", err)
	}
	if server == nil || closeFn == nil {
		t.Fatal("Initialize() 返回的资源不完整")
	}
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	interrupted, err := reopened.GetReplay(ctx, "p1")
	if err != nil || interrupted.Status != store.ReplayFailed || interrupted.Error != "interrupted" {
		t.Fatalf("遗留的 running 回放应标记为 failed(interrupted)：%+v err=%v", interrupted, err)
	}
}
