package store

import (
	"context"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// 全部组合风控的设置与触发记录：按（空间，环境，结算币）分桶存储。
// 未解除且不是只告警的记录仅让同一空间、同一环境、同一结算币的组合限制开仓，不跨结算币误停。

// RiskTotalSettingsRecord 是一个（空间，环境，结算币）分桶的全部组合风控设置。
type RiskTotalSettingsRecord struct {
	SpaceID         string
	Environment     string
	SettlementAsset string
	RulesJSON       string
}

// RiskTotalEventRecord 是一条全部组合触发记录；时间为 Unix 毫秒，ReleasedAt 为 0 表示未解除，金额单位是该分桶的结算币。
type RiskTotalEventRecord struct {
	EventID         string
	SpaceID         string
	Environment     string
	SettlementAsset string
	Rule            string
	Action          string
	Limit           string
	Observed        string
	BaseTime        int64
	BaseEquity      string
	NetCashflow     string
	Equity          string
	Degraded        bool
	TriggeredAt     int64
	ReleasedAt      int64
	ReleaseSource   string
	ReleaseNote     string
}

// Active 报告记录是否未解除。
func (r RiskTotalEventRecord) Active() bool { return r.ReleasedAt == 0 }

// Restricting 报告记录是否让同一（空间，环境，结算币）分桶的全部组合限制开仓：未解除且不是只告警。
func (r RiskTotalEventRecord) Restricting() bool { return r.Active() && r.Action != riskActionAlert }

// RiskTotalEventQuery 是全部组合触发记录的查询条件；SpaceID、Environment、SettlementAsset 为空时不按对应列过滤。
type RiskTotalEventQuery struct {
	SpaceID         string
	Environment     string
	SettlementAsset string
	ActiveOnly      bool
	Limit           int
	Offset          int
}

type riskTotalSettingsRow struct {
	SpaceID         string `gorm:"column:c_space_id"`
	Environment     string `gorm:"column:c_environment"`
	SettlementAsset string `gorm:"column:c_settlement_asset"`
	RulesJSON       string `gorm:"column:c_rules_json"`
}

type riskTotalEventRow struct {
	EventID         string `gorm:"column:c_event_id"`
	SpaceID         string `gorm:"column:c_space_id"`
	Environment     string `gorm:"column:c_environment"`
	SettlementAsset string `gorm:"column:c_settlement_asset"`
	Rule            string `gorm:"column:c_rule"`
	Action          string `gorm:"column:c_action"`
	Limit           string `gorm:"column:c_limit"`
	Observed        string `gorm:"column:c_observed"`
	BaseTime        int64  `gorm:"column:c_base_time"`
	BaseEquity      string `gorm:"column:c_base_equity"`
	NetCashflow     string `gorm:"column:c_net_cashflow"`
	Equity          string `gorm:"column:c_equity"`
	Degraded        bool   `gorm:"column:c_degraded"`
	TriggeredAt     int64  `gorm:"column:c_triggered_at"`
	ReleasedAt      *int64 `gorm:"column:c_released_at"`
	ReleaseSource   string `gorm:"column:c_release_source"`
	ReleaseNote     string `gorm:"column:c_release_note"`
}

func riskTotalEventRecord(row riskTotalEventRow) RiskTotalEventRecord {
	record := RiskTotalEventRecord{
		EventID: row.EventID, SpaceID: row.SpaceID, Environment: row.Environment,
		SettlementAsset: row.SettlementAsset, Rule: row.Rule, Action: row.Action,
		Limit: row.Limit, Observed: row.Observed, BaseTime: row.BaseTime, BaseEquity: row.BaseEquity,
		NetCashflow: row.NetCashflow, Equity: row.Equity, Degraded: row.Degraded, TriggeredAt: row.TriggeredAt,
		ReleaseSource: row.ReleaseSource, ReleaseNote: row.ReleaseNote,
	}
	if row.ReleasedAt != nil {
		record.ReleasedAt = *row.ReleasedAt
	}
	return record
}

func normalizeAssetKey(asset string) string {
	return strings.ToUpper(strings.TrimSpace(asset))
}

// GetRiskTotalSettings 读一个（空间，环境，结算币）分桶的全部组合设置；没有这一行时 found 为假。
func (s *Store) GetRiskTotalSettings(ctx context.Context, spaceID, environment, settlementAsset string) (RiskTotalSettingsRecord, bool, error) {
	return getRiskTotalSettings(s.db.WithContext(ctx), spaceID, environment, settlementAsset)
}

func (tx *Tx) GetRiskTotalSettings(spaceID, environment, settlementAsset string) (RiskTotalSettingsRecord, bool, error) {
	return getRiskTotalSettings(tx.db, spaceID, environment, settlementAsset)
}

func getRiskTotalSettings(db *gorm.DB, spaceID, environment, settlementAsset string) (RiskTotalSettingsRecord, bool, error) {
	var rows []riskTotalSettingsRow
	if err := db.Raw(queryRiskTotalSettings, spaceID, environment, normalizeAssetKey(settlementAsset)).Scan(&rows).Error; err != nil {
		return RiskTotalSettingsRecord{}, false, err
	}
	if len(rows) == 0 {
		return RiskTotalSettingsRecord{}, false, nil
	}
	return RiskTotalSettingsRecord(rows[0]), true, nil
}

// ListRiskTotalSettings 列出指定空间与环境（为空时不按环境过滤）已配置的全部组合设置行。
func (s *Store) ListRiskTotalSettings(ctx context.Context, spaceID, environment string) ([]RiskTotalSettingsRecord, error) {
	db := s.db.WithContext(ctx).Table("t_risk_total_settings")
	if spaceID != "" {
		db = db.Where("c_space_id = ?", spaceID)
	}
	if environment != "" {
		db = db.Where("c_environment = ?", environment)
	}
	var rows []riskTotalSettingsRow
	if err := db.Order("c_space_id, c_environment, c_settlement_asset").Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]RiskTotalSettingsRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, RiskTotalSettingsRecord(row))
	}
	return records, nil
}

