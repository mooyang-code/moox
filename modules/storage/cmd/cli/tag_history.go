package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	storageconfig "github.com/mooyang-code/moox/modules/storage/internal/config"
	coremetadata "github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	metasqlite "github.com/mooyang-code/moox/modules/storage/internal/service/metadata/sqlite"
)

const (
	defaultTagHistoryTimeout = 5 * time.Minute
	storagePrimaryUnit       = "moox-storage-primary.service"
)

// isStorageUnitActive 检查指定 systemd 用户服务是否可能仍在运行或处于启停过渡态；测试可替换。
// 宿主机无 systemd（如本地开发机/macOS）时返回 false；有 systemd 时仅在输出明确为 inactive/failed/unknown 时放行，
// 对 active/activating/deactivating/reloading 或无法确认状态一律按仍在运行拒绝迁移。
var isStorageUnitActive = func(ctx context.Context, unit string) bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	out, _ := systemctlUser(ctx, "is-active", unit)
	return !isSystemdUnitStoppedState(string(out))
}

func isSystemdUnitStoppedState(raw string) bool {
	switch strings.TrimSpace(raw) {
	case "inactive", "failed", "unknown":
		return true
	default:
		return false
	}
}

type exportTagHistorySummary struct {
	DBPath   string `json:"db_path"`
	Output   string `json:"output"`
	Exported int    `json:"exported"`
	SpaceID  string `json:"space_id,omitempty"`
	TagID    string `json:"tag_id,omitempty"`
}

func ensureExistingMetadataDB(dbPath string) error {
	info, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("元数据库文件 %s 不存在（请检查 --storage-conf 是否指向正确的 storage-primary 配置）", dbPath)
		}
		return fmt.Errorf("检查元数据库文件 %s 失败：%w", dbPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("元数据库路径 %s 是目录而非文件", dbPath)
	}
	return nil
}

func runMigrateMetadata(args []string, stdout io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("migrate-metadata", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var storageConf string
	var yes, dryRun bool
	fs.StringVar(&storageConf, "storage-conf", defaultStorageConfigPath(), "storage-primary 的 storage.yaml 路径")
	fs.BoolVar(&yes, "yes", false, "确认执行元数据库迁移与 data-format 更新")
	fs.BoolVar(&dryRun, "dry-run", false, "只检查兼容性与待补基线数量，不修改库与 data-format")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeFlagSetUsage("migrate-metadata", fs, stdout)
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("migrate-metadata 不接受多余参数：%s", strings.Join(fs.Args(), " "))
	}
	dryRun, err := resolveConfirmFlags(yes, dryRun)
	if err != nil {
		return err
	}
	storage, err := loadStorage(storageConf)
	if err != nil {
		return err
	}
	dbPath := metadataDBPath(storage)
	if err := ensureExistingMetadataDB(dbPath); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTagHistoryTimeout)
	defer cancel()

	if !dryRun {
		for _, unit := range []string{storagePrimaryUnit, storageViewUnit} {
			if isStorageUnitActive(ctx, unit) {
				return fmt.Errorf("检测到 %s 仍在运行：执行元数据库迁移前必须先停掉 storage-primary 与 storage-view 并完成备份", unit)
			}
		}
	}

	store, err := metasqlite.Open(ctx, metasqlite.Options{Path: dbPath, ReadOnly: dryRun})
	if err != nil {
		return err
	}
	defer store.Close()

	summary, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{
		StorageRoot: storageRootDir(storage),
		PebbleDir:   pebblePrimaryDir(storage),
		DryRun:      dryRun,
	})
	if err != nil {
		return err
	}
	summary.DBPath = dbPath
	status := "ok"
	if dryRun {
		status = "dry_run"
	}
	return writeOperationResult(stdout, operationResult{
		Module:  "storage",
		Action:  "migrate-metadata",
		Status:  status,
		Summary: summary,
	})
}

