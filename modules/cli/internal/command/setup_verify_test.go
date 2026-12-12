package command

import (
	"context"
	"errors"
	"testing"
	"time"

	doctorcli "github.com/mooyang-code/moox/modules/cli/internal/doctor"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/verify"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

type fakeVerifySource struct {
	reads int
	ready int
}

func (s *fakeVerifySource) read(_ context.Context, baseline map[string]int64) (verify.Input, error) {
	s.reads++
	in := verify.Input{Now: time.Now(), HasPlan: s.reads >= s.ready}
	in.Datasets = []verify.Dataset{{ID: "d", Registered: s.reads >= s.ready, Frequency: "1m", Expected: 10}}
	in.Factors = []verify.Factor{{TaskID: "f", Frequency: "1m", LastPeriod: int64(s.reads), Baseline: baseline["f"], SourceEnabled: true}}
	in.FactorDeployed = true
	return in, nil
}

func TestRunSetupVerifyWaitsUntilDataArrives(t *testing.T) {
	source := &fakeVerifySource{ready: 3}
	checks, err := runSetupVerify(context.Background(), source, time.Second, time.Millisecond)
	require.NoError(t, err)
	require.True(t, verify.Settled(checks))
	require.Equal(t, verify.Pass, checks[1].Status)
	require.Equal(t, verify.Pass, checks[2].Status)
}

func TestRunSetupVerifyFailsAfterTimeout(t *testing.T) {
	source := &fakeVerifySource{ready: 1 << 30}
	checks, err := runSetupVerify(context.Background(), source, 5*time.Millisecond, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, verify.Fail, checks[0].Status)
}

type flakyVerifySource struct {
	fakeVerifySource
	failures int
}

func (s *flakyVerifySource) read(ctx context.Context, baseline map[string]int64) (verify.Input, error) {
	if s.failures > 0 {
		s.failures--
		return verify.Input{}, errors.New("connection reset")
	}
	return s.fakeVerifySource.read(ctx, baseline)
}

type alertingVerifySource struct {
	fakeVerifySource
	alerts []string
}

func (s *alertingVerifySource) read(ctx context.Context, baseline map[string]int64) (verify.Input, error) {
	in, err := s.fakeVerifySource.read(ctx, baseline)
	in.CriticalAlerts = s.alerts
	return in, err
}

// 数据都到了但 Monitor 还有 critical 告警时，不能算装好。
func TestRunSetupVerifyFailsWhenMonitorKeepsCriticalAlerts(t *testing.T) {
	source := &alertingVerifySource{alerts: []string{"storage host-agent 健康检查超时"}}
	checks, err := runSetupVerify(context.Background(), source, 5*time.Millisecond, time.Millisecond)
	require.NoError(t, err)
	last := checks[len(checks)-1]
	require.Equal(t, "monitor", last.Name)
	require.Equal(t, verify.Fail, last.Status)
	require.Equal(t, verify.CodeMonitorUnhealthy, last.Code)
	require.Contains(t, last.Detail, "host-agent")
}

type flappingVerifySource struct {
	alertingVerifySource
	reads int
}

// 第一轮之后交替出现告警：碰巧干净的一轮不能算通过。
func (s *flappingVerifySource) read(ctx context.Context, baseline map[string]int64) (verify.Input, error) {
	s.reads++
	s.alerts = nil
	if s.reads%2 == 0 {
		s.alerts = []string{"storage host-agent 反复退出"}
	}
	return s.alertingVerifySource.read(ctx, baseline)
}

func TestRunSetupVerifyRequiresConsecutivePasses(t *testing.T) {
	source := &flappingVerifySource{}
	checks, err := runSetupVerify(context.Background(), source, 20*time.Millisecond, time.Millisecond)
	require.NoError(t, err)
	require.False(t, verify.Settled(checks) && checks[len(checks)-1].Status == verify.Pass && source.reads < 4)
	require.Greater(t, source.reads, 4)
}

func TestCriticalAlertLinesCountEachComponentOnce(t *testing.T) {
	lines := criticalAlertLines([]doctorcli.AlertItem{
		{Source: doctorcli.AlertSourceAlert, Severity: doctorcli.AlertSeverityCritical, Object: "component/storage/host-agent", Title: "健康检查超时"},
		{Source: doctorcli.AlertSourceComponent, Severity: doctorcli.AlertSeverityCritical, Object: "storage/host-agent", Title: "storage / host-agent"},
		{Source: doctorcli.AlertSourceComponent, Severity: doctorcli.AlertSeverityWarning, Object: "storage/storage-view", Title: "storage / storage-view"},
		{Source: doctorcli.AlertSourceHost, Severity: doctorcli.AlertSeverityCritical, Object: "trading", Title: "主机 trading"},
	})
	require.Equal(t, []string{"storage/host-agent storage / host-agent", "trading 主机 trading"}, lines)
}

// 组件状态项不是 critical 时，它的 critical 告警（例如 reporter: 停止上报）不能被去重丢掉。
func TestCriticalAlertLinesKeepCriticalAlertOfWarningComponent(t *testing.T) {
	lines := criticalAlertLines([]doctorcli.AlertItem{
		{Source: doctorcli.AlertSourceAlert, Severity: doctorcli.AlertSeverityCritical, Object: "component/storage/host-agent", Title: "停止上报"},
		{Source: doctorcli.AlertSourceComponent, Severity: doctorcli.AlertSeverityWarning, Object: "storage/host-agent", Title: "storage / host-agent"},
	})
	require.Equal(t, []string{"component/storage/host-agent 停止上报"}, lines)
}

// 已启用的部署从没上报或停止上报时 Monitor 把组件记为 down：验收看到 critical，不能算装好。
func TestSetupVerifyFailsOnSilentComponents(t *testing.T) {
	for _, reason := range []string{"从未收到监控上报", "监控上报已中断"} {
		overview := &monitorpb.HealthOverview{Components: []*monitorpb.HealthComponent{
			{HostId: "storage", ComponentId: "storage-view", Status: "down", Reason: reason},
			{HostId: "storage", ComponentId: "storage-primary", Status: "disabled", Reason: "部署已停用"},
		}}
		lines := criticalAlertLines(doctorcli.BuildAlertsReport(overview).Items)
		require.Len(t, lines, 1, reason)
		require.Contains(t, lines[0], "storage-view")
	}
}

// 不配币安只读 Key 的全新安装：Monitor 把这一项报成 warning 告警和 degraded 业务检查，验收不把它当成故障。
func TestCriticalAlertLinesSkipReadonlyKeyMissing(t *testing.T) {
	overview := &monitorpb.HealthOverview{
		Alerts: []*monitorpb.HealthAlert{
			{Id: "mooxsys/attention:collector:delist_readonly_key_missing", Severity: "warning", Title: "下架检测缺少币安只读 Key",
				Object: &monitorpb.HealthObject{Type: "business", Kind: "attention", ComponentId: "collector", AttentionKind: "delist_readonly_key_missing"}},
			{Id: "mooxsys/attention:collector:delist_source_failed", Severity: "critical", Title: "下架检测来源连续失败",
				Object: &monitorpb.HealthObject{Type: "business", Kind: "attention", ComponentId: "collector", AttentionKind: "delist_source_failed"}},
		},
		BusinessChecks: []*monitorpb.HealthBusinessCheck{
			{CheckId: "attention:collector:delist_readonly_key_missing", Name: "下架检测缺少币安只读 Key", Status: "degraded"},
		},
	}
	lines := criticalAlertLines(doctorcli.BuildAlertsReport(overview).Items)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "下架检测来源连续失败")
}

