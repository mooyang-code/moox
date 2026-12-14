package deployscan

import (
	"slices"
	"strings"

	pkgdataformat "github.com/mooyang-code/moox/packages/dataformat"
)

// StorageMetadataRelPath 是 Storage（primary / view）元数据 SQLite 相对组件数据目录的路径。
const StorageMetadataRelPath = "metadata/storage_metadata.db"

// DataPathCheck 描述目标机上判断单个组件是否存在本地数据的单个判据（路径均相对部署根）。
// Kind 取值：
//   - "nonempty_file"：普通文件且大小 > 0
//   - "regular_file"：普通文件存在（允许任意大小）
//   - "nonempty_dir"：目录非空
type DataPathCheck struct {
	Kind string   `json:"kind"`
	Path []string `json:"path"`
}

// StatefulComponentLayout 是单个有状态组件在部署根下的持久化布局清单：
// 由 deployscan、setup/deploy、setup/dataformat 共同消费，消除多处硬编码。
type StatefulComponentLayout struct {
	Component string `json:"component"`
	// SQLiteFile 是业务 SQLite 组件在 data/<component>/ 下的数据库文件名（非单库业务组件为空）。
	SQLiteFile string `json:"-"`
	// FormatPath 是 data-format 文件相对部署根的路径分段。
	FormatPath []string `json:"format_path"`
	// Checks 是判定组件存在本地数据的全部判据（任一满足即视为 has_data）。
	Checks []DataPathCheck `json:"checks"`
}

func sqliteLayout(component, dbFile string) StatefulComponentLayout {
	return StatefulComponentLayout{
		Component:  component,
		SQLiteFile: dbFile,
		FormatPath: []string{"data", component, pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "nonempty_file", Path: []string{"data", component, dbFile}},
		},
	}
}

// statefulComponentLayouts 按固定顺序列出全部 13 个有状态组件的持久化布局清单。
// host-gateway、host-agent、egress-proxy、collector-stream 无需要保留的持久化状态，不在此列。
var statefulComponentLayouts = []StatefulComponentLayout{
	sqliteLayout("admin", "admin.db"),
	sqliteLayout("monitor", "monitor.db"),
	sqliteLayout("collector", "moox_collector.db"),
	sqliteLayout("factor-mgr", "factor.db"),
	sqliteLayout("archive-mgr", "archive.db"),
	sqliteLayout("strategy", "strategy.sqlite"),
	sqliteLayout("trade", "moox_trade.db"),
	{
		Component:  "storage-primary",
		FormatPath: []string{"data", "storage-primary", pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "nonempty_file", Path: append([]string{"data", "storage-primary"}, strings.Split(StorageMetadataRelPath, "/")...)},
			{Kind: "regular_file", Path: []string{"data", "storage-primary", "pebble", "storage-primary", "CURRENT"}},
			{Kind: "regular_file", Path: []string{"data", "storage-primary", "pebble", "CURRENT"}},
		},
	},
	{
		Component:  "storage-view",
		FormatPath: []string{"data", "storage-view", pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "nonempty_dir", Path: []string{"data", "storage-view", "view-indexes"}},
		},
	},
	{
		Component:  "eventbus",
		FormatPath: []string{"data", "eventbus", pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "nonempty_dir", Path: []string{"data", "eventbus", "jetstream"}},
		},
	},
	{
		Component:  "factor-engine",
		FormatPath: []string{"data", "factor-engine", pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "regular_file", Path: []string{"data", "factor-engine", "seriesstore", "CURRENT"}},
			{Kind: "regular_file", Path: []string{"data", "factor-engine", "engine", "watermarks.json"}},
			{Kind: "regular_file", Path: []string{"data", "factor-engine", "engine", "param_cache.json"}},
			{Kind: "regular_file", Path: []string{"data", "factor-engine", "engine", "lifecycle.json"}},
			{Kind: "nonempty_dir", Path: []string{"data", "factor-engine", "gap"}},
		},
	},
	{
		Component:  "archive-worker",
		FormatPath: []string{"archive", ".state", pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "nonempty_file", Path: []string{"archive", ".state", "staging.db"}},
		},
	},
	{
		Component:  "logcenter",
		FormatPath: []string{"data", "logcenter", pkgdataformat.FileName},
		Checks: []DataPathCheck{
			{Kind: "nonempty_dir", Path: []string{"data", "logcenter", "partitions"}},
		},
	},
}

// StatefulLayouts 返回全部有状态组件的布局清单副本（供 inspect.py 等消费）。
func StatefulLayouts() []StatefulComponentLayout {
	out := make([]StatefulComponentLayout, len(statefulComponentLayouts))
	for i, item := range statefulComponentLayouts {
		checks := make([]DataPathCheck, len(item.Checks))
		for j, check := range item.Checks {
			checks[j] = DataPathCheck{Kind: check.Kind, Path: slices.Clone(check.Path)}
		}
		out[i] = StatefulComponentLayout{
			Component:  item.Component,
			SQLiteFile: item.SQLiteFile,
			FormatPath: slices.Clone(item.FormatPath),
			Checks:     checks,
		}
	}
	return out
}

// StatefulComponents 返回全部 13 个参与数据格式比对的有状态组件 ID 列表（副本）。
func StatefulComponents() []string {
	out := make([]string, len(statefulComponentLayouts))
	for i, item := range statefulComponentLayouts {
		out[i] = item.Component
	}
	return out
}

// SQLiteFile 返回业务 SQLite 组件在 data/<component>/ 下的数据库文件名。
func SQLiteFile(component string) (string, bool) {
	for _, item := range statefulComponentLayouts {
		if item.Component == component && item.SQLiteFile != "" {
			return item.SQLiteFile, true
		}
	}
	return "", false
}
