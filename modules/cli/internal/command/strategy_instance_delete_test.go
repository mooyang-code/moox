package command

import (
	"bytes"
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/errs"
)

// deleteGateway 模拟策略与因子服务：实例 i1 停用中，现货任务还在、永续任务上次已经删掉。
type deleteGateway struct {
	methods   []string
	deleteErr error
	deleteRsp *strategypb.DeleteStrategyInstanceRsp
}

func (g *deleteGateway) Forward(_ context.Context, service, method string, _ int, _ []byte) ([]byte, error) {
	return nil, errs.New(errs.RetServerNoFunc, service+"/"+method)
}

func (g *deleteGateway) Invoke(_ context.Context, service, method string, req, rsp any) error {
	g.methods = append(g.methods, method)
	switch method {
	case "GetStrategyInstance":
		out := rsp.(*strategypb.GetStrategyInstanceRsp)
		out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		out.Instance = &strategypb.StrategyInstance{
			InstanceId:  "i1",
			StrategyId:  "s1",
			Enabled:     false,
			FactorTasks: map[string]string{"spot": "ftask_spot", "swap": "ftask_swap", "equity": "ftask_shared"},
		}
		return nil
	case "DeleteStrategyInstance":
		if g.deleteErr != nil {
			return g.deleteErr
		}
		out := rsp.(*strategypb.DeleteStrategyInstanceRsp)
		if g.deleteRsp != nil {
			proto.Merge(out, g.deleteRsp)
			return nil
		}
		out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		return nil
	case "GetFactorTask":
		out := rsp.(*factorpb.GetFactorTaskRsp)
		switch req.(*factorpb.GetFactorTaskReq).GetTaskId() {
		case "ftask_swap":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_NOT_FOUND}
			return nil
		case "ftask_shared":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
			out.FactorTask = &factorpb.FactorTask{TaskId: "ftask_shared", Name: "公共任务", ResultDatasetId: "dataset_factor_shared"}
			return nil
		}
		out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		out.FactorTask = &factorpb.FactorTask{TaskId: "ftask_spot", Name: "现货因子", ResultDatasetId: "dataset_factor_spot", BoundInstanceId: "i1"}
		return nil
	}
	return errs.New(errs.RetServerNoFunc, service+"/"+method)
}

func (g *deleteGateway) Close() error { return nil }

func runStrategyDeleteCommand(t *testing.T, gateway *deleteGateway, args ...string) (string, error) {
	t.Helper()
	return runStrategyDeleteArgs(t, gateway, append([]string{"--space-id", "crypto", "--instance-id", "i1"}, args...)...)
}

func runStrategyDeleteArgs(t *testing.T, gateway *deleteGateway, args ...string) (string, error) {
	t.Helper()
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })
	cmd := newStrategyInstanceDeleteCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// 没有默认空间：漏写 --space-id 时报错，连预览都不取，不会落到 crypto。
func TestStrategyInstanceDeleteRequiresSpaceID(t *testing.T) {
	gateway := &deleteGateway{}
	_, err := runStrategyDeleteArgs(t, gateway, "--instance-id", "i1", "--yes")
	require.ErrorContains(t, err, "缺少 --space-id")
	assert.Empty(t, gateway.methods)
}

// 不带 --yes 只列出将要删除的任务和数据集，不发删除请求。
func TestStrategyInstanceDeleteOnlyPreviewsWithoutYes(t *testing.T) {
	gateway := &deleteGateway{}
	out, err := runStrategyDeleteCommand(t, gateway)
	require.NoError(t, err)
	preview := parsePreview(t, out)
	assert.Equal(t, "delete_strategy_instance", preview["action"])
	assert.Contains(t, preview["warning"], "不可恢复")
	tasks := preview["delete_factor_tasks"].([]any)
	require.Len(t, tasks, 2)
	assert.Equal(t, "dataset_factor_spot", tasks[0].(map[string]any)["result_dataset_id"])
	assert.Equal(t, "already_deleted", tasks[1].(map[string]any)["state"])
	kept := preview["keep_factor_tasks"].([]any)
	require.Len(t, kept, 1)
	assert.Equal(t, "ftask_shared", kept[0].(map[string]any)["task_id"])
	assert.Equal(t, "未关联到此实例", kept[0].(map[string]any)["reason"])
	assert.NotContains(t, gateway.methods, "DeleteStrategyInstance")
}

func TestStrategyInstanceDeleteRunsWithYes(t *testing.T) {
	gateway := &deleteGateway{}
	out, err := runStrategyDeleteCommand(t, gateway, "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, `"status": "deleted"`)
	assert.Contains(t, gateway.methods, "DeleteStrategyInstance")
}

// 超时（结果未知）或服务端报超时：提示删除未完成、稍后重试。
func TestStrategyInstanceDeleteTimeoutAsksToRetry(t *testing.T) {
	_, err := runStrategyDeleteCommand(t, &deleteGateway{deleteErr: errs.New(errs.RetClientTimeout, "client timeout")}, "--yes")
	require.ErrorContains(t, err, strategyInstanceDeleteIncomplete)

	_, err = runStrategyDeleteCommand(t, &deleteGateway{deleteRsp: &strategypb.DeleteStrategyInstanceRsp{
		RetInfo:    &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "删除因子任务 ftask_spot 未完成：请求超时"},
		Incomplete: true,
	}}, "--yes")
	require.ErrorContains(t, err, strategyInstanceDeleteIncomplete)

	// 还没动手就失败（例如读取因子任务失败或有回放在进行）：原样报错，不加“删除未完成”。
	_, err = runStrategyDeleteCommand(t, &deleteGateway{deleteRsp: &strategypb.DeleteStrategyInstanceRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_INNER_ERR, Msg: "读取因子任务 ftask_spot 失败，暂不能删除"},
	}}, "--yes")
	require.ErrorContains(t, err, "读取因子任务")
	assert.NotContains(t, err.Error(), strategyInstanceDeleteIncomplete)

	_, err = runStrategyDeleteCommand(t, &deleteGateway{deleteRsp: &strategypb.DeleteStrategyInstanceRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: "有回放正在读取这个实例的数据（rep-1），请先取消回放，再删除实例"},
	}}, "--yes")
	require.ErrorContains(t, err, "请先取消回放")
	assert.NotContains(t, err.Error(), strategyInstanceDeleteIncomplete)
}