func runExportTagHistory(args []string, stdout io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("export-tag-history", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var storageConf, spaceID, tagID, fromRaw, toRaw, outputPath string
	fs.StringVar(&storageConf, "storage-conf", defaultStorageConfigPath(), "storage-primary 的 storage.yaml 路径")
	fs.StringVar(&spaceID, "space-id", "", "可选：只导出指定空间")
	fs.StringVar(&tagID, "tag-id", "", "可选：只导出指定标签")
	fs.StringVar(&fromRaw, "from", "", "可选：生效时间下界（12~13 位 Unix 毫秒、RFC3339 或 UTC YYYY-MM-DD 零点）")
	fs.StringVar(&toRaw, "to", "", "可选：生效时间上界（12~13 位 Unix 毫秒、RFC3339 或 UTC YYYY-MM-DD 零点，不含当天后续时段）")
	fs.StringVar(&outputPath, "output", "", "输出 JSONL 文件路径（大数据量建议指定路径并放在部署根之外）；省略或为 - 时输出到标准输出")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeFlagSetUsage("export-tag-history", fs, stdout)
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("export-tag-history 不接受多余参数：%s", strings.Join(fs.Args(), " "))
	}
	fromMS, err := coremetadata.ParseOptionalTagHistoryTimestampMillis(fromRaw)
	if err != nil {
		return fmt.Errorf("--from 无效：%w", err)
	}
	toMS, err := coremetadata.ParseOptionalTagHistoryTimestampMillis(toRaw)
	if err != nil {
		return fmt.Errorf("--to 无效：%w", err)
	}
	if fromMS > 0 && toMS > 0 && fromMS > toMS {
		return fmt.Errorf("--from(%d) 不能晚于 --to(%d)", fromMS, toMS)
	}
	storage, err := loadStorage(storageConf)
	if err != nil {
		return err
	}
	dbPath := metadataDBPath(storage)
	if err := ensureExistingMetadataDB(dbPath); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTagHistoryTimeout)
	defer cancel()

	store, err := metasqlite.Open(ctx, metasqlite.Options{Path: dbPath, ReadOnly: true})
	if err != nil {
		return err
	}
	defer store.Close()

	query := coremetadata.TagHistoryQuery{
		SpaceID: spaceID,
		TagID:   tagID,
		FromMS:  fromMS,
		ToMS:    toMS,
	}
	trimmedOut := strings.TrimSpace(outputPath)
	if trimmedOut == "" || trimmedOut == "-" {
		bw := bufio.NewWriter(stdout)
		if _, err := store.ExportTagHistoryJSONL(ctx, query, bw); err != nil {
			return err
		}
		return bw.Flush()
	}
	if err := os.MkdirAll(filepath.Dir(trimmedOut), 0o755); err != nil {
		return fmt.Errorf("创建导出目录失败：%w", err)
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(trimmedOut), ".tag-history-export-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时导出文件失败：%w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	bw := bufio.NewWriter(tmpFile)
	count, err := store.ExportTagHistoryJSONL(ctx, query, bw)
	if err == nil {
		err = bw.Flush()
	}
	if err == nil {
		err = tmpFile.Sync()
	}
	if closeErr := tmpFile.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, trimmedOut); err != nil {
		return fmt.Errorf("替换导出文件失败：%w", err)
	}
	cleanupTmp = false
	return writeOperationResult(stdout, operationResult{
		Module: "storage",
		Action: "export-tag-history",
		Status: "ok",
		Summary: exportTagHistorySummary{
			DBPath:   dbPath,
			Output:   trimmedOut,
			Exported: count,
			SpaceID:  strings.TrimSpace(spaceID),
			TagID:    strings.TrimSpace(tagID),
		},
	})
}

func runImportTagHistory(args []string, stdout io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("import-tag-history", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var storageConf, inputPath, source, evidenceHash string
	var replace, yes, dryRun bool
	fs.StringVar(&storageConf, "storage-conf", defaultStorageConfigPath(), "storage-primary 的 storage.yaml 路径")
	fs.StringVar(&inputPath, "input", "", "输入 JSONL 文件路径（必填）")
	fs.StringVar(&source, "source", "", "可选：为未填 source 的行指定默认来源（import/derived/baseline/live_trigger）")
	fs.StringVar(&evidenceHash, "evidence-hash", "", "可选：显式指定证据 SHA-256（缺省自动按输入文件计算）")
	fs.BoolVar(&replace, "replace", false, "替换输入文件涉及标签下既有 source='import' 的记录（仅允许输入全为 import 行）")
	fs.BoolVar(&yes, "yes", false, "确认写入 t_subject_tag_history")
	fs.BoolVar(&dryRun, "dry-run", false, "只校验与统计新增/去重/替换行数，不写入数据库")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeFlagSetUsage("import-tag-history", fs, stdout)
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("import-tag-history 不接受多余参数：%s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(inputPath) == "" {
		return errors.New("import-tag-history 需要指定 --input")
	}
	dryRun, err := resolveConfirmFlags(yes, dryRun)
	if err != nil {
		return err
	}
	storage, err := loadStorage(storageConf)
	if err != nil {
		return err
	}
	dbPath := metadataDBPath(storage)
	if err := ensureExistingMetadataDB(dbPath); err != nil {
		return err
	}
	f, err := os.Open(inputPath)
	if err != nil {
		return fmt.Errorf("打开导入文件失败：%w", err)
	}
	defer f.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTagHistoryTimeout)
	defer cancel()

	store, err := metasqlite.Open(ctx, metasqlite.Options{Path: dbPath, ReadOnly: dryRun})
	if err != nil {
		return err
	}
	defer store.Close()

	summary, err := store.ImportTagHistoryJSONL(ctx, f, coremetadata.TagHistoryImportOptions{
		DefaultSource: source,
		EvidenceHash:  evidenceHash,
		Replace:       replace,
		DryRun:        dryRun,
	})
	if err != nil {
		return err
	}
	status := "ok"
	if dryRun {
		status = "dry_run"
	}
	return writeOperationResult(stdout, operationResult{
		Module:  "storage",
		Action:  "import-tag-history",
		Status:  status,
		Summary: summary,
	})
}

