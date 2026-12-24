package command

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

// setupBuiltinTask 是一条内置采集任务（config/setup/collection-tasks.yaml）。
type setupBuiltinTask struct {
	SpaceID  string `json:"space_id"`
	TaskID   string `json:"task_id"`
	TaskName string `json:"task_name"`
}

// setupBuiltinTasks 是 moox-collector-cli init 的结果：补写了哪些任务，只查时是缺哪些。
type setupBuiltinTasks struct {
	TasksCreated   int                `json:"tasks_created"`
	TasksUnchanged int                `json:"tasks_unchanged"`
	Tasks          []setupBuiltinTask `json:"tasks,omitempty"`
}

// setupBuiltinGap 是保留更新之后，这一版带了而线上还没有的内置数据。
type setupBuiltinGap struct {
	Metadata []string           `json:"metadata,omitempty"`
	Tasks    []setupBuiltinTask `json:"collection_tasks,omitempty"`
	Note     string             `json:"note"`
}

// defaultSetupSeedTasks 经 SSH 在 Collector 所在的主机上跑 moox-collector-cli init，种子用这次部署到主机上的那份。
// 只新建库里没有的任务（保持停用），已有的不动；check 为 true 时只查不写。
func defaultSetupSeedTasks(ctx context.Context, snapshot *setupSnapshot, check bool) (setupBuiltinTasks, error) {
	var summary setupBuiltinTasks
	host := snapshot.Manifest.ComponentHost("collector")
	if host == "" {
		return summary, nil
	}
	remote := newHostRemote(snapshot.Manifest, "")
	defer remote.Close()
	argv := []string{
		remoteBinaryPath(snapshot.Manifest, "moox-collector-cli"), "init",
		"--db-path", path.Join(resolveDeployRoot(snapshot.Manifest), "data", "collector", "moox_collector.db"),
		"--seed-file", remoteConfigPath(snapshot.Manifest, "collector", "collection-tasks.yaml"),
		"--config", remoteConfigPath(snapshot.Manifest, "collector", "app.yaml"),
	}
	if check {
		argv = append(argv, "--check")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	result, err := remote.Exec(ctx, host, argv, nil)
	if err != nil {
		return summary, fmt.Errorf("在主机 %s 上核对内置采集任务失败：%s（%w）", host, strings.TrimSpace(result.Stderr), err)
	}
	if err := json.Unmarshal([]byte(result.Stdout), &summary); err != nil {
		return summary, fmt.Errorf("读不懂主机 %s 上 moox-collector-cli init 的输出：%w", host, err)
	}
	return summary, nil
}

// seedSetupTasks 补上库里没有的内置采集任务。Collector 启动时才给新任务建结果数据集，所以补过就重启它并等它就绪。
func seedSetupTasks(ctx context.Context, deps setupDeps, snapshot *setupSnapshot) (setupBuiltinTasks, error) {
	summary, err := deps.seedTasks(ctx, snapshot, false)
	if err != nil || summary.TasksCreated == 0 {
		return summary, err
	}
	host := snapshot.Manifest.HostByID(snapshot.Manifest.ComponentHost("collector"))
	if _, err := deps.operate(ctx, host, "collector", "restart"); err != nil {
		return summary, fmt.Errorf("已补写 %d 个内置采集任务，但重启 Collector 失败：%w", summary.TasksCreated, err)
	}
	pending, err := deps.waitReady(ctx, host, []string{"collector"}, setupReadyTimeout)
	if err != nil {
		return summary, err
	}
	if len(pending) != 0 {
		return summary, fmt.Errorf("已补写 %d 个内置采集任务，但 Collector 重启后没有就绪：%s", summary.TasksCreated, pending["collector"])
	}
	return summary, nil
}

// findSetupBuiltinGap 只读比对这一版的种子与线上，列出缺的业务空间、元数据与采集任务；都齐时返回 nil。
func findSetupBuiltinGap(ctx context.Context, deps setupDeps, snapshot *setupSnapshot, storageHost string, bundle setupInitBundle) (*setupBuiltinGap, error) {
	storage, err := deps.openInitStorage(ctx, snapshot, storageHost)
	if err != nil {
		return nil, err
	}
	defer storage.Close()
	gap := &setupBuiltinGap{Note: "这一版新带的内置数据线上还没有，要用时运行 moox-cli setup init 补上（只建不改，采集任务补上后仍是停用；以前删掉的内置任务也会补回来）"}
	if gap.Metadata, err = storage.Missing(ctx, bundle.Calls); err != nil {
		return nil, err
	}
	tasks, err := deps.seedTasks(ctx, snapshot, true)
	if err != nil {
		return nil, err
	}
	if gap.Tasks = tasks.Tasks; len(gap.Metadata) == 0 && len(gap.Tasks) == 0 {
		return nil, nil
	}
	return gap, nil
}

// missingMetadata 逐条查种子里的元数据在不在，返回缺的，写成“类别/标识”。
func missingMetadata(ctx context.Context, gateway gatewayclient.Invoker, calls []metadataImportCall) ([]string, error) {
	var missing []string
	for _, call := range calls {
		if call.Exists == nil {
			continue
		}
		found, _, _, err := inspectMetadataApplyPage(ctx, gateway, call.Resource, call.Exists, call.Request)
		if err != nil {
			return nil, err
		}
		if !found {
			missing = append(missing, call.Resource+"/"+metadataCallID(call))
		}
	}
	return missing, nil
}

func metadataCallID(call metadataImportCall) string {
	switch request := call.Request.(type) {
	case *pb.CreateSpaceReq:
		return request.GetSpace().GetSpaceId()
	case *pb.UpsertDataSourceReq:
		return request.GetDataSource().GetSpaceId() + "/" + request.GetDataSource().GetDataSourceId()
	case *pb.UpsertTagReq:
		return request.GetTag().GetSpaceId() + "/" + request.GetTag().GetTagId()
	case *pb.UpsertDatasetReq:
		return request.GetDataset().GetSpaceId() + "/" + request.GetDataset().GetDatasetId()
	}
	return ""
}
