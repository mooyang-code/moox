package portfolio

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// Tag 是包含成员组合列表及推导出的环境/结算币信息的组合标签视图。
type Tag struct {
	SpaceID           string
	TagID             string
	Name              string
	Description       string
	Color             string
	LogicalAccountIDs []string
	Environment       string
	SettlementAsset   string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// CreateTagCommand 创建标签并可选绑定初始成员组合。
type CreateTagCommand struct {
	SpaceID           string
	Name              string
	Description       string
	Color             string
	LogicalAccountIDs []string
}

// UpdateTagCommand 更新标签名称、说明与颜色。
type UpdateTagCommand struct {
	SpaceID     string
	TagID       string
	Name        string
	Description string
	Color       string
}

// ListTags 返回空间内全部标签及其成员列表和推导出的环境/结算币信息（全批量读，无 N+1）。
func (s *Service) ListTags(ctx context.Context, spaceID string) ([]Tag, error) {
	if s == nil || s.Store == nil {
		return nil, ErrServiceConfig
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return nil, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	ro := s.Store.ReadOnly()
	records, err := ro.ListPortfolioTags(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return []Tag{}, nil
	}
	membersByTag, err := ro.ListPortfolioTagMembersBySpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	logicals, err := ro.ListLogicalAccounts(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	logicalByID := make(map[string]store.LogicalAccountRecord, len(logicals))
	for _, la := range logicals {
		logicalByID[la.LogicalAccountID] = la
	}

	out := make([]Tag, 0, len(records))
	for _, rec := range records {
		out = append(out, buildTagView(rec, membersByTag[rec.TagID], logicalByID))
	}
	return out, nil
}

// CreateTag 创建组合标签；若同时传入成员列表，则在同事务内校验环境与结算币一致并绑定，事务内原子回读返回。
func (s *Service) CreateTag(ctx context.Context, cmd CreateTagCommand) (Tag, error) {
	if s == nil || s.Store == nil {
		return Tag{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(cmd.SpaceID)
	name := strings.TrimSpace(cmd.Name)
	if spaceID == "" || name == "" {
		return Tag{}, fmt.Errorf("%w: space_id 与标签名称不能为空", store.ErrInvalidRecord)
	}
	tagID, err := s.newID()
	if err != nil {
		return Tag{}, err
	}
	var out Tag
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreatePortfolioTag(store.PortfolioTagRecord{
			SpaceID:     spaceID,
			TagID:       tagID,
			Name:        name,
			Description: strings.TrimSpace(cmd.Description),
			Color:       strings.TrimSpace(cmd.Color),
		}); err != nil {
			return err
		}
		if len(cmd.LogicalAccountIDs) > 0 {
			if err := tx.SetPortfolioTagMembers(spaceID, tagID, cmd.LogicalAccountIDs); err != nil {
				return err
			}
		}
		var loadErr error
		out, loadErr = loadTagTx(tx, spaceID, tagID)
		return loadErr
	}); err != nil {
		return Tag{}, err
	}
	return out, nil
}

// UpdateTag 更新组合标签的名称、说明与颜色，事务内原子回读返回。
func (s *Service) UpdateTag(ctx context.Context, cmd UpdateTagCommand) (Tag, error) {
	if s == nil || s.Store == nil {
		return Tag{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(cmd.SpaceID)
	tagID := strings.TrimSpace(cmd.TagID)
	name := strings.TrimSpace(cmd.Name)
	if spaceID == "" || tagID == "" || name == "" {
		return Tag{}, fmt.Errorf("%w: space_id、tag_id 与标签名称不能为空", store.ErrInvalidRecord)
	}
	var out Tag
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if _, err := tx.UpdatePortfolioTag(spaceID, tagID, name, strings.TrimSpace(cmd.Description), strings.TrimSpace(cmd.Color)); err != nil {
			return err
		}
		var loadErr error
		out, loadErr = loadTagTx(tx, spaceID, tagID)
		return loadErr
	}); err != nil {
		return Tag{}, err
	}
	return out, nil
}

// DeleteTag 删除组合标签及其成员关系和对应的 TAG 范围日报计划。
func (s *Service) DeleteTag(ctx context.Context, spaceID, tagID string) error {
	if s == nil || s.Store == nil {
		return ErrServiceConfig
	}
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	if spaceID == "" || tagID == "" {
		return fmt.Errorf("%w: space_id 与 tag_id 不能为空", store.ErrInvalidRecord)
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.DeletePortfolioTag(spaceID, tagID)
	})
}

// SetTagMembers 原子替换标签的成员组合列表（同事务校验环境与结算币一致并原子回读返回）。
func (s *Service) SetTagMembers(ctx context.Context, spaceID, tagID string, logicalAccountIDs []string) (Tag, error) {
	if s == nil || s.Store == nil {
		return Tag{}, ErrServiceConfig
	}
	spaceID = strings.TrimSpace(spaceID)
	tagID = strings.TrimSpace(tagID)
	if spaceID == "" || tagID == "" {
		return Tag{}, fmt.Errorf("%w: space_id 与 tag_id 不能为空", store.ErrInvalidRecord)
	}
	var out Tag
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.SetPortfolioTagMembers(spaceID, tagID, logicalAccountIDs); err != nil {
			return err
		}
		var loadErr error
		out, loadErr = loadTagTx(tx, spaceID, tagID)
		return loadErr
	}); err != nil {
		return Tag{}, err
	}
	return out, nil
}

func loadTagTx(tx *store.Tx, spaceID, tagID string) (Tag, error) {
	rec, err := tx.GetPortfolioTag(spaceID, tagID)
	if err != nil {
		return Tag{}, err
	}
	members, err := tx.ListPortfolioTagMembers(spaceID, tagID)
	if err != nil {
		return Tag{}, err
	}
	logicalByID := make(map[string]store.LogicalAccountRecord, 1)
	if len(members) > 0 {
		first, err := tx.GetLogicalAccount(spaceID, members[0])
		if err != nil {
			return Tag{}, err
		}
		logicalByID[first.LogicalAccountID] = first
	}
	return buildTagView(rec, members, logicalByID), nil
}

func buildTagView(
	rec store.PortfolioTagRecord,
	members []string,
	logicalByID map[string]store.LogicalAccountRecord,
) Tag {
	ids := append([]string(nil), members...)
	var env, settlement string
	if len(ids) > 0 {
		if first, ok := logicalByID[ids[0]]; ok {
			env = first.Environment
			settlement = strings.ToUpper(strings.TrimSpace(first.SettlementAsset))
		}
	}
	return Tag{
		SpaceID:           rec.SpaceID,
		TagID:             rec.TagID,
		Name:              rec.Name,
		Description:       rec.Description,
		Color:             rec.Color,
		LogicalAccountIDs: ids,
		Environment:       env,
		SettlementAsset:   settlement,
		CreatedAt:         rec.CreatedAt,
		UpdatedAt:         rec.UpdatedAt,
	}
}
