// Package tool 提供因子表达式离线工具的核心实现（functions、check、eval），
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

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/frequency"
	"gopkg.in/yaml.v3"
)

// Run 按命令行参数执行 functions、check 或 eval。
func Run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("用法：factorexpr functions|check|eval [参数]")
	}
	switch args[0] {
	case "functions":
		return RunFunctionsArgs(args[1:], out)
	case "check":
		return RunCheckArgs(args[1:], out)
	case "eval":
		return RunEvalArgs(args[1:], out)
	default:
		return fmt.Errorf("未知子命令 %q（functions、check、eval）", args[0])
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

type csvRow struct {
	time   time.Time
	key    exec.SeriesKey
	values map[string]float64
}

// readBars 读取 K 线 CSV：data_time 必填（RFC3339），subject_id、series_tag 可选；仅按数值（或布尔 true=1 / false=0）读取因子实际引用的 requiredColumns，忽略未引用的字符串/时间等附加元数据列，空值、null、NaN 记为 NaN。
func readBars(path string, requiredColumns []string) ([]csvRow, map[string]int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	reader := csv.NewReader(file)
	header, err := reader.Read()
	if err != nil {
		return nil, nil, fmt.Errorf("读取 %s 表头：%w", path, err)
	}
	index := map[string]int{}
	for i, name := range header {
		name = strings.TrimSpace(strings.TrimPrefix(name, "\xef\xbb\xbf"))
		index[name] = i
	}
	if _, ok := index["data_time"]; !ok {
		return nil, nil, fmt.Errorf("%s 缺少 data_time 列", path)
	}
	var valueColumns []string
	seenNeed := map[string]bool{}
	for _, need := range requiredColumns {
		if _, ok := index[need]; ok && !seenNeed[need] {
			seenNeed[need] = true
			valueColumns = append(valueColumns, need)
		}
	}
	var rows []csvRow
	seen := map[string]bool{}
	for line := 2; ; line++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s 第 %d 行：%w", path, line, err)
		}
		at, err := parseTime(record[index["data_time"]])
		if err != nil {
			return nil, nil, fmt.Errorf("%s 第 %d 行 data_time：%w", path, line, err)
		}
		row := csvRow{time: at, key: exec.SeriesKey{Subject: "S"}, values: map[string]float64{}}
		if i, ok := index["subject_id"]; ok {
			row.key.Subject = record[i]
		}
		if i, ok := index["series_tag"]; ok {
			row.key.Tag = record[i]
		}
		identity := fmt.Sprintf("%s\x00%s\x00%d", row.key.Subject, row.key.Tag, at.UnixNano())
		if seen[identity] {
			return nil, nil, fmt.Errorf("%s 第 %d 行与前面的行身份重复（subject_id、series_tag、data_time）", path, line)
		}
		seen[identity] = true
		for _, name := range valueColumns {
			raw := strings.TrimSpace(record[index[name]])
			if raw == "" || strings.EqualFold(raw, "null") || strings.EqualFold(raw, "nan") {
				row.values[name] = math.NaN()
				continue
			}
			if strings.EqualFold(raw, "true") {
				row.values[name] = 1
				continue
			}
			if strings.EqualFold(raw, "false") {
				row.values[name] = 0
				continue
			}
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, nil, fmt.Errorf("%s 第 %d 行列 %s 不是数值：%q", path, line, name, raw)
			}
			row.values[name] = v
		}
		rows = append(rows, row)
	}
	return rows, index, nil
}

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

