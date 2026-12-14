package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 现金流来源枚举（与 modules/trade/schema/cashflow.sql CHECK 约束一一对应）。
const (
	CashflowSourceMemberJoin       = "MEMBER_JOIN"
	CashflowSourceMemberLeave      = "MEMBER_LEAVE"
	CashflowSourceMemberEnable     = "MEMBER_ENABLE"
	CashflowSourceMemberDisable    = "MEMBER_DISABLE"
	CashflowSourceSettingsAdjust   = "SETTINGS_ADJUST"
	CashflowSourceManual           = "MANUAL"
	CashflowSourceExchangeDeposit  = "EXCHANGE_DEPOSIT"
	CashflowSourceExchangeWithdraw = "EXCHANGE_WITHDRAW"
	CashflowSourceExchangeTransfer = "EXCHANGE_TRANSFER"
	CashflowSourceJumpSuspect      = "JUMP_SUSPECT"
)

// 现金流估值来源枚举。
const (
	ValuationSettlementParity = "SETTLEMENT_PARITY"
	ValuationSnapshot         = "SNAPSHOT"
	ValuationExchangeKline    = "EXCHANGE_KLINE"
	ValuationCurrentFallback  = "CURRENT_FALLBACK"
	ValuationManualInput      = "MANUAL_INPUT"
)

// 现金流状态枚举。
const (
	CashflowStatusConfirmed     = "CONFIRMED"
	CashflowStatusPendingReview = "PENDING_REVIEW"
	CashflowStatusIgnored       = "IGNORED"
)

