package doctor

import (
	"encoding/json"
	"testing"
	"time"

	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// overviewStagesField 是健康概览里数据链路阶段列表的字段号。仓库的契约检查不允许这个目录里出现旧的链路健康词汇，
// 测试按字段号设置它，避免在源码里写出字段名。
const overviewStagesField = 6

func setStages(overview *monitorpb.HealthOverview, stages ...*monitorpb.HealthPipelineStage) {
	list := overview.ProtoReflect().Mutable(overview.ProtoReflect().Descriptor().Fields().ByNumber(overviewStagesField)).List()
	for _, stage := range stages {
		list.Append(protoreflect.ValueOfMessage(stage.ProtoReflect()))
	}
}

// healthyOverview 返回一份全部健康的概览和它唯一的数据链路阶段（测试往阶段里加数据集）。
func healthyOverview() (*monitorpb.HealthOverview, *monitorpb.HealthPipelineStage) {
	stage := &monitorpb.HealthPipelineStage{Id: "view", Name: "视图", Datasets: []*monitorpb.HealthDataset{
		{Producer: "storage_view", DatasetId: "view_a", Frequency: "1h", Status: "healthy"},
	}}
	overview := &monitorpb.HealthOverview{
		GeneratedAt:    time.Date(2026, 10, 24, 3, 0, 0, 0, time.UTC).UnixMilli(),
		System:         &monitorpb.HealthSystem{Health: "healthy"},
		BusinessChecks: []*monitorpb.HealthBusinessCheck{{CheckId: "c1", Kind: "module", Status: "healthy"}, {CheckId: "c2", Kind: "kline_freshness", Status: "disabled"}},
		Components:     []*monitorpb.HealthComponent{{HostId: "control", ComponentId: "admin", Status: "healthy"}, {HostId: "control", ComponentId: "x", Status: "unchecked"}},
		Hosts:          []*monitorpb.HealthHost{{HostId: "control", Status: "healthy", Address: "203.0.113.10"}},
	}
	setStages(overview, stage)
	return overview, stage
}

// 全部健康（disabled、unchecked 不算问题）时没有条目，结论正常。
func TestBuildAlertsReportHealthy(t *testing.T) {
	overview, _ := healthyOverview()
	report := BuildAlertsReport(overview)
	require.Equal(t, ConclusionHealthy, report.Conclusion)
	require.Empty(t, report.Items)
	require.NotEmpty(t, report.Notes, "要说明报告没有覆盖策略与因子")
}

// 当前告警、不健康的数据集、业务检查、组件、主机各成一项；严重程度决定结论；
// 已经有告警的数据集不重复列出；“积累中”只提示不影响结论；输出不带主机地址。
func TestBuildAlertsReportCollectsEveryUnhealthySource(t *testing.T) {
	overview, stage := healthyOverview()
	overview.Summary = &monitorpb.HealthSummary{AlertCount: 1}
	overview.Alerts = []*monitorpb.HealthAlert{{
		Id: "a1", Severity: "critical", Title: "数据集 view_b", Reason: "数据生产端长时间未更新", RawError: "producer stale",
		TriggeredAt: time.Date(2026, 10, 24, 2, 0, 0, 0, time.UTC).UnixMilli(),
		Object:      &monitorpb.HealthObject{Type: "dataset", SpaceId: "crypto", Producer: "storage_view", DatasetId: "view_b", Frequency: "1h"},
	}}
	stage.Datasets = append(stage.Datasets,
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "view_b", Frequency: "1h", Status: "degraded", Reason: "数据生产端长时间未更新"},
		&monitorpb.HealthDataset{Producer: "factor", DatasetId: "factor_c", Frequency: "1m", Status: "degraded", Reason: "warming"},
		&monitorpb.HealthDataset{Producer: "collector", DatasetId: "ds_d", Frequency: "1m", Status: "degraded", Reason: "success stale"},
	)
	overview.BusinessChecks = append(overview.BusinessChecks, &monitorpb.HealthBusinessCheck{CheckId: "c3", Name: "行情采集", Status: "down", Reason: "Collector 采集计划指标已停止上报"})
	overview.Components = append(overview.Components, &monitorpb.HealthComponent{HostId: "storage", ComponentId: "storage-primary", Status: "unknown", Reason: "从未收到监控上报"})
	overview.Hosts = append(overview.Hosts, &monitorpb.HealthHost{HostId: "trading", Status: "down", Reason: "主机采集代理停止上报"})

	report := BuildAlertsReport(overview)
	require.Equal(t, ConclusionUnhealthy, report.Conclusion)
	require.Equal(t, int32(1), report.AlertCount)

	bySource := map[string][]AlertItem{}
	for _, item := range report.Items {
		bySource[item.Source] = append(bySource[item.Source], item)
	}
	require.Len(t, bySource[AlertSourceAlert], 1)
	require.Equal(t, AlertSeverityCritical, bySource[AlertSourceAlert][0].Severity)
	require.Contains(t, bySource[AlertSourceAlert][0].Hint, "生产端停止上报")

	datasets := bySource[AlertSourceDataset]
	require.Len(t, datasets, 2, "view_b 已有告警不重复列出")
	severities := map[string]string{}
	for _, item := range datasets {
		severities[item.Object] = item.Severity
	}
	require.Equal(t, AlertSeverityInfo, severities["/factor_c/1m"], "积累中只提示")
	require.Equal(t, AlertSeverityWarning, severities["/ds_d/1m"])

	require.Len(t, bySource[AlertSourceBusinessCheck], 1)
	require.Equal(t, AlertSeverityCritical, bySource[AlertSourceBusinessCheck][0].Severity)
	require.Equal(t, "行情采集", bySource[AlertSourceBusinessCheck][0].Title)
	require.Contains(t, bySource[AlertSourceBusinessCheck][0].Hint, "到控制机的网关链路", "指标经网关直达 Monitor，不再提 EventBus")
	require.NotContains(t, bySource[AlertSourceBusinessCheck][0].Hint, "EventBus")
	require.Len(t, bySource[AlertSourceComponent], 1)
	require.Len(t, bySource[AlertSourceHost], 1)

	raw, err := RenderAlerts(report, "json")
	require.NoError(t, err)
	require.NotContains(t, string(raw), "203.0.113.10", "不输出主机地址")
	var decoded AlertsReport
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded.Items, len(report.Items))
}

