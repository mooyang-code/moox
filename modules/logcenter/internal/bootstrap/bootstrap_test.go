package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/ingest"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/stretchr/testify/require"
)

func TestLoadConfigTemplate(t *testing.T) {
	cfg, err := LoadConfig("../../config/app.yaml")
	require.NoError(t, err)
	require.Equal(t, Config{
		DataDir:              "./data/logcenter",
		RetentionDays:        7,
		MaxDiskBytes:         2 << 30,
		FlushInterval:        time.Second,
		QueryTimeout:         30 * time.Second,
		QueryMemoryBytes:     64 << 20,
		MaxConcurrentQueries: 4,
	}, cfg)
}

func TestLoadConfigRejects(t *testing.T) {
	raw, err := os.ReadFile("../../config/app.yaml")
	require.NoError(t, err)
	template := string(raw)
	for name, text := range map[string]string{
		"未知字段":    template + "unknown: 1\n",
		"缺项":      strings.Replace(template, "max_concurrent_queries: 4\n", "", 1),
		"落盘间隔太长":  strings.Replace(template, "flush_interval: 1s", "flush_interval: 10s", 1),
		"两个文档":    template + "---\ndata_dir: x\n",
		"保留天数为 0": strings.Replace(template, "retention_days: 7", "retention_days: 0", 1),
		"查询时限为负":  strings.Replace(template, "query_timeout: 30s", "query_timeout: -1", 1),
	} {
		path := filepath.Join(t.TempDir(), "app.yaml")
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
		_, err := LoadConfig(path)
		require.Error(t, err, name)
	}
}

// 数据格式不符时拒绝启动，而且不动已有数据（打开存储会清 tmp/）。
func TestOpenRejectsIncompatibleFormat(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{DataDir: dir, RetentionDays: 7, MaxDiskBytes: 1 << 30, FlushInterval: time.Second,
		QueryTimeout: time.Second, QueryMemoryBytes: 1 << 20, MaxConcurrentQueries: 1}
	app, err := Open(cfg)
	require.NoError(t, err)
	require.NoError(t, app.Close())
	rec, err := dataformat.ReadFile(filepath.Join(dir, dataformat.FileName))
	require.NoError(t, err)
	require.Equal(t, "logcenter", rec.Component)

	// 换成另一个版本的格式记录，并放一个已有的分区与 tmp/ 里的残留。
	old, err := dataformat.Build("logcenter", map[string]string{dataformat.PartLogCenterStorage: "0"})
	require.NoError(t, err)
	require.NoError(t, dataformat.WriteDir(dir, old))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "partitions", "20261204", "parts"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tmp", "leftover"), 0o755))
	_, err = Open(cfg)
	require.ErrorIs(t, err, dataformat.ErrIncompatibleFormat)
	_, err = os.Stat(filepath.Join(dir, "tmp", "leftover"))
	require.NoError(t, err, "格式不符时不能先动数据目录")
}

// 本地写入的错误按设计 5.3 分类：正在停止、等落盘超时重发；批次不合法、盘满拒收丢掉这一批。
func TestClassifySelfSubmit(t *testing.T) {
	require.NoError(t, classifySelfSubmit(nil))
	for _, err := range []error{ingest.ErrClosed, context.DeadlineExceeded, context.Canceled} {
		require.True(t, logsink.IsTemporary(classifySelfSubmit(err)), "%v 应重发", err)
	}
	for _, err := range []error{fmt.Errorf("%w：batch_seq 从 1 起", ingest.ErrInvalid), storage.ErrRejected} {
		got := classifySelfSubmit(err)
		require.ErrorIs(t, got, err)
		require.False(t, logsink.IsTemporary(got), "%v 应丢掉这一批", err)
	}
}

// logsink 写出前去掉的内置列名与写入校验的一致：两边任何一边多一个，都会有整行被丢掉或字段被白白去掉。
func TestReservedFieldKeysMatchIngest(t *testing.T) {
	columns := []string{storage.ColTime, storage.ColStreamName, storage.ColSeq, storage.ColMsg, storage.ColLevel,
		storage.ColCaller, storage.ColEvent, storage.ColBoot, storage.ColTraceID, "component", "host"}
	require.ElementsMatch(t, columns, logsink.ReservedFieldKeys)
	for _, key := range logsink.ReservedFieldKeys {
		require.True(t, ingest.ReservedKey(key), key)
	}
	require.False(t, ingest.ReservedKey("symbol"))
}

func TestSelfIdentity(t *testing.T) {
	t.Setenv("MOOX_SERVICE_NAME", "logcenter")
	t.Setenv("MOOX_NODE_ID", "control")
	require.Equal(t, logsink.Identity{Component: "logcenter", Host: "control"}, selfIdentity())
	t.Setenv("MOOX_SERVICE_NAME", "")
	t.Setenv("MOOX_NODE_ID", "")
	identity := selfIdentity()
	require.Equal(t, Component, identity.Component)
	require.NotEmpty(t, identity.Host)
}
