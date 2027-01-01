package input

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// NewAgeProbe 构造每期一次、判定 n 根年龄的探针查询：读取年龄窗口内的 close 列，有行即满足。
// revision 应与当期主查询一致；活跃序列的覆盖起点（CoverageStartAt）晚于目标根时无法判断年龄，返回 history_insufficient。
// market 是 View 所属的市场，通过记录按（View、市场）保存。
func NewAgeProbe(client upstream.Client, spaceID string, resolved Resolved, n int, view upstream.ViewInfo, market string, subjects map[string]frame.Subject, barStart time.Time, revision uint64, meta *MetaCache) frame.AgeProbe {
	return func(ctx context.Context, instruments []string) (map[string]struct{}, error) {
		if n <= 0 || len(instruments) == 0 {
			all := make(map[string]struct{}, len(instruments))
			for _, id := range instruments {
				all[id] = struct{}{}
			}
			return all, nil
		}
		from, to, err := frame.AgeWindow(resolved.Calendar, resolved.Bar, barStart, n)
		if err != nil {
			// 日历换算是确定性的（数据不变、重试结果不变）：记 config_error，而不是按基础设施错误重试到预算耗尽。
			return nil, &frame.SkipError{Reason: frame.SkipConfigError, Detail: fmt.Sprintf("%s 的探针窗口无法换算：%v", resolved.AgeLabel(n), err)}
		}
		if target, start := to.Add(-time.Nanosecond), CoverageStartAt(view, resolved, barStart); !start.IsZero() && target.Before(start) {
			return nil, &frame.SkipError{Reason: frame.SkipHistoryInsufficient, Detail: fmt.Sprintf("%s 需要 %s 的数据，但 View %s 的活跃序列当前最早只覆盖到 %s", resolved.AgeLabel(n), period.PeriodLabel(resolved.Calendar, resolved.Bar, target), view.DatasetID, period.PeriodLabel(resolved.Calendar, resolved.Bar, start))}
		}
		// 已证明年龄足够的标的直接放行，只探针其余的；全部已知时不发查询。
		cacheKey := AgeKey{SpaceID: spaceID, DatasetID: view.DatasetID, IndexID: view.ActiveIndexID, MinAgeBars: n, Market: market}
		candidates := instruments
		var hits []string
		if meta != nil {
			hits, candidates = meta.ageSplit(cacheKey, instruments)
		}
		satisfied := make(map[string]struct{}, len(instruments))
		for _, id := range hits {
			satisfied[id] = struct{}{}
		}
		if len(candidates) == 0 {
			return satisfied, nil
		}
		selected := make([]frame.Subject, 0, len(candidates))
		for _, id := range candidates {
			if subject, ok := subjects[id]; ok {
				selected = append(selected, subject)
			}
		}
		rows, _, err := client.QueryRows(ctx, spaceID, upstream.Query{DatasetID: view.DatasetID, Frequency: view.Frequency, Subjects: selected, Start: from, End: to, Columns: []string{frame.AgeProbeColumn}, ExpectedIndexID: view.ActiveIndexID, ExpectedRevision: revision})
		if err != nil {
			return nil, fmt.Errorf("年龄探针查询：%w", err)
		}
		var passed []string
		for _, row := range rows {
			if _, ok := subjects[row.SubjectID]; ok {
				if _, dup := satisfied[row.SubjectID]; !dup {
					passed = append(passed, row.SubjectID)
				}
				satisfied[row.SubjectID] = struct{}{}
			}
		}
		if meta != nil {
			meta.ageRecord(cacheKey, passed)
		}
		if len(satisfied) == 0 {
			// 候选全部不满足时，确认窗口内整个数据集是否有数据：一行都没有说明是历史缺口（停机、维护），
			// 不能把全部标的当作新上市剔除。只需确认有一行。
			all := make([]frame.Subject, 0, len(subjects))
			for _, subject := range subjects {
				all = append(all, subject)
			}
			sort.Slice(all, func(i, j int) bool { return all[i].SubjectID < all[j].SubjectID })
			confirm := upstream.Query{DatasetID: view.DatasetID, Frequency: view.Frequency, Subjects: all, Start: from, End: to, Columns: []string{frame.AgeProbeColumn}, ExpectedIndexID: view.ActiveIndexID, ExpectedRevision: revision, Limit: 1}
			present, _, err := client.QueryRows(ctx, spaceID, confirm)
			if err != nil {
				return nil, fmt.Errorf("年龄探针确认查询：%w", err)
			}
			if len(present) == 0 {
				return nil, &frame.SkipError{Reason: frame.SkipHistoryInsufficient, Detail: fmt.Sprintf("%s 的探针窗口 %s 至 %s 内整个数据集都没有数据（历史缺口），无法判断上市时间", resolved.AgeLabel(n), period.PeriodLabel(resolved.Calendar, resolved.Bar, from), period.PeriodLabel(resolved.Calendar, resolved.Bar, to.Add(-time.Nanosecond)))}
			}
		}
		return satisfied, nil
	}
}