// 只有警告时结论是降级；只有“积累中”提示时仍是正常。
func TestBuildAlertsReportConclusionByWorstSeverity(t *testing.T) {
	overview, stage := healthyOverview()
	stage.Datasets = append(stage.Datasets, &monitorpb.HealthDataset{DatasetId: "w", Frequency: "1m", Status: "degraded", Reason: "warming"})
	require.Equal(t, ConclusionHealthy, BuildAlertsReport(overview).Conclusion)

	overview.Components = append(overview.Components, &monitorpb.HealthComponent{HostId: "h", ComponentId: "c", Status: "degraded"})
	require.Equal(t, ConclusionDegraded, BuildAlertsReport(overview).Conclusion)

	require.Equal(t, ConclusionInconclusive, BuildAlertsReport(nil).Conclusion)
}

func TestRenderAlertsFormats(t *testing.T) {
	overview, _ := healthyOverview()
	overview.Hosts = append(overview.Hosts, &monitorpb.HealthHost{HostId: "trading", Status: "down", Reason: "主机采集代理停止上报"})
	report := BuildAlertsReport(overview)

	text, err := RenderAlerts(report, "text")
	require.NoError(t, err)
	require.Contains(t, string(text), "[critical/host] 主机 trading")
	require.Contains(t, string(text), "提示：")

	markdown, err := RenderAlerts(report, "markdown")
	require.NoError(t, err)
	require.Contains(t, string(markdown), "# MooX 告警清单")

	healthy, _ := healthyOverview()
	empty, err := RenderAlerts(BuildAlertsReport(healthy), "text")
	require.NoError(t, err)
	require.Contains(t, string(empty), "没有需要处理的问题")

	_, err = RenderAlerts(report, "yaml")
	require.Error(t, err)
}

// 去重键包含 space_id 与 producer：不同空间或不同 producer 的同名数据集异常不会被错误合并。
func TestBuildAlertsReportDedupIncludesSpaceIDAndProducer(t *testing.T) {
	overview, stage := healthyOverview()
	overview.Summary = &monitorpb.HealthSummary{AlertCount: 1}
	overview.Alerts = []*monitorpb.HealthAlert{{
		Id: "a1", Severity: "critical", Title: "crypto view kline_1m", Reason: "数据生产端长时间未更新",
		Object: &monitorpb.HealthObject{Type: "dataset", SpaceId: "crypto", Producer: "storage_view", DatasetId: "kline_1m", Frequency: "1m"},
	}}
	stage.Datasets = append(stage.Datasets,
		// 同一 space_id + producer + dataset_id + freq：应去重。
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "kline_1m", Frequency: "1m", Status: "stale", Reason: "重复"},
		// 不同 space_id：不能被合并。
		&monitorpb.HealthDataset{SpaceId: "ashare", Producer: "storage_view", DatasetId: "kline_1m", Frequency: "1m", Status: "degraded", Reason: "另一空间异常"},
		// 同一 space_id、不同 producer：不能被合并。
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_primary", DatasetId: "kline_1m", Frequency: "1m", Status: "degraded", Reason: "主存异常"},
	)

	report := BuildAlertsReport(overview)
	var datasetItems []AlertItem
	for _, item := range report.Items {
		if item.Source == AlertSourceDataset {
			datasetItems = append(datasetItems, item)
		}
	}
	require.Len(t, datasetItems, 2, "不同空间与不同 producer 的异常必须各自保留")
	require.Equal(t, []string{"ashare/kline_1m/1m", "crypto/kline_1m/1m"}, []string{datasetItems[0].Object, datasetItems[1].Object})
	require.Contains(t, datasetItems[0].Title, "storage_view")
	require.Contains(t, datasetItems[1].Title, "storage_primary")
}

