package command

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/snapshot"
)

type fakeSnapshotGateway struct {
	archiveImportGateway
	space      *storagepb.Space
	tasks      []*archivepb.ArchiveTask
	partitions []*archivepb.ArchivePartition
	dataset    *storagepb.Dataset
	columns    []*storagepb.DatasetColumn
	tags       []*storagepb.Tag
	subjects   []*storagepb.Subject
	members    []*storagepb.TagMember
}

func (g *fakeSnapshotGateway) Close() error { return nil }
func (g *fakeSnapshotGateway) Invoke(_ context.Context, service, method string, req, rsp any) error {
	ok := func() *commonpb.RetInfo { return &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS} }
	var out proto.Message
	switch service + "." + method {
	case archiveMgrService + ".ListArchiveTasks":
		out = &archivepb.ListArchiveTasksRsp{RetInfo: ok(), Tasks: g.tasks, PageResult: &commonpb.PageResult{}}
	case archiveMgrService + ".ListArchivePartitions":
		out = &archivepb.ListArchivePartitionsRsp{RetInfo: ok(), Partitions: g.partitions, PageResult: &commonpb.PageResult{}}
	case metadataSvc + ".GetSpace":
		sp := g.space
		if sp == nil {
			sp = &storagepb.Space{SpaceId: "crypto", Market: "crypto"}
		}
		out = &storagepb.GetSpaceRsp{RetInfo: ok(), Space: sp}
	case metadataSvc + ".ListTags":
		out = &storagepb.ListTagsRsp{RetInfo: ok(), Tags: g.tags, PageResult: &commonpb.PageResult{}}
	case metadataSvc + ".ListSubjects":
		out = &storagepb.ListSubjectsRsp{RetInfo: ok(), Subjects: g.subjects, PageResult: &commonpb.PageResult{}}
	case metadataSvc + ".ListTagMembers":
		out = &storagepb.ListTagMembersRsp{RetInfo: ok(), Members: g.members, PageResult: &commonpb.PageResult{}}
	case metadataSvc + ".GetDataset":
		out = &storagepb.GetDatasetRsp{RetInfo: ok(), Dataset: g.dataset}
	case metadataSvc + ".ListDatasetColumns":
		out = &storagepb.ListDatasetColumnsRsp{RetInfo: ok(), Columns: g.columns, PageResult: &commonpb.PageResult{}}
	default:
		return os.ErrNotExist
	}
	raw, err := proto.Marshal(out)
	if err != nil {
		return err
	}
	return proto.Unmarshal(raw, rsp.(proto.Message))
}

func TestSnapshotCommandLocalExportAndVerify(t *testing.T) {
	tmp := t.TempDir()
	dsDir := filepath.Join(tmp, "archive", "crypto", "collect", "swap-1h")
	require.NoError(t, os.MkdirAll(filepath.Join(dsDir, "2025"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_swap_1h",
		"frequency": "1h",
		"dataset": {"alignment": "epoch_utc", "subject_tags": ["binance_swap"], "attributes": {"market_type": "swap"}},
		"columns": [
			{"name": "data_time", "type": "timestamp"},
			{"name": "subject_id", "type": "string"},
			{"name": "series_tag", "type": "string"},
			{"name": "close", "type": "double"},
			{"name": "volume", "type": "double"}
		]
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "2025", "20250101.csv"), []byte(
		"data_time,subject_id,series_tag,close,volume\n"+
			"2025-01-01T00:00:00Z,BTC-USDT,swap,100.0,10.0\n"+
			"2025-01-01T01:00:00Z,BTC-USDT,swap,101.5,12.0\n",
	), 0o644))

	outDir := filepath.Join(tmp, "snap")
	cmd := newSnapshotExportCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"--space-id", "crypto",
		"--archive-dir", filepath.Join(tmp, "archive"),
		"--output", outDir,
		"--moox-tag", "v1.0.0",
		"--moox-commit", "abc123",
	})
	require.NoError(t, cmd.Execute())

	verifyCmd := newSnapshotVerifyCommand()
	var vout bytes.Buffer
	verifyCmd.SetOut(&vout)
	verifyCmd.SetArgs([]string{"--dir", outDir})
	require.NoError(t, verifyCmd.Execute())

	var verified snapshot.VerifyResult
	require.NoError(t, json.Unmarshal(vout.Bytes(), &verified))
	require.Equal(t, "crypto", verified.SpaceID)
	require.Equal(t, 4, verified.FilesVerified)
}

