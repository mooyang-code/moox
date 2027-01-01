package exec

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/ops"
)

// Options 是一次执行的参数。
type Options struct {
	// Start、End 是目标网格下标（闭区间）：实时周期只有最后一个下标，补算是一个分块。
	Start, End int
	// Workers 是并行的 goroutine 数，小于 1 时按 1。结果与它无关。
	Workers int
	// Params 是参数槽（factorexpr.ParamSlot）的取值：每条序列一个值，按 Panel.Series 的顺序，在整个计算区间上不变
	// （目标期的快照覆盖整个回看区间）。没有给出的参数槽用默认值。
	Params map[string][]float64
	// Universes 是标的范围标识到序列成员掩码的映射（按 Panel.Series 的顺序）：截面算子只在掩码为真的序列之间计算，
	// 范围外的序列结果为 NaN。没有给出的范围（包括空串）表示全部序列。
	Universes map[string][]bool
	// PresentOnly 列出“只用有源行的序列”的标的范围：这些范围里的截面算子在每个时刻只让这一刻在网格上有源行的序列参与，
	// 其余序列这一刻的结果为 NaN（observed 的历史截面口径）。没有列出的范围不看源行。
	// runtimeKey 会显式编码 PresentOnly 标志，确保同表达式的 current 与 observed 节点不会错误合并。
	PresentOnly map[string]bool
	// UDF 是自定义算子的执行宿主；程序里没有自定义算子时不需要。
	UDF UDFHost
}

// smallWork 以下的节点不拆分并行，免得调度开销超过计算本身。
const smallWork = 4096

// values 是一个节点的值。三种形态：常量按标量广播；scalars 非空时每条序列一个值、不随时间变化（参数与只由参数决定的节点）；
// 否则是需求区间上的序列，序列 s 在网格下标 t 的值位于 data[s*stride+t-start]。
type values struct {
	constant bool
	value    float64
	scalars  []float64
	data     []float64
	stride   int
	start    int
}

func (v values) at(series, t int) float64 {
	if v.constant {
		return v.value
	}
	if v.scalars != nil {
		return v.scalars[series]
	}
	return v.data[series*v.stride+t-v.start]
}

func (v values) series(index int) ops.Series {
	return ops.Series{Data: v.data[index*v.stride : (index+1)*v.stride], Start: v.start}
}

// Run 在面板上计算程序在目标区间上的全部输出。
//
// 执行前按本次的参数取值去重：结构相同、参数槽取值相同（截面依赖节点还要求标的范围相同）的节点只算一次。
// 程序结构只编译一次，这一步只是遍历节点，开销很小。
func Run(ctx context.Context, program *factorexpr.Program, panel *Panel, opts Options) (result *Result, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = nil, fmt.Errorf("因子计算内部错误：%v\n%s", recovered, debug.Stack())
		}
	}()
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	params, err := bindParams(program, panel, opts.Params)
	if err != nil {
		return nil, err
	}
	need, err := needFor(program, opts.Start, opts.End, params)
	if err != nil {
		return nil, err
	}
	if err := checkNeed(program, need, panel.length); err != nil {
		return nil, err
	}
	for _, column := range program.Columns {
		if _, ok := panel.colIndex[column]; !ok {
			return nil, fmt.Errorf("面板缺少输入列 %s", column)
		}
	}
	universes, err := bindUniverses(program, panel, opts.Universes)
	if err != nil {
		return nil, err
	}
	alias, lastUse, need := dedup(program, params, universes, opts.PresentOnly, need)
	run := &runner{ctx: ctx, udf: opts.UDF, program: program, panel: panel, need: need, workers: opts.Workers, pool: newPool(), params: params,
		universes: universes, presentOnly: opts.PresentOnly, alias: alias, nodes: make([]values, len(program.Nodes)), owned: make([]bool, len(program.Nodes)),
		start: opts.Start, end: opts.End, warnings: map[int]map[string]int{}}
	for index, node := range program.Nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if alias[index] == index && (!need[index].Empty() || node.Op == factorexpr.OpConst || node.Scalar) {
			if err := run.compute(index, node); err != nil {
				return nil, err
			}
		}
		for _, arg := range node.Args {
			canonical := alias[arg]
			if lastUse[canonical] == index && run.owned[canonical] {
				run.pool.put(run.nodes[canonical].data)
				run.owned[canonical] = false
				run.nodes[canonical] = values{}
			}
		}
	}
	return run.result(opts.Start, opts.End), nil
}

