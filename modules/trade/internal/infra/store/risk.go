package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"gorm.io/gorm"
)

// 风控触发记录的解除来源；未解除时为空串。
const (
	RiskReleaseUser     = "USER"
	RiskReleaseDayRoll  = "DAY_ROLL"
	RiskReleaseSettings = "SETTINGS"
)

// riskActionAlert 是“只告警”的动作名（同 risksettings.ActionAlert）：只告警的记录不限制开仓。
const riskActionAlert = "ALERT"

// RiskSettingsRecord 是一行风控设置；LogicalAccountID 为空表示空间默认。LimitsJSON 是下单前上限，没写过为 {}。
type RiskSettingsRecord struct {
	SpaceID          string
	LogicalAccountID string
	RulesJSON        string
	LimitsJSON       string
}

// RiskEventRecord 是一条风控触发记录；时间为 Unix 毫秒，ReleasedAt 为 0 表示未解除。
type RiskEventRecord struct {
	SpaceID          string
	EventID          string
	LogicalAccountID string
	Rule             string
	Action           string
	Limit            string
	Observed         string
	BaseTime         int64
	BaseEquity       string
	NetCashflow      string
	Equity           string
	Degraded         bool
	TriggeredAt      int64
	ReleasedAt       int64
	ReleaseSource    string
	ReleaseNote      string
}

// Active 报告记录是否未解除。
func (r RiskEventRecord) Active() bool { return r.ReleasedAt == 0 }

// Restricting 报告记录是否让组合处于限制开仓：未解除且不是只告警。
func (r RiskEventRecord) Restricting() bool { return r.Active() && r.Action != riskActionAlert }

// RiskEventQuery 是触发记录的查询条件；SpaceID 为空时查全部空间。
type RiskEventQuery struct {
	SpaceID          string
	LogicalAccountID string
	ActiveOnly       bool
	Limit            int
	Offset           int
}

type riskSettingsRow struct {
	SpaceID          string `gorm:"column:c_space_id"`
	LogicalAccountID string `gorm:"column:c_logical_account_id"`
	RulesJSON        string `gorm:"column:c_rules_json"`
	LimitsJSON       string `gorm:"column:c_limits_json"`
}

type riskEventRow struct {
	SpaceID          string `gorm:"column:c_space_id"`
	EventID          string `gorm:"column:c_event_id"`
	LogicalAccountID string `gorm:"column:c_logical_account_id"`
	Rule             string `gorm:"column:c_rule"`
	Action           string `gorm:"column:c_action"`
	Limit            string `gorm:"column:c_limit"`
	Observed         string `gorm:"column:c_observed"`
	BaseTime         int64  `gorm:"column:c_base_time"`
	BaseEquity       string `gorm:"column:c_base_equity"`
	NetCashflow      string `gorm:"column:c_net_cashflow"`
	Equity           string `gorm:"column:c_equity"`
	Degraded         bool   `gorm:"column:c_degraded"`
	TriggeredAt      int64  `gorm:"column:c_triggered_at"`
	ReleasedAt       *int64 `gorm:"column:c_released_at"`
	ReleaseSource    string `gorm:"column:c_release_source"`
	ReleaseNote      string `gorm:"column:c_release_note"`
}

func riskEventRecord(row riskEventRow) RiskEventRecord {
	record := RiskEventRecord{
		SpaceID: row.SpaceID, EventID: row.EventID, LogicalAccountID: row.LogicalAccountID,
		Rule: row.Rule, Action: row.Action, Limit: row.Limit, Observed: row.Observed,
		BaseTime: row.BaseTime, BaseEquity: row.BaseEquity, NetCashflow: row.NetCashflow, Equity: row.Equity,
		Degraded: row.Degraded, TriggeredAt: row.TriggeredAt,
		ReleaseSource: row.ReleaseSource, ReleaseNote: row.ReleaseNote,
	}
	if row.ReleasedAt != nil {
		record.ReleasedAt = *row.ReleasedAt
	}
	return record
}

