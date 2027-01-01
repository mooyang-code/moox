package sim

import (
	"context"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// AgeProber 给出一根 bar 判定 n 根年龄的探针：View/离线来源按历史行（frame.Presence），“因子现算”来源按引擎给的根数。
type AgeProber interface {
	Probe(n int, bar period.PeriodBoundaries) frame.AgeProbe
}

// MarketSegment 是一个市场一段读取的结果：行、年龄探针，以及各附加来源这一段的行（来源名 → 行）。
type MarketSegment struct {
	Rows    frame.RangeRows
	Ages    AgeProber
	Sources map[string]frame.RangeRows
}

// SubjectProvider 按 barEnd 返回一个市场在该时刻的标的清单及 Active/Suspended 状态。
// 离线研究由 universe 与 tradable 驱动：未上市与已退市标的 Active=false, Suspended=false；
// 停牌标的 Active=false, Suspended=true；正常可交易标的 Active=true, Suspended=false。
// 返回的切片在当根求值期间不得被调用方改写，也不得跨市场复用同一底层数组。
type SubjectProvider func(barEnd time.Time) []frame.Subject

// Market 描述仿真中的一个市场及其标的清单来源。
// 线上回放传入静态 Subjects（全部 Active=true）以保持既有对照结果不变；
// 离线研究传入 SubjectsAt 按 barEnd 动态返回每个标的的上市/停牌/退市状态。
type Market struct {
	Market     string
	Subjects   []frame.Subject
	SubjectsAt SubjectProvider
}

// SubjectsForBar 返回 barEnd 时刻该市场的标的清单。
func (m Market) SubjectsForBar(barEnd time.Time) []frame.Subject {
	if m.SubjectsAt != nil {
		return m.SubjectsAt(barEnd)
	}
	return m.Subjects
}

// BarSource 是仿真主帧的输入来源：按段给出各市场的行情/因子行、年龄探针与附加来源行。
// 线上由 viewSource / computeSource 实现，离线由 Parquet 快照 / 因子缓存实现。
type BarSource interface {
	Load(ctx context.Context, bars []period.PeriodBoundaries, nextParams engine.ParamSet) (map[string]MarketSegment, error)
	// End 返回当前有效终点（不含）；零值表示未截短，非零时可用于处理线上 View 索引换代后的截短。
	End() time.Time
	// Applied 返回这一根（bar_start 的 Unix 秒）生效的可变成员参数；没有时返回 nil。
	Applied(key int64) engine.ParamSet
	// Rejected 返回这一根被拒绝的逐期提交参数说明；没有时返回 nil。
	Rejected(key int64) []string
	Close(ctx context.Context) error
}

// MemorySource 是基于纯内存 MarketSegment 的 BarSource 实现，供离线研究与测试直接使用。
type MemorySource struct {
	Segments map[string]MarketSegment
	EndTime  time.Time
}

func (m *MemorySource) Load(_ context.Context, _ []period.PeriodBoundaries, _ engine.ParamSet) (map[string]MarketSegment, error) {
	return m.Segments, nil
}

// Fork 返回共享只读行情与历史页位图、但为每个不同的 *frame.Presence 分配独立 passed 集合的轻量副本。
// 若同一次 MemorySource 内多个市场原本共用同一个 *frame.Presence，副本内保持同样共享关系。
func (m *MemorySource) Fork() *MemorySource {
	if m == nil {
		return nil
	}
	segs := make(map[string]MarketSegment, len(m.Segments))
	forkedByPtr := make(map[*frame.Presence]*frame.Presence, len(m.Segments))
	for k, seg := range m.Segments {
		if p, ok := seg.Ages.(*frame.Presence); ok && p != nil {
			cp, seen := forkedByPtr[p]
			if !seen {
				cp = p.Fork()
				forkedByPtr[p] = cp
			}
			seg.Ages = cp
		}
		segs[k] = seg
	}
	return &MemorySource{Segments: segs, EndTime: m.EndTime}
}

func (m *MemorySource) End() time.Time                { return m.EndTime }
func (m *MemorySource) Applied(int64) engine.ParamSet { return nil }
func (m *MemorySource) Rejected(int64) []string       { return nil }
func (m *MemorySource) Close(context.Context) error   { return nil }
