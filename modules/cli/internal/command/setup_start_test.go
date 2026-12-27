package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/storagepolicy"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

type fakeStartClient struct {
	tasks     []*collectorpb.CollectionTask
	instances []*strategypb.StrategyInstance
	online    bool
	enabled   []string
	triggers  int
	created   int
	strategy  int
	// definitions 记下登记过的策略定义：ID 到 DSL。
	definitions map[string]string
	// strategyErrs 是登记这些策略 ID 时返回的错误。
	strategyErrs map[string]error
	// subjectMisses 是启用任务前还要返回“没有有效标的”的次数；otherErr 非空时直接返回它。
	subjectMisses int
	otherErr      error
	enableCalls   int
	syncs         int
	syncBusy      int
	syncSubjects  int
	// syncHook 在一次成功同步之后调用（默认同步成功就清掉 subjectMisses）。
	syncHook func(*fakeStartClient)
	// datasetMisses 是数据集还没登记的查询次数。
	datasetMisses   int
	datasetChecks   int
	accounts        []*tradepb.TradingAccount
	logicals        []*tradepb.LogicalAccount
	accountsCreated int
	membersAdded    int
	reserve         []string
	resample        []*collectorpb.CollectionTask
	// sessionMisses 是加成员时还要返回“会话还没有启动”的次数。
	sessionMisses int
	resumed       []string
	// seeds 是 HistorySeeds 的返回。
	seeds []*collectorpb.HistorySeed
	// recalcs 记下提交的补算：任务 ID|作业 ID|起点|终点；recalcStatus 是已有作业 ID 的状态（重复提交时原样返回）。
	recalcs      []string
	recalcStatus map[string]string
	// confirmed 记下确认下单的实例；confirmErr 非空时确认返回它。
	confirmed  []string
	confirmErr error
	// paperAccounts 记下新建模拟账户的参数：名称|交易所|市场|结算币种|初始资金|taker 费率|杠杆；logicalAssets 记下新建组合的结算币种。
	paperAccounts []string
	logicalAssets []string
}

func (f *fakeStartClient) ConfirmInstance(_ context.Context, _, instanceID string) error {
	if f.confirmErr != nil {
		return f.confirmErr
	}
	f.confirmed = append(f.confirmed, instanceID)
	return nil
}

func (f *fakeStartClient) HistorySeeds(context.Context, string) ([]*collectorpb.HistorySeed, error) {
	return f.seeds, nil
}
func (f *fakeStartClient) SubmitRecalc(_ context.Context, _, taskID, jobID string, from, to time.Time) (string, error) {
	f.recalcs = append(f.recalcs, taskID+"|"+jobID+"|"+from.Format(time.RFC3339)+"|"+to.Format(time.RFC3339))
	if status, ok := f.recalcStatus[jobID]; ok {
		return status, nil
	}
	return "queued", nil
}

func (f *fakeStartClient) Tasks(context.Context, string) ([]*collectorpb.CollectionTask, error) {
	return f.tasks, nil
}
func (f *fakeStartClient) ResampleTasks(context.Context, string) ([]*collectorpb.CollectionTask, error) {
	return f.resample, nil
}
func (f *fakeStartClient) EnableTask(_ context.Context, _, taskID string) error {
	require.Zero(nil2T{}, f.triggers)
	f.enableCalls++
	if f.otherErr != nil {
		return f.otherErr
	}
	if f.subjectMisses > 0 {
		f.subjectMisses--
		return &rpcclient.RetError{Method: "UpdateTask", Code: commonpb.ErrorCode_SUBJECT_NOT_FOUND, Msg: "所选标签没有有效标的"}
	}
	f.enabled = append(f.enabled, taskID)
	return nil
}
func (f *fakeStartClient) SyncSubjects(context.Context, string, string) (int, error) {
	f.syncs++
	if f.syncBusy > 0 {
		f.syncBusy--
		return 0, errSubjectSyncBusy
	}
	f.subjectMisses = 0
	if f.syncHook != nil {
		f.syncHook(f)
	}
	return f.syncSubjects, nil
}
func (f *fakeStartClient) StreamOnline(context.Context, string) (bool, error) { return f.online, nil }
func (f *fakeStartClient) Trigger(context.Context, string) error {
	f.triggers++
	return nil
}
func (f *fakeStartClient) PlanState(context.Context, string) (bool, string, error) {
	return true, "", nil
}
func (f *fakeStartClient) Instances(context.Context, string) ([]*strategypb.StrategyInstance, error) {
	return f.instances, nil
}
func (f *fakeStartClient) EnsureStrategy(_ context.Context, _, strategyID, dsl string) error {
	f.strategy++
	if err := f.strategyErrs[strategyID]; err != nil {
		return err
	}
	if f.definitions == nil {
		f.definitions = map[string]string{}
	}
	f.definitions[strategyID] = dsl
	return nil
}
func (f *fakeStartClient) CreateInstance(_ context.Context, instance *strategypb.StrategyInstance) error {
	f.created++
	f.instances = append(f.instances, instance)
	return nil
}
func (f *fakeStartClient) EnableInstance(context.Context, string, string) error { return nil }
func (f *fakeStartClient) DatasetReady(_ context.Context, _, datasetID string) (bool, error) {
	f.datasetChecks++
	if f.datasetMisses > 0 {
		f.datasetMisses--
		return false, nil
	}
	return true, nil
}
func (f *fakeStartClient) TradingAccounts(context.Context, string) ([]*tradepb.TradingAccount, error) {
	return f.accounts, nil
}
func (f *fakeStartClient) CreatePaperAccount(_ context.Context, _ string, paper paperExample, account paperAccount) (string, error) {
	id := "acct-" + strings.Repeat("x", len(f.accounts)+1)
	f.accounts = append(f.accounts, &tradepb.TradingAccount{
		TradingAccountId: id,
		Name:             account.Name,
		Status:           "ENABLED",
		ExecutionConfig:  &tradepb.TradingAccount_Paper{Paper: &tradepb.PaperConfig{}},
	})
	f.paperAccounts = append(f.paperAccounts, strings.Join([]string{account.Name, account.Exchange, paper.Market, paper.SettlementAsset, account.InitialBalance, account.TakerFeeRate, account.Leverage}, "|"))
	f.accountsCreated++
	return id, nil
}
func (f *fakeStartClient) LogicalAccounts(context.Context, string) ([]*tradepb.LogicalAccount, error) {
	return f.logicals, nil
}
func (f *fakeStartClient) CreatePaperLogical(_ context.Context, _, name, settlementAsset string) (string, error) {
	id := "logical-" + strings.Repeat("x", len(f.logicals)+1)
	f.logicalAssets = append(f.logicalAssets, settlementAsset)
	f.logicals = append(f.logicals, &tradepb.LogicalAccount{LogicalAccountId: id, Name: name})
	return id, nil
}
func (f *fakeStartClient) AddLogicalMember(_ context.Context, _, logicalID, accountID string, priority int32) error {
	if f.sessionMisses > 0 {
		f.sessionMisses--
		return fmt.Errorf("AddLogicalAccountMember: %w", &rpcclient.RetError{Method: "AddLogicalAccountMember", Code: commonpb.ErrorCode_TRADE_SESSION_NOT_READY, Msg: "交易账户会话还没有启动"})
	}
	for _, logical := range f.logicals {
		if logical.LogicalAccountId == logicalID {
			logical.Members = append(logical.Members, &tradepb.LogicalAccountMember{TradingAccountId: accountID, Priority: priority})
		}
	}
	f.membersAdded++
	return nil
}
func (f *fakeStartClient) ResumeLogical(_ context.Context, _, logicalID string) error {
	f.resumed = append(f.resumed, logicalID)
	return nil
}
func (f *fakeStartClient) SetReserveRatio(_ context.Context, _, logicalID, ratio string) error {
	f.reserve = append(f.reserve, logicalID+"="+ratio)
	return nil
}

