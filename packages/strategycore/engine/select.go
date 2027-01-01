package engine

import (
	"fmt"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// select 的明细原因：group_full 是所属组名额已满而跳过，group_none 是分组列为 NaN、不属于任何组，select.then 是第一段选中、
// 二次排序没取到。
const (
	reasonGroupFull = "group_full"
	reasonGroupNone = "group_none"
	reasonThen      = "select.then"
)

// capShortNote 在 top/bottom 写比例、配了 cap、且 cap × 选中数小于 total 时返回摘要说明：保存时个数未知、没做这项检查，
// 运行时分不完的预算按 cap 语义留现金。个数为 0 与其余情况返回空串。
func capShortNote(rule *dsl.CompiledRule, count int) string {
	sel, weight := rule.Rule.Select, rule.Rule.Weight
	if !sel.IsRatio() || !weight.HasCap || count <= 0 {
		return ""
	}
	if weight.Cap.Mul(quant.FromInt64(int64(count))).Cmp(weight.Total) >= 0 {
		return ""
	}
	note := fmt.Sprintf("规则 %s 的 select 按比例换算出 %d 个，weight.cap %s × %d 小于 weight.total %s：分不完的预算留作现金", rule.Rule.ID, count, weight.Cap.String(), count, weight.Total.String())
	if weight.Method == dsl.WeightMethodSignal {
		note += "（若与对向规则配对做市场中性，组合净敞口将偏离 0）"
	}
	return note
}

// columnCapShortNote 在 weight.method=column 且配了 cap 时，剔除非正值后有效正值个数 posCount > 0 且 cap × posCount < total 时返回摘要说明。
func columnCapShortNote(rule *dsl.CompiledRule, posCount int) string {
	weight := rule.Rule.Weight
	if weight.Method != dsl.WeightMethodColumn || !weight.HasCap || posCount <= 0 {
		return ""
	}
	if weight.Cap.Mul(quant.FromInt64(int64(posCount))).Cmp(weight.Total) >= 0 {
		return ""
	}
	return fmt.Sprintf("规则 %s 的权重列 %s 仅有 %d 个正值标的，weight.cap %s × %d 小于 weight.total %s：分不完的预算留作现金", rule.Rule.ID, weight.Column, posCount, weight.Cap.String(), posCount, weight.Total.String())
}

// signalCapShortNote 在 weight.method=signal 且配了 cap 时，剔除非正信号后有效正信号个数 posCount > 0 且 cap × posCount < total 时返回摘要说明。
func signalCapShortNote(rule *dsl.CompiledRule, posCount int) string {
	weight := rule.Rule.Weight
	if weight.Method != dsl.WeightMethodSignal || !weight.HasCap || posCount <= 0 {
		return ""
	}
	if weight.Cap.Mul(quant.FromInt64(int64(posCount))).Cmp(weight.Total) >= 0 {
		return ""
	}
	return fmt.Sprintf("规则 %s 仅有 %d 个正信号标的，weight.cap %s × %d 小于 weight.total %s：分不完的预算留作现金（若与对向规则配对做市场中性，组合净敞口将偏离 0）", rule.Rule.ID, posCount, weight.Cap.String(), posCount, weight.Total.String())
}
