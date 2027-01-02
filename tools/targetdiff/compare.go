// Command targetdiff 是护航 M3a-2 上线的轻量按需目标级比对脚本（不新建常驻服务）：
// 固定同一输入帧与同一期初状态，逐期比对线上/模拟盘产出的目标权重（t_strategy_results 或 JSONL）
// 与 strategycore/sim / 回放结果（t_strategy_replay_bars 或 JSONL），将差异严格拆分为三类：
//   - input_diff（输入不同）：交集区间内缺 bar、明确的数据到达/契约跳过、因子指纹或输入帧摘要差异（含后续有状态连锁 input_diff_cascade）；
//   - compute_diff（计算不同）：同 DSL、同期初状态、同输入下目标权重或状态不一致（退出码 3；若未核实逐期 frame_digest 则明确标注输入核实等级）；
//   - fill_diff（成交不同）：目标权重完全一致但成交价/滑点/部分成交/净值不同，仅作信息汇总，绝不触发代码故障告警（退出码 0）。
//
// 当比对区间无有效可比周期、存在无法排除的输入连锁分歧或模糊跳过原因时，返回 inconclusive（退出码 4），绝不静默报 PASS。
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// DiffCategory 表示单期比对结果的差异分类。
type DiffCategory string

const (
	CategoryMatch            DiffCategory = "match"
	CategoryInputDiff        DiffCategory = "input_diff"
	CategoryInputDiffCascade DiffCategory = "input_diff_cascade"
	CategoryUnverifiedDiff   DiffCategory = "unverified_diff"
	CategoryComputeDiff      DiffCategory = "compute_diff"
	CategoryFillDiff         DiffCategory = "fill_diff"
)

// Verdict 表示整次比对的最终判定结论。
type Verdict string

const (
	VerdictPass            Verdict = "pass"
	VerdictFailComputeDiff Verdict = "fail_compute_diff"
	VerdictInconclusive    Verdict = "inconclusive"
)

// InitialStateStatus 表示期初状态对齐的可信等级。
type InitialStateStatus string

const (
	InitialStateVerified            InitialStateStatus = "verified"
	InitialStateAssumedSessionStart InitialStateStatus = "assumed_session_start"
	InitialStateUnaligned           InitialStateStatus = "unaligned"
)

// InputVerificationLevel 表示输入帧一致性的核实强度。
type InputVerificationLevel string

const (
	InputVerifyFrameDigest InputVerificationLevel = "frame_digest"
	InputVerifyFactorsOnly InputVerificationLevel = "factors_only"
	InputVerifyNone        InputVerificationLevel = "none"
)

// TargetItem 对应 targets_json 中单条目标权重记录。
type TargetItem struct {
	InstrumentID string `json:"instrument_id"`
	Market       string `json:"market"`
	TargetWeight string `json:"target_weight"`
	Hold         bool   `json:"hold,omitempty"`
	PairID       string `json:"pair_id,omitempty"`
}

// ViewDigest 对应 c_input_json.views[dataset_id] 的语义输入摘要。
type ViewDigest struct {
	EventID  string            `json:"event_id,omitempty"`
	Factors  map[string]string `json:"factors,omitempty"`
	Revision uint64            `json:"revision,omitempty"`
}

// InputSummary 表示单期输入帧摘要（兼容线上 t_strategy_results.c_input_json 与 sim JSONL）。
type InputSummary struct {
	Bar         string                `json:"bar,omitempty"`
	Calendar    string                `json:"calendar,omitempty"`
	BarStart    string                `json:"bar_start,omitempty"`
	Views       map[string]ViewDigest `json:"views,omitempty"`
	Factors     map[string]string     `json:"factors,omitempty"`
	FrameDigest string                `json:"frame_digest,omitempty"`
	Detail      string                `json:"detail,omitempty"`
}

// FillSnapshot 记录可选的成交/持仓簿快照（仅用于判定 fill_diff，绝不触发 compute_diff）。
type FillSnapshot struct {
	Equity    *float64          `json:"equity,omitempty"`
	Return    *float64          `json:"return,omitempty"`
	Fee       *float64          `json:"fee,omitempty"`
	Turnover  *float64          `json:"turnover,omitempty"`
	Positions map[string]string `json:"positions,omitempty"`
}

// BarRecord 是比对器统一的单期记录结构。
type BarRecord struct {
	BarEndMS   int64         `json:"bar_end_ms"`
	BarEndTime string        `json:"bar_end_time,omitempty"`
	Status     string        `json:"status"`
	SkipReason string        `json:"skip_reason,omitempty"`
	Input      *InputSummary `json:"input,omitempty"`
	Targets    []TargetItem  `json:"targets"`
	Fill       *FillSnapshot `json:"fill,omitempty"`
}

// RunMeta 记录单侧数据源的会话/回放元信息与期初状态校验依据。
type RunMeta struct {
	Source              string            `json:"source"`
	InstanceID          string            `json:"instance_id,omitempty"`
	SessionID           string            `json:"session_id,omitempty"`
	ReplayID            string            `json:"replay_id,omitempty"`
	ReplayStatus        string            `json:"replay_status,omitempty"`
	DSLHash             string            `json:"dsl_hash,omitempty"`
	Factors             map[string]string `json:"factors,omitempty"`
	CompactBars         bool              `json:"compact_bars,omitempty"`
	SessionFirstBarMS   int64             `json:"session_first_bar_ms,omitempty"`
	WarmedThroughMS     int64             `json:"warmed_through_ms,omitempty"`
	InitialStateSHA256  string            `json:"initial_state_sha256,omitempty"`
	SupportsInputRecord bool              `json:"supports_input_record,omitempty"`
}

// CompareOptions 控制比对口径与容差。
type CompareOptions struct {
	FromMS                *int64
	ToMS                  *int64
	WeightTol             quant.Decimal
	FillTol               float64
	StrictRevision        bool
	AllowDSLMismatch      bool
	AllowIncompleteReplay bool
	DisableCascade        bool
	InitialStateHash      string  // 显式提供的共享期初状态快照哈希（必须与两侧声明一致，不能凭空压掉未对齐告警）
	MinComparableRatio    float64 // 存在 input_diff 时，要求 status=ok 有效可比周期占交集总周期的最低比例（默认 0.8，低于则判 inconclusive）
	MaxSamples            int
}

