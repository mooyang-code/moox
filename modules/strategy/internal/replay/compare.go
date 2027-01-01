package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

const (
	// MaxCompareReplays 是服务端单次 CompareReplays 最多允许对比的回放条数。
	MaxCompareReplays = 10
	// marginalApproxNote 是边际贡献预览的固定口径声明。
	marginalApproxNote = "基于对齐日收益固定比例近似合成（不含真实策略池的再平衡成本、杠杆与漂移约束），决定入池前请跑完整策略池回放验证"
)

// CompareEntry 是单条参与共同区间对齐对比的回放记录及其全部已落盘周期。
type CompareEntry struct {
	Replay store.Replay
	Bars   []store.ReplayBar
}

// CompareInput 是服务端 CompareReplays 的输入参数。
type CompareInput struct {
	Entries         []CompareEntry
	BenchmarkID     string
	BaseWeights     map[string]float64
	CandidateID     string
	CandidateWeight float64
}

// CompareSeriesResult 是单条回放在共同对齐区间上的重算绩效、超额指标与归零累计收益曲线。
type CompareSeriesResult struct {
	ReplayID               string
	TotalReturn            float64
	AnnualizedReturn       *float64
	AnnualizedVolatility   *float64
	DailySharpeRatio       *float64
	MaxDrawdown            float64
	CalmarRatio            *float64
	ExcessTotalReturn      *float64
	ExcessAnnualizedReturn *float64
	TrackingError          *float64
	InformationRatio       *float64
	CumulativeReturns      []float64
	BankruptInOverlap      bool
}

// CompareCorrelationRow 是相关系数矩阵的一行，与请求 replay_ids 顺序一一对应。
type CompareCorrelationRow struct {
	ReplayID string
	Values   []*float64
}

// CompareCorrelationMatrix 是全样本或组合下跌日的日收益皮尔逊相关系数矩阵。
type CompareCorrelationMatrix struct {
	Samples            int
	MinSamples         int
	InsufficientSample bool
	Rows               []CompareCorrelationRow
}

// ComparePortfolioStats 是边际贡献预览中单组组合（加入前或加入后）的日频近似绩效。
type ComparePortfolioStats struct {
	TotalReturn          float64
	AnnualizedReturn     *float64
	AnnualizedVolatility *float64
	DailySharpeRatio     *float64
	MaxDrawdown          float64
}

// CompareMarginalResult 是候选策略按固定比例加入原基准组合前后的近似边际贡献。
type CompareMarginalResult struct {
	NormalizedBaseWeights            map[string]float64
	CandidateID                      string
	CandidateWeight                  float64
	Before                           ComparePortfolioStats
	After                            ComparePortfolioStats
	DeltaTotalReturn                 float64
	DeltaAnnualizedReturn            *float64
	DeltaAnnualizedVolatility        *float64
	DeltaDailySharpeRatio            *float64
	DeltaMaxDrawdown                 float64
	CandidateBaseCorrelation         *float64
	CandidateBaseDownsideCorrelation *float64
	BaseDownsideSamples              int
	Note                             string
}

// CompareResult 是服务端 CompareReplays 的完整输出。
type CompareResult struct {
	Calendar            string
	AnnualizationDays   int
	OverlapDays         int
	OverlapStartTime    time.Time
	OverlapEndTime      time.Time
	CurveTimes          []time.Time
	Items               []CompareSeriesResult
	FullCorrelation     CompareCorrelationMatrix
	DownsideCorrelation CompareCorrelationMatrix
	BenchmarkID         string
	Marginal            *CompareMarginalResult
	Note                string
}

type extractedDailySeries struct {
	points            []perfmetrics.DailyKeyedPoint
	bankruptDay       string
	droppedIncomplete bool
}

