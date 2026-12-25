package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/bootstrap"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/ruleseed"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	collectorschema "github.com/mooyang-code/moox/modules/collector/schema"
)

const defaultInitDBPath = "./data/moox_collector.db"

type initResult struct {
	Module         string `json:"module"`
	Action         string `json:"action"`
	Status         string `json:"status"`
	DBPath         string `json:"db_path"`
	TasksCreated   int    `json:"tasks_created"`
	TasksUnchanged int    `json:"tasks_unchanged"`
	// Tasks 是这次补写的内置任务；带 --check 时是种子里有、库里还没有的任务（没有写入）。
	Tasks []initTask `json:"tasks,omitempty"`
}

type initTask struct {
	SpaceID  string `json:"space_id"`
	TaskID   string `json:"task_id"`
	TaskName string `json:"task_name"`
}

func isInitCommand(args []string) bool {
	return len(args) > 1 && args[1] == "init"
}

func runInitCommand(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "init" {
		return fmt.Errorf("expected init command")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := defaultInitDBPath
	fs.StringVar(&dbPath, "db-path", dbPath, "SQLite database path")
	seedFile := ""
	fs.StringVar(&seedFile, "seed-file", seedFile, "内置采集任务种子文件；只新建库里没有的任务")
	configFile := fs.String("config", "", "Collector 的 app.yaml；任务没写采集方式时按它决定默认值，不填按市场默认值")
	check := fs.Bool("check", false, "只列出种子里有、库里没有的任务，不建表也不写入")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected init arguments: %s", strings.Join(fs.Args(), " "))
	}
	seedFile = strings.TrimSpace(seedFile)
	if *check && seedFile == "" {
		return fmt.Errorf("--check 要和 --seed-file 一起用")
	}
	if !*check {
		if err := applySchema(dbPath, collectorschema.AllSQL()); err != nil {
			return err
		}
	}
	result := initResult{
		Module: "collector",
		Action: "init",
		Status: "ok",
		DBPath: dbPath,
	}
	if seedFile != "" {
		summary, err := seedTasks(dbPath, seedFile, strings.TrimSpace(*configFile), *check)
		if err != nil {
			return err
		}
		result.TasksCreated = summary.TasksCreated
		result.TasksUnchanged = summary.TasksUnchanged
		for _, task := range summary.Created {
			result.Tasks = append(result.Tasks, initTask{SpaceID: task.SpaceID, TaskID: task.TaskID, TaskName: task.TaskName})
		}
	}
	return json.NewEncoder(stdout).Encode(result)
}

func printInitError(stderr io.Writer, err error) {
	if stderr == nil {
		stderr = io.Discard
	}
	_ = json.NewEncoder(stderr).Encode(map[string]string{
		"error":   "init_failed",
		"message": err.Error(),
	})
}

func applySchema(dbPath string, rawSQL string) error {
	if dbPath == "" {
		return fmt.Errorf("db path is required")
	}
	db, err := store.Open(&store.Options{Path: dbPath})
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	if err := db.ApplySchema(rawSQL); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

// seedTasks 补写种子里有、库里没有的任务；check 为 true 时只查不写，Created 里放缺的任务、TasksCreated 为 0。
// 默认采集方式要和 Collector 启动时写种子一致：没开云函数的部署（configFile 里没有 scf_markets）写成本机拉取。
func seedTasks(dbPath, seedFile, configFile string, check bool) (ruleseed.SeedSummary, error) {
	tasks, err := ruleseed.LoadFile(seedFile)
	if err != nil {
		return ruleseed.SeedSummary{}, err
	}
	defaultIngest := markets.DefaultIngest
	if configFile != "" {
		cfg, err := bootstrap.Load(configFile)
		if err != nil {
			return ruleseed.SeedSummary{}, err
		}
		defaultIngest = cfg.DefaultIngest
	}
	db, err := store.Open(&store.Options{Path: dbPath, DefaultIngest: defaultIngest})
	if err != nil {
		return ruleseed.SeedSummary{}, fmt.Errorf("open database for task seed: %w", err)
	}
	defer db.Close()
	if check {
		missing, err := ruleseed.Missing(context.Background(), db.Tasks(), tasks)
		if err != nil {
			return ruleseed.SeedSummary{}, err
		}
		return ruleseed.SeedSummary{TasksUnchanged: len(tasks) - len(missing), Created: missing}, nil
	}
	summary, err := ruleseed.SeedMissing(context.Background(), db.Tasks(), tasks)
	if err != nil {
		return ruleseed.SeedSummary{}, err
	}
	return summary, nil
}