// nil2T 让 fake 里的断言失败时直接 panic，测试照样失败。
type nil2T struct{}

func (nil2T) Errorf(format string, args ...any) { panic(format) }
func (nil2T) FailNow()                          { panic("failed") }

func loadRepoStrategyExamples(t *testing.T) strategyExamplesSeed {
	t.Helper()
	seed, err := loadStrategyExamples(filepath.Join(repoRoot(t), filepath.FromSlash(defaultStrategyExamplesSeed)))
	require.NoError(t, err)
	return seed
}

func startRepository(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	seedSrc := filepath.Join(repoRoot(t), filepath.FromSlash(defaultStrategyExamplesSeed))
	rawSeed, err := os.ReadFile(seedSrc)
	require.NoError(t, err)
	seedDst := filepath.Join(root, filepath.FromSlash(defaultStrategyExamplesSeed))
	require.NoError(t, os.MkdirAll(filepath.Dir(seedDst), 0o755))
	require.NoError(t, os.WriteFile(seedDst, rawSeed, 0o644))
	seedExamples, err := loadStrategyExamples(seedDst)
	require.NoError(t, err)
	examples := []spaceExample{}
	for _, example := range seedExamples.Observation {
		examples = append(examples, example)
	}
	for _, paper := range seedExamples.Paper {
		examples = append(examples, paper.spaceExample)
	}
	for _, list := range seedExamples.Definitions {
		for _, item := range list {
			examples = append(examples, spaceExample{StrategyID: item.StrategyID, DSL: item.DSL})
		}
	}
	for _, example := range examples {
		name := filepath.Join(root, filepath.FromSlash(example.DSL))
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
		require.NoError(t, os.WriteFile(name, []byte("name: "+example.StrategyID+"\n"), 0o644))
	}
	seed := filepath.Join(root, "config", "setup", "collection-tasks.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(seed), 0o755))
	require.NoError(t, os.WriteFile(seed, []byte("tasks:\n- {space_id: crypto, task_id: m, start: manual}\n- {space_id: stockcn, task_id: b, start: manual}\n"), 0o644))
	return root
}

func startClient() *fakeStartClient {
	return &fakeStartClient{online: true, tasks: []*collectorpb.CollectionTask{{TaskId: "a"}, {TaskId: "b"}}}
}

func TestSetupStartEnablesAllTasksThenTriggersOnce(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	client := startClient()
	summary, err := runSetupStart(context.Background(), setupDeps{}, client, snapshot, startRepository(t), "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, client.enabled)
	require.Equal(t, 1, client.triggers)
	require.Equal(t, 2, summary.TasksEnabled)
	require.Zero(t, client.syncs, "标签已有成员时不额外同步")
}

func TestSetupStartSkipsManualStartTasks(t *testing.T) {
	client := startClient()
	client.tasks = append(client.tasks, &collectorpb.CollectionTask{TaskId: "m", TaskName: "手动任务"})
	summary, err := runSetupStart(context.Background(), setupDeps{}, client, testSetupSnapshot(t), startRepository(t), "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, client.enabled, "start: manual 的任务不启用；别的空间的同名标记不影响")
	require.Equal(t, 2, summary.TasksEnabled)
	require.Contains(t, strings.Join(summary.Notes, "\n"), "手动任务（m）需手动启用")

	// 读不到内置任务文件时不猜，直接报错。
	_, err = runSetupStart(context.Background(), setupDeps{}, startClient(), testSetupSnapshot(t), t.TempDir(), "crypto", time.Millisecond)
	require.ErrorContains(t, err, "请在产物包目录或源码仓库根目录运行")
}

func TestSetupStartWithoutTasksFails(t *testing.T) {
	_, err := runSetupStart(context.Background(), setupDeps{}, &fakeStartClient{online: true}, testSetupSnapshot(t), t.TempDir(), "crypto", time.Millisecond)
	require.ErrorContains(t, err, "no_collection_tasks")
}

func TestSetupStartStrategyIsRepeatableAndSharesTask(t *testing.T) {
	repository := startRepository(t)
	client := startClient()
	example := loadRepoStrategyExamples(t).Observation["crypto"]
	status, err := setupStartStrategy(context.Background(), client, repository, "crypto", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	status, err = setupStartStrategy(context.Background(), client, repository, "crypto", example, "")
	require.NoError(t, err)
	require.Equal(t, "unchanged", status, "重复运行不重复创建")
	require.Equal(t, 1, client.created)

	// 默认示例不写 factor_params，不独占关联任务：用户自己的实例也引用这个任务时照常创建。
	shared := startClient()
	shared.instances = []*strategypb.StrategyInstance{{InstanceId: "mine", FactorTasks: map[string]string{example.Market: example.FactorTask}}}
	status, err = setupStartStrategy(context.Background(), shared, repository, "crypto", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	require.Equal(t, 1, shared.created)
}

// 前置条件按任务记录里的采集方式查，不按空间名：推送任务要有执行端与出口代理，云函数任务要在 [scf_plan] 里配好空间。
func TestSetupStartPrerequisitesFollowTaskIngest(t *testing.T) {
	stream := []*collectorpb.CollectionTask{{TaskId: "a", Ingest: "stream"}}
	local := []*collectorpb.CollectionTask{{TaskId: "a", Ingest: "local"}}
	scf := []*collectorpb.CollectionTask{{TaskId: "b", Ingest: "scf"}}

	empty := &topology.Config{}
	require.ErrorContains(t, setupStartPrerequisites(empty, "crypto", stream), "start_prerequisite_missing")
	require.ErrorContains(t, setupStartPrerequisites(empty, "crypto", local), "collector-stream")
	require.ErrorContains(t, setupStartPrerequisites(empty, "stockcn", scf), "scf_plan")

	streamHost := &topology.Config{Deployments: map[string][]string{"trading": {"collector-stream", "egress-proxy"}}}
	require.NoError(t, setupStartPrerequisites(streamHost, "crypto", stream))
	require.ErrorContains(t, setupStartPrerequisites(streamHost, "stockcn", scf), "scf_plan")

	planned := &topology.Config{SCFPlan: topology.SCFPlan{Enabled: true, Spaces: []topology.SCFPlanSpace{{SpaceID: "stockcn"}}}}
	require.NoError(t, setupStartPrerequisites(planned, "stockcn", scf))
	require.ErrorContains(t, setupStartPrerequisites(planned, "stockhk", scf), "scf_plan")
}

// setup install 装之前线上还没有任务：按部署配置查这个空间有没有采集的去处，并给出推断的去处。
func TestSetupInstallSpaceRouteChecksDeploymentConfig(t *testing.T) {
	_, err := setupInstallSpaceRoute(&topology.Config{}, "crypto")
	require.ErrorContains(t, err, "没有采集的去处")

	streamOnly := &topology.Config{Deployments: map[string][]string{"trading": {"collector-stream", "egress-proxy"}}}
	route, err := setupInstallSpaceRoute(streamOnly, "crypto")
	require.NoError(t, err)
	require.Equal(t, "stream", route)

	planned := &topology.Config{SCFPlan: topology.SCFPlan{Enabled: true, Spaces: []topology.SCFPlanSpace{{SpaceID: "stockcn"}}}}
	route, err = setupInstallSpaceRoute(planned, "stockcn")
	require.NoError(t, err)
	require.Equal(t, "scf", route)

	// 带交易机的拓扑上第二个条件与空间无关：本该走云函数的空间也会推断成 stream，所以要把推断结果显示出来。
	planned.Deployments = streamOnly.Deployments
	route, err = setupInstallSpaceRoute(planned, "stockhk")
	require.NoError(t, err)
	require.Equal(t, "stream", route)
}

// 走推送的任务要等 collector-stream 在线；任务不走推送时不等。
func TestSetupStartWaitsForStreamOnlyWhenTasksUseIt(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	snapshot.Manifest.Deployments["compute"] = []string{"collector-stream", "egress-proxy"}
	client := startClient()
	client.online = false
	client.tasks = []*collectorpb.CollectionTask{{TaskId: "a", Ingest: "stream"}}
	_, err := runSetupStart(context.Background(), setupDeps{}, client, snapshot, startRepository(t), "crypto", time.Millisecond)
	require.ErrorContains(t, err, "collection_not_started")

	offline := startClient()
	offline.online = false
	_, err = runSetupStart(context.Background(), setupDeps{}, offline, testSetupSnapshot(t), startRepository(t), "crypto", time.Millisecond)
	require.NoError(t, err, "任务不走推送时不等 collector-stream")
}

// 要不要补算历史按交易日历定：有交易时段的市场要补，7×24 的不补。
func TestSetupStartNeedsRecalcFollowsMarketCalendar(t *testing.T) {
	for _, spaceID := range []string{"stockcn", "stockhk", "stockus"} {
		require.True(t, setupStartNeedsRecalc(spaceID), spaceID)
	}
	require.False(t, setupStartNeedsRecalc("crypto"))
	require.False(t, setupStartNeedsRecalc("mooxsys"))
}

func TestSetupStartEnableTaskRetriesWhileSubjectsNotResolvable(t *testing.T) {
	client := &fakeStartClient{subjectMisses: 2, syncBusy: 1, syncSubjects: 300}
	task := &collectorpb.CollectionTask{TaskId: "a", TagIds: []string{"cn_hs300"}}
	require.NoError(t, setupStartEnableTask(context.Background(), client, "stockcn", task, time.Millisecond, time.Minute))
	require.Equal(t, 3, client.enableCalls, "Collector 忙时下一轮再同步，同步完再启用")
	require.Equal(t, 2, client.syncs)
	require.Equal(t, []string{"a"}, client.enabled)

	empty := &fakeStartClient{subjectMisses: 5}
	require.ErrorContains(t, setupStartEnableTask(context.Background(), empty, "stockcn", task, time.Millisecond, time.Minute), "没有成员")
}

// 全新安装时 Collector 的首轮巡检持有同步锁一两分钟（2026-11-25 线上约 2.5 分钟）：一直正忙也要等下去，轮到了照常启用；
// 默认时限要盖住首轮巡检。
func TestSetupStartEnableTaskWaitsOutLongFirstPatrol(t *testing.T) {
	require.GreaterOrEqual(t, setupStartSubjectWait, 5*time.Minute, "首轮巡检约 2.5 分钟，60 秒等不到")
	client := &fakeStartClient{subjectMisses: 1000, syncBusy: 40, syncSubjects: 526}
	task := &collectorpb.CollectionTask{TaskId: "spot", TagIds: []string{"binance_spot"}}
	require.NoError(t, setupStartEnableTask(context.Background(), client, "crypto", task, time.Millisecond, time.Minute))
	require.Equal(t, 41, client.syncs, "正忙 40 轮后第 41 次同步成功")
	require.Equal(t, []string{"spot"}, client.enabled)
}

// 到时限仍在排队：报清楚在等什么、下一步做什么，不原样返回控制面的“没有有效标的”。
func TestSetupStartEnableTaskExplainsTimeout(t *testing.T) {
	task := &collectorpb.CollectionTask{TaskId: "spx", TagIds: []string{"us_spx"}}
	busy := &fakeStartClient{subjectMisses: 1 << 30, syncBusy: 1 << 30}
	err := setupStartEnableTask(context.Background(), busy, "stockus", task, time.Millisecond, 20*time.Millisecond)
	require.ErrorContains(t, err, "Collector 一直在同步别的标签，没轮到标签 us_spx")
	require.ErrorContains(t, err, "collector subjects status --space-id stockus")
	require.ErrorContains(t, err, "没有有效标的", "保留控制面的原因")

	// 同步过了，标签还是解析不出标的：提示去核对成员。
	resolved := &fakeStartClient{subjectMisses: 1 << 30, syncSubjects: 3}
	resolved.syncHook = func(f *fakeStartClient) { f.subjectMisses = 1 << 30 }
	err = setupStartEnableTask(context.Background(), resolved, "stockus", task, time.Millisecond, 20*time.Millisecond)
	require.ErrorContains(t, err, "已同步")
	require.ErrorContains(t, err, "metadata tag show --space-id stockus")
	require.Equal(t, 1, resolved.syncs, "同步成功后不再重复同步")

	require.Equal(t, "5 分钟", waitText(5*time.Minute))
}

func TestSetupStartEnableTaskDoesNotRetryOtherErrors(t *testing.T) {
	client := &fakeStartClient{otherErr: errors.New("UpdateTask rejected: 其他原因")}
	require.Error(t, setupStartEnableTask(context.Background(), client, "crypto", &collectorpb.CollectionTask{TaskId: "a"}, time.Millisecond, time.Minute))
	require.Equal(t, 1, client.enableCalls)
}

func TestSetupStartStockCNExampleUsesItsOwnTask(t *testing.T) {
	repository := startRepository(t)
	client := startClient()
	example := loadRepoStrategyExamples(t).Paper["stockcn"].spaceExample
	status, err := setupStartStrategy(context.Background(), client, repository, "stockcn", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	require.Equal(t, []*strategypb.StrategyInstance{{InstanceId: "default_dual_ma_cn_5m", StrategyId: "default_dual_ma_cn_5m", SpaceId: "stockcn", FactorTasks: map[string]string{"equity": "ftask_cn_5m"}, Enabled: true}}, client.instances)
}

// 默认示例策略都是分批换仓的低换手写法：挂模拟账户（或以后挂上）也不会每根全体调仓。
func TestDefaultExampleStrategiesHoldInBatches(t *testing.T) {
	want := map[string]string{
		"examples/strategies/dual_ma_swap_1m.yaml": "holding: {bars: 60, offsets: [0, 30]}",
		"examples/strategies/dual_ma_swap_5m.yaml": "holding: {bars: 288, offsets: [0, 144]}",
		"examples/strategies/dual_ma_cn_5m.yaml":   "holding: {bars: 48, offsets: [0, 24]}",
		"examples/strategies/dual_ma_hk_5m.yaml":   "holding: {bars: 66, offsets: [0, 33]}",
		"examples/strategies/dual_ma_us_5m.yaml":   "holding: {bars: 78, offsets: [0, 39]}",
	}
	for file, holding := range want {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(file)))
		require.NoError(t, err)
		require.Contains(t, string(raw), holding, file)
		require.Contains(t, string(raw), "select: {top: 20}", file)
		require.NotContains(t, string(raw), "top: 10000", file)
	}
}

// 港股的默认示例读港股自己的因子任务，策略文件是分批换仓、留 2% 现金的低换手写法（可以直接挂港股模拟盘）。
func TestSetupStartStockHKExampleUsesItsOwnTask(t *testing.T) {
	example := loadRepoStrategyExamples(t).Paper["stockhk"].spaceExample
	require.Equal(t, "ftask_hk_5m", example.FactorTask)
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(example.DSL)))
	require.NoError(t, err)
	require.Contains(t, string(raw), "name: dual_ma_hk_5m")
	require.Contains(t, string(raw), "holding: {bars: 66, offsets: [0, 33]}")
	require.Contains(t, string(raw), "total: 0.98")
	require.NotContains(t, string(raw), "top: 10000", "港股默认策略不能照搬每根全体重选的写法")

	repository := startRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(repository, filepath.FromSlash(example.DSL)), raw, 0o600))
	client := startClient()
	status, err := setupStartStrategy(context.Background(), client, repository, "stockhk", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	require.Equal(t, []*strategypb.StrategyInstance{{InstanceId: "default_dual_ma_hk_5m", StrategyId: "default_dual_ma_hk_5m", SpaceId: "stockhk", FactorTasks: map[string]string{"equity": "ftask_hk_5m"}, Enabled: true}}, client.instances)
}

// 有因子引擎时导入种子文件里这个空间的任务（别的空间的不导入，定义全部带上）；种子里没有默认示例用的任务时不建示例策略。
func TestSetupStartImportsOnlyThisSpaceFromTheFactorSeed(t *testing.T) {
	repository := startRepository(t)
	seedDir := filepath.Join(repository, "config", "setup")
	writeLibrary(t, filepath.Join(seedDir, "factors"), "lib.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "factor-tasks.yaml"), []byte(testSeed), 0o600))
	snapshot := testSetupSnapshot(t)
	snapshot.Manifest.Deployments["compute"] = []string{"factor-engine"}
	factor := &fakeSetupInitFactor{}
	deps := setupDeps{openInitFactor: func(context.Context, *setupSnapshot) (setupInitFactor, error) { return factor, nil }}
	client := startClient()
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Len(t, factor.plan.Tasks, 1)
	require.True(t, factor.plan.ResumeDisabled, "setup start-space 导入默认种子时，上次加了没启用的成员要接着启用")
	require.Equal(t, "ftask_prices_1m", factor.plan.Tasks[0].TaskID)
	require.Len(t, factor.plan.Definitions, 2)
	require.Equal(t, "skipped", summary.Strategy, "种子里没有 ftask_swap_1m，不建默认示例")
	require.Zero(t, client.created)

	empty := &fakeSetupInitFactor{}
	deps.openInitFactor = func(context.Context, *setupSnapshot) (setupInitFactor, error) { return empty, nil }
	summary, err = runSetupStart(context.Background(), deps, startClient(), snapshot, repository, "stockhk", time.Millisecond)
	require.NoError(t, err)
	require.Empty(t, empty.plan.Tasks, "种子里没有这个空间的任务时不导入")
	require.Contains(t, strings.Join(summary.Notes, "\n"), "factor-tasks.yaml 里没有这个空间的因子任务")
}

// 两个 crypto 示例都用的种子：合约 1m 给观察实例，合约 5m（合成结果）给挂模拟组合的实例。
const testPaperSeed = `source_dir: factors
tasks:
  - id: ftask_swap_1m
    name: 合约一分钟
    space_id: crypto
    source_dataset_id: dataset_swap_1m
    frequency: 1m
    members:
      - {factor: bias}
  - id: ftask_swap_5m
    name: 合约五分钟
    space_id: crypto
    source_dataset_id: dataset_swap_5m
    frequency: 5m
    members:
      - {factor: bias}
definitions:
  - {factor_id: bias, file: lib.yaml}
`

func paperStartFixture(t *testing.T, trade bool) (setupDeps, *setupSnapshot, string) {
	t.Helper()
	repository := startRepository(t)
	seedDir := filepath.Join(repository, "config", "setup")
	writeLibrary(t, filepath.Join(seedDir, "factors"), "lib.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "factor-tasks.yaml"), []byte(testPaperSeed), 0o600))
	snapshot := testSetupSnapshot(t)
	snapshot.Manifest.Deployments["compute"] = []string{"factor-engine"}
	if trade {
		snapshot.Manifest.Deployments["compute"] = append(snapshot.Manifest.Deployments["compute"], "trade")
	}
	deps := setupDeps{openInitFactor: func(context.Context, *setupSnapshot) (setupInitFactor, error) { return &fakeSetupInitFactor{}, nil }}
	return deps, snapshot, repository
}

// 部署了 Trade：建 OKX、币安两个 2 倍杠杆的模拟账户、组合（设资金预留）、按顺序设优先级的成员，挂组合的实例；再跑一遍全部复用，不重复创建。
func TestSetupStartCreatesPaperExampleOnce(t *testing.T) {
	deps, snapshot, repository := paperStartFixture(t, true)
	client := startClient()
	client.datasetMisses = 2
	client.sessionMisses = 2
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "created", summary.Strategy)
	require.Equal(t, "created", summary.Paper)
	require.GreaterOrEqual(t, client.datasetChecks, 4, "合成数据集还没登记时等它登记再导入因子")
	paper := loadRepoStrategyExamples(t).Paper["crypto"]
	require.Len(t, client.accounts, 2)
	require.Len(t, client.logicals, 1)
	logicalID := client.logicals[0].LogicalAccountId
	require.Equal(t, []string{logicalID + "=0.05"}, client.reserve)
	require.Equal(t, []string{logicalID}, client.resumed, "新建的组合默认暂停，要恢复自动执行")
	require.Equal(t, []*tradepb.LogicalAccountMember{
		{TradingAccountId: client.accounts[0].TradingAccountId, Priority: 1},
		{TradingAccountId: client.accounts[1].TradingAccountId, Priority: 2},
	}, client.logicals[0].Members, "两个子账户按种子顺序设优先级")
	require.Contains(t, client.instances, &strategypb.StrategyInstance{InstanceId: paper.InstanceID, StrategyId: paper.StrategyID, SpaceId: "crypto",
		FactorTasks: map[string]string{"swap": "ftask_swap_5m"}, LogicalAccountId: logicalID, Enabled: true})
	require.Equal(t, []string{paper.InstanceID}, client.confirmed, "组合里只有模拟账户，新建后直接确认下单")
	require.Contains(t, strings.Join(summary.Notes, "\n"), "已确认按目标在模拟账户里下单")
	require.Equal(t, []string{
		"默认OKX合约模拟账户|okx|swap|USDT|50000|0.0005|2",
		"默认币安合约模拟账户|binance|swap|USDT|50000|0.0005|2",
	}, client.paperAccounts)
	require.Equal(t, []string{"USDT"}, client.logicalAssets)

	client.triggers = 0 // fake 不记任务已启用，重跑时会再启用一遍
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "unchanged", summary.Paper)
	require.Equal(t, 2, client.accountsCreated)
	require.Len(t, client.logicals, 1)
	require.Equal(t, 2, client.membersAdded)
	require.Len(t, client.reserve, 1, "已有组合不改资金设置")
	require.Len(t, client.resumed, 1, "已有组合的暂停状态不动")
	require.Equal(t, 2, client.created)
	require.Len(t, client.confirmed, 1, "重跑不再确认：实例已在，是用户的")
}

// 任一子账户的名字是已关闭的模拟账户或实盘账户：账户名空间内唯一，没法新建，整个示例跳过并说明（一个账户都不建）；
// 同名组合已有时复用、只补缺的子账户和成员。
func TestSetupStartPaperExampleSkipsWhenAccountNameTaken(t *testing.T) {
	paper := loadRepoStrategyExamples(t).Paper["crypto"]
	second := paper.Accounts[1].Name
	for _, taken := range []*tradepb.TradingAccount{
		{TradingAccountId: "closed", Name: second, Status: "DISABLED", ExecutionConfig: &tradepb.TradingAccount_Paper{Paper: &tradepb.PaperConfig{}}},
		{TradingAccountId: "live", Name: second, Status: "ENABLED"},
	} {
		deps, snapshot, repository := paperStartFixture(t, true)
		client := startClient()
		client.accounts = []*tradepb.TradingAccount{taken}
		summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, "observation", summary.Paper)
		require.Zero(t, client.accountsCreated)
		require.Empty(t, client.confirmed)
		require.Contains(t, client.instances, &strategypb.StrategyInstance{InstanceId: paper.InstanceID, StrategyId: paper.StrategyID, SpaceId: "crypto",
			FactorTasks: map[string]string{"swap": "ftask_swap_5m"}, Enabled: true}, "按观察实例建，不挂账户")
		require.Contains(t, strings.Join(summary.Notes, "\n"), "交易账户名“"+second+"”已被一个不是启用中模拟账户的账户占用")
	}

	// 第一个子账户已在、组合已在且已有它：只补第二个账户，成员优先级排第 2。
	client := &fakeStartClient{
		accounts: []*tradepb.TradingAccount{{TradingAccountId: "first", Name: paper.Accounts[0].Name, Status: "ENABLED", ExecutionConfig: &tradepb.TradingAccount_Paper{Paper: &tradepb.PaperConfig{}}}},
		logicals: []*tradepb.LogicalAccount{{LogicalAccountId: "mine", Name: paper.LogicalName, Members: []*tradepb.LogicalAccountMember{{TradingAccountId: "first", Priority: 1}}}},
	}
	portfolio, err := setupStartPaperPortfolio(context.Background(), client, "crypto", paper, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "mine", portfolio.ID)
	require.True(t, portfolio.AllPaper)
	require.True(t, portfolio.Paused, "复用的组合没有 ACTIVE 状态就是暂停的")
	require.Equal(t, 1, client.accountsCreated)
	require.Empty(t, client.reserve, "已有组合不改资金设置")
	require.Empty(t, client.resumed, "已有组合的暂停状态不动")
	require.Equal(t, []*tradepb.LogicalAccountMember{
		{TradingAccountId: "first", Priority: 1},
		{TradingAccountId: client.accounts[1].TradingAccountId, Priority: 2},
	}, client.logicals[0].Members)
}

