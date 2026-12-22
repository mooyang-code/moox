package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

var ErrInvalidOperatorAction = errors.New("人工操作记录不合法")

const (
	// ActionManualOrder 是人工下单，按组合的控制模式决定要不要先接管（见 operator.Service.PlaceOrder）。
	ActionManualOrder = "MANUAL_ORDER"
	ActionCancelOrder = "CANCEL_ORDER"
	ActionFlatten     = "FLATTEN"
	// ActionReduce 按比例减仓，清仓就是比例为 100% 的减仓。
	ActionReduce = "REDUCE"
	// ActionDelistFlatten 对单个下架标的清仓，不暂停组合。
	ActionDelistFlatten = "DELIST_FLATTEN"
)

// 操作动作的触发来源；程序按本字段识别风控/下架/人工动作，不依赖 ActionID 前缀。
const (
	ActionSourceUser   = "USER"
	ActionSourceMargin = "MARGIN"
	ActionSourceDelist = "DELIST"
	ActionSourceRisk   = "RISK"
)

const (
	ActionStatusRunning   = "RUNNING"
	ActionStatusCompleted = "COMPLETED"
	ActionStatusPartial   = "PARTIAL"
	ActionStatusFailed    = "FAILED"
)

type OperatorActionRecord struct {
	SpaceID          string
	ActionID         string
	LogicalAccountID string
	ActionType       string
	// Source 标识操作来源：USER 人工、MARGIN 保证金率风控、DELIST 下架清仓、RISK 亏损上限风控。
	Source      string
	Reason      string
	RequestJSON string
	Status      string
	ResultJSON  *string
	LastError   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (r OperatorActionRecord) Validate() error {
	if blank(r.SpaceID) || blank(r.ActionID) || blank(r.LogicalAccountID) ||
		blank(r.Reason) || blank(r.RequestJSON) ||
		!validOperatorActionType(r.ActionType) || !validOperatorActionStatus(r.Status) ||
		(r.Source != "" && !validOperatorActionSource(r.Source)) {
		return fmt.Errorf("%w: 缺少必填字段或取值不受支持", ErrInvalidOperatorAction)
	}
	return nil
}

func validOperatorActionType(value string) bool {
	switch value {
	case ActionManualOrder, ActionCancelOrder, ActionFlatten, ActionReduce, ActionDelistFlatten:
		return true
	default:
		return false
	}
}

func validOperatorActionSource(value string) bool {
	switch value {
	case ActionSourceUser, ActionSourceMargin, ActionSourceDelist, ActionSourceRisk:
		return true
	default:
		return false
	}
}

func validOperatorActionStatus(value string) bool {
	switch value {
	case ActionStatusRunning, ActionStatusCompleted, ActionStatusPartial, ActionStatusFailed:
		return true
	default:
		return false
	}
}

type operatorActionRow struct {
	SpaceID          string  `gorm:"column:c_space_id"`
	ActionID         string  `gorm:"column:c_action_id"`
	LogicalAccountID string  `gorm:"column:c_logical_account_id"`
	ActionType       string  `gorm:"column:c_action_type"`
	Source           string  `gorm:"column:c_source"`
	Reason           string  `gorm:"column:c_reason"`
	RequestJSON      string  `gorm:"column:c_request_json"`
	Status           string  `gorm:"column:c_status"`
	ResultJSON       *string `gorm:"column:c_result_json"`
	LastError        string  `gorm:"column:c_last_error"`
	CreatedAt        int64   `gorm:"column:c_created_at;autoCreateTime:milli"`
	UpdatedAt        int64   `gorm:"column:c_updated_at;autoUpdateTime:milli"`
}

func (operatorActionRow) TableName() string {
	return "t_operator_actions"
}

func (s *Store) CreateOperatorAction(
	ctx context.Context,
	record OperatorActionRecord,
) (OperatorActionRecord, bool, error) {
	record, err := normalizeOperatorAction(record)
	if err != nil {
		return OperatorActionRecord{}, false, err
	}
	var created bool
	var current OperatorActionRecord
	err = s.Transaction(ctx, func(tx *Tx) error {
		var ensureErr error
		current, created, ensureErr = tx.EnsureOperatorAction(record)
		return ensureErr
	})
	if err != nil {
		return OperatorActionRecord{}, false, err
	}
	return current, created, nil
}

func (tx *Tx) CreateOperatorAction(record OperatorActionRecord) (bool, error) {
	_, created, err := tx.EnsureOperatorAction(record)
	return created, err
}

func (tx *Tx) EnsureOperatorAction(
	record OperatorActionRecord,
) (OperatorActionRecord, bool, error) {
	record, err := normalizeOperatorAction(record)
	if err != nil {
		return OperatorActionRecord{}, false, err
	}
	current, err := tx.GetOperatorAction(record.SpaceID, record.ActionID)
	if err == nil {
		if !sameOperatorRequest(current, record) {
			return OperatorActionRecord{}, false, ErrConflict
		}
		return current, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return OperatorActionRecord{}, false, err
	}
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	createdAtMS := createdAt.UTC().UnixMilli()
	updatedAtMS := createdAtMS
	if !record.UpdatedAt.IsZero() {
		updatedAtMS = record.UpdatedAt.UTC().UnixMilli()
	}
	result := tx.db.Exec(execInsertOperatorAction,
		record.SpaceID, record.ActionID, record.LogicalAccountID,
		record.ActionType, record.Source, record.Reason, record.RequestJSON,
		record.Status, record.ResultJSON, record.LastError,
		createdAtMS, updatedAtMS,
	)
	if result.Error != nil {
		return OperatorActionRecord{}, false, writeError(result.Error)
	}
	if result.RowsAffected != 1 {
		current, err = tx.GetOperatorAction(record.SpaceID, record.ActionID)
		if err != nil {
			return OperatorActionRecord{}, false, err
		}
		if !sameOperatorRequest(current, record) {
			return OperatorActionRecord{}, false, ErrConflict
		}
		return current, false, nil
	}
	current, err = tx.GetOperatorAction(record.SpaceID, record.ActionID)
	return current, true, err
}

func normalizeOperatorAction(
	record OperatorActionRecord,
) (OperatorActionRecord, error) {
	requestJSON, err := canonicalJSON(record.RequestJSON, "operator request")
	if err != nil {
		return OperatorActionRecord{}, err
	}
	record.RequestJSON = requestJSON
	if record.Status == "" {
		record.Status = ActionStatusRunning
	}
	if record.Source == "" {
		if record.ActionType == ActionDelistFlatten {
			record.Source = ActionSourceDelist
		} else {
			record.Source = ActionSourceUser
		}
	}
	if err := record.Validate(); err != nil {
		return OperatorActionRecord{}, fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	if record.ResultJSON != nil {
		value, canonicalErr := canonicalJSON(*record.ResultJSON, "operator result")
		if canonicalErr != nil {
			return OperatorActionRecord{}, canonicalErr
		}
		record.ResultJSON = &value
	}
	return record, nil
}

func (s *Store) GetOperatorAction(
	ctx context.Context,
	spaceID string,
	actionID string,
) (OperatorActionRecord, error) {
	var row operatorActionRow
	err := s.db.WithContext(ctx).
		Where("c_space_id = ? AND c_action_id = ?", spaceID, actionID).
		Take(&row).Error
	if err != nil {
		return OperatorActionRecord{}, err
	}
	return operatorActionRecord(row), nil
}

func (tx *Tx) GetOperatorAction(
	spaceID string,
	actionID string,
) (OperatorActionRecord, error) {
	var row operatorActionRow
	err := tx.db.
		Where("c_space_id = ? AND c_action_id = ?", spaceID, actionID).
		Take(&row).Error
	if err != nil {
		return OperatorActionRecord{}, err
	}
	return operatorActionRecord(row), nil
}

func (s *Store) ListRunningOperatorActions(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
) ([]OperatorActionRecord, error) {
	var rows []operatorActionRow
	if err := s.db.WithContext(ctx).
		Where("c_space_id = ? AND c_logical_account_id = ? AND c_status = ?",
			spaceID, logicalAccountID, ActionStatusRunning).
		Order("c_created_at, c_action_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]OperatorActionRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, operatorActionRecord(row))
	}
	return records, nil
}

// RunningOperatorActionsOfType 在事务里列出组合账户某类运行中的动作。
func (tx *Tx) RunningOperatorActionsOfType(spaceID, logicalAccountID, actionType string) ([]OperatorActionRecord, error) {
	var rows []operatorActionRow
	if err := tx.db.
		Where("c_space_id = ? AND c_logical_account_id = ? AND c_action_type = ? AND c_status = ?",
			spaceID, logicalAccountID, actionType, ActionStatusRunning).
		Order("c_created_at, c_action_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]OperatorActionRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, operatorActionRecord(row))
	}
	return records, nil
}

func (s *Store) ListAllRunningOperatorActions(
	ctx context.Context,
) ([]OperatorActionRecord, error) {
	var rows []operatorActionRow
	if err := s.db.WithContext(ctx).
		Where("c_status = ?", ActionStatusRunning).
		Order("c_space_id, c_created_at, c_action_id").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]OperatorActionRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, operatorActionRecord(row))
	}
	return records, nil
}