// GetRiskSettings 读一行风控设置；logicalAccountID 为空读空间默认。没有这一行时 found 为假。
func (s *Store) GetRiskSettings(ctx context.Context, spaceID, logicalAccountID string) (RiskSettingsRecord, bool, error) {
	return getRiskSettings(s.db.WithContext(ctx), spaceID, logicalAccountID)
}

func (tx *Tx) GetRiskSettings(spaceID, logicalAccountID string) (RiskSettingsRecord, bool, error) {
	return getRiskSettings(tx.db, spaceID, logicalAccountID)
}

func getRiskSettings(db *gorm.DB, spaceID, logicalAccountID string) (RiskSettingsRecord, bool, error) {
	var rows []riskSettingsRow
	if err := db.Raw(queryRiskSettings, spaceID, logicalAccountID).Scan(&rows).Error; err != nil {
		return RiskSettingsRecord{}, false, err
	}
	if len(rows) == 0 {
		return RiskSettingsRecord{}, false, nil
	}
	return RiskSettingsRecord(rows[0]), true, nil
}

// ListRiskSettings 列出风控设置行；spaceID 为空时列全部空间。
func (s *Store) ListRiskSettings(ctx context.Context, spaceID string) ([]RiskSettingsRecord, error) {
	db := s.db.WithContext(ctx).Table("t_risk_settings")
	if spaceID != "" {
		db = db.Where("c_space_id = ?", spaceID)
	}
	var rows []riskSettingsRow
	if err := db.Order("c_space_id, c_logical_account_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]RiskSettingsRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, RiskSettingsRecord(row))
	}
	return records, nil
}

// PutRiskSettings 写一行风控设置（不存在就新建）；LimitsJSON 为空按 {} 写。
func (tx *Tx) PutRiskSettings(record RiskSettingsRecord) error {
	if blank(record.SpaceID) || blank(record.RulesJSON) {
		return fmt.Errorf("%w: 风控设置缺少空间或内容", ErrInvalidRecord)
	}
	limits := record.LimitsJSON
	if blank(limits) {
		limits = "{}"
	}
	return writeError(tx.db.Exec(execPutRiskSettings, record.SpaceID, record.LogicalAccountID, record.RulesJSON, limits).Error)
}

// ErrRiskLimitsUnreadable 表示库里的下单前上限读不出来：不能当成没设置，开仓、目标换算和下单都要报错。
var ErrRiskLimitsUnreadable = errors.New("风控的下单前上限读不出来")

// ResolveRiskLimits 返回一个组合生效的下单前上限：组合覆盖按字段盖住空间默认。
func (s *Store) ResolveRiskLimits(ctx context.Context, spaceID, logicalAccountID string) (risksettings.Limits, error) {
	defaults, _, err := s.GetRiskSettings(ctx, spaceID, "")
	if err != nil {
		return risksettings.Limits{}, err
	}
	overrides := RiskSettingsRecord{}
	if logicalAccountID != "" {
		if overrides, _, err = s.GetRiskSettings(ctx, spaceID, logicalAccountID); err != nil {
			return risksettings.Limits{}, err
		}
	}
	return MergeRiskLimits(defaults, overrides)
}

// MergeRiskLimits 解析并按字段合并两行设置里的下单前上限。
func MergeRiskLimits(defaults, overrides RiskSettingsRecord) (risksettings.Limits, error) {
	base, err := risksettings.ParseLimits(defaults.LimitsJSON)
	if err != nil {
		return risksettings.Limits{}, fmt.Errorf("%w（空间默认）：%w", ErrRiskLimitsUnreadable, err)
	}
	override, err := risksettings.ParseLimits(overrides.LimitsJSON)
	if err != nil {
		return risksettings.Limits{}, fmt.Errorf("%w（组合覆盖）：%w", ErrRiskLimitsUnreadable, err)
	}
	return risksettings.MergeLimits(base, override), nil
}

