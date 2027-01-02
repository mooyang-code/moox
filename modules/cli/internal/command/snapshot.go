package command

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/mooyang-code/moox/modules/cli/internal/snapshotexport"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/buildinfo"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/snapshot"
)

var snapshotCmd = &cobra.Command{
	Use:     "snapshot",
	Aliases: []string{"快照"},
	Short:   "研究快照：不可变多频率 Parquet 快照导出与完整性校验",
	Long: "离线研究快照工具（纯 Go Parquet，无 DuckDB/CGO 依赖）：\n" +
		"  - snapshot export：从本地归档目录或远端归档分区流式转写为不可变多频率 Parquet 快照，支持 --final-from 物理切分与 --final-encrypt 加密终审；\n" +
		"  - snapshot verify：逐文件校验 manifest.json、SHA-256 与 Parquet 行数（支持加密终审目录免口令或 --decrypt-verify 核验）；\n" +
		"  - snapshot decrypt：在交互式终端输入口令，流式解密加密终审目录并完成明文快照自检。",
	Run: func(cmd *cobra.Command, _ []string) {
		_ = cmd.Help()
	},
}

func init() {
	rootCmd.AddCommand(snapshotCmd)
	snapshotCmd.AddCommand(
		newSnapshotExportCommand(),
		newSnapshotVerifyCommand(),
		newSnapshotDecryptCommand(),
	)
}

