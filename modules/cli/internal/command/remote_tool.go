package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/spf13/cobra"
)

// hasCLIFlag 判断参数里是否给了某个 flag（--name、--name=v、-name、-name=v）。
func hasCLIFlag(args []string, name string) bool {
	bare := strings.TrimPrefix(name, "--")
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		for _, prefix := range []string{"--", "-"} {
			if arg == prefix+bare || strings.HasPrefix(arg, prefix+bare+"=") {
				return true
			}
		}
	}
	return false
}

// takeFlag 取出并移除参数里的 --name value 或 --name=value；没有时返回空串与原参数。
func takeFlag(args []string, name string) (value string, rest []string, found bool) {
	for i, arg := range args {
		switch {
		case arg == name && i+1 < len(args):
			return args[i+1], append(append([]string{}, args[:i]...), args[i+2:]...), true
		case strings.HasPrefix(arg, name+"="):
			return strings.TrimPrefix(arg, name+"="), append(append([]string{}, args[:i]...), args[i+1:]...), true
		}
	}
	return "", args, false
}

// appendDefaultFlags 按字典序将用户未显式传入的默认路径参数补到 args 末尾。
func appendDefaultFlags(args []string, defaults map[string]string) []string {
	out := append([]string{}, args...)
	if len(defaults) == 0 {
		return out
	}
	names := make([]string, 0, len(defaults))
	for name := range defaults {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !hasCLIFlag(out, name) {
			out = append(out, name, defaults[name])
		}
	}
	return out
}

// resolveRemoteHost 从拓扑配置解析远端目标主机 ID：
// 显式传 --host 时直接使用；否则若 hostRequired 为真则报错；否则按 componentID 查找部署主机。
func resolveRemoteHost(manifest *topology.Config, hostFlag, componentID string, hostRequired bool) (string, error) {
	hostID := strings.TrimSpace(hostFlag)
	if hostID != "" {
		if manifest != nil && manifest.HostByID(hostID).Name == "" {
			return "", fmt.Errorf("moox.toml 里没有节点 %s", hostID)
		}
		return hostID, nil
	}
	if hostRequired {
		return "", errors.New("--host 必填（moox.toml 里的主机 ID）")
	}
	if componentID != "" && manifest != nil {
		if resolved := strings.TrimSpace(manifest.ComponentHost(componentID)); resolved != "" {
			return resolved, nil
		}
		return "", fmt.Errorf("moox.toml 里没有部署 %s，请用 --host 指定目标主机", componentID)
	}
	if manifest != nil {
		if control := strings.TrimSpace(manifest.ControlHost().Name); control != "" {
			return control, nil
		}
	}
	return "", errors.New("无法从 moox.toml 解析目标主机，请用 --host 指定")
}

// resolveDeployRoot 返回部署根目录（缺省回退 topology.DefaultDeployRoot）。
func resolveDeployRoot(manifest *topology.Config) string {
	if manifest != nil && strings.TrimSpace(manifest.Paths.DeployRoot) != "" {
		return strings.TrimSpace(manifest.Paths.DeployRoot)
	}
	return topology.DefaultDeployRoot
}

// remoteBinaryPath 返回远端部署根下 bin 目录中的可执行文件绝对路径。
func remoteBinaryPath(manifest *topology.Config, binary string) string {
	return path.Join(resolveDeployRoot(manifest), "bin", binary)
}

// remoteConfigPath 返回远端部署根下 config/<component>/<file> 的绝对路径。
func remoteConfigPath(manifest *topology.Config, component, file string) string {
	return path.Join(resolveDeployRoot(manifest), "config", component, file)
}

// execRemoteTool 经 hostRemote 在目标主机上执行远端命令行工具：
// 透传 stdout/stderr 与非零退出码；若目标为只出站主机且 SSH 连不上，hostRemote 会自动附带局域网指引。
func execRemoteTool(ctx context.Context, cmd *cobra.Command, remote *hostRemote, hostID string, argv []string, stdin io.Reader, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := remote.Exec(runCtx, hostID, argv, stdin)
	_, _ = io.WriteString(cmd.OutOrStdout(), result.Stdout)
	_, _ = io.WriteString(cmd.ErrOrStderr(), result.Stderr)
	if err != nil {
		if result.ExitCode != 0 {
			return &hostExitError{code: result.ExitCode}
		}
		return err
	}
	return nil
}

// remoteToolPreview 构造不发 SSH、在本地直接输出的破坏性远端命令预览结构。
func remoteToolPreview(cmd *cobra.Command, action, hostID string, argv []string, note string) error {
	return writePreview(cmd, map[string]any{
		"action":         action,
		"host":           hostID,
		"remote_command": argv,
		"note":           note,
	})
}
