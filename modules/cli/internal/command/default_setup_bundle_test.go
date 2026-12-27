package command

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func defaultSetupBundlePath(parts ...string) string {
	items := []string{"..", "..", "..", "..", "config", "setup"}
	return filepath.Join(append(items, parts...)...)
}

func TestDefaultSetupBundleDefinesBusinessSpaces(t *testing.T) {
	seed, err := loadMetadataSeed(defaultSetupBundlePath("metadata.yaml"))
	require.NoError(t, err)

	var business []string
	for _, space := range seed.Spaces {
		business = append(business, space.SpaceID)
	}
	slices.Sort(business)
	require.Equal(t, []string{"crypto", "stockcn", "stockhk", "stockus"}, business)

	byID := make(map[string]seedSpace, len(seed.Spaces))
	for _, space := range seed.Spaces {
		byID[space.SpaceID] = space
	}
	require.Equal(t, "CN", byID["stockcn"].Market)
	require.Equal(t, "Asia/Shanghai", byID["stockcn"].Timezone)
	require.Equal(t, "crypto", byID["crypto"].Market)
	require.Equal(t, "UTC", byID["crypto"].Timezone)

	tagsByID := make(map[string]seedTag, len(seed.Tags))
	for _, tag := range seed.Tags {
		tagsByID[tag.SpaceID+"/"+tag.TagID] = tag
	}
	shSz, ok := tagsByID["stockcn/cn_a_sh_sz"]
	require.True(t, ok, "种子缺少内置标签 stockcn/cn_a_sh_sz")
	require.Equal(t, "auto", shSz.Mode)
	require.True(t, shSz.Builtin)
	require.Equal(t, "equity", shSz.Attributes["market_type"])
	require.Equal(t, "eastmoney", shSz.Attributes["sync.source"])
	require.Equal(t, "sina", shSz.Attributes["sync.fallback_source"])
	require.Equal(t, "sh_main,sz_main,chinext,star", shSz.Attributes["sync.boards"])
	require.Equal(t, "Asia/Shanghai", shSz.Attributes["sync.timezone"])
	require.NotEmpty(t, shSz.Attributes["sync.cron"])
}

// 种子不声明数据集：行情结果由采集任务派生，因子结果由因子任务派生。
func TestDefaultSetupBundleDeclaresNoDatasets(t *testing.T) {
	seed, err := loadMetadataSeed(defaultSetupBundlePath("metadata.yaml"))
	require.NoError(t, err)
	_, err = buildMetadataImportCalls(seed)
	require.NoError(t, err)
	require.Empty(t, seed.Datasets)
	require.Empty(t, seed.DatasetColumns)
}

func TestDefaultSetupBundleUsesOnlyFixedFiles(t *testing.T) {
	for _, name := range []string{
		"metadata.yaml",
		"collection-tasks.yaml",
		"factor-tasks.yaml",
		"strategy-examples.yaml",
	} {
		_, err := os.Stat(defaultSetupBundlePath(name))
		require.NoError(t, err, name)
	}
	examples, err := loadStrategyExamples(defaultSetupBundlePath("strategy-examples.yaml"))
	require.NoError(t, err)
	require.Len(t, examples.Observation, 1)
	require.Len(t, examples.Paper, 4)
	require.Len(t, examples.Definitions["crypto"], 2)
	for _, example := range examples.Definitions["crypto"] {
		_, err := os.Stat(filepath.Join(repoRoot(t), filepath.FromSlash(example.DSL)))
		require.NoError(t, err, example.DSL)
	}
	for _, example := range examples.Observation {
		_, err := os.Stat(filepath.Join(repoRoot(t), filepath.FromSlash(example.DSL)))
		require.NoError(t, err, example.DSL)
	}
	for _, paper := range examples.Paper {
		_, err := os.Stat(filepath.Join(repoRoot(t), filepath.FromSlash(paper.DSL)))
		require.NoError(t, err, paper.DSL)
	}
	for _, path := range []string{
		"metadata-quant-initial.seed.yaml",
		"metadata-monitor-host.seed.yaml",
		"metadata-monitor-metrics.seed.yaml",
		"platform-local.seed.yaml",
	} {
		_, err := os.Stat(filepath.Join("..", "..", "..", "..", "examples", path))
		require.ErrorIs(t, err, os.ErrNotExist, path)
	}
}