// PutRiskTotalSettings 写一个（空间，环境，结算币）分桶的全部组合设置（不存在就新建）。
func (tx *Tx) PutRiskTotalSettings(record RiskTotalSettingsRecord) error {
	asset := normalizeAssetKey(record.SettlementAsset)
	if blank(record.SpaceID) || blank(record.Environment) || asset == "" || blank(record.RulesJSON) {
		return fmt.Errorf("%w: 全部组合风控设置缺少空间、环境、结算币或内容", ErrInvalidRecord)
	}
	return writeError(tx.db.Exec(execPutRiskTotalSettings, record.SpaceID, record.Environment, asset, record.RulesJSON).Error)
}

// DeleteRiskTotalSettings 删掉一个（空间，环境，结算币）分桶的全部组合设置。
func (tx *Tx) DeleteRiskTotalSettings(spaceID, environment, settlementAsset string) error {
	return writeError(tx.db.Exec(execDeleteRiskTotalSettings, spaceID, environment, normalizeAssetKey(settlementAsset)).Error)
}

// InsertRiskTotalEvent 插入一条未解除的全部组合触发记录；同一（空间，环境，结算币，规则）已有未解除记录时返回 ErrConflict。
func (tx *Tx) InsertRiskTotalEvent(record RiskTotalEventRecord) error {
	asset := normalizeAssetKey(record.SettlementAsset)
	if blank(record.EventID) || blank(record.SpaceID) || blank(record.Environment) || asset == "" || record.TriggeredAt <= 0 {
		return fmt.Errorf("%w: 全部组合风控记录缺少必填字段", ErrInvalidRecord)
	}
	return writeError(tx.db.Exec(execInsertRiskTotalEvent,
		record.EventID, record.SpaceID, record.Environment, asset, record.Rule, record.Action, record.Limit, record.Observed,
		record.BaseTime, record.BaseEquity, record.NetCashflow, record.Equity, record.Degraded, record.TriggeredAt).Error)
}

