package sim

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// BarSample 是用于样本内外切分（EvaluateSplit）的单根 bar 精简样本（剥离 store.ReplayBar）。
type BarSample struct {
	BarEndTime time.Time
	Status     string
	Equity     float64
	Turnover   float64
}

// SplitInput 是样本内外切分的纯元信息输入（剥离 store.Replay）。
type SplitInput struct {
	Bar           string
	Calendar      string
	FillMode      string
	InitialEquity float64
	BankruptAt    time.Time
}

// SplitSegment 是样本内（IS）或样本外（OOS）单段的切分绩效摘要。
type SplitSegment struct {
	Bars             int
	OKBars           int
	FirstBarEnd      time.Time
	LastBarEnd       time.Time
	TotalReturn      float64
	AnnualizedReturn *float64
	MaxDrawdown      float64
	SharpeRatio      *float64
	DailySharpeRatio *float64
	AverageTurnover  float64
}

// SplitEvaluation 是按指定 split_time 切分曲线后的 IS/OOS 对比结果。
type SplitEvaluation struct {
	SplitTime              time.Time
	InSample               SplitSegment
	OutOfSample            SplitSegment
	SharpeConsistency      *float64
	DailySharpeConsistency *float64
	Note                   string
}

// EvaluateSplit 基于纯 BarSample 曲线，按 splitTime 即时切分 IS（bar_end_time <= split_time）与 OOS（bar_end_time > split_time），
// 并用与仿真累计器完全一致的日历、年化周期与爆仓冻结口径重算两段绩效与一致性比值。
func EvaluateSplit(in SplitInput, bars []BarSample, splitTime time.Time) (SplitEvaluation, error) {
	if len(bars) == 0 {
		return SplitEvaluation{}, errors.New("回放尚无已落盘的周期记录，无法切分样本内外")
	}
	if splitTime.IsZero() {
		return SplitEvaluation{}, errors.New("split_time 不能为空")
	}
	barSpec, err := frequency.ParseBar(in.Bar)
	if err != nil {
		return SplitEvaluation{}, fmt.Errorf("回放周期 %q 无效，无法切分样本内外：%w", in.Bar, err)
	}
	duration := barSpec.Base.NominalDuration()
	calendar := in.Calendar
	if calendar == "" {
		calendar = period.DefaultCalendar
	}
	periodsPerYr := PeriodsPerYear(calendar, in.Bar, duration)
	minBars := MinAnnualizedBars(calendar, in.Bar, duration)
	dailyPerYr, _ := DailyConfig(calendar, in.Bar, duration)
	dayKeyFn := PeriodDayKey(calendar, in.Bar, duration)

	initialEquity := in.InitialEquity
	if initialEquity <= 0 {
		initialEquity = 1.0
	}
	bankruptAt := in.BankruptAt

	splitIdx := 0
	for splitIdx < len(bars) && !bars[splitIdx].BarEndTime.After(splitTime) {
		splitIdx++
	}
	if splitIdx == 0 || splitIdx == len(bars) {
		firstLabel := period.BarEndLabel(calendar, in.Bar, bars[0].BarEndTime)
		lastLabel := period.BarEndLabel(calendar, in.Bar, bars[len(bars)-1].BarEndTime)
		return SplitEvaluation{}, fmt.Errorf("切分时刻必须位于回放实际区间（%s ～ %s）内部，使样本内与样本外均至少包含 1 根 K 线", firstLabel, lastLabel)
	}

	samples := make([]perfmetrics.PeriodSample, len(bars))
	isNextOpen := in.FillMode == FillNextOpen
	for i, b := range bars {
		ok := b.Status == engine.StatusOK
		bankruptBar := (!bankruptAt.IsZero() && b.BarEndTime.Equal(bankruptAt)) || b.Equity <= 0
		executed := ok
		if isNextOpen {
			executed = (i > 0 && bars[i-1].Status == engine.StatusOK) || (bankruptBar && b.Turnover > 0)
		}
		samples[i] = perfmetrics.PeriodSample{
			BarEnd:      b.BarEndTime,
			DayKey:      dayKeyFn(b.BarEndTime),
			OK:          ok,
			Executed:    executed,
			EquityAfter: b.Equity,
			Turnover:    b.Turnover,
			Bankrupt:    bankruptBar,
		}
	}

	isStats := perfmetrics.ComputePeriodStats(initialEquity, samples[:splitIdx], periodsPerYr, minBars, dailyPerYr, false)
	oosStats := perfmetrics.ComputePeriodStats(isStats.EndEquity, samples[splitIdx:], periodsPerYr, minBars, dailyPerYr, isStats.Bankrupt)

	sharpeConsistency := perfmetrics.ConsistencyRatio(isStats.SharpeRatio, oosStats.SharpeRatio)
	dailySharpeConsistency := perfmetrics.ConsistencyRatio(isStats.DailySharpeRatio, oosStats.DailySharpeRatio)

	var notes []string
	if isStats.Bars < minBars {
		notes = append(notes, "样本内区间不足一周，省略年化与夏普")
	} else if isStats.Bars < 2 {
		notes = append(notes, "样本内有效样本不足 2 期，省略夏普")
	}
	if oosStats.Bars < minBars {
		notes = append(notes, "样本外区间不足一周，省略年化与夏普")
	} else if oosStats.Bars < 2 {
		notes = append(notes, "样本外有效样本不足 2 期，省略夏普")
	}
	if isStats.Bankrupt {
		notes = append(notes, "样本内已发生爆仓，后续样本外保持空仓并省略风险调整指标")
	} else {
		if oosStats.Bankrupt {
			notes = append(notes, "样本外发生爆仓，省略样本外年化与夏普")
		}
		if isStats.SharpeRatio != nil && *isStats.SharpeRatio <= perfmetrics.ZeroStdEps {
			notes = append(notes, "样本内逐期夏普非正，省略逐期夏普一致性比值")
		}
		if dailyPerYr > 0 && isStats.DailySharpeRatio != nil && *isStats.DailySharpeRatio <= perfmetrics.ZeroStdEps {
			notes = append(notes, "样本内日频夏普非正，省略日频夏普一致性比值")
		}
	}

	return SplitEvaluation{
		SplitTime:              splitTime.UTC(),
		InSample:               splitSegmentFromStats(isStats),
		OutOfSample:            splitSegmentFromStats(oosStats),
		SharpeConsistency:      Round4Ptr(sharpeConsistency),
		DailySharpeConsistency: Round4Ptr(dailySharpeConsistency),
		Note:                   strings.Join(notes, "；"),
	}, nil
}

func splitSegmentFromStats(st perfmetrics.PeriodStats) SplitSegment {
	maxDD := Round4(st.MaxDrawdown)
	if maxDD <= 0 {
		maxDD = 0
	}
	return SplitSegment{
		Bars:             st.Bars,
		OKBars:           st.OKBars,
		FirstBarEnd:      st.FirstBarEnd,
		LastBarEnd:       st.LastBarEnd,
		TotalReturn:      Round8(st.TotalReturn),
		AnnualizedReturn: Round4Ptr(st.AnnualizedReturn),
		MaxDrawdown:      maxDD,
		SharpeRatio:      Round4Ptr(st.SharpeRatio),
		DailySharpeRatio: Round4Ptr(st.DailySharpeRatio),
		AverageTurnover:  Round8(st.AverageTurnover),
	}
}
