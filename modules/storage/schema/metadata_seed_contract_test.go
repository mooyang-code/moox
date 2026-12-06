package schema

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

// 种子不声明数据集：行情数据集由采集任务派生，因子结果由因子任务派生，每个数据集的查询索引由 Storage 自动建，
// 所以种子里没有数据集、列、字段目录与 View。
func TestDefaultSetupSeedDeclaresNoDatasets(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "setup", "metadata.yaml"))
	require.NoError(t, err)
	var sections map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &sections))
	for _, removed := range []string{"datasets", "dataset_columns", "field_groups", "fields", "views"} {
		require.NotContains(t, sections, removed, "种子里不应再有 %s 段", removed)
	}
}
