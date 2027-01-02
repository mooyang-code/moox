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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/mooyang-code/moox/modules/cli/internal/snapshotexport"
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

func TestSnapshotEncryptCLIGuardsAndVerifyEncryptedDir(t *testing.T) {
	// 1. --final-encrypt 单独使用（无 --final-from）必须在预检阶段被拒绝。
	cmd1 := newSnapshotExportCommand()
	cmd1.SetArgs([]string{
		"--space-id", "crypto",
		"--archive-dir", t.TempDir(),
		"--output", filepath.Join(t.TempDir(), "out"),
		"--final-encrypt",
	})
	require.ErrorContains(t, cmd1.Execute(), "--final-encrypt 仅支持配合")

	// 2. --final-encrypt 在非交互终端（单元测试标准输入非 TTY）下必须拒绝执行，不接受命令行参数或环境变量口令。
	cmd2 := newSnapshotExportCommand()
	cmd2.SetArgs([]string{
		"--space-id", "crypto",
		"--archive-dir", t.TempDir(),
		"--final-from", "2025-01-02T00:00:00Z",
		"--research-dir", filepath.Join(t.TempDir(), "res"),
		"--final-dir", filepath.Join(t.TempDir(), "final"),
		"--final-encrypt",
	})
	require.ErrorContains(t, cmd2.Execute(), "仅支持在交互式终端输入")
	// 确认不提供任何 --passphrase / --final-passphrase 命令行参数。
	require.Nil(t, cmd2.Flags().Lookup("passphrase"))
	require.Nil(t, cmd2.Flags().Lookup("final-passphrase"))

	// 3. snapshot verify 命令可直接免口令校验加密终审目录，返回 encrypted=true 与随机 envelope_id（不泄露 final_id）。
	archRoot := t.TempDir()
	dsDir := filepath.Join(archRoot, "crypto", "bars", "swap_1h")
	require.NoError(t, os.MkdirAll(filepath.Join(dsDir, "2025"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "swap_1h",
		"frequency": "1h",
		"columns": [{"name": "close", "type": "double"}]
	}`), 0o644))
	csvText := "data_time,subject_id,series_tag,close\n" +
		"2025-01-01T23:00:00Z,BTC-USDT,swap,50000\n" +
		"2025-01-02T00:00:00Z,BTC-USDT,swap,50100\n"
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "2025", "202501.csv"), []byte(csvText), 0o644))

	finalFrom := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	resDir := filepath.Join(t.TempDir(), "res")
	finalDir := filepath.Join(t.TempDir(), "final")
	_, err := snapshotexport.Export(context.Background(), snapshotexport.Options{
		SpaceID:         "crypto",
		ArchiveDir:      archRoot,
		FinalFrom:       &finalFrom,
		ResearchDir:     resDir,
		FinalDir:        finalDir,
		FinalEncrypt:    true,
		FinalPassphrase: []byte("cli-verify-pass"),
	})
	require.NoError(t, err)

	vCmd := newSnapshotVerifyCommand()
	var stdout bytes.Buffer
	vCmd.SetOut(&stdout)
	vCmd.SetArgs([]string{"--dir", finalDir})
	require.NoError(t, vCmd.Execute())
	var vRes snapshot.VerifyResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &vRes))
	require.True(t, vRes.Final)
	require.True(t, vRes.Encrypted)
	require.NotEmpty(t, vRes.EnvelopeID)
	require.Empty(t, vRes.FinalID, "免口令外层校验不得泄露确定性 final_id")

	// 4. 远端模式缺少 --dataset 必须在提示输入口令前就失败。
	cmdNoDS := newSnapshotExportCommand()
	cmdNoDS.SetArgs([]string{
		"--space-id", "crypto",
		"--final-from", "2025-01-02T00:00:00Z",
		"--research-dir", filepath.Join(t.TempDir(), "res_nods"),
		"--final-dir", filepath.Join(t.TempDir(), "final_nods"),
		"--final-encrypt",
	})
	require.ErrorContains(t, cmdNoDS.Execute(), "远端归档模式必须通过 --dataset")

	// 5. snapshot decrypt 命令拒绝非加密目录与非交互终端，且不提供口令命令行参数。
	uCmd1 := newSnapshotDecryptCommand()
	require.Nil(t, uCmd1.Flags().Lookup("passphrase"))
	require.Nil(t, uCmd1.Flags().Lookup("final-passphrase"))
	uCmd1.SetArgs([]string{"--dir", resDir, "--output", filepath.Join(t.TempDir(), "decrypt_bad")})
	require.ErrorContains(t, uCmd1.Execute(), "不是加密终审快照目录")

	uCmd2 := newSnapshotDecryptCommand()
	uCmd2.SetArgs([]string{"--dir", finalDir, "--output", filepath.Join(t.TempDir(), "decrypt_tty")})
	require.ErrorContains(t, uCmd2.Execute(), "仅支持在交互式终端输入")
}

// TestRemoteArchiveDownloadEncryptedZeroPlaintext 回归 B1：远端 --final-encrypt 下载分区时，
// 临时下载目录仅落盘 AES-256-GCM 密文（.enc）且仍能流式解密完整导出加密终审快照。
func TestRemoteArchiveDownloadEncryptedZeroPlaintext(t *testing.T) {
	origOpen := openCommandGateway
	origHost := archiveImportWorkerHost
	origDial := dialArchiveDataPort
	t.Cleanup(func() {
		openCommandGateway = origOpen
		archiveImportWorkerHost = origHost
		dialArchiveDataPort = origDial
	})

	csvPlain := "data_time,subject_id,series_tag,close\n" +
		"2025-01-01T23:00:00Z,BTC-USDT,swap,50000\n" +
		"2025-01-02T00:00:00Z,SECRET-REMOTE-FINAL,swap,99999\n"
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err := gzw.Write([]byte(csvPlain))
	require.NoError(t, err)
	require.NoError(t, gzw.Close())
	gzBytes := gzBuf.Bytes()
	partSum := sha256.Sum256(gzBytes)
	partSHA := hex.EncodeToString(partSum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(archiveSHA256Header, partSHA)
		_, _ = w.Write(gzBytes)
	}))
	t.Cleanup(srv.Close)

	gw := &fakeSnapshotGateway{
		space: &storagepb.Space{SpaceId: "crypto", Market: "crypto"},
		tasks: []*archivepb.ArchiveTask{{SpaceId: "crypto", DatasetId: "swap_1h", Frequency: "1h"}},
		partitions: []*archivepb.ArchivePartition{{
			SpaceId: "crypto", DatasetId: "swap_1h", PartitionKey: "2025-01",
			RangeStart: "2025-01-01T00:00:00Z", RangeEnd: "2025-02-01T00:00:00Z",
			FilePath: "crypto/bars/swap_1h/2025/202501.csv.gz", FileSha256: partSHA,
		}},
		tags:    []*storagepb.Tag{{SpaceId: "crypto", TagId: "binance_swap", Mode: "auto"}},
		dataset: &storagepb.Dataset{SpaceId: "crypto", DatasetId: "swap_1h", Frequency: "1h", SubjectTags: []string{"binance_swap"}},
		columns: []*storagepb.DatasetColumn{{ColumnName: "close", ValueType: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"}},
	}
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gw, nil }
	archiveImportWorkerHost = func(string) (string, error) { return "archive-1", nil }
	dialArchiveDataPort = func(ctx context.Context, _ commandGateway, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}

	remoteKey, err := snapshot.NewRandomKey()
	require.NoError(t, err)
	defer snapshot.ZeroBytes(remoteKey)

	tmpDir := t.TempDir()
	sources, remoteMeta, unrec, err := fetchRemoteArchiveSources(
		context.Background(), "", "", "crypto", []string{"swap_1h"}, nil, nil, tmpDir, "", remoteKey, nil,
	)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Len(t, sources[0].Files, 1)
	require.True(t, strings.HasSuffix(sources[0].Files[0], ".csv.gz.enc"))

	// 核实磁盘上的下载文件为密文，既不是 gzip 魔数也不含任何明文标的。
	onDisk, err := os.ReadFile(sources[0].Files[0])
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(onDisk, []byte("MOOXENC1")), "远端临时下载分区必须加密落盘")
	require.NotContains(t, string(onDisk), "SECRET-REMOTE-FINAL")

	// 将加密临时源直接送入 snapshotexport.Export，验证端到端加密终审与还原一致。
	finalFrom := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	pass := []byte("remote-final-pass-1234")
	resDir := filepath.Join(t.TempDir(), "res")
	finalDir := filepath.Join(t.TempDir(), "final")
	res, err := snapshotexport.Export(context.Background(), snapshotexport.Options{
		SpaceID:         "crypto",
		ExplicitSources: sources,
		Metadata:        remoteMeta,
		Unrecoverable:   unrec,
		FinalFrom:       &finalFrom,
		ResearchDir:     resDir,
		FinalDir:        finalDir,
		FinalEncrypt:    true,
		FinalPassphrase: pass,
	})
	require.NoError(t, err)
	require.True(t, res.Final.Encrypted)
	mRes, err := snapshot.ReadManifest(resDir)
	require.NoError(t, err)
	require.Len(t, mRes.Datasets, 1)
	require.Equal(t, int64(1), mRes.Datasets[0].Rows)

	decryptedDir := filepath.Join(t.TempDir(), "decrypted")
	vDec, err := snapshot.DecryptFinalDir(finalDir, pass, decryptedDir)
	require.NoError(t, err)
	require.Equal(t, res.Final.FinalID, vDec.FinalID)
	require.Equal(t, res.Final.TotalRows, vDec.TotalRows)
	mDecrypted, err := snapshot.ReadManifest(decryptedDir)
	require.NoError(t, err)
	require.Len(t, mDecrypted.Datasets, 1)
	require.Equal(t, int64(1), mDecrypted.Datasets[0].Rows)
}
