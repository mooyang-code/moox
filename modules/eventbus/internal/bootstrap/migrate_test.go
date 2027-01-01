package bootstrap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/events"
)

func TestMigrateFormatAdditiveEventsAndRejectsTopologyChange(t *testing.T) {
	dataDir := t.TempDir()
	storeDir := filepath.Join(dataDir, "jetstream")
	require.NoError(t, os.MkdirAll(storeDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(storeDir, "stream.dat"), []byte("dummy"), 0o644))

	// 构造旧版本 data-format：流拓扑一致，仅 events 摘要不同（模拟新增向后兼容字段 pair_id）。
	oldRec, err := dataformat.Build("eventbus", map[string]string{
		dataformat.PartEvents:           "sha256:old-events-digest",
		dataformat.PartEventBusTopology: events.TopologyFormatDigest(),
	})
	require.NoError(t, err)
	require.NoError(t, dataformat.WriteDir(dataDir, oldRec))

	// 1. Dry-run 不改写 data-format
	dry, err := MigrateFormat(storeDir, true)
	require.NoError(t, err)
	require.False(t, dry.AlreadyUpToDate)
	require.True(t, dry.TopologyMatched)
	gotAfterDry, err := dataformat.ReadFile(filepath.Join(dataDir, dataformat.FileName))
	require.NoError(t, err)
	require.Equal(t, oldRec.Format, gotAfterDry.Format)

	// 2. 正式执行刷新 data-format，随后 recordEventBusFormat 校验通过
	applied, err := MigrateFormat(storeDir, false)
	require.NoError(t, err)
	require.False(t, applied.AlreadyUpToDate)
	require.NoError(t, recordEventBusFormat(storeDir, true))

	// 3. 重复执行幂等
	idem, err := MigrateFormat(storeDir, false)
	require.NoError(t, err)
	require.True(t, idem.AlreadyUpToDate)

	// 4. 拓扑摘要不同必须拒绝迁移
	badTopoRec, err := dataformat.Build("eventbus", map[string]string{
		dataformat.PartEvents:           "sha256:old-events-digest",
		dataformat.PartEventBusTopology: "sha256:changed-topology",
	})
	require.NoError(t, err)
	require.NoError(t, dataformat.WriteDir(dataDir, badTopoRec))
	_, err = MigrateFormat(storeDir, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "流拓扑已变化")
}
