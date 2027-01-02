// Package ruleseed loads and safely applies the built-in Collector task bundle.
package ruleseed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/resample"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"
)

type taskSeed struct {
	Tasks []taskSeedItem `yaml:"tasks"`
}

type taskSeedItem struct {
	SpaceID     string   `yaml:"space_id"`
	TaskID      string   `yaml:"task_id"`
	TaskName    string   `yaml:"task_name"`
	Description string   `yaml:"description"`
	DataType    string   `yaml:"data_type"`
	Ingest      string   `yaml:"ingest,omitempty"`
	TagIDs      []string `yaml:"tag_ids"`
	Enabled     bool     `yaml:"enabled"`
	// Start 只给 moox-cli setup start-space 用：manual 表示不随空间启动自动启用。不进任务表。
	Start         string         `yaml:"start"`
	Creator       string         `yaml:"creator"`
	CollectParams map[string]any `yaml:"collect_params"`
}

// SeedSummary reports missing-only task application results.
type SeedSummary struct {
	TasksCreated   int `json:"tasks_created"`
	TasksUnchanged int `json:"tasks_unchanged"`
	// Created 是这次新建的任务。
	Created []domain.CollectionTask `json:"-"`
}

// Load reads and validates a Collector task bundle.
func Load(r io.Reader) ([]domain.CollectionTask, error) {
	return loadTaskSeed(r)
}

// LoadFile reads and validates a Collector task bundle from disk.
func LoadFile(path string) ([]domain.CollectionTask, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("seed file path is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open seed file: %w", err)
	}
	defer file.Close()
	return Load(file)
}

func loadTaskSeed(r io.Reader) ([]domain.CollectionTask, error) {
	if r == nil {
		return nil, fmt.Errorf("seed reader is required")
	}
	decoder := yaml.NewDecoder(r)
	decoder.KnownFields(true)
	var seed taskSeed
	if err := decoder.Decode(&seed); err != nil {
		return nil, fmt.Errorf("decode task seed: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("decode task seed: multiple YAML documents are not supported")
		}
		return nil, fmt.Errorf("decode task seed: %w", err)
	}
	if len(seed.Tasks) == 0 {
		return nil, fmt.Errorf("task seed must contain at least one task")
	}

	tasks := make([]domain.CollectionTask, 0, len(seed.Tasks))
	seen := make(map[string]struct{}, len(seed.Tasks))
	for index, item := range seed.Tasks {
		task, err := validateTaskSeedItem(item)
		if err != nil {
			return nil, fmt.Errorf("tasks[%d]: %w", index, err)
		}
		key := task.SpaceID + "\x00" + task.TaskID
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("tasks[%d]: duplicate task %s/%s", index, task.SpaceID, task.TaskID)
		}
		seen[key] = struct{}{}
		tasks = append(tasks, task)
	}
	if err := inheritResampleTags(tasks); err != nil {
		return nil, err
	}
	return tasks, nil
}

// inheritResampleTags 让合成任务继承源任务的标签，与经 RPC 新建合成任务时一致；
// 否则内置合成任务没有标签，按标签查 K 线（data kline get --tag-id）找不到它。
// 源任务不在种子文件里时必须显式写 tag_ids；显式写了就要与源任务一致。逐级合成沿源任务链往上找。
func inheritResampleTags(tasks []domain.CollectionTask) error {
	index := make(map[string]int, len(tasks))
	for i, task := range tasks {
		index[task.SpaceID+"\x00"+task.TaskID] = i
	}
	var resolve func(i, depth int) ([]string, error)
	resolve = func(i, depth int) ([]string, error) {
		task := tasks[i]
		if !strings.EqualFold(task.DataType, "kline_resample") {
			return task.TagIDs, nil
		}
		if depth > len(tasks) {
			return nil, fmt.Errorf("合成任务 %s 的源任务链有环", task.TaskID)
		}
		params, err := domain.ParseCollectParams(task.CollectParams, task.DataType)
		if err != nil {
			return nil, fmt.Errorf("合成任务 %s: %w", task.TaskID, err)
		}
		sourceIndex, ok := index[task.SpaceID+"\x00"+strings.TrimSpace(params.SourceTaskID)]
		if !ok {
			if len(task.TagIDs) == 0 {
				return nil, fmt.Errorf("合成任务 %s 的源任务 %s 不在种子文件里，无法继承标签，请写 tag_ids", task.TaskID, params.SourceTaskID)
			}
			return task.TagIDs, nil
		}
		sourceTags, err := resolve(sourceIndex, depth+1)
		if err != nil {
			return nil, err
		}
		if len(task.TagIDs) > 0 && !sameTagSet(task.TagIDs, sourceTags) {
			return nil, fmt.Errorf("合成任务 %s 的 tag_ids 与源任务 %s 不一致：合成任务继承源行情的标的范围", task.TaskID, params.SourceTaskID)
		}
		return sourceTags, nil
	}
	for i := range tasks {
		if !strings.EqualFold(tasks[i].DataType, "kline_resample") {
			continue
		}
		tags, err := resolve(i, 0)
		if err != nil {
			return err
		}
		tasks[i].TagIDs = append([]string(nil), tags...)
	}
	return nil
}

func sameTagSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	set := make(map[string]struct{}, len(left))
	for _, tag := range left {
		set[tag] = struct{}{}
	}
	for _, tag := range right {
		if _, ok := set[tag]; !ok {
			return false
		}
	}
	return true
}

