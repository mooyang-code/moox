package store

import (
	"context"
	"errors"
	"time"
)

// retentionBatch 是每条删除语句处理的明细行数；分批执行，避免单连接上的长事务阻塞事件处理与接口。
var retentionBatch int64 = 5000

// 清理的 SQL：整条写成常量，不在调用处拼接；删除都按 rowid 分批，单条语句的工作量有界。
const (
	// sqlDeleteResultItemsBefore 分批删除创建时间早于截止时间的解释明细。
	sqlDeleteResultItemsBefore = `
		DELETE FROM t_strategy_result_items
		WHERE rowid IN (SELECT rowid FROM t_strategy_result_items WHERE c_ctime < ? LIMIT ?)`
	// sqlSelectResultsKeepFrom 取每个实例总是保留的起点：最近一条 ok 的收线时间；从来没有 ok 时取最近一条的。
	sqlSelectResultsKeepFrom = `
		SELECT i.c_instance_id, COALESCE(
			(SELECT r.c_bar_end_time FROM t_strategy_results r WHERE r.c_instance_id = i.c_instance_id AND r.c_status = 'ok' ORDER BY r.c_bar_end_time DESC LIMIT 1),
			(SELECT MAX(r.c_bar_end_time) FROM t_strategy_results r WHERE r.c_instance_id = i.c_instance_id),
			0) AS c_keep_from
		FROM t_strategy_instances i`
	// sqlDeleteResultsBefore 分批删除一个实例早于某时刻的结果，还没投递完的不删。
	sqlDeleteResultsBefore = `
		DELETE FROM t_strategy_results
		WHERE rowid IN (
			SELECT rowid FROM t_strategy_results
			WHERE c_instance_id = ? AND c_bar_end_time < ? AND c_publish_status <> 'pending'
			LIMIT ?)`
	// sqlSelectFinishedReplaysBefore 取一批创建时间早于截止时间、已结束且未置顶的回放。
	sqlSelectFinishedReplaysBefore = `
		SELECT c_replay_id FROM t_strategy_replays
		WHERE c_ctime < ? AND c_status IN ('succeeded', 'failed', 'cancelled') AND c_pinned = 0
		ORDER BY c_ctime LIMIT 20`
	// sqlSelectFinishedReplaysBeyond 取每个空间里排在最近 keep 个之后的已结束且未置顶回放（置顶回放不占配额也不被清理）。
	sqlSelectFinishedReplaysBeyond = `
		SELECT c_replay_id FROM (
			SELECT c_replay_id, ROW_NUMBER() OVER (PARTITION BY c_space_id ORDER BY c_ctime DESC, c_replay_id DESC) AS c_rank
			FROM t_strategy_replays
			WHERE c_status IN ('succeeded', 'failed', 'cancelled') AND c_pinned = 0
		)
		WHERE c_rank > ?`
	// sqlSelectReplayPinned 清理前复查回放是否已被并发置顶。
	sqlSelectReplayPinned = `SELECT c_pinned FROM t_strategy_replays WHERE c_replay_id = ?`
	// sqlDeleteReplayEventsBatch 分批删除一个未置顶回放的单标的事件记录。
	sqlDeleteReplayEventsBatch = `
		DELETE FROM t_strategy_replay_events
		WHERE rowid IN (
			SELECT e.rowid FROM t_strategy_replay_events e
			WHERE e.c_replay_id = ?
				AND EXISTS (SELECT 1 FROM t_strategy_replays r WHERE r.c_replay_id = e.c_replay_id AND r.c_pinned = 0)
			LIMIT ?
		)`
	// sqlDeleteReplayBarsBatch 分批删除一个未置顶回放的周期记录。
	sqlDeleteReplayBarsBatch = `
		DELETE FROM t_strategy_replay_bars
		WHERE rowid IN (
			SELECT b.rowid FROM t_strategy_replay_bars b
			WHERE b.c_replay_id = ?
				AND EXISTS (SELECT 1 FROM t_strategy_replays r WHERE r.c_replay_id = b.c_replay_id AND r.c_pinned = 0)
			LIMIT ?
		)`
	// sqlDeleteReplay 删除未置顶的回放任务本身。
	sqlDeleteReplay = `DELETE FROM t_strategy_replays WHERE c_replay_id = ? AND c_pinned = 0`
)

