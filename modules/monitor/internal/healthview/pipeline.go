package healthview

import (
	"strings"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/observability"
	pb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/report"
)

// klineVerdict 是一项 K 线新鲜度检查上一轮的结论。
type klineVerdict struct{ status, reason, rawError string }

// klineFreshnessVerdicts 从检查表里取出各采集数据集的 K 线新鲜度结论，按（空间，数据集，周期）索引；
// 采集任务清单那条（kline_freshness:task_result_inventory）不是某个数据集的结论，不收。
func klineFreshnessVerdicts(rows []domain.Check) map[string]klineVerdict {
	out := map[string]klineVerdict{}
	for _, row := range rows {
		parts := strings.Split(row.CheckID, ":")
		if len(parts) < 4 || parts[0] != "kline_freshness" {
			continue
		}
		spaceID, datasetID, freq := parts[1], strings.Join(parts[2:len(parts)-1], ":"), parts[len(parts)-1]
		out[datasetScope(spaceID, datasetID, freq)] = klineVerdict{status: row.Status, reason: row.Reason, rawError: row.RawError}
	}
	return out
}

func canonicalBarFrequency(freq string) string {
	bar, err := frequency.ParseBar(freq)
	if err != nil {
		return strings.TrimSpace(freq)
	}
	return bar.String()
}

func datasetScope(spaceID, datasetID, freq string) string {
	return spaceID + "\x00" + datasetID + "\x00" + canonicalBarFrequency(freq)
}

// projectPipeline 投影数据链路的各环节。采集类数据集的入库、视图两行只展示事实，状态取对应的 K 线新鲜度检查结论
// （verdicts，来自上一轮评估）：补历史、休市这些特例只在 K 线新鲜度一侧判，页面不会一边标红、告警一边说正常。
// 读不到那条检查（清单未知、本轮没评估过）时沿用按指标算出的状态。
func projectPipeline(facts observability.Overview, verdicts map[string]klineVerdict) []*pb.HealthPipelineStage {
	definitions := []struct {
		id         string
		components []string
	}{
		{"collection", []string{"collector"}},
		// 入库与视图分成两个环节：入库是 Storage 写入水位，视图是 View 提交水位，同一数据可能一边正常一边落后。
		{"storage", []string{"storage-primary"}},
		{"view", []string{"storage-view"}},
		{"factor", []string{"factor-mgr"}},
		{"strategy", []string{"strategy"}},
		{"trade", []string{"trade"}},
	}
	producerStage := map[string]string{"collector": "collection", "storage": "storage", "storage_view": "view", "factor": "factor", "strategy": "strategy", "trade": "trade"}
	storageScopes := make(map[string]bool)
	// 入库、视图两行的 DatasetID 都是同一个数据集的 ID（View 的指标按它所属的数据集打标签），所以两行与
	// kline_freshness: 那条检查对得上同一个键。
	key := func(item observability.DatasetFrequencyStatus) string {
		return datasetScope(item.SpaceID, item.DatasetID, item.Freq)
	}
	for _, item := range facts.Datasets {
		if item.Producer == "storage" {
			storageScopes[key(item)] = true
		}
	}
	var out []*pb.HealthPipelineStage
	for _, definition := range definitions {
		stage := &pb.HealthPipelineStage{Id: definition.id, Status: "disabled"}
		expected := false
		var names []string
		for _, id := range definition.components {
			names = append(names, componentName(facts, id))
			for _, service := range facts.Services {
				if service.ServiceName == id && service.Enabled {
					status := domain.HealthStatus(service.Status)
					if !expected || report.HealthStatusRank(status) > report.HealthStatusRank(stage.Status) {
						stage.Status = status
					}
					expected = true
				}
			}
		}
		if !facts.TopologyKnown {
			stage.Status = "unknown"
		}
		stage.Name = strings.Join(names, " / ")
		for _, item := range facts.Datasets {
			if producerStage[item.Producer] != definition.id {
				continue
			}
			if item.Producer == "collector" && storageScopes[key(item)] {
				continue
			}
			dataset := projectDataset(item)
			if verdict, ok := verdicts[key(item)]; ok && collectionProducer(item.Producer) {
				applyKlineVerdict(dataset, verdict)
			}
			stage.Datasets = append(stage.Datasets, dataset)
			if report.HealthStatusRank(dataset.Status) > report.HealthStatusRank(stage.Status) {
				stage.Status = dataset.Status
			}
		}
		if facts.TopologyKnown && !expected {
			stage.Status = "disabled"
		}
		out = append(out, stage)
	}
	return out
}

// collectionProducer 报告这个生产者的数据集行可能是采集类数据集：采集、入库、视图三行说的是同一份 K 线，
// 结论都取 K 线新鲜度检查。有那条检查才会套用，所以因子、策略的行不受影响。
func collectionProducer(producer string) bool {
	return producer == "collector" || producer == "storage" || producer == "storage_view"
}

// applyKlineVerdict 把 K 线新鲜度检查的结论写到数据集行上，水位、延迟、等待根数这些事实保持原样。
// late_confirmed 是“这一根确认迟到了”的判定而不是事实（页面按它把预期 K 线、到达两列标红），
// 结论不是失败时一并清掉：补历史追赶中、源站正常的发布延迟内，不能一边说正常一边标红。
func applyKlineVerdict(dataset *pb.HealthDataset, verdict klineVerdict) {
	dataset.Status = domain.HealthStatus(verdict.status)
	dataset.Reason = ChineseReason(verdict.reason)
	dataset.RawError = unhealthyRaw(dataset.Status, verdict.reason, verdict.rawError)
	dataset.LateConfirmed = dataset.LateConfirmed && verdict.status == domain.CheckStatusDown
}

func projectDataset(item observability.DatasetFrequencyStatus) *pb.HealthDataset {
	status := domain.HealthStatus(item.Status)
	return &pb.HealthDataset{
		Producer: item.Producer, SpaceId: item.SpaceID, DatasetId: item.DatasetID, DisplayName: item.DisplayName, Frequency: item.Freq,
		Status: status, Reason: ChineseReason(item.Reason), RawError: unhealthyRaw(status, item.Reason, ""),
		InputWatermarkAt: dataTimeText(item.InputWatermarkAt), OutputWatermarkAt: dataTimeText(item.OutputWatermarkAt),
		LastSuccessAt: stamp(item.LastSuccessAt), LastRunAt: stamp(item.LastRunAt), LastReportedAt: stamp(item.LastReportedAt),
		LatestBarCloseAt: stamp(item.LatestBarClose), ArrivedAt: stamp(item.OutputArrivedAt),
		DelaySeconds: item.DelaySeconds, DelayKnown: item.DelayKnown,
		ExpectedBarAt: dataTimeText(item.ExpectedBarAt), ExpectedBarCloseAt: stamp(item.ExpectedBarClose),
		WaitingBars: int32(item.WaitingBars), WaitingSince: stamp(item.WaitingSince), OverdueSeconds: item.OverdueSeconds,
		LateConfirmed:        item.LateConfirmed,
		LatenessLimitSeconds: item.LatenessLimitSeconds, ClockIssue: item.ClockIssue, Timezone: item.Timezone,
	}
}
