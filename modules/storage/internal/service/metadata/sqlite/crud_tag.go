package sqlite

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	metadatastore "github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	"github.com/mooyang-code/moox/modules/storage/internal/storeerr"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

var tagIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func normalizeTag(item *pb.Tag) error {
	if item == nil {
		return fmt.Errorf("%w: tag is required", metadatastore.ErrTagInvalid)
	}
	item.SpaceId = strings.TrimSpace(item.GetSpaceId())
	item.TagId = strings.TrimSpace(item.GetTagId())
	item.TagName = strings.TrimSpace(item.GetTagName())
	item.Mode = strings.ToLower(strings.TrimSpace(item.GetMode()))
	switch {
	case item.SpaceId == "":
		return fmt.Errorf("%w: space_id is required", metadatastore.ErrTagInvalid)
	case !tagIDPattern.MatchString(item.TagId):
		return fmt.Errorf("%w: tag_id must be lower_snake_case", metadatastore.ErrTagInvalid)
	case item.TagName == "":
		return fmt.Errorf("%w: tag_name is required", metadatastore.ErrTagInvalid)
	case item.Mode != metadatastore.TagModeAuto && item.Mode != metadatastore.TagModeManual:
		return fmt.Errorf("%w: mode must be auto or manual", metadatastore.ErrTagInvalid)
	}
	return nil
}

// tagItemJSON 是写进 c_item_json 的整条标签：成员计数与时间由查询时算出，不落库。
func tagItemJSON(item *pb.Tag) (string, error) {
	stored := proto.Clone(item).(*pb.Tag)
	stored.ActiveCount, stored.InactiveCount = 0, 0
	stored.CreatedAt, stored.UpdatedAt = 0, 0
	return marshal(stored)
}

func (s *Store) UpsertTag(ctx context.Context, item *pb.Tag) (*pb.Tag, error) {
	if err := normalizeTag(item); err != nil {
		return nil, err
	}
	raw, err := tagItemJSON(item)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_builtin, c_item_json)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_tag_id) DO UPDATE SET
			c_tag_name = excluded.c_tag_name,
			c_mode = excluded.c_mode,
			c_item_json = excluded.c_item_json
	`, item.GetSpaceId(), item.GetTagId(), item.GetTagName(), item.GetMode(), boolInt(item.GetBuiltin()), raw); err != nil {
		// 按 tag_id 新建或覆盖，唯一约束冲突只会是名称撞上同空间的其他标签。
		if violated, _ := uniqueViolation(err, "c_tag_name"); violated {
			return nil, storeerr.Conflictf("标签名称 %q 在空间 %s 中已被其他标签使用：%w", item.GetTagName(), item.GetSpaceId(), err)
		}
		return nil, err
	}
	return s.GetTag(ctx, item.GetSpaceId(), item.GetTagId())
}

// CreateTag inserts a new tag without replacing an existing tag identity.
func (s *Store) CreateTag(ctx context.Context, item *pb.Tag) (*pb.Tag, error) {
	if err := normalizeTag(item); err != nil {
		return nil, err
	}
	raw, err := tagItemJSON(item)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_builtin, c_item_json)
		VALUES (?, ?, ?, ?, ?, ?)
	`, item.GetSpaceId(), item.GetTagId(), item.GetTagName(), item.GetMode(), boolInt(item.GetBuiltin()), raw); err != nil {
		if violated, onName := uniqueViolation(err, "c_tag_name"); violated {
			if onName {
				return nil, storeerr.Conflictf("tag name %q already exists in space %s: %w", item.GetTagName(), item.GetSpaceId(), err)
			}
			return nil, storeerr.Conflictf("tag %s/%s already exists: %w", item.GetSpaceId(), item.GetTagId(), err)
		}
		return nil, err
	}
	return s.GetTag(ctx, item.GetSpaceId(), item.GetTagId())
}

const tagSelect = `
	SELECT t.c_builtin, t.c_item_json, t.c_ctime, t.c_mtime,
	       (SELECT COUNT(1) FROM t_subject_tags m WHERE m.c_space_id = t.c_space_id AND m.c_tag_id = t.c_tag_id AND m.c_status = 'active'),
	       (SELECT COUNT(1) FROM t_subject_tags m WHERE m.c_space_id = t.c_space_id AND m.c_tag_id = t.c_tag_id AND m.c_status = 'inactive')
	FROM t_tags t`

