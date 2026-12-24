package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/packages/sqlitedb"
	"gorm.io/gorm"
)

type factorDefRow struct {
	FactorID             string `gorm:"column:c_factor_id"`
	Name                 string `gorm:"column:c_name"`
	CategoryID           string `gorm:"column:c_category_id"`
	Spec                 string `gorm:"column:c_spec"`
	SpecHash             string `gorm:"column:c_spec_hash"`
	AllowPartialUniverse int    `gorm:"column:c_allow_partial_universe"`
	CreatedAt            int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt            int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

// CreateFactor creates a standalone definition.
func (s *Store) CreateFactor(ctx context.Context, def domain.FactorDef) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("factor database is not open")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return insertFactor(tx, def)
	})
}

// ImportCatalog 在同一个事务里原子写入一批分类与因子定义：
// 已有分类只更新名称与修改时间，保留人工调整的 sort_order；任一分类校验或因子写入失败时整体回滚。
func (s *Store) ImportCatalog(ctx context.Context, categories []domain.FactorCategory, defs []domain.FactorDef) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("factor database is not open")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := nowUnixMilli()
		for _, category := range categories {
			category.CategoryID = strings.TrimSpace(category.CategoryID)
			category.Name = strings.TrimSpace(category.Name)
			if err := domain.ValidateCategory(category); err != nil {
				return fmt.Errorf("分类 %q：%w", category.CategoryID, err)
			}
			if err := tx.Exec(`
				INSERT INTO t_factor_categories (c_category_id, c_name, c_sort_order, c_ctime, c_mtime) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (c_category_id) DO UPDATE SET c_name = excluded.c_name, c_mtime = excluded.c_mtime
			`, category.CategoryID, category.Name, category.SortOrder, now, now).Error; err != nil {
				return fmt.Errorf("upsert category %q: %w", category.CategoryID, err)
			}
		}
		for _, def := range defs {
			if err := insertFactor(tx, def); err != nil {
				return fmt.Errorf("insert factor %q: %w", def.FactorID, err)
			}
		}
		return nil
	})
}

