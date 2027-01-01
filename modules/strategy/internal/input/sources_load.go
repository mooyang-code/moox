package input

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
)

// mergeSources 按 as-of 读附加来源，把来源列以 来源名.列名 并进帧里各市场的行（见 frame.MergeSourceRows）。每个来源在每个主帧市场上
// 读一次：只读应读的那一根（ClosedPeriod(来源日历, 来源周期, 主帧 BarEnd)），修订号不固定、读回服务端当前的修订号。
// down 里的来源任务本期不读（汇合 bar 上来源的因子被整体跳过），它的列按缺数处理；键是 dsl.TaskKey(来源名, 市场)，
// 只有被跳过的那个市场不读。返回各来源 View 读到的修订号（View → 修订号）。
func (l Loader) mergeSources(ctx context.Context, spaceID string, resolved Resolved, program *dsl.Program, barEnd time.Time, down map[string]string, f *engine.Frame, unavailable map[string]string) (map[string]uint64, error) {
	if !resolved.HasSources() {
		return nil, nil
	}
	revisions := map[string]uint64{}
	for _, name := range resolved.SourceNames() {
		columns := program.SourceColumns[name]
		if len(columns) == 0 {
			continue
		}
		source := resolved.Sources[name]
		boundary, err := source.Period(barEnd)
		if err != nil {
			return nil, &frame.SkipError{Reason: frame.SkipConfigError, Detail: fmt.Sprintf("来源 %s 的周期无法换算：%v", name, err)}
		}
		for _, market := range resolved.Markets() {
			if unavailable[market] != "" || down[dsl.TaskKey(name, market)] != "" || len(f.Markets[market].Rows) == 0 {
				continue
			}
			subjects := f.Markets[market].Rows
			task := source.Tasks[market]
			view, err := l.Client.GetView(ctx, spaceID, task.DatasetID)
			if err != nil {
				return nil, err
			}
			if view.Status != "" && view.Status != "active" {
				return nil, &frame.SkipError{Reason: frame.SkipConfigError, Detail: fmt.Sprintf("来源 %s 的 View %s 的状态是 %s，不再提供数据，请重新绑定实例", name, task.DatasetID, view.Status)}
			}
			if view.ActiveIndexID == "" {
				return nil, fmt.Errorf("来源 %s 的 View %s 没有活动索引", name, task.DatasetID)
			}
			if !sameBar(view.Frequency, source.Bar) {
				return nil, &frame.SkipError{Reason: frame.SkipConfigError, Detail: fmt.Sprintf("来源 %s 的 View %s 的周期已变化，请重新启用实例", name, task.DatasetID)}
			}
			if missing := missingViewColumns(view, columns); len(missing) > 0 {
				return nil, &frame.SkipError{Reason: frame.SkipConfigError, Detail: fmt.Sprintf("列 %s 已不存在于来源 %s 的 View %s，请重新启用实例", strings.Join(missing, "、"), name, task.DatasetID)}
			}
			selected := make([]frame.Subject, 0, len(subjects))
			for _, id := range sortedKeys(subjects) {
				selected = append(selected, frame.Subject{SubjectID: id})
			}
			query := upstream.Query{DatasetID: view.DatasetID, Frequency: view.Frequency, Subjects: selected, Start: boundary.StorageStart, End: boundary.StorageStart.Add(time.Nanosecond), Columns: columns, ExpectedIndexID: view.ActiveIndexID}
			rows, revision, err := l.Client.QueryRows(ctx, spaceID, query)
			if err != nil {
				return nil, err
			}
			revisions[view.DatasetID] = revision
			picked, err := sourceRowsOf(rows, boundary.StorageStart)
			if err != nil {
				return nil, err
			}
			frame.MergeSourceRows(f.Markets[market].Rows, name, picked)
		}
	}
	return revisions, nil
}

// sourceRowsOf 从来源读回的行里取应读那一根（data_time 等于 start）的行，按标的归并。
// 读到的不是应读的那一根（比应有的最新一根旧，即来源缺了一期）的行不取，这些标的的来源列按缺数处理。
func sourceRowsOf(rows []frame.Row, start time.Time) (map[string]frame.Row, error) {
	picked := make([]frame.Row, 0, len(rows))
	for _, row := range rows {
		if row.DataTime.Equal(start) {
			picked = append(picked, row)
		}
	}
	return frame.GroupBarRows(picked)
}

// missingViewColumns 返回 columns 里 View 已不提供的列。
func missingViewColumns(view upstream.ViewInfo, columns []string) []string {
	available := make(map[string]struct{}, len(view.Columns))
	for _, column := range view.Columns {
		available[column.Name] = struct{}{}
	}
	var missing []string
	for _, column := range columns {
		if _, ok := available[column]; !ok {
			missing = append(missing, column)
		}
	}
	return missing
}
