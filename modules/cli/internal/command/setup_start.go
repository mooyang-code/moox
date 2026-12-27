package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

const defaultStrategyExamplesSeed = "config/setup/strategy-examples.yaml"

// spaceExample 是 setup start-space 给一个空间创建的默认示例：观察实例（不挂账户）、它读的因子任务和策略文件。用固定 ID，重复运行能识别。
type spaceExample struct {
	SpaceID    string `yaml:"space_id"`
	StrategyID string `yaml:"strategy_id"`
	InstanceID string `yaml:"instance_id"`
	// Market 是 FactorTask 所属的市场（swap、equity）。
	Market     string `yaml:"market"`
	FactorTask string `yaml:"factor_task"`
	DSL        string `yaml:"dsl"`
}

// definitionExample 是只登记策略定义的示例：给人看写法、照着建，不建实例，也不检查因子任务。
type definitionExample struct {
	SpaceID    string `yaml:"space_id"`
	StrategyID string `yaml:"strategy_id"`
	DSL        string `yaml:"dsl"`
}

// paperExample 是 setup start-space 给一个空间创建的挂模拟组合的示例：模拟账户、组合、策略与实例。
// Trade 的账户与组合 ID 由服务端生成，按名称识别，重复运行复用已有的；实例用固定 ID。
type paperExample struct {
	spaceExample    `yaml:",inline"`
	LogicalName     string `yaml:"logical_name"`
	SettlementAsset string `yaml:"settlement_asset"`
	// ReserveRatio 是新建组合时设的资金预留比例；组合已存在时不改用户后来调过的设置。
	ReserveRatio string `yaml:"reserve_ratio"`
	// Accounts 是组合的子账户，按列表顺序设成员优先级 1、2……（加仓先用优先级高的，资金用完才用下一个）。
	Accounts []paperAccount `yaml:"accounts"`
}

// paperAccount 是示例组合里的一个模拟执行账户；市场与结算币取所在示例的。
type paperAccount struct {
	Name           string `yaml:"name"`
	Exchange       string `yaml:"exchange"`
	InitialBalance string `yaml:"initial_balance"`
	// MakerFeeRate、TakerFeeRate 是模拟账户的费率；股票场所的佣金取 taker 费率（A 股最低 5 元、港股最低 3 港元、美股最低 1 美元由场所规则加）。
	MakerFeeRate string `yaml:"maker_fee_rate"`
	TakerFeeRate string `yaml:"taker_fee_rate"`
	// Leverage 是永续账户的默认杠杆（可不写，为 1 倍）；股票账户不能写。
	Leverage string `yaml:"leverage"`
}

// strategyExamplesSeed 是 config/setup/strategy-examples.yaml 解析后的空间索引。
type strategyExamplesSeed struct {
	Observation map[string]spaceExample
	Paper       map[string]paperExample
	Definitions map[string][]definitionExample
}

type strategyExamplesFile struct {
	Observation []spaceExample      `yaml:"observation"`
	Paper       []paperExample      `yaml:"paper"`
	Definitions []definitionExample `yaml:"definitions"`
}

func loadStrategyExamples(path string) (strategyExamplesSeed, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return strategyExamplesSeed{}, fmt.Errorf("读取示例策略失败：%w", err)
	}
	var file strategyExamplesFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil {
		return strategyExamplesSeed{}, fmt.Errorf("解析示例策略 %s 失败：%w", path, err)
	}
	seed := strategyExamplesSeed{
		Observation: make(map[string]spaceExample, len(file.Observation)),
		Paper:       make(map[string]paperExample, len(file.Paper)),
		Definitions: make(map[string][]definitionExample),
	}
	for _, item := range file.Observation {
		if err := validateSpaceExample("observation", item); err != nil {
			return strategyExamplesSeed{}, err
		}
		if _, exists := seed.Observation[item.SpaceID]; exists {
			return strategyExamplesSeed{}, fmt.Errorf("strategy examples observation 重复声明 space_id %q", item.SpaceID)
		}
		seed.Observation[item.SpaceID] = item
	}
	for _, item := range file.Paper {
		if err := validateSpaceExample("paper", item.spaceExample); err != nil {
			return strategyExamplesSeed{}, err
		}
		for field, value := range map[string]string{
			"logical_name":     item.LogicalName,
			"settlement_asset": item.SettlementAsset,
			"reserve_ratio":    item.ReserveRatio,
		} {
			if strings.TrimSpace(value) == "" {
				return strategyExamplesSeed{}, fmt.Errorf("strategy examples paper[%s] 缺少 %s", item.SpaceID, field)
			}
		}
		if len(item.Accounts) == 0 {
			return strategyExamplesSeed{}, fmt.Errorf("strategy examples paper[%s] 缺少 accounts", item.SpaceID)
		}
		names := map[string]bool{}
		for i, account := range item.Accounts {
			for field, value := range map[string]string{
				"name":            account.Name,
				"exchange":        account.Exchange,
				"initial_balance": account.InitialBalance,
				"maker_fee_rate":  account.MakerFeeRate,
				"taker_fee_rate":  account.TakerFeeRate,
			} {
				if strings.TrimSpace(value) == "" {
					return strategyExamplesSeed{}, fmt.Errorf("strategy examples paper[%s].accounts[%d] 缺少 %s", item.SpaceID, i, field)
				}
			}
			if names[account.Name] {
				return strategyExamplesSeed{}, fmt.Errorf("strategy examples paper[%s] 子账户名 %q 重复", item.SpaceID, account.Name)
			}
			names[account.Name] = true
		}
		if _, exists := seed.Paper[item.SpaceID]; exists {
			return strategyExamplesSeed{}, fmt.Errorf("strategy examples paper 重复声明 space_id %q", item.SpaceID)
		}
		seed.Paper[item.SpaceID] = item
	}
	for _, item := range file.Definitions {
		if err := requireExampleFields("definitions", map[string]string{"space_id": item.SpaceID, "strategy_id": item.StrategyID, "dsl": item.DSL}); err != nil {
			return strategyExamplesSeed{}, err
		}
		seed.Definitions[item.SpaceID] = append(seed.Definitions[item.SpaceID], item)
	}
	return seed, nil
}

func validateSpaceExample(section string, item spaceExample) error {
	return requireExampleFields(section, map[string]string{
		"space_id":    item.SpaceID,
		"strategy_id": item.StrategyID,
		"instance_id": item.InstanceID,
		"market":      item.Market,
		"factor_task": item.FactorTask,
		"dsl":         item.DSL,
	})
}

func requireExampleFields(section string, fields map[string]string) error {
	for field, value := range fields {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("strategy examples %s 缺少 %s", section, field)
		}
	}
	return nil
}

const (
	setupStartStreamWait = 90 * time.Second
	setupStartPlanWait   = 90 * time.Second
	// setupStartSubjectWait 是启用任务时等标签同步出标的的时限。全新安装时 Collector 起来后的首轮巡检把所有空间的标签依次
	// 同步一遍并一直持有同步锁（单个标签最多用满 fetch_timeout 150 秒，标普 500 翻东方财富列表要一两分钟，实测首轮约 2.5 分钟），
	// 期间立即同步只拿到“正忙”，所以按首轮巡检的耗时留足 5 分钟。
	setupStartSubjectWait = 5 * time.Minute
	setupStartPollDefault = 3 * time.Second
	// setupStartDatasetWait 是导入因子任务前等合成任务准备好的时限：目标数据集由 Collector 每分钟的准备定时器建，
	// 实测启用后约 1 分钟；准备出错时下一分钟重试。
	setupStartDatasetWait = 5 * time.Minute
)