// 实例已在：只启用，不碰 Trade（账户可能已被挪到别的组合）。
func TestSetupStartPaperExampleExistingInstanceSkipsTrade(t *testing.T) {
	deps, snapshot, repository := paperStartFixture(t, true)
	client := startClient()
	paper := loadRepoStrategyExamples(t).Paper["crypto"]
	client.instances = []*strategypb.StrategyInstance{{InstanceId: paper.InstanceID, Enabled: true}}
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "unchanged", summary.Paper)
	require.Zero(t, client.accountsCreated)
	require.Empty(t, client.logicals)
}

// 合成任务在源任务启用后才启用（可逐级）；源任务是手动启用的、没启用时不动。
func TestSetupStartEnablesResampleAfterItsSource(t *testing.T) {
	client := startClient()
	resampleTask := func(id, source string) *collectorpb.CollectionTask {
		params, err := structpb.NewStruct(map[string]any{"source_task_id": source})
		require.NoError(t, err)
		return &collectorpb.CollectionTask{TaskId: id, CollectParams: params}
	}
	client.resample = []*collectorpb.CollectionTask{resampleTask("r2", "r1"), resampleTask("r1", "a"), resampleTask("rm", "m")}
	client.tasks = append(client.tasks, &collectorpb.CollectionTask{TaskId: "m"})
	summary, err := runSetupStart(context.Background(), setupDeps{}, client, testSetupSnapshot(t), startRepository(t), "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "r1", "r2"}, client.enabled)
	require.Equal(t, 4, summary.TasksEnabled)
	require.Equal(t, 1, client.triggers)
}

// 只放定义的示例：内容照文件原样登记，不建实例，没有部署 Trade 也登记；登记失败只提示，不挡后面的默认示例。
func TestSetupStartRegistersDefinitionExamples(t *testing.T) {
	deps, snapshot, repository := paperStartFixture(t, false)
	client := startClient()
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	ids := []string{"default_funding_carry_leveraged_1h", "default_funding_carry_spot_swap_1h"}
	require.Equal(t, ids, summary.Definitions)
	seed := loadRepoStrategyExamples(t)
	for index, item := range seed.Definitions["crypto"] {
		raw, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(item.DSL)))
		require.NoError(t, err)
		require.Equal(t, string(raw), client.definitions[ids[index]])
		require.Equal(t, "default_"+strings.TrimSuffix(filepath.Base(item.DSL), ".yaml"), item.StrategyID)
	}
	for _, instance := range client.instances {
		require.NotContains(t, ids, instance.GetStrategyId(), "只放定义，不建实例")
	}

	client = startClient()
	client.strategyErrs = map[string]error{ids[0]: errors.New("包含未知字段")}
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, ids[1:], summary.Definitions)
	require.Contains(t, strings.Join(summary.Notes, "\n"), ids[0]+" 没有登记上")
	require.Equal(t, "created", summary.Strategy)

	path := filepath.Join(t.TempDir(), "examples.yaml")
	require.NoError(t, os.WriteFile(path, []byte("definitions:\n  - {space_id: crypto, strategy_id: x}\n"), 0o600))
	_, err = loadStrategyExamples(path)
	require.ErrorContains(t, err, "definitions 缺少 dsl")
}

