package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

const (
	exitOK           = 0
	exitRuntimeErr   = 1
	exitComputeDiff  = 3 // 规避 Go 运行时 panic 固定退出码 2
	exitInconclusive = 4 // 存在无交集、无有效可比周期、输入连锁或未核实差异，无法判定 PASS
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("targetdiff", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		onlineDB              string
		instanceID            string
		sessionID             string
		onlineJSONL           string
		replayDB              string
		replayID              string
		replayJSONL           string
		onlineFills           string
		replayFills           string
		initialStateFile      string
		fromRaw               string
		toRaw                 string
		weightTolRaw          string
		fillTol               float64
		strictRevision        bool
		allowDSLMismatch      bool
		allowIncompleteReplay bool
		disableCascade        bool
		minComparableRatio    float64
		maxSamples            int
		asJSON                bool
	)

	fs.StringVar(&onlineDB, "online-db", "", "线上/模拟盘 strategy.db 路径（只读打开，配合 --instance-id 与 --session-id）")
	fs.StringVar(&instanceID, "instance-id", "", "线上策略实例 ID")
	fs.StringVar(&sessionID, "session-id", "", "线上策略会话 ID")
	fs.StringVar(&onlineJSONL, "online-jsonl", "", "线上/模拟盘逐期目标 JSONL/JSON 文件（与 --online-db 二选一）")
	fs.StringVar(&replayDB, "replay-db", "", "回放 strategy.db 路径（只读打开，配合 --replay-id；省略且指定了 --online-db 时复用 --online-db）")
	fs.StringVar(&replayID, "replay-id", "", "回放任务 ID")
	fs.StringVar(&replayJSONL, "replay-jsonl", "", "strategycore/sim 或回放导出的逐期目标 JSONL/JSON 文件（与 --replay-db/--replay-id 二选一）")
	fs.StringVar(&onlineFills, "online-fills", "", "可选：线上/模拟盘成交或净值快照 JSONL（仅用于归类 fill_diff，不触发代码缺陷告警）")
	fs.StringVar(&replayFills, "replay-fills", "", "可选：回放理论成交或净值快照 JSONL（仅用于归类 fill_diff）")
	fs.StringVar(&initialStateFile, "initial-state-file", "", "可选：已保存的共享期初状态快照 JSON 文件（用于与双侧 initial_state_sha256 交叉校验）")
	fs.StringVar(&fromRaw, "from", "", "比对起点（含，RFC3339 或 UTC YYYY-MM-DD）")
	fs.StringVar(&toRaw, "to", "", "比对终点（不含，RFC3339 或 UTC YYYY-MM-DD）")
	fs.StringVar(&weightTolRaw, "weight-tol", "0", "目标权重精确十进制容差（默认 0，即逐位一致）")
	fs.Float64Var(&fillTol, "fill-tol", 1e-9, "成交/净值差异判定阈值（仅影响 fill_diff 统计）")
	fs.BoolVar(&strictRevision, "strict-revision", false, "严格比较 views[*].revision 修订号差异（归类为 input_diff）")
	fs.BoolVar(&allowDSLMismatch, "allow-dsl-mismatch", false, "允许在 DSL 哈希不同时继续比对并记告警")
	fs.BoolVar(&allowIncompleteReplay, "allow-incomplete-replay", false, "允许比对状态非 succeeded 的回放任务")
	fs.BoolVar(&disableCascade, "no-cascade", false, "关闭输入差异后的有状态连锁归类（将每期独立按当期输入分类）")
	fs.Float64Var(&minComparableRatio, "min-comparable-ratio", 0.8, "存在 input_diff 时，要求 status=ok 有效可比周期占交集总周期的最低比例，范围 (0, 1]（低于则判 inconclusive）")
	fs.IntVar(&maxSamples, "max-samples", 20, "每类差异在报告中保留的最大样本条数")
	fs.BoolVar(&asJSON, "json", false, "以 JSON 格式输出结构化比对报告")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitRuntimeErr
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "错误：不支持多余的位置参数：%s\n", strings.Join(fs.Args(), " "))
		return exitRuntimeErr
	}

	report, err := execute(cliConfig{
		onlineDB:              onlineDB,
		instanceID:            instanceID,
		sessionID:             sessionID,
		onlineJSONL:           onlineJSONL,
		replayDB:              replayDB,
		replayID:              replayID,
		replayJSONL:           replayJSONL,
		onlineFills:           onlineFills,
		replayFills:           replayFills,
		initialStateFile:      initialStateFile,
		fromRaw:               fromRaw,
		toRaw:                 toRaw,
		weightTolRaw:          weightTolRaw,
		fillTol:               fillTol,
		strictRevision:        strictRevision,
		allowDSLMismatch:      allowDSLMismatch,
		allowIncompleteReplay: allowIncompleteReplay,
		disableCascade:        disableCascade,
		minComparableRatio:    minComparableRatio,
		maxSamples:            maxSamples,
	})
	if err != nil {
		fmt.Fprintf(stderr, "错误：%v\n", err)
		return exitRuntimeErr
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(stderr, "编码 JSON 报告失败：%v\n", err)
			return exitRuntimeErr
		}
	} else {
		printHumanReport(stdout, report)
	}

	switch report.Verdict {
	case VerdictFailComputeDiff:
		return exitComputeDiff
	case VerdictInconclusive:
		return exitInconclusive
	default:
		return exitOK
	}
}