// TargetDelta 描述单个 (market, instrument_id, pair_id) 的目标差异明细。
type TargetDelta struct {
	Market       string `json:"market"`
	InstrumentID string `json:"instrument_id"`
	PairID       string `json:"pair_id,omitempty"`
	Reason       string `json:"reason"` // missing_in_replay | extra_in_replay | weight_mismatch | hold_mismatch
	OnlineWeight string `json:"online_weight,omitempty"`
	ReplayWeight string `json:"replay_weight,omitempty"`
	OnlineHold   bool   `json:"online_hold,omitempty"`
	ReplayHold   bool   `json:"replay_hold,omitempty"`
}

// BarDiff 描述单期差异记录。
type BarDiff struct {
	BarEndMS          int64                  `json:"bar_end_ms"`
	BarEndTime        string                 `json:"bar_end_time"`
	Category          DiffCategory           `json:"category"`
	InputVerification InputVerificationLevel `json:"input_verification,omitempty"`
	Reason            string                 `json:"reason"`
	OnlineStatus      string                 `json:"online_status,omitempty"`
	ReplayStatus      string                 `json:"replay_status,omitempty"`
	OnlineSkip        string                 `json:"online_skip,omitempty"`
	ReplaySkip        string                 `json:"replay_skip,omitempty"`
	TargetDeltas      []TargetDelta          `json:"target_deltas,omitempty"`
	FillDetail        string                 `json:"fill_detail,omitempty"`
}

// CompareReport 是结构化比对报告。
type CompareReport struct {
	OK                     bool                   `json:"ok"`
	Verdict                Verdict                `json:"verdict"`
	VerdictReason          string                 `json:"verdict_reason"`
	HasComputeDiff         bool                   `json:"has_compute_diff"`
	OnlineMeta             RunMeta                `json:"online_meta"`
	ReplayMeta             RunMeta                `json:"replay_meta"`
	InitialStateAligned    bool                   `json:"initial_state_aligned"`
	InitialStateStatus     InitialStateStatus     `json:"initial_state_status"`
	InitialStateNote       string                 `json:"initial_state_note,omitempty"`
	InputVerification      InputVerificationLevel `json:"input_verification"`
	OverlapFrom            string                 `json:"overlap_from,omitempty"`
	OverlapTo              string                 `json:"overlap_to,omitempty"`
	OutOfOverlapOnlineBars int                    `json:"out_of_overlap_online_bars"`
	OutOfOverlapReplayBars int                    `json:"out_of_overlap_replay_bars"`
	Warnings               []string               `json:"warnings,omitempty"`
	TotalBars              int                    `json:"total_bars"`
	MatchedBars            int                    `json:"matched_bars"`
	MatchedSkippedBars     int                    `json:"matched_skipped_bars"`
	InputDiffBars          int                    `json:"input_diff_bars"`
	InputDiffCascadeBars   int                    `json:"input_diff_cascade_bars"`
	UnverifiedDiffBars     int                    `json:"unverified_diff_bars"`
	ComputeDiffBars        int                    `json:"compute_diff_bars"`
	FillDiffBars           int                    `json:"fill_diff_bars"`
	FirstInputDiffAt       string                 `json:"first_input_diff_at,omitempty"`
	FirstComputeDiffAt     string                 `json:"first_compute_diff_at,omitempty"`
	FirstFillDiffAt        string                 `json:"first_fill_diff_at,omitempty"`
	ComputeDiffs           []BarDiff              `json:"compute_diffs,omitempty"`
	InputDiffs             []BarDiff              `json:"input_diffs,omitempty"`
	CascadeDiffs           []BarDiff              `json:"cascade_diffs,omitempty"`
	UnverifiedDiffs        []BarDiff              `json:"unverified_diffs,omitempty"`
	FillDiffs              []BarDiff              `json:"fill_diffs,omitempty"`
}

// 明确源于线上事件到达、因子契约或运行基础设施的跳过原因（与 modules/strategy/internal/{store,trigger,readiness} 对齐）。
var dataArrivalSkipReasons = map[string]bool{
	"out_of_order":             true,
	"expired":                  true,
	"catchup":                  true,
	"market_missing":           true,
	"pool_warmup_failed":       true,
	"infra_retry_exhausted":    true,
	"factor_missing":           true,
	"factor_skipped":           true,
	"factor_changed":           true,
	"previous_version_unknown": true,
}

// 既可能由实时数据缺口引起、也可能由计算/装配逻辑引起的原因：在缺少逐期 frame_digest 证明输入相同时归为 unverified_diff。
var ambiguousSkipReasons = map[string]bool{
	"market_failed":        true,
	"no_data":              true,
	"too_many_missing":     true,
	"history_insufficient": true,
	"universe_too_small":   true,
}