func runDeriveTagHistory(args []string, stdout io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("derive-tag-history", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var storageConf, spaceID, tagID, inputPath, anchorAtRaw, evidenceHash string
	var yes, dryRun bool
	fs.StringVar(&storageConf, "storage-conf", defaultStorageConfigPath(), "storage-primary 的 storage.yaml 路径")
	fs.StringVar(&spaceID, "space-id", "", "目标空间 ID（必填）")
	fs.StringVar(&tagID, "tag-id", "", "目标标签 ID，如 binance_swap（必填）")
	fs.StringVar(&inputPath, "input", "", "外部核验上市/下架清单 CSV 路径（含 subject_id,listed_at[,delisted_at]；时间戳须晚于 1973-03-03，更早上市请截断至研究起点；同标的退市后再上市请用 import-tag-history，必填）")
	fs.StringVar(&anchorAtRaw, "anchor-at", "", "可选：基线锚点生效时刻（不得晚于清单最早 listed_at；默认取最早 listed_at）")
	fs.StringVar(&evidenceHash, "evidence-hash", "", "可选：显式指定证据 SHA-256（缺省自动按输入文件计算）")
	fs.BoolVar(&yes, "yes", false, "确认向 t_subject_tag_history 写入派生历史（修订清单时自动替换该标签旧 derived 记录，不改线上 t_subjects/t_subject_tags）")
	fs.BoolVar(&dryRun, "dry-run", false, "只校验与预览计划替换/写入事件数，不写入数据库")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeFlagSetUsage("derive-tag-history", fs, stdout)
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("derive-tag-history 不接受多余参数：%s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(spaceID) == "" || strings.TrimSpace(tagID) == "" || strings.TrimSpace(inputPath) == "" {
		return errors.New("derive-tag-history 需要同时指定 --space-id、--tag-id 和 --input")
	}
	anchorAtMS, err := coremetadata.ParseOptionalTagHistoryTimestampMillis(anchorAtRaw)
	if err != nil {
		return fmt.Errorf("--anchor-at 无效：%w", err)
	}
	dryRun, err = resolveConfirmFlags(yes, dryRun)
	if err != nil {
		return err
	}
	storage, err := loadStorage(storageConf)
	if err != nil {
		return err
	}
	dbPath := metadataDBPath(storage)
	if err := ensureExistingMetadataDB(dbPath); err != nil {
		return err
	}
	f, err := os.Open(inputPath)
	if err != nil {
		return fmt.Errorf("打开上市/下架清单失败：%w", err)
	}
	defer f.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTagHistoryTimeout)
	defer cancel()

	store, err := metasqlite.Open(ctx, metasqlite.Options{Path: dbPath, ReadOnly: dryRun})
	if err != nil {
		return err
	}
	defer store.Close()

	summary, err := store.DeriveTagHistoryFromListing(ctx, f, coremetadata.TagHistoryDeriveOptions{
		SpaceID:      spaceID,
		TagID:        tagID,
		AnchorAtMS:   anchorAtMS,
		EvidenceHash: evidenceHash,
		DryRun:       dryRun,
	})
	if err != nil {
		return err
	}
	status := "ok"
	if dryRun {
		status = "dry_run"
	}
	return writeOperationResult(stdout, operationResult{
		Module:  "storage",
		Action:  "derive-tag-history",
		Status:  status,
		Summary: summary,
	})
}

func resolveConfirmFlags(yes, dryRun bool) (bool, error) {
	if yes && dryRun {
		return false, errors.New("--yes 与 --dry-run 不能同时使用")
	}
	if !yes && !dryRun {
		return true, nil
	}
	return dryRun, nil
}

func storageRootDir(storage storageconfig.StorageConfig) string {
	if strings.TrimSpace(storage.Root) != "" {
		return storage.Root
	}
	return "var/storage"
}

func pebblePrimaryDir(storage storageconfig.StorageConfig) string {
	base := strings.TrimSpace(storage.Devices.PebblePath)
	if base == "" {
		base = filepath.Join(storageRootDir(storage), "pebble")
	}
	return filepath.Join(base, "storage-primary")
}

func writeFlagSetUsage(action string, fs *flag.FlagSet, w io.Writer) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, "用法：moox-storage-cli %s [参数]\n\n", action)
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
}
