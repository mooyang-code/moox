package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/gatewayio"
	"github.com/spf13/cobra"
)

var storageCmd = &cobra.Command{
	Use:     "storage",
	Aliases: []string{"存储"},
	Short:   "存储维护：查询索引修复、元数据迁移与标签历史",
	Long: "Storage 的维护命令（repair-view、migrate-metadata、export-tag-history、import-tag-history、derive-tag-history），" +
		"按 --file（moox.toml）经 SSH 在存储机上执行部署根里的 moox-storage-cli，不需要本机装存储程序。历史行情导入请使用 moox-cli import。",
	Run: func(cmd *cobra.Command, args []string) {
		_ = cmd.Help()
	},
}

func init() {
	rootCmd.AddCommand(storageCmd)
	for _, action := range storageMaintenanceActions {
		storageCmd.AddCommand(action.command())
	}
}

// storageMaintenanceAction 描述一个在存储机上执行的维护动作。参数交给存储机上的 moox-storage-cli 解析
// （两边版本一致，不在这里重复声明一套），这里只负责：补齐存储机上的路径参数、没有 --yes 时改为预览、
// 把输出同时留在主机日志里、透传退出码。
type storageMaintenanceAction struct {
	Action  string
	Aliases []string
	Short   string
	Long    string
	// Defaults 是存储机上的路径参数默认值，用户没给时补上；deployRoot 是部署根。
	Defaults func(deployRoot string) map[string]string
	// DryRun 表示该动作支持 --dry-run：用户既没给 --yes 也没给 --dry-run 时自动加上 --dry-run，默认只预览。
	DryRun bool
	// StreamWithoutOutputLog 表示未指定 --output 时直接透传远端 stdout/stderr，不经 2>&1 合入维护日志，避免污染 JSONL 流。
	StreamWithoutOutputLog bool
}

func storageConfDefaults(root string) map[string]string {
	return map[string]string{
		"--storage-conf": path.Join(root, "config", "storage-primary", "storage.yaml"),
		"--view-conf":    path.Join(root, "config", "storage-view", "storage.yaml"),
	}
}

func storagePrimaryConfDefaults(root string) map[string]string {
	return map[string]string{
		"--storage-conf": path.Join(root, "config", "storage-primary", "storage.yaml"),
	}
}

var storageMaintenanceActions = []storageMaintenanceAction{
	{
		Action: "repair-view", Aliases: []string{"修复视图", "repair"}, Defaults: storageConfDefaults, DryRun: true,
		Short: "重建指定数据集的查询索引（默认只预览，--yes 才执行）",
		Long:  "停掉 storage-view（systemctl --user disable --now）、删除数据集查询索引的文件，恢复后（enable --now）从 Primary 重新建索引，元数据不用改。常用参数：--space-id、--dataset-id、--restart=false。\n记录型数据集的索引重建后为空，只跟随新写入。",
	},
	{
		Action: "migrate-metadata", Aliases: []string{"迁移元数据"}, Defaults: storagePrimaryConfDefaults, DryRun: true,
		Short: "对已有元数据库执行增量 schema 迁移与标签历史基线补写（默认只预览，--yes 才执行）",
		Long: "仅当既有 data-format 存在且只有 sqlite_schema 差异、Pebble 布局兼容时允许迁移：单事务内补齐新增表与触发器、幂等补写标签级锚点与现有成员初始行，并刷新 data-format。\n" +
			"首次跨版本升级现网时，须先跑不带 --yes 的 setup install 确认仅有 storage-primary 不兼容；停掉 storage-primary 与 storage-view 并备份 <部署根>/data/storage-primary/metadata/storage_metadata.db（含 -wal/-shm）和 data-format；用 host put 上传新版 moox-storage-cli 到临时目录后用 host exec 显式带 --storage-conf 执行 migrate-metadata --yes；再执行 setup install --keep --yes（若其他组件不兼容且只升存储，改用 setup deploy --host <存储机> --component storage-primary,storage-view）；失败时删残留 -wal/-shm 并恢复备份与旧二进制。",
	},
	{
		Action: "export-tag-history", Aliases: []string{"导出标签历史"}, Defaults: storagePrimaryConfDefaults, DryRun: false, StreamWithoutOutputLog: true,
		Short: "按确定顺序导出标签成员历史事件（JSONL）",
		Long:  "只读导出 t_subject_tag_history 为 JSONL（--output 为存储机路径，省略或为 - 时直接输出标准输出流不落维护日志；大数据量或 setup wipe 前请指定部署根之外的 --output 并用 host get 取回本机，SSH 标准输出上限 8 MiB）。常用参数：--space-id、--tag-id、--from、--to（YYYY-MM-DD 仅到当天 UTC 零点）、--output。",
	},
	{
		Action: "import-tag-history", Aliases: []string{"导入标签历史"}, Defaults: storagePrimaryConfDefaults, DryRun: true,
		Short: "幂等导入标签成员历史事件（JSONL，默认只预览，--yes 才执行）",
		Long:  "将 export-tag-history 备份或外部核验历史成分 JSONL 幂等导入 t_subject_tag_history（--input 为存储机路径；--replace 可替换涉及标签既有的 source='import' 行）。常用参数：--input、--source、--evidence-hash、--replace。",
	},
	{
		Action: "derive-tag-history", Aliases: []string{"派生标签历史"}, Defaults: storagePrimaryConfDefaults, DryRun: true,
		Short: "按外部上市/下架清单 CSV 派生标签历史事件（默认只预览，--yes 才执行）",
		Long:  "根据存储机上含 subject_id,listed_at[,delisted_at] 的核验清单向 t_subject_tag_history 写入派生历史与证据哈希（修订清单重跑时自动替换该标签旧 derived 记录；同标的退市后再上市请用 import-tag-history；时间戳须晚于 1973-03-03，更早上市的股票请截断到研究起点），不改动线上 t_subjects 与 t_subject_tags。常用参数：--space-id、--tag-id、--input、--anchor-at。",
	},
}

