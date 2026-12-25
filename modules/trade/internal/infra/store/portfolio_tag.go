package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/sqlitedb"
	"gorm.io/gorm"
)

// ErrPortfolioTagInhomogeneous 表示同一标签内加入了环境或结算币不同的组合账户。
var (
	ErrPortfolioTagInhomogeneous = errors.New("同一标签内的组合账户必须环境与结算币一致")
	ErrPortfolioTagNameTaken     = errors.New("标签名称已被使用，请换一个")
)

const uniquePortfolioTagName = "t_portfolio_tags.c_space_id, t_portfolio_tags.c_name"

// PortfolioTagRecord 是 t_portfolio_tags 的存储模型。
type PortfolioTagRecord struct {
	SpaceID     string
	TagID       string
	Name        string
	Description string
	Color       string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type portfolioTagRow struct {
	SpaceID     string `gorm:"column:c_space_id"`
	TagID       string `gorm:"column:c_tag_id"`
	Name        string `gorm:"column:c_name"`
	Description string `gorm:"column:c_description"`
	Color       string `gorm:"column:c_color"`
	CreatedAt   int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt   int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (portfolioTagRow) TableName() string {
	return "t_portfolio_tags"
}

func portfolioTagRecord(row portfolioTagRow) PortfolioTagRecord {
	return PortfolioTagRecord{
		SpaceID:     row.SpaceID,
		TagID:       row.TagID,
		Name:        row.Name,
		Description: row.Description,
		Color:       row.Color,
		CreatedAt:   unixMilliTime(row.CreatedAt),
		UpdatedAt:   unixMilliTime(row.UpdatedAt),
	}
}

func (tx *Tx) CreatePortfolioTag(record PortfolioTagRecord) error {
	spaceID := strings.TrimSpace(record.SpaceID)
	tagID := strings.TrimSpace(record.TagID)
	name := strings.TrimSpace(record.Name)
	if spaceID == "" || tagID == "" || name == "" {
		return fmt.Errorf("%w: portfolio tag space, id, and name are required", ErrInvalidRecord)
	}
	return portfolioTagWriteError(tx.db.Exec(
		execInsertPortfolioTag,
		spaceID,
		tagID,
		name,
		strings.TrimSpace(record.Description),
		strings.TrimSpace(record.Color),
	).Error)
}

func (tx *Tx) UpdatePortfolioTag(spaceID, tagID, name, description, color string) (PortfolioTagRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	name = strings.TrimSpace(name)
	if spaceID == "" || tagID == "" || name == "" {
		return PortfolioTagRecord{}, fmt.Errorf("%w: portfolio tag space, id, and name are required", ErrInvalidRecord)
	}
	res := tx.db.Exec(execUpdatePortfolioTag, name, strings.TrimSpace(description), strings.TrimSpace(color), spaceID, tagID)
	if res.Error != nil {
		return PortfolioTagRecord{}, portfolioTagWriteError(res.Error)
	}
	if res.RowsAffected == 0 {
		return PortfolioTagRecord{}, gorm.ErrRecordNotFound
	}
	return tx.GetPortfolioTag(spaceID, tagID)
}

func portfolioTagWriteError(err error) error {
	if err == nil {
		return nil
	}
	if sqlitedb.IsUnique(err) && strings.Contains(err.Error(), uniquePortfolioTagName) {
		return ErrPortfolioTagNameTaken
	}
	return writeError(err)
}

// DeletePortfolioTag 删除标签，并在同一事务内清理指向该标签的 TAG 范围资产日报计划，避免遗留孤儿计划。
func (tx *Tx) DeletePortfolioTag(spaceID, tagID string) error {
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	if spaceID == "" || tagID == "" {
		return fmt.Errorf("%w: portfolio tag space and id are required", ErrInvalidRecord)
	}
	res := tx.db.Exec(execDeletePortfolioTag, spaceID, tagID)
	if res.Error != nil {
		return writeError(res.Error)
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	if err := tx.db.Exec(execDeleteDigestSchedulesByScope, spaceID, DigestScopeTag, tagID).Error; err != nil {
		return writeError(err)
	}
	return nil
}

func (s *Store) GetPortfolioTag(ctx context.Context, spaceID, tagID string) (PortfolioTagRecord, error) {
	return getPortfolioTag(s.db.WithContext(ctx), spaceID, tagID)
}

func (tx *Tx) GetPortfolioTag(spaceID, tagID string) (PortfolioTagRecord, error) {
	return getPortfolioTag(tx.db, spaceID, tagID)
}

func getPortfolioTag(db *gorm.DB, spaceID, tagID string) (PortfolioTagRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	var row portfolioTagRow
	if err := db.Where("c_space_id = ? AND c_tag_id = ?", spaceID, tagID).Take(&row).Error; err != nil {
		return PortfolioTagRecord{}, err
	}
	return portfolioTagRecord(row), nil
}

func (s *Store) ListPortfolioTags(ctx context.Context, spaceID string) ([]PortfolioTagRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return nil, fmt.Errorf("%w: space_id is required", ErrInvalidRecord)
	}
	var rows []portfolioTagRow
	if err := s.db.WithContext(ctx).Where("c_space_id = ?", spaceID).Order("c_name ASC, c_tag_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]PortfolioTagRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, portfolioTagRecord(row))
	}
	return out, nil
}

// SetPortfolioTagMembers 原子替换标签的成员组合，并校验全部成员均存在且环境、结算币完全一致。
func (tx *Tx) SetPortfolioTagMembers(spaceID, tagID string, logicalAccountIDs []string) error {
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	if spaceID == "" || tagID == "" {
		return fmt.Errorf("%w: portfolio tag space and id are required", ErrInvalidRecord)
	}
	if _, err := tx.GetPortfolioTag(spaceID, tagID); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(logicalAccountIDs))
	uniqueIDs := make([]string, 0, len(logicalAccountIDs))
	for _, raw := range logicalAccountIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return fmt.Errorf("%w: empty logical_account_id in tag members", ErrInvalidRecord)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}

	var expectedEnv, expectedAsset string
	for _, id := range uniqueIDs {
		account, err := tx.GetLogicalAccount(spaceID, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: 组合账户 %q 不存在", ErrInvalidRecord, id)
			}
			return err
		}
		if expectedEnv == "" {
			expectedEnv = account.Environment
			expectedAsset = strings.ToUpper(strings.TrimSpace(account.SettlementAsset))
			continue
		}
		if account.Environment != expectedEnv || !strings.EqualFold(strings.TrimSpace(account.SettlementAsset), expectedAsset) {
			return fmt.Errorf("%w: %w（%s/%s 与 %s/%s）",
				ErrInvalidRecord, ErrPortfolioTagInhomogeneous,
				expectedEnv, expectedAsset, account.Environment, strings.ToUpper(strings.TrimSpace(account.SettlementAsset)))
		}
	}

	if err := tx.db.Exec(execDeletePortfolioTagMembers, spaceID, tagID).Error; err != nil {
		return writeError(err)
	}
	for _, id := range uniqueIDs {
		if err := tx.db.Exec(execInsertPortfolioTagMember, spaceID, tagID, id).Error; err != nil {
			return writeError(err)
		}
	}
	return nil
}