// CompareReplays 对多条回放执行共同区间日频严格内连接对齐、重算绩效、双相关系数矩阵与可选策略池边际贡献预览。
func CompareReplays(in CompareInput) (CompareResult, error) {
	n := len(in.Entries)
	if n < 2 {
		return CompareResult{}, errors.New("至少需要 2 条回放才能进行对比")
	}
	if n > MaxCompareReplays {
		return CompareResult{}, fmt.Errorf("单次最多支持对比 %d 条回放", MaxCompareReplays)
	}

	idxByID := make(map[string]int, n)
	replayIDs := make([]string, n)
	dailyPoints := make([][]perfmetrics.DailyKeyedPoint, n)
	bankruptDays := make([]string, n)
	var incompleteIDs []string

	var commonCalendar string
	var commonAnnualDays float64
	for i, entry := range in.Entries {
		id := strings.TrimSpace(entry.Replay.ReplayID)
		if id == "" {
			return CompareResult{}, errors.New("replay_ids 不能包含空 ID")
		}
		if _, dup := idxByID[id]; dup {
			return CompareResult{}, fmt.Errorf("replay_ids 包含重复的回放 %s", id)
		}
		idxByID[id] = i
		replayIDs[i] = id

		if len(entry.Bars) == 0 {
			return CompareResult{}, fmt.Errorf("回放 %s 尚无已落盘的周期记录，无法对比", id)
		}
		barSpec, err := frequency.ParseBar(entry.Replay.Bar)
		if err != nil {
			return CompareResult{}, fmt.Errorf("回放 %s 的周期 %q 无效，无法对比：%w", id, entry.Replay.Bar, err)
		}
		cal := strings.ToLower(strings.TrimSpace(entry.Replay.Calendar))
		if cal == "" {
			cal = period.DefaultCalendar
		}
		duration := barSpec.Base.NominalDuration()
		annualDays, dayKeyFn := sim.DailyConfig(cal, entry.Replay.Bar, duration)
		if annualDays <= 0 || dayKeyFn == nil {
			return CompareResult{}, fmt.Errorf("回放 %s 的周期 %s 不支持按日频对齐对比（仅支持 ≤ 1 天的有效交易周期）", id, entry.Replay.Bar)
		}
		if i == 0 {
			commonCalendar = cal
			commonAnnualDays = annualDays
		} else if cal != commonCalendar {
			return CompareResult{}, fmt.Errorf("参与对比的回放交易日历不一致（%s 与 %s），无法按同口径日频对齐", commonCalendar, cal)
		}

		extracted := extractDailyKeyedPoints(entry.Replay, cal, duration, entry.Bars, dayKeyFn)
		dailyPoints[i] = extracted.points
		bankruptDays[i] = extracted.bankruptDay
		if extracted.droppedIncomplete {
			incompleteIDs = append(incompleteIDs, id)
		}
		if len(dailyPoints[i]) < 2 {
			if extracted.bankruptDay != "" {
				return CompareResult{}, fmt.Errorf("回放 %s 已于 %s 爆仓且有效交易日不足 2 天，无法计算日频收益", id, extracted.bankruptDay)
			}
			return CompareResult{}, fmt.Errorf("回放 %s 的有效交易日不足 2 天，无法计算日频收益", id)
		}
	}

	benchmarkID := strings.TrimSpace(in.BenchmarkID)
	benchmarkIdx := -1
	if benchmarkID != "" {
		idx, ok := idxByID[benchmarkID]
		if !ok {
			return CompareResult{}, fmt.Errorf("benchmark_id %s 必须包含在 replay_ids 中", benchmarkID)
		}
		benchmarkIdx = idx
	}

	hasMarginal := len(in.BaseWeights) > 0 || strings.TrimSpace(in.CandidateID) != "" || in.CandidateWeight != 0
	var baseKeys []string
	var baseWeightVals []float64
	candidateID := strings.TrimSpace(in.CandidateID)
	candidateIdx := -1
	if hasMarginal {
		if len(in.BaseWeights) == 0 {
			return CompareResult{}, errors.New("边际贡献预览需要指定 base_weights（至少 1 个基准组合回放）")
		}
		if candidateID == "" {
			return CompareResult{}, errors.New("边际贡献预览需要指定 candidate_id")
		}
		idx, ok := idxByID[candidateID]
		if !ok {
			return CompareResult{}, fmt.Errorf("candidate_id %s 必须包含在 replay_ids 中", candidateID)
		}
		candidateIdx = idx
		if math.IsNaN(in.CandidateWeight) || math.IsInf(in.CandidateWeight, 0) || in.CandidateWeight <= 0 || in.CandidateWeight >= 1 {
			return CompareResult{}, errors.New("candidate_weight 必须在 (0, 1) 之间")
		}
		baseKeys = make([]string, 0, len(in.BaseWeights))
		for rawKey := range in.BaseWeights {
			baseKeys = append(baseKeys, rawKey)
		}
		sort.Strings(baseKeys)
		baseWeightVals = make([]float64, 0, len(baseKeys))
		for _, k := range baseKeys {
			if _, ok := idxByID[k]; !ok {
				return CompareResult{}, fmt.Errorf("base_weights 中的回放 %s 必须包含在 replay_ids 中", k)
			}
			if k == candidateID {
				return CompareResult{}, fmt.Errorf("candidate_id %s 不能同时出现在 base_weights 中", candidateID)
			}
			w := in.BaseWeights[k]
			if math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
				return CompareResult{}, fmt.Errorf("base_weights 中回放 %s 的权重必须大于 0", k)
			}
			baseWeightVals = append(baseWeightVals, w)
		}
	}

	aligned := perfmetrics.AlignDailyReturns(dailyPoints)
	bankruptHint := formatBankruptHint(replayIDs, bankruptDays)
	if len(aligned.Days) == 0 {
		if bankruptHint != "" {
			return CompareResult{}, fmt.Errorf("所选回放之间没有可对齐的共同交易日区间（%s），无法对比", bankruptHint)
		}
		return CompareResult{}, errors.New("所选回放之间没有可对齐的共同交易日区间，无法对比")
	}
	if len(aligned.Days) < perfmetrics.MinCompareOverlapDays {
		if bankruptHint != "" {
			return CompareResult{}, fmt.Errorf("共同对齐日收益天数仅 %d 天（至少需要 %d 天；%s），无法计算共同区间对比与相关性", len(aligned.Days), perfmetrics.MinCompareOverlapDays, bankruptHint)
		}
		return CompareResult{}, fmt.Errorf("共同对齐日收益天数仅 %d 天（至少需要 %d 天），无法计算共同区间对比与相关性", len(aligned.Days), perfmetrics.MinCompareOverlapDays)
	}

	curveTimes := make([]time.Time, len(aligned.Times)+1)
	curveTimes[0] = aligned.AnchorTime
	copy(curveTimes[1:], aligned.Times)

	items := make([]CompareSeriesResult, n)
	var benchReturns []float64
	if benchmarkIdx >= 0 {
		benchReturns = aligned.Returns[benchmarkIdx]
	}
	anyBankrupt := false
	var truncatedBankruptNotes []string
	for i := 0; i < n; i++ {
		st := perfmetrics.ComputeDailySeriesStats(aligned.Returns[i], commonAnnualDays)
		if st.Bankrupt {
			anyBankrupt = true
		} else if bankruptDays[i] != "" && bankruptDays[i] > aligned.AnchorDay {
			// 某条回放在锚点之后发生了爆仓，但爆仓当日未进入共同对齐区间（如其余回放缺日或更早结束）：显式提醒，避免仅看爆仓前收益产生误解。
			truncatedBankruptNotes = append(truncatedBankruptNotes, fmt.Sprintf("回放 %s 于 %s 发生爆仓（该日未纳入共同对齐区间，上述指标仅覆盖爆仓前区间）", replayIDs[i], bankruptDays[i]))
		}
		cumRounded := make([]float64, len(st.CumulativeReturns))
		for k, v := range st.CumulativeReturns {
			cumRounded[k] = sim.Round8(v)
		}
		maxDD := sim.Round4(st.MaxDrawdown)
		calmar := sim.Round4Ptr(st.CalmarRatio)
		if maxDD <= 0 {
			maxDD = 0
			calmar = nil
		}
		item := CompareSeriesResult{
			ReplayID:             replayIDs[i],
			TotalReturn:          sim.Round8(st.TotalReturn),
			AnnualizedReturn:     sim.Round4Ptr(st.AnnualizedReturn),
			AnnualizedVolatility: sim.Round4Ptr(st.AnnualizedVolatility),
			DailySharpeRatio:     sim.Round4Ptr(st.DailySharpeRatio),
			MaxDrawdown:          maxDD,
			CalmarRatio:          calmar,
			CumulativeReturns:    cumRounded,
			BankruptInOverlap:    st.Bankrupt,
		}
		if benchmarkIdx >= 0 {
			ex := perfmetrics.ComputeExcessStats(aligned.Returns[i], benchReturns, commonAnnualDays)
			exTotal := sim.Round8(ex.ExcessTotalReturn)
			item.ExcessTotalReturn = &exTotal
			item.ExcessAnnualizedReturn = sim.Round4Ptr(ex.ExcessAnnualizedReturn)
			item.TrackingError = sim.Round4Ptr(ex.TrackingError)
			item.InformationRatio = sim.Round4Ptr(ex.InformationRatio)
		}
		items[i] = item
	}

	fullCorr := buildCompareCorrelationMatrix(replayIDs, perfmetrics.ComputeCorrelationMatrix(aligned.Returns, perfmetrics.MinCorrelationDays))
	downCorr := buildCompareCorrelationMatrix(replayIDs, perfmetrics.ComputeDownsideCorrelationMatrix(aligned.Returns, perfmetrics.MinDownsideCorrelationDays))

	var marginal *CompareMarginalResult
	if hasMarginal {
		baseRets := make([][]float64, len(baseKeys))
		for i, k := range baseKeys {
			baseRets[i] = aligned.Returns[idxByID[k]]
		}
		mc, err := perfmetrics.ComputeMarginalContribution(baseRets, baseWeightVals, aligned.Returns[candidateIdx], in.CandidateWeight, commonAnnualDays)
		if err != nil {
			return CompareResult{}, err
		}
		normMap := make(map[string]float64, len(baseKeys))
		for i, k := range baseKeys {
			normMap[k] = sim.Round8(mc.NormalizedBaseWeights[i])
		}
		marginal = &CompareMarginalResult{
			NormalizedBaseWeights:            normMap,
			CandidateID:                      candidateID,
			CandidateWeight:                  sim.Round8(mc.CandidateWeight),
			Before:                           toComparePortfolioStats(mc.Before),
			After:                            toComparePortfolioStats(mc.After),
			DeltaTotalReturn:                 sim.Round8(mc.DeltaTotalReturn),
			DeltaAnnualizedReturn:            sim.Round4Ptr(mc.DeltaAnnualizedReturn),
			DeltaAnnualizedVolatility:        sim.Round4Ptr(mc.DeltaAnnualizedVolatility),
			DeltaDailySharpeRatio:            sim.Round4Ptr(mc.DeltaDailySharpeRatio),
			DeltaMaxDrawdown:                 sim.Round4(mc.DeltaMaxDrawdown),
			CandidateBaseCorrelation:         sim.Round4Ptr(mc.CandidateBaseCorrelation),
			CandidateBaseDownsideCorrelation: sim.Round4Ptr(mc.CandidateBaseDownsideCorrelation),
			BaseDownsideSamples:              mc.BaseDownsideSamples,
			Note:                             marginalApproxNote,
		}
	}

	var notes []string
	if len(incompleteIDs) > 0 {
		notes = append(notes, fmt.Sprintf("回放 %s 末日不完整（早于当日收盘结束），已剔除不完整末日以避免跨半日对齐失真", strings.Join(incompleteIDs, "、")))
	}
	if maxSkew := maxAlignedDayCloseSkew(dailyPoints, bankruptDays, aligned); maxSkew > 0 {
		notes = append(notes, fmt.Sprintf("参与对比的回放存在同日收盘时刻错开（最大相差 %s，常见于偏移 K 线与常规周期混比），按日对齐可能引入日内错位误差并导致相关性偏低、跟踪误差偏高", formatSkewDuration(maxSkew)))
	}
	if aligned.SkippedGapDays > 0 {
		notes = append(notes, fmt.Sprintf("共同区间内因部分回放缺日或跨日错配跳过 %d 天（缺失日不补 0）", aligned.SkippedGapDays))
	}
	if fullCorr.InsufficientSample {
		notes = append(notes, fmt.Sprintf("共同对齐日收益仅 %d 天（低于 %d 天门槛），全样本相关性统计噪声较大，不出高/低相关结论", fullCorr.Samples, fullCorr.MinSamples))
	}
	if downCorr.InsufficientSample {
		notes = append(notes, fmt.Sprintf("等权组合下跌日仅 %d 天（低于 %d 天门槛），下跌日相关性暂不出结论", downCorr.Samples, downCorr.MinSamples))
	}
	if anyBankrupt {
		notes = append(notes, "部分回放在共同区间内发生爆仓，已截断至爆仓日并省略其年化与夏普指标")
	}
	notes = append(notes, truncatedBankruptNotes...)

	return CompareResult{
		Calendar:            commonCalendar,
		AnnualizationDays:   int(math.Round(commonAnnualDays)),
		OverlapDays:         len(aligned.Days),
		OverlapStartTime:    aligned.AnchorTime.UTC(),
		OverlapEndTime:      aligned.Times[len(aligned.Times)-1].UTC(),
		CurveTimes:          curveTimes,
		Items:               items,
		FullCorrelation:     fullCorr,
		DownsideCorrelation: downCorr,
		BenchmarkID:         benchmarkID,
		Marginal:            marginal,
		Note:                strings.Join(notes, "；"),
	}, nil
}

