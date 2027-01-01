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

	"github.com/mooyang-code/moox/modules/eventbus/internal/bootstrap"
	"github.com/mooyang-code/moox/modules/eventbus/internal/config"
)

const eventbusUnit = "moox-eventbus.service"

var isEventBusUnitActive = func(ctx context.Context, unit string) bool {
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

func runMigrateFormat(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("migrate-format", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var configPath string
	var yes, dryRun bool
	fs.StringVar(&configPath, "config", "config/app.yaml", "eventbus 业务配置路径")
	fs.BoolVar(&yes, "yes", false, "确认刷新 EventBus data-format")
	fs.BoolVar(&dryRun, "dry-run", false, "只核对拓扑兼容性与摘要差异，不修改 data-format")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stdout, "用法：moox-eventbus migrate-format [--config <app.yaml>] [--dry-run | --yes]")
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("migrate-format 不接受多余参数：%s", strings.Join(fs.Args(), " "))
	}
	if yes && dryRun {
		return errors.New("--yes 与 --dry-run 不能同时使用")
	}
	if !yes {
		dryRun = true
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("加载 eventbus 配置失败：%w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if !dryRun && isEventBusUnitActive(ctx, eventbusUnit) {
		return fmt.Errorf("检测到 %s 仍在运行：刷新 data-format 前必须先停掉 eventbus 服务并完成备份", eventbusUnit)
	}

	summary, err := bootstrap.MigrateFormat(cfg.Broker.StoreDir, dryRun)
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
		"module":  "eventbus",
		"action":  "migrate-format",
		"status":  status,
		"summary": summary,
	})
}