// ListRiskTotalEvents 按条件列出全部组合触发记录，新的在前。
func (s *Store) ListRiskTotalEvents(ctx context.Context, query RiskTotalEventQuery) ([]RiskTotalEventRecord, error) {
	return listRiskTotalEvents(s.db.WithContext(ctx), query)
}

func (tx *Tx) ListRiskTotalEvents(query RiskTotalEventQuery) ([]RiskTotalEventRecord, error) {
	return listRiskTotalEvents(tx.db, query)
}

func riskTotalEventFilter(db *gorm.DB, query RiskTotalEventQuery) *gorm.DB {
	db = db.Table("t_risk_total_events")
	if query.SpaceID != "" {
		db = db.Where("c_space_id = ?", query.SpaceID)
	}
	if query.Environment != "" {
		db = db.Where("c_environment = ?", query.Environment)
	}
	if asset := normalizeAssetKey(query.SettlementAsset); asset != "" {
		db = db.Where("c_settlement_asset = ?", asset)
	}
	if query.ActiveOnly {
		db = db.Where("c_released_at IS NULL")
	}
	return db
}

func listRiskTotalEvents(db *gorm.DB, query RiskTotalEventQuery) ([]RiskTotalEventRecord, error) {
	db = riskTotalEventFilter(db, query).Order("c_triggered_at DESC, c_event_id DESC")
	if query.Limit > 0 {
		db = db.Limit(query.Limit)
	}
	if query.Offset > 0 {
		db = db.Offset(query.Offset)
	}
	var rows []riskTotalEventRow
	if err := db.Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]RiskTotalEventRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, riskTotalEventRecord(row))
	}
	return records, nil
}

// CountRiskTotalEvents 返回符合条件（不计分页）的全部组合触发记录条数。
func (s *Store) CountRiskTotalEvents(ctx context.Context, query RiskTotalEventQuery) (int64, error) {
	var count int64
	err := riskTotalEventFilter(s.db.WithContext(ctx), query).Count(&count).Error
	return count, err
}

// GetRiskTotalEvent 按记录 ID 读一条全部组合触发记录。
func (tx *Tx) GetRiskTotalEvent(spaceID, eventID string) (RiskTotalEventRecord, error) {
	var row riskTotalEventRow
	if err := tx.db.Table("t_risk_total_events").Where("c_space_id = ? AND c_event_id = ?", spaceID, eventID).Take(&row).Error; err != nil {
		return RiskTotalEventRecord{}, err
	}
	return riskTotalEventRecord(row), nil
}

// LastRiskTotalReleaseTimes 返回一个（空间，环境，结算币）分桶每条全部组合规则最近一次人工解除的时刻（毫秒）。
func (s *Store) LastRiskTotalReleaseTimes(ctx context.Context, spaceID, environment, settlementAsset string) (map[string]int64, error) {
	return lastRiskTotalReleaseTimes(s.db.WithContext(ctx), spaceID, environment, settlementAsset)
}

func (tx *Tx) LastRiskTotalReleaseTimes(spaceID, environment, settlementAsset string) (map[string]int64, error) {
	return lastRiskTotalReleaseTimes(tx.db, spaceID, environment, settlementAsset)
}

func lastRiskTotalReleaseTimes(db *gorm.DB, spaceID, environment, settlementAsset string) (map[string]int64, error) {
	var rows []struct {
		Rule       string `gorm:"column:c_rule"`
		ReleasedAt int64  `gorm:"column:released_at"`
	}
	if err := db.Raw(queryLastRiskTotalReleaseTimes, spaceID, environment, normalizeAssetKey(settlementAsset), RiskReleaseUser).Scan(&rows).Error; err != nil {
		return nil, err
	}
	times := make(map[string]int64, len(rows))
	for _, row := range rows {
		times[row.Rule] = row.ReleasedAt
	}
	return times, nil
}

