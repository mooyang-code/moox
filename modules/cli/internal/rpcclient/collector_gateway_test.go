package rpcclient

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayauth/authtest"

	"github.com/mooyang-code/moox/modules/cli/internal/gatewayio"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/mooyang-code/moox/modules/cli/internal/testfixture"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	directorypb "github.com/mooyang-code/moox/packages/gatewayclient/directorypb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	"trpc.group/trpc-go/trpc-go/server"
	"trpc.group/trpc-go/trpc-go/transport"
)

type collectorWire struct {
	pb.UnimplementedCollectMgr
	directorypb.UnimplementedDirectory
	calls chan string
}

func (w *collectorWire) GetDirectory(_ context.Context, _ *directorypb.GetDirectoryReq) (*directorypb.GetDirectoryRsp, error) {
	// 目录只有主机与部署，CLI 按内嵌的服务目录自己展开出 CollectMgr 在 control 上。
	return &directorypb.GetDirectoryRsp{Changed: true, Version: "v1",
		Hosts:       []*directorypb.DirectoryHost{{HostId: "control", Address: "public-must-not-be-dialed.example.test", Reachability: "direct", Enabled: true}},
		Deployments: []*directorypb.DirectoryDeployment{{HostId: "control", ComponentId: "admin", Enabled: true}, {HostId: "control", ComponentId: "collector", Enabled: true}}}, nil
}

func (w *collectorWire) CreateTask(_ context.Context, req *pb.CreateTaskReq) (*pb.CreateTaskRsp, error) {
	if req.GetTask().GetSpaceId() != "stockcn" || req.GetTask().GetEnabled() || req.GetTask().GetCollectParams().GetFields()["frequency"].GetStringValue() != "1m" {
		return nil, fmt.Errorf("invalid disabled task or scope")
	}
	w.calls <- "CreateTask"
	return &pb.CreateTaskRsp{RetInfo: &commonpb.RetInfo{}, TaskId: "task-1"}, nil
}

func (w *collectorWire) GetTaskDetail(_ context.Context, req *pb.GetTaskDetailReq) (*pb.GetTaskDetailRsp, error) {
	if req.GetSpaceId() != "stockcn" || req.GetTaskId() != "task-1" {
		return nil, fmt.Errorf("invalid detail scope")
	}
	w.calls <- "GetTaskDetail"
	params, _ := structpb.NewStruct(map[string]any{"frequency": "1m", "allowed_lateness_seconds": 30})
	return &pb.GetTaskDetailRsp{RetInfo: &commonpb.RetInfo{}, Task: &pb.CollectionTask{SpaceId: "stockcn", TaskId: "task-1", TaskName: "task", CollectParams: params}}, nil
}

func (w *collectorWire) UpdateTask(_ context.Context, req *pb.UpdateTaskReq) (*pb.UpdateTaskRsp, error) {
	if req.GetSpaceId() != "stockcn" || req.GetTaskId() != "task-1" || !req.GetTask().GetEnabled() || req.GetTask().GetCollectParams().GetFields()["allowed_lateness_seconds"].GetNumberValue() != 30 {
		return nil, fmt.Errorf("task fields changed during enable")
	}
	w.calls <- "UpdateTask"
	return &pb.UpdateTaskRsp{RetInfo: &commonpb.RetInfo{}}, nil
}

func (w *collectorWire) GetTaskList(_ context.Context, req *pb.GetTaskListReq) (*pb.GetTaskListRsp, error) {
	if req.GetSpaceId() != "stockcn" || req.GetPage().GetSize() != 1000 {
		return nil, fmt.Errorf("invalid list scope")
	}
	w.calls <- "GetTaskList"
	return &pb.GetTaskListRsp{RetInfo: &commonpb.RetInfo{}, Tasks: []*pb.CollectionTask{{SpaceId: "stockcn", TaskId: "task-1"}}}, nil
}

func (w *collectorWire) DisableTask(_ context.Context, req *pb.DisableTaskReq) (*pb.DisableTaskRsp, error) {
	if req.GetSpaceId() != "stockcn" || req.GetTaskId() != "task-1" {
		return nil, fmt.Errorf("invalid disable scope")
	}
	w.calls <- "DisableTask"
	return &pb.DisableTaskRsp{RetInfo: &commonpb.RetInfo{}}, nil
}

