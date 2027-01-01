package engine

import (
	"math"
	"math/big"
	"sort"
	"strconv"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// ---------- equal / rank 权重分配记忆化 ----------

const maxWeightMemoEntries = 4096

type weightMemoKey struct {
	method     uint8 // 0=equal, 1=rank
	n          int
	total      quant.Decimal
	hasCap     bool
	cap        quant.Decimal
	isRatioCap bool // true 表示批次份额模式：total=1，上限为 cap / total
}

type weightMemo struct {
	entries map[weightMemoKey][]quant.Decimal
}

func newWeightMemo() weightMemo {
	return weightMemo{entries: make(map[weightMemoKey][]quant.Decimal, 32)}
}

// sharesFor 返回按 (method, n, total, hasCap, cap, isRatioCap) 记忆化的权重切片（只读，调用方不得修改）。
func (m *weightMemo) sharesFor(n int, weight dsl.Weight, isRatioCap bool) []quant.Decimal {
	if n <= 0 {
		return nil
	}
	method := uint8(0)
	if weight.Method == dsl.WeightMethodRank {
		method = 1
	}
	key := weightMemoKey{
		method:     method,
		n:          n,
		total:      weight.Total,
		hasCap:     weight.HasCap,
		cap:        weight.Cap,
		isRatioCap: isRatioCap,
	}
	if m != nil && m.entries != nil {
		if cached, ok := m.entries[key]; ok {
			return cached
		}
	}
	baseTotal := weight.Total
	if isRatioCap {
		baseTotal = quant.One()
	}
	var res []quant.Decimal
	if method == 1 {
		parts := make([]int64, n)
		for i := range parts {
			parts[i] = int64(n - i)
		}
		res = quant.DivideProportionalSlice(baseTotal, parts, make([]quant.Decimal, n))
	} else {
		res = quant.DivideStableSlice(baseTotal, n, make([]quant.Decimal, n))
	}
	if weight.HasCap {
		if isRatioCap {
			res = quant.ApplyRatioCap(res, weight.Cap, weight.Total, res)
		} else {
			res = quant.ApplyCap(res, weight.Cap, res)
		}
	}
	if m != nil && m.entries != nil && len(m.entries) < maxWeightMemoEntries {
		m.entries[key] = res
	}
	return res
}

func baseShares(ordered []string, total quant.Decimal, method string) map[string]quant.Decimal {
	if method != dsl.WeightMethodRank {
		return quant.DivideStable(total, ordered)
	}
	// 名次线性配权：最优 N 份、最差 1 份。各份之和恰好等于 total（剩下的最小单位补给名次靠前的），不因逐份截断而少掉零头。
	n := len(ordered)
	parts := make([]int64, n)
	for i := range parts {
		parts[i] = int64(n - i)
	}
	return quant.DivideProportional(total, ordered, parts)
}

// applyCap 把超过 cap 的权重裁到 cap，超出部分按比例分给未达上限的标的（闭式栈上 256 位算术，超宽回退 *big.Rat）。
func applyCap(ordered []string, weights map[string]quant.Decimal, cap quant.Decimal) map[string]quant.Decimal {
	if len(ordered) == 0 {
		return weights
	}
	slice := make([]quant.Decimal, len(ordered))
	for i, id := range ordered {
		slice[i] = weights[id]
	}
	slice = quant.ApplyCap(slice, cap, slice)
	for i, id := range ordered {
		weights[id] = slice[i]
	}
	return weights
}

// columnValues 从本根行里读取 ordered 各标的的指定数值列（只收录有限值，含 <= 0，缺值或 NaN/Inf 不入 map）。
func columnValues(ordered []string, column string, rows map[string]Row) map[string]float64 {
	values := make(map[string]float64, len(ordered))
	for _, id := range ordered {
		if value, ok := rows[id].Values[column]; ok && !math.IsNaN(value) && !math.IsInf(value, 0) {
			values[id] = value
		}
	}
	return values
}

// allocateColumn 按指定列的正值比例分配规则预算；支持 cap 封顶重分配与精确有理数覆盖（ratOverrides，用于 hold 冻结标的均值占位）。
// 返回权重 map（仅含正值标的）、非正或无效值的标的列表（保持 ordered 顺序）与正值标的数。
func allocateColumn(ordered []string, weight dsl.Weight, values map[string]float64, ratOverrides map[string]*big.Rat) (map[string]quant.Decimal, []string, int) {
	if !weight.HasCap && len(ratOverrides) == 0 {
		if w, nonPos, posCount, ok := allocateColumnFastFloat(ordered, weight.Total, values); ok {
			return w, nonPos, posCount
		}
	}
	var capRat *big.Rat
	if weight.HasCap {
		capRat = weight.Cap.Rat()
	}
	return allocateColumnRat(ordered, weight.Total.Rat(), capRat, values, ratOverrides)
}

// allocateColumnFastFloat 在无 cap、无 ratOverrides 且正值二进制指数跨度 <= 60 时走栈上 256 位定宽整数快路径，
// 结果与 *big.Rat 数学等价。
func allocateColumnFastFloat(ordered []string, total quant.Decimal, values map[string]float64) (weights map[string]quant.Decimal, nonPositive []string, positiveCount int, ok bool) {
	if len(ordered) == 0 {
		return map[string]quant.Decimal{}, nil, 0, true
	}
	posIDs := make([]string, 0, len(ordered))
	posVals := make([]float64, 0, len(ordered))
	for _, id := range ordered {
		v, exists := values[id]
		if !exists || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			nonPositive = append(nonPositive, id)
			continue
		}
		posIDs = append(posIDs, id)
		posVals = append(posVals, v)
	}
	positiveCount = len(posIDs)
	if positiveCount == 0 {
		return map[string]quant.Decimal{}, nonPositive, 0, true
	}
	shares, fastOK := quant.DistributeFloat64Weights(total, posVals, nil)
	if !fastOK {
		return nil, nil, 0, false
	}
	weights = make(map[string]quant.Decimal, positiveCount)
	for i, id := range posIDs {
		weights[id] = shares[i]
	}
	return weights, nonPositive, positiveCount, true
}