// CanonicalJSONHash 对任意 JSON 对象做保留数字精度的规范序列化并计算 sha256:<hex>，用于期初状态快照对齐校验。
func CanonicalJSONHash(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("解析状态快照 JSON 失败：%w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", errors.New("状态快照 JSON 末尾存在多余内容")
	}
	canon, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("规范化状态快照 JSON 失败：%w", err)
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Compare 执行目标级逐期比对并产出三分类差异报告。
func Compare(onlineMeta RunMeta, onlineBars []BarRecord, replayMeta RunMeta, replayBars []BarRecord, opts CompareOptions) (CompareReport, error) {
	if replayMeta.CompactBars {
		return CompareReport{}, errors.New("回放开启了 compact_bars（未落盘 c_targets_json），无法执行目标级比对")
	}
	if replayMeta.ReplayStatus != "" && replayMeta.ReplayStatus != "succeeded" && !opts.AllowIncompleteReplay {
		return CompareReport{}, fmt.Errorf("回放任务状态为 %q（仅接受 succeeded；如确需比对未完成回放请传 --allow-incomplete-replay）", replayMeta.ReplayStatus)
	}
	if math.IsNaN(opts.FillTol) || math.IsInf(opts.FillTol, 0) || opts.FillTol < 0 {
		return CompareReport{}, fmt.Errorf("fill_tol 非法：%v（必须为非负有限数）", opts.FillTol)
	}
	if opts.MinComparableRatio == 0 {
		opts.MinComparableRatio = 0.8
	}
	if math.IsNaN(opts.MinComparableRatio) || math.IsInf(opts.MinComparableRatio, 0) || opts.MinComparableRatio <= 0 || opts.MinComparableRatio > 1 {
		return CompareReport{}, fmt.Errorf("min_comparable_ratio 非法：%v（必须在 (0, 1] 范围内）", opts.MinComparableRatio)
	}
	if opts.MaxSamples <= 0 {
		opts.MaxSamples = 20
	}

	report := CompareReport{
		OnlineMeta: onlineMeta,
		ReplayMeta: replayMeta,
	}

	dslVerifiedEqual := false
	if onlineMeta.DSLHash != "" && replayMeta.DSLHash != "" {
		if !strings.EqualFold(onlineMeta.DSLHash, replayMeta.DSLHash) {
			if !opts.AllowDSLMismatch {
				return CompareReport{}, fmt.Errorf("DSL 哈希不一致：online=%s，replay=%s（如确需跨版本对照请显式传 --allow-dsl-mismatch）",
					onlineMeta.DSLHash, replayMeta.DSLHash)
			}
			report.Warnings = append(report.Warnings, fmt.Sprintf("DSL 哈希不一致（已显式允许继续）：online=%s vs replay=%s", onlineMeta.DSLHash, replayMeta.DSLHash))
		} else {
			dslVerifiedEqual = true
		}
	} else {
		report.Warnings = append(report.Warnings, "至少一侧未提供 dsl_hash，无法自动核实双侧使用同一份策略 DSL")
	}

	// 记录全量（筛选 --from/--to 之前）两侧最早周期，用于检测从会话/回放中途切片起跑但未验证期初状态的风险。
	onlineEarliestMS, hasOnlineEarliest := earliestBarMS(onlineBars)
	replayEarliestMS, hasReplayEarliest := earliestBarMS(replayBars)

	// 严格校验重复周期（防止静默覆盖掩盖真实差异），同时计算两侧各自在 [FromMS, ToMS) 内的时间包络。
	onlineAll, onlineMin, onlineMax, err := indexBarsStrict("online", onlineBars, opts.FromMS, opts.ToMS)
	if err != nil {
		return CompareReport{}, err
	}
	replayAll, replayMin, replayMax, err := indexBarsStrict("replay", replayBars, opts.FromMS, opts.ToMS)
	if err != nil {
		return CompareReport{}, err
	}

	if len(onlineAll) == 0 || len(replayAll) == 0 {
		report.Verdict = VerdictInconclusive
		report.VerdictReason = "一侧或双侧在指定区间内没有任何周期记录，无法判定一致性"
		report.InitialStateStatus = InitialStateUnaligned
		report.InputVerification = InputVerifyNone
		report.OutOfOverlapOnlineBars = len(onlineAll)
		report.OutOfOverlapReplayBars = len(replayAll)
		return report, nil
	}

	// 默认仅在双侧时间包络的交集 [overlapStart, overlapEnd] 内比对；交集之外的周期单独统计，不误触发 input_diff 或有状态连锁。
	overlapStart := max(onlineMin, replayMin)
	overlapEnd := min(onlineMax, replayMax)
	if overlapStart > overlapEnd {
		report.Verdict = VerdictInconclusive
		report.VerdictReason = fmt.Sprintf("online[%s, %s] 与 replay[%s, %s] 时间区间无交集，无法判定一致性",
			formatMS(onlineMin), formatMS(onlineMax), formatMS(replayMin), formatMS(replayMax))
		report.InitialStateStatus = InitialStateUnaligned
		report.InputVerification = InputVerifyNone
		report.OutOfOverlapOnlineBars = len(onlineAll)
		report.OutOfOverlapReplayBars = len(replayAll)
		return report, nil
	}
	report.OverlapFrom = formatMS(overlapStart)
	report.OverlapTo = formatMS(overlapEnd)

	onlineMap := make(map[int64]BarRecord, len(onlineAll))
	replayMap := make(map[int64]BarRecord, len(replayAll))
	timeSet := make(map[int64]struct{}, len(onlineAll)+len(replayAll))
	for ms, b := range onlineAll {
		if ms < overlapStart || ms > overlapEnd {
			report.OutOfOverlapOnlineBars++
			continue
		}
		onlineMap[ms] = b
		timeSet[ms] = struct{}{}
	}
	for ms, b := range replayAll {
		if ms < overlapStart || ms > overlapEnd {
			report.OutOfOverlapReplayBars++
			continue
		}
		replayMap[ms] = b
		timeSet[ms] = struct{}{}
	}
	times := make([]int64, 0, len(timeSet))
	for ms := range timeSet {
		times = append(times, ms)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })

	if len(times) == 0 {
		report.Verdict = VerdictInconclusive
		report.VerdictReason = "交集区间内没有可对齐周期，无法判定一致性"
		report.InitialStateStatus = InitialStateUnaligned
		report.InputVerification = InputVerifyNone
		return report, nil
	}

	// 校验期初状态对齐（绝不把仅单侧声明或未校验的 --initial-state-file 当作已证明对齐）。
	if err := evaluateInitialStateAlignment(
		&report, onlineMeta, replayMeta, opts.InitialStateHash, times[0],
		onlineEarliestMS, hasOnlineEarliest, replayEarliestMS, hasReplayEarliest,
	); err != nil {
		return CompareReport{}, err
	}

	report.TotalBars = len(times)
	stateDivergedByInput := false
	firstInputDiffBar := ""
	hasFrameDigestAll := true
	hasFactorsAny := false

	for _, ms := range times {
		tsStr := formatMS(ms)
		ob, hasO := onlineMap[ms]
		rb, hasR := replayMap[ms]

		// 1. 交集区间内一侧缺失整根 bar -> 归类为输入不同（实时漏到达或归档补数差异），并标记状态可能分叉。
		if !hasO || !hasR {
			hasFrameDigestAll = false
			reason := "交集区间内 online 缺少该周期记录（仅 replay 存在）"
			if hasO {
				reason = "交集区间内 replay 缺少该周期记录（仅 online 存在）"
			}
			d := BarDiff{
				BarEndMS:     ms,
				BarEndTime:   tsStr,
				Category:     CategoryInputDiff,
				Reason:       reason,
				OnlineStatus: statusOf(ob, hasO),
				ReplayStatus: statusOf(rb, hasR),
				OnlineSkip:   ob.SkipReason,
				ReplaySkip:   rb.SkipReason,
			}
			report.InputDiffBars++
			if report.FirstInputDiffAt == "" {
				report.FirstInputDiffAt = tsStr
			}
			if len(report.InputDiffs) < opts.MaxSamples {
				report.InputDiffs = append(report.InputDiffs, d)
			}
			stateDivergedByInput = true
			if firstInputDiffBar == "" {
				firstInputDiffBar = tsStr
			}
			continue
		}

		// 即使该期被判为 input_diff，也先校验两侧目标权重格式与无重复键，避免非法目标被静默吞掉。
		deltas, err := diffTargets(ob.Targets, rb.Targets, opts.WeightTol)
		if err != nil {
			return CompareReport{}, fmt.Errorf("周期 %s 目标权重校验失败：%w", tsStr, err)
		}

		barVerifyLevel := barInputVerificationLevel(ob, rb, onlineMeta.Factors, replayMeta.Factors)
		if barVerifyLevel != InputVerifyFrameDigest {
			hasFrameDigestAll = false
		}
		if barVerifyLevel != InputVerifyNone {
			hasFactorsAny = true
		}

		// 2. 检验输入语义是否一致（明确的数据到达跳过、输入帧摘要、因子契约指纹）。
		inputReason, ambiguousReason, err := detectInputDiff(ob, rb, onlineMeta.Factors, replayMeta.Factors, opts.StrictRevision, barVerifyLevel)
		if err != nil {
			return CompareReport{}, fmt.Errorf("周期 %s 输入摘要解析失败：%w", tsStr, err)
		}
		if inputReason != "" {
			d := BarDiff{
				BarEndMS:          ms,
				BarEndTime:        tsStr,
				Category:          CategoryInputDiff,
				InputVerification: barVerifyLevel,
				Reason:            inputReason,
				OnlineStatus:      ob.Status,
				ReplayStatus:      rb.Status,
				OnlineSkip:        ob.SkipReason,
				ReplaySkip:        rb.SkipReason,
				TargetDeltas:      deltas,
			}
			report.InputDiffBars++
			if report.FirstInputDiffAt == "" {
				report.FirstInputDiffAt = tsStr
			}
			if len(report.InputDiffs) < opts.MaxSamples {
				report.InputDiffs = append(report.InputDiffs, d)
			}
			// 只要输入不同，即使当期目标恰巧一致，止损参考价/冷却等内部状态也可能已分叉。
			stateDivergedByInput = true
			if firstInputDiffBar == "" {
				firstInputDiffBar = tsStr
			}
			continue
		}

		if ambiguousReason != "" {
			d := BarDiff{
				BarEndMS:          ms,
				BarEndTime:        tsStr,
				Category:          CategoryUnverifiedDiff,
				InputVerification: barVerifyLevel,
				Reason:            ambiguousReason,
				OnlineStatus:      ob.Status,
				ReplayStatus:      rb.Status,
				OnlineSkip:        ob.SkipReason,
				ReplaySkip:        rb.SkipReason,
				TargetDeltas:      deltas,
			}
			report.UnverifiedDiffBars++
			if len(report.UnverifiedDiffs) < opts.MaxSamples {
				report.UnverifiedDiffs = append(report.UnverifiedDiffs, d)
			}
			stateDivergedByInput = true
			if firstInputDiffBar == "" {
				firstInputDiffBar = tsStr
			}
			continue
		}

		// 3. 输入未见差异：逐项比对状态、跳过原因与目标权重（精确十进制口径）。
		statusDiff := ob.Status != rb.Status || ob.SkipReason != rb.SkipReason
		if statusDiff || len(deltas) > 0 {
			reasonParts := []string{}
			if statusDiff {
				reasonParts = append(reasonParts, fmt.Sprintf("状态/跳过原因不同(online=%s/%s vs replay=%s/%s)", ob.Status, ob.SkipReason, rb.Status, rb.SkipReason))
			}
			if len(deltas) > 0 {
				reasonParts = append(reasonParts, fmt.Sprintf("%d 个标的目标权重不一致", len(deltas)))
			}
			reason := strings.Join(reasonParts, "；")
			if barVerifyLevel != InputVerifyFrameDigest {
				reason += "（注：缺少逐期 frame_digest，输入未完整核实，请先排查迟到标的或行情修订）"
			}
			if stateDivergedByInput && !opts.DisableCascade {
				d := BarDiff{
					BarEndMS:          ms,
					BarEndTime:        tsStr,
					Category:          CategoryInputDiffCascade,
					InputVerification: barVerifyLevel,
					Reason:            fmt.Sprintf("位于此前输入/未核实差异(%s)之后，可能为有状态连锁分歧：%s", firstInputDiffBar, reason),
					OnlineStatus:      ob.Status,
					ReplayStatus:      rb.Status,
					OnlineSkip:        ob.SkipReason,
					ReplaySkip:        rb.SkipReason,
					TargetDeltas:      deltas,
				}
				report.InputDiffCascadeBars++
				if len(report.CascadeDiffs) < opts.MaxSamples {
					report.CascadeDiffs = append(report.CascadeDiffs, d)
				}
				continue
			}
			d := BarDiff{
				BarEndMS:          ms,
				BarEndTime:        tsStr,
				Category:          CategoryComputeDiff,
				InputVerification: barVerifyLevel,
				Reason:            reason,
				OnlineStatus:      ob.Status,
				ReplayStatus:      rb.Status,
				OnlineSkip:        ob.SkipReason,
				ReplaySkip:        rb.SkipReason,
				TargetDeltas:      deltas,
			}
			report.ComputeDiffBars++
			if report.FirstComputeDiffAt == "" {
				report.FirstComputeDiffAt = tsStr
			}
			if len(report.ComputeDiffs) < opts.MaxSamples {
				report.ComputeDiffs = append(report.ComputeDiffs, d)
			}
			continue
		}

		// 4. 双侧均以相同原因跳过：单独记为 matched_skipped_bars，不计入 status=ok 有效可比周期。
		if ob.Status == "skipped" && rb.Status == "skipped" {
			report.MatchedSkippedBars++
			continue
		}

		// 5. 目标权重 100% 一致（status=ok）：若双侧均带成交/净值快照，仅在存在成交/持仓簿差时标记为 fill_diff（绝不告警代码缺陷）。
		if fillDetail := detectFillDiff(ob.Fill, rb.Fill, opts.FillTol); fillDetail != "" {
			d := BarDiff{
				BarEndMS:          ms,
				BarEndTime:        tsStr,
				Category:          CategoryFillDiff,
				InputVerification: barVerifyLevel,
				Reason:            "目标权重完全一致，仅成交/持仓簿执行存在差异（滑点、部分成交或费率口径）",
				OnlineStatus:      ob.Status,
				ReplayStatus:      rb.Status,
				FillDetail:        fillDetail,
			}
			report.FillDiffBars++
			if report.FirstFillDiffAt == "" {
				report.FirstFillDiffAt = tsStr
			}
			if len(report.FillDiffs) < opts.MaxSamples {
				report.FillDiffs = append(report.FillDiffs, d)
			}
			continue
		}

		report.MatchedBars++
	}

	switch {
	case hasFrameDigestAll:
		report.InputVerification = InputVerifyFrameDigest
	case hasFactorsAny:
		report.InputVerification = InputVerifyFactorsOnly
		report.Warnings = append(report.Warnings, "当前数据源缺少逐期 frame_digest（仅核对因子契约指纹与跳过原因），无法彻底排除个别标的迟到或历史行情修订")
	default:
		report.InputVerification = InputVerifyNone
		report.Warnings = append(report.Warnings, "当前数据源缺少输入摘要（无 frame_digest 或因子契约指纹），目标差异需人工复核是否源于输入变化")
	}

	report.HasComputeDiff = report.ComputeDiffBars > 0
	comparableOK := report.MatchedBars + report.FillDiffBars
	comparableRatio := float64(comparableOK) / float64(report.TotalBars)
	switch {
	case report.HasComputeDiff:
		report.Verdict = VerdictFailComputeDiff
		report.OK = false
		if report.InputVerification == InputVerifyFrameDigest && report.InitialStateAligned && dslVerifiedEqual {
			report.VerdictReason = fmt.Sprintf("发现 %d 个同输入帧、同期初状态计算差异周期（确定代码缺陷，首现于 %s）", report.ComputeDiffBars, report.FirstComputeDiffAt)
		} else {
			report.VerdictReason = fmt.Sprintf("发现 %d 个目标计算差异周期（首现于 %s；期初状态=%s，输入核实=%s，请先核对期初状态/DSL/输入帧后再定性代码缺陷）",
				report.ComputeDiffBars, report.FirstComputeDiffAt, report.InitialStateStatus, report.InputVerification)
		}
	case report.InputDiffCascadeBars > 0:
		report.Verdict = VerdictInconclusive
		report.OK = false
		report.VerdictReason = fmt.Sprintf("在输入差异(%s)之后存在 %d 个有状态连锁分歧周期，无法证明后续无计算缺陷（请从相同输入/保存期初状态重放复核）", firstInputDiffBar, report.InputDiffCascadeBars)
	case report.UnverifiedDiffBars > 0:
		report.Verdict = VerdictInconclusive
		report.OK = false
		report.VerdictReason = fmt.Sprintf("存在 %d 个输入未核实差异周期，无法判定一致性", report.UnverifiedDiffBars)
	case comparableOK == 0:
		report.Verdict = VerdictInconclusive
		report.OK = false
		report.VerdictReason = fmt.Sprintf("交集区间内没有任何 status=ok 的有效可比周期（同因跳过 %d 期，输入不同 %d 期），无法判定一致性",
			report.MatchedSkippedBars, report.InputDiffBars)
	case report.InputDiffBars > 0 && comparableRatio < opts.MinComparableRatio:
		report.Verdict = VerdictInconclusive
		report.OK = false
		report.VerdictReason = fmt.Sprintf("有效可比周期占比 %.1f%%（%d/%d，输入不同 %d 期，同因跳过 %d 期）低于最低门槛 %.1f%%，无法判定一致性",
			comparableRatio*100, comparableOK, report.TotalBars, report.InputDiffBars, report.MatchedSkippedBars, opts.MinComparableRatio*100)
	default:
		report.Verdict = VerdictPass
		report.OK = true
		details := []string{fmt.Sprintf("完全一致 %d 期", report.MatchedBars)}
		if report.FillDiffBars > 0 {
			details = append(details, fmt.Sprintf("仅成交/净值差异 %d 期不告警", report.FillDiffBars))
		}
		if report.MatchedSkippedBars > 0 {
			details = append(details, fmt.Sprintf("双侧同因跳过 %d 期", report.MatchedSkippedBars))
		}
		if report.InputDiffBars > 0 {
			details = append(details, fmt.Sprintf("输入不同 %d 期（占比 %.1f%%，在可比覆盖率门槛内）", report.InputDiffBars, float64(report.InputDiffBars)/float64(report.TotalBars)*100))
		}
		report.VerdictReason = fmt.Sprintf("通过：零计算差异（%s）", strings.Join(details, "，"))
	}

	return report, nil
}

