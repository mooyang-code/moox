package topology

import (
	"os"
	"path/filepath"
	"strings"
)

// ConfigEnv 允许通过环境变量全局指定 moox.toml 路径，优先级高于当前目录与用户级默认配置。
const ConfigEnv = "MOOX_CONFIG"

// ConfigPathSource 表示 moox.toml 路径的解析来源。
type ConfigPathSource string

const (
	ConfigSourceFlag    ConfigPathSource = "flag"
	ConfigSourceEnv     ConfigPathSource = "env"
	ConfigSourceCWD     ConfigPathSource = "cwd"
	ConfigSourceGlobal  ConfigPathSource = "global"
	ConfigSourceDefault ConfigPathSource = "default"
)

// ResolvedConfigPath 描述一次配置路径解析结果。
type ResolvedConfigPath struct {
	Path   string           `json:"path"`
	Source ConfigPathSource `json:"source"`
	Exists bool             `json:"exists"`
}

// DefaultUserConfigDir 返回本机用户级 MooX 配置目录（~/.config/moox）。
func DefaultUserConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "moox"), nil
}

// DefaultUserConfigPath 返回本机用户级默认拓扑文件路径（~/.config/moox/moox.toml）。
func DefaultUserConfigPath() (string, error) {
	dir, err := DefaultUserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, FileName), nil
}

// ResolveConfig 按「显式参数 > $MOOX_CONFIG > 当前目录 ./moox.toml > 用户级 ~/.config/moox/moox.toml」解析配置路径。
// 当显式参数或 $MOOX_CONFIG 非空时严格使用该路径，不静默回退到其他目录；
// 两者均为空且当前目录与用户级目录都不存在 moox.toml 时，返回用户级默认路径（Exists=false）。
func ResolveConfig(explicit string) (ResolvedConfigPath, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return inspectResolvedPath(trimmed, ConfigSourceFlag)
	}
	if envPath := strings.TrimSpace(os.Getenv(ConfigEnv)); envPath != "" {
		return inspectResolvedPath(envPath, ConfigSourceEnv)
	}
	cwdPath := "./" + FileName
	if pathExistsLstat(cwdPath) {
		return inspectResolvedPath(cwdPath, ConfigSourceCWD)
	}
	globalPath, err := DefaultUserConfigPath()
	if err != nil {
		return inspectResolvedPath(cwdPath, ConfigSourceDefault)
	}
	if pathExistsLstat(globalPath) {
		return inspectResolvedPath(globalPath, ConfigSourceGlobal)
	}
	return inspectResolvedPath(globalPath, ConfigSourceDefault)
}

// ResolveConfigPath 返回解析后的 moox.toml 绝对路径。
func ResolveConfigPath(explicit string) (string, error) {
	resolved, err := ResolveConfig(explicit)
	if err != nil {
		return "", err
	}
	return resolved.Path, nil
}

// ResolveInitOutputPath 解析 config init 的输出路径：显式 --output > $MOOX_CONFIG > 用户级 ~/.config/moox/moox.toml。
func ResolveInitOutputPath(explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return filepath.Abs(trimmed)
	}
	if envPath := strings.TrimSpace(os.Getenv(ConfigEnv)); envPath != "" {
		return filepath.Abs(envPath)
	}
	return DefaultUserConfigPath()
}

func pathExistsLstat(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func inspectResolvedPath(raw string, source ConfigPathSource) (ResolvedConfigPath, error) {
	abs, err := filepath.Abs(raw)
	if err != nil {
		return ResolvedConfigPath{}, err
	}
	return ResolvedConfigPath{
		Path:   abs,
		Source: source,
		Exists: pathExistsLstat(abs),
	}, nil
}