// DeleteRiskSettings 删掉一行风控设置：组合的全部规则都改回跟随默认时用。
func (tx *Tx) DeleteRiskSettings(spaceID, logicalAccountID string) error {
	return writeError(tx.db.Exec(execDeleteRiskSettings, spaceID, logicalAccountID).Error)
}

// InsertRiskEvent 插入一条未解除的触发记录；同一组合同一规则已有未解除记录时返回 ErrConflict。
func (tx *Tx) InsertRiskEvent(record RiskEventRecord) error {
	if blank(record.SpaceID) || blank(record.EventID) || blank(record.LogicalAccountID) || record.TriggeredAt <= 0 {
		return fmt.Errorf("%w: 风控触发记录缺少必填字段", ErrInvalidRecord)
	}
	return writeError(tx.db.Exec(execInsertRiskEvent,
		record.SpaceID, record.EventID, record.LogicalAccountID, record.Rule, record.Action,
		record.Limit, record.Observed, record.BaseTime, record.BaseEquity, record.NetCashflow, record.Equity,
		record.Degraded, record.TriggeredAt).Error)
}

// ListRiskEvents 按条件列出触发记录，新的在前。
func (s *Store) ListRiskEvents(ctx context.Context, query RiskEventQuery) ([]RiskEventRecord, error) {
	return listRiskEvents(s.db.WithContext(ctx), query)
}

func (tx *Tx) ListRiskEvents(query RiskEventQuery) ([]RiskEventRecord, error) {
	return listRiskEvents(tx.db, query)
}

func riskEventFilter(db *gorm.DB, query RiskEventQuery) *gorm.DB {
	db = db.Table("t_risk_events")
	if query.SpaceID != "" {
		db = db.Where("c_space_id = ?", query.SpaceID)
	}
	if query.LogicalAccountID != "" {
		db = db.Where("c_logical_account_id = ?", query.LogicalAccountID)
	}
	if query.ActiveOnly {
		db = db.Where("c_released_at IS NULL")
	}
	return db
}

func listRiskEvents(db *gorm.DB, query RiskEventQuery) ([]RiskEventRecord, error) {
	db = riskEventFilter(db, query).Order("c_triggered_at DESC, c_event_id DESC")
	if query.Limit > 0 {
		db = db.Limit(query.Limit)
	}
	if query.Offset > 0 {
		db = db.Offset(query.Offset)
	}
	var rows []riskEventRow
	if err := db.Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]RiskEventRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, riskEventRecord(row))
	}
	return records, nil
}

// CountRiskEvents 返回符合条件（不计分页）的触发记录条数。
func (s *Store) CountRiskEvents(ctx context.Context, query RiskEventQuery) (int64, error) {
	var count int64
	err := riskEventFilter(s.db.WithContext(ctx), query).Count(&count).Error
	return count, err
}

// GetRiskEvent 按记录 ID 读一条触发记录。
func (s *Store) GetRiskEvent(ctx context.Context, spaceID, eventID string) (RiskEventRecord, error) {
	return getRiskEvent(s.db.WithContext(ctx), spaceID, eventID)
}

func (tx *Tx) GetRiskEvent(spaceID, eventID string) (RiskEventRecord, error) {
	return getRiskEvent(tx.db, spaceID, eventID)
}

func getRiskEvent(db *gorm.DB, spaceID, eventID string) (RiskEventRecord, error) {
	var row riskEventRow
	if err := db.Table("t_risk_events").Where("c_space_id = ? AND c_event_id = ?", spaceID, eventID).Take(&row).Error; err != nil {
		return RiskEventRecord{}, err
	}
	return riskEventRecord(row), nil
}

// HasRiskRestriction 报告组合当前是否处于风控限制开仓：组合自己的记录或本空间同环境同结算币分桶的全部组合记录。
func (s *Store) HasRiskRestriction(ctx context.Context, spaceID, logicalAccountID string) (bool, error) {
	return hasRiskRestriction(s.db.WithContext(ctx), spaceID, logicalAccountID)
}