func indexBarsStrict(side string, bars []BarRecord, fromMS, toMS *int64) (map[int64]BarRecord, int64, int64, error) {
	out := make(map[int64]BarRecord, len(bars))
	var minMS, maxMS int64
	first := true
	for _, b := range bars {
		if !inRange(b.BarEndMS, fromMS, toMS) {
			continue
		}
		if b.Status != "ok" && b.Status != "skipped" {
			return nil, 0, 0, fmt.Errorf("%s 周期 %s 的 status=%q 非法（仅允许 ok 或 skipped）", side, formatMS(b.BarEndMS), b.Status)
		}
		if _, dup := out[b.BarEndMS]; dup {
			return nil, 0, 0, fmt.Errorf("%s 存在重复周期 %s（拒绝静默覆盖）", side, formatMS(b.BarEndMS))
		}
		out[b.BarEndMS] = b
		if first {
			minMS, maxMS, first = b.BarEndMS, b.BarEndMS, false
		} else {
			if b.BarEndMS < minMS {
				minMS = b.BarEndMS
			}
			if b.BarEndMS > maxMS {
				maxMS = b.BarEndMS
			}
		}
	}
	return out, minMS, maxMS, nil
}

func earliestBarMS(bars []BarRecord) (int64, bool) {
	if len(bars) == 0 {
		return 0, false
	}
	minMS := bars[0].BarEndMS
	for _, b := range bars[1:] {
		if b.BarEndMS < minMS {
			minMS = b.BarEndMS
		}
	}
	return minMS, true
}

