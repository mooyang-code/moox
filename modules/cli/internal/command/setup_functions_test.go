package command

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeFunctionCloud 按命名空间列出预设的函数。
type fakeFunctionCloud struct{ functions map[string][]string }

func (c fakeFunctionCloud) ListSCFNamespaces(context.Context) ([]string, error) {
	namespaces := make([]string, 0, len(c.functions))
	for namespace := range c.functions {
		namespaces = append(namespaces, namespace)
	}
	return namespaces, nil
}

func (c fakeFunctionCloud) ListSCFFunctions(_ context.Context, namespace string) ([]string, error) {
	return c.functions[namespace], nil
}

func (fakeFunctionCloud) DeleteSCFFunction(context.Context, string, string) error { return nil }

// 卸载清理只认各空间的采集计划命名空间（moox-<空间>-plan 及分片）里 moox- 开头的函数，改名前留下的旧名字也算；别的命名空间不碰。
func TestListRegionPlanFunctionsOnlyTakesPlanNamespaces(t *testing.T) {
	cloud := fakeFunctionCloud{functions: map[string][]string{
		"moox-crypto-plan":    {"moox-crypto-binance-spot-nanjing-000", "moox-fetch-plan-crypto-spot-nanjing-000", "someone-else"},
		"moox-stockcn-plan-2": {"moox-stockcn-eastmoney-equity-nanjing-050"},
		"default":             {"moox-crypto-binance-spot-nanjing-001"},
		"moox-crypto-ns":      {"moox-crypto-okx-swap-tokyo-000"},
	}}
	functions, err := listRegionPlanFunctions(context.Background(), cloud, "ap-nanjing")
	require.NoError(t, err)
	got := map[string]string{}
	for _, function := range functions {
		got[function.Name] = function.Namespace
	}
	require.Equal(t, map[string]string{
		"moox-crypto-binance-spot-nanjing-000":      "moox-crypto-plan",
		"moox-fetch-plan-crypto-spot-nanjing-000":   "moox-crypto-plan",
		"moox-stockcn-eastmoney-equity-nanjing-050": "moox-stockcn-plan-2",
	}, got)
}
