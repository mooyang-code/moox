package perfmetrics

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"
)

const (
	// DefaultEvalSegments 是等长分段稳定性评估的默认分段数。
	DefaultEvalSegments = 4
	// MinEvalSegments 是等长分段稳定性评估允许的最小分段数。
	MinEvalSegments = 2
	// MaxEvalSegments 是等长分段稳定性评估允许的最大分段数。
	MaxEvalSegments = 12
	// DefaultMinSegmentObs 是单段计算年化收益与夏普所需的默认最少观测点数。
	DefaultMinSegmentObs = 30

	// DefaultCSCVSlices 是组合对称交叉验证（CSCV）的默认偶数切片数。
	DefaultCSCVSlices = 8
	// MinCSCVSlices 是 CSCV 允许的最小偶数切片数。
	MinCSCVSlices = 2
	// MaxCSCVSlices 是 CSCV 允许的最大偶数切片数。
	MaxCSCVSlices = 16
)

// TimedReturn 是带时间戳的单期简单收益率样本。
type TimedReturn struct {
	Time   time.Time `json:"time"`
	Return float64   `json:"return"`
}

// SegmentEvalOptions 控制等长分段稳定性评估参数。
type SegmentEvalOptions struct {
	// Segments 为分段数；为 0 时取 DefaultEvalSegments（4），显式传入时须在 [2, 12] 内。
	Segments int `json:"segments,omitempty"`
	// PeriodsPerYear 为年化周期数（如加密日频 365、A 股 244、美股 252），必须为正有限数。
	PeriodsPerYear float64 `json:"periods_per_year"`
	// MinSegmentObs 为单段产出有效年化与夏普统计所需的最少观测点数；为 0 时取 DefaultMinSegmentObs（30）。
	MinSegmentObs int `json:"min_segment_obs,omitempty"`
}

// SegmentMetrics 描述单个等长时间分段内的绩效明细。
type SegmentMetrics struct {
	Index            int       `json:"index"`
	Start            time.Time `json:"start"`
	End              time.Time `json:"end"`
	Observations     int       `json:"observations"`
	TotalReturn      float64   `json:"total_return"`
	AnnualizedReturn *float64  `json:"annualized_return,omitempty"`
	MaxDrawdown      float64   `json:"max_drawdown"`
	SharpeRatio      *float64  `json:"sharpe_ratio,omitempty"`
	Bankrupt         bool      `json:"bankrupt"`
	Valid            bool      `json:"valid"`
}

// SegmentEvalSummary 汇总固定策略在多个等长时间分段上的稳健性指标。
//
// PositiveReturnRatio 与 PositiveSharpeRatio 均以总分段数为分母，防止爆仓段或零波动空仓段因被剔除而虚增通过比例；
// ValidSegments 统计满足最少观测数、未爆仓且夏普有效（标准差大于 ZeroStdEps）的分段数。
type SegmentEvalSummary struct {
	Segments            []SegmentMetrics `json:"segments"`
	TotalObservations   int              `json:"total_observations"`
	ValidSegments       int              `json:"valid_segments"`
	PositiveReturnRatio float64          `json:"positive_return_ratio"`
	PositiveSharpeRatio float64          `json:"positive_sharpe_ratio"`
	// MedianSharpe 仅基于有效分段（Valid == true）计算中位数夏普，不包含爆仓段与零波动段；
	// 若策略在后段爆仓而前段为正，该值仍可能为正，门控调用方必须先检查 AnyBankrupt 与 ValidSegments。
	MedianSharpe *float64 `json:"median_sharpe,omitempty"`
	// WorstSharpe 仅基于有效分段（Valid == true）取最差夏普，不包含爆仓段与零波动段；
	// 门控调用方必须先检查 AnyBankrupt 与 ValidSegments，避免被前段正夏普掩盖后段爆仓。
	WorstSharpe      *float64 `json:"worst_sharpe,omitempty"`
	WorstMaxDrawdown float64  `json:"worst_max_drawdown"`
	AnyBankrupt      bool     `json:"any_bankrupt"`
}

