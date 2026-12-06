package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/packages/seriesset"
	"gorm.io/gorm"
)

// SeriesTimelineEntry 是标的时间线的一行：一个采集数据集的一个频率从 EffectiveFrom（K 线开始时间，Unix 秒）起应有的序列。
// Series 为空表示从这一刻起不再采集。
type SeriesTimelineEntry struct {
	SpaceID       string
	DatasetID     string
	Frequency     string
	EffectiveFrom int64
	SeriesHash    string
	Series        []seriesset.Series
	LatenessS     int
	OutputFields  []string
}

type seriesTimelineRow struct {
	ID            int64  `gorm:"column:c_id;primaryKey;autoIncrement"`
	SpaceID       string `gorm:"column:c_space_id"`
	DatasetID     string `gorm:"column:c_dataset_id"`
	Frequency     string `gorm:"column:c_frequency"`
	EffectiveFrom int64  `gorm:"column:c_effective_from"`
	SeriesHash    string `gorm:"column:c_series_hash"`
	Series        string `gorm:"column:c_series"`
	LatenessS     int    `gorm:"column:c_lateness_s"`
	OutputFields  string `gorm:"column:c_output_fields"`
	CreatedAt     int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
}

func (seriesTimelineRow) TableName() string { return "t_collector_series_timeline" }

// SeriesTimelineRepository 保存标的时间线。行只由采集计划的对账写入（见 FetchPlanRepository 的 Create、Update、
// ReregisterAppliedPlan，都与计划记录在同一个事务里），检查、补采、收盘重取、健康度只读。
// 读取按写入先后重放；同一生效点后写的覆盖先写的；重新登记时整空间删除。
// 超出数据集保留期的旧行由维护轮每小时一次按分组清理（HistoryGroups + DeleteBefore），每个分组留一行作基线。
type SeriesTimelineRepository struct{ db *gorm.DB }

func NewSeriesTimelineRepository(db *gorm.DB) *SeriesTimelineRepository {
	return &SeriesTimelineRepository{db: db}
}

// ListBySpace 按写入先后返回该空间的全部时间线行。
func (r *SeriesTimelineRepository) ListBySpace(ctx context.Context, spaceID string) ([]SeriesTimelineEntry, error) {
	entries, _, _, err := r.ListBySpaceWithBounds(ctx, spaceID)
	return entries, err
}

// ListBySpaceWithBounds 按写入先后返回该空间的全部时间线行及其首尾 c_id（空表时首尾均为 0）。
func (r *SeriesTimelineRepository) ListBySpaceWithBounds(ctx context.Context, spaceID string) (entries []SeriesTimelineEntry, minID, maxID int64, err error) {
	if r == nil || r.db == nil {
		return nil, 0, 0, fmt.Errorf("series timeline repository is not initialized")
	}
	var rows []seriesTimelineRow
	if err := r.db.WithContext(ctx).Where("c_space_id = ?", strings.TrimSpace(spaceID)).Order("c_id ASC").Find(&rows).Error; err != nil {
		return nil, 0, 0, err
	}
	entries, err = decodeSeriesTimelineRows(rows)
	if err != nil {
		return nil, 0, 0, err
	}
	if len(rows) > 0 {
		minID, maxID = rows[0].ID, rows[len(rows)-1].ID
	}
	return entries, minID, maxID, nil
}

// TimelineStats 轻量查询空间时间线表的行数与首尾自增 ID，不读取大 JSON 列，用于内存缓存命中与删除检测。
func (r *SeriesTimelineRepository) TimelineStats(ctx context.Context, spaceID string) (count, minID, maxID int64, err error) {
	if r == nil || r.db == nil {
		return 0, 0, 0, fmt.Errorf("series timeline repository is not initialized")
	}
	var stats struct {
		Count int64 `gorm:"column:row_count"`
		MinID int64 `gorm:"column:min_id"`
		MaxID int64 `gorm:"column:max_id"`
	}
	err = r.db.WithContext(ctx).
		Raw(`SELECT COUNT(*) AS row_count, COALESCE(MIN(c_id), 0) AS min_id, COALESCE(MAX(c_id), 0) AS max_id FROM t_collector_series_timeline WHERE c_space_id = ?`, strings.TrimSpace(spaceID)).
		Scan(&stats).Error
	if err != nil {
		return 0, 0, 0, err
	}
	return stats.Count, stats.MinID, stats.MaxID, nil
}

// ListBySpaceAfter 按写入先后返回该空间 c_id 大于 afterID 的增量时间线行以及最后一条行的 c_id。
func (r *SeriesTimelineRepository) ListBySpaceAfter(ctx context.Context, spaceID string, afterID int64) (entries []SeriesTimelineEntry, lastID int64, err error) {
	if r == nil || r.db == nil {
		return nil, 0, fmt.Errorf("series timeline repository is not initialized")
	}
	var rows []seriesTimelineRow
	if err := r.db.WithContext(ctx).Where("c_space_id = ? AND c_id > ?", strings.TrimSpace(spaceID), afterID).Order("c_id ASC").Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	entries, err = decodeSeriesTimelineRows(rows)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) > 0 {
		lastID = rows[len(rows)-1].ID
	}
	return entries, lastID, nil
}

// SeriesTimelineGroup 是时间线里的一个分组：一个采集数据集的一个频率。
type SeriesTimelineGroup struct {
	DatasetID string
	Frequency string
}