type cliConfig struct {
	onlineDB              string
	instanceID            string
	sessionID             string
	onlineJSONL           string
	replayDB              string
	replayID              string
	replayJSONL           string
	onlineFills           string
	replayFills           string
	initialStateFile      string
	fromRaw               string
	toRaw                 string
	weightTolRaw          string
	fillTol               float64
	strictRevision        bool
	allowDSLMismatch      bool
	allowIncompleteReplay bool
	disableCascade        bool
	minComparableRatio    float64
	maxSamples            int
}

func execute(cfg cliConfig) (CompareReport, error) {
	hasOnlineDB := strings.TrimSpace(cfg.onlineDB) != ""
	hasOnlineFile := strings.TrimSpace(cfg.onlineJSONL) != ""
	if hasOnlineDB == hasOnlineFile {
		return CompareReport{}, fmt.Errorf("必须二选一指定 --online-db 或 --online-jsonl")
	}

	hasReplayFile := strings.TrimSpace(cfg.replayJSONL) != ""
	replayDB := strings.TrimSpace(cfg.replayDB)
	if !hasReplayFile && replayDB == "" && strings.TrimSpace(cfg.replayID) != "" && hasOnlineDB {
		replayDB = strings.TrimSpace(cfg.onlineDB)
	}
	hasReplayDB := replayDB != "" || strings.TrimSpace(cfg.replayID) != ""
	if hasReplayDB == hasReplayFile {
		return CompareReport{}, fmt.Errorf("必须二选一指定 --replay-id（配合 --replay-db/--online-db）或 --replay-jsonl")
	}
	if hasReplayDB && replayDB == "" {
		return CompareReport{}, fmt.Errorf("使用 --replay-id 且未指定 --online-db 时必须显式提供 --replay-db")
	}

	weightTol, err := quant.Parse(strings.TrimSpace(cfg.weightTolRaw))
	if err != nil {
		return CompareReport{}, fmt.Errorf("--weight-tol 无效：%w", err)
	}
	if weightTol.Cmp(quant.Decimal{}) < 0 {
		return CompareReport{}, fmt.Errorf("--weight-tol 不能为负数")
	}
	if math.IsNaN(cfg.fillTol) || math.IsInf(cfg.fillTol, 0) || cfg.fillTol < 0 {
		return CompareReport{}, fmt.Errorf("--fill-tol 必须为非负有限数")
	}
	if math.IsNaN(cfg.minComparableRatio) || math.IsInf(cfg.minComparableRatio, 0) || cfg.minComparableRatio <= 0 || cfg.minComparableRatio > 1 {
		return CompareReport{}, fmt.Errorf("--min-comparable-ratio 必须在 (0, 1] 范围内")
	}
	if cfg.maxSamples <= 0 {
		return CompareReport{}, fmt.Errorf("--max-samples 必须大于 0")
	}

	fromMS, err := parseOptionalFlagTime("--from", cfg.fromRaw)
	if err != nil {
		return CompareReport{}, err
	}
	toMS, err := parseOptionalFlagTime("--to", cfg.toRaw)
	if err != nil {
		return CompareReport{}, err
	}
	if fromMS != nil && toMS != nil && *toMS <= *fromMS {
		return CompareReport{}, fmt.Errorf("--to 必须晚于 --from")
	}

	var initHash string
	if p := strings.TrimSpace(cfg.initialStateFile); p != "" {
		raw, err := os.ReadFile(p)
		if err != nil {
			return CompareReport{}, fmt.Errorf("读取 --initial-state-file 失败：%w", err)
		}
		initHash, err = CanonicalJSONHash(raw)
		if err != nil {
			return CompareReport{}, err
		}
	}

	var onlineMeta RunMeta
	var onlineBars []BarRecord
	if hasOnlineDB {
		onlineMeta, onlineBars, err = LoadOnlineSQLite(cfg.onlineDB, cfg.instanceID, cfg.sessionID)
	} else {
		onlineMeta, onlineBars, err = LoadBarsJSONL(cfg.onlineJSONL)
	}
	if err != nil {
		return CompareReport{}, err
	}

	var replayMeta RunMeta
	var replayBars []BarRecord
	if hasReplayFile {
		replayMeta, replayBars, err = LoadBarsJSONL(cfg.replayJSONL)
	} else {
		replayMeta, replayBars, err = LoadReplaySQLite(replayDB, cfg.replayID)
	}
	if err != nil {
		return CompareReport{}, err
	}

	if p := strings.TrimSpace(cfg.onlineFills); p != "" {
		if err := AttachFillsJSONL(p, onlineBars); err != nil {
			return CompareReport{}, err
		}
	}
	if p := strings.TrimSpace(cfg.replayFills); p != "" {
		if err := AttachFillsJSONL(p, replayBars); err != nil {
			return CompareReport{}, err
		}
	}

	return Compare(onlineMeta, onlineBars, replayMeta, replayBars, CompareOptions{
		FromMS:                fromMS,
		ToMS:                  toMS,
		WeightTol:             weightTol,
		FillTol:               cfg.fillTol,
		StrictRevision:        cfg.strictRevision,
		AllowDSLMismatch:      cfg.allowDSLMismatch,
		AllowIncompleteReplay: cfg.allowIncompleteReplay,
		DisableCascade:        cfg.disableCascade,
		InitialStateHash:      initHash,
		MinComparableRatio:    cfg.minComparableRatio,
		MaxSamples:            cfg.maxSamples,
	})
}