// signalStrengthSigDigits 是 weight.method=signal 将有效信号强度规范化为有理数时保留的有效数字位数：
// 14 位可吸收绝大多数跨架构（arm64/amd64）浮点尾数舍入差异，同时把单数相对舍入误差压在 5e-14 以内
// （常规 total ≤ 4 时权重误差低于输出量化容差 1e-13，避免 1/2:1/6 等整格权重少一格，并保证与连续 float64 比例误差严格 < 1e-12）。
const signalStrengthSigDigits = 14

// signalStrengthRat 把严格大于 0 的有效信号强度规范化至 14 位有效数字再转为精确有理数。
func signalStrengthRat(u float64) (*big.Rat, bool) {
	if math.IsNaN(u) || math.IsInf(u, 0) || u <= 0 {
		return nil, false
	}
	norm := strconv.FormatFloat(u, 'g', signalStrengthSigDigits, 64)
	r, ok := new(big.Rat).SetString(norm)
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	return r, true
}

// allocateSignal 按规则 score 的方向化正信号强度比例分配规则预算：
//   - side=long 取 u_i = score_i，side=short 取 u_i = -score_i（绝不取绝对值）；
//   - 仅保留严格 u_i > 0 的标的构成有效集合 C+，u_i <= 0（或无效）的标的在配权前剔除并记入 nonPositive；
//   - 若 C+ 为空，返回空权重（预算留现金，绝不退化为等权）；
//   - 有效强度规范化至 14 位有效数字转精确有理数后，仅在 C+ 上执行比例配权与 cap 逐轮封顶重分配（杜绝把超额资金分给非正信号标的）；
//   - 空头规则的负号由外层 evaluateRank 统一施加。
func allocateSignal(ordered []string, weight dsl.Weight, scores map[string]float64, side string) (map[string]quant.Decimal, []string, int) {
	var capRat *big.Rat
	if weight.HasCap {
		capRat = weight.Cap.Rat()
	}
	return allocateSignalRat(ordered, weight.Total.Rat(), capRat, scores, side)
}