func newSnapshotExportCommand() *cobra.Command {
	var (
		file, hostFlag                      string
		spaceID                             string
		archiveDir                          string
		datasetDirs                         []string
		datasets                            []string
		metadataDB                          string
		tagHistoryPath                      string
		taskBindingsPath                    string
		lotSizesFile                        string
		fromRaw, toRaw                      string
		outputDir                           string
		finalFromRaw, researchDir, finalDir string
		finalEncrypt                        bool
		mooxTag, mooxCommit                 string
	)
	cmd := &cobra.Command{
		Use:   "export",
		Short: "将本地归档或远端归档分区流式导出为不可变多频率 Parquet 研究快照（支持 --final-from 物理终审切分）",
		Long: "以纯 Go 确定性写入（固定排序、固定行组与 Zstd 级别）生成研究快照目录（manifest.json、bars_<dataset>_<bar>.parquet、universe.parquet、tradable.parquet、tags_pit.parquet）。\n" +
			"数据来源二选一：\n" +
			"  1) 本地归档模式：指定 --archive-dir 或 --dataset-dir <dataset_id>=<目录>，无需连网；\n" +
			"  2) 远端归档模式：不传本地归档路径，经 --file（moox.toml）调用 ArchiveMgr 与 archive-worker 批量下载已校验分区。\n" +
			"元数据补齐：--metadata-db 以只读模式打开 storage_metadata.db，--tag-history 读取 export-tag-history JSONL；远端模式还会通过 Storage Metadata 接口补齐数据集与标的信息。\n" +
			"物理终审切分：指定 --final-from <RFC3339> --research-dir <dirA> --final-dir <dirB> 时，研究目录严格截断至 < final-from（要求终审起点与全部数据集周期边界对齐——若同空间下存在相位不兼容的周期如 1d 与 1h@15m 请通过 --dataset 分开导出；排除终审后新建标签、终审后独立分区新增列（跨终审边界共享同一表头的月/年分区除外）与终审后上市/纳入标的，delisted_at >= final-from 置空），终审目录收紧至 0700 权限并写入由 (space_id, final_from) 唯一确定的 final_id。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spaceID = strings.TrimSpace(spaceID)
			if spaceID == "" {
				return errors.New("--space-id 必填")
			}
			dsList, err := dedupeDatasetIDs(splitCSVFlags(datasets))
			if err != nil {
				return err
			}
			dsDirMap, err := parseDatasetDirFlags(datasetDirs)
			if err != nil {
				return err
			}
			fromTime, err := parseOptionalSnapshotTime("--from", fromRaw)
			if err != nil {
				return err
			}
			toTime, err := parseOptionalSnapshotTime("--to", toRaw)
			if err != nil {
				return err
			}
			finalFromTime, err := parseOptionalSnapshotTime("--final-from", finalFromRaw)
			if err != nil {
				return err
			}

			var bindings []snapshot.TaskBinding
			if strings.TrimSpace(taskBindingsPath) != "" {
				bindings, err = loadTaskBindingsJSON(taskBindingsPath)
				if err != nil {
					return err
				}
			}

			tag := strings.TrimSpace(mooxTag)
			if tag == "" {
				tag = buildinfo.Current()
			}
			commit := strings.TrimSpace(mooxCommit)
			if commit == "" {
				commit = strings.TrimSpace(GitCommit)
			}
			if commit == "" {
				commit = "dev"
			}

			warnFn := func(msg string) {
				fmt.Fprintln(cmd.ErrOrStderr(), msg)
			}
			opts := snapshotexport.Options{
				SpaceID:        spaceID,
				MooXTag:        tag,
				MooXCommitSHA:  commit,
				ArchiveDir:     strings.TrimSpace(archiveDir),
				DatasetDirs:    dsDirMap,
				DatasetIDs:     dsList,
				MetadataDB:     strings.TrimSpace(metadataDB),
				TagHistoryPath: strings.TrimSpace(tagHistoryPath),
				TaskBindings:   bindings,
				LotSizesFile:   strings.TrimSpace(lotSizesFile),
				From:           fromTime,
				To:             toTime,
				OutputDir:      strings.TrimSpace(outputDir),
				FinalFrom:      finalFromTime,
				ResearchDir:    strings.TrimSpace(researchDir),
				FinalDir:       strings.TrimSpace(finalDir),
				FinalEncrypt:   finalEncrypt,
				Warn:           warnFn,
			}

			// 先做无需口令的基础参数预检（含 --final-encrypt 与 --final-from 组合检查以及远端模式 --dataset 必填检查）。
			if finalEncrypt {
				opts.FinalPassphrase = []byte("placeholder-for-precheck")
			}
			if err := snapshotexport.ValidateOptions(opts); err != nil {
				opts.FinalPassphrase = nil
				return err
			}
			remoteMode := opts.ArchiveDir == "" && len(opts.DatasetDirs) == 0
			if remoteMode && len(dsList) == 0 {
				opts.FinalPassphrase = nil
				return errors.New("远端归档模式必须通过 --dataset 指定至少一个数据集 ID（或通过 --archive-dir / --dataset-dir 指定本地归档目录）")
			}
			if finalEncrypt {
				pass, err := readInteractiveFinalPassphrase(cmd.ErrOrStderr(), true)
				if err != nil {
					opts.FinalPassphrase = nil
					return err
				}
				defer snapshot.ZeroBytes(pass)
				opts.FinalPassphrase = pass
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			// 未传本地归档目录时走远端 ArchiveMgr + archive-worker 批量拉取模式。
			if remoteMode {
				tmpDir, err := os.MkdirTemp("", "moox-snapshot-remote-*")
				if err != nil {
					return fmt.Errorf("创建远端分区下载临时目录失败：%w", err)
				}
				defer os.RemoveAll(tmpDir)
				if err := os.Chmod(tmpDir, 0o700); err != nil {
					return fmt.Errorf("设置远端临时目录权限失败：%w", err)
				}

				var remoteEncKey []byte
				if finalEncrypt {
					// 远端 --final-encrypt 模式下，下载分区使用随机会话密钥流式加密落盘，避免任何终审段明文进入 /tmp。
					remoteEncKey, err = snapshot.NewRandomKey()
					if err != nil {
						return err
					}
					defer snapshot.ZeroBytes(remoteEncKey)
				}

				sources, remoteMeta, unrec, err := fetchRemoteArchiveSources(
					ctx, file, hostFlag, spaceID, dsList, fromTime, toTime, tmpDir, opts.MetadataDB, remoteEncKey, warnFn,
				)
				if err != nil {
					return err
				}
				opts.ExplicitSources = sources
				opts.Metadata = remoteMeta
				opts.Unrecoverable = unrec
			}

			res, err := snapshotexport.Export(ctx, opts)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}

	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件（仅远端归档模式使用）")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 archive-worker 主机 ID（仅远端归档模式使用）")
	cmd.Flags().StringVar(&spaceID, "space-id", "", "空间 ID（必填）")
	cmd.Flags().StringVar(&archiveDir, "archive-dir", "", "本地归档根目录或单数据集目录（不连网）")
	cmd.Flags().StringArrayVar(&datasetDirs, "dataset-dir", nil, "显式指定数据集本地目录 <dataset_id>=<路径>（可重复）")
	cmd.Flags().StringArrayVar(&datasets, "dataset", nil, "要导出的数据集 ID（可重复或逗号分隔；远端模式必填，本地模式留空表示导出该空间全部数据集）")
	cmd.Flags().StringVar(&metadataDB, "metadata-db", "", "只读 Storage 元数据库路径（storage_metadata.db，补齐标的、列 fill 属性与标签历史）")
	cmd.Flags().StringVar(&tagHistoryPath, "tag-history", "", "标签历史 JSONL 文件路径（moox-cli storage export-tag-history 导出结果）")
	cmd.Flags().StringVar(&taskBindingsPath, "task-bindings", "", "可选因子任务绑定 JSON 文件路径")
	cmd.Flags().StringVar(&lotSizesFile, "lot-sizes-file", "", "可选标的每手股数文件（JSON 或 CSV：subject_id,lot_size[,as_of]，用于补充或覆写港股每手股数）")
	cmd.Flags().StringVar(&fromRaw, "from", "", "导出起点（含，RFC3339 或 UTC YYYY-MM-DD；留空取数据最早时刻）")
	cmd.Flags().StringVar(&toRaw, "to", "", "导出终点（不含，RFC3339 或 UTC YYYY-MM-DD；留空取数据最晚时刻后一周期）")
	cmd.Flags().StringVar(&outputDir, "output", "", "输出快照目录（普通模式，与 --final-from 互斥）")
	cmd.Flags().StringVar(&finalFromRaw, "final-from", "", "物理终审切分时刻（RFC3339 或 UTC YYYY-MM-DD，需同时指定 --research-dir 与 --final-dir）")
	cmd.Flags().StringVar(&researchDir, "research-dir", "", "研究段输出目录（严格 < final-from）")
	cmd.Flags().StringVar(&finalDir, "final-dir", "", "终审段输出目录（[final-from, to)，自动收紧至 0700 权限）")
	cmd.Flags().BoolVar(&finalEncrypt, "final-encrypt", false, "对终审目录启用纯 Go scrypt + AES-256-GCM 流式加密（口令仅通过终端交互输入；终审输出、外排及远端下载均零明文落盘，本地源归档不受影响）")
	cmd.Flags().StringVar(&mooxTag, "moox-tag", "", "写入 manifest.json 的 moox_tag（默认取二进制构建版本）")
	cmd.Flags().StringVar(&mooxCommit, "moox-commit", "", "写入 manifest.json 的 moox_commit_sha（默认取构建提交号）")
	_ = cmd.MarkFlagRequired("space-id")
	return cmd
}

