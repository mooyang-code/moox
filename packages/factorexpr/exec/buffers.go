package exec

import (
	"fmt"

	"github.com/mooyang-code/moox/packages/factorexpr"
)

// pool 分配节点缓冲区，并精确统计同时可达的缓冲区字节数。归还时只丢掉引用、交给 GC，不保留空闲列表：
// 保留已归还的数组会让实际占用超过统计（不同需求区间的长度各不相同，很难复用），内存估算就失真了。
// 节点按顺序计算，分配与归还只发生在节点之间，不需要加锁。
type pool struct {
	live int64
	peak int64
}

func newPool() *pool { return &pool{} }

func (p *pool) get(size int) []float64 {
	p.live += int64(size) * 8
	p.peak = max(p.peak, p.live)
	return make([]float64, size)
}

func (p *pool) put(buffer []float64) {
	p.live -= int64(len(buffer)) * 8
}

// Estimate 是一次执行的内存估算（字节）。PeakBuffers 按同样的顺序分配、回收，是执行时峰值的上界：
// 参数取值相同的成员在运行时去重后少算一些节点，实际峰值只会更低；没有可去重的节点时两者完全一致。
type Estimate struct {
	Panel       int64
	PeakBuffers int64
	Result      int64
}

// Total 返回估算总量。
func (e Estimate) Total() int64 { return e.Panel + e.PeakBuffers + e.Result }

// EstimateMemory 估算在 series 条序列、长度为 length 的网格上计算目标区间 [start, end] 的内存（设计 7.5 的计算阶段）。
// 节点的需求区间与自定义算子的拷贝窗口都与执行同一个求法（actualExtent）：params 是参数槽的取值，形状同 Options.Params，
// 但每个向量只需列出实际出现的取值组合（例如默认值加每个覆盖标的的值），不必逐序列展开。同一节点的多个参数槽按下标配对，
// 各向量的第 i 项合起来是一组取值，所以这些向量要一样长；长度不同时这个节点按编译期的最坏扩展。
// 没有给出取值的整数参数槽同样按最坏扩展。
func EstimateMemory(program *factorexpr.Program, params map[string][]float64, series, length, start, end int) (Estimate, error) {
	need, err := needFor(program, start, end, params)
	if err != nil {
		return Estimate{}, err
	}
	estimate := Estimate{
		Panel:  int64(len(program.Columns))*int64(series)*int64(length)*8 + 2*int64(series)*int64(length),
		Result: int64(len(program.Outputs))*int64(series)*int64(end-start+1)*8 + 2*int64(series)*int64(end-start+1),
	}
	live := int64(0)
	sizes := make([]int64, len(program.Nodes))
	for index, node := range program.Nodes {
		if computed(node) && !need[index].Empty() {
			sizes[index] = int64(series) * int64(need[index].Len()) * 8
			live += sizes[index]
			// 自定义算子每次调用要把窗口拷进暂存缓冲（设计 11.3）：只在这个节点计算期间存在。
			estimate.PeakBuffers = max(estimate.PeakBuffers, live+udfCopyBytes(node, params, series, need[index].Len()))
		}
		for _, arg := range node.Args {
			if program.Nodes[arg].LastUse == index && sizes[arg] > 0 {
				live -= sizes[arg]
				sizes[arg] = 0
			}
		}
	}
	return estimate, nil
}

// computed 报告节点是否需要自己的缓冲区：输入列直接引用面板，常量与只由参数决定的节点按标量广播。
func computed(node *factorexpr.ProgramNode) bool {
	return node.Op != factorexpr.OpColumn && node.Op != factorexpr.OpConst && !node.Scalar
}

func checkNeed(program *factorexpr.Program, need []factorexpr.Interval, length int) error {
	for index, interval := range need {
		if interval.Empty() || program.Nodes[index].Op == factorexpr.OpConst || program.Nodes[index].Scalar {
			continue
		}
		if interval.Start < 0 || interval.End >= length {
			return fmt.Errorf("网格不足：计算需要网格下标 [%d, %d]，面板只有 [0, %d]", interval.Start, interval.End, length-1)
		}
	}
	return nil
}
