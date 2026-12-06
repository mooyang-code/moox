package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/mooyang-code/moox/modules/storage/internal/storeerr"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

func (s *Store) UpsertSpace(ctx context.Context, item *pb.Space) (*pb.Space, error) {
	if item == nil || item.GetSpaceId() == "" || item.GetName() == "" {
		return nil, storeerr.Invalidf("space_id and name are required")
	}
	item.Status = defaultStatus(item.GetStatus())
	raw, err := marshal(item)
	if err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO t_spaces (c_space_id, c_name, c_status, c_item_json)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(c_space_id) DO UPDATE SET
			c_name = excluded.c_name,
			c_status = excluded.c_status,
			c_item_json = excluded.c_item_json
	`, item.GetSpaceId(), item.GetName(), item.GetStatus(), raw)
	if err != nil {
		return nil, err
	}
	return s.GetSpace(ctx, item.GetSpaceId())
}

// CreateSpace inserts a new Space without overwriting an existing one. The
// catalog CreateSpace RPC uses this path so concurrent acceptance runs cannot
// race through an existence check and then delete each other's metadata.
func (s *Store) CreateSpace(ctx context.Context, item *pb.Space) (*pb.Space, error) {
	if item == nil || item.GetSpaceId() == "" || item.GetName() == "" {
		return nil, storeerr.Invalidf("space_id and name are required")
	}
	item.Status = defaultStatus(item.GetStatus())
	nowMs := s.nowUTC().UnixMilli()
	item.CreatedAt = nowMs
	item.UpdatedAt = nowMs
	raw, err := marshal(item)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO t_spaces (c_space_id, c_name, c_status, c_item_json, c_ctime, c_mtime)
		VALUES (?, ?, ?, ?, ?, ?)
	`, item.GetSpaceId(), item.GetName(), item.GetStatus(), raw, nowMs, nowMs); err != nil {
		if violated, onName := uniqueViolation(err, "c_name"); violated {
			if onName {
				return nil, storeerr.Conflictf("空间名称 %q 已被其他空间使用：%w", item.GetName(), err)
			}
			return nil, storeerr.Conflictf("空间 %s 已存在：%w", item.GetSpaceId(), err)
		}
		return nil, err
	}
	// The INSERT is committed by the SQLite connection. Do not perform a
	// second read whose transient failure could make a committed create appear
	// unsuccessful to an RPC caller and trigger an unsafe duplicate retry.
	return item, nil
}

