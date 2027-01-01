package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/bootstrap"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
)

const strategyUnit = "moox-strategy.service"

var isStrategyUnitActive = func(ctx context.Context, unit string) bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	out, _ := exec.CommandContext(ctx, "systemctl", "--user", "is-active", unit).CombinedOutput()
	switch strings.TrimSpace(string(out)) {
	case "inactive", "failed", "unknown":
		return false
	default:
		return true
	}
}

func runMigrateDB(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("migrate-db", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var configPath string
	var yes, dryRun bool
	fs.StringVar(&configPath, "config", "config/app.yaml", "strategy 业务配置路径")
	fs.BoolVar(&yes, "yes", false, "确认执行策略库增量迁移并刷新 data-format")
	fs.BoolVar(&dryRun, "dry-run", false, "只检查兼容性与待迁移行数，不修改库与 data-format")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stdout, "用法：moox-strategy migrate-db [--config <app.yaml>] [--dry-run | --yes]")
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("migrate-db 不接受多余参数：%s", strings.Join(fs.Args(), " "))
	}
	if yes && dryRun {
		return errors.New("--yes 与 --dry-run 不能同时使用")
	}
	if !yes {
		dryRun = true
	}

	cfg, err := bootstrap.Load(configPath)
	if err != nil {
		return fmt.Errorf("加载策略配置失败：%w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if !dryRun && isStrategyUnitActive(ctx, strategyUnit) {
		return fmt.Errorf("检测到 %s 仍在运行：执行策略库迁移前必须先停掉 strategy 服务并完成备份", strategyUnit)
	}

	summary, err := store.MigrateSchema(ctx, cfg.Database.Path, store.MigrateSchemaOptions{DryRun: dryRun})
	if err != nil {
		return err
	}
	status := "ok"
	if dryRun {
		status = "dry_run"
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{
		"module":  "strategy",
		"action":  "migrate-db",
		"status":  status,
		"summary": summary,
	})
}
