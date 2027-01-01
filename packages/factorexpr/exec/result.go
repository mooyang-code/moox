package exec

// Column 是一个输出列在目标区间上的值：序列 s 在目标下标 t 的值位于 Values[s*Len()+(t−Start)]。
type Column struct {
	// Key 是成员的内部身份（ProgramInput.Key），FactorID 是它的定义。
	Key      string
	FactorID string
	Name     string
	Values   []float64
}

// Result 是一次执行的列式结果（设计 7.4）。只有 Present 为真的位置才对应源行，组装时只输出这些位置。
type Result struct {
	Start, End int
	Series     []SeriesKey
	Columns    []Column
	present    []bool
	filled     []bool
	// PeakBufferBytes 是执行中同时存活的节点缓冲区峰值，不超过 EstimateMemory 的 PeakBuffers。
	PeakBufferBytes int64
	// DedupedNodes 是因参数取值相同（运行时去重）而没有单独计算的节点数，用于观察去重效果。
	DedupedNodes int
	// Warnings 是各成员（ProgramInput.Key）在目标区间内整截面没有算出的次数：成员 → 原因（例如 cs_resid_singular、
	// gs_too_many_groups）→ 截面数。成员的输出依赖的每个截面节点都计入；同一个节点被成员的多个输出共用时只计一次。
	Warnings map[string]map[string]int
}

// Len 返回目标区间的长度。
func (r *Result) Len() int { return r.End - r.Start + 1 }

// Present 报告序列 series 在网格下标 t 上是否有行（真实源行或内部填充行）。
func (r *Result) Present(series, t int) bool { return r.present[series*r.Len()+t-r.Start] }

// Filled 报告序列 series 在网格下标 t 上是否为内部缺期填充行。
func (r *Result) Filled(series, t int) bool { return r.filled[series*r.Len()+t-r.Start] }

// RealPresent 报告序列 series 在网格下标 t 上是否有真实源行（排除内部填充行）。
func (r *Result) RealPresent(series, t int) bool {
	idx := series*r.Len() + t - r.Start
	return r.present[idx] && !r.filled[idx]
}

// Value 返回输出列 column 在序列 series、网格下标 t 上的值。
func (r *Result) Value(column, series, t int) float64 {
	return r.Columns[column].Values[series*r.Len()+t-r.Start]
}

func (r *runner) result(start, end int) *Result {
	length := end - start + 1
	seriesCount := len(r.panel.series)
	result := &Result{Start: start, End: end, Series: r.panel.series, PeakBufferBytes: r.pool.peak,
		present: make([]bool, seriesCount*length), filled: make([]bool, seriesCount*length)}
	for index, canonical := range r.alias {
		if canonical != index {
			result.DedupedNodes++
		}
	}
	for s := 0; s < seriesCount; s++ {
		copy(result.present[s*length:(s+1)*length], r.panel.present[s*r.panel.length+start:s*r.panel.length+end+1])
		copy(result.filled[s*length:(s+1)*length], r.panel.filled[s*r.panel.length+start:s*r.panel.length+end+1])
	}
	for _, output := range r.program.Outputs {
		node := r.nodes[r.alias[output.Node]]
		column := Column{Key: output.Key, FactorID: output.FactorID, Name: output.Name, Values: make([]float64, seriesCount*length)}
		for s := 0; s < seriesCount; s++ {
			for t := start; t <= end; t++ {
				column.Values[s*length+t-start] = node.at(s, t)
			}
		}
		result.Columns = append(result.Columns, column)
	}
	result.Warnings = r.memberWarnings()
	return result
}

// memberWarnings 把节点的告警汇总到依赖它的成员：沿输出节点的子树（经去重后的计算节点）找出全部报告过告警的节点。
func (r *runner) memberWarnings() map[string]map[string]int {
	if len(r.warnings) == 0 {
		return nil
	}
	reached := map[string]map[int]bool{}
	var walk func(key string, index int)
	walk = func(key string, index int) {
		canonical := r.alias[index]
		if reached[key][canonical] {
			return
		}
		reached[key][canonical] = true
		for _, arg := range r.program.Nodes[index].Args {
			walk(key, arg)
		}
	}
	for _, output := range r.program.Outputs {
		if reached[output.Key] == nil {
			reached[output.Key] = map[int]bool{}
		}
		walk(output.Key, output.Node)
	}
	out := map[string]map[string]int{}
	for key, nodes := range reached {
		for index := range nodes {
			for reason, count := range r.warnings[index] {
				if out[key] == nil {
					out[key] = map[string]int{}
				}
				out[key][reason] += count
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