// DeleteResultsBefore 按实例删除收线早于 cutoff 的结果。每个实例最近一条 ok 及其之后的结果总是保留，长期停用或一直跳过的实例仍看得到最后的状态。
func (s *Store) DeleteResultsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var instances []struct {
		InstanceID string `gorm:"column:c_instance_id"`
		KeepFrom   int64  `gorm:"column:c_keep_from"`
	}
	if err := s.db.WithContext(ctx).Raw(sqlSelectResultsKeepFrom).Scan(&instances).Error; err != nil {
		return 0, err
	}
	var total int64
	for _, instance := range instances {
		before := min(millis(cutoff), instance.KeepFrom)
		for {
			result := s.db.WithContext(ctx).Exec(sqlDeleteResultsBefore, instance.InstanceID, before, retentionBatch)
			if result.Error != nil {
				return total, result.Error
			}
			total += result.RowsAffected
			if result.RowsAffected < retentionBatch {
				break
			}
		}
	}
	return total, nil
}

// DeleteResultItemsBefore 删除创建时间早于 cutoff 的解释明细。
// 明细自带 c_ctime 索引，每次只扫描新过期的行，耗时不随历史结果增长。
func (s *Store) DeleteResultItemsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	cutoffMs := millis(cutoff)
	for {
		result := s.db.WithContext(ctx).Exec(sqlDeleteResultItemsBefore, cutoffMs, retentionBatch)
		if result.Error != nil {
			return total, result.Error
		}
		total += result.RowsAffected
		if result.RowsAffected < retentionBatch {
			return total, nil
		}
	}
}

// DeleteReplaysBefore 删除创建时间早于 cutoff 且已结束的回放：逐个回放先分批删周期记录，再删任务本身，
// 每条语句的工作量有界，不会在单连接上长时间阻塞事件处理与接口。
func (s *Store) DeleteReplaysBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var deleted int64
	cutoffMs := millis(cutoff)
	for {
		var ids []string
		if err := s.db.WithContext(ctx).Raw(sqlSelectFinishedReplaysBefore, cutoffMs).Scan(&ids).Error; err != nil {
			return deleted, err
		}
		if len(ids) == 0 {
			return deleted, nil
		}
		for _, id := range ids {
			removed, err := s.deleteReplay(ctx, id)
			if err != nil {
				return deleted, err
			}
			deleted += removed
		}
	}
}

// DeleteReplaysBeyond 让每个空间只保留最近 keep 个已结束的回放：每期都记录持仓账本，一个长回放可达数十 MB，
// 只按天数清理挡不住频繁回放把数据库撑大。运行中与排队中的回放不删。
func (s *Store) DeleteReplaysBeyond(ctx context.Context, keep int) (int64, error) {
	if keep <= 0 {
		return 0, errors.New("每个空间保留的回放数必须大于 0")
	}
	var ids []string
	if err := s.db.WithContext(ctx).Raw(sqlSelectFinishedReplaysBeyond, keep).Scan(&ids).Error; err != nil {
		return 0, err
	}
	var deleted int64
	for _, id := range ids {
		removed, err := s.deleteReplay(ctx, id)
		if err != nil {
			return deleted, err
		}
		deleted += removed
	}
	return deleted, nil
}

// deleteReplay 先复查未置顶，再分批删除回放的事件索引与周期记录，最后删除任务本身；
// 每一批与主记录删除均携带 c_pinned = 0 保护，防止与并发 PinReplay 竞态误删已固定的回放。
func (s *Store) deleteReplay(ctx context.Context, replayID string) (int64, error) {
	var pinned []int
	if err := s.db.WithContext(ctx).Raw(sqlSelectReplayPinned, replayID).Scan(&pinned).Error; err != nil {
		return 0, err
	}
	if len(pinned) == 0 || pinned[0] != 0 {
		return 0, nil
	}
	for _, statement := range []string{sqlDeleteReplayEventsBatch, sqlDeleteReplayBarsBatch} {
		for {
			result := s.db.WithContext(ctx).Exec(statement, replayID, retentionBatch)
			if result.Error != nil {
				return 0, result.Error
			}
			if result.RowsAffected < retentionBatch {
				break
			}
		}
	}
	result := s.db.WithContext(ctx).Exec(sqlDeleteReplay, replayID)
	return result.RowsAffected, result.Error
}