func TestSetupVerifyMonitorErrorKeepsOtherChecks(t *testing.T) {
	checks := verify.Evaluate(verify.Input{Now: time.Now(), MonitorError: "connection refused"})
	last := checks[len(checks)-1]
	require.Equal(t, verify.Wait, last.Status)
	require.Equal(t, verify.CodeMonitorUnreadable, last.Code)
	require.Contains(t, last.Detail, "读不到 Monitor")
}

func TestSetupVerifyListsOnlyTheFirstAlerts(t *testing.T) {
	alerts := []string{"a", "b", "c", "d", "e", "f", "g"}
	checks := verify.Evaluate(verify.Input{Now: time.Now(), CriticalAlerts: alerts})
	detail := checks[len(checks)-1].Detail
	require.Contains(t, detail, "共 7 项")
	require.NotContains(t, detail, "f")
}

func TestRunSetupVerifySurvivesTransientReadErrors(t *testing.T) {
	source := &flakyVerifySource{fakeVerifySource: fakeVerifySource{ready: 1}, failures: 2}
	checks, err := runSetupVerify(context.Background(), source, time.Second, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, verify.Pass, checks[2].Status, "基准要在第一次读成功时取")
	source = &flakyVerifySource{failures: 1 << 30}
	checks, err = runSetupVerify(context.Background(), source, 5*time.Millisecond, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, verify.CodeReadFailed, checks[0].Code)
	require.Equal(t, verify.Fail, checks[0].Status)
}