// needFor 返回各节点在给定参数取值下的需求区间。执行与内存估算（EstimateMemory）共用，两者口径相同。
func needFor(program *factorexpr.Program, start, end int, params map[string][]float64) ([]factorexpr.Interval, error) {
	return program.NeedWith(start, end, func(node *factorexpr.ProgramNode) (int, int) { return actualExtent(node, params) })
}

// actualExtent 返回节点在给定参数取值下的实际扩展：各取值中最大的 back 与最小的 shift。没有参数槽的节点就是编译期的值。
// 多个整数参数槽按下标配对，各向量的第 i 项合起来是一组取值（执行时每条序列一项）。整数参数槽没有给出取值，或各槽取值个数不同
// （配不成组）时按编译期的最坏扩展：执行时 bindParams 已给全部参数槽按序列数赋值，只有内存估算会遇到这两种情况。
func actualExtent(node *factorexpr.ProgramNode, params map[string][]float64) (int, int) {
	if !node.HasParamSlots() || node.Function == nil {
		return node.Back, node.Shift
	}
	count, uniform := -1, true
	for _, slot := range node.IntParams {
		if slot == "" {
			continue
		}
		vector := params[slot]
		if len(vector) == 0 || (count >= 0 && len(vector) != count) {
			return node.Back, node.Shift
		}
		count, uniform = len(vector), uniform && uniformVector(vector)
	}
	if uniform {
		// 各项取值相同（默认值、统一值），或者没有整数参数槽：算一次即可。
		count = 1
	}
	back, shift := 0, math.MaxInt
	ints := make([]int, len(node.Ints))
	for s := 0; s < count; s++ {
		for i, value := range node.Ints {
			if slot := node.IntParams[i]; slot != "" {
				value = int(params[slot][s])
			}
			ints[i] = value
		}
		back, shift = max(back, node.Function.Back(ints)), min(shift, node.Function.Shift(ints))
	}
	return min(back, node.Back), max(shift, node.Shift)
}

// bindParams 返回每个参数槽在每条序列上的取值；没有给出的参数槽用默认值。
func bindParams(program *factorexpr.Program, panel *Panel, given map[string][]float64) (map[string][]float64, error) {
	bound := make(map[string][]float64, len(program.Params))
	count := len(panel.series)
	for _, param := range program.Params {
		vector, ok := given[param.Slot]
		if !ok {
			vector = make([]float64, count)
			for i := range vector {
				vector[i] = param.Default
			}
		}
		if len(vector) != count {
			return nil, fmt.Errorf("参数 %s 的取值有 %d 个，面板有 %d 条序列", param.Slot, len(vector), count)
		}
		bound[param.Slot] = vector
	}
	return bound, nil
}

func bindUniverses(program *factorexpr.Program, panel *Panel, given map[string][]bool) (map[string][]bool, error) {
	bound := map[string][]bool{}
	for _, node := range program.Nodes {
		if !node.Cross || node.Universe == "" {
			continue
		}
		mask, ok := given[node.Universe]
		if !ok {
			continue
		}
		if len(mask) != len(panel.series) {
			return nil, fmt.Errorf("标的范围 %s 的掩码有 %d 项，面板有 %d 条序列", node.Universe, len(mask), len(panel.series))
		}
		bound[node.Universe] = mask
	}
	return bound, nil
}

// dedup 按本次的取值给节点去重，返回每个节点对应的计算节点（alias[i] == i 表示自己计算）、计算节点的最后使用者，
// 以及合并后的需求区间（计算节点取它与全部同值节点需求的并集）。
func dedup(program *factorexpr.Program, params map[string][]float64, universes map[string][]bool,
	presentOnly map[string]bool, need []factorexpr.Interval) ([]int, []int, []factorexpr.Interval) {
	digests := make(map[string]string, len(params))
	for slot, vector := range params {
		digests[slot] = digestFloats(vector)
	}
	universeDigests := make(map[string]string, len(universes))
	for name, mask := range universes {
		universeDigests[name] = digestBools(mask)
	}
	alias := make([]int, len(program.Nodes))
	lastUse := make([]int, len(program.Nodes))
	merged := append([]factorexpr.Interval(nil), need...)
	seen := make(map[string]int, len(program.Nodes))
	for index, node := range program.Nodes {
		key := runtimeKey(node, alias, digests, universeDigests, presentOnly)
		canonical, ok := seen[key]
		if !ok {
			canonical = index
			seen[key] = index
		}
		alias[index] = canonical
		lastUse[canonical] = max(lastUse[canonical], node.LastUse)
		if canonical != index {
			merged[canonical] = union(merged[canonical], need[index])
		}
	}
	return alias, lastUse, merged
}