// extractDailyKeyedPoints 按回放日历与爆仓冻结规则提取每日收盘权益点，与回放累计器保持严格一致。
// 若未触发爆仓且最后一根 K 线早于当日收盘（下一根仍属同一日期键），则剔除该不完整末日，防止半日收益与全天收益错位对齐。
func extractDailyKeyedPoints(job store.Replay, calendar string, duration time.Duration, bars []store.ReplayBar, dayKeyFn func(time.Time) string) extractedDailySeries {
	var bankruptAt time.Time
	if len(job.MetricsJSON) > 0 {
		var saved struct {
			BankruptAt time.Time `json:"bankrupt_at"`
		}
		if err := json.Unmarshal(job.MetricsJSON, &saved); err == nil {
			bankruptAt = saved.BankruptAt
		}
	}
	sampler := perfmetrics.NewDailySampler(dayKeyFn)
	var lastBar store.ReplayBar
	hitBankrupt := false
	bankruptDay := ""
	for _, b := range bars {
		sampler.Add(b.BarEndTime, b.Equity)
		lastBar = b
		if (!bankruptAt.IsZero() && b.BarEndTime.Equal(bankruptAt)) || b.Equity <= 0 {
			hitBankrupt = true
			bankruptDay = dayKeyFn(b.BarEndTime)
			break
		}
	}
	pts := sampler.KeyedPoints()
	droppedIncomplete := false
	if !hitBankrupt && len(pts) > 0 && isIncompleteFinalDay(calendar, job.Bar, duration, lastBar.BarEndTime, dayKeyFn) {
		pts = pts[:len(pts)-1]
		droppedIncomplete = true
	}
	return extractedDailySeries{
		points:            pts,
		bankruptDay:       bankruptDay,
		droppedIncomplete: droppedIncomplete,
	}
}