func TestSnapshotCommandRemoteArchiveExport(t *testing.T) {
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, err := gz.Write([]byte("data_time,subject_id,series_tag,close,volume\n2025-01-01T00:00:00Z,BTC-USDT,swap,100.0,15.0\n2025-01-01T01:00:00Z,BTC-USDT,swap,102.0,20.0\n"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	partBytes := gzBuf.Bytes()
	partSum := sha256.Sum256(partBytes)
	partSHA := hex.EncodeToString(partSum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/partition", r.URL.Path)
		require.Equal(t, "crypto", r.URL.Query().Get("space"))
		require.Equal(t, "kline_swap_1h", r.URL.Query().Get("dataset"))
		require.Equal(t, "2025-01-01", r.URL.Query().Get("partition"))
		w.Header().Set(archiveSHA256Header, partSHA)
		_, _ = w.Write(partBytes)
	}))
	defer srv.Close()

	gw := &fakeSnapshotGateway{
		tasks: []*archivepb.ArchiveTask{{
			SpaceId: "crypto", DatasetId: "kline_swap_1h", Frequency: "1h",
		}},
		partitions: []*archivepb.ArchivePartition{{
			SpaceId: "crypto", DatasetId: "kline_swap_1h", PartitionKey: "2025-01-01",
			RangeStart: "2025-01-01T00:00:00Z", RangeEnd: "2025-01-02T00:00:00Z",
			FilePath: "crypto/collect/swap-1h/2025/20250101.csv.gz", FileSha256: partSHA,
		}},
		tags: []*storagepb.Tag{{
			SpaceId: "crypto", TagId: "binance_swap", Mode: "auto", Attributes: map[string]string{"market_type": "swap"},
		}},
		subjects: []*storagepb.Subject{{
			SpaceId: "crypto", SubjectId: "BTC-USDT", Status: "active",
		}},
		members: []*storagepb.TagMember{{
			SpaceId: "crypto", TagId: "binance_swap", Status: "active", TradingStatus: "trading",
			Subject: &storagepb.Subject{SpaceId: "crypto", SubjectId: "BTC-USDT"},
		}},
		dataset: &storagepb.Dataset{
			SpaceId: "crypto", DatasetId: "kline_swap_1h", Frequency: "1h", Alignment: "epoch_utc",
			SubjectTags: []string{"binance_swap"},
		},
		columns: []*storagepb.DatasetColumn{
			{ColumnName: "close", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
			{ColumnName: "volume", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
		},
	}

	origOpen := openCommandGateway
	origHost := archiveImportWorkerHost
	origDial := dialArchiveDataPort
	t.Cleanup(func() {
		openCommandGateway = origOpen
		archiveImportWorkerHost = origHost
		dialArchiveDataPort = origDial
	})
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gw, nil }
	archiveImportWorkerHost = func(string) (string, error) { return "archive-1", nil }
	dialArchiveDataPort = func(ctx context.Context, _ commandGateway, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}

	outDir := filepath.Join(t.TempDir(), "remote_snap")
	cmd := newSnapshotExportCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{
		"--space-id", "crypto",
		"--dataset", "kline_swap_1h",
		"--output", outDir,
	})
	require.NoError(t, cmd.Execute())

	verified, err := snapshot.VerifyDir(outDir)
	require.NoError(t, err)
	require.Equal(t, 4, verified.FilesVerified)
	m, err := snapshot.ReadManifest(outDir)
	require.NoError(t, err)
	// 未提供标签历史时 fail-closed 标记 survivorship_bias=true。
	require.False(t, m.TagPITStatus["binance_swap"].PointInTimeComplete)
	require.True(t, m.TagPITStatus["binance_swap"].SurvivorshipBias)
	require.Equal(t, "no_tag_history", m.TagPITStatus["binance_swap"].Reason)
}