// EvaluateSegments 将带时间戳的单期收益率序列按时间排序校验后切分为等长（余数均匀分配到前段）连续分段，
// 底层直接复用 ComputePeriodStats 计算各段收益、最大回撤、夏普与爆仓状态，汇总稳健性摘要。
// 不会修改调用方传入的 series 切片。
func EvaluateSegments(series []TimedReturn, opts SegmentEvalOptions) (SegmentEvalSummary, error) {
	segments := opts.Segments
	if segments == 0 {
		segments = DefaultEvalSegments
	}
	if segments < MinEvalSegments || segments > MaxEvalSegments {
		return SegmentEvalSummary{}, fmt.Errorf("分段数 %d 非法，必须在 [%d, %d] 区间内", segments, MinEvalSegments, MaxEvalSegments)
	}
	if !isPositiveFinite(opts.PeriodsPerYear) {
		return SegmentEvalSummary{}, fmt.Errorf("年化周期数 periods_per_year 必须为正有限数，收到 %v", opts.PeriodsPerYear)
	}
	minObs := opts.MinSegmentObs
	if minObs == 0 {
		minObs = DefaultMinSegmentObs
	}
	if minObs < 0 {
		return SegmentEvalSummary{}, fmt.Errorf("单段最少观测数 min_segment_obs 不能为负，收到 %d", opts.MinSegmentObs)
	}
	if len(series) == 0 {
		return SegmentEvalSummary{}, errors.New("收益率序列不能为空")
	}
	if len(series) < segments {
		return SegmentEvalSummary{}, fmt.Errorf("收益样本数 %d 少于分段数 %d，无法分段", len(series), segments)
	}

	sorted := make([]TimedReturn, len(series))
	for i, item := range series {
		if item.Time.IsZero() {
			return SegmentEvalSummary{}, fmt.Errorf("第 %d 条收益样本缺少有效时间戳", i)
		}
		if !isFinite(item.Return) {
			return SegmentEvalSummary{}, fmt.Errorf("第 %d 条收益样本含非有限收益率 %v", i, item.Return)
		}
		sorted[i] = item
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Time.Before(sorted[j].Time)
	})
	for i := 1; i < len(sorted); i++ {
		if sorted[i].Time.Equal(sorted[i-1].Time) {
			return SegmentEvalSummary{}, fmt.Errorf("收益率序列存在重复时间戳 %s", sorted[i].Time.UTC().Format(time.RFC3339Nano))
		}
	}

	totalObs := len(sorted)
	baseLen := totalObs / segments
	rem := totalObs % segments

	summary := SegmentEvalSummary{
		Segments:          make([]SegmentMetrics, segments),
		TotalObservations: totalObs,
	}

	validSharpes := make([]float64, 0, segments)
	posRetCount := 0
	posSharpeCount := 0
	bankrupt := false
	offset := 0

	for segIdx := 0; segIdx < segments; segIdx++ {
		segLen := baseLen
		if segIdx < rem {
			segLen++
		}
		chunk := sorted[offset : offset+segLen]
		offset += segLen

		alreadyBankrupt := bankrupt
		startEquity := 1.0
		if alreadyBankrupt {
			startEquity = 0
		}

		// 将收益率序列还原为段内相对净值样本喂入 ComputePeriodStats，复用爆仓归零冻结、最大回撤与 ZeroStdEps 语义。
		samples := make([]PeriodSample, len(chunk))
		eq := startEquity
		for i, item := range chunk {
			if bankrupt {
				samples[i] = PeriodSample{
					BarEnd:      item.Time,
					OK:          true,
					EquityAfter: 0,
					Bankrupt:    true,
				}
				continue
			}
			if item.Return <= -1.0 {
				eq = 0
				bankrupt = true
				samples[i] = PeriodSample{
					BarEnd:      item.Time,
					OK:          true,
					EquityAfter: 0,
					Bankrupt:    true,
				}
				continue
			}
			nextEq := eq * (1.0 + item.Return)
			if nextEq <= 0 {
				eq = 0
				bankrupt = true
				samples[i] = PeriodSample{
					BarEnd:      item.Time,
					OK:          true,
					EquityAfter: 0,
					Bankrupt:    true,
				}
				continue
			}
			eq = nextEq
			samples[i] = PeriodSample{
				BarEnd:      item.Time,
				OK:          true,
				EquityAfter: eq,
			}
		}

		period := ComputePeriodStats(startEquity, samples, opts.PeriodsPerYear, minObs, 0, alreadyBankrupt)
		if period.Bankrupt {
			bankrupt = true
		}

		valid := period.Bars >= minObs && !period.Bankrupt && period.SharpeRatio != nil
		seg := SegmentMetrics{
			Index:            segIdx,
			Start:            period.FirstBarEnd,
			End:              period.LastBarEnd,
			Observations:     period.Bars,
			TotalReturn:      period.TotalReturn,
			AnnualizedReturn: period.AnnualizedReturn,
			MaxDrawdown:      period.MaxDrawdown,
			SharpeRatio:      period.SharpeRatio,
			Bankrupt:         period.Bankrupt,
			Valid:            valid,
		}
		summary.Segments[segIdx] = seg

		if seg.Bankrupt {
			summary.AnyBankrupt = true
		}
		if seg.MaxDrawdown > summary.WorstMaxDrawdown {
			summary.WorstMaxDrawdown = seg.MaxDrawdown
		}
		if seg.TotalReturn > ReturnFlatEps {
			posRetCount++
		}
		if valid {
			summary.ValidSegments++
			sr := *seg.SharpeRatio
			validSharpes = append(validSharpes, sr)
			if sr > 0 {
				posSharpeCount++
			}
		}
	}

	denom := float64(segments)
	summary.PositiveReturnRatio = float64(posRetCount) / denom
	summary.PositiveSharpeRatio = float64(posSharpeCount) / denom

	if len(validSharpes) > 0 {
		summary.MedianSharpe = Percentile(validSharpes, 0.5)
		worst := validSharpes[0]
		for _, sr := range validSharpes[1:] {
			if sr < worst {
				worst = sr
			}
		}
		summary.WorstSharpe = FinitePtr(worst)
	}

	return summary, nil
}