func newSnapshotVerifyCommand() *cobra.Command {
	var (
		dir           string
		decryptVerify bool
	)
	cmd := &cobra.Command{
		Use:          "verify",
		Short:        "校验快照目录的 manifest.json、逐文件 SHA-256 与 Parquet 行数（纯本地只读，支持加密终审目录）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir = strings.TrimSpace(dir)
			if dir == "" {
				return errors.New("--dir 必填")
			}
			if decryptVerify {
				if !snapshot.IsEncryptedFinalDir(dir) {
					return errors.New("--decrypt-verify 仅适用于加密终审快照目录（未找到 final_envelope.json）")
				}
				pass, err := readInteractiveFinalPassphrase(cmd.ErrOrStderr(), false)
				if err != nil {
					return err
				}
				defer snapshot.ZeroBytes(pass)
				res, err := snapshot.VerifyEncryptedFinalDir(dir, pass)
				if err != nil {
					return err
				}
				return printJSON(cmd.OutOrStdout(), res)
			}
			res, err := snapshot.VerifyDir(dir)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "快照目录路径（必填）")
	cmd.Flags().BoolVar(&decryptVerify, "decrypt-verify", false, "对加密终审目录交互输入口令并在内存中解密核验内层明文摘要（不落盘明文）")
	_ = cmd.MarkFlagRequired("dir")
	return cmd
}