// 没有部署 Trade：观察实例照建，模拟组合示例跳过并说明。
func TestSetupStartSkipsPaperExampleWithoutTrade(t *testing.T) {
	deps, snapshot, repository := paperStartFixture(t, false)
	client := startClient()
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "created", summary.Strategy)
	require.Equal(t, "observation", summary.Paper)
	require.Empty(t, client.accounts)
	require.Empty(t, client.confirmed)
	require.Contains(t, strings.Join(summary.Notes, "\n"), "没有部署 Trade")
}

// 用户往默认组合里加了不是模拟账户的成员：照常挂组合，但不自动确认下单（实盘下单要用户同意）；确认失败只写提示。
func TestSetupStartPaperExampleConfirmsOnlyAllPaperPortfolio(t *testing.T) {
	paper := loadRepoStrategyExamples(t).Paper["crypto"]
	deps, snapshot, repository := paperStartFixture(t, true)
	client := startClient()
	client.accounts = []*tradepb.TradingAccount{{TradingAccountId: "live", Name: "实盘", Status: "ENABLED"}}
	client.logicals = []*tradepb.LogicalAccount{{LogicalAccountId: "mine", Name: paper.LogicalName, Members: []*tradepb.LogicalAccountMember{{TradingAccountId: "live"}}}}
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "created", summary.Paper)
	require.Empty(t, client.confirmed)
	require.Contains(t, strings.Join(summary.Notes, "\n"), "没有自动确认")

	// 复用了上次运行留下的暂停组合：照常确认，但提示要先恢复自动执行。
	deps, snapshot, repository = paperStartFixture(t, true)
	client = startClient()
	client.logicals = []*tradepb.LogicalAccount{{LogicalAccountId: "paused", Name: paper.LogicalName, AutomationState: "PAUSED"}}
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, []string{paper.InstanceID}, client.confirmed)
	require.Contains(t, strings.Join(summary.Notes, "\n"), "trade logical resume --space-id crypto --logical-account-id paused")

	deps, snapshot, repository = paperStartFixture(t, true)
	client = startClient()
	client.confirmErr = errors.New("boom")
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err, "确认失败不让 setup start-space 失败")
	require.Contains(t, strings.Join(summary.Notes, "\n"), "自动确认下单失败")
}