func (w *collectorWire) DeleteTask(_ context.Context, req *pb.DeleteTaskReq) (*pb.DeleteTaskRsp, error) {
	if req.GetSpaceId() != "stockcn" || req.GetTaskId() != "task-1" || !req.GetDeleteResultData() {
		return nil, fmt.Errorf("invalid delete scope")
	}
	w.calls <- "DeleteTask"
	return &pb.DeleteTaskRsp{RetInfo: &commonpb.RetInfo{}}, nil
}

func (w *collectorWire) GetTaskResultInventory(_ context.Context, req *pb.GetTaskResultInventoryReq) (*pb.GetTaskResultInventoryRsp, error) {
	if req.GetSpaceId() != "stockcn" {
		return nil, fmt.Errorf("inventory scope changed")
	}
	w.calls <- "GetTaskResultInventory"
	return &pb.GetTaskResultInventoryRsp{Entries: []*pb.TaskResultInventoryEntry{{SpaceId: "stockcn", TaskId: "task-1", DatasetId: "dataset_task_1"}}}, nil
}

func TestCollectorTaskWorkflowUsesNativeGatewayJSONAndInventoryPB(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	wire := &collectorWire{calls: make(chan string, 8)}
	svc := server.New(server.WithTransport(transport.NewServerTransport()), server.WithListener(listener), server.WithAddress(listener.Addr().String()), server.WithNetwork("tcp"), server.WithProtocol("trpc"))
	pb.RegisterCollectMgrService(svc, wire)
	directorypb.RegisterDirectoryService(svc, wire)
	go func() { _ = svc.Serve() }()
	t.Cleanup(func() { _ = svc.Close(nil) })
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	operator := filepath.Join(root, ".config", "moox")
	require.NoError(t, os.MkdirAll(operator, 0o700))
	knownHosts := filepath.Join(operator, "known_hosts")
	require.NoError(t, os.WriteFile(knownHosts, nil, 0o600))
	snapshot := &topology.Config{}
	testfixture.SetHost(snapshot, testfixture.GatewaySSH(t, "control", listener.Addr().String(), knownHosts), "admin", "eventbus")
	require.NoError(t, os.WriteFile(filepath.Join(operator, "moox-cli.key"), []byte(gatewayauth.EncodeSigningKey(authtest.Identity("moox-cli").Key)+"\n"), 0o600))
	gateway, err := gatewayio.Open(context.Background(), snapshot)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gateway.Close()) })
	c := &Client{Gateway: gateway}
	ctx := context.Background()
	id, err := c.CreateTask(ctx, "stockcn", "task", "kline", "moox-cli", []string{"cn_a_share"}, map[string]any{"frequency": "1m"}, nil)
	require.NoError(t, err)
	require.Equal(t, "task-1", id)
	require.NoError(t, c.EnableCollectionTask(ctx, "stockcn", id))
	tasks, err := c.ListEnabledTasks(ctx, "stockcn")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, id, tasks[0].GetTaskId())
	require.NoError(t, c.DisableTask(ctx, "stockcn", id))
	require.NoError(t, c.DeleteTask(ctx, "stockcn", id, true))
	var inventory pb.GetTaskResultInventoryRsp
	require.NoError(t, gateway.Invoke(ctx, "trpc.moox.collector.CollectMgr", "GetTaskResultInventory", &pb.GetTaskResultInventoryReq{SpaceId: "stockcn"}, &inventory))
	require.Len(t, inventory.GetEntries(), 1)
	require.Equal(t, "dataset_task_1", inventory.GetEntries()[0].GetDatasetId())
	for _, method := range []string{"CreateTask", "GetTaskDetail", "UpdateTask", "GetTaskList", "DisableTask", "DeleteTask", "GetTaskResultInventory"} {
		select {
		case got := <-wire.calls:
			require.Equal(t, method, got)
		case <-time.After(time.Second):
			t.Fatalf("missing native call %s", method)
		}
	}
	_, err = (&Client{}).ListEnabledTasks(ctx, "stockcn")
	require.ErrorContains(t, err, "SSH gateway")
}
