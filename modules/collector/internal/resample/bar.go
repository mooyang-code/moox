package resample

import (
	"fmt"
	"math"
	"time"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
)

// TaskSpec 是聚合所需的不可变输入输出契约。
type TaskSpec struct {
	TaskID          string
	SpaceID         string
	SourceDatasetID string
	SourceFrequency FixedFrequency
	SourceSeriesTag string
	TargetDatasetID string
	TargetFrequency FixedFrequency
	OutputFields    []string
	// Rules 是本次重采样实际读取、归约与写入的列规则（标准归约规则表 ∩ 源数据集活跃列 ∩ OutputFields）。
	Rules []FieldRule
}

// HasShiftedRule 报告任务是否包含按同序号整点桶平移窗口取源行的列规则（如 funding_rate）。
func (s TaskSpec) HasShiftedRule() bool {
	for _, rule := range s.Rules {
		if rule.AlignEpochBucket {
			return true
		}
	}
	return false
}

// ShiftDelta 返回平移窗口相对目标桶起点向前平移的时长 Δ = 目标偏移 - 源偏移。
// 任务不含平移列或目标与源偏移相同时（含无偏移目标与逐级同偏移合成）返回 0。
func (s TaskSpec) ShiftDelta() time.Duration {
	if !s.HasShiftedRule() {
		return 0
	}
	delta := s.TargetFrequency.Offset - s.SourceFrequency.Offset
	if delta <= 0 {
		return 0
	}
	return delta
}

// shiftedWindowTimes 按 [bucket.Start - delta, bucket.End - delta) 以源基础周期步进生成平移窗口的全部源时刻。
func shiftedWindowTimes(bucket barclock.Bucket, sourcePeriod, delta time.Duration) []time.Time {
	if sourcePeriod <= 0 {
		return nil
	}
	start := bucket.Start.UTC().Add(-delta)
	end := bucket.End.UTC().Add(-delta)
	if !end.After(start) {
		return nil
	}
	count := int(end.Sub(start) / sourcePeriod)
	if count <= 0 {
		return nil
	}
	out := make([]time.Time, count)
	for i := range out {
		out[i] = start.Add(time.Duration(i) * sourcePeriod)
	}
	return out
}

// SourceBar 是一根已解码的源 K 线；列值按列规则表动态存放，不含市场专属字段。
type SourceBar struct {
	SpaceID   string
	DatasetID string
	SubjectID string
	Frequency string
	DataTime  time.Time
	SeriesTag string
	Values    map[string]FieldValue
}

// Result 是一根完整的目标 K 线。
type Result struct {
	SpaceID   string
	DatasetID string
	SubjectID string
	Frequency string
	DataTime  time.Time
	SeriesTag string
	Values    map[string]FieldValue
}

