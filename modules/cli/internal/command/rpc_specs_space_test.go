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

// noSpaceOnSpaceRequired 是标 NoSpace、但服务目录里是 space_required 的规格。目录的空间策略写的是控制台的调用方式
// （控制台总带当前空间）；这些方法的服务端不带空间头也能调：按请求体的 space_id 过滤，或汇总全部空间、按 ID 查单条。
var noSpaceOnSpaceRequired = map[string]string{
	"archive overview":            "不带空间时汇总全部空间",
	"archive tasks list":          "请求体 space_id 留空表示全部空间",
	"archive runs list":           "请求体 space_id 留空表示全部空间",
	"archive runs get":            "按运行 ID 查",
	"archive runs cancel":         "按运行 ID 取消",
	"collector history-seed list": "请求体 space_id 留空表示全部空间",
}

// CLI 规格的空间写法要与服务目录 catalog.yaml 的 space_policy 对得上（目录只给带控制台名的服务写空间策略，其余服务不比）：
//   - global：不分空间。只靠请求头带空间的规格不能强制 --space-id（空间写进请求体字段的除外，如 monitor arrival）；
//   - space_optional：不带空间也能调。规格不能强制 --space-id：标 NoSpace，或用 SpaceRequiredBy 只在部分请求里要；
//   - space_required：规格不能标 NoSpace，noSpaceOnSpaceRequired 列出的例外除外；
//   - SpaceRequiredBy 只用于 space_optional 的方法。
func TestRPCSpecSpaceModesMatchServiceCatalog(t *testing.T) {
	excepted := map[string]bool{}
	for _, spec := range allRPCSpecs() {
		path := strings.Join(spec.Path, " ")
		method := spec.Service + "." + spec.Method
		policy, known := gatewayMethodSpacePolicy(spec.Service, spec.Method)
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
			assert.True(t, spec.NoSpace || spec.SpaceRequiredBy != "", "%s：%s 不带空间也能调，不能强制 --space-id", path, method)
		case servicecatalog.SpacePolicyRequired:
			if spec.NoSpace {
				_, ok := noSpaceOnSpaceRequired[path]
				assert.True(t, ok, "%s：%s 要求空间，规格不能标 NoSpace", path, method)
				excepted[path] = true
			}
		}
	}
	for path := range noSpaceOnSpaceRequired {
		assert.True(t, excepted[path], "%s 已不是 space_required 方法上的 NoSpace 规格，从例外里删掉", path)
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

func writeTestDSL(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.yaml")
	require.NoError(t, os.WriteFile(path, []byte("name: t\n"), 0o600))
	return path
}
