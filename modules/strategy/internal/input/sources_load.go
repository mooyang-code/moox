package input

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// referenceLoad 是一期里一个参考市场的年龄判定输入：参考 View（带覆盖统计）与参考数据集的活跃标的。
type referenceLoad struct {
	market string
	view   upstream.ViewInfo
	active map[string]upstream.Subject
}

// loadReferences 读取参考市场的 View 与活跃标的：参考市场只做年龄探针（修订号不固定），不读行、不进帧。
func (l Loader) loadReferences(ctx context.Context, spaceID string, resolved Resolved) ([]*referenceLoad, error) {
	if len(resolved.References) == 0 {
		return nil, nil
	}
	loads := make([]*referenceLoad, 0, len(resolved.References))
	for _, market := range sortedKeys(resolved.References) {
		task := resolved.References[market]
		view, err := l.Client.GetView(ctx, spaceID, task.DatasetID)
		if err != nil {
			return nil, err
		}
		if view.Status != "" && view.Status != "active" {
			return nil, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("参考市场的 View %s 的状态是 %s，不再提供数据，请重新绑定实例", task.DatasetID, view.Status)}
		}
		if view.ActiveIndexID == "" {
			return nil, fmt.Errorf("参考市场的 View %s 没有活动索引", task.DatasetID)
		}
		if !strings.EqualFold(view.Frequency, resolved.Bar) {
			return nil, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("参考市场的 View %s 的周期已变化，请重新启用实例", task.DatasetID)}
		}
		if view, err = WithCoverage(ctx, l.Client, spaceID, view, false); err != nil {
			return nil, err
		}
		subjects, err := l.Client.ListDatasetSubjects(ctx, spaceID, view.DatasetID)
		if err != nil {
			return nil, err
		}
		active := make(map[string]upstream.Subject, len(subjects))
		for _, subject := range subjects {
			if subject.Active {
				active[subject.SubjectID] = subject
			}
		}
		loads = append(loads, &referenceLoad{market: market, view: view, active: active})
	}
	return loads, nil
}

// mergeSources 按 as-of 读附加来源，把来源列以 来源名.列名 并进帧里各市场的行（见 MergeSourceRows）。每个来源在每个主帧市场上
// 读一次：只读应读的那一根（ClosedPeriod(来源日历, 来源周期, 主帧 BarEnd)），修订号不固定、读回服务端当前的修订号。
// down 里的来源任务本期不读（汇合 bar 上来源的因子被整体跳过），它的列按缺数处理；键是 dsl.TaskKey(来源名, 市场)，
// 只有被跳过的那个市场不读。返回各来源 View 读到的修订号（View → 修订号）。
func (l Loader) mergeSources(ctx context.Context, spaceID string, resolved Resolved, program *dsl.Program, barEnd time.Time, down map[string]string, frame *engine.Frame, unavailable map[string]string) (map[string]uint64, error) {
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
		period, _, err := source.Period(barEnd)
		if err != nil {
			return nil, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("来源 %s 的周期无法换算：%v", name, err)}
		}
		for _, market := range resolved.Markets() {
			if unavailable[market] != "" || down[dsl.TaskKey(name, market)] != "" || len(frame.Markets[market].Rows) == 0 {
				continue
			}
			subjects := frame.Markets[market].Rows
			task := source.Tasks[market]
			view, err := l.Client.GetView(ctx, spaceID, task.DatasetID)
			if err != nil {
				return nil, err
			}
			if view.Status != "" && view.Status != "active" {
				return nil, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("来源 %s 的 View %s 的状态是 %s，不再提供数据，请重新绑定实例", name, task.DatasetID, view.Status)}
			}
			if view.ActiveIndexID == "" {
				return nil, fmt.Errorf("来源 %s 的 View %s 没有活动索引", name, task.DatasetID)
			}
			if !strings.EqualFold(view.Frequency, source.Bar) {
				return nil, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("来源 %s 的 View %s 的周期已变化，请重新启用实例", name, task.DatasetID)}
			}
			if missing := missingViewColumns(view, columns); len(missing) > 0 {
				return nil, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("列 %s 已不存在于来源 %s 的 View %s，请重新启用实例", strings.Join(missing, "、"), name, task.DatasetID)}
			}
			selected := make([]upstream.Subject, 0, len(subjects))
			for _, id := range sortedKeys(subjects) {
				selected = append(selected, upstream.Subject{SubjectID: id})
			}
			query := upstream.Query{DatasetID: view.DatasetID, Frequency: view.Frequency, Subjects: selected, Start: period.StorageStart, End: period.StorageStart.Add(time.Nanosecond), Columns: columns, ExpectedIndexID: view.ActiveIndexID}
			rows, revision, err := l.Client.QueryRows(ctx, spaceID, query)
			if err != nil {
				return nil, err
			}
			revisions[view.DatasetID] = revision
			picked, err := sourceRowsOf(rows, period.StorageStart)
			if err != nil {
				return nil, err
			}
			MergeSourceRows(frame.Markets[market].Rows, name, picked)
		}
	}
	return revisions, nil
}

// sourceRowsOf 从来源读回的行里取应读那一根（data_time 等于 start）的行，按标的归并。
// 读到的不是应读的那一根（比应有的最新一根旧，即来源缺了一期）的行不取，这些标的的来源列按缺数处理。
func sourceRowsOf(rows []upstream.Row, start time.Time) (map[string]upstream.Row, error) {
	picked := make([]upstream.Row, 0, len(rows))
	for _, row := range rows {
		if row.DataTime.Equal(start) {
			picked = append(picked, row)
		}
	}
	return groupRows(picked)
}

// MergeSourceRows 把一个来源的行并进帧里一个市场的行：列名加上 来源名. 前缀；行的列表复制一份再改，不改动读回的原始行。
func MergeSourceRows(rows map[string]engine.Row, name string, source map[string]upstream.Row) {
	for id, row := range rows {
		got, ok := source[id]
		if !ok || len(got.Values) == 0 {
			continue
		}
		values := maps.Clone(row.Values)
		if values == nil {
			values = make(map[string]float64, len(got.Values))
		}
		for column, value := range got.Values {
			values[dsl.SourceColumn(name, column)] = value
		}
		row.Values = values
		rows[id] = row
	}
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