// scanTag 读出整条标签；内置标记以 c_builtin 为准（更新标签时不改它），成员计数与时间由查询算出。
func scanTag(row rowScanner) (*pb.Tag, error) {
	var builtin int
	var raw string
	item := &pb.Tag{}
	var createdAt, updatedAt int64
	var active, inactive uint32
	if err := row.Scan(&builtin, &raw, &createdAt, &updatedAt, &active, &inactive); err != nil {
		return nil, err
	}
	if err := unmarshalOptions.Unmarshal([]byte(raw), item); err != nil {
		return nil, fmt.Errorf("解析标签：%w", err)
	}
	item.Builtin = builtin == 1
	if err := setTimestampField(item, "created_at", createdAt); err != nil {
		return nil, err
	}
	if err := setTimestampField(item, "updated_at", updatedAt); err != nil {
		return nil, err
	}
	item.ActiveCount, item.InactiveCount = active, inactive
	return item, nil
}

func (s *Store) GetTag(ctx context.Context, spaceID, tagID string) (*pb.Tag, error) {
	return scanTag(s.queryDB(ctx).QueryRowContext(ctx, queryTagByID, spaceID, tagID))
}

func (s *Store) ListTags(ctx context.Context, spaceID string, page *pb.Page) ([]*pb.Tag, *pb.PageResult, error) {
	pageNo, size, offset := normalizePage(page)
	db := s.queryDB(ctx)
	var total uint64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM t_tags WHERE (? = '' OR c_space_id = ?)`, spaceID, spaceID).Scan(&total); err != nil {
		return nil, nil, err
	}
	rows, err := db.QueryContext(ctx, queryTagList, spaceID, spaceID, size, offset)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]*pb.Tag, 0)
	for rows.Next() {
		item, err := scanTag(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, item)
	}
	return items, &pb.PageResult{Page: pageNo, Size: size, Total: uint32(total), HasMore: uint64(offset)+uint64(len(items)) < total}, rows.Err()
}

func (s *Store) DeleteTag(ctx context.Context, spaceID, tagID string) error {
	tx, err := beginImmediate(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var builtin int
	if err := tx.QueryRowContext(ctx, `SELECT c_builtin FROM t_tags WHERE c_space_id = ? AND c_tag_id = ?`, spaceID, tagID).Scan(&builtin); err != nil {
		return err
	}
	if builtin == 1 {
		return fmt.Errorf("%w: %s", metadatastore.ErrTagBuiltin, tagID)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT d.c_dataset_id, d.c_name, COALESCE(json_extract(d.c_item_json, '$.attributes.collector_task_id'), '')
		FROM t_datasets d
		WHERE d.c_space_id = ? AND EXISTS (SELECT 1 FROM json_each(d.c_subject_tags_json) j WHERE j.value = ?)
		ORDER BY d.c_dataset_id`, spaceID, tagID)
	if err != nil {
		return err
	}
	refs := make([]*pb.TagReference, 0)
	for rows.Next() {
		ref := &pb.TagReference{}
		if err := rows.Scan(&ref.DatasetId, &ref.DatasetName, &ref.CollectorTaskId); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(refs) > 0 {
		return &metadatastore.TagReferencedError{TagID: tagID, References: refs}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM t_tags WHERE c_space_id = ? AND c_tag_id = ?`, spaceID, tagID); err != nil {
		return err
	}
	return tx.Commit()
}

func normalizeSubjectTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag != "" && !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	sort.Strings(out)
	return out
}

func validateSubjectTagsExist(ctx context.Context, db execQueryRower, spaceID string, tags []string) error {
	for _, tag := range tags {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM t_tags WHERE c_space_id = ? AND c_tag_id = ?`, spaceID, tag).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: subject tag %s does not exist", metadatastore.ErrTagInvalid, tag)
		}
	}
	return nil
}

// 标签查询语句整条写成常量，避免在调用处拼接 SQL。
const (
	queryTagByID = tagSelect + ` WHERE t.c_space_id = ? AND t.c_tag_id = ?`
	queryTagList = tagSelect + ` WHERE (? = '' OR t.c_space_id = ?) ORDER BY t.c_space_id, t.c_builtin DESC, t.c_tag_id LIMIT ? OFFSET ?`
)
