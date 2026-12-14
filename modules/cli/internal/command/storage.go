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
	Short:   "查询索引（View）维护",
	Long: "Storage 的维护命令。维护命令（repair-view）" +
		"按 --file（moox.toml）经 SSH 在存储机上执行部署根里的 moox-storage-cli，不需要本机装存储程序。历史数据导入请使用 moox-cli import。",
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
}

func storageConfDefaults(root string) map[string]string {
	return map[string]string{
		"--storage-conf": path.Join(root, "config", "storage-primary", "storage.yaml"),
		"--view-conf":    path.Join(root, "config", "storage-view", "storage.yaml"),
	}
}

var storageMaintenanceActions = []storageMaintenanceAction{
	{
		Action: "repair-view", Aliases: []string{"修复视图", "repair"}, Defaults: storageConfDefaults, DryRun: true,
		Short: "重建指定数据集的查询索引（默认只预览，--yes 才执行）",
		Long:  "停掉 storage-view（systemctl --user disable --now）、删除数据集查询索引的文件，恢复后（enable --now）从 Primary 重新建索引，元数据不用改。常用参数：--space-id、--dataset-id、--restart=false。\n记录型数据集的索引重建后为空，只跟随新写入。",
	},
}

func (a storageMaintenanceAction) command() *cobra.Command {
	return &cobra.Command{
		Use:                a.Action + " [参数]",
		Aliases:            a.Aliases,
		Short:              a.Short,
		Long:               a.Long + "\n\n经 SSH 在存储机上执行 moox-storage-cli " + a.Action + "；--file 指定 moox.toml（默认 ./moox.toml），--host 指定存储机（默认 storage-primary 所在主机）。\n其余参数原样交给存储机上的程序，路径参数缺省时按部署目录补齐；输出同时保存在存储机的维护日志里。",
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
			return nil, errors.New("flag needs an argument: --operator-dir")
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
	argv := []string{"sh", "-c", storageRemoteScript, "sh", path.Join(root, "logs", "storage-maintenance"), action.Action,
		remoteBinaryPath(remote.manifest, "moox-storage-cli"), action.Action}
	argv = append(argv, storageRemoteArgs(action, root, args)...)
	return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Hour)
}

func runStorageMaintenanceBinaryAction(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, action string, args []string) error {
	path, err := resolveStorageMaintenanceBinary()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		args = []string{"--help"}
	}
	cmd := exec.CommandContext(ctx, path, append([]string{action}, args...)...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("moox-storage-cli %s failed with exit code %d", action, exitErr.ExitCode())
		}
		return fmt.Errorf("run moox-storage-cli %s: %w", action, err)
	}
	return nil
}

func resolveStorageMaintenanceBinary() (string, error) {
	if configured := strings.TrimSpace(os.Getenv("MOOX_STORAGE_CLI")); configured != "" {
		if isExecutableFile(configured) {
			return configured, nil
		}
		return "", fmt.Errorf("MOOX_STORAGE_CLI %q is not executable", configured)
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
	return "", errors.New("moox-storage-cli was not found; set MOOX_STORAGE_CLI or install the storage CLI beside moox-cli")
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