// 股票空间的示例各挂一个子账户的组合：A 股 CNY、港股 HKD、美股 USD，佣金取 taker 费率，股票不传保证金模式。
func TestSetupStartStockPaperExamplesUseTheirOwnMarket(t *testing.T) {
	examples := loadRepoStrategyExamples(t)
	cn, hk, us := examples.Paper["stockcn"], examples.Paper["stockhk"], examples.Paper["stockus"]
	for _, example := range []paperExample{cn, hk, us} {
		require.Len(t, example.Accounts, 1, "%s 的默认组合只有一个子账户", example.SpaceID)
	}
	require.Len(t, examples.Paper["crypto"].Accounts, 2, "只有 crypto 的默认组合是多子账户")
	require.Equal(t, []string{"ashare", "equity", "CNY", "10000000", "0.00025"}, []string{cn.Accounts[0].Exchange, cn.Market, cn.SettlementAsset, cn.Accounts[0].InitialBalance, cn.Accounts[0].TakerFeeRate})
	require.Equal(t, []string{"hkex", "equity", "HKD", "10000000", "0.0003"}, []string{hk.Accounts[0].Exchange, hk.Market, hk.SettlementAsset, hk.Accounts[0].InitialBalance, hk.Accounts[0].TakerFeeRate})
	require.Equal(t, []string{"usstock", "equity", "USD", "100000", "0.0001", "default_dual_ma_us_5m"}, []string{us.Accounts[0].Exchange, us.Market, us.SettlementAsset, us.Accounts[0].InitialBalance, us.Accounts[0].TakerFeeRate, us.InstanceID})
	_, observed := examples.Observation["stockus"]
	require.False(t, observed, "美股不再只建观察示例")

	client := &fakeStartClient{}
	portfolio, err := setupStartPaperPortfolio(context.Background(), client, "stockcn", cn, time.Millisecond)
	require.NoError(t, err)
	require.True(t, portfolio.AllPaper)
	require.False(t, portfolio.Paused, "新建的组合已恢复自动执行")
	logicalID := portfolio.ID
	require.Equal(t, []string{"默认A股模拟账户|ashare|equity|CNY|10000000|0.00025|"}, client.paperAccounts)
	require.Equal(t, []string{"CNY"}, client.logicalAssets)
	require.Equal(t, []string{logicalID + "=0.02"}, client.reserve)
}