// Aggregate 把一个桶内全部应有的源 K 线按 spec.Rules 声明的归约算子聚合成一根目标 K 线。
// expected 是主窗口应有的源 K 线开盘时刻（升序，由 barclock 给出，已剔除主窗口的确认缺失）；
// 常规列按 expected 取主窗口源行，少一根都不输出半根；
// 标记了 AlignEpochBucket 的列（如 funding_rate）按 [bucket.Start - Δ, bucket.End - Δ) 的完整源窗口聚合，
// 该窗口内缺任意一根源行（含无更早行与确认缺失）时仅该列输出 NULL，其余列照常写出。
func Aggregate(spec TaskSpec, subjectID string, bucket barclock.Bucket, expected []time.Time, rows []SourceBar) (Result, error) {
	if err := validateTaskSpec(spec); err != nil {
		return Result{}, err
	}
	if subjectID == "" {
		return Result{}, fmt.Errorf("subject ID is required")
	}
	if len(expected) == 0 {
		return Result{}, fmt.Errorf("bucket %s has no expected source bars", bucket.Key.Format(time.RFC3339))
	}

	hasShifted := spec.HasShiftedRule()
	if !hasShifted && len(rows) != len(expected) {
		return Result{}, fmt.Errorf("source window requires %d rows, got %d", len(expected), len(rows))
	}

	expectedSet := make(map[int64]struct{}, len(expected))
	for _, at := range expected {
		expectedSet[at.UTC().UnixNano()] = struct{}{}
	}
	var (
		shiftedTimes []time.Time
		shiftedSet   map[int64]struct{}
	)
	if hasShifted {
		shiftedTimes = shiftedWindowTimes(bucket, spec.SourceFrequency.Duration, spec.ShiftDelta())
		shiftedSet = make(map[int64]struct{}, len(shiftedTimes))
		for _, at := range shiftedTimes {
			shiftedSet[at.UTC().UnixNano()] = struct{}{}
		}
	}

	byTime := make(map[int64]SourceBar, len(rows))
	for i := range rows {
		row := rows[i]
		if err := validateSourceBarHeader(spec, subjectID, &row); err != nil {
			return Result{}, fmt.Errorf("source row %d: %w", i, err)
		}
		ts := row.DataTime.UTC().UnixNano()
		if _, dup := byTime[ts]; dup {
			return Result{}, fmt.Errorf("duplicate source row at %s", row.DataTime.UTC().Format(time.RFC3339Nano))
		}
		_, inMain := expectedSet[ts]
		_, inShifted := shiftedSet[ts]
		if !inMain && !inShifted {
			return Result{}, fmt.Errorf("unexpected source row at %s", row.DataTime.UTC().Format(time.RFC3339Nano))
		}
		byTime[ts] = row
	}

	mainRules := make([]FieldRule, 0, len(spec.Rules))
	shiftedRules := make([]FieldRule, 0, 1)
	for _, rule := range spec.Rules {
		if rule.AlignEpochBucket {
			shiftedRules = append(shiftedRules, rule)
		} else {
			mainRules = append(mainRules, rule)
		}
	}

	mainRows := make([]SourceBar, len(expected))
	for i, at := range expected {
		row, ok := byTime[at.UTC().UnixNano()]
		if !ok {
			return Result{}, fmt.Errorf("source window missing bar at %s", at.UTC().Format(time.RFC3339Nano))
		}
		if err := validateSourceBarValues(mainRules, &row); err != nil {
			return Result{}, fmt.Errorf("source row %d: %w", i, err)
		}
		mainRows[i] = row
	}

	var (
		shiftedRows     []SourceBar
		shiftedComplete bool
	)
	if len(shiftedRules) > 0 && len(shiftedTimes) > 0 {
		shiftedRows = make([]SourceBar, 0, len(shiftedTimes))
		shiftedComplete = true
		for i, at := range shiftedTimes {
			row, ok := byTime[at.UTC().UnixNano()]
			if !ok {
				shiftedComplete = false
				break
			}
			if err := validateSourceBarValues(shiftedRules, &row); err != nil {
				return Result{}, fmt.Errorf("shifted source row %d: %w", i, err)
			}
			shiftedRows = append(shiftedRows, row)
		}
	}

	values := make(map[string]FieldValue, len(spec.Rules))
	for _, rule := range spec.Rules {
		if rule.AlignEpochBucket {
			if !shiftedComplete {
				values[rule.Name] = FieldValue{Null: true}
				continue
			}
			reduced, err := reduceRule(rule, shiftedRows)
			if err != nil {
				return Result{}, err
			}
			values[rule.Name] = reduced
			continue
		}
		reduced, err := reduceRule(rule, mainRows)
		if err != nil {
			return Result{}, err
		}
		values[rule.Name] = reduced
	}

	return Result{
		SpaceID:   spec.SpaceID,
		DatasetID: spec.TargetDatasetID,
		SubjectID: subjectID,
		Frequency: spec.TargetFrequency.Storage,
		DataTime:  bucket.Key.UTC(),
		SeriesTag: spec.SourceSeriesTag,
		Values:    values,
	}, nil
}