func evaluateInitialStateAlignment(
	report *CompareReport,
	onlineMeta, replayMeta RunMeta,
	explicitHash string,
	firstComparedMS int64,
	onlineEarliestMS int64, hasOnlineEarliest bool,
	replayEarliestMS int64, hasReplayEarliest bool,
) error {
	oHash := strings.TrimSpace(onlineMeta.InitialStateSHA256)
	rHash := strings.TrimSpace(replayMeta.InitialStateSHA256)
	if oHash != "" && rHash != "" && !strings.EqualFold(oHash, rHash) {
		return fmt.Errorf("期初状态快照哈希不一致：online=%s，replay=%s（比对必须固定同一期初状态）", oHash, rHash)
	}
	if explicitHash != "" {
		if oHash != "" && !strings.EqualFold(oHash, explicitHash) {
			return fmt.Errorf("online 期初状态哈希(%s) 与 --initial-state-file(%s) 不一致", oHash, explicitHash)
		}
		if rHash != "" && !strings.EqualFold(rHash, explicitHash) {
			return fmt.Errorf("replay 期初状态哈希(%s) 与 --initial-state-file(%s) 不一致", rHash, explicitHash)
		}
	}

	// 只有双侧均显式记录且哈希一致，才算已严格验证期初状态对齐。
	if oHash != "" && rHash != "" {
		report.InitialStateAligned = true
		report.InitialStateStatus = InitialStateVerified
		report.InitialStateNote = fmt.Sprintf("双侧期初状态快照哈希一致（%s）", oHash)
		return nil
	}
	if explicitHash != "" {
		// 显式传了 --initial-state-file 但至少一侧元数据未声明 initial_state_sha256：无法由工具自动证明双方确实从该快照起跑。
		report.InitialStateAligned = false
		report.InitialStateStatus = InitialStateUnaligned
		report.InitialStateNote = fmt.Sprintf("已读取 --initial-state-file(%s)，但至少一侧数据源未声明 initial_state_sha256，无法自动核验期初状态一致", explicitHash)
		report.Warnings = append(report.Warnings, report.InitialStateNote)
		return nil
	}
	if oHash != "" || rHash != "" {
		report.InitialStateAligned = false
		report.InitialStateStatus = InitialStateUnaligned
		report.InitialStateNote = "仅单侧声明了 initial_state_sha256，无法核验双侧期初状态一致"
		report.Warnings = append(report.Warnings, report.InitialStateNote)
		return nil
	}

	// 检查比对起点是否晚于任一侧实际首根周期（如通过 --from 切入会话/回放中途，或交集剔除了较早周期）。
	onlineStart := onlineMeta.SessionFirstBarMS
	if onlineStart == 0 && hasOnlineEarliest {
		onlineStart = onlineEarliestMS
	}
	if onlineStart > 0 && firstComparedMS > onlineStart {
		report.InitialStateAligned = false
		report.InitialStateStatus = InitialStateUnaligned
		report.InitialStateNote = fmt.Sprintf("比对起点(%s)晚于 online 首根周期(%s)且未验证期初状态快照，持仓批次/止损/冷却状态可能未对齐",
			formatMS(firstComparedMS), formatMS(onlineStart))
		report.Warnings = append(report.Warnings, report.InitialStateNote)
		return nil
	}
	if hasReplayEarliest && firstComparedMS > replayEarliestMS {
		report.InitialStateAligned = false
		report.InitialStateStatus = InitialStateUnaligned
		report.InitialStateNote = fmt.Sprintf("比对起点(%s)晚于 replay 首根周期(%s)且未验证期初状态快照，持仓批次/止损/冷却状态可能未对齐",
			formatMS(firstComparedMS), formatMS(replayEarliestMS))
		report.Warnings = append(report.Warnings, report.InitialStateNote)
		return nil
	}
	if onlineMeta.WarmedThroughMS > 0 {
		report.InitialStateAligned = false
		report.InitialStateStatus = InitialStateUnaligned
		report.InitialStateNote = fmt.Sprintf("online 会话存在预热推进记录（warmed_through=%s），期初引擎状态非空且未提供 initial_state_sha256 核验",
			formatMS(onlineMeta.WarmedThroughMS))
		report.Warnings = append(report.Warnings, report.InitialStateNote)
		return nil
	}
	if onlineMeta.SessionFirstBarMS > 0 && firstComparedMS == onlineMeta.SessionFirstBarMS {
		report.InitialStateAligned = false
		report.InitialStateStatus = InitialStateAssumedSessionStart
		report.InitialStateNote = fmt.Sprintf("从双侧首根周期(%s)开始比对（注意：若该会话经 carryState 沿用了前序会话状态，则期初并非空状态）", formatMS(firstComparedMS))
		return nil
	}
	report.InitialStateAligned = false
	report.InitialStateStatus = InitialStateUnaligned
	report.InitialStateNote = "双侧均未提供期初状态快照哈希（initial_state_sha256），未能自动验证期初状态一致"
	report.Warnings = append(report.Warnings, report.InitialStateNote)
	return nil
}