func allocateSignalRat(ordered []string, totalRat, capRat *big.Rat, scores map[string]float64, side string) (weights map[string]quant.Decimal, nonPositive []string, positiveCount int) {
	weights = make(map[string]quant.Decimal, len(ordered))
	if len(ordered) == 0 {
		return weights, nil, 0
	}
	raw := make(map[string]*big.Rat, len(ordered))
	uncapped := make([]string, 0, len(ordered))
	short := side == dsl.SideShort
	for _, id := range ordered {
		s, ok := scores[id]
		if !ok || math.IsNaN(s) || math.IsInf(s, 0) {
			nonPositive = append(nonPositive, id)
			continue
		}
		u := s
		if short {
			u = -s
		}
		r, ok := signalStrengthRat(u)
		if !ok {
			nonPositive = append(nonPositive, id)
			continue
		}
		raw[id] = r
		uncapped = append(uncapped, id)
	}
	positiveCount = len(uncapped)
	if positiveCount == 0 {
		return weights, nonPositive, 0
	}
	return distributeProportionalRat(ordered, uncapped, totalRat, capRat, raw), nonPositive, positiveCount
}

// allocateColumnRat 用“剩余预算 × 原始值 ÷ 剩余原始值之和”逐轮封顶：
// 每轮直接基于原始有理数 raw[id] 判断与重算，分母位数永不随迭代次数膨胀，且与精确迭代重分配数学等价，
// 严格满足每项 ≤ capRat 且总和 ≤ totalRat（分不完的留现金）。
func allocateColumnRat(ordered []string, totalRat, capRat *big.Rat, values map[string]float64, ratOverrides map[string]*big.Rat) (weights map[string]quant.Decimal, nonPositive []string, positiveCount int) {
	if capRat == nil && len(ratOverrides) == 0 && totalRat != nil && totalRat.Sign() > 0 && totalRat.Cmp(big.NewRat(1, 1)) == 0 {
		if w, nonPos, posCount, ok := allocateColumnFastFloat(ordered, quant.One(), values); ok {
			return w, nonPos, posCount
		}
	}
	weights = make(map[string]quant.Decimal, len(ordered))
	if len(ordered) == 0 {
		return weights, nil, 0
	}
	raw := make(map[string]*big.Rat, len(ordered))
	uncapped := make([]string, 0, len(ordered))
	for _, id := range ordered {
		if override := ratOverrides[id]; override != nil && override.Sign() > 0 {
			raw[id] = new(big.Rat).Set(override)
			uncapped = append(uncapped, id)
			continue
		}
		v, ok := values[id]
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			nonPositive = append(nonPositive, id)
			continue
		}
		r := new(big.Rat).SetFloat64(v)
		if r == nil || r.Sign() <= 0 {
			nonPositive = append(nonPositive, id)
			continue
		}
		raw[id] = r
		uncapped = append(uncapped, id)
	}
	positiveCount = len(uncapped)
	if positiveCount == 0 {
		return weights, nonPositive, 0
	}
	return distributeProportionalRat(ordered, uncapped, totalRat, capRat, raw), nonPositive, positiveCount
}

