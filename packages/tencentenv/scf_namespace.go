package tencentenv

import "strings"

// 采集计划云函数的命名空间：每个空间一个 moox-<空间>-plan，放满后的分片依次是 moox-<空间>-plan-2、-3……
// （Collector 按函数名末尾的序号分片）。这些命名空间只由 Collector 为对应空间建，里面的函数都归这个空间：
// Collector 判断函数归属、删云账号前的检查、moox-cli 清理云函数都按这里的规则认命名空间。
const (
	planNamespacePrefix = "moox-"
	planNamespaceSuffix = "-plan"
)

// FunctionNamePrefix 是 Collector 建的云函数（定时与补采函数）名字的共同前缀，用来在云账号里认出系统建的函数；
// 归属仍按命名空间判断，列函数时先按它筛，再看命名空间。
const FunctionNamePrefix = "moox-"

// PlanNamespace 返回空间的第一片命名空间 moox-<空间>-plan。
func PlanNamespace(spaceID string) string {
	return planNamespacePrefix + strings.ToLower(strings.TrimSpace(spaceID)) + planNamespaceSuffix
}

// IsSpacePlanNamespace 判断 namespace 是不是空间 spaceID 的命名空间（第一片或分片 -<N>）。
func IsSpacePlanNamespace(spaceID, namespace string) bool {
	base := PlanNamespace(spaceID)
	if namespace == base {
		return true
	}
	shard, ok := strings.CutPrefix(namespace, base+"-")
	return ok && isDigits(shard)
}

// IsPlanNamespace 判断 namespace 是不是某个空间的命名空间：moox-<空间>-plan 或 moox-<空间>-plan-<N>。
func IsPlanNamespace(namespace string) bool {
	rest, ok := strings.CutPrefix(namespace, planNamespacePrefix)
	if !ok {
		return false
	}
	if cut := strings.LastIndex(rest, "-"); cut > 0 && isDigits(rest[cut+1:]) {
		rest = rest[:cut]
	}
	space, ok := strings.CutSuffix(rest, planNamespaceSuffix)
	return ok && space != ""
}

func isDigits(value string) bool {
	return value != "" && strings.Trim(value, "0123456789") == ""
}
