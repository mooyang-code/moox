package pool

import (
	"math"
	"math/big"
	"sort"
	"strconv"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 资金分配（设计 3.5，每期计算顺序的第 3 步）：fixed、rotation、inv_vol 本期的比例只用到上一期末为止的成员净值序列，
// 分配方式给出基础比例 → 乘择时系数 → 按步长限制相对上期比例的变化。模拟爆仓的成员比例一律为 0，不受步长限制。
// drift 的分配系数按本根的估值漂移，见 drift.go。

// allocation 是一期的分配结果，各映射的键都是成员 id。
type allocation struct {
	// base 是分配方式给出的比例；timing 是择时系数，没有择时时为空；before 是乘择时之后、步长之前的比例；ratio 是步长之后的最终比例。
	// drift 下 base 是目标比例，before、drifted、ratio 是漂移前、漂移后、写入状态的分配系数；drifted 只有 drift 才有。
	base, timing, before, drifted, ratio map[string]quant.Decimal
	// rank 是轮动的综合名次分，只有 rotation 且历史足够、参与排名的成员才有。
	rank map[string]float64
	// volatility 是 inv_vol 统计窗口内的滚动简单收益率样本标准差，只有 inv_vol 且历史足够、未爆仓的成员才有。
	volatility map[string]float64
}

func newAllocation() allocation {
	return allocation{
		base:       map[string]quant.Decimal{},
		before:     map[string]quant.Decimal{},
		ratio:      map[string]quant.Decimal{},
		rank:       map[string]float64{},
		volatility: map[string]float64{},
	}
}

// allocate 用上一期末为止的净值序列 series、上期比例 previous（没有时为 nil）与模拟爆仓标记算出本期的比例。members 是成员顺序。
func allocate(spec dsl.StrategyPool, members []string, series map[string][]float64, bankrupt map[string]bool, previous map[string]quant.Decimal) allocation {
	out := newAllocation()
	switch spec.Allocation.Method {
	case dsl.AllocationRotation:
		out.base, out.rank = rotate(spec.Allocation.Rotation, members, series, bankrupt)
	case dsl.AllocationInvVol:
		out.base, out.volatility = invVol(spec.Allocation.InvVol, members, series, bankrupt)
	default:
		for _, id := range members {
			out.base[id] = spec.Allocation.Ratios[id]
		}
	}
	if spec.Timing != nil {
		out.timing = map[string]quant.Decimal{}
		for _, id := range members {
			out.timing[id] = timingCoefficient(series[id], spec.Timing.Window)
		}
	}
	for _, id := range members {
		ratio := out.base[id]
		if out.timing != nil {
			ratio = ratio.Mul(out.timing[id])
		}
		if bankrupt[id] {
			ratio = quant.Zero()
		}
		out.before[id] = ratio
		out.ratio[id] = ratio
		if spec.HasStep && previous != nil && !bankrupt[id] {
			out.ratio[id] = clamp(ratio, previous[id], spec.Step)
		}
	}
	return out
}

// clamp 把比例限制在上期比例 ± step 以内（不为负）。
func clamp(ratio, previous, step quant.Decimal) quant.Decimal {
	upper := previous.Add(step)
	lower := previous.Sub(step)
	if lower.IsNegative() {
		lower = quant.Zero()
	}
	switch {
	case ratio.Cmp(upper) > 0:
		return upper
	case ratio.Cmp(lower) < 0:
		return lower
	}
	return ratio
}

// timingCoefficient 是择时系数：净值（序列最后一个值，即上一期末）严格高于 window 期均线取 1，否则取 0；
// 序列不足 window 期时无从判断，取 1（预热会把序列读满，只在预热起点附近出现）。
func timingCoefficient(series []float64, window int) quant.Decimal {
	if len(series) < window {
		return quant.One()
	}
	last := series[len(series)-1]
	if last > mean(series[len(series)-window:]) {
		return quant.One()
	}
	return quant.Zero()
}

func mean(values []float64) float64 {
	sum := 0.0
	for _, value := range values {
		sum += value
	}
	return sum / float64(len(values))
}

// rotate 按轮动因子给成员排名：每个因子在未爆仓的成员之间排名（名次从 1 起，并列取平均名次），各因子名次按因子权重加权求和得到综合名次分，
// 综合名次分最小的前 top 名（与第 top 名并列的一并入选）平分 1。爆仓的成员不参与排名，比例为 0；
// 任一入围成员的序列不够长、算不出某个因子时，这一期不排名，未爆仓的成员均分。
func rotate(rotation *dsl.PoolRotation, members []string, series map[string][]float64, bankrupt map[string]bool) (map[string]quant.Decimal, map[string]float64) {
	ratios := make(map[string]quant.Decimal, len(members))
	var eligible []string
	for _, id := range members {
		ratios[id] = quant.Zero()
		if !bankrupt[id] {
			eligible = append(eligible, id)
		}
	}
	if len(eligible) == 0 {
		return ratios, nil
	}
	scores := make(map[string]float64, len(eligible))
	ranked := true
	for _, factor := range rotation.Factors {
		values := make(map[string]float64, len(eligible))
		for _, id := range eligible {
			value, ok := factorValue(factor, series[id])
			if !ok {
				ranked = false
				break
			}
			values[id] = value
		}
		if !ranked {
			break
		}
		weight, _ := strconv.ParseFloat(factor.Weight.String(), 64)
		for id, rank := range factorRanks(values, factor.EffectiveOrder() == dsl.OrderDesc) {
			scores[id] += float64(weight * rank)
		}
	}
	if !ranked {
		share := quant.One().Div(quant.Must(strconv.Itoa(len(eligible))))
		for _, id := range eligible {
			ratios[id] = share
		}
		return ratios, nil
	}
	ordered := append([]string(nil), eligible...)
	sort.SliceStable(ordered, func(i, j int) bool { return scores[ordered[i]] < scores[ordered[j]] })
	cut := scores[ordered[min(rotation.Top, len(ordered))-1]]
	var chosen []string
	for _, id := range ordered {
		if scores[id] <= cut+tieTolerance {
			chosen = append(chosen, id)
		}
	}
	share := quant.One().Div(quant.Must(strconv.Itoa(len(chosen))))
	for _, id := range chosen {
		ratios[id] = share
	}
	return ratios, scores
}

// tieTolerance 是综合名次分并列的判定容差（名次与权重的浮点和）。
const tieTolerance = 1e-9

// factorValue 算一个轮动因子在净值序列上的值；序列不够长或值无效（净值不为正）时返回 false。
//   - return(w)：最后一个净值 ÷ w 期之前的净值 − 1，需要 w+1 个值；
//   - ma_ratio(w)：最后一个净值 ÷ 最近 w 个净值的均值 − 1，需要 w 个值；
//   - drawdown(w)：最近 w+1 个净值上的最大回撤（峰值回落的比例，非负），需要 w+1 个值。
func factorValue(factor dsl.RotationFactor, series []float64) (float64, bool) {
	n, w := len(series), factor.Window
	var value float64
	switch factor.Name {
	case dsl.FactorReturn:
		if n < w+1 || series[n-1-w] <= 0 {
			return 0, false
		}
		value = series[n-1]/series[n-1-w] - 1
	case dsl.FactorMARatio:
		if n < w {
			return 0, false
		}
		average := mean(series[n-w:])
		if average <= 0 {
			return 0, false
		}
		value = series[n-1]/average - 1
	case dsl.FactorDrawdown:
		if n < w+1 {
			return 0, false
		}
		peak := 0.0
		for _, equity := range series[n-1-w:] {
			if equity <= 0 {
				return 0, false
			}
			peak = math.Max(peak, equity)
			value = math.Max(value, (peak-equity)/peak)
		}
	default:
		return 0, false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

// invVol 按成员净值滚动简单收益率样本标准差的倒数（逆波动率风险平价）分配资金：
//   - 仅使用截至上一期末的净值序列，爆仓成员比例恒为 0；
//   - 任一未爆仓成员净值序列长度 < window + 1（或含非正/非有限净值）时回退至未爆仓成员等权分摊 total（若配 cap 则受 cap 封顶）；
//   - 未爆仓成员有效波动率取 max(σ_i, vol_floor) 并规范化到 12 位有效数字转精确有理数，按 1/σ̃_i 归一化到 total 后迭代截断 cap。
func invVol(spec *dsl.PoolInvVol, members []string, series map[string][]float64, bankrupt map[string]bool) (map[string]quant.Decimal, map[string]float64) {
	ratios := make(map[string]quant.Decimal, len(members))
	var eligible []string
	for _, id := range members {
		ratios[id] = quant.Zero()
		if !bankrupt[id] {
			eligible = append(eligible, id)
		}
	}
	if len(eligible) == 0 {
		return ratios, nil
	}
	vols := make(map[string]float64, len(eligible))
	ready := true
	for _, id := range eligible {
		sigma, ok := rollingReturnStd(series[id], spec.Window)
		if !ok {
			ready = false
			break
		}
		vols[id] = sigma
	}
	if !ready {
		assignEqualCapped(ratios, eligible, spec.Total, spec.HasCap, spec.Cap)
		return ratios, nil
	}

	floorFloat, _ := strconv.ParseFloat(spec.VolFloor.String(), 64)
	floorRat := spec.VolFloor.Rat()
	raw := make(map[string]*big.Rat, len(eligible))
	for _, id := range eligible {
		effVol := effectiveVolRat(vols[id], floorFloat, floorRat)
		raw[id] = new(big.Rat).Inv(effVol)
	}
	var capRat *big.Rat
	if spec.HasCap {
		capRat = spec.Cap.Rat()
	}
	allocated := allocateProportionalRat(eligible, spec.Total.Rat(), capRat, raw)
	for _, id := range eligible {
		ratios[id] = allocated[id]
	}
	return ratios, vols
}

// assignEqualCapped 将 total 等权分给所有 eligible 成员；若写了 cap，每个成员不超过 cap（全员封顶时剩余留现金）。
func assignEqualCapped(ratios map[string]quant.Decimal, eligible []string, total quant.Decimal, hasCap bool, cap quant.Decimal) {
	shareRat := new(big.Rat).Quo(total.Rat(), new(big.Rat).SetInt64(int64(len(eligible))))
	if hasCap {
		if capRat := cap.Rat(); shareRat.Cmp(capRat) > 0 {
			shareRat = capRat
		}
	}
	share := quant.FromRat(shareRat)
	for _, id := range eligible {
		ratios[id] = share
	}
}

// rollingReturnStd 计算净值序列末 window 期简单收益率的无偏样本标准差（ddof=1，需至少 window+1 个正且有限的净值）。
func rollingReturnStd(series []float64, window int) (float64, bool) {
	if window < 2 || len(series) < window+1 {
		return 0, false
	}
	tail := series[len(series)-1-window:]
	if tail[0] <= 0 || math.IsNaN(tail[0]) || math.IsInf(tail[0], 0) {
		return 0, false
	}
	rets := make([]float64, window)
	sum := 0.0
	allEqual := true
	for i := 0; i < window; i++ {
		next := tail[i+1]
		if next <= 0 || math.IsNaN(next) || math.IsInf(next, 0) {
			return 0, false
		}
		r := next/tail[i] - 1
		if math.IsNaN(r) || math.IsInf(r, 0) {
			return 0, false
		}
		rets[i] = r
		sum += r
		if i > 0 && r != rets[0] {
			allEqual = false
		}
	}
	if allEqual {
		return 0, true
	}
	avg := sum / float64(window)
	ss := 0.0
	for _, r := range rets {
		d := r - avg
		// 显式阻断 FMA 融合乘加，减小 arm64 与 amd64 之间的末位舍入差异。
		ss += float64(d * d)
	}
	sigma := math.Sqrt(ss / float64(window-1))
	if math.IsNaN(sigma) || math.IsInf(sigma, 0) || sigma < 0 {
		return 0, false
	}
	return sigma, true
}

// effectiveVolRat 返回 max(sigma, vol_floor) 的精确有理数（规范化至 12 位有效数字以减小跨架构浮点差异；触及下限时直接用精确 volFloor 有理数）。
func effectiveVolRat(sigma, floorFloat float64, floorRat *big.Rat) *big.Rat {
	if sigma <= floorFloat {
		return new(big.Rat).Set(floorRat)
	}
	norm := strconv.FormatFloat(sigma, 'g', 12, 64)
	r, ok := new(big.Rat).SetString(norm)
	if !ok || r.Cmp(floorRat) < 0 {
		return new(big.Rat).Set(floorRat)
	}
	return r
}

// allocateProportionalRat 按原始正有理数 raw[id] 的比例分配预算 totalRat，并在 capRat != nil 时采用
// “剩余预算 × 原始权重 ÷ 剩余原始权重之和”逐轮封顶：严格保证每项 ≤ capRat、总和 ≤ totalRat，超出全部成员上限的留现金，
// 且分母位数不随轮次膨胀。
func allocateProportionalRat(ordered []string, totalRat, capRat *big.Rat, raw map[string]*big.Rat) map[string]quant.Decimal {
	out := make(map[string]quant.Decimal, len(ordered))
	if len(ordered) == 0 || totalRat.Sign() <= 0 {
		return out
	}
	final := make(map[string]*big.Rat, len(ordered))
	uncapped := append([]string(nil), ordered...)
	if capRat == nil {
		sum := new(big.Rat)
		for _, id := range uncapped {
			sum.Add(sum, raw[id])
		}
		if sum.Sign() > 0 {
			for _, id := range uncapped {
				w := new(big.Rat).Mul(totalRat, raw[id])
				w.Quo(w, sum)
				final[id] = w
			}
		}
	} else {
		remBudget := new(big.Rat).Set(totalRat)
		for len(uncapped) > 0 && remBudget.Sign() > 0 {
			remSum := new(big.Rat)
			for _, id := range uncapped {
				remSum.Add(remSum, raw[id])
			}
			if remSum.Sign() <= 0 {
				break
			}
			next := make([]string, 0, len(uncapped))
			capCount := int64(0)
			for _, id := range uncapped {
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
				for _, id := range uncapped {
					w := new(big.Rat).Mul(remBudget, raw[id])
					w.Quo(w, remSum)
					final[id] = w
				}
				break
			}
			remBudget.Sub(remBudget, new(big.Rat).Mul(capRat, new(big.Rat).SetInt64(capCount)))
			uncapped = next
		}
	}
	for _, id := range ordered {
		if w, ok := final[id]; ok {
			out[id] = quant.FromRat(w)
		} else {
			out[id] = quant.Zero()
		}
	}
	return out
}

// factorRanks 给成员按因子值排名：名次从 1 起，descending 为真时值大的靠前；并列取平均名次。
func factorRanks(values map[string]float64, descending bool) map[string]float64 {
	ids := make([]string, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if values[ids[i]] != values[ids[j]] {
			if descending {
				return values[ids[i]] > values[ids[j]]
			}
			return values[ids[i]] < values[ids[j]]
		}
		return ids[i] < ids[j]
	})
	ranks := make(map[string]float64, len(ids))
	for start := 0; start < len(ids); {
		end := start + 1
		for end < len(ids) && values[ids[end]] == values[ids[start]] {
			end++
		}
		average := float64(start+1+end) / 2 // 名次 start+1 … end 的平均
		for _, id := range ids[start:end] {
			ranks[id] = average
		}
		start = end
	}
	return ranks
}
