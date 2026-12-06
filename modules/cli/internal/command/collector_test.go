package command

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestDefaultCryptoCollectorTasksSelectOnlyKlineFields(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	var bundle struct {
		Tasks []struct {
			SpaceID       string `yaml:"space_id"`
			TaskName      string `yaml:"task_name"`
			DataType      string `yaml:"data_type"`
			CollectParams struct {
				Frequency    string   `yaml:"frequency"`
				OutputFields []string `yaml:"output_fields"`
			} `yaml:"collect_params"`
		} `yaml:"tasks"`
	}
	require.NoError(t, yaml.Unmarshal(content, &bundle))
	wantFields := []string{"open", "high", "low", "close", "volume", "quote_volume", "trade_num"}
	wantTasks := map[string]bool{
		"Binance 现货 K 线 1m": false,
		"Binance 合约 K 线 1m": false,
	}
	for _, task := range bundle.Tasks {
		if task.SpaceID != "crypto" || task.DataType != "kline" {
			continue
		}
		if _, ok := wantTasks[task.TaskName]; !ok {
			continue
		}
		wantTasks[task.TaskName] = true
		assert.Equal(t, wantFields, task.CollectParams.OutputFields, task.TaskName)
	}
	for name, found := range wantTasks {
		assert.True(t, found, "missing default task %s", name)
	}
}

func TestDefaultStockCNCollectorTasksRequireExplicitActivation(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	var bundle struct {
		Tasks []struct {
			SpaceID       string         `yaml:"space_id"`
			TaskID        string         `yaml:"task_id"`
			DataType      string         `yaml:"data_type"`
			TagIDs        []string       `yaml:"tag_ids"`
			Enabled       bool           `yaml:"enabled"`
			Start         string         `yaml:"start"`
			CollectParams map[string]any `yaml:"collect_params"`
		} `yaml:"tasks"`
	}
	require.NoError(t, yaml.Unmarshal(content, &bundle))
	var stock []string
	var fullDailyFields []any
	var hourlyFields []any
	for _, task := range bundle.Tasks {
		if task.SpaceID != "stockcn" {
			continue
		}
		frequency := fmt.Sprint(task.CollectParams["frequency"])
		stock = append(stock, task.DataType+"/"+strings.Join(task.TagIDs, ",")+"/"+frequency+"/"+task.Start)
		assert.False(t, task.Enabled)
		switch task.TaskID {
		case "dasftksvjhj2jom4vhj0":
			fullDailyFields, _ = task.CollectParams["output_fields"].([]any)
		case "dasftksvjhj2jom4vhn0":
			hourlyFields, _ = task.CollectParams["output_fields"].([]any)
		}
	}
	assert.Equal(t, []string{"kline/cn_hs300/5m/", "kline/cn_hs300/1d/manual", "kline/cn_hs300/1d/manual", "kline/cn_hs300/1h/manual"}, stock,
		"A 股有沪深 300 的 5m 任务、纯日线任务、全字段日线任务和 1h 任务，都默认停用；日线与 1h 任务 setup start-space 不启用")
	assert.Len(t, fullDailyFields, 140, "全字段 A 股日线任务应包含 22 基础字段 + 118 附加字段")
	assert.Contains(t, fullDailyFields, "mkt_main_net_inflow")
	assert.Contains(t, fullDailyFields, "cn_money_report_month")
	assert.Contains(t, fullDailyFields, "fin_preferred_stock")
	assert.Contains(t, fullDailyFields, "fin_revenue_q_yoy_prev")
	assert.Contains(t, fullDailyFields, "limit_pct")
	assert.Contains(t, fullDailyFields, "ff_net")
	assert.Contains(t, fullDailyFields, "notice_count")
	assert.Len(t, hourlyFields, 23, "A 股 1h 任务应包含 22 基础字段 + adj_factor")
	assert.Contains(t, hourlyFields, "adj_factor")

	// setup start-space 跳过两条日线任务与 1h 任务。
	path := filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml")
	manual, err := manualStartTasks(path, "stockcn")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		"dasftksvjhj2jom4vhi0": true,
		"dasftksvjhj2jom4vhj0": true,
		"dasftksvjhj2jom4vhn0": true,
	}, manual)
}

func TestResolveCollectorRootMissing(t *testing.T) {
	_, err := resolveCollectorRoot("/nonexistent/path")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "collector root not found")
}