// ReleaseRiskTotalEvents 解除一个（空间，环境，结算币）分桶的指定触发记录，返回实际解除的条数。
func (tx *Tx) ReleaseRiskTotalEvents(spaceID, environment, settlementAsset string, eventIDs []string, source, note string, releasedAt int64) (int64, error) {
	switch source {
	case RiskReleaseUser, RiskReleaseDayRoll, RiskReleaseSettings:
	default:
		return 0, fmt.Errorf("%w: 风控解除来源 %q 不支持", ErrInvalidRecord, source)
	}
	asset := normalizeAssetKey(settlementAsset)
	if asset == "" {
		return 0, fmt.Errorf("%w: 缺少结算币", ErrInvalidRecord)
	}
	ids := dedupeNonEmptyStrings(eventIDs)
	if len(ids) == 0 {
		return 0, nil
	}
	if releasedAt <= 0 {
		return 0, fmt.Errorf("%w: 风控解除时间无效", ErrInvalidRecord)
	}
	result := tx.db.Table("t_risk_total_events").
		Where("c_space_id = ? AND c_environment = ? AND c_settlement_asset = ? AND c_event_id IN ? AND c_released_at IS NULL", spaceID, environment, asset, ids).
		Updates(map[string]any{"c_released_at": releasedAt, "c_release_source": source, "c_release_note": strings.TrimSpace(note)})
	if result.Error != nil {
		return 0, writeError(result.Error)
	}
	return result.RowsAffected, nil
}

// LatestManualCashflowAtByBucket 返回一个（空间，环境，结算币）分桶内全部组合里最近一次手工现金流的新增或修改时刻（毫秒），没有时为 0。
func (s *Store) LatestManualCashflowAtByBucket(ctx context.Context, spaceID, environment, settlementAsset string) (int64, error) {
	return latestManualCashflowAtByBucket(s.db.WithContext(ctx), spaceID, environment, settlementAsset)
}

func (tx *Tx) LatestManualCashflowAtByBucket(spaceID, environment, settlementAsset string) (int64, error) {
	return latestManualCashflowAtByBucket(tx.db, spaceID, environment, settlementAsset)
}

func latestManualCashflowAtByBucket(db *gorm.DB, spaceID, environment, settlementAsset string) (int64, error) {
	var latest int64
	if err := db.Raw(queryLatestManualCashflowAtByBucket, spaceID, environment, normalizeAssetKey(settlementAsset), CashflowSourceManual).Scan(&latest).Error; err != nil {
		return 0, err
	}
	return latest, nil
}

const (
	queryRiskTotalSettings = `SELECT c_space_id, c_environment, c_settlement_asset, c_rules_json
		FROM t_risk_total_settings
		WHERE c_space_id = ? AND c_environment = ? AND c_settlement_asset = ?`
	execPutRiskTotalSettings = `INSERT INTO t_risk_total_settings (c_space_id, c_environment, c_settlement_asset, c_rules_json)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_environment, c_settlement_asset) DO UPDATE SET
			c_rules_json = excluded.c_rules_json,
			c_mtime = ` + sqlUnixMilliNow
	execDeleteRiskTotalSettings = `DELETE FROM t_risk_total_settings
		WHERE c_space_id = ? AND c_environment = ? AND c_settlement_asset = ?`
	execInsertRiskTotalEvent = `INSERT INTO t_risk_total_events (
			c_event_id, c_space_id, c_environment, c_settlement_asset, c_rule, c_action, c_limit, c_observed,
			c_base_time, c_base_equity, c_net_cashflow, c_equity, c_degraded, c_triggered_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	queryLastRiskTotalReleaseTimes = `SELECT c_rule, MAX(c_released_at) AS released_at FROM t_risk_total_events
		WHERE c_space_id = ? AND c_environment = ? AND c_settlement_asset = ? AND c_release_source = ?
		GROUP BY c_rule`
	queryLatestManualCashflowAtByBucket = `SELECT COALESCE(MAX(c.c_mtime), 0) FROM t_cashflows c
		JOIN t_logical_accounts a ON a.c_space_id = c.c_space_id AND a.c_logical_account_id = c.c_logical_account_id
		WHERE a.c_space_id = ? AND a.c_environment = ? AND a.c_settlement_asset = ?
			AND (c.c_source = ? OR c.c_mtime > c.c_ctime)`
)
