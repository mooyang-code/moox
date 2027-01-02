package ruleseed

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validSeed = `tasks:
  - space_id: crypto
    task_id: test-task-1
    task_name: Binance 现货 K 线 1m
    data_type: kline
    tag_ids: [binance_spot]
    enabled: true
    creator: moox-setup
    collect_params:
      frequency: 1m
`

func TestLoadTaskSeed(t *testing.T) {
	tasks, err := loadTaskSeed(strings.NewReader(validSeed))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	task := tasks[0]
	assert.Equal(t, "crypto", task.SpaceID)
	assert.Equal(t, "test-task-1", task.TaskID)
	assert.Equal(t, "Binance 现货 K 线 1m", task.TaskName)
	assert.Equal(t, "kline", task.DataType)
	assert.Equal(t, []string{"binance_spot"}, task.TagIDs)
	assert.Equal(t, "moox-setup", task.Creator)
	assert.True(t, task.Enabled)
	ids := taskresult.ResultIDs(task.TaskID)
	assert.Equal(t, ids.DatasetID, task.ResultDatasetID)
	params, err := domain.ParseCollectParams(task.CollectParams, task.DataType)
	require.NoError(t, err)
	assert.Equal(t, "1m", params.Frequency)
	assert.NotContains(t, task.CollectParams, "target_dataset_id")
}

// Every collection task owns exactly one result Dataset derived from its
// own task ID; no seeded task may share another task's result.
func TestSeededTasksEachOwnTheirResultDataset(t *testing.T) {
	tasks, err := LoadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, tasks)
	owners := make(map[string]string, len(tasks))
	for _, task := range tasks {
		ids := taskresult.ResultIDs(task.TaskID)
		assert.Equal(t, ids.DatasetID, task.ResultDatasetID, "task %s", task.TaskID)
		_, err := domain.ParseCollectParams(task.CollectParams, task.DataType)
		require.NoError(t, err)
		assert.NotContains(t, task.CollectParams, "target_dataset_id")
		key := task.SpaceID + "/" + task.ResultDatasetID
		require.NotContains(t, owners, key, "task %s shares a result Dataset with %s", task.TaskID, owners[key])
		owners[key] = task.TaskID
	}
}

// 数据集名在空间内唯一：内置任务的结果数据集名同一空间里撞了，全新安装时 Collector 核对任务元数据建不了数据集，一直重试起不来。
// 合成任务的结果数据集由 resample 按源数据集另起名字，不在这里核对。
func TestSeededTaskResultNamesUniquePerSpace(t *testing.T) {
	tasks, err := LoadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	names := map[string]string{}
	for _, task := range tasks {
		if strings.EqualFold(task.DataType, "kline_resample") {
			continue
		}
		name := taskresult.ResultDisplayName(task.TaskID, taskresult.Config{Name: task.TaskName, Description: task.Description})
		key := task.SpaceID + "/" + name
		require.NotContains(t, names, key, "空间 %s 的任务 %s 与 %s 的结果数据集都叫 %q", task.SpaceID, task.TaskID, names[key], name)
		names[key] = task.TaskID
	}
}

func TestLoadTaskSeedRejectsConfiguredResultIdentity(t *testing.T) {
	seed := strings.Replace(validSeed,
		"    creator: moox-setup\n",
		"    creator: moox-setup\n    result_dataset_id: dataset_arbitrary\n", 1)
	_, err := Load(strings.NewReader(seed))
	require.Error(t, err)
}

func TestLoadTaskSeedAcceptsOnlyManualStartMarker(t *testing.T) {
	manual := strings.Replace(validSeed, "    enabled: true\n", "    enabled: false\n    start: manual\n", 1)
	tasks, err := Load(strings.NewReader(manual))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.False(t, tasks[0].Enabled)

	_, err = Load(strings.NewReader(strings.Replace(manual, "start: manual", "start: auto", 1)))
	require.ErrorContains(t, err, "start must be empty or manual")
}