func TestSnapshotCommandRemoteValidationStockNormalizationAndRetry(t *testing.T) {
	// 1. 目标目录非空或 --dataset 重复时，必须在连接远端网关之前直接报错。
	origOpen := openCommandGateway
	origHost := archiveImportWorkerHost
	origDial := dialArchiveDataPort
	t.Cleanup(func() {
		openCommandGateway = origOpen
		archiveImportWorkerHost = origHost
		dialArchiveDataPort = origDial
	})
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		t.Fatal("参数/目标目录校验失败时不应尝试建立远端网关连接")
		return nil, nil
	}

	nonEmptyDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(nonEmptyDir, "occupied.txt"), []byte("x"), 0o644))
	cmd1 := newSnapshotExportCommand()
	cmd1.SetArgs([]string{"--space-id", "crypto", "--dataset", "kline_1h", "--output", nonEmptyDir})
	require.ErrorContains(t, cmd1.Execute(), "非空")

	cmd2 := newSnapshotExportCommand()
	cmd2.SetArgs([]string{"--space-id", "crypto", "--dataset", "kline_1h,kline_1h", "--output", filepath.Join(t.TempDir(), "out")})
	require.ErrorContains(t, cmd2.Execute(), "重复的数据集")

	// 2. 远端股票空间（market="cn"，dataset 未填 alignment）应自动归一为 market_type="equity"、alignment="session"，
	//    对未导出分区输出告警，并对偶发 503 下载自动重试成功。
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, err := gz.Write([]byte("data_time,subject_id,series_tag,close,disabled_col\n2025-01-02T00:00:00Z,600519.XSHG,cn,1500.0,999\n2025-01-03T00:00:00Z,600519.XSHG,cn,1510.0,999\n"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	partBytes := gzBuf.Bytes()
	partSum := sha256.Sum256(partBytes)
	partSHA := hex.EncodeToString(partSum[:])

	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("temporary"))
			return
		}
		w.Header().Set(archiveSHA256Header, partSHA)
		_, _ = w.Write(partBytes)
	}))
	defer srv.Close()

	gw := &fakeSnapshotGateway{
		space: &storagepb.Space{SpaceId: "stockcn", Market: "cn"},
		tasks: []*archivepb.ArchiveTask{{SpaceId: "stockcn", DatasetId: "kline_cn_1d", Frequency: "1d"}},
		partitions: []*archivepb.ArchivePartition{
			{
				SpaceId: "stockcn", DatasetId: "kline_cn_1d", PartitionKey: "2025-01",
				RangeStart: "2025-01-01T00:00:00Z", RangeEnd: "2025-02-01T00:00:00Z",
				FilePath: "stockcn/collect/cn-1d/2025/202501.csv.gz", FileSha256: partSHA,
			},
			{
				SpaceId: "stockcn", DatasetId: "kline_cn_1d", PartitionKey: "2025-02",
				RangeStart: "2025-02-01T00:00:00Z", RangeEnd: "2025-03-01T00:00:00Z",
				FilePath: "", // 尚未导出，应告警提示
			},
		},
		tags: []*storagepb.Tag{{SpaceId: "stockcn", TagId: "cn_hs300", Mode: "auto"}},
		dataset: &storagepb.Dataset{
			SpaceId: "stockcn", DatasetId: "kline_cn_1d", Frequency: "1d",
			SubjectTags: []string{"cn_hs300"},
		},
		columns: []*storagepb.DatasetColumn{
			{ColumnName: "close", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
			{ColumnName: "disabled_col", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "disabled"},
		},
	}
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gw, nil }
	archiveImportWorkerHost = func(string) (string, error) { return "archive-1", nil }
	dialArchiveDataPort = func(ctx context.Context, _ commandGateway, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}

	outDir := filepath.Join(t.TempDir(), "stockcn_snap")
	cmd3 := newSnapshotExportCommand()
	var stdout, stderr bytes.Buffer
	cmd3.SetOut(&stdout)
	cmd3.SetErr(&stderr)
	cmd3.SetArgs([]string{
		"--space-id", "stockcn",
		"--dataset", "kline_cn_1d",
		"--output", outDir,
	})
	require.NoError(t, cmd3.Execute())
	require.Equal(t, 2, attempts, "偶发 503 应触发重试并成功")
	require.Contains(t, stderr.String(), "尚未导出的分区")
	require.Contains(t, stderr.String(), "2025-02")

	m, err := snapshot.ReadManifest(outDir)
	require.NoError(t, err)
	require.Len(t, m.Datasets, 1)
	require.Equal(t, "equity", m.Datasets[0].MarketType)
	require.Equal(t, "session", m.Datasets[0].Alignment)
	require.Len(t, m.Datasets[0].Columns, 1, "已停用列 disabled_col 不应被导出")
	require.Equal(t, "close", m.Datasets[0].Columns[0].Name)
	require.True(t, m.GapsSummary.Datasets[0].GapCheckSkipped)

	// 3. 恶意分区键必须被拒绝。
	gw.partitions = []*archivepb.ArchivePartition{{
		SpaceId: "stockcn", DatasetId: "kline_cn_1d", PartitionKey: "../evil",
		RangeStart: "2025-01-01T00:00:00Z", RangeEnd: "2025-02-01T00:00:00Z",
		FilePath: "bad.csv.gz", FileSha256: partSHA,
	}}
	cmd4 := newSnapshotExportCommand()
	cmd4.SetArgs([]string{"--space-id", "stockcn", "--dataset", "kline_cn_1d", "--output", filepath.Join(t.TempDir(), "bad")})
	require.ErrorContains(t, cmd4.Execute(), "远端分区键非法")
}
