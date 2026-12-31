package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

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

// SplitEvaluation 是按指定 split_time 切分已有回放曲线后的 IS/OOS 对比结果。
type SplitEvaluation struct {
	SplitTime              time.Time
	InSample               SplitSegment
	OutOfSample            SplitSegment
	SharpeConsistency      *float64
	DailySharpeConsistency *float64
	Note                   string
}

// EvaluateSplit 基于已落盘的回放周期曲线，按 splitTime 即时切分 IS（bar_end_time <= split_time）与 OOS（bar_end_time > split_time）
// 并用与回放累计器完全一致的日历、年化周期与爆仓冻结口径重算两段绩效与一致性比值。
func EvaluateSplit(job store.Replay, bars []store.ReplayBar, splitTime time.Time) (SplitEvaluation, error) {
	if len(bars) == 0 {
		return SplitEvaluation{}, errors.New("回放尚无已落盘的周期记录，无法切分样本内外")
	}
	if splitTime.IsZero() {
		return SplitEvaluation{}, errors.New("split_time 不能为空")
	}
	barSpec, err := frequency.ParseBar(job.Bar)
	if err != nil {
		return SplitEvaluation{}, fmt.Errorf("回放周期 %q 无效，无法切分样本内外：%w", job.Bar, err)
	}
	duration := barSpec.Base.NominalDuration()
	calendar := job.Calendar
	if calendar == "" {
		calendar = period.DefaultCalendar
	}
	periodsPerYr := periodsPerYear(calendar, job.Bar, duration)
	minBars := minAnnualizedBars(calendar, job.Bar, duration)
	dailyPerYr, _ := dailyConfig(calendar, job.Bar, duration)
	dayKeyFn := periodDayKey(calendar, job.Bar, duration)

	initialEquity := 1.0
	var bankruptAt time.Time
	if len(job.MetricsJSON) > 0 {
		var saved struct {
			InitialEquity float64   `json:"initial_equity"`
			BankruptAt    time.Time `json:"bankrupt_at"`
		}
		if err := json.Unmarshal(job.MetricsJSON, &saved); err == nil {
			if saved.InitialEquity > 0 {
				initialEquity = saved.InitialEquity
			}
			bankruptAt = saved.BankruptAt
		}
	}

	splitIdx := 0
	for splitIdx < len(bars) && !bars[splitIdx].BarEndTime.After(splitTime) {
		splitIdx++
	}
	if splitIdx == 0 || splitIdx == len(bars) {
		firstLabel := period.BarEndLabel(calendar, job.Bar, bars[0].BarEndTime)
		lastLabel := period.BarEndLabel(calendar, job.Bar, bars[len(bars)-1].BarEndTime)
		return SplitEvaluation{}, fmt.Errorf("切分时刻必须位于回放实际区间（%s ～ %s）内部，使样本内与样本外均至少包含 1 根 K 线", firstLabel, lastLabel)
	}

	samples := make([]perfmetrics.PeriodSample, len(bars))
	isNextOpen := job.FillMode == store.ReplayFillNextOpen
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
		SharpeConsistency:      round4Ptr(sharpeConsistency),
		DailySharpeConsistency: round4Ptr(dailySharpeConsistency),
		Note:                   strings.Join(notes, "；"),
	}, nil
}

func splitSegmentFromStats(st perfmetrics.PeriodStats) SplitSegment {
	maxDD := round4(st.MaxDrawdown)
	if maxDD <= 0 {
		maxDD = 0
	}
	return SplitSegment{
		Bars:             st.Bars,
		OKBars:           st.OKBars,
		FirstBarEnd:      st.FirstBarEnd,
		LastBarEnd:       st.LastBarEnd,
		TotalReturn:      round8(st.TotalReturn),
		AnnualizedReturn: round4Ptr(st.AnnualizedReturn),
		MaxDrawdown:      maxDD,
		SharpeRatio:      round4Ptr(st.SharpeRatio),
		DailySharpeRatio: round4Ptr(st.DailySharpeRatio),
		AverageTurnover:  round8(st.AverageTurnover),
	}
}