func (a storageMaintenanceAction) command() *cobra.Command {
	logNote := "输出同时保存在存储机的维护日志里。"
	if a.StreamWithoutOutputLog {
		logNote = "指定 --output 时输出同时保存在存储机的维护日志里；未指定 --output（或为 -）时直接透传标准输出流，不落维护日志。"
	}
	return &cobra.Command{
		Use:                a.Action + " [参数]",
		Aliases:            a.Aliases,
		Short:              a.Short,
		Long:               a.Long + "\n\n经 SSH 在存储机上执行 moox-storage-cli " + a.Action + "；--file 指定 moox.toml（默认 ./moox.toml），--host 指定存储机（默认 storage-primary 所在主机）。\n其余参数原样交给存储机上的程序，路径参数缺省时按部署目录补齐；" + logNote,
		DisableFlagParsing: true,
		SilenceUsage:       true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			args, err = stripStorageOperatorDir(cmd, args)
			if err != nil {
				return err
			}
			if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
				return cmd.Help()
			}
			return runStorageMaintenance(cmd, a, args)
		},
	}
}

// storageRemoteArgs 组装存储机上执行的参数：补路径默认值；支持预览的动作没给 --yes 时加 --dry-run。
func storageRemoteArgs(action storageMaintenanceAction, deployRoot string, args []string) []string {
	var defaults map[string]string
	if action.Defaults != nil {
		defaults = action.Defaults(deployRoot)
	}
	remote := appendDefaultFlags(args, defaults)
	if action.DryRun && !hasCLIFlag(remote, "--yes") && !hasCLIFlag(remote, "--dry-run") {
		remote = append(remote, "--dry-run")
	}
	return remote
}

// storageRemoteScript 在存储机上执行动作：输出先落到维护日志再回显，SSH 中断时结果（如 repair-view 的进度）不会丢；退出码原样返回。
const storageRemoteScript = `umask 077; dir="$1"; name="$2"; shift 2; mkdir -p "$dir" || exit 125; log="$dir/$name-$(date -u +%Y%m%dT%H%M%SZ).log"; "$@" >"$log" 2>&1; code=$?; cat "$log"; echo "（输出已保存在存储机 $log）" >&2; exit $code`

func stripStorageOperatorDir(cmd *cobra.Command, args []string) ([]string, error) {
	var opDir string
	for {
		val, rest, found := takeFlag(args, "--operator-dir")
		if !found {
			break
		}
		opDir = val
		args = rest
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--operator-dir" {
			return nil, errors.New("--operator-dir 后面要写目录")
		}
	}
	if strings.TrimSpace(opDir) != "" && cmd != nil {
		cmd.SetContext(gatewayio.WithOperatorDir(cmd.Context(), opDir))
	}
	return args, nil
}