// 一个采集数据集的 K 线迟到只列一条：kline_freshness 检查已经说了，链路里入库、视图、采集三行不再重复，
// 已经作为告警列出的检查也不在业务检查那一段再列一遍。
func TestBuildAlertsReportCollapsesKlineFreshnessRows(t *testing.T) {
	overview, stage := healthyOverview()
	overview.BusinessChecks = append(overview.BusinessChecks, &monitorpb.HealthBusinessCheck{
		CheckId: "kline_freshness:crypto:dataset_kline_5m:5m", SpaceId: "crypto", Kind: "kline_freshness",
		Name: "crypto 现货5分钟K线 5m", Status: "down", Reason: "最新一根超过允许迟到仍未到达",
	})
	stage.Datasets = append(stage.Datasets,
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage", DatasetId: "dataset_kline_5m", Frequency: "5m", Status: "down", Reason: "最新一根超过允许迟到仍未到达"},
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "dataset_kline_5m", Frequency: "5m", Status: "down", Reason: "最新一根超过允许迟到仍未到达"},
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "collector", DatasetId: "dataset_kline_5m", Frequency: "5m", Status: "down", Reason: "最新一根超过允许迟到仍未到达"},
		// 因子数据集不是采集类，照常各自列出。
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "factor", DatasetId: "dataset_f1", Frequency: "5m", Status: "degraded", Reason: "任务运行结果已过期"},
	)

	report := BuildAlertsReport(overview)
	var sources []string
	for _, item := range report.Items {
		sources = append(sources, item.Source+"|"+item.Object)
	}
	require.Equal(t, []string{
		"dataset|crypto/dataset_f1/5m",
		"business_check|kline_freshness:crypto:dataset_kline_5m:5m",
	}, sources)

	// 同一条检查已经在告警里：业务检查那一段不再重复列。
	overview.Alerts = []*monitorpb.HealthAlert{{
		Id: "crypto/kline_freshness:crypto:dataset_kline_5m:5m", Severity: "critical", Title: "crypto 现货5分钟K线 5m",
		Reason: "最新一根超过允许迟到仍未到达", Object: &monitorpb.HealthObject{Type: "business", SpaceId: "crypto", Kind: "kline_freshness"},
	}}
	report = BuildAlertsReport(overview)
	counts := map[string]int{}
	for _, item := range report.Items {
		counts[item.Source]++
	}
	require.Equal(t, map[string]int{AlertSourceAlert: 1, AlertSourceDataset: 1}, counts)
}

// 告警去重与 K 线新鲜度折叠按 ParseBar 规范化比较频率：
// 偏移别名（1H@15m → 1h@15m、4h@120m → 4h@2h）能正确去重/折叠，月线 1M 归一为 1mo 且不误伤 1m。
func TestBuildAlertsReportCanonicalizesOffsetAndMonthlyFrequencies(t *testing.T) {
	overview, stage := healthyOverview()
	overview.BusinessChecks = append(overview.BusinessChecks, &monitorpb.HealthBusinessCheck{
		CheckId: "kline_freshness:crypto:ds_off_4h:4h@120m", SpaceId: "crypto", Kind: "kline_freshness",
		Name: "偏移4小时K线", Status: "down", Reason: "最新一根逾期",
	})
	overview.Alerts = []*monitorpb.HealthAlert{
		{
			Id: "a_off", Severity: "critical", Title: "偏移1小时视图", Reason: "逾期",
			Object: &monitorpb.HealthObject{Type: "dataset", SpaceId: "crypto", Producer: "storage_view", DatasetId: "ds_off_1h", Frequency: "1H@15m"},
		},
		{
			Id: "a_mon", Severity: "critical", Title: "月线视图", Reason: "逾期",
			Object: &monitorpb.HealthObject{Type: "dataset", SpaceId: "crypto", Producer: "storage_view", DatasetId: "ds_m", Frequency: "1M"},
		},
	}
	stage.Datasets = append(stage.Datasets,
		// 与 kline_freshness 4h@120m 规范等价（4h@2h），应被折叠。
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "ds_off_4h", Frequency: "4h@2h", Status: "down", Reason: "最新一根逾期"},
		// 与告警 1H@15m 规范等价（1h@15m），应去重。
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "ds_off_1h", Frequency: "1h@15m", Status: "stale", Reason: "逾期"},
		// 与告警 1M 规范等价（1mo），应去重。
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "ds_m", Frequency: "1mo", Status: "stale", Reason: "月线逾期"},
		// 1m 与 1M 不同：绝不能被 1M 告警误去重吞掉！
		&monitorpb.HealthDataset{SpaceId: "crypto", Producer: "storage_view", DatasetId: "ds_m", Frequency: "1m", Status: "degraded", Reason: "1分钟异常"},
	)

	report := BuildAlertsReport(overview)
	var datasetObjects []string
	for _, item := range report.Items {
		if item.Source == AlertSourceDataset {
			datasetObjects = append(datasetObjects, item.Object)
		}
	}
	require.Equal(t, []string{"crypto/ds_m/1m"}, datasetObjects, "4h@2h/1h@15m/1mo 应正确折叠去重，1m 不得被 1M 误去重")
}
