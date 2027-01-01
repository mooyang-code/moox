package engine

import (
	"errors"
	"math"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// rowEnv 构造一行的表达式环境：列值、截面预计算变量、params() 的参数值、score、instrument_id 与 bars。
func rowEnv(expression *dsl.Expression, id string, row Row, score float64, vars map[string]float64) map[string]any {
	env := make(map[string]any, len(row.Values)+len(vars)+len(expression.ParamRefs)+3)
	for column, value := range row.Values {
		env[column] = value
	}
	for name, value := range vars {
		env[name] = value
	}
	for _, ref := range expression.ParamRefs {
		value, ok := row.Params[ref.Member][ref.Name]
		if !ok {
			value = math.NaN()
		}
		env[ref.Variable] = value
	}
	env["instrument_id"] = id
	env["score"] = score
	previous := row.Previous
	if previous == nil {
		previous = map[string]float64{}
	}
	env["bars"] = []map[string]float64{row.Values, previous}
	// 附加来源的列在行里写作 来源名.列名，表达式按 来源名.列名 访问：每个引用到的来源放一个 列名 → 值 的字典。
	for _, source := range expression.Sources {
		values := make(map[string]float64)
		prefix := source + "."
		for column, value := range row.Values {
			if strings.HasPrefix(column, prefix) {
				values[column[len(prefix):]] = value
			}
		}
		env[source] = values
	}
	return env
}

// errExprRuntime 与 scoreRuntimeReason 是表达式求值出错的中文说明；表达式库的英文原文不进入结果记录。保存与编译时已经
// 拒绝了会在求值时必然出错的写法（?? 与范围、分支类型不同的三元表达式、写错的正则等），DSL 的限制又让其余运行错误
// 不会发生，这里只是兜底。
var errExprRuntime = errors.New("表达式求值出错")

// scoreRuntimeReason 是分数表达式运行出错时的明细原因 score_error:<中文原因>。
const scoreRuntimeReason = "score_error:求值出错"

func toFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case int32:
		return float64(typed), true
	default:
		return 0, false
	}
}

// zScore 是截面标准化：样本值全部相同、或标准差相对量级小到只剩浮点误差时，全部记 0。先按样本的最大绝对值缩放到 [-1, 1]
// 再算均值与方差（z 值与缩放无关）：直接累加偏差平方会在量级接近 1e154 时溢出成 Inf，有限的偏差除以 Inf 得 0，
// 悄悄把所有标的的分数变成相同的 0。
func zScore(ids []string, values map[string]float64) map[string]float64 {
	result := make(map[string]float64, len(ids))
	if len(ids) == 0 {
		return result
	}
	scale := 0.0
	for _, id := range ids {
		scale = math.Max(scale, math.Abs(values[id]))
	}
	if scale == 0 || math.IsInf(scale, 0) || math.IsNaN(scale) {
		// 全 0 无离散度；含 Inf、NaN 的样本交给上层的非有限值检查，这里不制造有限的分数。
		for _, id := range ids {
			result[id] = 0
		}
		if math.IsInf(scale, 0) || math.IsNaN(scale) {
			for _, id := range ids {
				result[id] = math.NaN()
			}
		}
		return result
	}
	mean := 0.0
	for _, id := range ids {
		mean += values[id] / scale
	}
	mean /= float64(len(ids))
	variance := 0.0
	for _, id := range ids {
		delta := values[id]/scale - mean
		variance += float64(delta * delta)
	}
	variance /= float64(len(ids))
	deviation := math.Sqrt(variance)
	flat := deviation <= zeroVarianceTolerance
	for _, id := range ids {
		if flat {
			result[id] = 0
			continue
		}
		result[id] = (values[id]/scale - mean) / deviation
	}
	return result
}

// zeroVarianceTolerance 是零方差的相对容差：标准差不超过样本量级的 1e-12 视为浮点误差。
const zeroVarianceTolerance = 1e-12
