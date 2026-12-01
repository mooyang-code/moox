package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"gorm.io/gorm"
)

// 资产日报计划范围类型。
const (
	DigestScopeSpace          = "SPACE"
	DigestScopeLogicalAccount = "LOGICAL_ACCOUNT"
	DigestScopeTag            = "TAG"
)

const (
	DefaultDigestTimezone = "Asia/Shanghai"
	DefaultDigestSendTime = "08:00"
)

// DigestScheduleRecord 是 t_portfolio_digest_schedules 的存储模型。
type DigestScheduleRecord struct {
	SpaceID      string
	ScheduleID   string
	ScopeType    string
	ScopeID      string
	Enabled      bool
	Timezone     string
	SendTime     string
	RedactAmount bool
	LastSentDate string
	LastError    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type digestScheduleRow struct {
	SpaceID      string    `gorm:"column:c_space_id"`
	ScheduleID   string    `gorm:"column:c_schedule_id"`
	ScopeType    string    `gorm:"column:c_scope_type"`
	ScopeID      string    `gorm:"column:c_scope_id"`
	Enabled      int       `gorm:"column:c_enabled"`
	Timezone     string    `gorm:"column:c_timezone"`
	SendTime     string    `gorm:"column:c_send_time"`
	RedactAmount int       `gorm:"column:c_redact_amount"`
	LastSentDate string    `gorm:"column:c_last_sent_date"`
	LastError    string    `gorm:"column:c_last_error"`
	CreatedAt    time.Time `gorm:"column:c_ctime"`
	UpdatedAt    time.Time `gorm:"column:c_mtime"`
}

func (digestScheduleRow) TableName() string {
	return "t_portfolio_digest_schedules"
}

func digestScheduleRecord(row digestScheduleRow) DigestScheduleRecord {
	return DigestScheduleRecord{
		SpaceID:      row.SpaceID,
		ScheduleID:   row.ScheduleID,
		ScopeType:    row.ScopeType,
		ScopeID:      row.ScopeID,
		Enabled:      row.Enabled != 0,
		Timezone:     row.Timezone,
		SendTime:     row.SendTime,
		RedactAmount: row.RedactAmount != 0,
		LastSentDate: row.LastSentDate,
		LastError:    row.LastError,
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

func ValidateDigestScope(scopeType, scopeID string) error {
	scopeID = strings.TrimSpace(scopeID)
	if scopeID == "" {
		return fmt.Errorf("%w: digest scope_id is required", ErrInvalidRecord)
	}
	switch scopeType {
	case DigestScopeSpace:
		switch exchange.AccountEnvironment(scopeID) {
		case exchange.AccountEnvironmentPaper, exchange.AccountEnvironmentTestnet, exchange.AccountEnvironmentProduction:
			return nil
		default:
			return fmt.Errorf("%w: SPACE digest scope_id must be PAPER, TESTNET, or PRODUCTION", ErrInvalidRecord)
		}
	case DigestScopeLogicalAccount, DigestScopeTag:
		return nil
	default:
		return fmt.Errorf("%w: invalid digest scope_type %q", ErrInvalidRecord, scopeType)
	}
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func ValidateDigestSendTime(sendTime string) error {
	if len(sendTime) != 5 || sendTime[2] != ':' ||
		!isASCIIDigit(sendTime[0]) || !isASCIIDigit(sendTime[1]) ||
		!isASCIIDigit(sendTime[3]) || !isASCIIDigit(sendTime[4]) {
		return fmt.Errorf("%w: digest send_time must be HH:MM", ErrInvalidRecord)
	}
	hour := int(sendTime[0]-'0')*10 + int(sendTime[1]-'0')
	min := int(sendTime[3]-'0')*10 + int(sendTime[4]-'0')
	if hour > 23 || min > 59 {
		return fmt.Errorf("%w: invalid digest send_time %q", ErrInvalidRecord, sendTime)
	}
	return nil
}

func ValidateDigestTimezone(tz string) error {
	if tz == "" || strings.TrimSpace(tz) != tz {
		return fmt.Errorf("%w: digest timezone must be a non-empty IANA timezone without surrounding whitespace", ErrInvalidRecord)
	}
	if strings.EqualFold(tz, "Local") {
		return fmt.Errorf("%w: digest timezone cannot be %q; specify an explicit IANA timezone", ErrInvalidRecord, tz)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("%w: invalid digest timezone %q: %v", ErrInvalidRecord, tz, err)
	}
	return nil
}

// UpsertDigestSchedule 创建或更新资产日报计划。
// 若按 schedule_id 命中则更新；否则若按 (space_id, scope_type, scope_id) 命中则更新已有计划；否则新建。
func (tx *Tx) UpsertDigestSchedule(record DigestScheduleRecord) (DigestScheduleRecord, error) {
	spaceID := strings.TrimSpace(record.SpaceID)
	if spaceID == "" {
		return DigestScheduleRecord{}, fmt.Errorf("%w: digest schedule space_id is required", ErrInvalidRecord)
	}
	scopeType := strings.TrimSpace(record.ScopeType)
	scopeID := strings.TrimSpace(record.ScopeID)
	if err := ValidateDigestScope(scopeType, scopeID); err != nil {
		return DigestScheduleRecord{}, err
	}
	tz := strings.TrimSpace(record.Timezone)
	if tz == "" {
		tz = DefaultDigestTimezone
	}
	if err := ValidateDigestTimezone(tz); err != nil {
		return DigestScheduleRecord{}, err
	}
	sendTime := strings.TrimSpace(record.SendTime)
	if sendTime == "" {
		sendTime = DefaultDigestSendTime
	}
	if err := ValidateDigestSendTime(sendTime); err != nil {
		return DigestScheduleRecord{}, err
	}
	if err := tx.verifyDigestTargetExists(spaceID, scopeType, scopeID); err != nil {
		return DigestScheduleRecord{}, err
	}

	enabledInt := boolToInt(record.Enabled)
	redactInt := boolToInt(record.RedactAmount)
	scheduleID := strings.TrimSpace(record.ScheduleID)

	if scheduleID != "" {
		existing, err := tx.GetDigestSchedule(spaceID, scheduleID)
		if err == nil {
			lastSent := existing.LastSentDate
			lastErr := existing.LastError
			if existing.ScopeType != scopeType || existing.ScopeID != scopeID {
				lastSent = ""
				lastErr = ""
			}
			res := tx.db.Exec(
				execUpdateDigestSchedule,
				scopeType, scopeID, enabledInt, tz, sendTime, redactInt, lastSent, lastErr,
				spaceID, scheduleID,
			)
			if res.Error != nil {
				return DigestScheduleRecord{}, writeError(res.Error)
			}
			return tx.GetDigestSchedule(spaceID, scheduleID)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return DigestScheduleRecord{}, err
		}
	}

	// 检查同范围计划是否已存在。
	var existingByScope digestScheduleRow
	err := tx.db.Where("c_space_id = ? AND c_scope_type = ? AND c_scope_id = ?", spaceID, scopeType, scopeID).
		Take(&existingByScope).Error
	if err == nil {
		res := tx.db.Exec(
			execUpdateDigestSchedule,
			scopeType, scopeID, enabledInt, tz, sendTime, redactInt,
			existingByScope.LastSentDate, existingByScope.LastError,
			spaceID, existingByScope.ScheduleID,
		)
		if res.Error != nil {
			return DigestScheduleRecord{}, writeError(res.Error)
		}
		return tx.GetDigestSchedule(spaceID, existingByScope.ScheduleID)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return DigestScheduleRecord{}, err
	}

	if scheduleID == "" {
		return DigestScheduleRecord{}, fmt.Errorf("%w: digest schedule_id is required on insert", ErrInvalidRecord)
	}
	if err := writeError(tx.db.Exec(
		execInsertDigestSchedule,
		spaceID, scheduleID, scopeType, scopeID, enabledInt, tz, sendTime, redactInt,
	).Error); err != nil {
		return DigestScheduleRecord{}, err
	}
	return tx.GetDigestSchedule(spaceID, scheduleID)
}

func (tx *Tx) verifyDigestTargetExists(spaceID, scopeType, scopeID string) error {
	switch scopeType {
	case DigestScopeLogicalAccount:
		if _, err := tx.GetLogicalAccount(spaceID, scopeID); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: logical account %q not found", ErrInvalidRecord, scopeID)
			}
			return err
		}
	case DigestScopeTag:
		if _, err := tx.GetPortfolioTag(spaceID, scopeID); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: portfolio tag %q not found", ErrInvalidRecord, scopeID)
			}
			return err
		}
	}
	return nil
}