func TestLoadTaskSeedRejectsUnknownField(t *testing.T) {
	_, err := loadTaskSeed(strings.NewReader("tasks:\n  - task_id: r1\n    mystery: true\n"))
	require.ErrorContains(t, err, "field mystery not found")
}

func TestLoadTaskSeedRequiresTrimmedTaskName(t *testing.T) {
	missing := strings.Replace(validSeed, "    task_name: Binance 现货 K 线 1m\n", "", 1)
	blank := strings.Replace(validSeed, "    task_name: Binance 现货 K 线 1m", "    task_name: \"  \\t  \"", 1)
	tooLong := strings.Replace(validSeed, "    task_name: Binance 现货 K 线 1m", "    task_name: "+strings.Repeat("任", 81), 1)

	for name, raw := range map[string]string{"missing": missing, "blank": blank, "too long": tooLong} {
		t.Run(name, func(t *testing.T) {
			_, err := loadTaskSeed(strings.NewReader(raw))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "task_name")
			assert.NotContains(t, err.Error(), "rule")
		})
	}

	trimmed := strings.Replace(validSeed, "task_name: Binance 现货 K 线 1m", "task_name: \"  Binance 现货 K 线 1m  \"", 1)
	tasks, err := loadTaskSeed(strings.NewReader(trimmed))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, "Binance 现货 K 线 1m", tasks[0].TaskName)
}

func TestLoadTaskSeedRejectsInvalidContracts(t *testing.T) {
	tests := map[string]string{
		"duplicate":         strings.Replace(validSeed, "tasks:\n", "tasks:\n"+strings.TrimPrefix(validSeed, "tasks:\n"), 1),
		"legacy provider":   strings.Replace(validSeed, "    tag_ids: [binance_spot]\n", "    provider: binance\n    tag_ids: [binance_spot]\n", 1),
		"caller result":     strings.Replace(validSeed, "      frequency: 1m\n", "      target_dataset_id: caller-target\n      frequency: 1m\n", 1),
		"routing in params": strings.Replace(validSeed, "      frequency: 1m\n", "      provider: binance\n      market_type: spot\n      frequency: 1m\n", 1),
		"bad frequency":     strings.Replace(validSeed, "frequency: 1m", "frequency: instant", 1),
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := loadTaskSeed(strings.NewReader(raw))
			require.Error(t, err)
		})
	}
}

func TestSeedMissingIsIdempotentAndPreservesEdits(t *testing.T) {
	mgr, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	require.NoError(t, mgr.ApplySchema(schema.AllSQL()))
	tasks, err := loadTaskSeed(strings.NewReader(validSeed))
	require.NoError(t, err)
	ctx := context.Background()
	first, err := SeedMissing(ctx, mgr.Tasks(), tasks)
	require.NoError(t, err)
	assert.Equal(t, 1, first.TasksCreated)
	assert.Zero(t, first.TasksUnchanged)
	assert.Len(t, first.Created, 1)
	second, err := SeedMissing(ctx, mgr.Tasks(), tasks)
	require.NoError(t, err)
	assert.Equal(t, SeedSummary{TasksUnchanged: 1}, second)
	require.NoError(t, mgr.Tasks().SetEnabled(ctx, "crypto", tasks[0].TaskID, false))
	third, err := SeedMissing(ctx, mgr.Tasks(), tasks)
	require.NoError(t, err)
	assert.Equal(t, SeedSummary{TasksUnchanged: 1}, third)
	got, err := mgr.Tasks().GetByTaskID(ctx, "crypto", tasks[0].TaskID)
	require.NoError(t, err)
	assert.False(t, got.Enabled)
}