func reduceRule(rule FieldRule, ordered []SourceBar) (FieldValue, error) {
	switch rule.Op {
	case ReduceFirst:
		val, ok := ordered[0].Values[rule.Name]
		if !ok || val.Null {
			return FieldValue{Null: true}, nil
		}
		return val, nil
	case ReduceLast:
		val, ok := ordered[len(ordered)-1].Values[rule.Name]
		if !ok || val.Null {
			return FieldValue{Null: true}, nil
		}
		return val, nil
	case ReduceMax:
		best := ordered[0].Values[rule.Name].Float
		for i := 1; i < len(ordered); i++ {
			best = math.Max(best, ordered[i].Values[rule.Name].Float)
		}
		return FieldValue{Float: best}, nil
	case ReduceMin:
		best := ordered[0].Values[rule.Name].Float
		for i := 1; i < len(ordered); i++ {
			best = math.Min(best, ordered[i].Values[rule.Name].Float)
		}
		return FieldValue{Float: best}, nil
	case ReduceSum:
		sum := 0.0
		for i := range ordered {
			sum += ordered[i].Values[rule.Name].Float
			if !finite(sum) {
				return FieldValue{}, fmt.Errorf("source row %d: %s sum is not finite", i, rule.Name)
			}
		}
		return FieldValue{Float: sum}, nil
	case ReduceSumAllPresent:
		sum := 0.0
		for i := range ordered {
			val, ok := ordered[i].Values[rule.Name]
			if !ok || val.Null {
				return FieldValue{Null: true}, nil
			}
			sum += val.Float
			if !finite(sum) {
				return FieldValue{}, fmt.Errorf("source row %d: %s sum is not finite", i, rule.Name)
			}
		}
		return FieldValue{Float: sum}, nil
	case ReduceSumInt:
		var sum int64
		for i := range ordered {
			val, ok := ordered[i].Values[rule.Name]
			if !ok || val.Null {
				// 桶内任一根缺值就整列为 NULL，不拿部分和冒充整桶的值。
				return FieldValue{Null: true}, nil
			}
			v := val.Int
			if v > 0 && sum > math.MaxInt64-v {
				return FieldValue{}, fmt.Errorf("source row %d: %s sum overflows int64", i, rule.Name)
			}
			if v < 0 && sum < math.MinInt64-v {
				return FieldValue{}, fmt.Errorf("source row %d: %s sum underflows int64", i, rule.Name)
			}
			sum += v
		}
		return FieldValue{Int: sum}, nil
	default:
		return FieldValue{}, fmt.Errorf("unsupported reduce op %q for field %s", rule.Op, rule.Name)
	}
}

func validateTaskSpec(spec TaskSpec) error {
	if spec.TaskID == "" || spec.SpaceID == "" || spec.SourceDatasetID == "" || spec.SourceSeriesTag == "" || spec.TargetDatasetID == "" {
		return fmt.Errorf("resample task identity, source, target, and series tag are required")
	}
	if spec.SourceDatasetID == spec.TargetDatasetID {
		return fmt.Errorf("source and target Dataset IDs must differ")
	}
	if len(spec.Rules) == 0 {
		return fmt.Errorf("resample task requires at least one field rule")
	}
	if err := ValidateResamplePair(spec.SourceFrequency, spec.TargetFrequency); err != nil {
		return err
	}
	return ValidateTargetDatasetID(spec.TargetDatasetID)
}

func validateSourceBarHeader(spec TaskSpec, subjectID string, row *SourceBar) error {
	if row.SpaceID != spec.SpaceID || row.DatasetID != spec.SourceDatasetID {
		return fmt.Errorf("source Dataset key does not match task")
	}
	if row.SubjectID != subjectID {
		return fmt.Errorf("source subject does not match claim")
	}
	if row.Frequency != spec.SourceFrequency.Storage {
		return fmt.Errorf("source frequency does not match task")
	}
	if row.SeriesTag != spec.SourceSeriesTag {
		return fmt.Errorf("source series tag does not match task")
	}
	return nil
}

func validateSourceBarValues(rules []FieldRule, row *SourceBar) error {
	for _, rule := range rules {
		val, ok := row.Values[rule.Name]
		if !ok || val.Null {
			if rule.Nullable {
				continue
			}
			return fmt.Errorf("required field %s is missing", rule.Name)
		}
		switch rule.ValueType {
		case storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE:
			if !finite(val.Float) {
				return fmt.Errorf("field %s must be finite", rule.Name)
			}
			if rule.NonNegative && val.Float < 0 {
				return fmt.Errorf("field %s must not be negative", rule.Name)
			}
		case storagepb.FieldValueType_FIELD_VALUE_TYPE_INT:
			if rule.NonNegative && val.Int < 0 {
				return fmt.Errorf("field %s must not be negative", rule.Name)
			}
		}
	}
	return nil
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}