// ComputeCSCVOverfitProb 基于对齐后的日收益矩阵 trialDailyReturns（[trialIdx][dayIdx]）执行
// Bailey et al. (2015) 组合对称交叉验证（CSCV），返回回测过拟合概率 PBO ∈ [0, 1]。
//
// 口径说明：
//   - slices 必须为 [2, 16] 区间内的偶数（传 0 时默认使用 DefaultCSCVSlices = 8）；
//   - 要求所有试验曲线等长且全为有限值，剔除有效区段内零方差（标准差 <= ZeroStdEps）退化曲线后至少需保留 2 条有效试验；
//   - 将时间轴尾部对齐切分为 slices 个等长连续子块，预计算各块自身均值 μ_b 与块内中心化平方和 M_{2,b}，
//     在枚举全部 C(slices, slices/2) 种对称样本内/样本外划分时采用 Chan 无减法并块方差公式
//     M_2 = Σ M_{2,b} + L · Σ (μ_b - μ̄)^2，彻底避免单块极端值引发跨块方差灾难性抵消；
//   - 半样本内出现零方差退化（std <= ZeroStdEps）时，在 IS 与 OOS 按均值符号对称处理：
//     mean > ReturnFlatEps 记为 +Inf，mean < -ReturnFlatEps 记为 -Inf，|mean| <= ReturnFlatEps 记为 0；
//     若某划分中全部试验在 IS 上均为全零空仓，则视为退化划分跳过；
//   - 每次划分对 OOS 夏普单次 O(N log N) 排序求平均名次（差值 <= ZeroStdEps 视为并列），
//     IS 并列胜出者按等权平均 OOS 过拟合指示；
//   - 按 Bailey et al. (2015) 规范定义过拟合为样本外相对中位数排名 ω = rank / (N+1) <= 0.5（等价于 logit <= 0，
//     含精确中位数 ω == 0.5 边界，因此全部试验严格等价/等比例缩放并列时 ω == 0.5 对应 PBO = 1.0）。
func ComputeCSCVOverfitProb(trialDailyReturns [][]float64, slicesCount int) (float64, error) {
	if slicesCount == 0 {
		slicesCount = DefaultCSCVSlices
	}
	if slicesCount < MinCSCVSlices || slicesCount > MaxCSCVSlices || slicesCount%2 != 0 {
		return 0, fmt.Errorf("CSCV 切片数 %d 非法，必须为 [%d, %d] 区间内的偶数（或 0 使用默认值 %d）", slicesCount, MinCSCVSlices, MaxCSCVSlices, DefaultCSCVSlices)
	}
	if len(trialDailyReturns) < 2 {
		return 0, fmt.Errorf("CSCV 至少需要 2 条试验日收益曲线，当前仅有 %d 条", len(trialDailyReturns))
	}

	tLen := len(trialDailyReturns[0])
	if tLen == 0 {
		return 0, errors.New("CSCV 日收益矩阵不能为空")
	}
	for i, row := range trialDailyReturns {
		if len(row) != tLen {
			return 0, fmt.Errorf("CSCV 日收益矩阵第 %d 条曲线长度 %d 与第 0 条 %d 不一致", i, len(row), tLen)
		}
		for t, v := range row {
			if !isFinite(v) {
				return 0, fmt.Errorf("CSCV 日收益矩阵 [%d][%d] 含非有限值 %v", i, t, v)
			}
		}
	}

	blockLen := tLen / slicesCount
	halfS := slicesCount / 2
	halfDays := blockLen * halfS
	if blockLen < 1 || halfDays < 2 {
		return 0, fmt.Errorf("样本天数 %d 不足以切分为 %d 个有效 CSCV 切片（半样本至少需要 2 天）", tLen, slicesCount)
	}

	usedT := blockLen * slicesCount
	offset := tLen - usedT

	// 剔除有效切分区段内零方差（如空仓/无交易）退化曲线，避免扭曲样本外排名分布。
	filtered := make([][]float64, 0, len(trialDailyReturns))
	usedTF := float64(usedT)
	usedDenom := float64(usedT - 1)
	for _, row := range trialDailyReturns {
		mean := 0.0
		for t := offset; t < tLen; t++ {
			mean += row[t]
		}
		mean /= usedTF

		ss := 0.0
		for t := offset; t < tLen; t++ {
			d := row[t] - mean
			ss += float64(d * d)
		}
		std := math.Sqrt(ss / usedDenom)
		if !isPositiveFinite(std) || std <= ZeroStdEps {
			continue
		}
		filtered = append(filtered, row)
	}

	nTrials := len(filtered)
	if nTrials < 2 {
		return 0, fmt.Errorf("剔除零方差退化曲线后仅剩 %d 条有效试验曲线（至少需要 2 条），无法计算 PBO", nTrials)
	}

	// 按子块预计算块均值 μ_b 与块内中心化平方和 M_{2,b}，配合 Chan 无减法公式实现高精度 O(slices) 并块。
	blockLenF := float64(blockLen)
	blockMean := make([][]float64, nTrials)
	blockM2 := make([][]float64, nTrials)
	for i := 0; i < nTrials; i++ {
		bm := make([]float64, slicesCount)
		bm2 := make([]float64, slicesCount)
		for b := 0; b < slicesCount; b++ {
			start := offset + b*blockLen
			mu := 0.0
			for t := start; t < start+blockLen; t++ {
				mu += filtered[i][t]
			}
			mu /= blockLenF

			m2 := 0.0
			for t := start; t < start+blockLen; t++ {
				d := filtered[i][t] - mu
				m2 += float64(d * d)
			}
			bm[b] = mu
			bm2[b] = m2
		}
		blockMean[i] = bm
		blockM2[i] = bm2
	}

	halfSF := float64(halfS)
	denomVar := float64(halfDays - 1)
	rankDenom := float64(nTrials + 1)

	isSharpe := make([]float64, nTrials)
	oosSharpe := make([]float64, nTrials)
	oosOrder := make([]int, nTrials)
	oosRank := make([]float64, nTrials)
	tiedWinners := make([]int, 0, 8)
	inIS := make([]bool, slicesCount)

	validPartitions := 0
	overfitSum := 0.0

	var dfs func(start, depth int)
	dfs = func(start, depth int) {
		if depth == halfS {
			bestIS := math.Inf(-1)
			hasBestIS := false
			hasActiveIS := false

			for i := 0; i < nTrials; i++ {
				bm := blockMean[i]
				bm2 := blockM2[i]

				meanIS, withinIS := 0.0, 0.0
				meanOOS, withinOOS := 0.0, 0.0
				for b := 0; b < slicesCount; b++ {
					if inIS[b] {
						meanIS += bm[b]
						withinIS += bm2[b]
					} else {
						meanOOS += bm[b]
						withinOOS += bm2[b]
					}
				}
				meanIS /= halfSF
				meanOOS /= halfSF

				betweenIS, betweenOOS := 0.0, 0.0
				for b := 0; b < slicesCount; b++ {
					if inIS[b] {
						d := bm[b] - meanIS
						betweenIS += float64(d * d)
					} else {
						d := bm[b] - meanOOS
						betweenOOS += float64(d * d)
					}
				}
				m2IS := withinIS + float64(blockLenF*betweenIS)
				m2OOS := withinOOS + float64(blockLenF*betweenOOS)

				srIS, activeIS := cscvChanSharpe(meanIS, m2IS, denomVar)
				if activeIS {
					hasActiveIS = true
				}
				isSharpe[i] = srIS
				if !hasBestIS || srIS > bestIS {
					bestIS = srIS
					hasBestIS = true
				}

				srOOS, _ := cscvChanSharpe(meanOOS, m2OOS, denomVar)
				oosSharpe[i] = srOOS
			}
			if !hasActiveIS || !hasBestIS {
				return
			}
			validPartitions++

			// 单次 O(N log N) 排序计算全部试验的 OOS 平均名次，避免并列簇导致 O(N²) 退化。
			for i := 0; i < nTrials; i++ {
				oosOrder[i] = i
			}
			slices.SortFunc(oosOrder, func(a, b int) int {
				return cmp.Compare(oosSharpe[a], oosSharpe[b])
			})
			for gStart := 0; gStart < nTrials; {
				gEnd := gStart + 1
				baseVal := oosSharpe[oosOrder[gStart]]
				for gEnd < nTrials && cscvSharpeEqual(baseVal, oosSharpe[oosOrder[gEnd]]) {
					gEnd++
				}
				avgRank := 0.5 * float64((gStart+1)+gEnd)
				for k := gStart; k < gEnd; k++ {
					oosRank[oosOrder[k]] = avgRank
				}
				gStart = gEnd
			}

			tiedWinners = tiedWinners[:0]
			for i := 0; i < nTrials; i++ {
				if cscvSharpeEqual(isSharpe[i], bestIS) {
					tiedWinners = append(tiedWinners, i)
				}
			}

			overfitFrac := 0.0
			for _, winIdx := range tiedWinners {
				omega := oosRank[winIdx] / rankDenom
				// logit = ln(omega / (1 - omega)) <= 0 当且仅当 omega <= 0.5。
				if omega <= 0.5 {
					overfitFrac += 1.0
				}
			}
			overfitSum += overfitFrac / float64(len(tiedWinners))
			return
		}
		limit := slicesCount - (halfS - depth)
		for b := start; b <= limit; b++ {
			inIS[b] = true
			dfs(b+1, depth+1)
			inIS[b] = false
		}
	}
	dfs(0, 0)

	if validPartitions == 0 {
		return 0, errors.New("所有 CSCV 划分均因零方差退化而无效，无法计算 PBO")
	}
	pbo := overfitSum / float64(validPartitions)
	if pbo < 0 {
		pbo = 0
	} else if pbo > 1 {
		pbo = 1
	}
	return pbo, nil
}

// cscvChanSharpe 由 Chan 并块合并后的半样本均值与中心化平方和计算单期非年化夏普。
// 当半样本波动率退化（<= ZeroStdEps）时，按均值符号对称返回 +Inf / -Inf / 0；
// 第二个返回值报告该半样本是否存在有效非零波动或非零收益（非全零空仓）。
func cscvChanSharpe(mean, m2, denomVar float64) (float64, bool) {
	if m2 > 0 {
		std := math.Sqrt(m2 / denomVar)
		if isPositiveFinite(std) && std > ZeroStdEps {
			if sr := mean / std; isFinite(sr) {
				return sr, true
			}
		}
	}
	switch {
	case mean > ReturnFlatEps:
		return math.Inf(1), true
	case mean < -ReturnFlatEps:
		return math.Inf(-1), true
	default:
		return 0.0, false
	}
}

func cscvSharpeEqual(a, b float64) bool {
	if a == b {
		return true
	}
	if math.IsInf(a, 0) || math.IsInf(b, 0) {
		return false
	}
	return math.Abs(a-b) <= ZeroStdEps
}
