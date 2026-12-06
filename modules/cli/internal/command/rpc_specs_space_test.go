package command

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// CLI 规格的空间写法要与服务目录 catalog.yaml 的 space_policy 对得上（目录只给带控制台名的服务写空间策略，其余服务不比）：
//   - global：不分空间。只靠请求头带空间的规格不能强制 --space-id（空间写进请求体字段的除外，如 monitor arrival）；
//   - space_optional：不带空间也能调。规格不能强制 --space-id：标 NoSpace、SpaceOptional（可选的 --space-id），或用 SpaceRequiredBy 只在部分请求里要；
//   - space_required：规格不能标 NoSpace；
//   - SpaceRequiredBy 只用于 space_optional 的方法。
func TestRPCSpecSpaceModesMatchServiceCatalog(t *testing.T) {
	for _, spec := range allRPCSpecs() {
		path := strings.Join(spec.Path, " ")
		method := spec.Service + "." + spec.Method
		policy, known := gatewayMethodSpacePolicy(spec.Service, spec.Method)
		if spec.SpaceOptional {
			assert.False(t, spec.NoSpace || spec.SpaceRequiredBy != "", "%s：SpaceOptional 不能和 NoSpace、SpaceRequiredBy 同时用", path)
			assert.Equal(t, servicecatalog.SpacePolicyOptional, policy, "%s：SpaceOptional 只用于 space_optional 的方法（%s）", path, method)
		}
		if spec.SpaceRequiredBy != "" {
			assert.False(t, spec.NoSpace, "%s：SpaceRequiredBy 不能和 NoSpace 同时用", path)
			assert.Equal(t, servicecatalog.SpacePolicyOptional, policy, "%s：SpaceRequiredBy 只用于 space_optional 的方法（%s）", path, method)
		}
		if !known {
			continue
		}
		switch policy {
		case servicecatalog.SpacePolicyGlobal:
			headerOnly := !spec.NoSpace && spec.SpaceField == ""
			assert.False(t, headerOnly, "%s：%s 不分空间，不能只为请求头强制 --space-id，改成 NoSpace", path, method)
		case servicecatalog.SpacePolicyOptional:
			assert.True(t, spec.NoSpace || spec.SpaceOptional || spec.SpaceRequiredBy != "", "%s：%s 不带空间也能调，不能强制 --space-id", path, method)
		case servicecatalog.SpacePolicyRequired:
			assert.False(t, spec.NoSpace, "%s：%s 要求空间，规格不能标 NoSpace", path, method)
		}
	}
}

// strategy validate 只在给了 --factor-task 时要空间：纯语法校验不带空间头，给了任务没写空间时报错且不发请求。
func TestStrategyValidateRequiresSpaceOnlyWithFactorTasks(t *testing.T) {
	gateway := &rpcFakeGateway{response: `{"ret_info":{"code":0}}`}
	useRPCGateway(t, gateway)
	spec := specByPath(t, "strategy", "validate")
	dsl := writeTestDSL(t)

	_, _, err := runSpecCommand(t, spec, "--dsl-file", dsl)
	require.NoError(t, err)
	assert.Empty(t, gateway.spaceID, "纯语法校验不带空间头")

	gateway.calls = 0
	_, _, err = runSpecCommand(t, spec, "--dsl-file", dsl, "--factor-task", "swap=ftask_a")
	require.ErrorContains(t, err, "缺少 --space-id：给了 --factor-task 时要写明空间")
	assert.Zero(t, gateway.calls)
	_, _, err = runSpecCommand(t, spec, "--dsl-file", dsl, "--data", `{"factor_tasks":{"swap":"ftask_a"}}`)
	require.ErrorContains(t, err, "缺少 --space-id")
	assert.Zero(t, gateway.calls)

	_, _, err = runSpecCommand(t, spec, "--dsl-file", dsl, "--factor-task", "swap=ftask_a", "--space-id", "crypto")
	require.NoError(t, err)
	assert.Equal(t, "crypto", gateway.spaceID)

	flag := buildRPCCommand(spec).Flags().Lookup("space-id")
	require.NotNil(t, flag)
	assert.Equal(t, "空间 ID（给了 --factor-task 时必填，否则可省略）", flag.Usage)
}

// 归档的总览、查看与取消运行：--space-id 可省略（不带空间头），给了就带空间头让服务端按空间裁剪。
func TestArchiveRunCommandsTakeOptionalSpace(t *testing.T) {
	gateway := &rpcFakeGateway{response: `{"ret_info":{"code":0}}`}
	useRPCGateway(t, gateway)
	spec := specByPath(t, "archive", "runs", "get")
	_, _, err := runSpecCommand(t, spec, "--run-id", "r1")
	require.NoError(t, err)
	assert.Empty(t, gateway.spaceID)
	_, _, err = runSpecCommand(t, spec, "--run-id", "r1", "--space-id", "crypto")
	require.NoError(t, err)
	assert.Equal(t, "crypto", gateway.spaceID)
	for _, path := range [][]string{{"archive", "overview"}, {"archive", "runs", "cancel"}} {
		require.NotNil(t, buildRPCCommand(specByPath(t, path...)).Flags().Lookup("space-id"), strings.Join(path, " "))
	}
}

func writeTestDSL(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.yaml")
	require.NoError(t, os.WriteFile(path, []byte("name: t\n"), 0o600))
	return path
}
