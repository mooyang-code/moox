package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	doctorcli "github.com/mooyang-code/moox/modules/cli/internal/doctor"

	"github.com/spf13/cobra"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/verify"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

// setupVerifyPoll 是验收轮询的间隔：K 线按分钟到，不用查得更勤。
const setupVerifyPoll = 10 * time.Second

// requiredPasses 是验收要连续通过的轮数。
const requiredPasses = 2

func newSetupVerifyCommand(deps setupDeps) *cobra.Command {
	var file, spaceID string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "验收一个空间：K 线入库、因子前进、策略在运行才算通过，只读",
		Long: `按已启用的任务逐项检查，等到通过或超时。开头没有计划、第一根 K 线还没收盘时算等待，到超时才失败。
K 线缺失不超过 5% 算通过：到截止时间就带缺口结算，缺口靠之后补采。因子预热期状态是 degraded，也算通过。
没有部署因子引擎、没有启用的策略实例时，对应的检查跳过。空间没有任何 K 线任务，或任务都停用（还没运行 setup start）时直接失败。
休市时 K 线检查跳过，因子只看最近一期没有失败。源数据集在首次接入的补历史中的因子任务不计算，算通过，说明里写“补历史中，下游待生效”。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(spaceID) == "" {
				return errors.New("setup verify 要带 --space-id")
			}
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			checks, err := runSetupVerifySpace(cmd.Context(), file, snapshot, spaceID, timeout)
			if err != nil && checks == nil {
				return err
			}
			if writeErr := writeSetupJSON(cmd, map[string]any{"space_id": spaceID, "checks": checks}); writeErr != nil {
				return writeErr
			}
			return err
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	cmd.Flags().StringVar(&spaceID, "space-id", "", "要验收的空间")
	cmd.Flags().DurationVar(&timeout, "timeout", setupVerifyTimeout, "最长等多久")
	return cmd
}

// runSetupVerifySpace 验收一个空间。检查项有失败时同时返回 checks 和错误。
func runSetupVerifySpace(ctx context.Context, file string, snapshot *setupSnapshot, spaceID string, timeout time.Duration) ([]verify.Check, error) {
	gateway, err := openCommandGateway(ctx, file, snapshot.Manifest)
	if err != nil {
		return nil, err
	}
	defer gateway.Close()
	reader := setupVerifyReader{gateway: gateway, spaceID: spaceID, factorDeployed: len(snapshot.Manifest.ComponentHost("factor-engine")) != 0}
	checks, err := runSetupVerify(ctx, reader, timeout, setupVerifyPoll)
	if err != nil {
		return nil, err
	}
	var failures []string
	for _, check := range checks {
		if check.Status != verify.Fail {
			continue
		}
		switch check.Code {
		case verify.CodeMonitorUnhealthy:
			failures = append(failures, fmt.Sprintf("%s: %s。先看 moox-cli doctor alerts；远程健康检查超时多半是端口没放行，运行 moox-cli setup firewall --yes", check.Code, check.Detail))
		case verify.CodeMonitorUnreadable:
			failures = append(failures, fmt.Sprintf("%s: %s。用 setup logs --component monitor 查 Monitor", check.Code, check.Detail))
		default:
			failures = append(failures, fmt.Sprintf("%s: %s。先看 moox-cli collector status --space-id %s，再用 setup logs 查对应组件", check.Code, check.Detail, spaceID))
		}
	}
	if len(failures) != 0 {
		return checks, errors.New(strings.Join(failures, "\n"))
	}
	return checks, nil
}

// setupVerifySource 读一轮验收的数据。baseline 是本次验收开始时各因子任务的最后一期。
type setupVerifySource interface {
	read(ctx context.Context, baseline map[string]int64) (verify.Input, error)
}

func runSetupVerify(ctx context.Context, source setupVerifySource, timeout, poll time.Duration) ([]verify.Check, error) {
	deadline := time.Now().Add(timeout)
	baseline := map[string]int64{}
	started := false
	passes := 0
	for {
		input, err := source.read(ctx, baseline)
		var checks []verify.Check
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			// 组件可能还在启动或瞬断，和数据没到一样等到超时。
			checks = []verify.Check{{Name: "read", Status: verify.Wait, Code: verify.CodeReadFailed, Detail: err.Error()}}
		case !started:
			// 第一次读成功才有基准，之后才能判断因子有没有前进。
			for _, factor := range input.Factors {
				baseline[factor.TaskID] = factor.LastPeriod
			}
			started = true
			continue
		default:
			checks = verify.Evaluate(input)
		}
		switch {
		case !verify.Settled(checks):
			passes = 0
		case slices.ContainsFunc(checks, func(check verify.Check) bool { return check.Status == verify.Fail }):
			return checks, nil
		default:
			// 反复退出的组件可能某一轮碰巧正常，连续两轮都通过才算。
			if passes++; passes >= requiredPasses {
				return checks, nil
			}
		}
		if !time.Now().Before(deadline) {
			return verify.Finish(checks), nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// setupVerifyGateway 同时用于直接调用和带空间头的 JSON 调用。
type setupVerifyGateway interface {
	gatewayclient.Invoker
	rpcclient.GatewayForwarder
}

type setupVerifyReader struct {
	gateway        setupVerifyGateway
	spaceID        string
	factorDeployed bool
}

func (r setupVerifyReader) read(ctx context.Context, baseline map[string]int64) (verify.Input, error) {
	now := time.Now().UTC()
	input := verify.Input{Now: now, FactorDeployed: r.factorDeployed}
	enabled := true
	tasks := &collectorpb.GetTaskListRsp{}
	if err := r.gateway.Invoke(ctx, collectMgr, "GetTaskList", &collectorpb.GetTaskListReq{SpaceId: r.spaceID, DataType: "kline", Enabled: &enabled}, tasks); err != nil {
		return input, fmt.Errorf("read collector tasks: %w", err)
	}
	if err := collectorRetError("read collector tasks", tasks.GetRetInfo()); err != nil {
		return input, err
	}
	if len(tasks.GetTasks()) == 0 {
		all := &collectorpb.GetTaskListRsp{}
		if err := r.gateway.Invoke(ctx, collectMgr, "GetTaskList", &collectorpb.GetTaskListReq{SpaceId: r.spaceID, DataType: "kline"}, all); err != nil {
			return input, fmt.Errorf("read collector tasks: %w", err)
		}
		if err := collectorRetError("read collector tasks", all.GetRetInfo()); err != nil {
			return input, err
		}
		input.TasksDisabled = len(all.GetTasks()) != 0
	}
	status := &collectorpb.GetCollectorStatusRsp{}
	if err := r.gateway.Invoke(ctx, collectMgr, "GetCollectorStatus", &collectorpb.GetCollectorStatusReq{SpaceId: r.spaceID}, status); err != nil {
		return input, fmt.Errorf("read collector status: %w", err)
	}
	if err := collectorRetError("read collector status", status.GetRetInfo()); err != nil {
		return input, err
	}
	input.HasPlan = status.GetOpen() != nil || status.GetApplied() != nil
	input.PlanIssue = strings.Join(status.GetReasons(), "；")
	input.StreamOnline = status.GetStream().GetOnline()
	for _, mode := range status.GetIngestModes() {
		if mode.GetEnabled() && (mode.GetIngest() == "stream" || mode.GetIngest() == "local") {
			input.NeedsStream = true
		}
	}
	registered := map[string]*collectorpb.CollectorDatasetStatus{}
	for _, dataset := range status.GetDatasets() {
		registered[dataset.GetDatasetId()] = dataset
	}
	// 补历史中的（数据集、频率）：与因子管理端判断任务“源数据历史补齐”的口径相同（任务的源数据集加任务的频率）。
	seeding := map[[2]string]bool{}
	for _, seed := range status.GetHistorySeeds() {
		if seed.GetStatus() == "running" {
			seeding[[2]string{seed.GetDatasetId(), seed.GetFrequency()}] = true
		}
	}
	sources := map[string]bool{}
	for _, task := range tasks.GetTasks() {
		id := task.GetResult().GetDatasetId()
		sources[id] = true
		dataset := verify.Dataset{ID: id}
		if entry := registered[id]; entry != nil {
			dataset.Registered, dataset.Frequency = true, entry.GetFrequency()
			dataset.EffectiveFrom, _ = time.Parse(time.RFC3339, entry.GetEffectiveFrom())
			if from, ok := klineVerifyFrom(now, dataset.Frequency, dataset.EffectiveFrom); ok {
				check := &collectorpb.CheckKlineRsp{}
				req := &collectorpb.CheckKlineReq{SpaceId: r.spaceID, DatasetId: id, From: from.Format(time.RFC3339), To: now.Format(time.RFC3339)}
				if err := r.gateway.Invoke(ctx, collectMgr, "CheckKline", req, check); err != nil {
					return input, fmt.Errorf("check kline: %w", err)
				}
				if err := collectorRetError("check kline", check.GetRetInfo()); err != nil {
					return input, err
				}
				dataset.Expected, dataset.Missing = int(check.GetExpected()), int(check.GetMissing())
			}
		}
		input.Datasets = append(input.Datasets, dataset)
	}
	if r.factorDeployed {
		rsp := &factorpb.ListFactorTasksRsp{}
		if err := r.gateway.Invoke(ctx, factorMgr, "ListFactorTasks", &factorpb.ListFactorTasksReq{Status: "enabled"}, rsp); err != nil {
			return input, fmt.Errorf("read factor tasks: %w", err)
		}
		if ret := rsp.GetRetInfo(); ret.GetCode() != 0 {
			return input, fmt.Errorf("read factor tasks: %s (code %d)", ret.GetMsg(), ret.GetCode())
		}
		for _, info := range rsp.GetFactorTasks() {
			task := info.GetFactorTask()
			if !strings.EqualFold(task.GetSpaceId(), r.spaceID) {
				continue
			}
			input.Factors = append(input.Factors, verify.Factor{
				TaskID: task.GetTaskId(), Frequency: task.GetFrequency(), LastPeriod: info.GetLastRun().GetLastPeriodTime(), Baseline: baseline[task.GetTaskId()],
				LastStatus: info.GetLastRun().GetLastStatus(), SourceEnabled: sources[task.GetSourceDatasetId()],
				SourceSeeding: seeding[[2]string{task.GetSourceDatasetId(), task.GetFrequency()}],
			})
		}
	}
	instances, err := readStrategyInstances(ctx, r.gateway, r.spaceID)
	if err != nil {
		return input, err
	}
	input.Instances = instances
	if input.CriticalAlerts, err = readCriticalAlerts(ctx, r.gateway, r.spaceID); err != nil {
		input.MonitorError = err.Error()
	}
	return input, nil
}

// klineVerifyBars 是验收回看的 K 线根数，按数据集自己的周期计：固定回看几分钟时，5m、日线这类周期的窗口里
// 几乎没有已收盘的 K 线，股票空间永远按休市跳过。4 根让周一早上的日线窗口也能盖到上周五那根。
// 还没收盘、没过迟到宽限的 K 线由 CheckKline 自己排除，这里不用扣。
const klineVerifyBars = 4

// klineVerifyFrom 返回检查区间 [from, now) 的起点：now − 4 根周期，周期解析不了时按 1m 处理。
// 起点截到采集计划生效时刻：CheckKline 会把最早一段计划向前延伸到请求起点，生效之前本来没采的 K 线会被算成缺失，
// 刚 setup start 时验收就会一直等。生效时刻还没到（区间为空）时 ok 为 false，不用查。
func klineVerifyFrom(now time.Time, raw string, effectiveFrom time.Time) (time.Time, bool) {
	step := time.Minute
	if parsed, err := frequency.Parse(raw); err == nil && parsed.NominalDuration() > 0 {
		step = parsed.NominalDuration()
	}
	from := now.Truncate(time.Minute).Add(-klineVerifyBars * step)
	if effectiveFrom.After(from) {
		from = effectiveFrom
	}
	return from, from.Before(now)
}

// readCriticalAlerts 只看这个空间：其他没启动的空间有告警是正常的，不能拦住这次验收。组件和主机不分空间，都在结果里。
func readCriticalAlerts(ctx context.Context, gateway setupVerifyGateway, spaceID string) ([]string, error) {
	overview, err := doctorcli.New(gateway).GetHealthOverview(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return criticalAlertLines(doctorcli.BuildAlertsReport(overview).Items), nil
}

// criticalAlertLines 列出 critical 项。同一个组件既有 critical 告警又有 critical 状态项，只算一项；
// 组件状态项不是 critical 时保留它的 critical 告警，不能因为去重把严重告警丢掉。
func criticalAlertLines(items []doctorcli.AlertItem) []string {
	var components []string
	for _, item := range items {
		if item.Source == doctorcli.AlertSourceComponent && item.Severity == doctorcli.AlertSeverityCritical {
			components = append(components, item.Object)
		}
	}
	var alerts []string
	for _, item := range items {
		if item.Severity != doctorcli.AlertSeverityCritical {
			continue
		}
		duplicate := item.Source == doctorcli.AlertSourceAlert && slices.ContainsFunc(components, func(object string) bool {
			return strings.Contains(item.Object+"/", "/"+object+"/")
		})
		if duplicate {
			continue
		}
		parts := slices.DeleteFunc([]string{item.Object, item.Title, item.Reason}, func(text string) bool { return text == "" })
		alerts = append(alerts, strings.Join(parts, " "))
	}
	return alerts
}

// readStrategyInstances 读空间的策略实例。CLI 不依赖策略模块的协议包，这里按 JSON 取需要的字段。
func readStrategyInstances(ctx context.Context, gateway rpcclient.GatewayForwarder, spaceID string) ([]verify.Instance, error) {
	var rsp json.RawMessage
	client := &rpcclient.Client{Gateway: gateway, SpaceID: spaceID}
	if err := client.CallGatewayJSON(ctx, strategyMgr, "ListStrategyInstances", map[string]any{"space_id": spaceID, "page": map[string]any{"page": 1, "size": 100}}, &rsp); err != nil {
		return nil, fmt.Errorf("read strategy instances: %w", err)
	}
	var parsed struct {
		RetInfo struct {
			Code json.RawMessage `json:"code"`
			Msg  string          `json:"msg"`
		} `json:"ret_info"`
		Instances []struct {
			InstanceID         string   `json:"instance_id"`
			Enabled            bool     `json:"enabled"`
			SessionID          string   `json:"session_id"`
			MissingFactorTasks []string `json:"missing_factor_tasks"`
		} `json:"instances"`
	}
	if err := json.Unmarshal(rsp, &parsed); err != nil {
		return nil, fmt.Errorf("read strategy instances: %w", err)
	}
	// JSON 里枚举可能是数字或名字，成功时也可能省略。
	if code := strings.Trim(string(parsed.RetInfo.Code), `"`); code != "" && code != "0" && code != "SUCCESS" {
		return nil, fmt.Errorf("read strategy instances: %s (code %s)", parsed.RetInfo.Msg, code)
	}
	instances := make([]verify.Instance, 0, len(parsed.Instances))
	for _, item := range parsed.Instances {
		instances = append(instances, verify.Instance{ID: item.InstanceID, Enabled: item.Enabled, SessionID: item.SessionID, MissingFactorTasks: item.MissingFactorTasks})
	}
	slices.SortFunc(instances, func(a, b verify.Instance) int { return strings.Compare(a.ID, b.ID) })
	return instances, nil
}
