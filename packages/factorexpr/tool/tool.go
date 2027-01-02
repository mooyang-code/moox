// Package tool 提供因子表达式离线工具的核心实现（functions、check、eval、inspect、report、stress），
// 供独立命令 packages/factorexpr/cmd/factorexpr 与 moox-cli factor local 共用，纯 Go 无 CGO 依赖。
package tool

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/frequency"
)

// Run 按命令行参数执行 functions、check、eval、inspect、report 或 stress。
func Run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("用法：factorexpr functions|check|eval|inspect|report|stress [参数]")
	}
	switch args[0] {
	case "functions":
		return RunFunctionsArgs(args[1:], out)
	case "check":
		return RunCheckArgs(args[1:], out)
	case "eval":
		return RunEvalArgs(args[1:], out)
	case "inspect":
		return RunInspectArgs(args[1:], out)
	case "report":
		return RunReportArgs(args[1:], out)
	case "stress":
		return RunStressArgs(args[1:], out)
	default:
		return fmt.Errorf("未知子命令 %q（functions、check、eval、inspect、report、stress）", args[0])
	}
}

type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			*l = append(*l, item)
		}
	}
	return nil
}

// ---------------------------------------------------------------- functions

type ArgInfo struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Min      *float64 `json:"min,omitempty"`
	Max      *float64 `json:"max,omitempty"`
	Optional bool     `json:"optional,omitempty"`
	Default  *float64 `json:"default,omitempty"`
	// Variadic 大于 0 表示变参：这个参数可以重复写 1～Variadic 次（可选时也可以不写）。
	Variadic int `json:"variadic,omitempty"`
}

type FunctionInfo struct {
	Name     string `json:"name"`
	Category string `json:"category"`
	// Broadcast 为真表示聚合广播类截面函数：统计量写给截面每一行（category 仍是 cross_section）。
	Broadcast bool      `json:"broadcast,omitempty"`
	Args      []ArgInfo `json:"args"`
	Result    string    `json:"result"`
	Lookback  string    `json:"lookback"`
	Doc       string    `json:"doc"`
	Example   string    `json:"example"`
}

type FunctionsOptions struct {
	JSON     bool
	Markdown bool
}

// DescribeFunctions 与控制台的函数参考（ListFactorFunctions）同源：都来自 factorexpr.FunctionDocs。
func DescribeFunctions() []FunctionInfo {
	var infos []FunctionInfo
	for _, doc := range factorexpr.FunctionDocs() {
		info := FunctionInfo{Name: doc.Name, Category: doc.Category, Broadcast: doc.Broadcast, Result: doc.Result, Lookback: doc.Lookback,
			Doc: doc.Doc, Example: doc.Example}
		for _, arg := range doc.Args {
			a := ArgInfo{Name: arg.Name, Kind: arg.Kind, Optional: arg.Optional, Variadic: arg.Variadic}
			if arg.Kind == "window" || arg.Kind == "integer" || arg.Kind == "constant" {
				lo, hi := arg.Min, arg.Max
				a.Min, a.Max = &lo, &hi
			}
			if arg.Optional && arg.Variadic == 0 {
				d := arg.Default
				a.Default = &d
			}
			info.Args = append(info.Args, a)
		}
		infos = append(infos, info)
	}
	return infos
}

func RunFunctionsArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("functions", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "输出 JSON")
	asMarkdown := fs.Bool("markdown", false, "输出 Markdown 表格（skills/moox/references/factor-dsl.md 的函数清单由它生成）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return RunFunctions(FunctionsOptions{JSON: *asJSON, Markdown: *asMarkdown}, out)
}