func hasViewFactors(views map[string]ViewDigest) bool {
	for _, v := range views {
		if len(v.Factors) > 0 {
			return true
		}
	}
	return false
}

func barInputVerificationLevel(ob, rb BarRecord, onlineMetaFactors, replayMetaFactors map[string]string) InputVerificationLevel {
	if ob.Input != nil && rb.Input != nil &&
		strings.TrimSpace(ob.Input.FrameDigest) != "" &&
		strings.TrimSpace(rb.Input.FrameDigest) != "" {
		return InputVerifyFrameDigest
	}
	hasOnlineFactors := (ob.Input != nil && (hasViewFactors(ob.Input.Views) || len(ob.Input.Factors) > 0)) || len(onlineMetaFactors) > 0
	hasReplayFactors := (rb.Input != nil && (hasViewFactors(rb.Input.Views) || len(rb.Input.Factors) > 0)) || len(replayMetaFactors) > 0
	if hasOnlineFactors && hasReplayFactors {
		return InputVerifyFactorsOnly
	}
	return InputVerifyNone
}

func inRange(ms int64, from, to *int64) bool {
	if from != nil && ms < *from {
		return false
	}
	if to != nil && ms >= *to {
		return false
	}
	return true
}

func formatMS(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func statusOf(b BarRecord, ok bool) string {
	if !ok {
		return "missing"
	}
	return b.Status
}

func detectInputDiff(ob, rb BarRecord, onlineMetaFactors, replayMetaFactors map[string]string, strictRevision bool, verifyLevel InputVerificationLevel) (inputReason, ambiguousReason string, err error) {
	oi, ri := ob.Input, rb.Input
	if oi != nil && ri != nil {
		if oi.Bar != "" && ri.Bar != "" && oi.Bar != ri.Bar {
			return fmt.Sprintf("输入周期不同（online=%s vs replay=%s）", oi.Bar, ri.Bar), "", nil
		}
		if oi.Calendar != "" && ri.Calendar != "" && oi.Calendar != ri.Calendar {
			return fmt.Sprintf("输入日历不同（online=%s vs replay=%s）", oi.Calendar, ri.Calendar), "", nil
		}
		if oi.BarStart != "" && ri.BarStart != "" {
			sameStart, parseErr := sameTimestamp(oi.BarStart, ri.BarStart)
			if parseErr != nil {
				return "", "", parseErr
			}
			if !sameStart {
				return fmt.Sprintf("输入 bar_start 不同（online=%s vs replay=%s）", oi.BarStart, ri.BarStart), "", nil
			}
		}
		if oi.FrameDigest != "" && ri.FrameDigest != "" && !strings.EqualFold(oi.FrameDigest, ri.FrameDigest) {
			return fmt.Sprintf("输入帧内容摘要不同（online=%s vs replay=%s）", oi.FrameDigest, ri.FrameDigest), "", nil
		}
		if len(oi.Factors) > 0 && len(ri.Factors) > 0 {
			if msg := compareFactorMaps(oi.Factors, ri.Factors); msg != "" {
				return msg, "", nil
			}
		}
		if len(oi.Views) > 0 && len(ri.Views) > 0 {
			if msg := compareViewMaps(oi.Views, ri.Views, strictRevision); msg != "" {
				return msg, "", nil
			}
		}
		// 跨形态核验：online 用 views[*].factors（SQLite c_input_json）而 replay 用 input.factors（sim JSONL），或反之。
		if len(oi.Views) > 0 && len(ri.Factors) > 0 {
			if msg := compareViewsAgainstFactors(oi.Views, ri.Factors, true); msg != "" {
				return msg, "", nil
			}
		}
		if len(oi.Factors) > 0 && len(ri.Views) > 0 {
			if msg := compareViewsAgainstFactors(ri.Views, oi.Factors, false); msg != "" {
				return msg, "", nil
			}
		}
	}

	// 交叉核验顶层因子契约指纹（顺序排序保证确定性输出）。
	if len(replayMetaFactors) > 0 {
		if oi != nil && len(oi.Factors) > 0 {
			if msg := compareSharedFactors(oi.Factors, replayMetaFactors); msg != "" {
				return msg, "", nil
			}
		}
		if oi != nil && len(oi.Views) > 0 {
			if msg := compareViewsAgainstFactors(oi.Views, replayMetaFactors, true); msg != "" {
				return msg, "", nil
			}
		}
	}
	if len(onlineMetaFactors) > 0 && len(replayMetaFactors) > 0 {
		if msg := compareSharedFactors(onlineMetaFactors, replayMetaFactors); msg != "" {
			return msg, "", nil
		}
	}
	if ri != nil && len(onlineMetaFactors) > 0 {
		if len(ri.Factors) > 0 {
			if msg := compareSharedFactors(onlineMetaFactors, ri.Factors); msg != "" {
				return msg, "", nil
			}
		}
		if len(ri.Views) > 0 {
			if msg := compareViewsAgainstFactors(ri.Views, onlineMetaFactors, false); msg != "" {
				return msg, "", nil
			}
		}
	}

	// 跳过原因分类：
	//   - 若一侧因明确的数据到达/基础设施/契约原因跳过而另一侧未以相同原因跳过，归类为 input_diff；
	//   - 若涉及 market_failed/no_data/too_many_missing/history_insufficient 且输入未被 frame_digest 证明相同，归类为 unverified_diff。
	if ob.Status != rb.Status || ob.SkipReason != rb.SkipReason {
		if (ob.Status == "skipped" && dataArrivalSkipReasons[ob.SkipReason]) ||
			(rb.Status == "skipped" && dataArrivalSkipReasons[rb.SkipReason]) {
			return fmt.Sprintf("数据到达/契约跳过差异（online=%s/%s vs replay=%s/%s）",
				ob.Status, ob.SkipReason, rb.Status, rb.SkipReason), "", nil
		}
		if verifyLevel != InputVerifyFrameDigest {
			if (ob.Status == "skipped" && ambiguousSkipReasons[ob.SkipReason]) ||
				(rb.Status == "skipped" && ambiguousSkipReasons[rb.SkipReason]) {
				return "", fmt.Sprintf("未核实跳过差异（缺少逐期 frame_digest，可能源于数据缺口或计算逻辑：online=%s/%s vs replay=%s/%s）",
					ob.Status, ob.SkipReason, rb.Status, rb.SkipReason), nil
			}
		}
	}
	return "", "", nil
}

func sameTimestamp(a, b string) (bool, error) {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == b {
		return true, nil
	}
	ta, err := parseFlexibleTime(a)
	if err != nil {
		return false, fmt.Errorf("bar_start %q 格式无效：%w", a, err)
	}
	tb, err := parseFlexibleTime(b)
	if err != nil {
		return false, fmt.Errorf("bar_start %q 格式无效：%w", b, err)
	}
	return ta.Equal(tb), nil
}

func parseFlexibleTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("不支持的时间格式 %q", raw)
}