func union(a, b factorexpr.Interval) factorexpr.Interval {
	switch {
	case a.Empty():
		return b
	case b.Empty():
		return a
	}
	return factorexpr.Interval{Start: min(a.Start, b.Start), End: max(a.End, b.End)}
}

// runtimeKey 与 programKey 相同，只是参数槽换成本次取值的摘要、子节点换成去重后的计算节点、标的范围换成掩码的摘要并包含 PresentOnly 标志。
func runtimeKey(node *factorexpr.ProgramNode, alias []int, digests, universes map[string]string, presentOnly map[string]bool) string {
	var b strings.Builder
	b.WriteString(node.Op)
	switch node.Op {
	case factorexpr.OpColumn:
		b.WriteString(":" + node.Column)
	case factorexpr.OpConst:
		b.WriteString(":" + strconv.Itoa(int(node.Kind)) + ":" + strconv.FormatUint(math.Float64bits(node.Value), 16))
	case factorexpr.OpParam:
		b.WriteString(":" + digests[node.Param])
	}
	b.WriteByte('(')
	for _, arg := range node.Args {
		b.WriteString(strconv.Itoa(alias[arg]) + ",")
	}
	if node.Subject != "" {
		b.WriteString(";s=" + strconv.Quote(node.Subject))
	}
	b.WriteByte(';')
	for i, value := range node.Ints {
		if slot := node.IntParams[i]; slot != "" {
			b.WriteString("$" + digests[slot] + ",")
			continue
		}
		b.WriteString(strconv.Itoa(value) + ",")
	}
	b.WriteByte(';')
	for i, value := range node.Floats {
		if slot := node.FloatParams[i]; slot != "" {
			b.WriteString("$" + digests[slot] + ",")
			continue
		}
		b.WriteString(strconv.FormatUint(math.Float64bits(value), 16) + ",")
	}
	if node.Cross {
		universe, ok := universes[node.Universe]
		if !ok {
			universe = "all"
		}
		b.WriteString(";u=" + universe)
		if node.Universe != "" && presentOnly[node.Universe] {
			b.WriteString(";p=1")
		}
	}
	b.WriteByte(')')
	return b.String()
}

func uniformVector(vector []float64) bool {
	for _, value := range vector {
		if math.Float64bits(value) != math.Float64bits(vector[0]) {
			return false
		}
	}
	return true
}

