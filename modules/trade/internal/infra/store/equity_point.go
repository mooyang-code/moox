package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type EquityPointRecord struct {
	SpaceID          string
	LogicalAccountID string
	BucketTime       int64
	Equity           string
	AvailableFunds   string
	UsedMargin       string
	UnrealizedPnL    *string
	// SourceTime 是这个点的估值时间（成员余额快照里最旧的那个来源时间），只用于排查，不参与同桶取舍。
	SourceTime int64
}

// EquityRetentionTier 描述一段历史时间窗的降采样粒度：
// 距离现在处于 [MinAge, MaxAge)（MaxAge == 0 表示无上限）的净值点按 BucketWidth 降采样，
// 每个时间桶仅保留最后一个点。
type EquityRetentionTier struct {
	MinAge      time.Duration
	MaxAge      time.Duration
	BucketWidth time.Duration
}

// DefaultEquityRetentionTiers 是分钟净值历史的分层保留与降采样策略：
//   - 0 ~ 7 天：保留完整 1 分钟粒度；
//   - 7 ~ 30 天：降采样为 15 分钟粒度；
//   - 30 ~ 365 天：降采样为 1 小时粒度；
//   - 365 天以上：降采样为 1 天粒度。
var DefaultEquityRetentionTiers = []EquityRetentionTier{
	{MinAge: 7 * 24 * time.Hour, MaxAge: 30 * 24 * time.Hour, BucketWidth: 15 * time.Minute},
	{MinAge: 30 * 24 * time.Hour, MaxAge: 365 * 24 * time.Hour, BucketWidth: time.Hour},
	{MinAge: 365 * 24 * time.Hour, MaxAge: 0, BucketWidth: 24 * time.Hour},
}

func (tx *Tx) UpsertLogicalAccountEquityPoint(record EquityPointRecord) error {
	if record.SpaceID == "" || record.LogicalAccountID == "" || record.BucketTime <= 0 || record.SourceTime <= 0 {
		return fmt.Errorf("%w: incomplete logical equity point", ErrInvalidRecord)
	}
	return writeError(tx.db.Exec(execUpsertLogicalAccountEquityPoint, record.SpaceID, record.LogicalAccountID, record.BucketTime, record.Equity,
		record.AvailableFunds, record.UsedMargin, record.UnrealizedPnL, record.SourceTime).Error)
}

// ListLogicalAccountEquityPoints 列出组合账户在 [fromBucket, toBucket] 范围内的净值点（升序）。
func (s *Store) ListLogicalAccountEquityPoints(ctx context.Context, spaceID, logicalAccountID string, fromBucket, toBucket int64) ([]EquityPointRecord, error) {
	var rows []struct {
		SpaceID          string  `gorm:"column:c_space_id"`
		LogicalAccountID string  `gorm:"column:c_logical_account_id"`
		BucketTime       int64   `gorm:"column:c_bucket_time"`
		Equity           string  `gorm:"column:c_equity"`
		AvailableFunds   string  `gorm:"column:c_available_funds"`
		UsedMargin       string  `gorm:"column:c_used_margin"`
		UnrealizedPnL    *string `gorm:"column:c_unrealized_pnl"`
		SourceTime       int64   `gorm:"column:c_source_time"`
	}
	db := s.db.WithContext(ctx).Table("t_logical_account_equity_points").Where("c_space_id = ? AND c_logical_account_id = ?", spaceID, logicalAccountID)
	if fromBucket > 0 {
		db = db.Where("c_bucket_time >= ?", fromBucket)
	}
	if toBucket > 0 {
		db = db.Where("c_bucket_time <= ?", toBucket)
	}
	if err := db.Order("c_bucket_time").Find(&rows).Error; err != nil {
		return nil, err
	}
	points := make([]EquityPointRecord, 0, len(rows))
	for _, row := range rows {
		points = append(points, EquityPointRecord{SpaceID: row.SpaceID, LogicalAccountID: row.LogicalAccountID, BucketTime: row.BucketTime, Equity: row.Equity, AvailableFunds: row.AvailableFunds, UsedMargin: row.UsedMargin, UnrealizedPnL: row.UnrealizedPnL, SourceTime: row.SourceTime})
	}
	return points, nil
}