// fakeVerifyGateway 按线上的形状回答：视图 ID 带类型和频率，数据集 ID 不带。
type fakeVerifyGateway struct {
	strategy      *strategypb.ListStrategyInstancesRsp
	strategySpace *string
	factors       *factorpb.ListFactorTasksRsp
	tasksDisabled bool
	seeds         []*collectorpb.HistorySeed
	ingestModes   []*collectorpb.IngestMode
}

func (g fakeVerifyGateway) Invoke(ctx context.Context, _, method string, req, rsp any) error {
	okRet := &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
	switch out := rsp.(type) {
	case *collectorpb.GetTaskListRsp:
		out.RetInfo = okRet
		if g.tasksDisabled && req.(*collectorpb.GetTaskListReq).Enabled != nil {
			return nil
		}
		out.Tasks = []*collectorpb.CollectionTask{{TaskId: "task_a", Result: &collectorpb.TaskResult{DatasetId: "dataset_task_a"}}}
	case *collectorpb.GetCollectorStatusRsp:
		out.RetInfo = okRet
		out.Datasets = []*collectorpb.CollectorDatasetStatus{{DatasetId: "dataset_task_a", Frequency: "1m"}}
		out.Applied = &collectorpb.FetchPlanSummary{}
		out.HistorySeeds = g.seeds
		out.IngestModes = g.ingestModes
	case *collectorpb.CheckKlineRsp:
		out.RetInfo = okRet
		out.Expected, out.Missing = 3, 0
	case *factorpb.ListFactorTasksRsp:
		proto.Merge(out, g.factors)
		if out.RetInfo == nil {
			out.RetInfo = okRet
		}
	case *strategypb.ListStrategyInstancesRsp:
		if g.strategySpace != nil {
			*g.strategySpace = gatewayclient.CallMetadataFromContext(ctx).SpaceID
		}
		if g.strategy != nil {
			proto.Merge(out, g.strategy)
		}
		if out.RetInfo == nil {
			out.RetInfo = okRet
		}
	case *monitorpb.GetHealthOverviewRsp:
		out.RetInfo = okRet
		out.Overview = &monitorpb.HealthOverview{}
	default:
		return errors.New("unexpected " + method)
	}
	return nil
}

func TestSetupVerifyReaderMatchesDatasetsByTaskResult(t *testing.T) {
	factors := &factorpb.ListFactorTasksRsp{FactorTasks: []*factorpb.FactorTaskInfo{{FactorTask: &factorpb.FactorTask{TaskId: "f", SpaceId: "crypto", Frequency: "1m", SourceDatasetId: "dataset_task_a"}}}}
	var seenSpace string
	reader := setupVerifyReader{gateway: fakeVerifyGateway{strategy: &strategypb.ListStrategyInstancesRsp{}, strategySpace: &seenSpace, factors: factors}, spaceID: "crypto", factorDeployed: true}
	input, err := reader.read(context.Background(), map[string]int64{})
	require.NoError(t, err)
	require.Equal(t, "crypto", seenSpace, "空间 ID 通过网关元数据传给 StrategyMgr")
	require.True(t, input.Datasets[0].Registered, "数据集要按任务结果对上")
	require.Equal(t, 3, input.Datasets[0].Expected)
	require.True(t, input.Factors[0].SourceEnabled)

	reader.gateway = fakeVerifyGateway{strategy: &strategypb.ListStrategyInstancesRsp{}, factors: factors, tasksDisabled: true}
	input, err = reader.read(context.Background(), map[string]int64{})
	require.NoError(t, err)
	require.True(t, input.TasksDisabled, "有任务但全停用")

	reader.gateway = fakeVerifyGateway{strategy: &strategypb.ListStrategyInstancesRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "boom"}}, factors: factors}
	_, err = reader.read(context.Background(), map[string]int64{})
	require.ErrorContains(t, err, "boom", "策略后端报错不能当作没有实例")

	factors.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "factor down"}
	_, err = reader.read(context.Background(), map[string]int64{})
	require.ErrorContains(t, err, "factor down", "因子后端报错不能当作没有任务")
}