func (s *Store) ListPortfolioTagMembers(ctx context.Context, spaceID, tagID string) ([]string, error) {
	return listPortfolioTagMembers(s.db.WithContext(ctx), spaceID, tagID)
}

func (tx *Tx) ListPortfolioTagMembers(spaceID, tagID string) ([]string, error) {
	return listPortfolioTagMembers(tx.db, spaceID, tagID)
}

func listPortfolioTagMembers(db *gorm.DB, spaceID, tagID string) ([]string, error) {
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	if spaceID == "" || tagID == "" {
		return nil, fmt.Errorf("%w: portfolio tag space and id are required", ErrInvalidRecord)
	}
	var ids []string
	err := db.Table("t_portfolio_tag_members").
		Select("c_logical_account_id").
		Where("c_space_id = ? AND c_tag_id = ?", spaceID, tagID).
		Order("c_logical_account_id ASC").
		Scan(&ids).Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *Store) ListPortfolioTagMembersBySpace(ctx context.Context, spaceID string) (map[string][]string, error) {
	result := make(map[string][]string)
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return result, fmt.Errorf("%w: space_id is required", ErrInvalidRecord)
	}
	var rows []struct {
		TagID            string `gorm:"column:c_tag_id"`
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
	}
	err := s.db.WithContext(ctx).Table("t_portfolio_tag_members").
		Select("c_tag_id, c_logical_account_id").
		Where("c_space_id = ?", spaceID).
		Order("c_tag_id ASC, c_logical_account_id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.TagID] = append(result[row.TagID], row.LogicalAccountID)
	}
	return result, nil
}

func (s *Store) ListTagIDsByLogicalAccounts(ctx context.Context, spaceID string, logicalAccountIDs []string) (map[string][]string, error) {
	result := make(map[string][]string)
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" || len(logicalAccountIDs) == 0 {
		return result, nil
	}
	ids := dedupeNonEmptyStrings(logicalAccountIDs)
	for _, chunk := range chunkStrings(ids, inClauseChunkSize) {
		var rows []struct {
			LogicalAccountID string `gorm:"column:c_logical_account_id"`
			TagID            string `gorm:"column:c_tag_id"`
		}
		err := s.db.WithContext(ctx).Table("t_portfolio_tag_members").
			Select("c_logical_account_id, c_tag_id").
			Where("c_space_id = ? AND c_logical_account_id IN ?", spaceID, chunk).
			Order("c_logical_account_id ASC, c_tag_id ASC").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.LogicalAccountID] = append(result[row.LogicalAccountID], row.TagID)
		}
	}
	return result, nil
}

const (
	execInsertPortfolioTag = `INSERT INTO t_portfolio_tags (
		c_space_id, c_tag_id, c_name, c_description, c_color
	) VALUES (?, ?, ?, ?, ?)`

	execUpdatePortfolioTag = `UPDATE t_portfolio_tags
		SET c_name = ?, c_description = ?, c_color = ?, c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_tag_id = ?`

	execDeletePortfolioTag = `DELETE FROM t_portfolio_tags
		WHERE c_space_id = ? AND c_tag_id = ?`

	execDeletePortfolioTagMembers = `DELETE FROM t_portfolio_tag_members
		WHERE c_space_id = ? AND c_tag_id = ?`

	execInsertPortfolioTagMember = `INSERT INTO t_portfolio_tag_members (
		c_space_id, c_tag_id, c_logical_account_id
	) VALUES (?, ?, ?)`
)