func compareViewsAgainstFactors(views map[string]ViewDigest, other map[string]string, viewsOnOnline bool) string {
	dsIDs := make([]string, 0, len(views))
	for dsID := range views {
		dsIDs = append(dsIDs, dsID)
	}
	sort.Strings(dsIDs)
	for _, dsID := range dsIDs {
		vf := views[dsID].Factors
		var msg string
		if viewsOnOnline {
			msg = compareSharedFactors(vf, other)
		} else {
			msg = compareSharedFactors(other, vf)
		}
		if msg != "" {
			return fmt.Sprintf("数据集 %s %s", dsID, msg)
		}
	}
	return ""
}

func compareSharedFactors(online, replay map[string]string) string {
	if len(online) == 0 || len(replay) == 0 {
		return ""
	}
	keys := make([]string, 0, len(online))
	for fid := range online {
		keys = append(keys, fid)
	}
	sort.Strings(keys)
	for _, fid := range keys {
		oh := online[fid]
		rh, ok := replay[fid]
		if ok && oh != "" && rh != "" && oh != rh {
			return fmt.Sprintf("因子 %s 契约指纹不同（online=%s vs replay=%s）", fid, oh, rh)
		}
	}
	return ""
}

func compareFactorMaps(a, b map[string]string) string {
	keys := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		if a[k] != b[k] {
			return fmt.Sprintf("因子 %s 契约指纹不同（online=%q vs replay=%q）", k, a[k], b[k])
		}
	}
	return ""
}