// isIncompleteFinalDay 判断回放末根 K 线是否早于当日收盘（下一根有效 K 线仍落在同一日期键内）。
func isIncompleteFinalDay(calendar, bar string, duration time.Duration, lastBarEnd time.Time, dayKeyFn func(time.Time) string) bool {
	if lastBarEnd.IsZero() {
		return false
	}
	lastDay := dayKeyFn(lastBarEnd)
	if pb, err := period.FromBarEnd(calendar, bar, lastBarEnd); err == nil && !pb.NextEnd.IsZero() {
		return dayKeyFn(pb.NextEnd) == lastDay
	}
	if !period.SessionCalendar(calendar) && duration > 0 {
		return dayKeyFn(lastBarEnd.Add(duration)) == lastDay
	}
	return false
}

func formatBankruptHint(ids, bankruptDays []string) string {
	var parts []string
	for i, day := range bankruptDays {
		if day != "" {
			parts = append(parts, fmt.Sprintf("回放 %s 已于 %s 爆仓截断", ids[i], day))
		}
	}
	return strings.Join(parts, "、")
}

// maxAlignedDayCloseSkew 计算共同对齐区间（含起点锚点日与各对齐收益日）上，同一日期键下各回放非爆仓收盘时刻的最大跨度。
// 常规同日历周期（如加密 1h/4h/1d、A 股 5m/1d）跨度为 0；偏移 K 线（如 12h@6h）与常规周期混比时会出现固定日内错位。
func maxAlignedDayCloseSkew(dailyPoints [][]perfmetrics.DailyKeyedPoint, bankruptDays []string, aligned perfmetrics.AlignedDailyReturns) time.Duration {
	if len(dailyPoints) < 2 || len(aligned.Days) == 0 {
		return 0
	}
	dayTimes := make([]map[string]time.Time, len(dailyPoints))
	for i, pts := range dailyPoints {
		m := make(map[string]time.Time, len(pts))
		for _, pt := range pts {
			m[pt.Day] = pt.Time
		}
		dayTimes[i] = m
	}
	var maxSkew time.Duration
	checkDay := func(day string) {
		var earliest, latest time.Time
		for i, m := range dayTimes {
			// 爆仓日权益在爆仓时刻起已冻结至 0，当日剩余时段无净值漂移，不计入日内收盘错位。
			if bankruptDays[i] != "" && day == bankruptDays[i] {
				continue
			}
			ts, ok := m[day]
			if !ok {
				continue
			}
			if earliest.IsZero() || ts.Before(earliest) {
				earliest = ts
			}
			if latest.IsZero() || ts.After(latest) {
				latest = ts
			}
		}
		if !earliest.IsZero() && latest.After(earliest) {
			if diff := latest.Sub(earliest); diff > maxSkew {
				maxSkew = diff
			}
		}
	}
	if aligned.AnchorDay != "" {
		checkDay(aligned.AnchorDay)
	}
	for _, day := range aligned.Days {
		checkDay(day)
	}
	return maxSkew
}