func RunFunctions(opts FunctionsOptions, out io.Writer) error {
	if opts.JSON && opts.Markdown {
		return errors.New("--json 与 --markdown 只能选一个")
	}
	infos := DescribeFunctions()
	if opts.JSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(infos)
	}
	if opts.Markdown {
		return writeMarkdown(out, infos)
	}
	for _, info := range infos {
		var parts []string
		for _, a := range info.Args {
			part := a.Name + ":" + a.Kind
			if a.Min != nil {
				part += fmt.Sprintf("[%g,%g]", *a.Min, *a.Max)
			}
			switch {
			case a.Variadic > 0:
				part += fmt.Sprintf("×%d～%d", variadicMin(a), a.Variadic)
			case a.Optional:
				part += fmt.Sprintf("=%g", *a.Default)
			}
			parts = append(parts, part)
		}
		category := info.Category
		if info.Broadcast {
			category += "/broadcast"
		}
		fmt.Fprintf(out, "%-19s %-23s (%s) 回看 %s；%s；例：%s\n", info.Name, category, strings.Join(parts, ", "), info.Lookback, info.Doc, info.Example)
	}
	return nil
}

// variadicMin 是变参最少要写的个数：可选时为 0，否则为 1。
func variadicMin(a ArgInfo) int {
	if a.Optional {
		return 0
	}
	return 1
}

var categoryNames = map[string]string{"elementwise": "逐元素", "timeseries": "时序", "cross_section": "截面"}

var argKindNames = map[string]string{
	"series": "序列", "bool": "布尔", "bool_series": "布尔序列", "window": "常量", "integer": "常量", "constant": "常量",
	"subject": "标的字符串", "group": "分组键序列",
}

// writeMarkdown 输出函数清单的 Markdown 表格：类别、函数、参数、回看、说明。
func writeMarkdown(out io.Writer, infos []FunctionInfo) error {
	escape := func(text string) string { return strings.ReplaceAll(text, "|", "\\|") }
	if _, err := fmt.Fprintln(out, "| 类别 | 函数 | 参数 | 回看 | 说明 |\n| --- | --- | --- | --- | --- |"); err != nil {
		return err
	}
	for _, info := range infos {
		category := categoryNames[info.Category]
		if info.Broadcast {
			category += "（聚合广播）"
		}
		parts := make([]string, 0, len(info.Args))
		for _, a := range info.Args {
			var notes []string
			if kind := argKindNames[a.Kind]; kind != "" {
				if a.Min != nil {
					kind += fmt.Sprintf(" %g～%g", *a.Min, *a.Max)
				}
				notes = append(notes, kind)
			}
			switch {
			case a.Variadic > 0:
				notes = append(notes, fmt.Sprintf("变参，%d～%d 个", variadicMin(a), a.Variadic))
			case a.Optional:
				notes = append(notes, fmt.Sprintf("可选，默认 %g", *a.Default))
			}
			part := a.Name
			if len(notes) > 0 {
				part += "（" + strings.Join(notes, "，") + "）"
			}
			parts = append(parts, part)
		}
		if _, err := fmt.Fprintf(out, "| %s | `%s` | %s | %s | %s |\n", category, info.Name, escape(strings.Join(parts, "、")),
			escape(info.Lookback), escape(info.Doc)); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- 因子库

// libraryEntry 与 modules/factor/factors/*.yaml 的格式相同：[{factor_id, name, category_id, category_name, spec, allow_partial_universe}]；
// 分类只用于入库，离线工具读入后忽略。
type libraryEntry struct {
	FactorID             string `yaml:"factor_id"`
	Name                 string `yaml:"name"`
	CategoryID           string `yaml:"category_id"`
	CategoryName         string `yaml:"category_name"`
	Spec                 string `yaml:"spec"`
	AllowPartialUniverse bool   `yaml:"allow_partial_universe"`
}

func readLibrary(path string) ([]libraryEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var entries []libraryEntry
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("解析因子库 %s：%w", path, err)
	}
	seen := map[string]bool{}
	for i, entry := range entries {
		if strings.TrimSpace(entry.FactorID) == "" || strings.TrimSpace(entry.Name) == "" || strings.TrimSpace(entry.Spec) == "" {
			return nil, fmt.Errorf("因子库 %s 第 %d 项缺少 factor_id、name 或 spec", path, i+1)
		}
		if seen[entry.FactorID] {
			return nil, fmt.Errorf("因子库 %s 重复定义 %s", path, entry.FactorID)
		}
		seen[entry.FactorID] = true
	}
	return entries, nil
}

func selectEntries(entries []libraryEntry, ids []string) ([]libraryEntry, error) {
	if len(ids) == 0 {
		return entries, nil
	}
	byID := map[string]libraryEntry{}
	for _, entry := range entries {
		byID[entry.FactorID] = entry
	}
	var selected []libraryEntry
	for _, id := range ids {
		entry, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("因子库里没有 %s", id)
		}
		selected = append(selected, entry)
	}
	return selected, nil
}