// 内置任务只在任务表为空的全新安装时写入：已有任何任务（包括用户删到只剩一个）就不再补回。
func TestSeedIfEmptyOnlySeedsAFreshDatabase(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	tasks, err := loadTaskSeed(strings.NewReader(validSeed))
	require.NoError(t, err)

	summary, err := SeedIfEmpty(ctx, db.Tasks(), tasks)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.TasksCreated)

	require.NoError(t, db.Tasks().DeleteByTaskID(ctx, "crypto", "test-task-1"))
	other := tasks[0]
	other.TaskID, other.TaskName = "other-task", "Binance 合约 K 线 1m"
	require.NoError(t, db.Tasks().Create(ctx, other))
	summary, err = SeedIfEmpty(ctx, db.Tasks(), tasks)
	require.NoError(t, err)
	assert.Equal(t, 0, summary.TasksCreated, "已有其他任务，不再补回默认任务")
	_, err = db.Tasks().GetByTaskID(ctx, "crypto", "test-task-1")
	assert.Error(t, err)
}

// 内置合成任务写库后处于“等待准备”，启用后准备定时器才会去建目标数据集；直采任务照常是 ready。
func TestSeededResampleTaskWaitsForPreparation(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	tasks, err := LoadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	_, err = SeedIfEmpty(ctx, db.Tasks(), tasks)
	require.NoError(t, err)
	resample, err := db.Tasks().GetByTaskID(ctx, "crypto", "dasftksvjhj2jom4vhm0")
	require.NoError(t, err)
	assert.False(t, resample.Enabled, "默认停用，setup start-space 在源任务启用后再启用")
	assert.Equal(t, domain.PrepareStateWaitingView, resample.PrepareState)
	direct, err := db.Tasks().GetByTaskID(ctx, "crypto", "dasftksvjhj2jom4vhdg")
	require.NoError(t, err)
	assert.Equal(t, domain.PrepareStateReady, direct.PrepareState)
}

// 内置合成任务继承源任务的标签（与经 RPC 新建时一致），按标签查 K 线才能找到它。
func TestSeededResampleTasksInheritSourceTags(t *testing.T) {
	tasks, err := LoadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	found := false
	for _, task := range tasks {
		if !strings.EqualFold(task.DataType, "kline_resample") {
			continue
		}
		found = true
		assert.NotEmpty(t, task.TagIDs, "合成任务 %s 应继承源任务的标签", task.TaskID)
	}
	require.True(t, found, "内置任务里应有合成任务")
}

func TestLoadTaskSeedResampleTags(t *testing.T) {
	resample := func(source, tags string) string {
		return `  - space_id: crypto
    task_id: test-resample
    task_name: 合成 5m
    data_type: kline_resample
` + tags + `    enabled: false
    creator: moox-setup
    collect_params:
      source_task_id: ` + source + `
      source_dataset_id: dataset_src
      source_frequency: 1m
      source_series_tag: venue:binance
      target_frequency: 5m
`
	}

	tasks, err := Load(strings.NewReader(validSeed + resample("test-task-1", "")))
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	assert.Equal(t, []string{"binance_spot"}, tasks[1].TagIDs)

	_, err = Load(strings.NewReader(validSeed + resample("missing-task", "")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "请写 tag_ids")

	_, err = Load(strings.NewReader(validSeed + resample("test-task-1", "    tag_ids: [binance_swap]\n")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不一致")
}

func TestLoadTaskSeedSupportsExplicitKlineIngest(t *testing.T) {
	raw := `tasks:
  - space_id: stockus
    task_id: us-local-5m
    task_name: 美股 K 线 5m
    data_type: kline
    ingest: local
    tag_ids: [us_spx]
    enabled: false
    creator: moox-setup
    collect_params:
      frequency: 5m
`
	tasks, err := Load(strings.NewReader(raw))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, domain.IngestLocal, tasks[0].Ingest)

	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	_, err = SeedIfEmpty(context.Background(), db.Tasks(), tasks)
	require.NoError(t, err)
	persisted, err := db.Tasks().GetByTaskID(context.Background(), "stockus", "us-local-5m")
	require.NoError(t, err)
	assert.Equal(t, domain.IngestLocal, persisted.Ingest, "显式指定的 ingest=local 应覆盖市场默认的 scf")

	_, err = Load(strings.NewReader(strings.Replace(raw, "ingest: local", "ingest: bad_mode", 1)))
	require.Error(t, err)
}