func parseOptionalFlagTime(name, raw string) (*int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := parseFlexibleTime(raw)
	if err != nil {
		return nil, fmt.Errorf("%s 时间格式无效：%q（支持 RFC3339 或 UTC YYYY-MM-DD）", name, raw)
	}
	ms := t.UnixMilli()
	return &ms, nil
}

func printHumanReport(w io.Writer, r CompareReport) {
	fmt.Fprintf(w, "=== 目标级比对结论：%s（%s）===\n", r.Verdict, r.VerdictReason)
	fmt.Fprintf(w, "Online  : %s (instance=%s, session=%s, dsl=%s)\n", r.OnlineMeta.Source, r.OnlineMeta.InstanceID, r.OnlineMeta.SessionID, r.OnlineMeta.DSLHash)
	fmt.Fprintf(w, "Replay  : %s (replay=%s, status=%s, dsl=%s)\n", r.ReplayMeta.Source, r.ReplayMeta.ReplayID, r.ReplayMeta.ReplayStatus, r.ReplayMeta.DSLHash)
	if r.OverlapFrom != "" {
		fmt.Fprintf(w, "交集区间: [%s, %s]（交集外周期：online=%d, replay=%d）\n", r.OverlapFrom, r.OverlapTo, r.OutOfOverlapOnlineBars, r.OutOfOverlapReplayBars)
	}
	fmt.Fprintf(w, "期初状态: %s（aligned=%v；%s）\n", r.InitialStateStatus, r.InitialStateAligned, r.InitialStateNote)
	fmt.Fprintf(w, "输入核实: %s\n", r.InputVerification)
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "告警    : %s\n", warn)
	}
	fmt.Fprintf(w, "交集周期: %d | 完全一致(ok): %d | 同因跳过: %d | 输入不同: %d | 输入连锁: %d | 未核实差异: %d | 计算不同: %d | 成交不同(不告警): %d\n",
		r.TotalBars, r.MatchedBars, r.MatchedSkippedBars, r.InputDiffBars, r.InputDiffCascadeBars, r.UnverifiedDiffBars, r.ComputeDiffBars, r.FillDiffBars)

	if len(r.ComputeDiffs) > 0 {
		fmt.Fprintln(w, "\n[计算不同样本]")
		for _, d := range r.ComputeDiffs {
			fmt.Fprintf(w, "  - %s | %s\n", d.BarEndTime, d.Reason)
			for _, td := range d.TargetDeltas {
				fmt.Fprintf(w, "      %s/%s pair=%q reason=%s online=%s(hold=%v) replay=%s(hold=%v)\n",
					td.Market, td.InstrumentID, td.PairID, td.Reason, td.OnlineWeight, td.OnlineHold, td.ReplayWeight, td.ReplayHold)
			}
		}
	}
	if len(r.InputDiffs) > 0 {
		fmt.Fprintln(w, "\n[输入不同样本]")
		for _, d := range r.InputDiffs {
			fmt.Fprintf(w, "  - %s | %s\n", d.BarEndTime, d.Reason)
		}
	}
	if len(r.CascadeDiffs) > 0 {
		fmt.Fprintln(w, "\n[输入差异后的有状态连锁样本]")
		for _, d := range r.CascadeDiffs {
			fmt.Fprintf(w, "  - %s | %s\n", d.BarEndTime, d.Reason)
		}
	}
	if len(r.UnverifiedDiffs) > 0 {
		fmt.Fprintln(w, "\n[输入未核实差异样本]")
		for _, d := range r.UnverifiedDiffs {
			fmt.Fprintf(w, "  - %s | %s\n", d.BarEndTime, d.Reason)
		}
	}
	if len(r.FillDiffs) > 0 {
		fmt.Fprintln(w, "\n[成交不同样本（仅参考，不触发代码缺陷告警）]")
		for _, d := range r.FillDiffs {
			fmt.Fprintf(w, "  - %s | %s\n", d.BarEndTime, d.FillDetail)
		}
	}
}