// ---------------------------------------------------------------- check

type CheckError struct {
	Path    string `json:"path,omitempty"`
	DocLine int    `json:"doc_line,omitempty"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Message string `json:"message"`
}

type ParamInfo struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	Default float64 `json:"default"`
}

type CheckResult struct {
	FactorID     string   `json:"factor_id"`
	OK           bool     `json:"ok"`
	FactorType   string   `json:"factor_type,omitempty"`
	InputColumns []string `json:"input_columns,omitempty"`
	Outputs      []string `json:"outputs,omitempty"`
	Lookback     int      `json:"lookback,omitempty"`
	// OutputLookbacks 是每个输出列自己的回看；Lookback 是其中的最大值，也是引擎做空洞检查用的窗口。
	OutputLookbacks map[string]int `json:"output_lookbacks,omitempty"`
	// CrossSectionPoints 是计算一个目标时刻要算的截面个数之和（各截面算子的需求区间长度之和），用来估算时序套截面的计算量。
	CrossSectionPoints int `json:"cross_section_points,omitempty"`
	// CrossSectionHistory 是写了 cross_section_history: observed 时的取值；不写或写 current 时省略。
	CrossSectionHistory string `json:"cross_section_history,omitempty"`
	// Params 是可调参数的声明：类型、范围与默认值。
	Params    []ParamInfo `json:"params,omitempty"`
	Canonical string      `json:"canonical,omitempty"`
	Error     *CheckError `json:"error,omitempty"`
}

type CheckOptions struct {
	Library   string
	FactorIDs []string
}

func RunCheckArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	library := fs.String("library", "", "YAML 因子库文件（[{factor_id, name, spec}]）")
	var ids listFlag
	fs.Var(&ids, "factor-id", "只检查这些因子（可重复或逗号分隔）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return RunCheck(CheckOptions{Library: *library, FactorIDs: ids}, out)
}

func RunCheck(opts CheckOptions, out io.Writer) error {
	if strings.TrimSpace(opts.Library) == "" {
		return errors.New("--library 必填")
	}
	entries, err := readLibrary(opts.Library)
	if err != nil {
		return err
	}
	if entries, err = selectEntries(entries, opts.FactorIDs); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	failed := 0
	for _, entry := range entries {
		result := CheckResult{FactorID: entry.FactorID}
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			failed++
			result.Error = &CheckError{Message: err.Error()}
			var fe *factorexpr.Error
			if errors.As(err, &fe) {
				result.Error = &CheckError{Path: fe.Path, DocLine: fe.DocLine, Line: fe.Line, Column: fe.Column, Message: fe.Error()}
			}
		} else {
			result.OK = true
			result.FactorType = string(factor.Type)
			result.InputColumns = factor.InputColumns
			result.Outputs = factor.OutputNamesFor(entry.FactorID)
			result.Lookback = factor.Lookback
			result.CrossSectionPoints = factor.CrossSectionPoints()
			if factor.ObservedHistory() {
				result.CrossSectionHistory = factorexpr.CrossSectionObserved
			}
			result.OutputLookbacks = map[string]int{}
			for i, output := range factor.Outputs {
				result.OutputLookbacks[result.Outputs[i]] = max(output.Root.Lookback, 1)
			}
			for _, param := range factor.Params {
				result.Params = append(result.Params, ParamInfo{Name: param.Name, Type: string(param.Type), Min: param.Min,
					Max: param.Max, Default: param.Default})
			}
			result.Canonical = factor.CanonicalText()
		}
		if err := encoder.Encode(result); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d 个因子编译失败", failed)
	}
	return nil
}

// ---------------------------------------------------------------- eval

func parseTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
		if at, err := time.Parse(layout, raw); err == nil {
			return at.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间 %q（用 RFC3339）", raw)
}

// parseEvalFrequency 与因子模块（modules/factor/internal/domain.ParseFrequency）一致：
// 接受 1m～1d 内的规范频率（如 1m、2m、5m、15m、30m、45m、1h、2h、4h、1d 以及日内 K 线偏移如 1h@15m、4h@2h）。
func parseEvalFrequency(raw string) (frequency.Bar, error) {
	value := strings.TrimSpace(raw)
	if !frequency.IsCanonicalBar(value) {
		return frequency.Bar{}, fmt.Errorf("--freq 只支持 1m～1d 内的规范频率（整除一天的 <N>m/<N>h、1d 或日内偏移 <周期>@<偏移>，例如 1m、5m、15m、30m、45m、1h、1h@15m、4h、1d），得到 %q", raw)
	}
	bar, err := frequency.ParseBar(value)
	if err != nil {
		return frequency.Bar{}, fmt.Errorf("--freq 只支持 1m～1d 内的规范频率（整除一天的 <N>m/<N>h、1d 或日内偏移 <周期>@<偏移>），得到 %q", raw)
	}
	duration := bar.Base.Duration()
	if duration < time.Minute || duration > 24*time.Hour {
		return frequency.Bar{}, fmt.Errorf("--freq 只支持 1m～1d 内的规范频率（整除一天的 <N>m/<N>h、1d 或日内偏移 <周期>@<偏移>），得到 %q", raw)
	}
	return bar, nil
}

// barGrid 返回从最早到最晚按 bar 等距的时间网格（与连续市场引擎一致）。
// 生成网格前校验首行时间是否对齐到 bar（含偏移，例如 1h@15m 首行必须落在 xx:15）。
func barGrid(rows []barDataRow, bar frequency.Bar) ([]time.Time, error) {
	first, last := rows[0].time, rows[0].time
	for _, row := range rows {
		if row.time.Before(first) {
			first = row.time
		}
		if row.time.After(last) {
			last = row.time
		}
	}
	if !bar.Aligned(first) {
		return nil, fmt.Errorf("首行时刻 %s 未按频率 %s 对齐", first.Format(time.RFC3339Nano), bar)
	}
	freq := bar.Base.Duration()
	if count := last.Sub(first)/freq + 1; count > 10_000_000 {
		return nil, errors.New("网格超过一千万个时刻，请缩小数据范围")
	}
	for _, row := range rows {
		if row.time.Sub(first)%freq != 0 {
			return nil, fmt.Errorf("时刻 %s 不在以 %s 为起点、步长 %s 的网格上", row.time.Format(time.RFC3339), first.Format(time.RFC3339), freq)
		}
	}
	var times []time.Time
	for at := first; !at.After(last); at = at.Add(freq) {
		times = append(times, at)
	}
	return times, nil
}

// observedBarTimes 按输入数据实际出现的全部时刻去重升序排列（用于股票日线/分时等含休市跳空的交易时段序列）。
func observedBarTimes(rows []barDataRow) []time.Time {
	seen := make(map[int64]time.Time, len(rows))
	for _, row := range rows {
		seen[row.time.UnixNano()] = row.time
	}
	times := make([]time.Time, 0, len(seen))
	for _, at := range seen {
		times = append(times, at)
	}
	slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
	return times
}

// gapMask 是关闭缺期填充（--no-fill-gaps）时的旧空洞屏蔽：因子在某标的某时刻的回看窗口（从该标的第一根 K 线起算）里，
// 该标的任一序列缺了 K 线，这个因子在该标的该时刻的全部输出都屏蔽。默认 --fill-gaps 模式下已对齐生产填充规则，不走屏蔽。
func gapMask(panel *exec.Panel, lookbacks map[string]int, pad, length int) map[string]map[exec.SeriesKey]map[int]bool {
	series := panel.Series()
	firstOf := map[exec.SeriesKey]int{}
	prefix := make([][]int, len(series))
	for s, key := range series {
		prefix[s] = make([]int, length+1)
		for t := 0; t < length; t++ {
			present := 0
			if panel.Present(s, t+pad) {
				present = 1
				if first, ok := firstOf[key]; !ok || t < first {
					firstOf[key] = t
				}
			}
			prefix[s][t+1] = prefix[s][t] + present
		}
	}
	masked := map[string]map[exec.SeriesKey]map[int]bool{}
	for factorID, lookback := range lookbacks {
		masked[factorID] = map[exec.SeriesKey]map[int]bool{}
		for s, key := range series {
			first, ok := firstOf[key]
			if !ok {
				continue
			}
			for t := first; t < length; t++ {
				lo := max(t-lookback+1, first)
				if prefix[s][t+1]-prefix[s][lo] != t-lo+1 {
					if masked[factorID][key] == nil {
						masked[factorID][key] = map[int]bool{}
					}
					masked[factorID][key][t] = true
				}
			}
		}
	}
	return masked
}

type EvalOptions struct {
	Library      string
	Input        string
	DatasetID    string
	Bar          string
	Output       string
	Freq         string
	From         string
	To           string
	Workers      int
	FactorIDs    []string
	Params       []string
	ObservedGrid bool
	// NoFillGaps 为假（默认）时按生产 seriesstore 规则填充单标的内部缺期并支持虚拟列 is_filled；为真时退回旧空洞屏蔽模式。
	NoFillGaps bool
}

func RunEvalArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	library := fs.String("library", "", "YAML 因子库文件")
	input := fs.String("input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录")
	datasetID := fs.String("dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	bar := fs.String("bar", "", "研究快照频率（--input 为多频率快照目录时必填，可替代 --freq）")
	output := fs.String("output", "", "输出 CSV（默认标准输出）")
	freqText := fs.String("freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移，如 1m、5m、15m、30m、45m、1h、1h@15m、4h、1d；非快照输入必填）")
	from := fs.String("from", "", "起始输入数据时间（含，RFC3339 或 UTC 日期；按原始行过滤，需自行预留回看期）")
	to := fs.String("to", "", "结束数据时间（不含，RFC3339 或 UTC 日期）")
	workers := fs.Int("workers", 4, "并行度")
	observedGrid := fs.Bool("observed-grid", false, "按输入数据实际出现的交易时刻建网格（适用于含周末/休市跳空的股票序列）")
	fillGaps := fs.Bool("fill-gaps", true, "按生产 seriesstore 规则（prev_close/zero/prev）填充单标的内部缺期并支持 is_filled（默认开启）")
	noFillGaps := fs.Bool("no-fill-gaps", false, "关闭缺期填充，保留旧的回看窗口空洞屏蔽模式")
	var ids, paramFlags listFlag
	fs.Var(&ids, "factor-id", "要试算的因子（可重复或逗号分隔，必填）")
	fs.Var(&paramFlags, "param", "参数取值 因子ID.参数名=值（可重复或逗号分隔），对全部标的生效；没给的参数用默认值")
	if err := fs.Parse(args); err != nil {
		return err
	}
	fillGapsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "fill-gaps" {
			fillGapsSet = true
		}
	})
	if fillGapsSet && *fillGaps && *noFillGaps {
		return errors.New("--fill-gaps 与 --no-fill-gaps 不能同时冲突指定")
	}
	return RunEval(EvalOptions{
		Library:      *library,
		Input:        *input,
		DatasetID:    *datasetID,
		Bar:          *bar,
		Output:       *output,
		Freq:         *freqText,
		From:         *from,
		To:           *to,
		Workers:      *workers,
		FactorIDs:    ids,
		Params:       paramFlags,
		ObservedGrid: *observedGrid,
		NoFillGaps:   *noFillGaps || !*fillGaps,
	}, out)
}

func programInputForFactor(factorID string, factor *factorexpr.Factor) factorexpr.ProgramInput {
	in := factorexpr.ProgramInput{FactorID: factorID, Factor: factor, Universe: panel.UniverseCurrent}
	if factor != nil && factor.ObservedHistory() {
		in.Universe = panel.UniverseObserved
	}
	return in
}

func presentOnlyUniverses(inputs []factorexpr.ProgramInput) map[string]bool {
	out := map[string]bool{}
	for _, in := range inputs {
		if in.Universe != "" {
			out[in.Universe] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func RunEval(opts EvalOptions, out io.Writer) (retErr error) {
	if isSnapshotDir(opts.Input) {
		return runEvalOnSnapshotDir(opts, out)
	}
	if strings.TrimSpace(opts.DatasetID) != "" || strings.TrimSpace(opts.Bar) != "" {
		return errors.New("--dataset-id 与 --bar 仅在 --input 为研究快照目录时有效")
	}
	if strings.TrimSpace(opts.Library) == "" || strings.TrimSpace(opts.Input) == "" || len(opts.FactorIDs) == 0 || strings.TrimSpace(opts.Freq) == "" {
		return errors.New("--library、--input、--factor-id、--freq 必填")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	bar, err := parseEvalFrequency(opts.Freq)
	if err != nil {
		return err
	}
	filter, err := parseTimeFilter(opts.From, opts.To)
	if err != nil {
		return err
	}
	entries, err := readLibrary(opts.Library)
	if err != nil {
		return err
	}
	if entries, err = selectEntries(entries, opts.FactorIDs); err != nil {
		return err
	}
	var inputs []factorexpr.ProgramInput
	lookbacks := map[string]int{}
	factors := map[string]*factorexpr.Factor{}
	for _, entry := range entries {
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			return fmt.Errorf("编译 %s：%w", entry.FactorID, err)
		}
		inputs = append(inputs, programInputForFactor(entry.FactorID, factor))
		lookbacks[entry.FactorID] = factor.Lookback
		factors[entry.FactorID] = factor
	}
	values, err := parseParamFlags(opts.Params, factors)
	if err != nil {
		return err
	}
	program, err := factorexpr.NewProgram(inputs)
	if err != nil {
		return err
	}

	fillGaps := !opts.NoFillGaps
	readCols := append([]string(nil), program.Columns...)
	if fillGaps {
		readCols = append(readCols, "close")
	}
	loaded, err := readBarsInput(opts.Input, readBarsOptions{
		numericColumns: readCols,
		filter:         filter,
	})
	if err != nil {
		return err
	}
	if len(loaded.rows) == 0 {
		return errors.New("输入没有数据行")
	}
	for _, need := range program.Columns {
		if need == FilledColumn {
			continue
		}
		if !loaded.columns[need] {
			return fmt.Errorf("输入 CSV 缺少因子需要的列 %s", need)
		}
	}
	var times []time.Time
	if opts.ObservedGrid {
		times = observedBarTimes(loaded.rows)
	} else {
		times, err = barGrid(loaded.rows, bar)
		if err != nil {
			return err
		}
	}
	// 网格前面补 lookback−1 个空位：每个有源行的时刻都能作为目标，窗口不满的结果自然是 NaN（与引擎的严格窗口一致）。
	pad := program.Lookback - 1
	built, err := buildPanelFromBars(&loaded, times, program.Columns, pad, fillGaps)
	if err != nil {
		return err
	}
	panel := built.panel
	if err := checkEvenGridHolidayGuard(opts.ObservedGrid, fillGaps, len(panel.Series()), len(times), built.emptyGridPeriods); err != nil {
		return err
	}
	params := map[string][]float64{}
	for factorID, given := range values {
		for name, value := range given {
			vector := make([]float64, len(panel.Series()))
			for i := range vector {
				vector[i] = value
			}
			params[factorexpr.ParamSlot(factorID, name)] = vector
		}
	}
	result, err := exec.Run(context.Background(), program, panel, exec.Options{Start: pad, End: pad + len(times) - 1,
		Workers: opts.Workers, Params: params, PresentOnly: presentOnlyUniverses(inputs)})
	if err != nil {
		return err
	}
	var masked map[string]map[exec.SeriesKey]map[int]bool
	if !fillGaps {
		masked = gapMask(panel, lookbacks, pad, len(times))
	}
	return writeEvalCSV(result, times, pad, built.realPresent, masked, opts.Output, out)
}

func writeEvalCSV(
	result *exec.Result,
	times []time.Time,
	pad int,
	realPresent [][]bool,
	masked map[string]map[exec.SeriesKey]map[int]bool,
	outputPath string,
	out io.Writer,
) (retErr error) {
	writer := out
	if outputPath != "" {
		file, err := os.Create(outputPath)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := closeOutputFile(file, outputPath); retErr == nil && closeErr != nil {
				retErr = closeErr
			}
		}()
		writer = file
	}
	w := csv.NewWriter(writer)
	header := []string{"data_time", "subject_id", "series_tag"}
	for _, column := range result.Columns {
		header = append(header, column.Name)
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for s, key := range result.Series {
		for t := result.Start; t <= result.End; t++ {
			// 与生产实时/回放口径一致：填充行仅参与窗口计算，不作为独立输出行写出。
			if !result.Present(s, t) || !realPresent[s][t-pad] {
				continue
			}
			record := []string{times[t-pad].Format(time.RFC3339), key.Subject, key.Tag}
			for c := range result.Columns {
				v := result.Value(c, s, t)
				if masked != nil && masked[result.Columns[c].FactorID][key][t-pad] {
					v = math.NaN()
				}
				if math.IsNaN(v) || math.IsInf(v, 0) {
					record = append(record, "")
				} else {
					record = append(record, strconv.FormatFloat(v, 'g', -1, 64))
				}
			}
			if err := w.Write(record); err != nil {
				return err
			}
		}
	}
	w.Flush()
	return w.Error()
}

// parseParamFlags 解析 --param 因子ID.参数名=值，并按因子检查完整取值（缺的参数取默认值）：范围、类型与算子的联合约束。
func parseParamFlags(flags []string, factors map[string]*factorexpr.Factor) (map[string]map[string]float64, error) {
	values := map[string]map[string]float64{}
	for _, raw := range flags {
		name, text, ok := strings.Cut(raw, "=")
		factorID, param, dotted := strings.Cut(name, ".")
		if !ok || !dotted {
			return nil, fmt.Errorf("--param 的格式是 因子ID.参数名=值，得到 %q", raw)
		}
		if factors[factorID] == nil {
			return nil, fmt.Errorf("--param %s：没有试算因子 %s", raw, factorID)
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return nil, fmt.Errorf("--param %s：值不是数值", raw)
		}
		if values[factorID] == nil {
			values[factorID] = factors[factorID].Defaults()
		}
		values[factorID][param] = value
	}
	for factorID, given := range values {
		if err := factors[factorID].CheckParams(given); err != nil {
			return nil, fmt.Errorf("--param %s：%w", factorID, err)
		}
	}
	return values, nil
}