func compareViewMaps(a, b map[string]ViewDigest, strictRevision bool) string {
	keys := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, ds := range sorted {
		va, okA := a[ds]
		vb, okB := b[ds]
		if !okA || !okB {
			return fmt.Sprintf("输入数据集集合不同（缺失 %s）", ds)
		}
		if len(va.Factors) > 0 && len(vb.Factors) > 0 {
			if msg := compareFactorMaps(va.Factors, vb.Factors); msg != "" {
				return fmt.Sprintf("数据集 %s %s", ds, msg)
			}
		}
		if strictRevision && va.Revision > 0 && vb.Revision > 0 && va.Revision != vb.Revision {
			return fmt.Sprintf("数据集 %s 输入修订号不同（online=%d vs replay=%d）", ds, va.Revision, vb.Revision)
		}
	}
	return ""
}

type targetKey struct {
	market     string
	instrument string
	pairID     string
}

func diffTargets(online, replay []TargetItem, tol quant.Decimal) ([]TargetDelta, error) {
	type parsedTarget struct {
		item   TargetItem
		weight quant.Decimal
	}
	build := func(side string, items []TargetItem) (map[targetKey]parsedTarget, error) {
		m := make(map[targetKey]parsedTarget, len(items))
		for _, it := range items {
			w, err := quant.Parse(strings.TrimSpace(it.TargetWeight))
			if err != nil {
				return nil, fmt.Errorf("%s 目标 (%s/%s) 权重 %q 非法：%w", side, it.Market, it.InstrumentID, it.TargetWeight, err)
			}
			k := targetKey{
				market:     strings.ToLower(strings.TrimSpace(it.Market)),
				instrument: strings.TrimSpace(it.InstrumentID),
				pairID:     strings.TrimSpace(it.PairID),
			}
			if k.instrument == "" {
				return nil, fmt.Errorf("%s 目标清单包含空的 instrument_id（market=%q）", side, k.market)
			}
			if _, dup := m[k]; dup {
				return nil, fmt.Errorf("%s 目标清单存在重复键 (market=%s, instrument_id=%s, pair_id=%q)", side, k.market, k.instrument, k.pairID)
			}
			m[k] = parsedTarget{item: it, weight: w}
		}
		return m, nil
	}
	om, err := build("online", online)
	if err != nil {
		return nil, err
	}
	rm, err := build("replay", replay)
	if err != nil {
		return nil, err
	}

	keySet := make(map[targetKey]struct{}, len(om)+len(rm))
	for k := range om {
		keySet[k] = struct{}{}
	}
	for k := range rm {
		keySet[k] = struct{}{}
	}
	keys := make([]targetKey, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].market != keys[j].market {
			return keys[i].market < keys[j].market
		}
		if keys[i].instrument != keys[j].instrument {
			return keys[i].instrument < keys[j].instrument
		}
		return keys[i].pairID < keys[j].pairID
	})

	var deltas []TargetDelta
	for _, k := range keys {
		ot, hasO := om[k]
		rt, hasR := rm[k]
		switch {
		case hasO && !hasR:
			deltas = append(deltas, TargetDelta{
				Market: k.market, InstrumentID: k.instrument, PairID: k.pairID,
				Reason: "missing_in_replay", OnlineWeight: ot.weight.String(), OnlineHold: ot.item.Hold,
			})
		case !hasO && hasR:
			deltas = append(deltas, TargetDelta{
				Market: k.market, InstrumentID: k.instrument, PairID: k.pairID,
				Reason: "extra_in_replay", ReplayWeight: rt.weight.String(), ReplayHold: rt.item.Hold,
			})
		default:
			if ot.item.Hold != rt.item.Hold {
				deltas = append(deltas, TargetDelta{
					Market: k.market, InstrumentID: k.instrument, PairID: k.pairID,
					Reason: "hold_mismatch", OnlineWeight: ot.weight.String(), ReplayWeight: rt.weight.String(),
					OnlineHold: ot.item.Hold, ReplayHold: rt.item.Hold,
				})
				continue
			}
			diff := ot.weight.Sub(rt.weight).Abs()
			if diff.Cmp(tol) > 0 {
				deltas = append(deltas, TargetDelta{
					Market: k.market, InstrumentID: k.instrument, PairID: k.pairID,
					Reason: "weight_mismatch", OnlineWeight: ot.weight.String(), ReplayWeight: rt.weight.String(),
					OnlineHold: ot.item.Hold, ReplayHold: rt.item.Hold,
				})
			}
		}
	}
	return deltas, nil
}

func detectFillDiff(a, b *FillSnapshot, tol float64) string {
	if a == nil || b == nil {
		return ""
	}
	var diffs []string
	checkFloat := func(name string, x, y *float64) {
		if x == nil || y == nil {
			return
		}
		if math.IsNaN(*x) && math.IsNaN(*y) {
			return
		}
		if math.IsNaN(*x) || math.IsNaN(*y) || math.Abs(*x-*y) > tol {
			diffs = append(diffs, fmt.Sprintf("%s(online=%.8g vs replay=%.8g)", name, *x, *y))
		}
	}
	checkFloat("equity", a.Equity, b.Equity)
	checkFloat("return", a.Return, b.Return)
	checkFloat("fee", a.Fee, b.Fee)
	checkFloat("turnover", a.Turnover, b.Turnover)
	if a.Positions != nil && b.Positions != nil {
		all := map[string]struct{}{}
		for k := range a.Positions {
			all[k] = struct{}{}
		}
		for k := range b.Positions {
			all[k] = struct{}{}
		}
		keys := make([]string, 0, len(all))
		for k := range all {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if a.Positions[k] != b.Positions[k] {
				diffs = append(diffs, fmt.Sprintf("pos[%s](online=%s vs replay=%s)", k, a.Positions[k], b.Positions[k]))
				if len(diffs) >= 4 {
					break
				}
			}
		}
	}
	return strings.Join(diffs, ", ")
}
