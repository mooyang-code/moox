package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// SourceAbsence 是已确认“行情源没有”的一段连续 K 线：[From, To) 共 Bars 根。
type SourceAbsence struct {
	SpaceID   string
	DatasetID string
	Frequency string
	SubjectID string
	From      time.Time
	To        time.Time
	Bars      int
	CreatedAt time.Time
}

type sourceAbsenceRow struct {
	SpaceID   string `gorm:"column:c_space_id;primaryKey"`
	DatasetID string `gorm:"column:c_dataset_id;primaryKey"`
	Frequency string `gorm:"column:c_frequency;primaryKey"`
	SubjectID string `gorm:"column:c_subject_id;primaryKey"`
	From      int64  `gorm:"column:c_from;primaryKey"`
	To        int64  `gorm:"column:c_to"`
	Bars      int    `gorm:"column:c_bars"`
	CreatedAt int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
}

func (sourceAbsenceRow) TableName() string { return "t_collector_source_absences" }

// upsertSourceAbsence 写入一段已确认的缺失；同一标的同一起点重复确认时取更长的区间。
const upsertSourceAbsence = `INSERT INTO t_collector_source_absences (c_space_id, c_dataset_id, c_frequency, c_subject_id, c_from, c_to, c_bars, c_ctime)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (c_space_id, c_dataset_id, c_frequency, c_subject_id, c_from) DO UPDATE SET c_to = MAX(c_to, excluded.c_to), c_bars = MAX(c_bars, excluded.c_bars)`

// AddAbsences 记录已确认的行情源缺失；同一起点重复确认时取更长的区间。
func (r *BackfillRepository) AddAbsences(ctx context.Context, absences []SourceAbsence) error {
	if err := r.ready(); err != nil {
		return err
	}
	if len(absences) == 0 {
		return nil
	}
	now := nowUnixMilli()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, absence := range absences {
			if !absence.From.Before(absence.To) {
				return fmt.Errorf("absence range of %s is empty", absence.SubjectID)
			}
			if err := tx.Exec(upsertSourceAbsence,
				absence.SpaceID, absence.DatasetID, absence.Frequency, absence.SubjectID, toUnixMilli(absence.From), toUnixMilli(absence.To), absence.Bars, now).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// AbsencesIn 返回与 [from, to) 相交的已确认缺失；subjects 为空表示全部标的。
func (r *BackfillRepository) AbsencesIn(ctx context.Context, spaceID, datasetID, frequency string, subjects []string, from, to time.Time) ([]SourceAbsence, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	query := r.db.WithContext(ctx).Where("c_space_id = ? AND c_dataset_id = ? AND c_frequency = ? AND c_from < ? AND c_to > ?", spaceID, datasetID, frequency, toUnixMilli(to), toUnixMilli(from))
	if len(subjects) > 0 {
		query = query.Where("c_subject_id IN ?", subjects)
	}
	var rows []sourceAbsenceRow
	if err := query.Order("c_subject_id, c_from").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]SourceAbsence, 0, len(rows))
	for _, row := range rows {
		out = append(out, SourceAbsence{SpaceID: row.SpaceID, DatasetID: row.DatasetID, Frequency: row.Frequency, SubjectID: row.SubjectID, From: fromUnixMilli(row.From), To: fromUnixMilli(row.To), Bars: row.Bars, CreatedAt: fromUnixMilli(row.CreatedAt)})
	}
	return out, nil
}

// LatestAbsencesIn 返回数据集在 [from, to) 内全部标的已确认缺失的区间里结束时间最新的 limit 段（从新到旧）。
func (r *BackfillRepository) LatestAbsencesIn(ctx context.Context, spaceID, datasetID, frequency string, from, to time.Time, limit int) ([]SourceAbsence, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var rows []sourceAbsenceRow
	if err := r.db.WithContext(ctx).Where("c_space_id = ? AND c_dataset_id = ? AND c_frequency = ? AND c_from < ? AND c_to > ?", spaceID, datasetID, frequency, toUnixMilli(to), toUnixMilli(from)).
		Order("c_to DESC, c_subject_id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]SourceAbsence, 0, len(rows))
	for _, row := range rows {
		out = append(out, SourceAbsence{SpaceID: row.SpaceID, DatasetID: row.DatasetID, Frequency: row.Frequency, SubjectID: row.SubjectID, From: fromUnixMilli(row.From), To: fromUnixMilli(row.To), Bars: row.Bars, CreatedAt: fromUnixMilli(row.CreatedAt)})
	}
	return out, nil
}

// AbsentBars 返回空间每个“数据集|频率”已确认缺失的总根数。
func (r *BackfillRepository) AbsentBars(ctx context.Context, spaceID string) (map[string]int, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	type sumRow struct {
		DatasetID string `gorm:"column:c_dataset_id"`
		Frequency string `gorm:"column:c_frequency"`
		Bars      int    `gorm:"column:n"`
	}
	var rows []sumRow
	if err := r.db.WithContext(ctx).Model(&sourceAbsenceRow{}).Select("c_dataset_id, c_frequency, SUM(c_bars) AS n").Where("c_space_id = ?", spaceID).Group("c_dataset_id, c_frequency").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, row := range rows {
		out[row.DatasetID+"|"+row.Frequency] = row.Bars
	}
	return out, nil
}

// ClearAbsences 清掉一个数据集（某个频率）全部已确认缺失，返回清掉的区间数。
func (r *BackfillRepository) ClearAbsences(ctx context.Context, spaceID, datasetID, frequency string) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	spaceID, datasetID, frequency = strings.TrimSpace(spaceID), strings.TrimSpace(datasetID), strings.TrimSpace(frequency)
	if spaceID == "" || datasetID == "" || frequency == "" {
		return 0, fmt.Errorf("space_id, dataset_id and frequency are required")
	}
	result := r.db.WithContext(ctx).Where("c_space_id = ? AND c_dataset_id = ? AND c_frequency = ?", spaceID, datasetID, frequency).Delete(&sourceAbsenceRow{})
	return result.RowsAffected, result.Error
}

// AbsenceDatasets 返回空间在 t_collector_source_absences 中存在记录的全部数据集 ID（去重排序）。
func (r *BackfillRepository) AbsenceDatasets(ctx context.Context, spaceID string) ([]string, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return nil, fmt.Errorf("space_id is required")
	}
	var datasetIDs []string
	if err := r.db.WithContext(ctx).Model(&sourceAbsenceRow{}).
		Distinct("c_dataset_id").
		Where("c_space_id = ?", spaceID).
		Order("c_dataset_id").
		Pluck("c_dataset_id", &datasetIDs).Error; err != nil {
		return nil, err
	}
	return datasetIDs, nil
}

// CleanupAbsencesBefore 删除空间内指定数据集结束时刻不晚于 before（c_to <= before）的已确认缺失记录；
// 与 [before, +∞) 仍有交集（c_to > before）的记录保留。返回删除的行数。
func (r *BackfillRepository) CleanupAbsencesBefore(ctx context.Context, spaceID, datasetID string, before time.Time) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	spaceID, datasetID = strings.TrimSpace(spaceID), strings.TrimSpace(datasetID)
	if spaceID == "" || datasetID == "" {
		return 0, fmt.Errorf("space_id and dataset_id are required")
	}
	if before.IsZero() {
		return 0, fmt.Errorf("before time is required")
	}
	result := r.db.WithContext(ctx).
		Where("c_space_id = ? AND c_dataset_id = ? AND c_to <= ?", spaceID, datasetID, toUnixMilli(before)).
		Delete(&sourceAbsenceRow{})
	return result.RowsAffected, result.Error
}