func newSnapshotDecryptCommand() *cobra.Command {
	var (
		dir       string
		outputDir string
	)
	cmd := &cobra.Command{
		Use:          "decrypt",
		Short:        "在交互式终端输入口令，流式解密加密终审快照目录至指定空目录并完成完整性自检",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir = strings.TrimSpace(dir)
			outputDir = strings.TrimSpace(outputDir)
			if dir == "" {
				return errors.New("--dir 必填")
			}
			if outputDir == "" {
				return errors.New("--output 必填")
			}
			if !snapshot.IsEncryptedFinalDir(dir) {
				return errors.New("--dir 不是加密终审快照目录（未找到 final_envelope.json）")
			}
			pass, err := readInteractiveFinalPassphrase(cmd.ErrOrStderr(), false)
			if err != nil {
				return err
			}
			defer snapshot.ZeroBytes(pass)
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			res, err := snapshot.DecryptFinalDirContext(ctx, dir, pass, outputDir)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "加密终审快照目录路径（必填）")
	cmd.Flags().StringVar(&outputDir, "output", "", "解密后的明文快照输出目录（须不存在或为空目录，0700 权限，必填）")
	_ = cmd.MarkFlagRequired("dir")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

const minFinalPassphraseLen = 8

// readInteractiveFinalPassphrase 仅允许从交互式终端读取终审口令，拒绝命令行参数、环境变量或管道重定向。
func readInteractiveFinalPassphrase(promptOut io.Writer, confirm bool) ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, errors.New("终审口令仅支持在交互式终端输入，不接受非交互输入、命令行参数或环境变量")
	}
	fmt.Fprint(promptOut, "请输入终审口令：")
	pass, err := term.ReadPassword(fd)
	fmt.Fprintln(promptOut)
	if err != nil {
		snapshot.ZeroBytes(pass)
		return nil, fmt.Errorf("读取终审口令失败：%w", err)
	}
	if len(pass) == 0 {
		snapshot.ZeroBytes(pass)
		return nil, errors.New("终审口令不能为空")
	}
	if confirm && utf8.RuneCount(pass) < minFinalPassphraseLen {
		snapshot.ZeroBytes(pass)
		return nil, fmt.Errorf("终审口令长度不能少于 %d 个字符", minFinalPassphraseLen)
	}
	if confirm {
		fmt.Fprint(promptOut, "请再次确认终审口令：")
		again, err := term.ReadPassword(fd)
		fmt.Fprintln(promptOut)
		if err != nil {
			snapshot.ZeroBytes(pass)
			snapshot.ZeroBytes(again)
			return nil, fmt.Errorf("读取确认口令失败：%w", err)
		}
		same := subtle.ConstantTimeCompare(pass, again) == 1
		snapshot.ZeroBytes(again)
		if !same {
			snapshot.ZeroBytes(pass)
			return nil, errors.New("两次输入的终审口令不一致")
		}
	}
	return pass, nil
}

func dedupeDatasetIDs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, id := range raw {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if seen[id] {
			return nil, fmt.Errorf("--dataset 包含重复的数据集 ID %q", id)
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func parseDatasetDirFlags(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, item := range raw {
		dsID, dir, ok := strings.Cut(item, "=")
		dsID, dir = strings.TrimSpace(dsID), strings.TrimSpace(dir)
		if !ok || dsID == "" || dir == "" {
			return nil, fmt.Errorf("--dataset-dir 格式须为 <dataset_id>=<目录路径>，得到 %q", item)
		}
		if _, dup := out[dsID]; dup {
			return nil, fmt.Errorf("--dataset-dir 重复指定数据集 %q", dsID)
		}
		out[dsID] = dir
	}
	return out, nil
}

func parseOptionalSnapshotTime(flagName, raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			if t.Nanosecond() != 0 {
				return nil, fmt.Errorf("%s 不支持亚秒精度 %q，请使用整秒 RFC3339 或 UTC YYYY-MM-DD", flagName, raw)
			}
			u := t.UTC()
			return &u, nil
		}
	}
	return nil, fmt.Errorf("%s 时间格式无效 %q（支持整秒 RFC3339 或 UTC YYYY-MM-DD）", flagName, raw)
}

func loadTaskBindingsJSON(path string) ([]snapshot.TaskBinding, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 --task-bindings %s 失败：%w", path, err)
	}
	var bindings []snapshot.TaskBinding
	if err := json.Unmarshal(raw, &bindings); err != nil {
		return nil, fmt.Errorf("解析 --task-bindings %s 失败：%w", path, err)
	}
	return bindings, nil
}

const remoteDownloadDecryptScope = "remote-archive-download"