// UpdateSpace 更新已存在的空间；空间不存在时返回 sql.ErrNoRows，不新建空间。
func (s *Store) UpdateSpace(ctx context.Context, item *pb.Space) (*pb.Space, error) {
	if item == nil || item.GetSpaceId() == "" || item.GetName() == "" {
		return nil, storeerr.Invalidf("space_id and name are required")
	}
	item.Status = defaultStatus(item.GetStatus())
	raw, err := marshal(item)
	if err != nil {
		return nil, err
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE t_spaces SET
			c_name = ?,
			c_status = ?,
			c_item_json = ?
		WHERE c_space_id = ?
	`, item.GetName(), item.GetStatus(), raw, item.GetSpaceId())
	if err != nil {
		// 更新不改主键，唯一约束冲突只会是改名撞上其他空间。
		if violated, _ := uniqueViolation(err, "c_name"); violated {
			return nil, storeerr.Conflictf("空间名称 %q 已被其他空间使用：%w", item.GetName(), err)
		}
		return nil, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, sql.ErrNoRows
	}
	return s.GetSpace(ctx, item.GetSpaceId())
}

func (s *Store) GetSpace(ctx context.Context, spaceID string) (*pb.Space, error) {
	return scanMessageWithSQLTimestamps(s.queryDB(ctx).QueryRowContext(ctx, `SELECT c_item_json, c_ctime, c_mtime FROM t_spaces WHERE c_space_id = ?`, spaceID), func() *pb.Space { return &pb.Space{} })
}

func (s *Store) DeleteSpace(ctx context.Context, spaceID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM t_spaces WHERE c_space_id = ?`, spaceID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (s *Store) ListSpaces(ctx context.Context, status string, page *pb.Page) ([]*pb.Space, *pb.PageResult, error) {
	pageNo, size, offset := normalizePage(page)
	const where = `WHERE (? = '' OR c_status = ?)`
	rows, err := s.queryDB(ctx).QueryContext(ctx, `SELECT c_item_json, c_ctime, c_mtime FROM t_spaces `+where+` ORDER BY c_space_id LIMIT ? OFFSET ?`, status, status, size, offset)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]*pb.Space, 0, size)
	for rows.Next() {
		item, err := scanMessageWithSQLTimestamps(rows, func() *pb.Space { return &pb.Space{} })
		if err != nil {
			return nil, nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var total uint32
	if err := s.queryDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM t_spaces `+where, status, status).Scan(&total); err != nil {
		return nil, nil, err
	}
	return items, &pb.PageResult{Page: pageNo, Size: size, Total: total, HasMore: uint64(offset)+uint64(len(items)) < uint64(total)}, nil
}

func (s *Store) UpsertDataSource(ctx context.Context, item *pb.DataSource) (*pb.DataSource, error) {
	if item == nil || item.GetSpaceId() == "" || item.GetDataSourceId() == "" || item.GetName() == "" {
		return nil, storeerr.Invalidf("space_id, data_source_id and name are required")
	}
	item.Status = defaultStatus(item.GetStatus())
	raw, err := marshal(item)
	if err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO t_data_sources (c_space_id, c_data_source_id, c_name, c_status, c_item_json)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_data_source_id) DO UPDATE SET
			c_name = excluded.c_name,
			c_status = excluded.c_status,
			c_item_json = excluded.c_item_json
	`, item.GetSpaceId(), item.GetDataSourceId(), item.GetName(), item.GetStatus(), raw)
	if err != nil {
		return nil, mapDataSourceUniqueConflict(item, err)
	}
	return s.GetDataSource(ctx, item.GetSpaceId(), item.GetDataSourceId())
}

// CreateDataSource 原子地创建数据来源，已存在或同空间重名时返回冲突。
func (s *Store) CreateDataSource(ctx context.Context, item *pb.DataSource) (*pb.DataSource, error) {
	if item == nil || item.GetSpaceId() == "" || item.GetDataSourceId() == "" || item.GetName() == "" {
		return nil, storeerr.Invalidf("space_id, data_source_id and name are required")
	}
	item.Status = defaultStatus(item.GetStatus())
	raw, err := marshal(item)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO t_data_sources (c_space_id, c_data_source_id, c_name, c_status, c_item_json)
		VALUES (?, ?, ?, ?, ?)
	`, item.GetSpaceId(), item.GetDataSourceId(), item.GetName(), item.GetStatus(), raw); err != nil {
		return nil, mapDataSourceUniqueConflict(item, err)
	}
	return s.GetDataSource(ctx, item.GetSpaceId(), item.GetDataSourceId())
}

func mapDataSourceUniqueConflict(item *pb.DataSource, err error) error {
	if violated, onName := uniqueViolation(err, "c_name"); violated {
		if onName {
			return storeerr.Conflictf("数据来源名称 %q 在空间 %s 中已存在：%w", item.GetName(), item.GetSpaceId(), err)
		}
		return storeerr.Conflictf("数据来源 %s/%s 已存在：%w", item.GetSpaceId(), item.GetDataSourceId(), err)
	}
	return err
}

func (s *Store) GetDataSource(ctx context.Context, spaceID string, dataSourceID string) (*pb.DataSource, error) {
	return scanMessageWithSQLTimestamps(s.queryDB(ctx).QueryRowContext(ctx, `SELECT c_item_json, c_ctime, c_mtime FROM t_data_sources WHERE c_space_id = ? AND c_data_source_id = ?`, spaceID, dataSourceID), newDataSource)
}

func (s *Store) DeleteDataSource(ctx context.Context, spaceID string, dataSourceID string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM t_data_sources WHERE c_space_id = ? AND c_data_source_id = ?`, spaceID, dataSourceID)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) ListDataSources(ctx context.Context, spaceID string, keyword string, page *pb.Page) ([]*pb.DataSource, *pb.PageResult, error) {
	keyword = strings.TrimSpace(keyword)
	pageNo, size, offset := normalizePage(page)
	const where = `
		FROM t_data_sources
		WHERE (? = '' OR c_space_id = ?)
		  AND (? = '' OR instr(lower(c_data_source_id), lower(?)) > 0 OR instr(lower(c_name), lower(?)) > 0)`
	args := []any{spaceID, spaceID, keyword, keyword, keyword}
	db := s.queryDB(ctx)
	rows, err := db.QueryContext(ctx, `SELECT c_item_json, c_ctime, c_mtime `+where+` ORDER BY c_space_id, c_data_source_id LIMIT ? OFFSET ?`, append(append([]any{}, args...), size, offset)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var items []*pb.DataSource
	for rows.Next() {
		// created_at、updated_at 按库里的 c_ctime、c_mtime 回填。
		item, err := scanMessageWithSQLTimestamps(rows, newDataSource)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	total, err := countRows(ctx, db, `SELECT COUNT(1) `+where, args)
	if err != nil {
		return nil, nil, err
	}
	return items, &pb.PageResult{Page: pageNo, Size: size, Total: total, HasMore: uint64(offset)+uint64(len(items)) < uint64(total)}, nil
}

func newDataSource() *pb.DataSource { return &pb.DataSource{} }