// 补历史中的数据集按（源数据集、任务频率）对上因子任务，与因子管理端的口径相同：只认 running，
// 已完成或放行的、频率不同的都不算。全新安装时 crypto 两个 1m 数据集补 34 天要几小时，验收不能因此超时失败。
func TestSetupVerifyReaderMarksSeedingFactors(t *testing.T) {
	factors := &factorpb.ListFactorTasksRsp{FactorTasks: []*factorpb.FactorTaskInfo{
		{FactorTask: &factorpb.FactorTask{TaskId: "ftask_spot_1m", SpaceId: "crypto", Frequency: "1m", SourceDatasetId: "dataset_task_a"}},
		{FactorTask: &factorpb.FactorTask{TaskId: "ftask_spot_5m", SpaceId: "crypto", Frequency: "5m", SourceDatasetId: "dataset_task_a"}},
	}}
	seeds := []*collectorpb.HistorySeed{{DatasetId: "dataset_task_a", Frequency: "1m", Status: "running"}, {DatasetId: "dataset_task_a", Frequency: "5m", Status: "done"}}
	reader := setupVerifyReader{gateway: fakeVerifyGateway{strategy: &strategypb.ListStrategyInstancesRsp{}, factors: factors, seeds: seeds}, spaceID: "crypto", factorDeployed: true}
	input, err := reader.read(context.Background(), map[string]int64{})
	require.NoError(t, err)
	require.True(t, input.Factors[0].SourceSeeding)
	require.False(t, input.Factors[1].SourceSeeding, "补齐已结束的不算")

	// 第一期都没前进：补历史中的 1m 任务算通过，5m 任务本来就不要求前进。
	input.Factors[0].LastPeriod, input.Factors[0].Baseline = 0, 0
	var check verify.Check
	for _, item := range verify.Evaluate(input) {
		if item.Name == "factor" {
			check = item
		}
	}
	require.Equal(t, verify.Pass, check.Status)
	require.Contains(t, check.Detail, "ftask_spot_1m 补历史中，下游待生效")
}

// 停用的 stream/local 任务不得让验收要求 collector-stream 在线。
func TestSetupVerifyReaderNeedsStreamOnlyForEnabledTasks(t *testing.T) {
	factors := &factorpb.ListFactorTasksRsp{}
	disabledOnly := setupVerifyReader{
		gateway: fakeVerifyGateway{
			strategy:    &strategypb.ListStrategyInstancesRsp{},
			factors:     factors,
			ingestModes: []*collectorpb.IngestMode{{DatasetId: "ds_1m", Ingest: "stream", Enabled: false}},
		},
		spaceID: "crypto",
	}
	input, err := disabledOnly.read(context.Background(), map[string]int64{})
	require.NoError(t, err)
	require.False(t, input.NeedsStream)

	withEnabled := setupVerifyReader{
		gateway: fakeVerifyGateway{
			strategy:    &strategypb.ListStrategyInstancesRsp{},
			factors:     factors,
			ingestModes: []*collectorpb.IngestMode{{DatasetId: "ds_1m", Ingest: "stream", Enabled: true}},
		},
		spaceID: "crypto",
	}
	input, err = withEnabled.read(context.Background(), map[string]int64{})
	require.NoError(t, err)
	require.True(t, input.NeedsStream)
}

// 验收的 K 线窗口按数据集自己的周期回看 4 根：固定回看 3 分钟时，5m、日线的窗口里几乎没有已收盘的 K 线，
// 股票空间（只有 5m 和日线）任何时候都按休市跳过（2026-11-30 v0.0.5 验收时 A 股、港股下午开盘后仍是 skip）。
// 起点截到采集计划生效时刻，生效之前本来没采的 K 线不能算缺失。
func TestKlineVerifyFromFollowsFrequencyAndEffectiveFrom(t *testing.T) {
	now := time.Date(2026, 11, 30, 5, 26, 30, 0, time.UTC)
	at := func(s string) time.Time { v, err := time.Parse(time.RFC3339, s); require.NoError(t, err); return v }
	cases := []struct {
		frequency string
		effective time.Time
		from      string
		ok        bool
	}{
		{"1m", time.Time{}, "2026-11-30T05:22:00Z", true},
		{"5m", time.Time{}, "2026-11-30T05:06:00Z", true},
		{"1h@15m", time.Time{}, "2026-11-30T01:26:00Z", true},
		{"4h@2h", time.Time{}, "2026-11-29T13:26:00Z", true},
		{"1d", time.Time{}, "2026-11-26T05:26:00Z", true},
		{"bogus", time.Time{}, "2026-11-30T05:22:00Z", true},
		{"5m", at("2026-11-30T05:15:00Z"), "2026-11-30T05:15:00Z", true},
		{"1d", at("2026-12-01T00:00:00Z"), "2026-12-01T00:00:00Z", false},
	}
	for _, c := range cases {
		from, ok := klineVerifyFrom(now, c.frequency, c.effective)
		require.Equal(t, c.from, from.Format(time.RFC3339), c.frequency)
		require.Equal(t, c.ok, ok, c.frequency)
	}
}