func (tx *Tx) DeleteDigestSchedule(spaceID, scheduleID string) error {
	spaceID = strings.TrimSpace(spaceID)
	scheduleID = strings.TrimSpace(scheduleID)
	if spaceID == "" || scheduleID == "" {
		return fmt.Errorf("%w: digest schedule space and id are required", ErrInvalidRecord)
	}
	res := tx.db.Exec(execDeleteDigestSchedule, spaceID, scheduleID)
	if res.Error != nil {
		return writeError(res.Error)
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (s *Store) GetDigestSchedule(ctx context.Context, spaceID, scheduleID string) (DigestScheduleRecord, error) {
	return getDigestSchedule(s.db.WithContext(ctx), spaceID, scheduleID)
}

func (tx *Tx) GetDigestSchedule(spaceID, scheduleID string) (DigestScheduleRecord, error) {
	return getDigestSchedule(tx.db, spaceID, scheduleID)
}

func getDigestSchedule(db *gorm.DB, spaceID, scheduleID string) (DigestScheduleRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	scheduleID = strings.TrimSpace(scheduleID)
	var row digestScheduleRow
	if err := db.Where("c_space_id = ? AND c_schedule_id = ?", spaceID, scheduleID).Take(&row).Error; err != nil {
		return DigestScheduleRecord{}, err
	}
	return digestScheduleRecord(row), nil
}

func (s *Store) ListDigestSchedules(ctx context.Context, spaceID string) ([]DigestScheduleRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return nil, fmt.Errorf("%w: space_id is required", ErrInvalidRecord)
	}
	var rows []digestScheduleRow
	if err := s.db.WithContext(ctx).Where("c_space_id = ?", spaceID).
		Order("c_scope_type ASC, c_scope_id ASC, c_schedule_id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DigestScheduleRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, digestScheduleRecord(row))
	}
	return out, nil
}

// ListEnabledDigestSchedules 返回所有空间内处于启用状态的日报计划，供后台调度器每分钟巡检。
func (s *Store) ListEnabledDigestSchedules(ctx context.Context) ([]DigestScheduleRecord, error) {
	var rows []digestScheduleRow
	if err := s.db.WithContext(ctx).Where("c_enabled = 1").
		Order("c_space_id ASC, c_schedule_id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DigestScheduleRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, digestScheduleRecord(row))
	}
	return out, nil
}

func (tx *Tx) MarkDigestScheduleSent(spaceID, scheduleID, sentDate string) error {
	spaceID = strings.TrimSpace(spaceID)
	scheduleID = strings.TrimSpace(scheduleID)
	sentDate = strings.TrimSpace(sentDate)
	if spaceID == "" || scheduleID == "" {
		return fmt.Errorf("%w: digest schedule space and id are required", ErrInvalidRecord)
	}
	if _, err := time.Parse("2006-01-02", sentDate); err != nil {
		return fmt.Errorf("%w: invalid digest sent_date %q", ErrInvalidRecord, sentDate)
	}
	res := tx.db.Exec(execMarkDigestScheduleSent, sentDate, spaceID, scheduleID)
	if res.Error != nil {
		return writeError(res.Error)
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (tx *Tx) MarkDigestScheduleError(spaceID, scheduleID, errMsg string) error {
	spaceID = strings.TrimSpace(spaceID)
	scheduleID = strings.TrimSpace(scheduleID)
	if spaceID == "" || scheduleID == "" {
		return fmt.Errorf("%w: digest schedule space and id are required", ErrInvalidRecord)
	}
	res := tx.db.Exec(execMarkDigestScheduleError, strings.TrimSpace(errMsg), spaceID, scheduleID)
	if res.Error != nil {
		return writeError(res.Error)
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

const (
	execInsertDigestSchedule = `INSERT INTO t_portfolio_digest_schedules (
		c_space_id, c_schedule_id, c_scope_type, c_scope_id,
		c_enabled, c_timezone, c_send_time, c_redact_amount
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

	execUpdateDigestSchedule = `UPDATE t_portfolio_digest_schedules
		SET c_scope_type = ?, c_scope_id = ?, c_enabled = ?,
			c_timezone = ?, c_send_time = ?, c_redact_amount = ?,
			c_last_sent_date = ?, c_last_error = ?, c_mtime = CURRENT_TIMESTAMP
		WHERE c_space_id = ? AND c_schedule_id = ?`

	execDeleteDigestSchedule = `DELETE FROM t_portfolio_digest_schedules
		WHERE c_space_id = ? AND c_schedule_id = ?`

	execDeleteDigestSchedulesByScope = `DELETE FROM t_portfolio_digest_schedules
		WHERE c_space_id = ? AND c_scope_type = ? AND c_scope_id = ?`

	execMarkDigestScheduleSent = `UPDATE t_portfolio_digest_schedules
		SET c_last_sent_date = ?, c_last_error = '', c_mtime = CURRENT_TIMESTAMP
		WHERE c_space_id = ? AND c_schedule_id = ?`

	execMarkDigestScheduleError = `UPDATE t_portfolio_digest_schedules
		SET c_last_error = ?, c_mtime = CURRENT_TIMESTAMP
		WHERE c_space_id = ? AND c_schedule_id = ?`
)