// 数据集一直没登记：报清楚是哪个数据集、去哪里看。
func TestSetupStartWaitDatasetTimesOut(t *testing.T) {
	client := &fakeStartClient{datasetMisses: 1 << 30}
	err := setupStartWaitDataset(context.Background(), client, "crypto", "dataset_x", time.Millisecond, 10*time.Millisecond)
	require.ErrorContains(t, err, "源数据集 dataset_x")
	require.ErrorContains(t, err, "collector task list --space-id crypto")
}

// 仓库里的种子：合成任务、合约 5m 因子任务与示例策略文件互相对得上。
func TestPaperExampleMatchesRepositorySeeds(t *testing.T) {
	paper := loadRepoStrategyExamples(t).Paper["crypto"]
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(paper.DSL)))
	require.NoError(t, err)
	require.Contains(t, string(raw), "bar: 5m")
	plan, err := loadFactorPlan(filepath.Join(root, filepath.FromSlash(defaultFactorSeed)), storagepolicy.Default(), "crypto")
	require.NoError(t, err)
	idx := slices.IndexFunc(plan.Tasks, func(task setupFactorTask) bool { return task.TaskID == paper.FactorTask })
	require.GreaterOrEqual(t, idx, 0)
	seed, err := os.ReadFile(filepath.Join(root, "config", "setup", "collection-tasks.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(seed), "task_id: "+strings.TrimPrefix(plan.Tasks[idx].SourceDatasetID, "dataset_"), "5m 因子任务读内置合成任务的结果")
}

// 股票空间：源数据集已经补完历史，给每个因子任务提交一次补算，覆盖 [补齐起点, 现在)，作业 ID 按任务固定。
func TestSetupStartRecalcSubmitsWhenSeedDone(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 30, 45, 0, time.UTC)
	clock := func() time.Time { return now }
	client := &fakeStartClient{seeds: []*collectorpb.HistorySeed{{DatasetId: "ds_cn", Frequency: "5m", Status: "done", TargetFrom: "2026-02-03T01:35:00Z"}}}
	tasks := []setupFactorTask{{TaskID: "ftask_cn_5m", SourceDatasetID: "ds_cn", Freq: "5m"}}
	recalc, notes := setupStartRecalc(context.Background(), client, "stockcn", tasks, clock)
	require.Equal(t, "submitted", recalc)
	require.Len(t, notes, 1)
	require.Equal(t, []string{"ftask_cn_5m|setup-start-ftask_cn_5m|2026-02-03T01:35:00Z|2026-11-29T02:30:00Z"}, client.recalcs)
}

