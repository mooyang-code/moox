package report

// HealthStatusSeverity 是 moox-cli doctor 告警清单用的状态严重程度映射：
// healthy/ok/disabled/unchecked 返回空（非问题），down/stale/firing 返回 "critical"，其余异常状态返回 "warning"。
func HealthStatusSeverity(status string) string {
	switch status {
	case "", "healthy", "ok", "disabled", "unchecked":
		return ""
	case "down", "stale", "firing":
		return "critical"
	default:
		return "warning"
	}
}

// HealthStatusRank 返回规范健康状态的严重程度排序权重（越大越严重），Monitor 汇总健康视图时用它取最严重的状态。
func HealthStatusRank(status string) int {
	switch status {
	case "down":
		return 5
	case "degraded":
		return 4
	case "unknown":
		return 3
	case "healthy":
		return 2
	default:
		return 1
	}
}