func (tx *Tx) UpdateOperatorAction(
	record OperatorActionRecord,
) error {
	if err := record.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	var resultJSON any
	if record.ResultJSON != nil {
		value, err := canonicalJSON(*record.ResultJSON, "operator result")
		if err != nil {
			return err
		}
		resultJSON = value
	}
	updatedAt := record.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	result := tx.db.Exec(execUpdateOperatorActionResult,
		record.Status, resultJSON, record.LastError, updatedAt.UTC().UnixMilli(),
		record.SpaceID, record.ActionID,
	)
	return requireUpdated(result.Error, result.RowsAffected, "operator action")
}

func operatorActionRecord(row operatorActionRow) OperatorActionRecord {
	return OperatorActionRecord{
		SpaceID: row.SpaceID, ActionID: row.ActionID,
		LogicalAccountID: row.LogicalAccountID,
		ActionType:       row.ActionType, Source: row.Source, Reason: row.Reason,
		RequestJSON: row.RequestJSON, Status: row.Status,
		ResultJSON: row.ResultJSON, LastError: row.LastError,
		CreatedAt: unixMilliTime(row.CreatedAt),
		UpdatedAt: unixMilliTime(row.UpdatedAt),
	}
}

func sameOperatorRequest(left OperatorActionRecord, right OperatorActionRecord) bool {
	return left.SpaceID == right.SpaceID &&
		left.ActionID == right.ActionID &&
		left.LogicalAccountID == right.LogicalAccountID &&
		left.ActionType == right.ActionType &&
		left.Source == right.Source &&
		left.Reason == right.Reason &&
		left.RequestJSON == right.RequestJSON
}