// fetchRemoteArchiveSources 经操作员网关向 ArchiveMgr 查询归档任务与分区清单、向 archive-worker 11428 端口流式下载
// 并校验 SHA-256，同时补齐元数据（优先 --metadata-db，否则通过 Storage Metadata 接口拉取）。
// 当 remoteEncryptKey 非空时，下载的临时分区文件全部经随机会话密钥流式 AES-256-GCM 加密落盘，绝不写明文。
func fetchRemoteArchiveSources(
	ctx context.Context,
	file, hostFlag, spaceID string,
	datasetIDs []string,
	from, to *time.Time,
	downloadRoot string,
	metadataDB string,
	remoteEncryptKey []byte,
	warn func(string),
) ([]snapshotexport.DatasetSource, *snapshotexport.MetadataBundle, []snapshot.UnrecoverableGap, error) {
	hostID, err := resolveArchiveWorkerHost(file, hostFlag)
	if err != nil {
		return nil, nil, nil, err
	}
	gateway, err := openCommandGateway(ctx, file, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	defer gateway.Close()

	var meta *snapshotexport.MetadataBundle
	if strings.TrimSpace(metadataDB) != "" {
		meta, err = snapshotexport.LoadMetadataFromSQLite(ctx, metadataDB, spaceID)
		if err != nil {
			return nil, nil, nil, err
		}
	} else {
		meta, err = fetchRemoteStorageMetadata(ctx, gateway, spaceID, datasetIDs)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	// 1. 查询该空间的归档任务，获取各数据集频率与无法补齐区间。
	tasksByDS := map[string]*archivepb.ArchiveTask{}
	for page := uint32(1); ; page++ {
		rsp := &archivepb.ListArchiveTasksRsp{}
		if err := rpcclient.InvokeChecked(ctx, gateway, archiveMgrService, "ListArchiveTasks", &archivepb.ListArchiveTasksReq{
			SpaceId: spaceID,
			Page:    &commonpb.Page{Page: page, Size: 200},
		}, rsp); err != nil {
			return nil, nil, nil, fmt.Errorf("查询归档任务列表失败：%w", err)
		}
		for _, task := range rsp.GetTasks() {
			tasksByDS[task.GetDatasetId()] = task
		}
		if !rsp.GetPageResult().GetHasMore() || len(rsp.GetTasks()) == 0 {
			break
		}
	}

	httpClient := newArchiveDataHTTPClient(gateway, hostID, archiveDownloadHeaderTimeout)
	defer httpClient.CloseIdleConnections()

	var fromMonth, toMonth string
	if from != nil {
		fromMonth = from.AddDate(0, -1, 0).Format("2006-01")
	}
	if to != nil {
		toMonth = to.AddDate(0, 1, 0).Format("2006-01")
	}

	orderedIDs := append([]string(nil), datasetIDs...)
	sort.Strings(orderedIDs)
	sources := make([]snapshotexport.DatasetSource, 0, len(orderedIDs))
	var unrecoverable []snapshot.UnrecoverableGap

	for _, dsID := range orderedIDs {
		task, ok := tasksByDS[dsID]
		if !ok {
			return nil, nil, nil, fmt.Errorf("空间 %s 下数据集 %s 没有归档任务", spaceID, dsID)
		}
		for _, u := range task.GetUnrecoverable() {
			unrecoverable = append(unrecoverable, snapshot.UnrecoverableGap{
				DatasetID: dsID,
				SubjectID: u.GetSubjectId(),
				SeriesTag: u.GetSeriesTag(),
				StartTime: u.GetStartTime(),
				EndTime:   u.GetEndTime(),
			})
		}

		var partitions []*archivepb.ArchivePartition
		var skippedUnexported []string
		for page := uint32(1); ; page++ {
			rsp := &archivepb.ListArchivePartitionsRsp{}
			if err := rpcclient.InvokeChecked(ctx, gateway, archiveMgrService, "ListArchivePartitions", &archivepb.ListArchivePartitionsReq{
				SpaceId:   spaceID,
				DatasetId: dsID,
				FromMonth: fromMonth,
				ToMonth:   toMonth,
				Page:      &commonpb.Page{Page: page, Size: 200},
			}, rsp); err != nil {
				return nil, nil, nil, fmt.Errorf("查询数据集 %s 分区列表失败：%w", dsID, err)
			}
			for _, p := range rsp.GetPartitions() {
				if !remotePartitionOverlaps(p, from, to) {
					continue
				}
				if p.GetFilePath() == "" {
					skippedUnexported = append(skippedUnexported, p.GetPartitionKey())
					continue
				}
				if !isSafePartitionKey(p.GetPartitionKey()) {
					return nil, nil, nil, fmt.Errorf("数据集 %s 远端分区键非法：%q", dsID, p.GetPartitionKey())
				}
				partitions = append(partitions, p)
			}
			if !rsp.GetPageResult().GetHasMore() || len(rsp.GetPartitions()) == 0 {
				break
			}
		}
		if len(skippedUnexported) > 0 && warn != nil {
			sort.Strings(skippedUnexported)
			warn(fmt.Sprintf("提示：数据集 %s 在目标时间范围内有 %d 个尚未导出的分区（%s），已跳过",
				dsID, len(skippedUnexported), strings.Join(skippedUnexported, ", ")))
		}
		if len(partitions) == 0 {
			return nil, nil, nil, fmt.Errorf("数据集 %s 在指定时间范围内没有已导出的归档分区", dsID)
		}
		sort.Slice(partitions, func(i, j int) bool { return partitions[i].GetPartitionKey() < partitions[j].GetPartitionKey() })

		dsDir := filepath.Join(downloadRoot, dsID)
		if err := os.MkdirAll(dsDir, 0o700); err != nil {
			return nil, nil, nil, err
		}
		files := make([]string, 0, len(partitions))
		for _, p := range partitions {
			ext := ".csv.gz"
			if strings.HasSuffix(strings.ToLower(p.GetFilePath()), ".csv") {
				ext = ".csv"
			}
			if len(remoteEncryptKey) > 0 {
				ext += ".enc"
			}
			localPath := filepath.Join(dsDir, p.GetPartitionKey()+ext)
			if err := downloadVerifiedPartitionWithRetry(ctx, httpClient, spaceID, dsID, p.GetPartitionKey(), p.GetFileSha256(), localPath, remoteEncryptKey); err != nil {
				return nil, nil, nil, err
			}
			files = append(files, localPath)
		}

		metaDS := meta.Datasets[dsID]
		bar := strings.TrimSpace(task.GetFrequency())
		if bar == "" {
			bar = metaDS.Frequency
		}
		marketType := metaDS.MarketType
		if marketType == "" {
			marketType = snapshotexport.InferMarketFromTags(spaceID, metaDS.SubjectTags, meta.Tags, meta.SpaceMarket)
		}
		alignment := metaDS.Alignment
		if alignment == "" {
			alignment = snapshotexport.InferAlignment(spaceID, marketType, meta.SpaceMarket, metaDS.Calendar)
		}
		src := snapshotexport.DatasetSource{
			DatasetID:       dsID,
			Bar:             bar,
			MarketType:      marketType,
			Alignment:       alignment,
			SubjectTags:     metaDS.SubjectTags,
			Columns:         metaDS.Columns,
			DisabledColumns: metaDS.DisabledColumns,
			Files:           files,
		}
		if len(remoteEncryptKey) > 0 {
			src.SourceDecryptKey = remoteEncryptKey
			src.SourceDecryptScope = remoteDownloadDecryptScope
		}
		sources = append(sources, src)
	}
	return sources, meta, unrecoverable, nil
}

func isSafePartitionKey(key string) bool {
	if key == "" || key == "." || key == ".." || strings.HasPrefix(key, ".") {
		return false
	}
	return !strings.ContainsAny(key, `/\:*?"<>| `)
}

func downloadVerifiedPartitionWithRetry(ctx context.Context, client *http.Client, spaceID, datasetID, partitionKey, expectedMetaSHA, dstPath string, encryptKey []byte) error {
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		retryable, err := downloadVerifiedPartition(ctx, client, spaceID, datasetID, partitionKey, expectedMetaSHA, dstPath, encryptKey)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable || attempt == maxAttempts {
			return err
		}
		backoff := time.Duration(attempt) * 200 * time.Millisecond
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

func remotePartitionOverlaps(p *archivepb.ArchivePartition, from, to *time.Time) bool {
	if from == nil && to == nil {
		return true
	}
	rs, err1 := time.Parse(time.RFC3339, p.GetRangeStart())
	re, err2 := time.Parse(time.RFC3339, p.GetRangeEnd())
	if err1 != nil || err2 != nil {
		return true
	}
	if from != nil && !re.After(*from) {
		return false
	}
	if to != nil && !rs.Before(*to) {
		return false
	}
	return true
}

func downloadVerifiedPartition(ctx context.Context, client *http.Client, spaceID, datasetID, partitionKey, expectedMetaSHA, dstPath string, encryptKey []byte) (retryable bool, err error) {
	query := url.Values{}
	query.Set("space", spaceID)
	query.Set("dataset", datasetID)
	query.Set("partition", partitionKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://archive-worker/v1/partition?"+query.Encode(), nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return true, fmt.Errorf("下载分区 %s/%s/%s 失败：%w", spaceID, datasetID, partitionKey, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests, parseArchiveDataError(resp.StatusCode, raw)
	}
	hasher := sha256.New()
	var written int64
	if len(encryptKey) > 0 {
		encW, err := snapshot.CreateEncryptedBlobFile(dstPath, encryptKey, remoteDownloadDecryptScope, filepath.Base(dstPath), snapshot.DefaultFinalChunkBytes, 0o600)
		if err != nil {
			return false, err
		}
		n, copyErr := io.Copy(io.MultiWriter(encW, hasher), resp.Body)
		if copyErr != nil {
			encW.Abort()
			return true, fmt.Errorf("流式加密写入分区 %s/%s/%s 失败：%w", spaceID, datasetID, partitionKey, copyErr)
		}
		if _, closeErr := encW.Close(); closeErr != nil {
			return false, closeErr
		}
		written = n
	} else {
		f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return false, err
		}
		n, copyErr := io.Copy(io.MultiWriter(f, hasher), resp.Body)
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(dstPath)
			return true, fmt.Errorf("写入分区 %s/%s/%s 失败：%w", spaceID, datasetID, partitionKey, copyErr)
		}
		if closeErr != nil {
			_ = os.Remove(dstPath)
			return false, closeErr
		}
		written = n
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		_ = os.Remove(dstPath)
		return true, fmt.Errorf("分区 %s 下载不完整：期望 %d 字节，实际 %d 字节", partitionKey, resp.ContentLength, written)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	headerSHA := strings.TrimSpace(resp.Header.Get(archiveSHA256Header))
	if headerSHA != "" && !strings.EqualFold(actualSHA, headerSHA) {
		_ = os.Remove(dstPath)
		return true, fmt.Errorf("分区 %s 响应头 SHA-256 校验失败（期望 %s，实际 %s）", partitionKey, headerSHA, actualSHA)
	}
	if expectedMetaSHA != "" && !strings.EqualFold(actualSHA, expectedMetaSHA) {
		_ = os.Remove(dstPath)
		return false, fmt.Errorf("分区 %s 登记摘要 SHA-256 校验失败（期望 %s，实际 %s）", partitionKey, expectedMetaSHA, actualSHA)
	}
	return false, nil
}

func fetchRemoteStorageMetadata(ctx context.Context, gateway gatewayclient.Invoker, spaceID string, datasetIDs []string) (*snapshotexport.MetadataBundle, error) {
	bundle := snapshotexport.NewEmptyMetadataBundle(spaceID)

	spaceRsp := &storagepb.GetSpaceRsp{}
	if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "GetSpace", &storagepb.GetSpaceReq{SpaceId: spaceID}, spaceRsp); err != nil {
		return nil, fmt.Errorf("查询空间 %s 元数据失败：%w", spaceID, err)
	}
	if sp := spaceRsp.GetSpace(); sp != nil {
		bundle.SpaceMarket = strings.TrimSpace(sp.GetMarket())
	}

	for page := uint32(1); ; page++ {
		rsp := &storagepb.ListTagsRsp{}
		if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "ListTags", &storagepb.ListTagsReq{
			SpaceId: spaceID,
			Page:    &commonpb.Page{Page: page, Size: 200},
		}, rsp); err != nil {
			return nil, fmt.Errorf("查询空间 %s 标签失败：%w", spaceID, err)
		}
		for _, tag := range rsp.GetTags() {
			bundle.Tags[tag.GetTagId()] = snapshotexport.MetadataTag{
				TagID:      tag.GetTagId(),
				Mode:       tag.GetMode(),
				MarketType: strings.TrimSpace(tag.GetAttributes()["market_type"]),
				CreatedAt:  tag.GetCreatedAt(),
			}
		}
		if !rsp.GetPageResult().GetHasMore() || len(rsp.GetTags()) == 0 {
			break
		}
	}

	for page := uint32(1); ; page++ {
		rsp := &storagepb.ListSubjectsRsp{}
		if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "ListSubjects", &storagepb.ListSubjectsReq{
			SpaceId: spaceID,
			Page:    &commonpb.Page{Page: page, Size: 500},
		}, rsp); err != nil {
			return nil, fmt.Errorf("查询空间 %s 标的失败：%w", spaceID, err)
		}
		for _, sub := range rsp.GetSubjects() {
			bundle.Subjects[sub.GetSubjectId()] = snapshotexport.ParseMetadataSubject(
				sub.GetSubjectId(), sub.GetStatus(), sub.GetCreatedAt(), sub.GetAttributes(),
			)
		}
		if !rsp.GetPageResult().GetHasMore() || len(rsp.GetSubjects()) == 0 {
			break
		}
	}

	tagIDs := make([]string, 0, len(bundle.Tags))
	for tid := range bundle.Tags {
		tagIDs = append(tagIDs, tid)
	}
	sort.Strings(tagIDs)
	for _, tid := range tagIDs {
		for page := uint32(1); ; page++ {
			rsp := &storagepb.ListTagMembersRsp{}
			if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "ListTagMembers", &storagepb.ListTagMembersReq{
				SpaceId: spaceID,
				TagId:   tid,
				Page:    &commonpb.Page{Page: page, Size: 500},
			}, rsp); err != nil {
				return nil, fmt.Errorf("查询标签 %s 成员失败：%w", tid, err)
			}
			for _, m := range rsp.GetMembers() {
				if m.GetSubject() == nil {
					continue
				}
				bundle.TagMembers = append(bundle.TagMembers, snapshotexport.MetadataTagMember{
					TagID:         tid,
					SubjectID:     m.GetSubject().GetSubjectId(),
					Status:        m.GetStatus(),
					InactiveAt:    m.GetInactiveAt(),
					TradingStatus: m.GetTradingStatus(),
				})
			}
			if !rsp.GetPageResult().GetHasMore() || len(rsp.GetMembers()) == 0 {
				break
			}
		}
	}

	for _, dsID := range datasetIDs {
		dsRsp := &storagepb.GetDatasetRsp{}
		if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "GetDataset", &storagepb.GetDatasetReq{
			SpaceId:   spaceID,
			DatasetId: dsID,
		}, dsRsp); err != nil {
			return nil, fmt.Errorf("查询数据集 %s 元数据失败：%w", dsID, err)
		}
		ds := dsRsp.GetDataset()
		if ds == nil {
			return nil, fmt.Errorf("数据集 %s 不存在", dsID)
		}
		var cols []snapshot.ColumnSchema
		disabledCols := map[string]bool{}
		for page := uint32(1); ; page++ {
			colRsp := &storagepb.ListDatasetColumnsRsp{}
			if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "ListDatasetColumns", &storagepb.ListDatasetColumnsReq{
				SpaceId:   spaceID,
				DatasetId: dsID,
				Page:      &commonpb.Page{Page: page, Size: 500},
			}, colRsp); err != nil {
				return nil, fmt.Errorf("查询数据集 %s 列定义失败：%w", dsID, err)
			}
			for _, c := range colRsp.GetColumns() {
				if c.GetStatus() != "" && c.GetStatus() != "active" {
					disabledCols[c.GetColumnName()] = true
					continue
				}
				cols = append(cols, snapshot.ColumnSchema{
					Name: c.GetColumnName(),
					Type: protoColumnType(c.GetValueType()),
					Fill: panel.ResolveFillRule(c.GetColumnName(), c.GetAttributes()["fill"]),
				})
			}
			if !colRsp.GetPageResult().GetHasMore() || len(colRsp.GetColumns()) == 0 {
				break
			}
		}
		tags := append([]string(nil), ds.GetSubjectTags()...)
		sort.Strings(tags)
		marketType := strings.TrimSpace(ds.GetAttributes()["market_type"])
		if marketType == "" {
			marketType = snapshotexport.InferMarketFromTags(spaceID, tags, bundle.Tags, bundle.SpaceMarket)
		}
		calendarAttr := strings.TrimSpace(ds.GetAttributes()["calendar"])
		alignment := strings.TrimSpace(ds.GetAlignment())
		if alignment == "" {
			alignment = snapshotexport.InferAlignment(spaceID, marketType, bundle.SpaceMarket, calendarAttr)
		}
		bundle.Datasets[dsID] = snapshotexport.MetadataDataset{
			DatasetID:       dsID,
			Frequency:       strings.TrimSpace(ds.GetFrequency()),
			Alignment:       alignment,
			Calendar:        calendarAttr,
			SubjectTags:     tags,
			MarketType:      marketType,
			Columns:         cols,
			DisabledColumns: disabledCols,
		}
	}
	return bundle, nil
}

func protoColumnType(t storagepb.FieldValueType) snapshot.ColumnType {
	switch t {
	case storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE:
		return snapshot.ColumnTypeDouble
	case storagepb.FieldValueType_FIELD_VALUE_TYPE_INT:
		return snapshot.ColumnTypeInt
	case storagepb.FieldValueType_FIELD_VALUE_TYPE_BOOL:
		return snapshot.ColumnTypeBool
	case storagepb.FieldValueType_FIELD_VALUE_TYPE_TIME:
		return snapshot.ColumnTypeTime
	case storagepb.FieldValueType_FIELD_VALUE_TYPE_JSON:
		return snapshot.ColumnTypeJSON
	case storagepb.FieldValueType_FIELD_VALUE_TYPE_BYTES:
		return snapshot.ColumnTypeBytes
	default:
		return snapshot.ColumnTypeString
	}
}