// grid 返回从最早到最晚按 bar 等距的时间网格（与连续市场引擎一致）：缺失的 K 线在网格上读作 NaN。
// 生成网格前校验首行时间是否对齐到 bar（含偏移，例如 1h@15m 首行必须落在 xx:15）。
func grid(rows []csvRow, bar frequency.Bar) ([]time.Time, error) {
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

// observedTimes 按输入 CSV 实际出现的全部时刻去重升序排列（用于股票日线/分时等含休市跳空的交易时段序列）。
func observedTimes(rows []csvRow) []time.Time {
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

// gapMask 是这个离线工具自己的空洞屏蔽：因子在某标的某时刻的回看窗口（按因子的回看，从该标的第一根 K 线起算，之前的头部不算空洞）里，
// 该标的任一序列缺了 K 线，这个因子在该标的该时刻的全部输出都屏蔽。生产不这样做：因子引擎先按填充规则补齐缺的 K 线再计算，不屏蔽。
// 返回 masked[因子][序列键] 为需要屏蔽的网格下标集合。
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
	Output       string
	Freq         string
	Workers      int
	FactorIDs    []string
	Params       []string
	ObservedGrid bool
}

func RunEvalArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	library := fs.String("library", "", "YAML 因子库文件")
	input := fs.String("input", "", "K 线 CSV（data_time、可选 subject_id 与 series_tag、各输入列）")
	output := fs.String("output", "", "输出 CSV（默认标准输出）")
	freqText := fs.String("freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移，如 1m、5m、15m、30m、45m、1h、1h@15m、4h、1d，必填）")
	workers := fs.Int("workers", 4, "并行度")
	observedGrid := fs.Bool("observed-grid", false, "按输入 CSV 实际出现的交易时刻建网格（适用于含周末/休市跳空的股票序列）")
	var ids, paramFlags listFlag
	fs.Var(&ids, "factor-id", "要试算的因子（可重复或逗号分隔，必填）")
	fs.Var(&paramFlags, "param", "参数取值 因子ID.参数名=值（可重复或逗号分隔），对全部标的生效；没给的参数用默认值")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return RunEval(EvalOptions{
		Library:      *library,
		Input:        *input,
		Output:       *output,
		Freq:         *freqText,
		Workers:      *workers,
		FactorIDs:    ids,
		Params:       paramFlags,
		ObservedGrid: *observedGrid,
	}, out)
}

func RunEval(opts EvalOptions, out io.Writer) error {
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
		inputs = append(inputs, factorexpr.ProgramInput{FactorID: entry.FactorID, Factor: factor})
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
	rows, columns, err := readBars(opts.Input, program.Columns)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return errors.New("输入没有数据行")
	}
	for _, need := range program.Columns {
		if _, ok := columns[need]; !ok {
			return fmt.Errorf("输入 CSV 缺少因子需要的列 %s", need)
		}
	}
	var times []time.Time
	if opts.ObservedGrid {
		times = observedTimes(rows)
	} else {
		times, err = grid(rows, bar)
		if err != nil {
			return err
		}
	}
	position := make(map[int64]int, len(times))
	for i, at := range times {
		position[at.UnixNano()] = i
	}
	keySet := map[exec.SeriesKey]bool{}
	var keys []exec.SeriesKey
	for _, row := range rows {
		if !keySet[row.key] {
			keySet[row.key] = true
			keys = append(keys, row.key)
		}
	}
	// 网格前面补 lookback−1 个空位：每个有源行的时刻都能作为目标，窗口不满的结果自然是 NaN（与引擎的严格窗口一致）。
	pad := program.Lookback - 1
	panel, err := exec.NewPanel(len(times)+pad, program.Columns, keys)
	if err != nil {
		return err
	}
	for _, row := range rows {
		s, _ := panel.SeriesIndex(row.key)
		t := position[row.time.UnixNano()] + pad
		for c, name := range program.Columns {
			panel.Set(c, s, t, row.values[name])
		}
		panel.MarkPresent(s, t)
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
		Workers: opts.Workers, Params: params})
	if err != nil {
		return err
	}
	masked := gapMask(panel, lookbacks, pad, len(times))
	writer := out
	if opts.Output != "" {
		file, err := os.Create(opts.Output)
		if err != nil {
			return err
		}
		defer file.Close()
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
			if !result.Present(s, t) {
				continue
			}
			record := []string{times[t-pad].Format(time.RFC3339), key.Subject, key.Tag}
			for c := range result.Columns {
				v := result.Value(c, s, t)
				if masked[result.Columns[c].FactorID][key][t-pad] {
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