func canonicalJSON(raw string, label string) (string, error) {
	if !json.Valid([]byte(raw)) {
		return "", fmt.Errorf("%w: invalid %s JSON", ErrInvalidRecord, label)
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return "", fmt.Errorf("%w: decode %s JSON: %v", ErrInvalidRecord, label, err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("%w: encode %s JSON: %v", ErrInvalidRecord, label, err)
	}
	return string(data), nil
}

// OperatorActionQuery 是人工操作记录的查询条件。
type OperatorActionQuery struct {
	LogicalAccountID string
	ActionType       string
	Source           string
	StartTime        int64
	EndTime          int64
	Offset           int
	Limit            int
}

// ListOperatorActions 按创建时间倒序列出组合的人工操作记录（人工单、撤单、清仓、减仓、下架清仓）。
// 给管理台用，经只读视图调用；交易执行路径内部的查询见 LastMarginReduceAction。
func (s *Store) ListOperatorActions(ctx context.Context, spaceID string, query OperatorActionQuery) ([]OperatorActionRecord, int64, error) {
	return listOperatorActions(s.db.WithContext(ctx), spaceID, query)
}

func listOperatorActions(db *gorm.DB, spaceID string, query OperatorActionQuery) ([]OperatorActionRecord, int64, error) {
	db = db.Table("t_operator_actions").
		Where("c_space_id = ? AND c_logical_account_id = ?", spaceID, query.LogicalAccountID)
	if query.ActionType != "" {
		db = db.Where("c_action_type = ?", query.ActionType)
	}
	if query.Source != "" {
		db = db.Where("c_source = ?", query.Source)
	}
	if query.StartTime > 0 {
		db = db.Where("c_created_at >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		db = db.Where("c_created_at <= ?", query.EndTime)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []operatorActionRow
	if err := db.Order("c_created_at DESC, c_action_id DESC").Offset(query.Offset).Limit(query.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	records := make([]OperatorActionRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, operatorActionRecord(row))
	}
	return records, total, nil
}

// LastMarginReduceAction 返回组合最近一次保证金率风控发起的减仓动作，没有则为 nil。
// 按显式列 c_source = 'MARGIN' 与毫秒时间戳直接查询，不再依赖动作号前缀扫描。
func (s *Store) LastMarginReduceAction(ctx context.Context, spaceID, logicalAccountID string) (*OperatorActionRecord, error) {
	return lastMarginReduceAction(s.db.WithContext(ctx), spaceID, logicalAccountID)
}

// LastMarginReduceAction 返回事务内组合最近一次保证金率风控发起的减仓动作，没有则为 nil。
func (tx *Tx) LastMarginReduceAction(spaceID, logicalAccountID string) (*OperatorActionRecord, error) {
	return lastMarginReduceAction(tx.db, spaceID, logicalAccountID)
}

func lastMarginReduceAction(db *gorm.DB, spaceID, logicalAccountID string) (*OperatorActionRecord, error) {
	var rows []operatorActionRow
	if err := db.Raw(queryLastMarginReduceAction, spaceID, logicalAccountID, ActionReduce, ActionSourceMargin).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	record := operatorActionRecord(rows[0])
	return &record, nil
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	execInsertOperatorAction = `INSERT INTO t_operator_actions (
			c_space_id, c_action_id, c_logical_account_id, c_action_type, c_source,
			c_reason, c_request_json, c_status, c_result_json, c_last_error,
			c_created_at, c_updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_action_id) DO NOTHING`
	execUpdateOperatorActionResult = `UPDATE t_operator_actions
		SET c_status = ?, c_result_json = ?, c_last_error = ?, c_updated_at = ?
		WHERE c_space_id = ? AND c_action_id = ?`
	queryLastMarginReduceAction = `SELECT c_space_id, c_action_id, c_logical_account_id, c_action_type, c_source,
			c_reason, c_request_json, c_status, c_result_json, c_last_error,
			c_created_at, c_updated_at
		FROM t_operator_actions
		WHERE c_space_id = ? AND c_logical_account_id = ? AND c_action_type = ? AND c_source = ?
		ORDER BY c_created_at DESC, c_action_id DESC
		LIMIT 1`
)
