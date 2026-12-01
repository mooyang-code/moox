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
	"github.com/mooyang-code/moox/packages/storagepolicy"
	"github.com/stretchr/testify/require"
)

type fakeStartClient struct {
	tasks     []rpcclient.CollectionTaskSummary
	instances []setupStartInstance
	online    bool
	enabled   []string
	triggers  int
	created   int
	strategy  int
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
	accounts        []setupStartAccount
	logicals        []setupStartLogical
	accountsCreated int
	membersAdded    int
	reserve         []string
	resample        []rpcclient.CollectionTaskSummary
	// sessionMisses 是加成员时还要返回“会话还没有启动”的次数。
	sessionMisses int
	resumed       []string
	// seeds 是 HistorySeeds 的返回；seedRuns 是补齐记录还要显示 running 的查询次数。
	seeds    []setupStartSeed
	seedRuns int
	// recalcs 记下提交的补算：任务 ID|作业 ID|起点|终点；recalcStatus 是已有作业 ID 的状态（重复提交时原样返回）。
	recalcs      []string
	recalcStatus map[string]string
	// confirmed 记下确认下单的实例；confirmErr 非空时确认返回它。
	confirmed  []string
	confirmErr error
	// paperAccounts 记下新建模拟账户的参数：名称|交易所|市场|结算币种|初始资金|taker 费率；logicalAssets 记下新建组合的结算币种。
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

func (f *fakeStartClient) HistorySeeds(context.Context, string) ([]setupStartSeed, error) {
	seeds := slices.Clone(f.seeds)
	if f.seedRuns > 0 {
		f.seedRuns--
		for i := range seeds {
			seeds[i].Status = "running"
		}
	}
	return seeds, nil
}
func (f *fakeStartClient) SubmitRecalc(_ context.Context, _, taskID, jobID string, from, to time.Time) (string, error) {
	f.recalcs = append(f.recalcs, taskID+"|"+jobID+"|"+from.Format(time.RFC3339)+"|"+to.Format(time.RFC3339))
	if status, ok := f.recalcStatus[jobID]; ok {
		return status, nil
	}
	return "queued", nil
}

func (f *fakeStartClient) Tasks(context.Context, string) ([]rpcclient.CollectionTaskSummary, error) {
	return f.tasks, nil
}
func (f *fakeStartClient) ResampleTasks(context.Context, string) ([]rpcclient.CollectionTaskSummary, error) {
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
		return errors.New("UpdateTask rejected: 所选标签没有有效标的")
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
func (f *fakeStartClient) Instances(context.Context, string) ([]setupStartInstance, error) {
	return f.instances, nil
}
func (f *fakeStartClient) EnsureStrategy(context.Context, string, string, string) error {
	f.strategy++
	return nil
}
func (f *fakeStartClient) CreateInstance(_ context.Context, instance setupStartInstance) error {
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
func (f *fakeStartClient) TradingAccounts(context.Context, string) ([]setupStartAccount, error) {
	return f.accounts, nil
}
func (f *fakeStartClient) CreatePaperAccount(_ context.Context, _ string, paper paperExample) (string, error) {
	id := "acct-" + strings.Repeat("x", len(f.accounts)+1)
	f.accounts = append(f.accounts, setupStartAccount{ID: id, Name: paper.AccountName, Status: "ENABLED", Paper: []byte(`{}`)})
	f.paperAccounts = append(f.paperAccounts, strings.Join([]string{paper.AccountName, paper.Exchange, paper.Market, paper.SettlementAsset, paper.InitialBalance, paper.TakerFeeRate}, "|"))
	f.accountsCreated++
	return id, nil
}
func (f *fakeStartClient) LogicalAccounts(context.Context, string) ([]setupStartLogical, error) {
	return f.logicals, nil
}
func (f *fakeStartClient) CreatePaperLogical(_ context.Context, _, name, settlementAsset string) (string, error) {
	id := "logical-" + strings.Repeat("x", len(f.logicals)+1)
	f.logicalAssets = append(f.logicalAssets, settlementAsset)
	f.logicals = append(f.logicals, setupStartLogical{ID: id, Name: name})
	return id, nil
}
func (f *fakeStartClient) AddLogicalMember(_ context.Context, _, logicalID, accountID string) error {
	if f.sessionMisses > 0 {
		f.sessionMisses--
		return fmt.Errorf("AddLogicalAccountMember: %w", &rpcBusinessError{Code: "19", Msg: "交易账户会话还没有启动"})
	}
	for i := range f.logicals {
		if f.logicals[i].ID == logicalID {
			f.logicals[i].Members = append(f.logicals[i].Members, setupStartMember{AccountID: accountID})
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

func startRepository(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	examples := []spaceExample{}
	for _, example := range spaceExamples {
		examples = append(examples, example)
	}
	for _, paper := range spacePaperExamples {
		examples = append(examples, paper.spaceExample)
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
	return &fakeStartClient{online: true, tasks: []rpcclient.CollectionTaskSummary{{TaskID: "a"}, {TaskID: "b"}}}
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
	client.tasks = append(client.tasks, rpcclient.CollectionTaskSummary{TaskID: "m", TaskName: "手动任务"})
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
	example := spaceExamples["crypto"]
	status, err := setupStartStrategy(context.Background(), client, repository, "crypto", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	status, err = setupStartStrategy(context.Background(), client, repository, "crypto", example, "")
	require.NoError(t, err)
	require.Equal(t, "unchanged", status, "重复运行不重复创建")
	require.Equal(t, 1, client.created)

	// 默认示例不写 factor_params，不独占关联任务：用户自己的实例也引用这个任务时照常创建。
	shared := startClient()
	shared.instances = []setupStartInstance{{InstanceID: "mine", FactorTasks: map[string]string{example.Market: example.FactorTask}}}
	status, err = setupStartStrategy(context.Background(), shared, repository, "crypto", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	require.Equal(t, 1, shared.created)
}

func TestSetupStartPrerequisitesDependOnSpace(t *testing.T) {
	manifest := &topology.Config{}
	require.ErrorContains(t, setupStartPrerequisites(manifest, "crypto"), "start_prerequisite_missing")
	require.ErrorContains(t, setupStartPrerequisites(manifest, "stockcn"), "scf_plan")
}

func TestSetupStartEnableTaskRetriesWhileSubjectsNotResolvable(t *testing.T) {
	client := &fakeStartClient{subjectMisses: 2, syncBusy: 1, syncSubjects: 300}
	task := rpcclient.CollectionTaskSummary{TaskID: "a", TagIDs: []string{"cn_hs300"}}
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
	task := rpcclient.CollectionTaskSummary{TaskID: "spot", TagIDs: []string{"binance_spot"}}
	require.NoError(t, setupStartEnableTask(context.Background(), client, "crypto", task, time.Millisecond, time.Minute))
	require.Equal(t, 41, client.syncs, "正忙 40 轮后第 41 次同步成功")
	require.Equal(t, []string{"spot"}, client.enabled)
}

// 到时限仍在排队：报清楚在等什么、下一步做什么，不原样返回控制面的“没有有效标的”。
func TestSetupStartEnableTaskExplainsTimeout(t *testing.T) {
	task := rpcclient.CollectionTaskSummary{TaskID: "spx", TagIDs: []string{"us_spx"}}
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
	require.Error(t, setupStartEnableTask(context.Background(), client, "crypto", rpcclient.CollectionTaskSummary{TaskID: "a"}, time.Millisecond, time.Minute))
	require.Equal(t, 1, client.enableCalls)
}

func TestSetupStartStockCNExampleUsesItsOwnTask(t *testing.T) {
	repository := startRepository(t)
	client := startClient()
	example := spacePaperExamples["stockcn"].spaceExample
	status, err := setupStartStrategy(context.Background(), client, repository, "stockcn", example, "")
	require.NoError(t, err)
	require.Equal(t, "created", status)
	require.Equal(t, []setupStartInstance{{InstanceID: "default_dual_ma_cn_5m", StrategyID: "default_dual_ma_cn_5m", SpaceID: "stockcn", FactorTasks: map[string]string{"equity": "ftask_cn_5m"}, Enabled: true}}, client.instances)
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
	example := spacePaperExamples["stockhk"].spaceExample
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
	require.Equal(t, []setupStartInstance{{InstanceID: "default_dual_ma_hk_5m", StrategyID: "default_dual_ma_hk_5m", SpaceID: "stockhk", FactorTasks: map[string]string{"equity": "ftask_hk_5m"}, Enabled: true}}, client.instances)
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
	require.True(t, factor.plan.ResumeDisabled, "setup start 导入默认种子时，上次加了没启用的成员要接着启用")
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

// 部署了 Trade：建模拟账户、组合（设资金预留）、成员，挂组合的实例；再跑一遍全部复用，不重复创建。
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
	paper := spacePaperExamples["crypto"]
	require.Len(t, client.accounts, 1)
	require.Len(t, client.logicals, 1)
	logicalID := client.logicals[0].ID
	require.Equal(t, []string{logicalID + "=0.05"}, client.reserve)
	require.Equal(t, []string{logicalID}, client.resumed, "新建的组合默认暂停，要恢复自动执行")
	require.Equal(t, []setupStartMember{{AccountID: client.accounts[0].ID}}, client.logicals[0].Members)
	require.Contains(t, client.instances, setupStartInstance{InstanceID: paper.InstanceID, StrategyID: paper.StrategyID, SpaceID: "crypto",
		FactorTasks: map[string]string{"swap": "ftask_swap_5m"}, LogicalAccountID: logicalID, Enabled: true})
	require.Equal(t, []string{paper.InstanceID}, client.confirmed, "组合里只有模拟账户，新建后直接确认下单")
	require.Contains(t, strings.Join(summary.Notes, "\n"), "已确认按目标在模拟账户里下单")
	require.Equal(t, []string{"默认合约模拟账户|binance|swap|USDT|100000|0.0005"}, client.paperAccounts)
	require.Equal(t, []string{"USDT"}, client.logicalAssets)

	client.triggers = 0 // fake 不记任务已启用，重跑时会再启用一遍
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "unchanged", summary.Paper)
	require.Equal(t, 1, client.accountsCreated)
	require.Len(t, client.logicals, 1)
	require.Equal(t, 1, client.membersAdded)
	require.Len(t, client.reserve, 1, "已有组合不改资金设置")
	require.Len(t, client.resumed, 1, "已有组合的暂停状态不动")
	require.Equal(t, 2, client.created)
	require.Len(t, client.confirmed, 1, "重跑不再确认：实例已在，是用户的")
}

// 同名账户是已关闭的模拟账户或实盘账户：账户名空间内唯一，没法新建，跳过示例并说明；同名组合已有时复用、只补成员。
func TestSetupStartPaperExampleSkipsWhenAccountNameTaken(t *testing.T) {
	paper := spacePaperExamples["crypto"]
	for _, taken := range []setupStartAccount{{ID: "closed", Name: paper.AccountName, Status: "DISABLED", Paper: []byte(`{}`)}, {ID: "live", Name: paper.AccountName, Status: "ENABLED"}} {
		deps, snapshot, repository := paperStartFixture(t, true)
		client := startClient()
		client.accounts = []setupStartAccount{taken}
		summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, "observation", summary.Paper)
		require.Zero(t, client.accountsCreated)
		require.Empty(t, client.confirmed)
		require.Contains(t, client.instances, setupStartInstance{InstanceID: paper.InstanceID, StrategyID: paper.StrategyID, SpaceID: "crypto",
			FactorTasks: map[string]string{"swap": "ftask_swap_5m"}, Enabled: true}, "按观察实例建，不挂账户")
		require.Contains(t, strings.Join(summary.Notes, "\n"), "已被一个不是启用中模拟账户的账户占用")
	}

	client := &fakeStartClient{logicals: []setupStartLogical{{ID: "mine", Name: paper.LogicalName}}}
	portfolio, err := setupStartPaperPortfolio(context.Background(), client, "crypto", paper, time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "mine", portfolio.ID)
	require.True(t, portfolio.AllPaper)
	require.True(t, portfolio.Paused, "复用的组合没有 ACTIVE 状态就是暂停的")
	require.Equal(t, 1, client.accountsCreated)
	require.Empty(t, client.reserve, "已有组合不改资金设置")
	require.Empty(t, client.resumed, "已有组合的暂停状态不动")
	require.Equal(t, []setupStartMember{{AccountID: client.accounts[0].ID}}, client.logicals[0].Members)
}

// 实例已在：只启用，不碰 Trade（账户可能已被挪到别的组合）。
func TestSetupStartPaperExampleExistingInstanceSkipsTrade(t *testing.T) {
	deps, snapshot, repository := paperStartFixture(t, true)
	client := startClient()
	paper := spacePaperExamples["crypto"]
	client.instances = []setupStartInstance{{InstanceID: paper.InstanceID, Enabled: true}}
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "unchanged", summary.Paper)
	require.Zero(t, client.accountsCreated)
	require.Empty(t, client.logicals)
}

// 合成任务在源任务启用后才启用（可逐级）；源任务是手动启用的、没启用时不动。
func TestSetupStartEnablesResampleAfterItsSource(t *testing.T) {
	client := startClient()
	client.resample = []rpcclient.CollectionTaskSummary{{TaskID: "r2"}, {TaskID: "r1"}, {TaskID: "rm"}}
	client.resample[0].CollectParams.SourceTaskID = "r1"
	client.resample[1].CollectParams.SourceTaskID = "a"
	client.resample[2].CollectParams.SourceTaskID = "m"
	client.tasks = append(client.tasks, rpcclient.CollectionTaskSummary{TaskID: "m"})
	summary, err := runSetupStart(context.Background(), setupDeps{}, client, testSetupSnapshot(t), startRepository(t), "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "r1", "r2"}, client.enabled)
	require.Equal(t, 4, summary.TasksEnabled)
	require.Equal(t, 1, client.triggers)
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
	paper := spacePaperExamples["crypto"]
	deps, snapshot, repository := paperStartFixture(t, true)
	client := startClient()
	client.accounts = []setupStartAccount{{ID: "live", Name: "实盘", Status: "ENABLED"}}
	client.logicals = []setupStartLogical{{ID: "mine", Name: paper.LogicalName, Members: []setupStartMember{{AccountID: "live"}}}}
	summary, err := runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, "created", summary.Paper)
	require.Empty(t, client.confirmed)
	require.Contains(t, strings.Join(summary.Notes, "\n"), "没有自动确认")

	// 复用了上次运行留下的暂停组合：照常确认，但提示要先恢复自动执行。
	deps, snapshot, repository = paperStartFixture(t, true)
	client = startClient()
	client.logicals = []setupStartLogical{{ID: "paused", Name: paper.LogicalName, AutomationState: "PAUSED"}}
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, []string{paper.InstanceID}, client.confirmed)
	require.Contains(t, strings.Join(summary.Notes, "\n"), "trade logical resume --space-id crypto --logical-account-id paused")

	deps, snapshot, repository = paperStartFixture(t, true)
	client = startClient()
	client.confirmErr = errors.New("boom")
	summary, err = runSetupStart(context.Background(), deps, client, snapshot, repository, "crypto", time.Millisecond)
	require.NoError(t, err, "确认失败不让 setup start 失败")
	require.Contains(t, strings.Join(summary.Notes, "\n"), "自动确认下单失败")
}

// 股票空间的示例挂各自币种的模拟账户与组合：A 股 CNY、港股 HKD、美股 USD，佣金取 taker 费率，股票不传保证金模式。
func TestSetupStartStockPaperExamplesUseTheirOwnMarket(t *testing.T) {
	cn, hk, us := spacePaperExamples["stockcn"], spacePaperExamples["stockhk"], spacePaperExamples["stockus"]
	require.Equal(t, []string{"ashare", "equity", "CNY", "10000000", "0.00025"}, []string{cn.Exchange, cn.Market, cn.SettlementAsset, cn.InitialBalance, cn.TakerFeeRate})
	require.Equal(t, []string{"hkex", "equity", "HKD", "10000000", "0.0003"}, []string{hk.Exchange, hk.Market, hk.SettlementAsset, hk.InitialBalance, hk.TakerFeeRate})
	require.Equal(t, []string{"usstock", "equity", "USD", "100000", "0.0001", "default_dual_ma_us_5m"}, []string{us.Exchange, us.Market, us.SettlementAsset, us.InitialBalance, us.TakerFeeRate, us.InstanceID})
	_, observed := spaceExamples["stockus"]
	require.False(t, observed, "美股不再只建观察示例")

	client := &fakeStartClient{}
	portfolio, err := setupStartPaperPortfolio(context.Background(), client, "stockcn", cn, time.Millisecond)
	require.NoError(t, err)
	require.True(t, portfolio.AllPaper)
	require.False(t, portfolio.Paused, "新建的组合已恢复自动执行")
	logicalID := portfolio.ID
	require.Equal(t, []string{"默认A股模拟账户|ashare|equity|CNY|10000000|0.00025"}, client.paperAccounts)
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
	paper := spacePaperExamples["crypto"]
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

// 股票空间：源数据集补完历史后，给每个因子任务提交一次补算，覆盖 [补齐起点, 现在)，作业 ID 按任务固定。
func TestSetupStartRecalcSubmitsAfterSeedDone(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 30, 45, 0, time.UTC)
	clock := func() time.Time { return now }
	client := &fakeStartClient{seeds: []setupStartSeed{{DatasetID: "ds_cn", Frequency: "5m", Status: "done", TargetFrom: "2026-02-03T01:35:00Z"}}, seedRuns: 2}
	tasks := []setupFactorTask{{TaskID: "ftask_cn_5m", SourceDatasetID: "ds_cn", Freq: "5m"}}
	recalc, notes, err := setupStartRecalc(context.Background(), client, "stockcn", tasks, time.Millisecond, time.Hour, clock)
	require.NoError(t, err)
	require.Equal(t, "submitted", recalc)
	require.Len(t, notes, 1)
	require.Equal(t, []string{"ftask_cn_5m|setup-start-ftask_cn_5m|2026-02-03T01:35:00Z|2026-11-29T02:30:00Z"}, client.recalcs, "补历史中先等，补完才提交一次")
}

// 时限内没补完：不提交，提示里给出补算命令。
func TestSetupStartRecalcTimesOutWithCommand(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC)
	clock := func() time.Time { now = now.Add(time.Minute); return now }
	client := &fakeStartClient{seeds: []setupStartSeed{{DatasetID: "ds_hk", Frequency: "5m", Status: "done", TargetFrom: "2026-11-02T01:35:00Z"}}, seedRuns: 1000}
	tasks := []setupFactorTask{{TaskID: "ftask_hk_5m", SourceDatasetID: "ds_hk", Freq: "5m"}}
	recalc, notes, err := setupStartRecalc(context.Background(), client, "stockhk", tasks, time.Millisecond, 10*time.Minute, clock)
	require.NoError(t, err)
	require.Equal(t, "waiting", recalc)
	require.Empty(t, client.recalcs)
	require.Len(t, notes, 1)
	require.Contains(t, notes[0], "factor recalc submit --avoid auto --space-id stockhk --task-id ftask_hk_5m --job-id setup-start-ftask_hk_5m")
}

// 源数据集没有补齐记录（不补历史）：等记录出现的时限过后跳过，不提交。
func TestSetupStartRecalcSkipsWithoutSeed(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC)
	clock := func() time.Time { now = now.Add(time.Minute); return now }
	client := &fakeStartClient{}
	tasks := []setupFactorTask{{TaskID: "ftask_us_5m", SourceDatasetID: "ds_us", Freq: "5m"}}
	recalc, notes, err := setupStartRecalc(context.Background(), client, "stockus", tasks, time.Millisecond, time.Hour, clock)
	require.NoError(t, err)
	require.Empty(t, recalc)
	require.Empty(t, notes)
	require.Empty(t, client.recalcs)
}

// 查询补齐记录偶发失败时继续等，不让 setup start 失败；记录为 failed（历史没补）时不提交。
type flakySeedClient struct {
	*fakeStartClient
	fails int
}

func (f *flakySeedClient) HistorySeeds(ctx context.Context, spaceID string) ([]setupStartSeed, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("gateway timeout")
	}
	return f.fakeStartClient.HistorySeeds(ctx, spaceID)
}

func TestSetupStartRecalcToleratesSeedQueryErrorsAndSkipsFailedSeed(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	client := &flakySeedClient{fakeStartClient: &fakeStartClient{seeds: []setupStartSeed{
		{DatasetID: "ds_cn", Frequency: "5m", Status: "done", TargetFrom: "2026-02-03T01:35:00Z"},
		{DatasetID: "ds_hk", Frequency: "5m", Status: "failed", TargetFrom: "2026-11-02T01:35:00Z"},
	}}, fails: 2}
	tasks := []setupFactorTask{{TaskID: "ftask_cn_5m", SourceDatasetID: "ds_cn", Freq: "5m"}, {TaskID: "ftask_hk_5m", SourceDatasetID: "ds_hk", Freq: "5m"}}
	recalc, _, err := setupStartRecalc(context.Background(), client, "stockcn", tasks, time.Millisecond, time.Hour, clock)
	require.NoError(t, err)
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