// HistoryGroups 返回该空间里行数多于一行的分组：只有这些分组才可能有可清理的旧行，
// 维护轮据此决定要对哪些数据集读取保留期（在采的数据集基本都有多行，所以这层过滤省不下多少读取）。
func (r *SeriesTimelineRepository) HistoryGroups(ctx context.Context, spaceID string) ([]SeriesTimelineGroup, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("series timeline repository is not initialized")
	}
	var groups []SeriesTimelineGroup
	err := r.db.WithContext(ctx).
		Raw(`SELECT c_dataset_id AS dataset_id, c_frequency AS frequency FROM t_collector_series_timeline
WHERE c_space_id = ?
GROUP BY c_dataset_id, c_frequency
HAVING COUNT(*) > 1
ORDER BY c_dataset_id, c_frequency`, strings.TrimSpace(spaceID)).
		Scan(&groups).Error
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// DeleteBefore 清理一个分组里生效点早于 cutoff（K 线开始时间，Unix 秒）的行，只留生效点最晚的那一行作基线：
// 时间线要从一行完整的序列开始重放，留下基线后保留期内的每一段仍然完整。停采行（空序列）同样可以当基线。
// 返回删掉的行数。
func (r *SeriesTimelineRepository) DeleteBefore(ctx context.Context, spaceID, datasetID, frequency string, cutoff int64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, fmt.Errorf("series timeline repository is not initialized")
	}
	space, dataset, freq := strings.TrimSpace(spaceID), strings.TrimSpace(datasetID), strings.TrimSpace(frequency)
	// 基线行在截止点之前的行里按生效点最晚的那一行选。生产写入保证同一分组的生效点随 c_id 单调不减
	// （同一生效点只覆盖这个分组的最后一行，见 fetchplan/plan_timeline.go 的“单调性”），所以它也是截止点之前的最后一行，
	// 留下它 BuildTimeline（按 c_id 重放）仍然从一行完整的序列开始。
	result := r.db.WithContext(ctx).Exec(`DELETE FROM t_collector_series_timeline
WHERE c_space_id = ? AND c_dataset_id = ? AND c_frequency = ? AND c_effective_from < ?
    AND c_effective_from < (SELECT MAX(c_effective_from) FROM t_collector_series_timeline
        WHERE c_space_id = ? AND c_dataset_id = ? AND c_frequency = ? AND c_effective_from < ?)`,
		space, dataset, freq, cutoff, space, dataset, freq, cutoff)
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

func decodeSeriesTimelineRows(rows []seriesTimelineRow) ([]SeriesTimelineEntry, error) {
	entries := make([]SeriesTimelineEntry, 0, len(rows))
	for _, row := range rows {
		entry := SeriesTimelineEntry{SpaceID: row.SpaceID, DatasetID: row.DatasetID, Frequency: row.Frequency, EffectiveFrom: row.EffectiveFrom, SeriesHash: row.SeriesHash, LatenessS: row.LatenessS}
		if err := json.Unmarshal([]byte(row.Series), &entry.Series); err != nil {
			return nil, fmt.Errorf("decode series timeline row %d: %w", row.ID, err)
		}
		if err := json.Unmarshal([]byte(row.OutputFields), &entry.OutputFields); err != nil {
			return nil, fmt.Errorf("decode series timeline row %d: %w", row.ID, err)
		}
		// 空列表统一读成 nil，与写入前的值一致。
		if len(entry.Series) == 0 {
			entry.Series = nil
		}
		if len(entry.OutputFields) == 0 {
			entry.OutputFields = nil
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// appendSeriesTimeline 在调用方的事务里追加时间线行。同一生效点的旧行先删再插：新行拿到新的 c_id，排在最后，
// 时间线按写入先后重放（见 klinecheck.BuildTimeline），后写的那一行说了算。
func appendSeriesTimeline(tx *gorm.DB, entries []SeriesTimelineEntry) error {
	for _, entry := range entries {
		row := seriesTimelineRow{
			SpaceID: strings.TrimSpace(entry.SpaceID), DatasetID: strings.TrimSpace(entry.DatasetID), Frequency: strings.TrimSpace(entry.Frequency),
			EffectiveFrom: entry.EffectiveFrom, SeriesHash: entry.SeriesHash, LatenessS: entry.LatenessS, CreatedAt: nowUnixMilli(),
		}
		if row.SpaceID == "" || row.DatasetID == "" || row.Frequency == "" || row.EffectiveFrom <= 0 {
			return fmt.Errorf("series timeline entry needs space_id, dataset_id, frequency and a positive effective_from")
		}
		series, outputFields := entry.Series, entry.OutputFields
		if series == nil {
			series = []seriesset.Series{}
		}
		if outputFields == nil {
			outputFields = []string{}
		}
		rawSeries, err := json.Marshal(series)
		if err != nil {
			return err
		}
		rawFields, err := json.Marshal(outputFields)
		if err != nil {
			return err
		}
		row.Series, row.OutputFields = string(rawSeries), string(rawFields)
		if err := tx.Where("c_space_id = ? AND c_dataset_id = ? AND c_frequency = ? AND c_effective_from = ?", row.SpaceID, row.DatasetID, row.Frequency, row.EffectiveFrom).Delete(&seriesTimelineRow{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func deleteSeriesTimeline(tx *gorm.DB, spaceID string) error {
	return tx.Where("c_space_id = ?", strings.TrimSpace(spaceID)).Delete(&seriesTimelineRow{}).Error
}
