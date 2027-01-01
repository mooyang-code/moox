package bootstrap

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/events"
)

// MigrateFormatSummary 记录 EventBus 数据格式平滑升级的核对与执行结果。
type MigrateFormatSummary struct {
	DataDir         string `json:"data_dir"`
	StoreDir        string `json:"store_dir"`
	AlreadyUpToDate bool   `json:"already_up_to_date"`
	TopologyMatched bool   `json:"topology_matched"`
	OldEventsDigest string `json:"old_events_digest"`
	NewEventsDigest string `json:"new_events_digest"`
	OldFormatDigest string `json:"old_format_digest"`
	NewFormatDigest string `json:"new_format_digest"`
}

// MigrateFormat 在 JetStream 流拓扑完全一致、仅向后兼容事件定义摘要（events）更新时，
// 离线核对并刷新 EventBus 数据目录的 data-format 文件；拓扑变更或格式文件缺失/损坏时一律拒绝。
func MigrateFormat(storeDir string, dryRun bool) (MigrateFormatSummary, error) {
	storeDir = strings.TrimSpace(storeDir)
	if storeDir == "" {
		return MigrateFormatSummary{}, errors.New("EventBus JetStream 存储目录不能为空")
	}
	if !dataformat.DirHasEntries(storeDir) {
		return MigrateFormatSummary{}, fmt.Errorf("EventBus 存储目录 %s 无既有数据，无需迁移", storeDir)
	}
	eventsDigest, err := events.MessagesFormatDigest()
	if err != nil {
		return MigrateFormatSummary{}, fmt.Errorf("计算事件格式摘要失败：%w", err)
	}
	expectedRec, err := dataformat.Build("eventbus", map[string]string{
		dataformat.PartEvents:           eventsDigest,
		dataformat.PartEventBusTopology: events.TopologyFormatDigest(),
	})
	if err != nil {
		return MigrateFormatSummary{}, err
	}

	dataDir := filepath.Dir(storeDir)
	actualRec, err := dataformat.ReadFile(filepath.Join(dataDir, dataformat.FileName))
	if err != nil {
		return MigrateFormatSummary{}, fmt.Errorf("读取既有 eventbus data-format 失败（无法确认旧数据来源，拒绝迁移）：%w", err)
	}
	if actualRec.Component != "eventbus" {
		return MigrateFormatSummary{}, fmt.Errorf("data-format 组件为 %q 而非 eventbus，拒绝迁移", actualRec.Component)
	}
	if actualRec.Parts[dataformat.PartEventBusTopology] != expectedRec.Parts[dataformat.PartEventBusTopology] {
		return MigrateFormatSummary{}, fmt.Errorf("EventBus 流拓扑已变化（实际 %q，期望 %q），不能仅刷新格式文件，请走全新覆盖或重建流",
			actualRec.Parts[dataformat.PartEventBusTopology], expectedRec.Parts[dataformat.PartEventBusTopology])
	}

	summary := MigrateFormatSummary{
		DataDir:         dataDir,
		StoreDir:        storeDir,
		TopologyMatched: true,
		OldEventsDigest: actualRec.Parts[dataformat.PartEvents],
		NewEventsDigest: expectedRec.Parts[dataformat.PartEvents],
		OldFormatDigest: actualRec.Format,
		NewFormatDigest: expectedRec.Format,
	}
	if actualRec.Format == expectedRec.Format {
		summary.AlreadyUpToDate = true
		return summary, nil
	}
	if dryRun {
		return summary, nil
	}
	if err := dataformat.WriteDir(dataDir, expectedRec); err != nil {
		return MigrateFormatSummary{}, fmt.Errorf("刷新 eventbus data-format 失败：%w", err)
	}
	return summary, nil
}