func validateTaskSeedItem(item taskSeedItem) (domain.CollectionTask, error) {
	spaceID := strings.TrimSpace(item.SpaceID)
	taskID := strings.TrimSpace(item.TaskID)
	taskName := domain.NormalizeCollectionTaskName(item.TaskName)
	dataType := strings.ToLower(strings.TrimSpace(item.DataType))
	tagIDs := normalizeSeedTagIDs(item.TagIDs)
	if err := domain.ValidateCollectionTaskName(taskName); err != nil {
		return domain.CollectionTask{}, fmt.Errorf("task_name: %w", err)
	}
	if spaceID == "" || taskID == "" || dataType == "" {
		return domain.CollectionTask{}, fmt.Errorf("space_id, task_id and data_type are required")
	}
	ingest := strings.ToLower(strings.TrimSpace(item.Ingest))
	if ingest != "" {
		if dataType != domain.DataTypeKline {
			return domain.CollectionTask{}, fmt.Errorf("ingest is only valid for kline tasks")
		}
		if err := domain.ValidateIngest(ingest); err != nil {
			return domain.CollectionTask{}, fmt.Errorf("ingest: %w", err)
		}
	}
	if start := strings.TrimSpace(item.Start); start != "" && start != "manual" {
		return domain.CollectionTask{}, fmt.Errorf("start must be empty or manual")
	}
	if dataType != "kline_resample" && len(tagIDs) == 0 {
		return domain.CollectionTask{}, fmt.Errorf("tag_ids are required for direct collection tasks")
	}
	if item.CollectParams == nil {
		return domain.CollectionTask{}, fmt.Errorf("collect_params is required")
	}
	rawParams, err := json.Marshal(item.CollectParams)
	if err != nil {
		return domain.CollectionTask{}, fmt.Errorf("marshal collect_params: %w", err)
	}
	params, err := domain.ParseCollectParams(string(rawParams), dataType)
	if err != nil {
		return domain.CollectionTask{}, fmt.Errorf("collect_params: %w", err)
	}
	resultIDs := taskresult.ResultIDs(taskID)
	if dataType == "kline_resample" {
		if err := resample.ValidateTaskParamsBasic(params, resultIDs.DatasetID); err != nil {
			return domain.CollectionTask{}, fmt.Errorf("collect_params: %w", err)
		}
	} else {
		if err := params.ValidateKline(); err != nil {
			return domain.CollectionTask{}, fmt.Errorf("collect_params: %w", err)
		}
		params.OutputFields = taskresult.NormalizeOutputFields(spaceID, dataType, params.OutputFields)
	}
	canonical, err := json.Marshal(params)
	if err != nil {
		return domain.CollectionTask{}, fmt.Errorf("marshal canonical collect_params: %w", err)
	}
	// 合成任务和经 RPC 新建时一样从“等待准备”开始，由准备定时器建目标数据集；留空会被补成 ready，目标数据集永远不建。
	prepareState := domain.CollectionTaskPrepareState("")
	if dataType == "kline_resample" {
		prepareState = domain.PrepareStateWaitingView
	}
	return domain.CollectionTask{
		PrepareState:    prepareState,
		SpaceID:         spaceID,
		TaskID:          taskID,
		TaskName:        taskName,
		Description:     strings.TrimSpace(item.Description),
		DataType:        dataType,
		Ingest:          ingest,
		TagIDs:          tagIDs,
		CollectParams:   string(canonical),
		Enabled:         item.Enabled,
		Creator:         strings.TrimSpace(item.Creator),
		ResultDatasetID: resultIDs.DatasetID,
	}, nil
}

func normalizeSeedTagIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// SeedIfEmpty 只在任务表完全为空（全新安装）时写入内置任务；已有任何任务时不动，
// 所以用户删除或改动过默认任务后，重启不会把它们加回来。
func SeedIfEmpty(ctx context.Context, repo *store.TaskRepository, tasks []domain.CollectionTask) (SeedSummary, error) {
	if repo == nil {
		return SeedSummary{}, fmt.Errorf("task repository is required")
	}
	_, total, err := repo.List(ctx, store.TaskFilter{Page: 1, PageSize: 1})
	if err != nil {
		return SeedSummary{}, fmt.Errorf("check existing tasks: %w", err)
	}
	if total > 0 {
		return SeedSummary{}, nil
	}
	return SeedMissing(ctx, repo, tasks)
}

// SeedMissing 只新建库里没有的（空间，任务 ID）；已有的任务不动，用户停用或改过的都保留。
func SeedMissing(ctx context.Context, repo *store.TaskRepository, tasks []domain.CollectionTask) (SeedSummary, error) {
	var summary SeedSummary
	missing, err := Missing(ctx, repo, tasks)
	if err != nil {
		return summary, err
	}
	summary.TasksUnchanged = len(tasks) - len(missing)
	for _, task := range missing {
		if err := repo.Create(ctx, task); err != nil {
			return summary, fmt.Errorf("新建内置采集任务 %s/%s 失败：%w", task.SpaceID, task.TaskID, err)
		}
		summary.TasksCreated++
		summary.Created = append(summary.Created, task)
	}
	return summary, nil
}

// Missing 返回种子里有、任务表里没有的任务，只读。
func Missing(ctx context.Context, repo *store.TaskRepository, tasks []domain.CollectionTask) ([]domain.CollectionTask, error) {
	if repo == nil {
		return nil, fmt.Errorf("task repository is required")
	}
	var missing []domain.CollectionTask
	for _, task := range tasks {
		_, err := repo.GetByTaskID(ctx, task.SpaceID, task.TaskID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			missing = append(missing, task)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("查内置采集任务 %s/%s 失败：%w", task.SpaceID, task.TaskID, err)
		}
	}
	return missing, nil
}