// setupStartSummary 是 setup start-space 的结果，跳过的内容写在 Notes 里交给用户。
type setupStartSummary struct {
	Status       string `json:"status"`
	SpaceID      string `json:"space_id"`
	TasksEnabled int    `json:"tasks_enabled"`
	Plan         string `json:"plan"`
	Strategy     string `json:"strategy"`
	// Paper 是挂模拟组合的示例的结果：created、enabled、unchanged、observation（没部署 Trade 或账户名被占，按观察实例建）。
	Paper string `json:"paper,omitempty"`
	// Definitions 是只登记了定义、没有建实例的示例策略 ID。
	Definitions []string `json:"definitions,omitempty"`
	// Recalc 是给因子任务补算历史的结果：submitted（已提交补算作业）、waiting（历史还在补，提示里给了补完后执行的命令）。
	Recalc string   `json:"recalc,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	// factorTasks 是这次导入的因子任务，补算历史时用。
	factorTasks []setupFactorTask
}

// setupStartClient 是 setup start-space 要用的线上操作。
type setupStartClient interface {
	Tasks(ctx context.Context, spaceID string) ([]*collectorpb.CollectionTask, error)
	// ResampleTasks 列出空间里的 K 线合成任务。
	ResampleTasks(ctx context.Context, spaceID string) ([]*collectorpb.CollectionTask, error)
	EnableTask(ctx context.Context, spaceID, taskID string) error
	// SyncSubjects 立即同步一个自动标签，返回同步后的成员数；Collector 正在跑别的同步时返回 errSubjectSyncBusy。
	SyncSubjects(ctx context.Context, spaceID, tagID string) (int, error)
	StreamOnline(ctx context.Context, spaceID string) (bool, error)
	Trigger(ctx context.Context, spaceID string) error
	PlanState(ctx context.Context, spaceID string) (bool, string, error)
	Instances(ctx context.Context, spaceID string) ([]*strategypb.StrategyInstance, error)
	EnsureStrategy(ctx context.Context, spaceID, strategyID, dsl string) error
	CreateInstance(ctx context.Context, instance *strategypb.StrategyInstance) error
	EnableInstance(ctx context.Context, spaceID, instanceID string) error
	// DatasetReady 返回数据集能否给因子任务当源（合成结果要等合成任务准备好）。
	DatasetReady(ctx context.Context, spaceID, datasetID string) (bool, error)
	TradingAccounts(ctx context.Context, spaceID string) ([]*tradepb.TradingAccount, error)
	CreatePaperAccount(ctx context.Context, spaceID string, paper paperExample, account paperAccount) (string, error)
	LogicalAccounts(ctx context.Context, spaceID string) ([]*tradepb.LogicalAccount, error)
	CreatePaperLogical(ctx context.Context, spaceID, name, settlementAsset string) (string, error)
	// AddLogicalMember 以启用状态加入成员，priority 从 1 起，越小越先用。
	AddLogicalMember(ctx context.Context, spaceID, logicalID, accountID string, priority int32) error
	SetReserveRatio(ctx context.Context, spaceID, logicalID, ratio string) error
	// ResumeLogical 恢复组合的自动执行：Trade 新建的组合默认暂停。
	ResumeLogical(ctx context.Context, spaceID, logicalID string) error
	// ConfirmInstance 把挂了组合、正在试运行的实例确认为按目标下单。
	ConfirmInstance(ctx context.Context, spaceID, instanceID string) error
	// HistorySeeds 列出空间里各数据集的首次历史补齐记录。
	HistorySeeds(ctx context.Context, spaceID string) ([]*collectorpb.HistorySeed, error)
	// SubmitRecalc 提交因子任务的历史补算（[from, to)，jobID 幂等：同一个 ID 重复提交返回已有的作业），返回作业状态。
	SubmitRecalc(ctx context.Context, spaceID, taskID, jobID string, from, to time.Time) (string, error)
}

func newSetupStartSpaceCommand(deps setupDeps) *cobra.Command {
	var file, spaceID string
	var source setupSource
	cmd := &cobra.Command{
		Use:   "start-space",
		Short: "启动一个空间：启用采集任务，导入默认因子任务，创建默认示例策略；部署了 Trade 时 crypto、A 股、港股、美股的示例挂默认模拟组合并直接按目标下单",
		Long: "按任务记录里的采集方式查前置条件：走 collector-stream 接收推送的要部署 collector-stream 与出口代理，走云函数的要在 [scf_plan] 里配好这个空间。" +
			"任务绑定的标签还没有标的时先立即同步再启用，Collector 正在同步别的标签时排队，最多等 5 分钟。默认因子任务取自 config/setup/factor-tasks.yaml 里这个空间的任务，" +
			"只建不改：线上已有且内容不同时逐项列出差异、不写入（自己的任务用 moox-cli factor task apply --file 导入）。重复运行不会重复创建。没有因子机时跳过因子和默认策略。" +
			"部署了 Trade 时，crypto（合约 5m）、A 股、港股、美股的示例挂各自的默认模拟组合（模拟账户，不碰实盘），新建后直接确认按目标下单；没部署 Trade 时按观察实例建。" +
			"crypto 另外登记两份资金费套利的示例策略定义，不建实例。",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(spaceID) == "" {
				return errors.New("setup start-space 要带 --space-id")
			}
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			if err := source.resolve(cmd.Context(), cmd.ErrOrStderr()); err != nil {
				return err
			}
			client, closeClient, err := deps.openStart(cmd.Context(), file, snapshot)
			if err != nil {
				return err
			}
			defer closeClient()
			summary, err := runSetupStart(cmd.Context(), deps, client, snapshot, source.root, spaceID, setupStartPollDefault)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, summary)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	cmd.Flags().StringVar(&spaceID, "space-id", "", "要启动的空间，比如 crypto")
	cmd.Flags().StringVar(&source.sourceDir, "source-dir", "", "源码或产物包目录（未指定且当前目录不是源码/产物包时，正式版 CLI 自动按需拉取并缓存同版本 moox-bundle）")
	return cmd
}

// setupStartUsesStream 判断这些 K 线任务里有没有走 collector-stream 的（stream 接收推送、local 本地定时拉取）。
// 采集方式记在任务记录里（市场默认值来自 config/markets/<市场>/market.yaml 的 ingest），CLI 不按空间名猜。
func setupStartUsesStream(tasks []*collectorpb.CollectionTask) bool {
	return slices.ContainsFunc(tasks, func(task *collectorpb.CollectionTask) bool {
		return task.GetIngest() == "stream" || task.GetIngest() == "local"
	})
}

// setupInstallSpaceRoute 是 setup install 装之前对 --space-id 的预检：这时线上还没有采集任务，只能按部署配置查
// 这个空间有没有采集的去处——配了 [scf_plan] 走云函数，或者部署了 collector-stream 与出口代理走推送。
// 两种去处都没有才拒。返回推断出的去处（scf、stream），调用方显示出来：带交易机的拓扑上后一个条件与空间无关，
// 所以 stockcn 这种本该走云函数的空间也会推断成 stream，装之前看得见就能发现 [scf_plan] 漏配。
// 任务到底走哪种由 Collector 按市场配置决定，等 setup start-space 按任务记录逐个核对（setupStartPrerequisites）。
func setupInstallSpaceRoute(manifest *topology.Config, spaceID string) (string, error) {
	if manifest.SCFEnabled() &&
		slices.ContainsFunc(manifest.SCFPlan.Spaces, func(space topology.SCFPlanSpace) bool { return space.SpaceID == spaceID }) {
		return "scf", nil
	}
	if manifest.ComponentHost("collector-stream") != "" && manifest.ComponentHost("egress-proxy") != "" {
		return "stream", nil
	}
	return "", fmt.Errorf("start_prerequisite_missing: 空间 %s 没有采集的去处：在 [scf_plan] 里配置它走云函数，或者部署 collector-stream 与出口代理走推送（运行 setup validate 看拓扑）", spaceID)
}

// setupStartPrerequisites 按任务的采集方式查这个空间需要的东西：走 collector-stream 的要有执行端和出口代理，
// 走云函数的要在 [scf_plan] 里配好这个空间。
func setupStartPrerequisites(manifest *topology.Config, spaceID string, tasks []*collectorpb.CollectionTask) error {
	if setupStartUsesStream(tasks) &&
		(manifest.ComponentHost("collector-stream") == "" || manifest.ComponentHost("egress-proxy") == "") {
		return fmt.Errorf("start_prerequisite_missing: %s 的 K 线任务走 collector-stream 接收推送，需要部署 collector-stream 和出口代理（运行 setup validate 看拓扑）；%s", spaceID, setupStartRetryAfterConfig(spaceID))
	}
	scf := slices.ContainsFunc(tasks, func(task *collectorpb.CollectionTask) bool { return task.GetIngest() == "scf" })
	if scf && !(manifest.SCFEnabled() &&
		slices.ContainsFunc(manifest.SCFPlan.Spaces, func(space topology.SCFPlanSpace) bool { return space.SpaceID == spaceID })) {
		return fmt.Errorf("start_prerequisite_missing: %s 的 K 线任务走云函数，要在 [scf_plan] 里配置这个空间；%s", spaceID, setupStartRetryAfterConfig(spaceID))
	}
	return nil
}

// setupStartRetryAfterConfig 是前置条件不满足时的重试办法：配置改完要先重新部署一轮，再启动空间。
func setupStartRetryAfterConfig(spaceID string) string {
	return fmt.Sprintf("改完 moox.toml 后先 moox-cli setup install --keep --space-id %s（不带 --yes 先看预检），再重跑 moox-cli setup start-space --space-id %s", spaceID, spaceID)
}

// setupStartHistoryNote 是空间有数据集在首次历史补齐时给用户的提示。
const setupStartHistoryNote = "历史正在自动补，近期部分补完前不算因子、不下单（补完即开始，更早部分在后台继续补），进度看 moox-cli collector status --space-id %s；不想等可用 moox-cli collector history-seed skip --space-id %s 放行"

// historySeedingCounter 是 setup start-space 的线上客户端可选实现的能力：返回空间里近期历史还没补完（下游仍在等）的数据集个数。
// 做成可选接口，取不到只是少一条提示，不影响启动。
type historySeedingCounter interface {
	HistorySeeding(ctx context.Context, spaceID string) (int, error)
}

func runSetupStart(ctx context.Context, deps setupDeps, client setupStartClient, snapshot *setupSnapshot, repository, spaceID string, poll time.Duration) (setupStartSummary, error) {
	summary, err := runSetupStartSteps(ctx, deps, client, snapshot, repository, spaceID, poll)
	if err != nil {
		return summary, err
	}
	if setupStartNeedsRecalc(spaceID) && len(summary.factorTasks) > 0 {
		recalc, notes := setupStartRecalc(ctx, client, spaceID, summary.factorTasks, time.Now)
		summary.Recalc = recalc
		summary.Notes = append(summary.Notes, notes...)
		return summary, nil
	}
	if counter, ok := client.(historySeedingCounter); ok {
		if running, countErr := counter.HistorySeeding(ctx, spaceID); countErr == nil && running > 0 {
			summary.Notes = append(summary.Notes, fmt.Sprintf(setupStartHistoryNote, spaceID, spaceID))
		}
	}
	return summary, nil
}

func runSetupStartSteps(ctx context.Context, deps setupDeps, client setupStartClient, snapshot *setupSnapshot, repository, spaceID string, poll time.Duration) (setupStartSummary, error) {
	summary := setupStartSummary{Status: "started", SpaceID: spaceID, Strategy: "skipped"}
	manifest := snapshot.Manifest
	tasks, err := client.Tasks(ctx, spaceID)
	if err != nil {
		return summary, err
	}
	if len(tasks) == 0 {
		return summary, fmt.Errorf("no_collection_tasks: 空间 %s 没有 K 线任务", spaceID)
	}
	if err := setupStartPrerequisites(manifest, spaceID, tasks); err != nil {
		return summary, err
	}
	if setupStartUsesStream(tasks) {
		// 触发时 collector-stream 不在线，这一轮只会记下原因，要等到下一分钟。
		if err := setupStartWaitStream(ctx, client, spaceID, poll); err != nil {
			return summary, err
		}
	}
	manual, err := manualStartTasks(filepath.Join(repository, filepath.FromSlash("config/setup/collection-tasks.yaml")), spaceID)
	if err != nil {
		return summary, fmt.Errorf("读不到内置采集任务文件 config/setup/collection-tasks.yaml，请在产物包目录或源码仓库根目录运行 setup start-space：%w", err)
	}
	for _, task := range tasks {
		if task.GetEnabled() {
			continue
		}
		if manual[task.GetTaskId()] {
			summary.Notes = append(summary.Notes, fmt.Sprintf("任务 %s（%s）需手动启用：moox-cli collector task update --space-id %s --task-id %s --enabled=true", task.GetTaskName(), task.GetTaskId(), spaceID, task.GetTaskId()))
			continue
		}
		if err := setupStartEnableTask(ctx, client, spaceID, task, poll, setupStartSubjectWait); err != nil {
			return summary, err
		}
		summary.TasksEnabled++
	}
	enabledSources := map[string]bool{}
	for _, task := range tasks {
		if task.GetEnabled() || !manual[task.GetTaskId()] {
			enabledSources[task.GetTaskId()] = true
		}
	}
	resampled, err := setupStartEnableResample(ctx, client, spaceID, enabledSources)
	if err != nil {
		return summary, err
	}
	summary.TasksEnabled += resampled
	// 全部启用后才触发一次：逐个触发会把任务拆成两份计划，第二份还要等第一份生效。
	if err := client.Trigger(ctx, spaceID); err != nil {
		return summary, err
	}
	summary.Plan = setupStartWaitPlan(ctx, client, spaceID, poll)
	if manifest.ComponentHost("factor-engine") == "" {
		summary.Notes = append(summary.Notes, "没有部署因子引擎，跳过因子和默认策略")
		return summary, nil
	}
	imported, err := setupStartFactors(ctx, deps, client, snapshot, repository, spaceID, poll)
	if err != nil {
		return summary, err
	}
	summary.factorTasks = imported
	factorTasks := make([]string, 0, len(imported))
	for _, task := range imported {
		factorTasks = append(factorTasks, task.TaskID)
	}
	if len(factorTasks) == 0 {
		summary.Notes = append(summary.Notes, defaultFactorSeed+" 里没有这个空间的因子任务，跳过因子和默认策略")
		return summary, nil
	}
	examples, err := loadStrategyExamples(filepath.Join(repository, filepath.FromSlash(defaultStrategyExamplesSeed)))
	if err != nil {
		return summary, fmt.Errorf("读不到默认示例策略种子文件 %s，请在产物包目录或源码仓库根目录运行 setup start-space：%w", defaultStrategyExamplesSeed, err)
	}
	for _, example := range examples.Definitions[spaceID] {
		dsl, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(example.DSL)))
		if err != nil {
			return summary, fmt.Errorf("读取示例策略: %w", err)
		}
		if err := client.EnsureStrategy(ctx, spaceID, example.StrategyID, string(dsl)); err != nil {
			// 只是给人参考的定义，登记不上不挡后面的默认示例（例如命令行比服务端新，写法服务端还不认识）。
			summary.Notes = append(summary.Notes, fmt.Sprintf("示例策略定义 %s 没有登记上：%v", example.StrategyID, err))
			continue
		}
		summary.Definitions = append(summary.Definitions, example.StrategyID)
	}
	if example, ok := examples.Observation[spaceID]; ok && slices.Contains(factorTasks, example.FactorTask) {
		if summary.Strategy, err = setupStartStrategy(ctx, client, repository, spaceID, example, ""); err != nil {
			return summary, err
		}
	}
	paper, ok := examples.Paper[spaceID]
	if !ok || !slices.Contains(factorTasks, paper.FactorTask) {
		return summary, nil
	}
	if manifest.ComponentHost("trade") == "" {
		return setupStartObservation(ctx, client, repository, spaceID, paper, summary, "没有部署 Trade")
	}
	// 实例已经在了就只管启用，不再碰 Trade：用户可能已把账户挪走、改了组合，也可能自己选了先试运行。
	instances, err := client.Instances(ctx, spaceID)
	if err != nil {
		return summary, err
	}
	if slices.ContainsFunc(instances, func(instance *strategypb.StrategyInstance) bool { return instance.GetInstanceId() == paper.InstanceID }) {
		summary.Paper, err = setupStartStrategy(ctx, client, repository, spaceID, paper.spaceExample, "")
		return summary, err
	}
	portfolio, err := setupStartPaperPortfolio(ctx, client, spaceID, paper, poll)
	if errors.Is(err, errPaperAccountNameTaken) {
		return setupStartObservation(ctx, client, repository, spaceID, paper, summary, err.Error())
	}
	if err != nil {
		return summary, err
	}
	if summary.Paper, err = setupStartStrategy(ctx, client, repository, spaceID, paper.spaceExample, portfolio.ID); err != nil {
		return summary, err
	}
	if summary.Paper != "created" {
		return summary, nil
	}
	// 默认直接在模拟账户里下单，不停在试运行；组合里混进了不是模拟账户的成员（用户自己加的）就不确认：实盘下单要用户同意。
	confirmCmd := fmt.Sprintf("moox-cli strategy instance confirm --space-id %s --instance-id %s --session-id <会话> --yes", spaceID, paper.InstanceID)
	if !portfolio.AllPaper {
		summary.Notes = append(summary.Notes, fmt.Sprintf("示例实例 %s 挂在“%s”上，组合里有不是模拟账户的成员，没有自动确认，先试运行、只出影子目标；确认下单用 %s", paper.InstanceID, paper.LogicalName, confirmCmd))
		return summary, nil
	}
	if err := client.ConfirmInstance(ctx, spaceID, paper.InstanceID); err != nil {
		summary.Notes = append(summary.Notes, fmt.Sprintf("示例实例 %s 自动确认下单失败（%v），先试运行、只出影子目标；确认下单用 %s", paper.InstanceID, err, confirmCmd))
		return summary, nil
	}
	if portfolio.Paused {
		// 复用的组合是暂停的（例如上次运行建好组合后中途失败，没来得及恢复）：暂停是用户能自己决定的状态，这里不动，只说清楚。
		summary.Notes = append(summary.Notes, fmt.Sprintf("示例实例 %s 已确认下单，但组合“%s”处于暂停，恢复自动执行后才下单：moox-cli trade logical resume --space-id %s --logical-account-id %s --yes",
			paper.InstanceID, paper.LogicalName, spaceID, portfolio.ID))
		return summary, nil
	}
	summary.Notes = append(summary.Notes, fmt.Sprintf("示例实例 %s 挂在“%s”上，已确认按目标在模拟账户里下单（补历史放行、因子算出第一期后开始）", paper.InstanceID, paper.LogicalName))
	return summary, nil
}

// setupStartObservation 在建不了模拟组合时（没部署 Trade、账户名被占）把示例按不挂账户的观察实例建，只计算不下单。
func setupStartObservation(ctx context.Context, client setupStartClient, repository, spaceID string, paper paperExample, summary setupStartSummary, reason string) (setupStartSummary, error) {
	status, err := setupStartStrategy(ctx, client, repository, spaceID, paper.spaceExample, "")
	if err != nil {
		return summary, err
	}
	summary.Paper = "observation"
	if status == "created" {
		summary.Notes = append(summary.Notes, fmt.Sprintf("%s，示例 %s 按观察实例建，只计算不下单", reason, paper.InstanceID))
	}
	return summary, nil
}

// errPaperAccountNameTaken 表示示例账户名已被一个不能复用的账户占用（已关闭的模拟账户或实盘账户）。
var errPaperAccountNameTaken = errors.New("示例模拟账户名已被占用")

// setupStartMemberWait 是新建模拟账户后等它的交易会话启动的时限：Trade 每 5 秒检查一次，会话起来前加成员会被拒绝。
const setupStartMemberWait = 30 * time.Second

// setupStartPortfolio 是示例用的组合：ID、成员是否全是启用中的模拟账户、复用的组合是否处于暂停。
type setupStartPortfolio struct {
	ID       string
	AllPaper bool
	Paused   bool
}

// setupStartPaperPortfolio 准备示例用的模拟账户与组合：按名称复用已有的启用中的模拟账户与组合，缺什么建什么，
// 子账户按种子里的顺序设优先级；资金预留与恢复自动执行只在新建组合时做，不覆盖用户后来的修改。
func setupStartPaperPortfolio(ctx context.Context, client setupStartClient, spaceID string, paper paperExample, poll time.Duration) (setupStartPortfolio, error) {
	accounts, err := client.TradingAccounts(ctx, spaceID)
	if err != nil {
		return setupStartPortfolio{}, err
	}
	// 先查完所有名字再建：有一个名字被占就整个按观察实例建，不留下建了一半的账户。
	accountIDs := make([]string, len(paper.Accounts))
	for i, want := range paper.Accounts {
		for _, account := range accounts {
			if account.GetName() != want.Name {
				continue
			}
			if account.GetPaper() == nil || account.GetStatus() != "ENABLED" {
				return setupStartPortfolio{}, fmt.Errorf("%w：交易账户名“%s”已被一个不是启用中模拟账户的账户占用（账户名在空间内唯一，关闭的账户也占名）", errPaperAccountNameTaken, want.Name)
			}
			accountIDs[i] = account.GetTradingAccountId()
			break
		}
	}
	for i, want := range paper.Accounts {
		if accountIDs[i] != "" {
			continue
		}
		if accountIDs[i], err = client.CreatePaperAccount(ctx, spaceID, paper, want); err != nil {
			return setupStartPortfolio{}, err
		}
	}
	logicals, err := client.LogicalAccounts(ctx, spaceID)
	if err != nil {
		return setupStartPortfolio{}, err
	}
	var logical *tradepb.LogicalAccount
	created := false
	for _, item := range logicals {
		if item.GetName() == paper.LogicalName {
			logical = item
			break
		}
	}
	if logical == nil {
		id, err := client.CreatePaperLogical(ctx, spaceID, paper.LogicalName, paper.SettlementAsset)
		if err != nil {
			return setupStartPortfolio{}, err
		}
		if err := client.SetReserveRatio(ctx, spaceID, id, paper.ReserveRatio); err != nil {
			return setupStartPortfolio{}, err
		}
		logical = &tradepb.LogicalAccount{LogicalAccountId: id}
		created = true
	}
	for i, accountID := range accountIDs {
		if slices.ContainsFunc(logical.GetMembers(), func(member *tradepb.LogicalAccountMember) bool { return member.GetTradingAccountId() == accountID }) {
			continue
		}
		if err := setupStartAddMember(ctx, client, spaceID, logical.GetLogicalAccountId(), accountID, int32(i+1), poll, setupStartMemberWait); err != nil {
			return setupStartPortfolio{}, err
		}
	}
	// Trade 新建的组合是暂停的（“等待恢复自动执行”），不恢复的话 confirm 之后也不下单；已有组合的暂停状态是用户的，不动。
	if created {
		if err := client.ResumeLogical(ctx, spaceID, logical.GetLogicalAccountId()); err != nil {
			return setupStartPortfolio{}, err
		}
	}
	paperAccounts := map[string]bool{}
	for _, id := range accountIDs {
		paperAccounts[id] = true
	}
	for _, account := range accounts {
		paperAccounts[account.GetTradingAccountId()] = account.GetPaper() != nil && account.GetStatus() == "ENABLED"
	}
	allPaper := true
	for _, member := range logical.GetMembers() {
		allPaper = allPaper && paperAccounts[member.GetTradingAccountId()]
	}
	return setupStartPortfolio{ID: logical.GetLogicalAccountId(), AllPaper: allPaper, Paused: !created && logical.GetAutomationState() != "ACTIVE"}, nil
}

// setupStartAddMember 把账户加进组合；新账户的交易会话还没启动（TRADE_SESSION_NOT_READY）时稍后重试，其他错误原样返回。
func setupStartAddMember(ctx context.Context, client setupStartClient, spaceID, logicalID, accountID string, priority int32, poll, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := client.AddLogicalMember(ctx, spaceID, logicalID, accountID, priority)
		if err == nil || !rpcclient.HasRetCode(err, commonpb.ErrorCode_TRADE_SESSION_NOT_READY) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// setupStartEnableResample 启用源任务已启用的、停用中的合成任务（可以逐级合成，按源先后多轮启用）。
func setupStartEnableResample(ctx context.Context, client setupStartClient, spaceID string, enabled map[string]bool) (int, error) {
	tasks, err := client.ResampleTasks(ctx, spaceID)
	if err != nil {
		return 0, err
	}
	for _, task := range tasks {
		if task.GetEnabled() {
			enabled[task.GetTaskId()] = true
		}
	}
	count := 0
	for progressed := true; progressed; {
		progressed = false
		for _, task := range tasks {
			sourceTaskID := task.GetCollectParams().GetFields()["source_task_id"].GetStringValue()
			if enabled[task.GetTaskId()] || !enabled[sourceTaskID] {
				continue
			}
			if err := client.EnableTask(ctx, spaceID, task.GetTaskId()); err != nil {
				return count, fmt.Errorf("启用合成任务 %s：%w", task.GetTaskId(), err)
			}
			enabled[task.GetTaskId()] = true
			count++
			progressed = true
		}
	}
	return count, nil
}

// errSubjectSyncBusy 表示 Collector 正在跑别的标的同步，稍后重试即可。
var errSubjectSyncBusy = errors.New("collector 正在同步标的")

// setupStartEnableTask 启用任务。全新部署时任务绑定的自动标签可能还没同步成功过（Collector 首轮巡检时出口代理还没起来、
// 来源临时出错），控制面会以 SUBJECT_NOT_FOUND（没有有效标的）拒绝启用：这时立即同步任务绑定的标签再重试；Collector 正在巡检别的标签时排队等，
// 标的刚同步完、标签暂时解析不出成员也等一会儿再试，最多等 wait。其他错误原样返回。
func setupStartEnableTask(ctx context.Context, client setupStartClient, spaceID string, task *collectorpb.CollectionTask, poll, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	synced, waiting := false, false
	for {
		err := client.EnableTask(ctx, spaceID, task.GetTaskId())
		if err == nil || !rpcclient.HasRetCode(err, commonpb.ErrorCode_SUBJECT_NOT_FOUND) {
			return err
		}
		tags := strings.Join(task.GetTagIds(), "、")
		if !time.Now().Before(deadline) {
			if !synced {
				return fmt.Errorf("任务 %s 等了 %s，Collector 一直在同步别的标签，没轮到标签 %s（%w）：用 moox-cli collector subjects status --space-id %s 看同步进度，这一轮结束后重跑 setup start-space", task.GetTaskId(), waitText(wait), tags, err, spaceID)
			}
			return fmt.Errorf("任务 %s 的标签 %s 已同步，%s 内仍解析不出有效标的（%w）：用 moox-cli metadata tag show --space-id %s 核对标签成员后重跑 setup start-space", task.GetTaskId(), tags, waitText(wait), err, spaceID)
		}
		if !waiting {
			waiting = true
			fmt.Fprintf(os.Stderr, "任务 %s 的标签 %s 还没有有效标的：立即同步标签后再启用；Collector 正在做别的同步时排队等（全新安装的首轮标签同步要几分钟），最多等 %s\n", task.GetTaskId(), tags, waitText(wait))
		}
		if !synced {
			done, syncErr := setupStartSyncTags(ctx, client, spaceID, task.GetTagIds())
			if syncErr != nil {
				return fmt.Errorf("任务 %s 的标签同步失败：%w", task.GetTaskId(), syncErr)
			}
			synced = done
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// waitText 把等待时限写成提示里的中文：整分钟写“N 分钟”，其余（测试里的毫秒级）原样。
func waitText(wait time.Duration) string {
	if wait >= time.Minute && wait%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(wait/time.Minute))
	}
	return wait.String()
}

// setupStartSyncTags 逐个同步任务绑定的标签：Collector 正忙时返回 false 让调用方稍后再来；同步成功但没有成员时报错。
func setupStartSyncTags(ctx context.Context, client setupStartClient, spaceID string, tagIDs []string) (bool, error) {
	for _, tagID := range tagIDs {
		subjects, err := client.SyncSubjects(ctx, spaceID, tagID)
		if errors.Is(err, errSubjectSyncBusy) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if subjects == 0 {
			return false, fmt.Errorf("标签 %s 同步后没有成员", tagID)
		}
	}
	return true, nil
}

func setupStartWaitStream(ctx context.Context, client setupStartClient, spaceID string, poll time.Duration) error {
	deadline := time.Now().Add(setupStartStreamWait)
	for {
		online, err := client.StreamOnline(ctx, spaceID)
		if err == nil && online {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("collection_not_started: collector-stream 不在线，用 setup logs --component collector-stream 查原因")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// setupStartWaitPlan 等计划建出来；只是报告，真正的验收在 setup verify。
func setupStartWaitPlan(ctx context.Context, client setupStartClient, spaceID string, poll time.Duration) string {
	deadline := time.Now().Add(setupStartPlanWait)
	reason := ""
	for {
		ready, detail, err := client.PlanState(ctx, spaceID)
		if err == nil && ready {
			return "ready"
		}
		if detail != "" {
			reason = detail
		}
		if !time.Now().Before(deadline) {
			return strings.TrimSpace("waiting " + reason)
		}
		select {
		case <-ctx.Done():
			return "waiting"
		case <-time.After(poll):
		}
	}
}

// setupStartFactors 导入种子文件里这个空间的因子任务（定义是全局的，一起导入），返回导入的任务。
func setupStartFactors(ctx context.Context, deps setupDeps, client setupStartClient, snapshot *setupSnapshot, repository, spaceID string, poll time.Duration) ([]setupFactorTask, error) {
	plan, err := loadFactorPlan(filepath.Join(repository, filepath.FromSlash(defaultFactorSeed)), snapshot.Manifest.StoragePolicy(), spaceID)
	if err != nil {
		return nil, err
	}
	reportFactorWarnings(plan.Warnings)
	if len(plan.Tasks) == 0 {
		return nil, nil
	}
	for _, task := range plan.Tasks {
		if err := setupStartWaitDataset(ctx, client, spaceID, task.SourceDatasetID, poll, setupStartDatasetWait); err != nil {
			return nil, fmt.Errorf("因子任务 %s：%w", task.TaskID, err)
		}
	}
	// 上次成员加进去了、启用那一步没做完时，重跑接着启用（只有导入默认种子这样做，手动的 factor task apply 不会）。
	plan.ResumeDisabled = true
	service, err := deps.openInitFactor(ctx, snapshot)
	if err != nil {
		return nil, err
	}
	_, applyErr := service.Apply(ctx, plan)
	if err := errors.Join(applyErr, service.Close()); err != nil {
		return nil, err
	}
	return plan.Tasks, nil
}

// setupStartNeedsRecalc 判断这个空间的因子任务要不要补算历史：有交易时段的市场（packages/barclock 登记的 session 市场）要补。
// 因子任务只从就绪后的第一根实时 K 线起连续计算，补进来的历史要用补算作业算：股票市场按交易时段开收盘，
// 休市日装好的任务一期都不会算，结果视图也接不上补算之外的历史。7×24 的市场（crypto）不补：实时从装好起就连续，
// 结果视图从第一行起算；一年的 1m 历史补算量也太大。
func setupStartNeedsRecalc(spaceID string) bool {
	market, err := barclock.MarketFor(spaceID)
	return err == nil && market.Alignment == barclock.AlignmentSession
}

// setupStartRecalc 给每个因子任务提交一次历史补算，覆盖 [补齐起点, 现在)；服务端把区间吸附到交易时段的 K 线上，
// 没收盘的那根不算。作业 ID 按任务固定，30 天内（已完结的补算作业保留 30 天）重跑不会重复提交。
// 不等补历史：源数据集已经补完的直接提交，还在补或者记录读不出来的，给出补完后要做的事。
// 源数据集没有补进来的历史（补齐失败、没有补齐记录）时不提交，因子从第一根实时 K 线起算。
func setupStartRecalc(ctx context.Context, client setupStartClient, spaceID string, tasks []setupFactorTask, now func() time.Time) (string, []string) {
	seeds, seedErr := client.HistorySeeds(ctx, spaceID)
	submitted := 0
	var notes []string
	// retry 不用人填任何参数，放在提示最前面；手工补算只作备选。
	retry := fmt.Sprintf("补完后重跑 moox-cli setup start-space --space-id %s", spaceID)
	// manual 拼手工补算命令；补齐起点已知就直接填进去，不留占位符。
	manual := func(task setupFactorTask, from string) string {
		if from == "" {
			from = fmt.Sprintf("<补齐起点：moox-cli collector history-seed list --space-id %s 里的 target_from>", spaceID)
		}
		return fmt.Sprintf("moox-cli factor recalc submit --avoid auto --space-id %s --task-id %s --job-id setup-start-%s --from %s --to <现在>",
			spaceID, task.TaskID, task.TaskID, from)
	}
	// later 给要等补历史结束才能提交的任务写提示。
	later := func(task setupFactorTask, reason, from string) {
		notes = append(notes, fmt.Sprintf("因子任务 %s 的源数据集 %s %s：%s；或者手工执行 %s",
			task.TaskID, task.SourceDatasetID, reason, retry, manual(task, from)))
	}
	for _, task := range tasks {
		if seedErr != nil {
			// 查询失败（网关、隧道抖动）不中断启动：前面的启用与示例都已做完。
			later(task, fmt.Sprintf("的补齐记录读不出来（%v）", seedErr), "")
			continue
		}
		seed, ok := setupStartSeedOf(seeds, task)
		if !ok {
			// 补齐记录由 Collector 在采集计划生效后的巡检里建：可能还没巡检到，也可能这个数据集本来就不补历史。
			notes = append(notes, fmt.Sprintf("因子任务 %s 的源数据集 %s 还没有补齐记录（巡检还没建，或者这个数据集不补历史）：用 moox-cli collector history-seed list --space-id %s 看有没有在补，在补的话 %s；不补历史的不用管，因子从第一根实时 K 线起算",
				task.TaskID, task.SourceDatasetID, spaceID, retry))
			continue
		}
		// 先看在不在补：补齐中的合成数据集 target_from 还是空的，不能当成「没有可算的历史」跳过。
		if seed.GetStatus() == "running" {
			later(task, "还在补历史", seed.GetTargetFrom())
			continue
		}
		// failed 是拼作业连续失败、历史没补；target_from 为空是没有补齐区间：两种都没有可算的历史。
		if seed.GetStatus() == "failed" || seed.GetTargetFrom() == "" {
			continue
		}
		from, err := time.Parse(time.RFC3339, seed.GetTargetFrom())
		to := now().UTC().Truncate(time.Minute)
		if err == nil && !to.After(from) {
			continue
		}
		if err == nil {
			err = setupStartSubmitRecalc(ctx, client, spaceID, task.TaskID, from, to)
		}
		if err != nil {
			// 补算提交不上（例如补齐区间里没有交易 K 线）不让启动失败，提示手工补算。
			// 这里不给 --job-id：setup-start-<任务> 这个作业刚失败，同 ID 再交会被拒。补齐起点已知，直接填上。
			notes = append(notes, fmt.Sprintf("因子任务 %s 没能自动提交历史补算（%v），需要时手工执行 moox-cli factor recalc submit --avoid auto --space-id %s --task-id %s --from %s --to <现在>",
				task.TaskID, err, spaceID, task.TaskID, seed.GetTargetFrom()))
			continue
		}
		submitted++
	}
	switch {
	case submitted > 0:
		return "submitted", append([]string{fmt.Sprintf("已给 %d 个因子任务提交历史补算，进度看 moox-cli factor recalc list --space-id %s --task-id <任务>", submitted, spaceID)}, notes...)
	case len(notes) > 0:
		return "waiting", notes
	default:
		return "", nil
	}
}

func setupStartSeedOf(seeds []*collectorpb.HistorySeed, task setupFactorTask) (*collectorpb.HistorySeed, bool) {
	for _, seed := range seeds {
		if seed.GetDatasetId() == task.SourceDatasetID && seed.GetFrequency() == task.Freq {
			return seed, true
		}
	}
	return nil, false
}

// setupStartWaitDataset 等源数据集可用；合成任务的目标数据集要等 Collector 的准备定时器建好。
func setupStartWaitDataset(ctx context.Context, client setupStartClient, spaceID, datasetID string, poll, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		ready, err := client.DatasetReady(ctx, spaceID, datasetID)
		if err == nil && ready {
			return nil
		}
		if !time.Now().Before(deadline) {
			reason := "合成任务还没准备好"
			if err != nil {
				reason = err.Error()
			}
			return fmt.Errorf("源数据集 %s 等了 %s 仍不可用（%s）：合成任务的数据集看 moox-cli collector task list --space-id %s 的准备状态，好了后重跑 setup start-space", datasetID, waitText(wait), reason, spaceID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// setupStartStrategy 创建空间的默认示例并启用；logicalID 非空时实例挂这个组合。默认示例不写 factor_params，不独占关联因子任务，
// 用户自己的实例也引用这个任务时照常创建（一个任务可以被多个实例引用）。
func setupStartStrategy(ctx context.Context, client setupStartClient, repository, spaceID string, example spaceExample, logicalID string) (string, error) {
	instances, err := client.Instances(ctx, spaceID)
	if err != nil {
		return "", err
	}
	var existing *strategypb.StrategyInstance
	for _, instance := range instances {
		if instance.GetInstanceId() == example.InstanceID {
			existing = instance
		}
	}
	if existing != nil {
		if existing.GetEnabled() {
			return "unchanged", nil
		}
		return "enabled", client.EnableInstance(ctx, spaceID, example.InstanceID)
	}
	dsl, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(example.DSL)))
	if err != nil {
		return "", fmt.Errorf("读取默认策略: %w", err)
	}
	if err := client.EnsureStrategy(ctx, spaceID, example.StrategyID, string(dsl)); err != nil {
		return "", err
	}
	return "created", client.CreateInstance(ctx, &strategypb.StrategyInstance{
		InstanceId:       example.InstanceID,
		StrategyId:       example.StrategyID,
		SpaceId:          spaceID,
		FactorTasks:      map[string]string{example.Market: example.FactorTask},
		LogicalAccountId: logicalID,
		Enabled:          true,
	})
}

// gatewayStartClient 是 setupStartClient 的线上实现。
type gatewayStartClient struct{ gateway gatewayclient.Invoker }

func defaultSetupOpenStart(ctx context.Context, file string, snapshot *setupSnapshot) (setupStartClient, func(), error) {
	gateway, err := openCommandGateway(ctx, file, snapshot.Manifest)
	if err != nil {
		return nil, nil, err
	}
	return gatewayStartClient{gateway}, func() { gateway.Close() }, nil
}

func (c gatewayStartClient) admin(spaceID string) *rpcclient.Client {
	return &rpcclient.Client{Gateway: c.gateway, SpaceID: spaceID}
}

func (c gatewayStartClient) Tasks(ctx context.Context, spaceID string) ([]*collectorpb.CollectionTask, error) {
	return c.admin(spaceID).ListTasks(ctx, spaceID, "kline", nil)
}

func (c gatewayStartClient) ResampleTasks(ctx context.Context, spaceID string) ([]*collectorpb.CollectionTask, error) {
	return c.admin(spaceID).ListTasks(ctx, spaceID, "kline_resample", nil)
}

func (c gatewayStartClient) EnableTask(ctx context.Context, spaceID, taskID string) error {
	return c.admin(spaceID).EnableCollectionTask(ctx, spaceID, taskID)
}

func (c gatewayStartClient) SyncSubjects(ctx context.Context, spaceID, tagID string) (int, error) {
	rsp := &collectorpb.SyncSubjectsRsp{}
	if err := c.admin(spaceID).InvokeChecked(ctx, collectMgr, "SyncSubjects", &collectorpb.SyncSubjectsReq{SpaceId: spaceID, TagId: tagID}, rsp); err != nil {
		if rpcclient.HasRetCode(err, commonpb.ErrorCode_CONFLICT) {
			return 0, errSubjectSyncBusy
		}
		return 0, fmt.Errorf("同步标的失败：%w", err)
	}
	subjects := 0
	for _, tag := range rsp.GetTags() {
		if tag.GetStatus() == "failed" {
			return 0, fmt.Errorf("标签 %s 同步失败：%s", tag.GetTagId(), tag.GetMessage())
		}
		if tag.GetTagId() == tagID {
			subjects = int(tag.GetSubjects())
		}
	}
	return subjects, nil
}

func (c gatewayStartClient) status(ctx context.Context, spaceID string) (*collectorpb.GetCollectorStatusRsp, error) {
	status := &collectorpb.GetCollectorStatusRsp{}
	if err := c.admin(spaceID).InvokeChecked(ctx, collectMgr, "GetCollectorStatus", &collectorpb.GetCollectorStatusReq{SpaceId: spaceID}, status); err != nil {
		return nil, fmt.Errorf("读取采集状态失败：%w", err)
	}
	return status, nil
}

// HistorySeeds 列出空间里各数据集的首次历史补齐记录。
func (c gatewayStartClient) HistorySeeds(ctx context.Context, spaceID string) ([]*collectorpb.HistorySeed, error) {
	rsp := &collectorpb.ListHistorySeedsRsp{}
	if err := c.admin(spaceID).InvokeChecked(ctx, collectMgr, "ListHistorySeeds", &collectorpb.ListHistorySeedsReq{SpaceId: spaceID}, rsp); err != nil {
		return nil, fmt.Errorf("读取历史补齐进度失败：%w", err)
	}
	return rsp.GetSeeds(), nil
}

// SubmitRecalc 提交因子任务的历史补算，按正在运行的策略避让（avoid=auto 的同一规则）：刚建的默认实例还在等补历史、
// 一期都没出过，不算在运行，系统初始化时因此全速补算；已有策略在跑（比如给运行中的系统新接一个市场）时避开它们的收线时刻。
func (c gatewayStartClient) SubmitRecalc(ctx context.Context, spaceID, taskID, jobID string, from, to time.Time) (string, error) {
	avoid, _, err := runningAvoid(ctx, c.gateway, time.Now())
	if err != nil {
		return "", fmt.Errorf("计算补算要避让的策略：%w", err)
	}
	rsp := &factorpb.RecalcFactorsRsp{}
	err = c.admin(spaceID).InvokeChecked(ctx, factorMgr, "RecalcFactors", &factorpb.RecalcFactorsReq{
		TaskId:    taskID,
		JobId:     jobID,
		StartTime: from.UTC().Format(time.RFC3339),
		EndTime:   to.UTC().Format(time.RFC3339),
		Avoid:     avoid.String(),
	}, rsp)
	return rsp.GetJob().GetStatus(), err
}

// setupStartRecalcRetries 是固定作业 ID 失败后最多再换几个 ID：setup-start-<任务>-r1 … -r5。
const setupStartRecalcRetries = 5

// setupStartSubmitRecalc 用固定作业 ID setup-start-<任务> 提交补算，重跑不重复提交。同 ID 的作业已经失败或取消时
// （例如写 Storage 超时），固定 ID 会原样返回那个失败的作业、历史一直没算，所以依次试 -r1、-r2……：前一个失败才试下一个，
// 每个 ID 都是幂等的，重跑 setup start-space 停在第一个没失败的作业上，不会再交一份全量补算。
func setupStartSubmitRecalc(ctx context.Context, client setupStartClient, spaceID, taskID string, from, to time.Time) error {
	jobID := "setup-start-" + taskID
	for attempt := 0; ; attempt++ {
		status, err := client.SubmitRecalc(ctx, spaceID, taskID, jobID, from, to)
		if err != nil || (status != "failed" && status != "cancelled") {
			return err
		}
		if attempt == setupStartRecalcRetries {
			return fmt.Errorf("补算作业 %s 失败了 %d 次", jobID, setupStartRecalcRetries+1)
		}
		jobID = fmt.Sprintf("setup-start-%s-r%d", taskID, attempt+1)
	}
}

// HistorySeeding 返回空间里近期历史还没补完、下游仍在等的数据集个数；backfilling（已放行、后台补更早部分）不算。
func (c gatewayStartClient) HistorySeeding(ctx context.Context, spaceID string) (int, error) {
	rsp := &collectorpb.ListHistorySeedsRsp{}
	if err := c.admin(spaceID).InvokeChecked(ctx, collectMgr, "ListHistorySeeds", &collectorpb.ListHistorySeedsReq{SpaceId: spaceID, OnlyRunning: true}, rsp); err != nil {
		return 0, fmt.Errorf("读取历史补齐进度失败：%w", err)
	}
	waiting := 0
	for _, seed := range rsp.GetSeeds() {
		if seed.GetStatus() == "running" {
			waiting++
		}
	}
	return waiting, nil
}

func (c gatewayStartClient) StreamOnline(ctx context.Context, spaceID string) (bool, error) {
	status, err := c.status(ctx, spaceID)
	if err != nil {
		return false, err
	}
	return status.GetStream().GetOnline(), nil
}

func (c gatewayStartClient) Trigger(ctx context.Context, spaceID string) error {
	if err := c.admin(spaceID).InvokeChecked(ctx, collectMgr, "TriggerFetchPlan", &collectorpb.TriggerFetchPlanReq{SpaceId: spaceID}, &collectorpb.TriggerFetchPlanRsp{}); err != nil {
		return fmt.Errorf("触发采集计划失败：%w", err)
	}
	return nil
}

func (c gatewayStartClient) PlanState(ctx context.Context, spaceID string) (bool, string, error) {
	status, err := c.status(ctx, spaceID)
	if err != nil {
		return false, "", err
	}
	return status.GetOpen() != nil || status.GetApplied() != nil, strings.Join(status.GetReasons(), "；"), nil
}

func (c gatewayStartClient) Instances(ctx context.Context, spaceID string) ([]*strategypb.StrategyInstance, error) {
	rsp := &strategypb.ListStrategyInstancesRsp{}
	err := c.admin(spaceID).InvokeChecked(ctx, strategyMgr, "ListStrategyInstances", &strategypb.ListStrategyInstancesReq{
		Page: &commonpb.Page{Page: 1, Size: 100},
	}, rsp)
	return rsp.GetInstances(), err
}

// EnsureStrategy 只建不改：直接新建，Strategy 回答已存在（CONFLICT）就算有了。不先查再建：已软删除的定义
// 也查得到（供历史页面还原），先查会跳过新建，之后建实例被拒“策略定义不存在”；新建会就地重建软删除的定义。
func (c gatewayStartClient) EnsureStrategy(ctx context.Context, spaceID, strategyID, dsl string) error {
	err := c.admin(spaceID).InvokeChecked(ctx, strategyMgr, "CreateStrategy", &strategypb.CreateStrategyReq{
		Strategy: &strategypb.Strategy{StrategyId: strategyID, DslYaml: dsl},
	}, &strategypb.CreateStrategyRsp{})
	if rpcclient.HasRetCode(err, commonpb.ErrorCode_CONFLICT) {
		return nil
	}
	return err
}

func (c gatewayStartClient) CreateInstance(ctx context.Context, instance *strategypb.StrategyInstance) error {
	return c.admin(instance.GetSpaceId()).InvokeChecked(ctx, strategyMgr, "CreateStrategyInstance", &strategypb.CreateStrategyInstanceReq{
		Instance: instance,
	}, &strategypb.CreateStrategyInstanceRsp{})
}

func (c gatewayStartClient) EnableInstance(ctx context.Context, spaceID, instanceID string) error {
	return c.admin(spaceID).InvokeChecked(ctx, strategyMgr, "SetStrategyInstanceEnabled", &strategypb.SetStrategyInstanceEnabledReq{
		InstanceId: instanceID,
		Enabled:    true,
	}, &strategypb.SetStrategyInstanceEnabledRsp{})
}

// DatasetReady 查数据集能否给因子任务当源：是合成任务的结果时，要等这个合成任务启用且准备状态为 ready。
// 只看数据集是否已登记不够：Collector 准备时先建数据集再查 View，查询出错会把刚建的数据集删掉、下一分钟重建。
// 不是合成结果的数据集（直采 K 线）由 setup init 建好，直接放行。
func (c gatewayStartClient) DatasetReady(ctx context.Context, spaceID, datasetID string) (bool, error) {
	tasks, err := c.ResampleTasks(ctx, spaceID)
	if err != nil {
		return false, err
	}
	for _, task := range tasks {
		if task.GetResult().GetDatasetId() == datasetID {
			return task.GetEnabled() && task.GetPrepareState() == "ready", nil
		}
	}
	return true, nil
}

func (c gatewayStartClient) TradingAccounts(ctx context.Context, spaceID string) ([]*tradepb.TradingAccount, error) {
	rsp := &tradepb.ListTradingAccountsRsp{}
	err := c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "ListTradingAccounts", &tradepb.ListTradingAccountsReq{
		Page: &commonpb.Page{Page: 1, Size: 200},
	}, rsp)
	return rsp.GetAccounts(), err
}

func (c gatewayStartClient) CreatePaperAccount(ctx context.Context, spaceID string, paper paperExample, account paperAccount) (string, error) {
	req := &tradepb.CreateTradingAccountReq{
		Name:            account.Name,
		Exchange:        account.Exchange,
		Markets:         []string{paper.Market},
		SettlementAsset: paper.SettlementAsset,
		Paper: &tradepb.PaperConfig{
			InitialBalance: account.InitialBalance,
			MakerFeeRate:   account.MakerFeeRate,
			TakerFeeRate:   account.TakerFeeRate,
			SlippageBps:    "1",
			Leverage:       account.Leverage,
		},
	}
	if paper.Market == "swap" {
		req.MarginMode = "CROSS" // 只有永续要保证金模式
	}
	rsp := &tradepb.CreateTradingAccountRsp{}
	err := c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "CreateTradingAccount", req, rsp)
	id := rsp.GetAccount().GetTradingAccountId()
	if err == nil && id == "" {
		err = errors.New("CreateTradingAccount 没有返回账户 ID")
	}
	return id, err
}

func (c gatewayStartClient) LogicalAccounts(ctx context.Context, spaceID string) ([]*tradepb.LogicalAccount, error) {
	rsp := &tradepb.ListLogicalAccountsRsp{}
	err := c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "ListLogicalAccounts", &tradepb.ListLogicalAccountsReq{
		Page: &commonpb.Page{Page: 1, Size: 200},
	}, rsp)
	return rsp.GetLogicalAccounts(), err
}

func (c gatewayStartClient) CreatePaperLogical(ctx context.Context, spaceID, name, settlementAsset string) (string, error) {
	rsp := &tradepb.CreateLogicalAccountRsp{}
	err := c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "CreateLogicalAccount", &tradepb.CreateLogicalAccountReq{
		Name:            name,
		Environment:     tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER,
		SettlementAsset: settlementAsset,
		ControlMode:     tradepb.ControlMode_CONTROL_MODE_STRATEGY,
	}, rsp)
	id := rsp.GetLogicalAccount().GetLogicalAccountId()
	if err == nil && id == "" {
		err = errors.New("CreateLogicalAccount 没有返回组合 ID")
	}
	return id, err
}

func (c gatewayStartClient) AddLogicalMember(ctx context.Context, spaceID, logicalID, accountID string, priority int32) error {
	return c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "AddLogicalAccountMember", &tradepb.AddLogicalAccountMemberReq{
		LogicalAccountId: logicalID,
		TradingAccountId: accountID,
		Enabled:          true,
		Priority:         priority,
	}, &tradepb.AddLogicalAccountMemberRsp{})
}

func (c gatewayStartClient) ConfirmInstance(ctx context.Context, spaceID, instanceID string) error {
	return c.admin(spaceID).InvokeChecked(ctx, strategyMgr, "ConfirmStrategyInstance", &strategypb.ConfirmStrategyInstanceReq{
		InstanceId: instanceID,
	}, &strategypb.ConfirmStrategyInstanceRsp{})
}

func (c gatewayStartClient) ResumeLogical(ctx context.Context, spaceID, logicalID string) error {
	return c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "ResumeLogicalAccount", &tradepb.ResumeLogicalAccountReq{
		LogicalAccountId: logicalID,
	}, &tradepb.ResumeLogicalAccountRsp{})
}

// SetReserveRatio 只改资金预留比例：接口整体替换资金设置，先取回已有设置再合并。
func (c gatewayStartClient) SetReserveRatio(ctx context.Context, spaceID, logicalID, ratio string) error {
	rsp := &tradepb.GetLogicalAccountRsp{}
	if err := c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "GetLogicalAccount", &tradepb.GetLogicalAccountReq{
		LogicalAccountId: logicalID,
	}, rsp); err != nil {
		return err
	}
	logical := rsp.GetLogicalAccount()
	if logical.GetFundSettingsError() != "" {
		return fmt.Errorf("组合 %s 的资金设置读不出来：%s", logicalID, logical.GetFundSettingsError())
	}
	settings := &tradepb.FundSettings{}
	if existing := logical.GetFundSettings(); existing != nil {
		settings = proto.Clone(existing).(*tradepb.FundSettings)
	}
	settings.ReserveRatio = ratio
	return c.admin(spaceID).InvokeChecked(ctx, tradeConsole, "UpdateLogicalAccountFundSettings", &tradepb.UpdateLogicalAccountFundSettingsReq{
		LogicalAccountId: logicalID,
		Settings:         settings,
	}, &tradepb.UpdateLogicalAccountFundSettingsRsp{})
}