// CashflowRecord 是 t_cashflows 的存储模型；时间字段 OccurredAt 为 Unix 毫秒。
type CashflowRecord struct {
	SpaceID          string
	CashflowID       string
	LogicalAccountID string
	TradingAccountID string
	Source           string
	Asset            string
	Amount           string
	Value            string
	ValuationSource  string
	ExchangeRefID    string
	OccurredAt       int64
	Status           string
	Note             string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CashflowListQuery 定义现金流列表查询条件。
type CashflowListQuery struct {
	SpaceID           string
	LogicalAccountIDs []string
	Status            string
	FromMS            int64
	ToMS              int64
	OrderDesc         bool
	Limit             int
}

type cashflowRow struct {
	SpaceID          string `gorm:"column:c_space_id"`
	CashflowID       string `gorm:"column:c_cashflow_id"`
	LogicalAccountID string `gorm:"column:c_logical_account_id"`
	TradingAccountID string `gorm:"column:c_trading_account_id"`
	Source           string `gorm:"column:c_source"`
	Asset            string `gorm:"column:c_asset"`
	Amount           string `gorm:"column:c_amount"`
	Value            string `gorm:"column:c_value"`
	ValuationSource  string `gorm:"column:c_valuation_source"`
	ExchangeRefID    string `gorm:"column:c_exchange_ref_id"`
	OccurredAt       int64  `gorm:"column:c_occurred_at"`
	Status           string `gorm:"column:c_status"`
	Note             string `gorm:"column:c_note"`
	CreatedAt        int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt        int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (cashflowRow) TableName() string {
	return "t_cashflows"
}

func cashflowRecord(row cashflowRow) CashflowRecord {
	return CashflowRecord{
		SpaceID:          row.SpaceID,
		CashflowID:       row.CashflowID,
		LogicalAccountID: row.LogicalAccountID,
		TradingAccountID: row.TradingAccountID,
		Source:           row.Source,
		Asset:            row.Asset,
		Amount:           row.Amount,
		Value:            row.Value,
		ValuationSource:  row.ValuationSource,
		ExchangeRefID:    row.ExchangeRefID,
		OccurredAt:       row.OccurredAt,
		Status:           row.Status,
		Note:             row.Note,
		CreatedAt:        unixMilliTime(row.CreatedAt),
		UpdatedAt:        unixMilliTime(row.UpdatedAt),
	}
}

func ValidCashflowSource(source string) bool {
	switch source {
	case CashflowSourceMemberJoin,
		CashflowSourceMemberLeave,
		CashflowSourceMemberEnable,
		CashflowSourceMemberDisable,
		CashflowSourceSettingsAdjust,
		CashflowSourceManual,
		CashflowSourceExchangeDeposit,
		CashflowSourceExchangeWithdraw,
		CashflowSourceExchangeTransfer,
		CashflowSourceJumpSuspect:
		return true
	default:
		return false
	}
}

func ValidCashflowValuationSource(source string) bool {
	switch source {
	case ValuationSettlementParity,
		ValuationSnapshot,
		ValuationExchangeKline,
		ValuationCurrentFallback,
		ValuationManualInput:
		return true
	default:
		return false
	}
}

func ValidCashflowStatus(status string) bool {
	switch status {
	case CashflowStatusConfirmed,
		CashflowStatusPendingReview,
		CashflowStatusIgnored:
		return true
	default:
		return false
	}
}

// CanTransitionCashflowStatus 判断现金流状态流转是否合法：
// 保持原状态、待核对→确认/忽略、已确认↔已忽略允许，其余拒绝。已忽略可以改回已确认：误点忽略后要能恢复，否则净值从那一点起口径重置。
func CanTransitionCashflowStatus(from, to string) bool {
	if !ValidCashflowStatus(from) || !ValidCashflowStatus(to) {
		return false
	}
	if from == to {
		return true
	}
	switch from {
	case CashflowStatusPendingReview:
		return to == CashflowStatusConfirmed || to == CashflowStatusIgnored
	case CashflowStatusConfirmed:
		return to == CashflowStatusIgnored
	case CashflowStatusIgnored:
		return to == CashflowStatusConfirmed
	default:
		return false
	}
}

func (tx *Tx) InsertCashflow(record CashflowRecord) error {
	spaceID := strings.TrimSpace(record.SpaceID)
	cashflowID := strings.TrimSpace(record.CashflowID)
	logicalAccountID := strings.TrimSpace(record.LogicalAccountID)
	if spaceID == "" || cashflowID == "" || logicalAccountID == "" || record.OccurredAt <= 0 {
		return fmt.Errorf("%w: incomplete cashflow record", ErrInvalidRecord)
	}
	asset := strings.ToUpper(strings.TrimSpace(record.Asset))
	if asset == "" {
		return fmt.Errorf("%w: cashflow asset is required", ErrInvalidRecord)
	}
	if !ValidCashflowSource(record.Source) {
		return fmt.Errorf("%w: invalid cashflow source %q", ErrInvalidRecord, record.Source)
	}
	if !ValidCashflowValuationSource(record.ValuationSource) {
		return fmt.Errorf("%w: invalid cashflow valuation source %q", ErrInvalidRecord, record.ValuationSource)
	}
	status := record.Status
	if status == "" {
		status = CashflowStatusConfirmed
	}
	if !ValidCashflowStatus(status) {
		return fmt.Errorf("%w: invalid cashflow status %q", ErrInvalidRecord, status)
	}
	amount, err := canonicalDecimal(record.Amount, "cashflow amount", decimalSigned)
	if err != nil {
		return err
	}
	value, err := canonicalDecimal(record.Value, "cashflow value", decimalSigned)
	if err != nil {
		return err
	}
	return writeError(tx.db.Exec(
		execInsertCashflow,
		spaceID,
		cashflowID,
		logicalAccountID,
		strings.TrimSpace(record.TradingAccountID),
		record.Source,
		asset,
		amount,
		value,
		record.ValuationSource,
		strings.TrimSpace(record.ExchangeRefID),
		record.OccurredAt,
		status,
		strings.TrimSpace(record.Note),
	).Error)
}

func (s *Store) GetCashflow(ctx context.Context, spaceID, cashflowID string) (CashflowRecord, error) {
	return getCashflow(s.db.WithContext(ctx), spaceID, cashflowID)
}

func (tx *Tx) GetCashflow(spaceID, cashflowID string) (CashflowRecord, error) {
	return getCashflow(tx.db, spaceID, cashflowID)
}

func getCashflow(db *gorm.DB, spaceID, cashflowID string) (CashflowRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	cashflowID = strings.TrimSpace(cashflowID)
	var row cashflowRow
	if err := db.Where("c_space_id = ? AND c_cashflow_id = ?", spaceID, cashflowID).Take(&row).Error; err != nil {
		return CashflowRecord{}, err
	}
	return cashflowRecord(row), nil
}

// UpdateCashflow 修改现金流的状态与备注；status 或 note 为 nil 时保留原值。
func (tx *Tx) UpdateCashflow(spaceID, cashflowID string, status *string, note *string) (CashflowRecord, error) {
	spaceID = strings.TrimSpace(spaceID)
	cashflowID = strings.TrimSpace(cashflowID)
	current, err := tx.GetCashflow(spaceID, cashflowID)
	if err != nil {
		return CashflowRecord{}, err
	}
	nextStatus := current.Status
	if status != nil {
		nextStatus = strings.TrimSpace(*status)
		if !CanTransitionCashflowStatus(current.Status, nextStatus) {
			return CashflowRecord{}, fmt.Errorf("%w: invalid cashflow status transition %s -> %s", ErrInvalidRecord, current.Status, nextStatus)
		}
	}
	nextNote := current.Note
	if note != nil {
		nextNote = strings.TrimSpace(*note)
	}
	res := tx.db.Exec(execUpdateCashflow, nextStatus, nextNote, spaceID, cashflowID)
	if res.Error != nil {
		return CashflowRecord{}, writeError(res.Error)
	}
	if res.RowsAffected == 0 {
		return CashflowRecord{}, gorm.ErrRecordNotFound
	}
	return tx.GetCashflow(spaceID, cashflowID)
}

// ListConfirmedCashflows 按发生时间升序返回指定组合集合内的全部已确认现金流，供净值递推使用。
func (s *Store) ListConfirmedCashflows(ctx context.Context, spaceID string, logicalAccountIDs []string) ([]CashflowRecord, error) {
	return s.ListCashflows(ctx, CashflowListQuery{
		SpaceID:           spaceID,
		LogicalAccountIDs: logicalAccountIDs,
		Status:            CashflowStatusConfirmed,
	})
}

// ListCashflows 查询指定组合集合内的现金流。LogicalAccountIDs 为空时直接返回空切片。
func (s *Store) ListCashflows(ctx context.Context, query CashflowListQuery) ([]CashflowRecord, error) {
	status := strings.TrimSpace(query.Status)
	if status != "" && !ValidCashflowStatus(status) {
		return nil, fmt.Errorf("%w: invalid cashflow status %q", ErrInvalidRecord, status)
	}
	spaceID := strings.TrimSpace(query.SpaceID)
	if spaceID == "" || len(query.LogicalAccountIDs) == 0 {
		return nil, nil
	}
	ids := dedupeNonEmptyStrings(query.LogicalAccountIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	orderClause := "c_occurred_at ASC, c_cashflow_id ASC"
	if query.OrderDesc {
		orderClause = "c_occurred_at DESC, c_cashflow_id DESC"
	}

	chunks := chunkStrings(ids, inClauseChunkSize)
	var out []CashflowRecord
	for _, chunk := range chunks {
		db := s.db.WithContext(ctx).Table("t_cashflows").
			Where("c_space_id = ? AND c_logical_account_id IN ?", spaceID, chunk)
		if status != "" {
			db = db.Where("c_status = ?", status)
		}
		if query.FromMS > 0 {
			db = db.Where("c_occurred_at >= ?", query.FromMS)
		}
		if query.ToMS > 0 {
			db = db.Where("c_occurred_at <= ?", query.ToMS)
		}
		db = db.Order(orderClause)
		if query.Limit > 0 {
			db = db.Limit(query.Limit)
		}
		var rows []cashflowRow
		if err := db.Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out = append(out, cashflowRecord(row))
		}
	}
	if len(chunks) > 1 {
		slices.SortFunc(out, func(a, b CashflowRecord) int {
			c := cmp.Compare(a.OccurredAt, b.OccurredAt)
			if c == 0 {
				c = cmp.Compare(a.CashflowID, b.CashflowID)
			}
			if query.OrderDesc {
				return -c
			}
			return c
		})
		if query.Limit > 0 && len(out) > query.Limit {
			out = out[:query.Limit]
		}
	}
	return out, nil
}

// CountPendingCashflowsByLogicalAccounts 统计各组合当前处于 PENDING_REVIEW 状态的现金流条数。
func (s *Store) CountPendingCashflowsByLogicalAccounts(ctx context.Context, spaceID string, logicalAccountIDs []string) (map[string]int64, error) {
	result := make(map[string]int64)
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" || len(logicalAccountIDs) == 0 {
		return result, nil
	}
	ids := dedupeNonEmptyStrings(logicalAccountIDs)
	for _, chunk := range chunkStrings(ids, inClauseChunkSize) {
		var rows []struct {
			LogicalAccountID string `gorm:"column:c_logical_account_id"`
			Count            int64  `gorm:"column:cnt"`
		}
		err := s.db.WithContext(ctx).Table("t_cashflows").
			Select("c_logical_account_id, COUNT(*) AS cnt").
			Where("c_space_id = ? AND c_logical_account_id IN ? AND c_status = ?", spaceID, chunk, CashflowStatusPendingReview).
			Group("c_logical_account_id").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.LogicalAccountID] = row.Count
		}
	}
	return result, nil
}

const (
	inClauseChunkSize = 500

	execInsertCashflow = `INSERT INTO t_cashflows (
		c_space_id, c_cashflow_id, c_logical_account_id, c_trading_account_id,
		c_source, c_asset, c_amount, c_value, c_valuation_source,
		c_exchange_ref_id, c_occurred_at, c_status, c_note
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	execUpdateCashflow = `UPDATE t_cashflows
		SET c_status = ?, c_note = ?, c_mtime = ` + sqlUnixMilliNow + `
		WHERE c_space_id = ? AND c_cashflow_id = ?`
)

func dedupeNonEmptyStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func chunkStrings(items []string, size int) [][]string {
	if len(items) == 0 || size <= 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}