func runStorageMaintenance(cmd *cobra.Command, action storageMaintenanceAction, args []string) error {
	var err error
	args, err = stripStorageOperatorDir(cmd, args)
	if err != nil {
		return err
	}
	if configured := strings.TrimSpace(os.Getenv("MOOX_STORAGE_CLI")); configured != "" {
		// 显式指定了本机上的存储程序（例如就在存储机上运行）：按原样本机执行。
		return runStorageMaintenanceBinaryAction(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), action.Action, args)
	}
	file, args, _ := takeFlag(args, "--file")
	hostID, args, _ := takeFlag(args, "--host")
	remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
	if err != nil {
		return err
	}
	defer remote.Close()
	hostID, err = resolveRemoteHost(remote.manifest, hostID, "storage-primary", false)
	if err != nil {
		return err
	}
	root := resolveDeployRoot(remote.manifest)
	remoteArgs := storageRemoteArgs(action, root, args)
	var argv []string
	if action.StreamWithoutOutputLog && storageOutputStreamsToStdout(remoteArgs) {
		argv = append([]string{remoteBinaryPath(remote.manifest, "moox-storage-cli"), action.Action}, remoteArgs...)
	} else {
		argv = []string{"sh", "-c", storageRemoteScript, "sh", path.Join(root, "logs", "storage-maintenance"), action.Action,
			remoteBinaryPath(remote.manifest, "moox-storage-cli"), action.Action}
		argv = append(argv, remoteArgs...)
	}
	return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Hour)
}

// storageOutputStreamsToStdout 报告参数里 --output/-output 是否未传、为空串或为 "-"（此时远端直接向标准输出写数据流）。
func storageOutputStreamsToStdout(args []string) bool {
	val := ""
	found := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--output" || arg == "-output" {
			found = true
			if i+1 < len(args) {
				val = args[i+1]
				i++
			} else {
				val = ""
			}
			continue
		}
		if strings.HasPrefix(arg, "--output=") {
			found = true
			val = strings.TrimPrefix(arg, "--output=")
			continue
		}
		if strings.HasPrefix(arg, "-output=") {
			found = true
			val = strings.TrimPrefix(arg, "-output=")
			continue
		}
	}
	if !found {
		return true
	}
	trimmed := strings.TrimSpace(val)
	return trimmed == "" || trimmed == "-"
}

func runStorageMaintenanceBinaryAction(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, action string, args []string) error {
	path, err := resolveStorageMaintenanceBinary()
	if err != nil {
		return err
	}
	if len(args) == 0 && action == "repair-view" {
		args = []string{"--help"}
	}
	cmd := exec.CommandContext(ctx, path, append([]string{action}, args...)...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("moox-storage-cli %s 失败，退出码 %d", action, exitErr.ExitCode())
		}
		return fmt.Errorf("运行 moox-storage-cli %s 失败：%w", action, err)
	}
	return nil
}

func resolveStorageMaintenanceBinary() (string, error) {
	if configured := strings.TrimSpace(os.Getenv("MOOX_STORAGE_CLI")); configured != "" {
		if isExecutableFile(configured) {
			return configured, nil
		}
		return "", fmt.Errorf("MOOX_STORAGE_CLI 指向的 %q 不能执行", configured)
	}
	if executable, err := os.Executable(); err == nil {
		dir := filepath.Dir(executable)
		candidates := []string{filepath.Join(dir, "moox-storage-cli")}
		if runtime.GOOS == "windows" {
			candidates = []string{filepath.Join(dir, "moox-storage-cli.exe"), filepath.Join(dir, "moox-storage-cli")}
		}
		for _, candidate := range candidates {
			if isExecutableFile(candidate) {
				return candidate, nil
			}
		}
	}
	if path, err := exec.LookPath("moox-storage-cli"); err == nil {
		return path, nil
	}
	return "", errors.New("找不到 moox-storage-cli：设置 MOOX_STORAGE_CLI，或把它放到 moox-cli 同一目录")
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return info.Mode().IsRegular()
	}
	return info.Mode()&0o111 != 0
}