func formatSkewDuration(d time.Duration) string {
	d = d.Round(time.Second)
	hours := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	switch {
	case hours > 0 && mins == 0 && secs == 0:
		return fmt.Sprintf("%d 小时", hours)
	case hours > 0 && secs == 0:
		return fmt.Sprintf("%d 小时 %d 分钟", hours, mins)
	case hours == 0 && mins > 0 && secs == 0:
		return fmt.Sprintf("%d 分钟", mins)
	default:
		return d.String()
	}
}

func buildCompareCorrelationMatrix(replayIDs []string, mat perfmetrics.CorrelationMatrix) CompareCorrelationMatrix {
	rows := make([]CompareCorrelationRow, len(replayIDs))
	for i, id := range replayIDs {
		vals := make([]*float64, len(replayIDs))
		for j := range replayIDs {
			if i < len(mat.Values) && j < len(mat.Values[i]) {
				vals[j] = sim.Round4Ptr(mat.Values[i][j])
			}
		}
		rows[i] = CompareCorrelationRow{
			ReplayID: id,
			Values:   vals,
		}
	}
	return CompareCorrelationMatrix{
		Samples:            mat.Samples,
		MinSamples:         mat.MinSamples,
		InsufficientSample: mat.InsufficientSample,
		Rows:               rows,
	}
}

func toComparePortfolioStats(st perfmetrics.DailySeriesStats) ComparePortfolioStats {
	maxDD := sim.Round4(st.MaxDrawdown)
	if maxDD <= 0 {
		maxDD = 0
	}
	return ComparePortfolioStats{
		TotalReturn:          sim.Round8(st.TotalReturn),
		AnnualizedReturn:     sim.Round4Ptr(st.AnnualizedReturn),
		AnnualizedVolatility: sim.Round4Ptr(st.AnnualizedVolatility),
		DailySharpeRatio:     sim.Round4Ptr(st.DailySharpeRatio),
		MaxDrawdown:          maxDD,
	}
}