// ListLogicalAccountEquityPointsBatch 批量读取多个组合账户在 [fromBucket, toBucket] 内的净值点（各自按时间升序）。
func (s *Store) ListLogicalAccountEquityPointsBatch(ctx context.Context, spaceID string, logicalAccountIDs []string, fromBucket, toBucket int64) (map[string][]EquityPointRecord, error) {
	result := make(map[string][]EquityPointRecord)
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" || len(logicalAccountIDs) == 0 {
		return result, nil
	}
	ids := dedupeNonEmptyStrings(logicalAccountIDs)
	for _, chunk := range chunkStrings(ids, inClauseChunkSize) {
		var rows []struct {
			SpaceID          string  `gorm:"column:c_space_id"`
			LogicalAccountID string  `gorm:"column:c_logical_account_id"`
			BucketTime       int64   `gorm:"column:c_bucket_time"`
			Equity           string  `gorm:"column:c_equity"`
			AvailableFunds   string  `gorm:"column:c_available_funds"`
			UsedMargin       string  `gorm:"column:c_used_margin"`
			UnrealizedPnL    *string `gorm:"column:c_unrealized_pnl"`
			SourceTime       int64   `gorm:"column:c_source_time"`
		}
		db := s.db.WithContext(ctx).Table("t_logical_account_equity_points").
			Where("c_space_id = ? AND c_logical_account_id IN ?", spaceID, chunk)
		if fromBucket > 0 {
			db = db.Where("c_bucket_time >= ?", fromBucket)
		}
		if toBucket > 0 {
			db = db.Where("c_bucket_time <= ?", toBucket)
		}
		if err := db.Order("c_logical_account_id ASC, c_bucket_time ASC").Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.LogicalAccountID] = append(result[row.LogicalAccountID], EquityPointRecord{
				SpaceID:          row.SpaceID,
				LogicalAccountID: row.LogicalAccountID,
				BucketTime:       row.BucketTime,
				Equity:           row.Equity,
				AvailableFunds:   row.AvailableFunds,
				UsedMargin:       row.UsedMargin,
				UnrealizedPnL:    row.UnrealizedPnL,
				SourceTime:       row.SourceTime,
			})
		}
	}
	return result, nil
}

// DownsampleEquityPoints 按 tiers（空时取 DefaultEquityRetentionTiers）对组合账户的历史分钟净值点做分批降采样，
// 防止单表随运行天数无限膨胀。每个时间桶仅保留最后一个点；每轮按 batchLimit 分批循环删除直至当前窗口清理完毕，幂等可重复执行。
func (s *Store) DownsampleEquityPoints(ctx context.Context, now time.Time, batchLimit int, tiers ...EquityRetentionTier) (int64, error) {
	if batchLimit <= 0 {
		batchLimit = 2000
	}
	if len(tiers) == 0 {
		tiers = DefaultEquityRetentionTiers
	}
	var total int64
	for _, tier := range tiers {
		if tier.MinAge <= 0 || tier.BucketWidth <= 0 {
			continue
		}
		upperBound := now.UTC().Add(-tier.MinAge).UnixMilli()
		lowerBound := int64(0)
		if tier.MaxAge > 0 {
			if tier.MaxAge <= tier.MinAge {
				continue
			}
			lowerBound = now.UTC().Add(-tier.MaxAge).UnixMilli()
		}
		bucketMS := tier.BucketWidth.Milliseconds()
		for {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			result := s.db.WithContext(ctx).Exec(execDownsampleLogicalEquityPoints, bucketMS, lowerBound, upperBound, batchLimit)
			if err := writeError(result.Error); err != nil {
				return total, err
			}
			total += result.RowsAffected
			if result.RowsAffected < int64(batchLimit) {
				break
			}
		}
	}
	return total, nil
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	// 同一分钟桶按写入顺序后写覆盖：读写连接只有一条，写事务本来就串行；
	// 采样又在事务内复核过启用成员与资金设置没变（见 application/equity 的采样），
	// 旧口径的采样不会盖掉结构性变更写的那个点。c_source_time 只记这个点的估值时间，不参与取舍。
	execUpsertLogicalAccountEquityPoint = `INSERT INTO t_logical_account_equity_points (
			c_space_id, c_logical_account_id, c_bucket_time, c_equity,
			c_available_funds, c_used_margin, c_unrealized_pnl, c_source_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_logical_account_id, c_bucket_time) DO UPDATE SET
			c_equity = excluded.c_equity,
			c_available_funds = excluded.c_available_funds,
			c_used_margin = excluded.c_used_margin,
			c_unrealized_pnl = excluded.c_unrealized_pnl,
			c_source_time = excluded.c_source_time,
			c_mtime = ` + sqlUnixMilliNow + ``
	// 按桶宽对 [lowerBound, upperBound) 内的历史净值点降采样：保留每桶最后一个点（也自然保留窗口内账户最新一点），分批删除其余点。
	execDownsampleLogicalEquityPoints = `DELETE FROM t_logical_account_equity_points
		WHERE rowid IN (
			WITH ranked AS (
				SELECT rowid AS rid,
					c_bucket_time,
					MAX(c_bucket_time) OVER (PARTITION BY c_space_id, c_logical_account_id, c_bucket_time / ?) AS bucket_keep
				FROM t_logical_account_equity_points
				WHERE c_bucket_time >= ? AND c_bucket_time < ?
			)
			SELECT rid FROM ranked
			WHERE c_bucket_time < bucket_keep
			LIMIT ?
		)`
)