// digestFloats 返回取值向量的摘要。所有序列取值相同（默认值、统一值，最常见）时直接用这个值，不做哈希。
func digestFloats(vector []float64) string {
	if len(vector) > 0 && uniformVector(vector) {
		return "c" + strconv.FormatUint(math.Float64bits(vector[0]), 16)
	}
	hash := sha256.New()
	var buffer [8]byte
	for _, value := range vector {
		binary.LittleEndian.PutUint64(buffer[:], math.Float64bits(value))
		hash.Write(buffer[:])
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

func digestBools(mask []bool) string {
	hash := sha256.New()
	for _, member := range mask {
		if member {
			hash.Write([]byte{1})
		} else {
			hash.Write([]byte{0})
		}
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

type runner struct {
	ctx       context.Context
	udf       UDFHost
	batchGate sync.RWMutex // 自定义算子批：普通批共享，一条序列就超过 worker 份额的大批独占（大批与任何其他批都不并行）
	program   *factorexpr.Program
	panel     *Panel
	need      []factorexpr.Interval
	workers   int
	pool      *pool
	params    map[string][]float64
	universes map[string][]bool
	// presentOnly 见 Options.PresentOnly。
	presentOnly map[string]bool
	alias       []int
	nodes       []values
	owned       []bool
	// start、end 是目标区间；warnings 是截面节点在目标区间内报告的告警（节点下标 → 原因 → 截面数），只由主 goroutine 写入。
	start, end int
	warnings   map[int]map[string]int
}

func (r *runner) compute(index int, node *factorexpr.ProgramNode) error {
	switch node.Op {
	case factorexpr.OpConst:
		r.nodes[index] = values{constant: true, value: node.Value}
		return nil
	case factorexpr.OpColumn:
		column := r.panel.colIndex[node.Column]
		r.nodes[index] = values{data: r.panel.data[column], stride: r.panel.length}
		return nil
	case factorexpr.OpParam:
		r.nodes[index] = values{scalars: r.params[node.Param]}
		return nil
	}
	seriesCount := len(r.panel.series)
	args := make([]values, len(node.Args))
	for i, arg := range node.Args {
		args[i] = r.nodes[r.alias[arg]]
	}
	if node.Scalar {
		scalar := factorexpr.Scalar(node.Op)
		if scalar == nil {
			return fmt.Errorf("算子 %s 没有逐元素实现", node.Op)
		}
		out := make([]float64, seriesCount)
		buffer := make([]float64, len(args))
		for s := range out {
			for k, arg := range args {
				buffer[k] = arg.at(s, 0)
			}
			out[s] = scalar(buffer)
		}
		r.nodes[index] = values{scalars: out}
		return nil
	}
	interval := r.need[index]
	length := interval.Len()
	out := values{data: r.pool.get(seriesCount * length), stride: length, start: interval.Start}
	r.nodes[index], r.owned[index] = out, true
	switch node.Function.Category {
	case factorexpr.CategoryElementwise:
		scalar := factorexpr.Scalar(node.Op)
		if scalar == nil {
			return fmt.Errorf("算子 %s 没有逐元素实现", node.Op)
		}
		return r.parallel(seriesCount, length, func(lo, hi int) {
			buffer := make([]float64, len(args))
			for s := lo; s < hi; s++ {
				row := out.data[s*length : (s+1)*length]
				for i := range row {
					t := interval.Start + i
					for k, arg := range args {
						buffer[k] = arg.at(s, t)
					}
					row[i] = scalar(buffer)
				}
			}
		})
	case factorexpr.CategoryTimeSeries:
		if udf := node.Function.UDF(); udf != nil {
			return r.computeUDF(node, udf, args, out, interval)
		}
		prepare := ops.RollingKernel(node.Op)
		if prepare == nil {
			return fmt.Errorf("算子 %s 没有时序内核", node.Op)
		}
		kernels, bySeries := r.seriesKernels(node, prepare)
		// 每条序列的工作量是输出行数加上窗口向前扩展的根数：实时周期只输出 1 行，但 ema(x, n, 50000) 这类节点每行要扫 5 万根，
		// 只按输出行数估算会让它永远单线程执行。
		return r.parallel(seriesCount, length+node.Function.Back(node.Ints), func(lo, hi int) {
			in := make([]ops.Series, len(args))
			for s := lo; s < hi; s++ {
				row := out.data[s*length : (s+1)*length]
				kernel := kernels[bySeries[s]]
				if kernel == nil {
					for i := range row {
						row[i] = math.NaN()
					}
					continue
				}
				for k, arg := range args {
					in[k] = arg.series(s)
				}
				kernel(row, interval.Start, in)
			}
		})
	case factorexpr.CategoryCrossSection:
		return r.computeCross(index, node, args, out, interval)
	}
	return fmt.Errorf("算子 %s 的类别未知", node.Op)
}

// computeCross 计算截面节点：每个时刻、每个 series_tag 组在成员标的范围之内取出全部参数（分组键单独放进 Section.Group），
// 交给内核算出逐行结果。
//   - 内部缺期填充行（Panel.Filled）绝不进入截面样本计算（无论 observed 还是 current 口径）：
//     逐行变换类算子（cs_rank/cs_zscore/cs_scale/cs_resid/gs_rank 等）在填充行输出 NaN；
//     聚合广播类算子（cs_ref/cs_mean/cs_median/cs_count/cs_sum/gs_mean/gx_rank 等）仅基于真实样本行算出统计量，
//     并将标量或对应分组统计量继续广播写给填充行（不引入前视且不打断下游严格滚动窗口；若参考标的自身为填充行则 cs_ref 返回 NaN）。
//   - 范围列在 Options.PresentOnly 里时，无源行（!Present）的序列既不参与截面样本，也输出 NaN。
//   - 范围之外的行为 NaN。内核报告的告警（例如回归奇异）只统计目标区间 [Start, End] 内的截面，
//     历史截面在它自己作为目标的那一期统计，不重复计数。
func (r *runner) computeCross(index int, node *factorexpr.ProgramNode, args []values, out values, interval factorexpr.Interval) error {
	kernel := ops.CrossKernel(node.Op, node.Floats, node.Subject)
	if kernel == nil {
		return fmt.Errorf("算子 %s 没有截面内核", node.Op)
	}
	length := interval.Len()
	group := node.Function.GroupArg()
	broadcast := node.Function.Broadcast
	mask := r.universes[node.Universe]
	presentOnly := node.Universe != "" && r.presentOnly[node.Universe]
	// 每组范围之内的序列与标的只取决于掩码，与时刻无关，先算好。
	members := make([][]int, len(r.panel.groups))
	subjects := make([][]string, len(r.panel.groups))
	for g, series := range r.panel.groups {
		for _, s := range series {
			if mask != nil && !mask[s] {
				for i := 0; i < length; i++ {
					out.data[s*length+i] = math.NaN()
				}
				continue
			}
			members[g] = append(members[g], s)
			subjects[g] = append(subjects[g], r.panel.series[s].Subject)
		}
	}
	var warned sync.Mutex
	warnings := map[string]int{}
	err := r.parallel(length, len(r.panel.series)*len(args), func(lo, hi int) {
		section := ops.Section{Args: make([][]float64, 0, len(args))}
		buffers := make([][]float64, len(args))
		var output []float64
		local := map[string]int{}
		var sampleRows []int
		var sampleNames []string
		var filledRows []int
		var groupBroadcast map[uint64]float64
		for i := lo; i < hi; i++ {
			t := interval.Start + i
			for g, rows := range members {
				names := subjects[g]
				sampleRows, sampleNames, filledRows = sampleRows[:0], sampleNames[:0], filledRows[:0]
				for k, s := range rows {
					if r.panel.Filled(s, t) {
						// 内部缺期填充行绝不进入截面样本；逐行类输出 NaN，广播类随后接收真实样本算出的统计量。
						filledRows = append(filledRows, s)
						continue
					}
					if presentOnly && !r.panel.Present(s, t) {
						// PresentOnly 口径下，无源行（未上市/已退市/未填充缺口）既不参与截面，也输出 NaN。
						out.data[s*length+i] = math.NaN()
						continue
					}
					sampleRows = append(sampleRows, s)
					sampleNames = append(sampleNames, names[k])
				}
				if len(sampleRows) == 0 {
					for _, s := range filledRows {
						out.data[s*length+i] = math.NaN()
					}
					continue
				}
				section.Args, section.Group, section.Subjects = section.Args[:0], nil, sampleNames
				for k, arg := range args {
					buffers[k] = buffers[k][:0]
					for _, s := range sampleRows {
						buffers[k] = append(buffers[k], arg.at(s, t))
					}
					if k == group {
						section.Group = buffers[k]
					} else {
						section.Args = append(section.Args, buffers[k])
					}
				}
				if cap(output) < len(sampleRows) {
					output = make([]float64, len(sampleRows))
				}
				output = output[:len(sampleRows)]
				reason := kernel(section, output)
				if reason != "" && t >= r.start && t <= r.end {
					local[reason]++
				}
				for k, s := range sampleRows {
					out.data[s*length+i] = output[k]
				}
				if len(filledRows) == 0 {
					continue
				}
				if !broadcast || reason != "" {
					for _, s := range filledRows {
						out.data[s*length+i] = math.NaN()
					}
					continue
				}
				if group < 0 {
					// 全截面聚合广播类：所有 sampleRows 输出相同标量（len(sampleRows) >= 1），直接广播给填充行。
					val := output[0]
					for _, s := range filledRows {
						out.data[s*length+i] = val
					}
					continue
				}
				// 分组聚合广播类（gs_mean/gs_sum/gs_count/gs_median/gs_wmean/gx_rank/gx_zscore）：
				// 仅按真实样本行产出的分组统计量映射广播给同组填充行，填充行既不污染组内统计也不凭空创建新组。
				if groupBroadcast == nil {
					groupBroadcast = make(map[uint64]float64, len(sampleRows))
				} else {
					clear(groupBroadcast)
				}
				for k, gv := range section.Group {
					if math.IsNaN(gv) {
						continue
					}
					bits := math.Float64bits(gv + 0)
					if _, exists := groupBroadcast[bits]; !exists {
						groupBroadcast[bits] = output[k]
					}
				}
				groupArg := args[group]
				for _, s := range filledRows {
					gv := groupArg.at(s, t)
					if math.IsNaN(gv) {
						out.data[s*length+i] = math.NaN()
						continue
					}
					if val, ok := groupBroadcast[math.Float64bits(gv+0)]; ok {
						out.data[s*length+i] = val
					} else {
						out.data[s*length+i] = math.NaN()
					}
				}
			}
		}
		if len(local) > 0 {
			warned.Lock()
			for reason, count := range local {
				warnings[reason] += count
			}
			warned.Unlock()
		}
	})
	if len(warnings) > 0 {
		r.warnings[index] = warnings
	}
	return err
}

// seriesKernels 为时序节点准备内核。没有参数槽时所有序列共用一个内核；有参数槽时按每条序列的具体取值分组，
// 每组准备一次内核（与常量参数完全同一套内核，结果逐位相同）。取值不满足算子联合约束的序列没有内核，结果为 NaN
// （提交参数时已经拒绝这类取值，这里只是兜底）。
func (r *runner) seriesKernels(node *factorexpr.ProgramNode, prepare ops.Rolling) ([]ops.SeriesKernel, []int) {
	seriesCount := len(r.panel.series)
	bySeries := make([]int, seriesCount)
	if !node.HasParamSlots() {
		return []ops.SeriesKernel{prepare(node.Ints, node.Floats)}, bySeries
	}
	var kernels []ops.SeriesKernel
	groups := map[string]int{}
	ints := make([]int, len(node.Ints))
	floats := make([]float64, len(node.Floats))
	for s := 0; s < seriesCount; s++ {
		var key strings.Builder
		for i, value := range node.Ints {
			if slot := node.IntParams[i]; slot != "" {
				value = int(r.params[slot][s])
			}
			ints[i] = value
			key.WriteString(strconv.Itoa(value) + ",")
		}
		key.WriteByte(';')
		for i, value := range node.Floats {
			if slot := node.FloatParams[i]; slot != "" {
				value = r.params[slot][s]
			}
			floats[i] = value
			key.WriteString(strconv.FormatUint(math.Float64bits(value), 16) + ",")
		}
		group, ok := groups[key.String()]
		if !ok {
			group = len(kernels)
			groups[key.String()] = group
			var kernel ops.SeriesKernel
			if node.Function.Validate(ints, floats) == "" {
				kernel = prepare(append([]int(nil), ints...), append([]float64(nil), floats...))
			}
			kernels = append(kernels, kernel)
		}
		bySeries[s] = group
	}
	return kernels, bySeries
}

// parallelErr 与 parallel 相同，只是 fn 可以返回错误（自定义算子执行失败要让整次运行失败）；多个错误取最先返回的一个。
func (r *runner) parallelErr(n, perItem int, fn func(lo, hi int) error) error {
	workers := r.workers
	if workers > n {
		workers = n
	}
	if workers <= 1 || n*perItem < smallWork {
		return fn(0, n)
	}
	chunk := (n + workers - 1) / workers
	var wg sync.WaitGroup
	var once sync.Once
	var failure error
	for lo := 0; lo < n; lo += chunk {
		hi := min(n, lo+chunk)
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					once.Do(func() { failure = fmt.Errorf("因子计算内部错误：%v\n%s", recovered, debug.Stack()) })
				}
			}()
			if err := fn(lo, hi); err != nil {
				once.Do(func() { failure = err })
			}
		}(lo, hi)
	}
	wg.Wait()
	return failure
}

// parallel 把 [0, n) 分块交给 workers 个 goroutine；perItem 是每一项的工作量，用来判断是否值得并行。
// 每个输出值只由一个 goroutine 计算，没有跨 goroutine 的归约，所以结果与 workers 无关。goroutine 里的 panic 转成错误。
func (r *runner) parallel(n, perItem int, fn func(lo, hi int)) error {
	workers := r.workers
	if workers > n {
		workers = n
	}
	if workers <= 1 || n*perItem < smallWork {
		fn(0, n)
		return nil
	}
	chunk := (n + workers - 1) / workers
	var wg sync.WaitGroup
	var once sync.Once
	var failure error
	for lo := 0; lo < n; lo += chunk {
		hi := min(n, lo+chunk)
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					once.Do(func() { failure = fmt.Errorf("因子计算内部错误：%v\n%s", recovered, debug.Stack()) })
				}
			}()
			fn(lo, hi)
		}(lo, hi)
	}
	wg.Wait()
	return failure
}