func insertFactor(tx *gorm.DB, def domain.FactorDef) error {
	def.FactorID = strings.TrimSpace(def.FactorID)
	if def.FactorID == "" {
		return fmt.Errorf("factor id is required")
	}
	now := nowUnixMilli()
	createdAt := toUnixMilli(def.CreatedAt)
	if createdAt == 0 {
		createdAt = now
	}
	if def.CategoryID == "" {
		def.CategoryID = domain.DefaultCategoryID
	}
	err := tx.Exec(`
		INSERT INTO t_factor_defs
		(c_factor_id, c_name, c_category_id, c_spec, c_spec_hash, c_allow_partial_universe, c_ctime, c_mtime)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, def.FactorID, def.Name, def.CategoryID, def.Spec, def.SpecHash, boolInt(def.AllowPartialUniverse), createdAt, now).Error
	if err != nil {
		if sqlitedb.IsUnique(err) {
			return fmt.Errorf("%w: factor id already exists", ErrConflict)
		}
		if sqlitedb.IsForeignKey(err) {
			return fmt.Errorf("%w: category %q does not exist", ErrConflict, def.CategoryID)
		}
		return err
	}
	return nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// UpdateFactor rewrites a definition while no enabled member references it.
// The NOT EXISTS guard runs in the same statement as the update, so a member
// enabled concurrently cannot slip past the check.
func (s *Store) UpdateFactor(ctx context.Context, def domain.FactorDef) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("factor database is not open")
	}
	def.FactorID = strings.TrimSpace(def.FactorID)
	if def.FactorID == "" {
		return fmt.Errorf("factor id is required")
	}
	// 分类为空表示不改分类（分类另有 SetFactorCategory 修改）。
	result := s.db.WithContext(ctx).Exec(`
		UPDATE t_factor_defs SET c_name = ?, c_category_id = COALESCE(NULLIF(?, ''), c_category_id), c_spec = ?, c_spec_hash = ?, c_allow_partial_universe = ?, c_mtime = ?
		WHERE c_factor_id = ?
		 AND NOT EXISTS (SELECT 1 FROM t_factor_task_members WHERE c_factor_id = ? AND c_status = ?)
	`, def.Name, def.CategoryID, def.Spec, def.SpecHash, boolInt(def.AllowPartialUniverse), nowUnixMilli(), def.FactorID,
		def.FactorID, domain.MemberStatusEnabled)
	if result.Error != nil {
		if sqlitedb.IsForeignKey(result.Error) {
			return fmt.Errorf("%w: category %q does not exist", ErrConflict, def.CategoryID)
		}
		return result.Error
	}
	if result.RowsAffected == 0 {
		if _, err := s.GetFactor(ctx, def.FactorID); err != nil {
			return err
		}
		return fmt.Errorf("%w: factor %q is used by an enabled member; disable it before updating", ErrConflict, def.FactorID)
	}
	return nil
}

// GetFactor returns one definition by id.
func (s *Store) GetFactor(ctx context.Context, factorID string) (domain.FactorDef, error) {
	if s == nil || s.db == nil {
		return domain.FactorDef{}, fmt.Errorf("factor database is not open")
	}
	row, err := s.getFactorRow(ctx, strings.TrimSpace(factorID))
	if err != nil {
		return domain.FactorDef{}, err
	}
	return s.resolveDef(ctx, s.db, row)
}

// ListFactors returns every definition in factor id order.
func (s *Store) ListFactors(ctx context.Context) ([]domain.FactorDef, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("factor database is not open")
	}
	var rows []factorDefRow
	if err := s.db.WithContext(ctx).Raw(`SELECT ` + factorDefColumns + ` FROM t_factor_defs ORDER BY c_factor_id`).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return s.defRowsToDomain(ctx, s.db, rows)
}

// DeleteFactor removes one definition that no set member references.
func (s *Store) DeleteFactor(ctx context.Context, factorID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("factor database is not open")
	}
	factorID = strings.TrimSpace(factorID)
	result := s.db.WithContext(ctx).Exec("DELETE FROM t_factor_defs WHERE c_factor_id = ?", factorID)
	if result.Error != nil {
		if sqlitedb.IsForeignKey(result.Error) {
			return fmt.Errorf("%w: factor %q is still referenced by factor task members", ErrConflict, factorID)
		}
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

const factorDefColumns = `c_factor_id, c_name, c_category_id, c_spec, c_spec_hash, c_allow_partial_universe, c_ctime, c_mtime`

// SetFactorCategory changes only a definition's category; it is metadata and allowed while members are enabled.
func (s *Store) SetFactorCategory(ctx context.Context, factorID, categoryID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("factor database is not open")
	}
	result := s.db.WithContext(ctx).Exec(`UPDATE t_factor_defs SET c_category_id = ?, c_mtime = ? WHERE c_factor_id = ?`,
		strings.TrimSpace(categoryID), nowUnixMilli(), strings.TrimSpace(factorID))
	if result.Error != nil {
		if sqlitedb.IsForeignKey(result.Error) {
			return fmt.Errorf("%w: category %q does not exist", ErrConflict, categoryID)
		}
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (s *Store) defRowsToDomain(ctx context.Context, db *gorm.DB, rows []factorDefRow) ([]domain.FactorDef, error) {
	defs := make([]domain.FactorDef, 0, len(rows))
	for _, row := range rows {
		def, err := s.resolveDef(ctx, db, row)
		if err != nil {
			return nil, err
		}
		defs = append(defs, def)
	}
	return defs, nil
}

func (s *Store) getFactorRow(ctx context.Context, factorID string) (factorDefRow, error) {
	var row factorDefRow
	result := s.db.WithContext(ctx).Raw(`
		SELECT `+factorDefColumns+` FROM t_factor_defs WHERE c_factor_id = ?
	`, factorID).Scan(&row)
	if result.Error != nil {
		return factorDefRow{}, result.Error
	}
	if result.RowsAffected == 0 {
		return factorDefRow{}, gorm.ErrRecordNotFound
	}
	return row, nil
}
