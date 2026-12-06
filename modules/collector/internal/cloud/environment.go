package cloud

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/packages/tencentenv"
)

const (
	// packageIDKey 是函数环境里的代码包 ID。它兼作“代码已换好”的标记：只在换代码成功之后写入。
	packageIDKey = "MOOX_CODE_PACKAGE_ID"
	// planKey 是定时采集函数的采集计划，必须与 marketfetch.PlanEnvName 一致。
	planKey = "MOOX_MARKET_FETCH_PLAN"
	// modeKey 为 backfill 时是补采函数。
	modeKey = "MOOX_MARKET_FETCH_MODE"
	// timeoutKey 是函数内单次运行的超时，必须与函数配置的超时一致（60 秒）。
	timeoutKey = "MOOX_FETCH_TIMEOUT_SECONDS"
)

// secretEnvironmentSuffixes 是读回结果带出包外之前要去掉的密钥项后缀：调用方密钥（MOOX_CALLER_KEY），
// 以及名字按后缀看像密钥的项（基础环境文件里可能带着别的密钥）。
var secretEnvironmentSuffixes = []string{"_KEY", "_SECRET", "_PASSWORD", "_TOKEN", "_CREDENTIALS"}

// mergeEnvironment 以云上现有环境为底（人工加的键保留），再覆盖期望值。
func mergeEnvironment(current, desired map[string]string) map[string]string {
	out := make(map[string]string, len(current)+len(desired))
	for key, value := range current {
		out[key] = value
	}
	for key, value := range desired {
		out[key] = value
	}
	return out
}

// environmentCovers 判断 want 的每一项在 current 里都有且值相等；current 多出来的项不算不一致。
func environmentCovers(current, want map[string]string) bool {
	for key, value := range want {
		if actual, ok := current[key]; !ok || actual != value {
			return false
		}
	}
	return true
}

// publicEnvironment 返回去掉密钥项的环境副本，供包外比对与展示。
func publicEnvironment(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for key, value := range values {
		if !isSecretEnvironmentKey(key) {
			out[key] = value
		}
	}
	return out
}

func isSecretEnvironmentKey(key string) bool {
	upper := strings.ToUpper(key)
	for _, suffix := range secretEnvironmentSuffixes {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// validateEnvironment 校验写给函数的完整环境。cloud 包只管两种函数：带采集计划的定时采集函数与补采函数；
// 两者都不连 EventBus（环境里出现 EventBus 项直接拒绝），都经外部入口写 Storage、报日志中心，单次运行超时都是 60 秒，
// 合计不超过 4096 字节。
func validateEnvironment(values map[string]string) error {
	if strings.TrimSpace(values[planKey]) == "" && strings.TrimSpace(values[modeKey]) != "backfill" {
		return fmt.Errorf("只管理带采集计划的定时采集函数与补采函数：环境里没有 %s，%s 也不是 backfill", planKey, modeKey)
	}
	if err := tencentenv.ValidateCollectorMarketFetchEnvironment(values); err != nil {
		return err
	}
	if values[timeoutKey] != strconv.Itoa(tencentenv.CollectorTimerTimeoutSeconds) {
		return fmt.Errorf("环境里的 %s 必须是 %d", timeoutKey, tencentenv.CollectorTimerTimeoutSeconds)
	}
	return nil
}

// isSupportedTimerCron 判断定时器的 cron 是不是采集计划会用到的那几种：秒位可错开，
// 每小时一次的分片还可以错开分钟位，其余只能是固定的几种周期。
func isSupportedTimerCron(cron string) bool {
	fields := strings.Fields(cron)
	if len(fields) != 7 {
		return false
	}
	second, err := strconv.Atoi(fields[0])
	if err != nil || second < 0 || second > 59 {
		return false
	}
	if fields[1] != "*" {
		minute, minuteErr := strconv.Atoi(fields[1])
		if minuteErr == nil && minute >= 0 && minute <= 59 && strings.Join(fields[2:], " ") == "* * * * *" {
			return true
		}
	}
	fields[0] = "0"
	switch strings.Join(fields, " ") {
	case "0 * * * * * *", "0 */5 * * * * *", "0 */15 * * * * *", "0 */30 * * * * *", "0 0 * * * * *", "0 0 */4 * * * *", "0 0 0 * * * *":
		return true
	default:
		return false
	}
}
