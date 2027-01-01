// Package frame 负责策略引擎帧的纯内存装配：标的集合划分、年龄判定与 3-bar 容忍探针、
// 附加列来源按 as-of 合并，以及引擎帧组装。本包不依赖 Storage/Factor/tRPC 或任何业务模块。
package frame

import (
	"fmt"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// ParamDecl 是因子定义声明的一个可调参数。
type ParamDecl = dsl.ParamDecl

// AgeProbeColumn 是年龄探针读取的价格列：只要该列在目标窗口内有行，就认为标的已有足够历史。
const AgeProbeColumn = "close"

// Subject 是策略关注的一个标的及其在当前时刻的状态；策略的标的 ID 就是 SubjectID。
type Subject struct {
	SubjectID string
	SeriesTag string
	Active    bool
	// Suspended 表示标的不活跃只是因为停牌（成员仍在标签里、交易状态是 suspended）：已持有的保持持仓，
	// 没持有的不进全集。delisted 或被移出标签的不算。
	Suspended bool
}

// Row 是单个市场一根 bar 上一个标的的数值行。Params 是 __params 列解析出的各成员实际参数
// （成员键 → 参数名 → 值），未读取或无值时为空。
type Row struct {
	SubjectID string
	SeriesTag string
	DataTime  time.Time
	Values    map[string]float64
	Params    map[string]map[string]float64
}

// RangeRows 是一段读取整理后的行：bar_start（Unix 秒）→ subject_id → 行；
// Ambiguous 记录同一标的同一周期出现多个序列的 bar 与标的（bar_start → subject_id → 说明），
// 这些标的在该 bar 上的行不能用于估值。
type RangeRows struct {
	Bars      map[int64]map[string]Row
	Ambiguous map[int64]map[string]string
	// Revision 是这段读取时底层返回的修订号（线上 View 来源用于同段固定修订号；离线为 0）。
	Revision uint64
}

// SkipError 表示本期不能求值但不是基础设施问题：记录为 skipped。
// Cause 是底层原文（可能是英文），只经 Unwrap 留给日志，不进入说明。
type SkipError struct {
	Reason string
	Detail string
	Cause  error
}

func (e *SkipError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Error 只返回说明：同一个错误也会出现在启用与回放的报错里，那里没有“本期”的语境。
func (e *SkipError) Error() string {
	if e == nil {
		return "本期跳过"
	}
	if e.Detail == "" {
		return fmt.Sprintf("本期跳过（%s）", e.Reason)
	}
	return e.Detail
}

// 跳过原因。
const (
	SkipConfigError     = "config_error"
	SkipAmbiguousSeries = "ambiguous_series"
	// SkipMarketFailed 表示本期没有可用的市场：选币市场、或全部市场本期整体不可用（因子被整体跳过，或某个因子在这个市场里失败的
	// 标的占比超过 max_missing）。单市场策略的因子被整体跳过也记这个原因。
	SkipMarketFailed = "market_failed"
	// SkipHistoryInsufficient 表示当前覆盖的历史不足以判断 min_age_bars，不能把标的当作新上市剔除。
	SkipHistoryInsufficient = "history_insufficient"
)

// GroupBarRows 按标的归并单根 bar 的行；同一标的出现多个序列标签时返回 *SkipError(SkipAmbiguousSeries)。
func GroupBarRows(rows []Row) (map[string]Row, error) {
	grouped := make(map[string]Row, len(rows))
	tags := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.SubjectID == "" {
			continue
		}
		if tag, seen := tags[row.SubjectID]; seen && tag != row.SeriesTag {
			return nil, &SkipError{
				Reason: SkipAmbiguousSeries,
				Detail: fmt.Sprintf("标的 %s 在同一周期有多个序列（%s、%s）", row.SubjectID, tag, row.SeriesTag),
			}
		}
		tags[row.SubjectID] = row.SeriesTag
		grouped[row.SubjectID] = row
	}
	return grouped, nil
}

// GroupRows 按 bar_start 与标的整理一批行：同一标的同一周期有多个序列时记入 Ambiguous。
func GroupRows(rows []Row) RangeRows {
	result := RangeRows{
		Bars:      make(map[int64]map[string]Row),
		Ambiguous: make(map[int64]map[string]string),
	}
	tags := make(map[int64]map[string]string)
	markAmbiguous := func(key int64, subjectID, detail string) {
		if result.Ambiguous[key] == nil {
			result.Ambiguous[key] = make(map[string]string)
		}
		result.Ambiguous[key][subjectID] = detail
	}
	for _, row := range rows {
		if row.SubjectID == "" {
			continue
		}
		key := row.DataTime.Unix()
		if result.Bars[key] == nil {
			result.Bars[key] = make(map[string]Row)
			tags[key] = make(map[string]string)
		}
		if tag, seen := tags[key][row.SubjectID]; seen && tag != row.SeriesTag {
			markAmbiguous(key, row.SubjectID, fmt.Sprintf("标的 %s 在同一周期有多个序列（%s、%s）", row.SubjectID, tag, row.SeriesTag))
			continue
		}
		tags[key][row.SubjectID] = row.SeriesTag
		result.Bars[key][row.SubjectID] = row
	}
	return result
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func uniqueSorted(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = struct{}{}
		}
	}
	return sortedKeys(set)
}
