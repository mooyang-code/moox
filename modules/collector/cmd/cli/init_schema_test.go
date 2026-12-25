package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/ruleseed"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestIsInitCommand(t *testing.T) {
	assert.False(t, isInitCommand(nil))
	assert.False(t, isInitCommand([]string{"moox-collector"}))
	assert.True(t, isInitCommand([]string{"moox-collector", "init"}))
}

func TestPrintInitError(t *testing.T) {
	var buf bytes.Buffer
	printInitError(&buf, errors.New("schema failed"))
	assert.Contains(t, buf.String(), "init_failed")
	assert.Contains(t, buf.String(), "schema failed")
	printInitError(nil, errors.New("ignored"))
}

func TestRunInitCommandAppliesCollectorSchema(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "collector.db")
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	if err := runInitCommand([]string{"init", "--db-path", dbPath}, &stdout, &stderr); err != nil {
		t.Fatalf("runInitCommand() error = %v, stderr = %s", err, stderr.String())
	}
	assertTableExists(t, dbPath, "t_collector_resample_jobs")
	assertTableNotExists(t, dbPath, "t_collector_execution_logs")
	if stdout.String() == "" {
		t.Fatalf("runInitCommand() wrote empty stdout")
	}
}

// 用随发布安装的真实种子（config/setup/collection-tasks.yaml）初始化：每个内置任务都写进去，采集方式按市场默认值填上
// （crypto 是 stream，A 股、港股、美股是 scf，合成任务为空）；重跑不重复写入。
func TestRunInitCommandSeedsBuiltInTasks(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "collector.db")
	seedPath := filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml")
	seeds, err := ruleseed.LoadFile(seedPath)
	require.NoError(t, err)
	require.NotEmpty(t, seeds)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	require.NoError(t, runInitCommand([]string{"init", "--db-path", dbPath, "--seed-file", seedPath}, &stdout, &stderr), stderr.String())
	var result initResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	assert.Equal(t, len(seeds), result.TasksCreated)
	assert.Equal(t, 0, result.TasksUnchanged)
	assert.NotContains(t, stdout.String(), `"created"`)
	stdout.Reset()
	require.NoError(t, runInitCommand([]string{"init", "--db-path", dbPath, "--seed-file", seedPath}, &stdout, &stderr), stderr.String())
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
	assert.Equal(t, 0, result.TasksCreated)
	assert.Equal(t, len(seeds), result.TasksUnchanged)

	mgr, err := store.Open(&store.Options{Path: dbPath})
	require.NoError(t, err)
	defer mgr.Close()
	// --check 只列出缺的任务，不写入；再跑一次不带 --check 的才补上。
	raw, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, raw.Exec("DELETE FROM t_collector_task_tags WHERE c_space_id = ? AND c_task_id = ?", seeds[0].SpaceID, seeds[0].TaskID).Error)
	require.NoError(t, raw.Exec("DELETE FROM t_collector_tasks WHERE c_space_id = ? AND c_task_id = ?", seeds[0].SpaceID, seeds[0].TaskID).Error)
	for _, args := range [][]string{{"--check"}, {"--check"}, nil} {
		stdout.Reset()
		result = initResult{}
		require.NoError(t, runInitCommand(append([]string{"init", "--db-path", dbPath, "--seed-file", seedPath}, args...), &stdout, &stderr), stderr.String())
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
		assert.Equal(t, []initTask{{SpaceID: seeds[0].SpaceID, TaskID: seeds[0].TaskID, TaskName: seeds[0].TaskName}}, result.Tasks)
		assert.Equal(t, len(seeds)-1, result.TasksUnchanged)
		assert.Equal(t, len(args) == 0, result.TasksCreated == 1)
	}
	require.ErrorContains(t, runInitCommand([]string{"init", "--db-path", dbPath, "--check"}, &stdout, &stderr), "--seed-file")
	want := map[string]string{"crypto": domain.IngestStreaming, "stockcn": domain.IngestSCF, "stockhk": domain.IngestSCF, "stockus": domain.IngestSCF}
	for _, seed := range seeds {
		task, err := mgr.Tasks().GetByTaskID(context.Background(), seed.SpaceID, seed.TaskID)
		require.NoError(t, err, seed.TaskID)
		assert.Equal(t, seed.Enabled, task.Enabled, seed.TaskID)
		switch task.DataType {
		case domain.DataTypeKline:
			expected, ok := want[task.SpaceID]
			require.True(t, ok, "种子里出现了没登记期望值的空间 %s", task.SpaceID)
			assert.Equal(t, expected, task.Ingest, "%s/%s", task.SpaceID, task.TaskID)
		default:
			assert.Empty(t, task.Ingest, "合成任务没有采集方式：%s/%s", task.SpaceID, task.TaskID)
		}
	}
}

func assertTableExists(t *testing.T, dbPath string, tableName string) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	var count int64
	if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", tableName).Scan(&count).Error; err != nil {
		t.Fatalf("query table %s: %v", tableName, err)
	}
	if count != 1 {
		t.Fatalf("table %s exists = %d, want 1", tableName, count)
	}
}

func assertTableNotExists(t *testing.T, dbPath string, tableName string) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	var count int64
	if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", tableName).Scan(&count).Error; err != nil {
		t.Fatalf("query table %s: %v", tableName, err)
	}
	if count != 0 {
		t.Fatalf("table %s exists = %d, want 0", tableName, count)
	}
}

// 带部署的 app.yaml 时，默认采集方式和 Collector 启动时一致：没开云函数（没有 scf_markets）的股票任务由本机拉取。
func TestRunInitCommandSeedsIngestByConfig(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "collector.db")
	seedPath := filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml")
	configPath := filepath.Join("..", "..", "config", "app.yaml")
	var stdout, stderr bytes.Buffer
	require.NoError(t, runInitCommand([]string{"init", "--db-path", dbPath, "--seed-file", seedPath, "--config", configPath}, &stdout, &stderr), stderr.String())

	seeds, err := ruleseed.LoadFile(seedPath)
	require.NoError(t, err)
	mgr, err := store.Open(&store.Options{Path: dbPath})
	require.NoError(t, err)
	defer mgr.Close()
	checked := 0
	for _, seed := range seeds {
		task, err := mgr.Tasks().GetByTaskID(context.Background(), seed.SpaceID, seed.TaskID)
		require.NoError(t, err)
		if task.DataType == domain.DataTypeKline && task.SpaceID == "stockcn" {
			assert.Equal(t, domain.IngestLocal, task.Ingest, task.TaskID)
			checked++
		}
	}
	require.NotZero(t, checked)
}

// 整个程序的标准输出只有一段 JSON（moox-cli 直接解析它），日志不能混进来。
func TestMainPrintsOnlyJSON(t *testing.T) {
	if dbPath := os.Getenv("MOOX_TEST_CLI_DB"); dbPath != "" {
		os.Args = []string{"moox-collector-cli", "init", "--db-path", dbPath, "--seed-file", filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml")}
		main()
		os.Exit(0)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestMainPrintsOnlyJSON$")
	command.Env = append(os.Environ(), "MOOX_TEST_CLI_DB="+filepath.Join(t.TempDir(), "collector.db"))
	output, err := command.Output()
	require.NoError(t, err)
	var result initResult
	require.NoError(t, json.Unmarshal(output, &result), string(output))
	require.NotZero(t, result.TasksCreated)
}