func (tx *Tx) HasRiskRestriction(spaceID, logicalAccountID string) (bool, error) {
	return hasRiskRestriction(tx.db, spaceID, logicalAccountID)
}

func hasRiskRestriction(db *gorm.DB, spaceID, logicalAccountID string) (bool, error) {
	var count int64
	if err := db.Raw(queryRiskRestrictionCount, spaceID, logicalAccountID, riskActionAlert,
		spaceID, logicalAccountID, riskActionAlert).Scan(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// LastRiskReleaseTimes 返回每条规则最近一次人工解除的时刻（毫秒），没有人工解除过的规则不在返回值里。
// 系统自动结束（DAY_ROLL、SETTINGS）不改变起算点。
func (s *Store) LastRiskReleaseTimes(ctx context.Context, spaceID, logicalAccountID string) (map[string]int64, error) {
	return lastRiskReleaseTimes(s.db.WithContext(ctx), spaceID, logicalAccountID)
}

func (tx *Tx) LastRiskReleaseTimes(spaceID, logicalAccountID string) (map[string]int64, error) {
	return lastRiskReleaseTimes(tx.db, spaceID, logicalAccountID)
}

func lastRiskReleaseTimes(db *gorm.DB, spaceID, logicalAccountID string) (map[string]int64, error) {
	var rows []struct {
		Rule       string `gorm:"column:c_rule"`
		ReleasedAt int64  `gorm:"column:released_at"`
	}
	if err := db.Raw(queryLastRiskReleaseTimes, spaceID, logicalAccountID, RiskReleaseUser).Scan(&rows).Error; err != nil {
		return nil, err
	}
	times := make(map[string]int64, len(rows))
	for _, row := range rows {
		times[row.Rule] = row.ReleasedAt
	}
	return times, nil
}

// ReleaseRiskEvents 解除一个组合的指定触发记录，返回实际解除的条数；已经解除的记录不重复解除。
func (tx *Tx) ReleaseRiskEvents(spaceID, logicalAccountID string, eventIDs []string, source, note string, releasedAt int64) (int64, error) {
	switch source {
	case RiskReleaseUser, RiskReleaseDayRoll, RiskReleaseSettings:
	default:
		return 0, fmt.Errorf("%w: 风控解除来源 %q 不支持", ErrInvalidRecord, source)
	}
	ids := dedupeNonEmptyStrings(eventIDs)
	if len(ids) == 0 {
		return 0, nil
	}
	if releasedAt <= 0 {
		return 0, fmt.Errorf("%w: 风控解除时间无效", ErrInvalidRecord)
	}
	result := tx.db.Table("t_risk_events").
		Where("c_space_id = ? AND c_logical_account_id = ? AND c_event_id IN ? AND c_released_at IS NULL", spaceID, logicalAccountID, ids).
		Updates(map[string]any{"c_released_at": releasedAt, "c_release_source": source, "c_release_note": strings.TrimSpace(note)})
	if result.Error != nil {
		return 0, writeError(result.Error)
	}
	return result.RowsAffected, nil
}

// LatestManualCashflowAt 返回组合最近一次手工现金流的新增或修改时刻（毫秒），没有时为 0。
// 人工改过状态或备注的其他现金流也算：改状态会让历史净值出现人为的变化（只改备注不会，但不为区分它另加字段）。
func (s *Store) LatestManualCashflowAt(ctx context.Context, spaceID, logicalAccountID string) (int64, error) {
	return latestManualCashflowAt(s.db.WithContext(ctx), spaceID, logicalAccountID)
}

func (tx *Tx) LatestManualCashflowAt(spaceID, logicalAccountID string) (int64, error) {
	return latestManualCashflowAt(tx.db, spaceID, logicalAccountID)
}

func latestManualCashflowAt(db *gorm.DB, spaceID, logicalAccountID string) (int64, error) {
	var latest int64
	if err := db.Raw(queryLatestManualCashflowAt, spaceID, logicalAccountID, CashflowSourceManual).Scan(&latest).Error; err != nil {
		return 0, err
	}
	return latest, nil
}

// LatestEquityPointAtOrBefore 返回组合不晚于 bucketTime 的最后一个权益点；没有时 found 为假。
func (s *Store) LatestEquityPointAtOrBefore(ctx context.Context, spaceID, logicalAccountID string, bucketTime int64) (EquityPointRecord, bool, error) {
	points, err := s.ListLogicalAccountEquityPointsLatest(ctx, spaceID, logicalAccountID, bucketTime, 1)
	if err != nil || len(points) == 0 {
		return EquityPointRecord{}, false, err
	}
	return points[0], true, nil
}

// ListLogicalAccountEquityPointsLatest 返回不晚于 toBucket 的最后几个权益点（按时间倒序）；toBucket 为 0 时不限。
func (s *Store) ListLogicalAccountEquityPointsLatest(ctx context.Context, spaceID, logicalAccountID string, toBucket int64, limit int) ([]EquityPointRecord, error) {
	if limit <= 0 {
		return nil, errors.New("权益点条数必须大于 0")
	}
	db := s.db.WithContext(ctx).Table("t_logical_account_equity_points").Where("c_space_id = ? AND c_logical_account_id = ?", spaceID, logicalAccountID)
	if toBucket > 0 {
		db = db.Where("c_bucket_time <= ?", toBucket)
	}
	var rows []equityPointRow
	if err := db.Order("c_bucket_time DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return equityPointRecords(rows), nil
}

const (
	queryRiskSettings = `SELECT c_space_id, c_logical_account_id, c_rules_json, c_limits_json
		FROM t_risk_settings
		WHERE c_space_id = ? AND c_logical_account_id = ?`
	execPutRiskSettings = `INSERT INTO t_risk_settings (c_space_id, c_logical_account_id, c_rules_json, c_limits_json)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_logical_account_id) DO UPDATE SET
			c_rules_json = excluded.c_rules_json,
			c_limits_json = excluded.c_limits_json,
			c_mtime = ` + sqlUnixMilliNow
	execDeleteRiskSettings = `DELETE FROM t_risk_settings WHERE c_space_id = ? AND c_logical_account_id = ?`
	execInsertRiskEvent    = `INSERT INTO t_risk_events (
			c_space_id, c_event_id, c_logical_account_id, c_rule, c_action,
			c_limit, c_observed, c_base_time, c_base_equity, c_net_cashflow, c_equity,
			c_degraded, c_triggered_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	queryRiskRestrictionCount = `SELECT (
			SELECT COUNT(*) FROM t_risk_events
			WHERE c_space_id = ? AND c_logical_account_id = ? AND c_released_at IS NULL AND c_action <> ?
		) + (
			SELECT COUNT(*) FROM t_risk_total_events e
			JOIN t_logical_accounts a
				ON a.c_space_id = e.c_space_id
				AND a.c_environment = e.c_environment
				AND a.c_settlement_asset = e.c_settlement_asset
			WHERE a.c_space_id = ? AND a.c_logical_account_id = ? AND e.c_released_at IS NULL AND e.c_action <> ?
		)`
	queryLastRiskReleaseTimes = `SELECT c_rule, MAX(c_released_at) AS released_at FROM t_risk_events
		WHERE c_space_id = ? AND c_logical_account_id = ? AND c_release_source = ?
		GROUP BY c_rule`
	queryLatestManualCashflowAt = `SELECT COALESCE(MAX(c_mtime), 0) FROM t_cashflows
		WHERE c_space_id = ? AND c_logical_account_id = ? AND (c_source = ? OR c_mtime > c_ctime)`
)