// 还在补历史、还没有补齐记录、记录读不出来：都不等，提示里先给不用填参数的重跑，再给手工命令。
func TestSetupStartRecalcDoesNotWaitAndPrintsCommand(t *testing.T) {
	clock := func() time.Time { return time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC) }
	tasks := []setupFactorTask{{TaskID: "ftask_hk_5m", SourceDatasetID: "ds_hk", Freq: "5m"}}
	// 补齐起点已知：直接填进 --from，不留占位符。
	running := &fakeStartClient{seeds: []*collectorpb.HistorySeed{{DatasetId: "ds_hk", Frequency: "5m", Status: "running", TargetFrom: "2026-11-02T01:35:00Z"}}}
	recalc, notes := setupStartRecalc(context.Background(), running, "stockhk", tasks, clock)
	require.Equal(t, "waiting", recalc)
	require.Empty(t, running.recalcs)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], "还在补历史")
	require.Contains(t, notes[0], "factor recalc submit --avoid auto --space-id stockhk --task-id ftask_hk_5m --job-id setup-start-ftask_hk_5m --from 2026-11-02T01:35:00Z")
	require.NotContains(t, notes[0], "<补齐起点")
	// 不用填参数的做法排在手工命令之前。
	require.Less(t, strings.Index(notes[0], "重跑 moox-cli setup start-space --space-id stockhk"), strings.Index(notes[0], "factor recalc submit"))

	// 补齐中的合成数据集 target_from 还是空的：不能当成「没有可算的历史」静默跳过。
	noFrom := &fakeStartClient{seeds: []*collectorpb.HistorySeed{{DatasetId: "ds_hk", Frequency: "5m", Status: "running"}}}
	recalc, notes = setupStartRecalc(context.Background(), noFrom, "stockhk", tasks, clock)
	require.Equal(t, "waiting", recalc)
	require.Empty(t, noFrom.recalcs)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], "还在补历史")
	require.Contains(t, notes[0], "重跑 moox-cli setup start-space --space-id stockhk")
	require.Contains(t, notes[0], "<补齐起点", "起点不知道时才留占位符")

	// 还没有补齐记录：可能是巡检还没建，也可能这个数据集本来就不补历史，单独给话。
	missing := &fakeStartClient{}
	recalc, notes = setupStartRecalc(context.Background(), missing, "stockhk", tasks, clock)
	require.Equal(t, "waiting", recalc)
	require.Empty(t, missing.recalcs)
	require.Contains(t, notes[0], "还没有补齐记录")
	require.Contains(t, notes[0], "不补历史")
	require.Contains(t, notes[0], "重跑 moox-cli setup start-space --space-id stockhk")

	flaky := &flakySeedClient{fakeStartClient: &fakeStartClient{}, fails: 1}
	recalc, notes = setupStartRecalc(context.Background(), flaky, "stockhk", tasks, clock)
	require.Equal(t, "waiting", recalc)
	require.Contains(t, notes[0], "补齐记录读不出来")
	require.Contains(t, notes[0], "重跑 moox-cli setup start-space --space-id stockhk")
}

// 源数据集没有补进来的历史（没有起点、补齐失败）：跳过，不提交也不提示。
func TestSetupStartRecalcSkipsSeedWithoutHistory(t *testing.T) {
	clock := func() time.Time { return time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC) }
	client := &fakeStartClient{seeds: []*collectorpb.HistorySeed{{DatasetId: "ds_us", Frequency: "5m", Status: "failed", TargetFrom: "2026-11-02T01:35:00Z"}}}
	tasks := []setupFactorTask{{TaskID: "ftask_us_5m", SourceDatasetID: "ds_us", Freq: "5m"}}
	recalc, notes := setupStartRecalc(context.Background(), client, "stockus", tasks, clock)
	require.Empty(t, recalc)
	require.Empty(t, notes)
	require.Empty(t, client.recalcs)
}

// 查询补齐记录偶发失败时继续等，不让 setup start-space 失败；记录为 failed（历史没补）时不提交。
type flakySeedClient struct {
	*fakeStartClient
	fails int
}

func (f *flakySeedClient) HistorySeeds(ctx context.Context, spaceID string) ([]*collectorpb.HistorySeed, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("gateway timeout")
	}
	return f.fakeStartClient.HistorySeeds(ctx, spaceID)
}

// 一批任务里补齐状态不同：补完的提交，补齐失败的跳过。
func TestSetupStartRecalcSubmitsOnlyTasksWithHistory(t *testing.T) {
	clock := func() time.Time { return time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC) }
	client := &fakeStartClient{seeds: []*collectorpb.HistorySeed{
		{DatasetId: "ds_cn", Frequency: "5m", Status: "done", TargetFrom: "2026-02-03T01:35:00Z"},
		{DatasetId: "ds_hk", Frequency: "5m", Status: "failed", TargetFrom: "2026-11-02T01:35:00Z"},
	}}
	tasks := []setupFactorTask{{TaskID: "ftask_cn_5m", SourceDatasetID: "ds_cn", Freq: "5m"}, {TaskID: "ftask_hk_5m", SourceDatasetID: "ds_hk", Freq: "5m"}}
	recalc, _ := setupStartRecalc(context.Background(), client, "stockcn", tasks, clock)
	require.Equal(t, "submitted", recalc)
	require.Len(t, client.recalcs, 1)
	require.True(t, strings.HasPrefix(client.recalcs[0], "ftask_cn_5m|"))
}

// 同 ID 的补算作业已经失败或取消（例如写 Storage 超时）：依次换 -r1、-r2 再交；停在第一个没失败的作业上，
// 重跑不会再交一份全量补算；还在跑或成功的不重交。
func TestSetupStartRecalcResubmitsFailedJob(t *testing.T) {
	from, to := time.Date(2026, 2, 5, 1, 30, 0, 0, time.UTC), time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	client := &fakeStartClient{recalcStatus: map[string]string{
		"setup-start-ftask_cn_5m": "failed", "setup-start-ftask_cn_5m-r1": "cancelled", "setup-start-ftask_hk_5m": "running",
	}}
	require.NoError(t, setupStartSubmitRecalc(context.Background(), client, "stockcn", "ftask_cn_5m", from, to))
	require.NoError(t, setupStartSubmitRecalc(context.Background(), client, "stockhk", "ftask_hk_5m", from, to))
	ids := func() []string {
		var out []string
		for _, item := range client.recalcs {
			out = append(out, strings.Split(item, "|")[1])
		}
		return out
	}
	require.Equal(t, []string{"setup-start-ftask_cn_5m", "setup-start-ftask_cn_5m-r1", "setup-start-ftask_cn_5m-r2", "setup-start-ftask_hk_5m"}, ids())

	// 重跑：-r2 已在跑，停在它上面。
	client.recalcs = nil
	client.recalcStatus["setup-start-ftask_cn_5m-r2"] = "running"
	require.NoError(t, setupStartSubmitRecalc(context.Background(), client, "stockcn", "ftask_cn_5m", from, to))
	require.Equal(t, []string{"setup-start-ftask_cn_5m", "setup-start-ftask_cn_5m-r1", "setup-start-ftask_cn_5m-r2"}, ids())

	// 全部失败：有上限，报错交给调用方写提示。
	client.recalcs = nil
	for i := 1; i <= setupStartRecalcRetries; i++ {
		client.recalcStatus[fmt.Sprintf("setup-start-ftask_cn_5m-r%d", i)] = "failed"
	}
	require.ErrorContains(t, setupStartSubmitRecalc(context.Background(), client, "stockcn", "ftask_cn_5m", from, to), "失败了 6 次")
}

type typedStartGateway struct {
	handle func(ctx context.Context, service, method string, req, rsp any) error
}

func (g typedStartGateway) Invoke(ctx context.Context, service, method string, req, rsp any) error {
	return g.handle(ctx, service, method, req, rsp)
}