// distributeProportionalRat 仅在已过滤为严格正有理数的 uncapped 集合上执行精确比例分配与逐轮 cap 封顶重分配。
func distributeProportionalRat(ordered, uncapped []string, totalRat, capRat *big.Rat, raw map[string]*big.Rat) map[string]quant.Decimal {
	weights := make(map[string]quant.Decimal, len(uncapped))
	if len(uncapped) == 0 || totalRat.Sign() <= 0 {
		return weights
	}
	final := make(map[string]*big.Rat, len(uncapped))
	if capRat == nil {
		sum := new(big.Rat)
		for _, id := range uncapped {
			sum.Add(sum, raw[id])
		}
		for _, id := range uncapped {
			w := new(big.Rat).Mul(totalRat, raw[id])
			w.Quo(w, sum)
			final[id] = w
		}
	} else {
		remBudget := new(big.Rat).Set(totalRat)
		active := uncapped
		for len(active) > 0 && remBudget.Sign() > 0 {
			remSum := new(big.Rat)
			for _, id := range active {
				remSum.Add(remSum, raw[id])
			}
			if remSum.Sign() <= 0 {
				break
			}
			next := make([]string, 0, len(active))
			capCount := int64(0)
			for _, id := range active {
				lhs := new(big.Rat).Mul(remBudget, raw[id])
				rhs := new(big.Rat).Mul(capRat, remSum)
				if lhs.Cmp(rhs) > 0 {
					final[id] = new(big.Rat).Set(capRat)
					capCount++
				} else {
					next = append(next, id)
				}
			}
			if capCount == 0 {
				for _, id := range active {
					w := new(big.Rat).Mul(remBudget, raw[id])
					w.Quo(w, remSum)
					final[id] = w
				}
				break
			}
			remBudget.Sub(remBudget, new(big.Rat).Mul(capRat, new(big.Rat).SetInt64(capCount)))
			active = next
		}
	}
	for _, id := range ordered {
		if w, ok := final[id]; ok {
			weights[id] = quant.FromRat(w)
		}
	}
	return weights
}

// orderByRank 把标的按分数排序：top 取降序、bottom 取升序，同分按 instrument_id 升序。
func orderByRank(ids []string, scores map[string]float64, bottom bool) []string {
	ordered := append([]string(nil), ids...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := scores[ordered[i]], scores[ordered[j]]
		if a != b {
			if bottom {
				return a < b
			}
			return a > b
		}
		return ordered[i] < ordered[j]
	})
	return ordered
}

// selectWithBuffer 实现排名缓冲区：上期持有、仍在候选中且全样本名次（与解释明细一致，select.where 之前）
// 不超过 count+buffer 的标的保留，空位按 ordered 的顺序补足。quota 是 select.group 的名额（nil 表示不分组）：
// 保留的持仓按名次先占各组名额，补位时所属组已满的跳过；skipped 记下因分组没能入选的标的与原因。
func selectWithBuffer(ordered []string, rankOf map[string]int, count, buffer int, previouslyHeld []string, quota *groupQuota) (chosen []string, skipped map[string]string) {
	if count <= 0 || len(ordered) == 0 {
		return nil, nil
	}
	candidate := make(map[string]struct{}, len(ordered))
	for _, id := range ordered {
		candidate[id] = struct{}{}
	}
	kept := make([]string, 0, count)
	for _, id := range previouslyHeld {
		if _, ok := candidate[id]; !ok {
			continue
		}
		if rank, ok := rankOf[id]; ok && rank <= count+buffer {
			kept = append(kept, id)
		}
	}
	sort.Slice(kept, func(i, j int) bool { return rankOf[kept[i]] < rankOf[kept[j]] })
	selected := make(map[string]struct{}, count)
	accept := func(id string) {
		if reason := quota.admit(id); reason != "" {
			if skipped == nil {
				skipped = make(map[string]string)
			}
			skipped[id] = reason
			return
		}
		selected[id] = struct{}{}
	}
	for _, id := range kept {
		if len(selected) >= count {
			break
		}
		accept(id)
	}
	for _, id := range ordered {
		if len(selected) >= count {
			break
		}
		if _, ok := selected[id]; ok {
			continue
		}
		if _, ok := skipped[id]; ok {
			continue
		}
		accept(id)
	}
	result := make([]string, 0, len(selected))
	for _, id := range ordered {
		if _, ok := selected[id]; ok {
			result = append(result, id)
		}
	}
	return result, skipped
}