func TestGatewayStartClientTypedCalls(t *testing.T) {
	okRet := &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
	var seenSpaces []string
	var createdAccounts []*tradepb.CreateTradingAccountReq
	var createdLogical *tradepb.CreateLogicalAccountReq
	var updatedFunds *tradepb.UpdateLogicalAccountFundSettingsReq

	gw := typedStartGateway{handle: func(ctx context.Context, service, method string, req, rsp any) error {
		seenSpaces = append(seenSpaces, service+"."+method+":"+gatewayclient.CallMetadataFromContext(ctx).SpaceID)
		switch method {
		case "ListStrategyInstances":
			_ = req.(*strategypb.ListStrategyInstancesReq)
			out := rsp.(*strategypb.ListStrategyInstancesRsp)
			out.RetInfo = okRet
			out.Instances = []*strategypb.StrategyInstance{{InstanceId: "inst_1", Enabled: true}}
		case "CreateStrategy":
			out := rsp.(*strategypb.CreateStrategyRsp)
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_CONFLICT, Msg: "already exists"}
		case "SyncSubjects":
			out := rsp.(*collectorpb.SyncSubjectsRsp)
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_CONFLICT, Msg: "busy"}
		case "CreateTradingAccount":
			createdAccounts = append(createdAccounts, req.(*tradepb.CreateTradingAccountReq))
			out := rsp.(*tradepb.CreateTradingAccountRsp)
			out.RetInfo = okRet
			out.Account = &tradepb.TradingAccount{TradingAccountId: "acct_1"}
		case "CreateLogicalAccount":
			createdLogical = req.(*tradepb.CreateLogicalAccountReq)
			out := rsp.(*tradepb.CreateLogicalAccountRsp)
			out.RetInfo = okRet
			out.LogicalAccount = &tradepb.LogicalAccount{LogicalAccountId: "logical_1"}
		case "GetLogicalAccount":
			out := rsp.(*tradepb.GetLogicalAccountRsp)
			out.RetInfo = okRet
			out.LogicalAccount = &tradepb.LogicalAccount{
				LogicalAccountId: "logical_1",
				FundSettings:     &tradepb.FundSettings{BnbDiscount: true, DustConvertIntervalDays: 7},
			}
		case "UpdateLogicalAccountFundSettings":
			updatedFunds = req.(*tradepb.UpdateLogicalAccountFundSettingsReq)
			out := rsp.(*tradepb.UpdateLogicalAccountFundSettingsRsp)
			out.RetInfo = okRet
		default:
			return fmt.Errorf("unexpected %s.%s", service, method)
		}
		return nil
	}}

	client := gatewayStartClient{gateway: gw}
	instances, err := client.Instances(context.Background(), "crypto")
	require.NoError(t, err)
	require.Len(t, instances, 1)
	require.Equal(t, "inst_1", instances[0].GetInstanceId())

	require.NoError(t, client.EnsureStrategy(context.Background(), "crypto", "s1", "name: s1"), "CONFLICT 视为已存在")

	_, err = client.SyncSubjects(context.Background(), "crypto", "tag_a")
	require.ErrorIs(t, err, errSubjectSyncBusy)

	examples := loadRepoStrategyExamples(t)
	crypto, stockcn := examples.Paper["crypto"], examples.Paper["stockcn"]
	id, err := client.CreatePaperAccount(context.Background(), "crypto", crypto, crypto.Accounts[1])
	require.NoError(t, err)
	require.Equal(t, "acct_1", id)
	require.Equal(t, []string{"默认币安合约模拟账户", "binance", "50000", "2"}, []string{createdAccounts[0].GetName(), createdAccounts[0].GetExchange(), createdAccounts[0].GetPaper().GetInitialBalance(), createdAccounts[0].GetPaper().GetLeverage()})
	_, err = client.CreatePaperAccount(context.Background(), "stockcn", stockcn, stockcn.Accounts[0])
	require.NoError(t, err)
	require.Len(t, createdAccounts, 2)
	require.Equal(t, "CROSS", createdAccounts[0].GetMarginMode(), "永续模拟账户带 CROSS 保证金模式")
	require.Empty(t, createdAccounts[1].GetMarginMode(), "股票模拟账户不设保证金模式")
	require.Empty(t, createdAccounts[1].GetPaper().GetLeverage(), "股票模拟账户不设杠杆")
	require.Equal(t, "1", createdAccounts[0].GetPaper().GetSlippageBps())

	logicalID, err := client.CreatePaperLogical(context.Background(), "crypto", "默认合约模拟组合", "USDT")
	require.NoError(t, err)
	require.Equal(t, "logical_1", logicalID)
	require.Equal(t, tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER, createdLogical.GetEnvironment())
	require.Equal(t, tradepb.ControlMode_CONTROL_MODE_STRATEGY, createdLogical.GetControlMode())

	require.NoError(t, client.SetReserveRatio(context.Background(), "crypto", "logical_1", "0.05"))
	require.Equal(t, "0.05", updatedFunds.GetSettings().GetReserveRatio())
	require.True(t, updatedFunds.GetSettings().GetBnbDiscount(), "保留组合已有资金设置")
	require.Equal(t, int32(7), updatedFunds.GetSettings().GetDustConvertIntervalDays())
	require.Contains(t, seenSpaces, strategyMgr+".ListStrategyInstances:crypto")
}

func TestLoadStrategyExamplesRejectsInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	unknownField := filepath.Join(dir, "unknown.yaml")
	require.NoError(t, os.WriteFile(unknownField, []byte("observation:\n  - space_id: crypto\n    bogus: 1\n"), 0o600))
	_, err := loadStrategyExamples(unknownField)
	require.ErrorContains(t, err, "bogus")

	dupSpace := filepath.Join(dir, "dup.yaml")
	require.NoError(t, os.WriteFile(dupSpace, []byte(`observation:
  - {space_id: crypto, strategy_id: s1, instance_id: i1, market: swap, factor_task: f1, dsl: a.yaml}
  - {space_id: crypto, strategy_id: s2, instance_id: i2, market: swap, factor_task: f2, dsl: b.yaml}
`), 0o600))
	_, err = loadStrategyExamples(dupSpace)
	require.ErrorContains(t, err, "重复声明")

	account := `{name: a, exchange: binance, initial_balance: "100", maker_fee_rate: "0", taker_fee_rate: "0"}`
	for name, tc := range map[string]struct{ body, want string }{
		"missing_reserve": {`logical_name: l, settlement_asset: USDT, accounts: [` + account + `]`, "reserve_ratio"},
		"no_accounts":     {`logical_name: l, settlement_asset: USDT, reserve_ratio: "0"`, "缺少 accounts"},
		"account_field":   {`logical_name: l, settlement_asset: USDT, reserve_ratio: "0", accounts: [{name: a, exchange: binance, initial_balance: "100", maker_fee_rate: "0"}]`, "accounts[0] 缺少 taker_fee_rate"},
		"duplicate_name":  {`logical_name: l, settlement_asset: USDT, reserve_ratio: "0", accounts: [` + account + `, ` + account + `]`, "子账户名 \"a\" 重复"},
	} {
		path := filepath.Join(dir, name+".yaml")
		require.NoError(t, os.WriteFile(path, []byte("paper:\n  - {space_id: crypto, strategy_id: s1, instance_id: i1, market: swap, factor_task: f1, dsl: a.yaml, "+tc.body+"}\n"), 0o600))
		_, err = loadStrategyExamples(path)
		require.ErrorContains(t, err, tc.want, name)
	}
}
