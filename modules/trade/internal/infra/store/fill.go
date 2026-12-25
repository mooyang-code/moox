package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-go/log"
)

type FillRecord struct {
	SpaceID          string
	FillID           string
	ExchangeTradeID  string
	OrderID          string
	ExchangeOrderID  string
	TradingAccountID string
	Exchange         string
	MarketType       string
	ExchangeSymbol   string
	InstrumentID     string
	Side             string
	PositionSide     string
	Price            string
	Quantity         string
	Fee              string
	FeeAsset         string
	SettlementAsset  string
	RealizedPnL      string
	Role             string
	TradedAt         int64
	// LogicalAccountID 是成交所属订单的组合账户，写入时一律取自订单，调用方不用填。
	LogicalAccountID string
	CreatedAt        time.Time
}

func (tx *Tx) InsertFill(record FillRecord) (bool, error) {
	if record.SpaceID == "" || record.FillID == "" || record.ExchangeTradeID == "" ||
		record.OrderID == "" || record.Price == "" || record.Quantity == "" {
		return false, fmt.Errorf("%w: incomplete Fill", ErrInvalidRecord)
	}
	var orderIdentity struct {
		TradingAccountID string  `gorm:"column:c_trading_account_id"`
		ExchangeOrderID  string  `gorm:"column:c_exchange_order_id"`
		Exchange         string  `gorm:"column:c_exchange"`
		MarketType       string  `gorm:"column:c_market_type"`
		InstrumentID     string  `gorm:"column:c_instrument_id"`
		ExchangeSymbol   string  `gorm:"column:c_exchange_symbol"`
		Side             string  `gorm:"column:c_side"`
		PositionSide     string  `gorm:"column:c_position_side"`
		LogicalAccountID *string `gorm:"column:c_logical_account_id"`
		OwnerType        string  `gorm:"column:c_owner_type"`
	}
	result := tx.db.Raw(queryOrderIdentity, record.SpaceID, record.OrderID).Scan(&orderIdentity)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, fmt.Errorf("%w: Fill order identity", ErrInvalidRecord)
	}
	for _, values := range []struct {
		actual   *string
		expected string
		label    string
	}{
		{&record.TradingAccountID, orderIdentity.TradingAccountID, "Fill Exchange account"},
		{&record.Exchange, orderIdentity.Exchange, "Fill Exchange"},
		{&record.MarketType, orderIdentity.MarketType, "Fill market type"},
		{&record.InstrumentID, orderIdentity.InstrumentID, "Fill instrument ID"},
		{&record.ExchangeSymbol, orderIdentity.ExchangeSymbol, "Fill symbol"},
	} {
		if err := validateOrDeriveIdentity(values.actual, values.expected, values.label); err != nil {
			return false, err
		}
	}
	duplicate, err := tx.fillIdentityExists(record)
	if err != nil {
		return false, err
	}
	for _, values := range []struct {
		actual   *string
		expected string
		label    string
	}{
		{&record.Side, orderIdentity.Side, "Fill side"},
		{&record.PositionSide, orderIdentity.PositionSide, "Fill position side"},
	} {
		if err := validateOrDeriveIdentity(values.actual, values.expected, values.label); err != nil {
			if duplicate {
				return false, fmt.Errorf("%w: conflicting immutable %s", ErrConflict, values.label)
			}
			return false, err
		}
	}
	if record.ExchangeOrderID == "" {
		record.ExchangeOrderID = orderIdentity.ExchangeOrderID
	} else if orderIdentity.ExchangeOrderID != "" &&
		record.ExchangeOrderID != orderIdentity.ExchangeOrderID {
		return false, fmt.Errorf("%w: Fill Exchange order", ErrInvalidRecord)
	}
	record.LogicalAccountID = valueOrEmpty(orderIdentity.LogicalAccountID)
	if err := canonicalizeFill(&record); err != nil {
		return false, err
	}
	if duplicate {
		return tx.resolveDuplicateFill(record, ErrConflict)
	}
	result = tx.db.Exec(
		execInsertOrderFill,
		record.SpaceID, record.FillID, record.ExchangeTradeID, record.OrderID,
		record.ExchangeOrderID, record.TradingAccountID, record.Exchange,
		record.MarketType, record.InstrumentID, record.ExchangeSymbol, record.Side, record.PositionSide,
		record.Price, record.Quantity, record.Fee, record.FeeAsset,
		record.SettlementAsset, record.RealizedPnL, record.Role,
		record.TradedAt, nullableString(record.LogicalAccountID),
	)
	if result.Error != nil {
		conflict := writeError(result.Error)
		if errors.Is(conflict, ErrConflict) {
			return tx.resolveDuplicateFill(record, conflict)
		}
		return false, conflict
	}
	if err := tx.applyPaperFill(record); err != nil {
		return false, err
	}
	if err := tx.applyInstrumentSummary(record, orderIdentity.OwnerType); err != nil {
		return false, err
	}
	return true, nil
}

func (tx *Tx) fillIdentityExists(record FillRecord) (bool, error) {
	var count int64
	err := tx.db.Raw(queryCountOrderFills, record.SpaceID, record.TradingAccountID, record.MarketType, record.ExchangeSymbol, record.ExchangeTradeID).
		Scan(&count).Error
	return count != 0, err
}

type fillRow struct {
	SpaceID          string  `gorm:"column:c_space_id"`
	FillID           string  `gorm:"column:c_fill_id"`
	ExchangeTradeID  string  `gorm:"column:c_exchange_trade_id"`
	OrderID          string  `gorm:"column:c_order_id"`
	ExchangeOrderID  string  `gorm:"column:c_exchange_order_id"`
	TradingAccountID string  `gorm:"column:c_trading_account_id"`
	Exchange         string  `gorm:"column:c_exchange"`
	MarketType       string  `gorm:"column:c_market_type"`
	InstrumentID     string  `gorm:"column:c_instrument_id"`
	ExchangeSymbol   string  `gorm:"column:c_exchange_symbol"`
	Side             string  `gorm:"column:c_side"`
	PositionSide     string  `gorm:"column:c_position_side"`
	Price            string  `gorm:"column:c_price"`
	Quantity         string  `gorm:"column:c_quantity"`
	Fee              string  `gorm:"column:c_fee"`
	FeeAsset         string  `gorm:"column:c_fee_asset"`
	SettlementAsset  string  `gorm:"column:c_settlement_asset"`
	RealizedPnL      string  `gorm:"column:c_realized_pnl"`
	Role             string  `gorm:"column:c_role"`
	TradedAt         int64   `gorm:"column:c_traded_at"`
	LogicalAccountID *string `gorm:"column:c_logical_account_id"`
	CreatedAt        int64   `gorm:"column:c_ctime;autoCreateTime:milli"`
}

type FillQuery struct {
	TradingAccountID string
	LogicalAccountID string
	OrderID          string
	InstrumentID     string
	// Market 与 ExchangeSymbol 一起过滤；只给 ExchangeSymbol 不给 Market 会把同名的现货和合约混在一起。
	Market         string
	ExchangeSymbol string
	StartTime      int64
	EndTime        int64
	Offset         int
	Limit          int
}

func (s *Store) ListFills(ctx context.Context, spaceID string, query FillQuery) ([]FillRecord, int64, error) {
	if query.ExchangeSymbol != "" && query.Market == "" {
		return nil, 0, fmt.Errorf("%w: 按交易所代码查询必须同时给市场", ErrInvalidRecord)
	}
	db := s.db.WithContext(ctx).Table("t_order_fills").Where("c_space_id = ?", spaceID)
	if query.TradingAccountID != "" {
		db = db.Where("c_trading_account_id = ?", query.TradingAccountID)
	}
	// 成交上记着所属订单的组合账户，已移出的成员的历史成交也算在组合账户下。
	if query.LogicalAccountID != "" {
		db = db.Where("c_logical_account_id = ?", query.LogicalAccountID)
	}
	if query.OrderID != "" {
		db = db.Where("c_order_id = ?", query.OrderID)
	}
	if query.InstrumentID != "" {
		db = db.Where("c_instrument_id = ?", query.InstrumentID)
	}
	if query.Market != "" {
		db = db.Where("c_market_type = ?", query.Market)
	}
	if query.ExchangeSymbol != "" {
		db = db.Where("c_exchange_symbol = ?", query.ExchangeSymbol)
	}
	if query.StartTime > 0 {
		db = db.Where("c_traded_at >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		db = db.Where("c_traded_at <= ?", query.EndTime)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []fillRow
	if err := db.Order("c_traded_at DESC, c_fill_id DESC").
		Offset(query.Offset).Limit(query.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return fillRecordsFromRows(rows), total, nil
}

// ListFillsOfInstruments 返回一个组合在给定标的上的全部成交明细，按时间升序；超过 limit 时只留最新的并返回 true。
func (s *Store) ListFillsOfInstruments(ctx context.Context, spaceID, logicalAccountID string, instrumentIDs []string, limit int) ([]FillRecord, bool, error) {
	if len(instrumentIDs) == 0 {
		return nil, false, nil
	}
	var rows []fillRow
	if err := s.db.WithContext(ctx).Table("t_order_fills").
		Where("c_space_id = ? AND c_logical_account_id = ? AND c_instrument_id IN ?", spaceID, logicalAccountID, instrumentIDs).
		Order("c_traded_at DESC, c_fill_id DESC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return nil, false, err
	}
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	slices.Reverse(rows)
	return fillRecordsFromRows(rows), truncated, nil
}

// ListFillsByLogicalAccounts 按组合列表、基础标的（可选）与时间窗批量读取最新 limit 笔成交明细
// （触发上限时保留最新成交而非最旧成交，返回切片按成交时间升序排列便于主图叠加）。
func (s *Store) ListFillsByLogicalAccounts(
	ctx context.Context,
	spaceID string,
	logicalAccountIDs []string,
	asset string,
	startMS, endMS int64,
	limit int,
) ([]FillRecord, bool, error) {
	if len(logicalAccountIDs) == 0 {
		return nil, false, nil
	}
	ids := dedupeNonEmptyStrings(logicalAccountIDs)
	if len(ids) == 0 {
		return nil, false, nil
	}
	if limit <= 0 {
		limit = 2000
	}
	upperAsset := strings.ToUpper(strings.TrimSpace(asset))
	var escapedPrefix string
	if upperAsset != "" {
		escapedPrefix = escapeLike(upperAsset) + "-%"
	}
	// 每分片按倒序多取 1 条：超限时截留最新的 limit 条，再合并排序并最终转为升序返回。
	fetchLimit := limit + 1
	var all []fillRow
	truncated := false
	for _, chunk := range chunkStrings(ids, inClauseChunkSize) {
		db := s.db.WithContext(ctx).Table("t_order_fills").
			Where("c_space_id = ? AND c_logical_account_id IN ?", spaceID, chunk)
		if upperAsset != "" {
			db = db.Where("(UPPER(c_instrument_id) = ? OR UPPER(c_instrument_id) LIKE ? ESCAPE '\\')", upperAsset, escapedPrefix)
		}
		if startMS > 0 {
			db = db.Where("c_traded_at >= ?", startMS)
		}
		if endMS > 0 {
			db = db.Where("c_traded_at <= ?", endMS)
		}
		var rows []fillRow
		if err := db.Order("c_traded_at DESC, c_fill_id DESC").Limit(fetchLimit).Find(&rows).Error; err != nil {
			return nil, false, err
		}
		if len(rows) > limit {
			truncated = true
			rows = rows[:limit]
		}
		all = append(all, rows...)
	}
	if len(ids) > inClauseChunkSize {
		slices.SortFunc(all, func(a, b fillRow) int {
			if a.TradedAt != b.TradedAt {
				if a.TradedAt > b.TradedAt {
					return -1
				}
				return 1
			}
			return strings.Compare(b.FillID, a.FillID)
		})
	}
	if len(all) > limit {
		truncated = true
		all = all[:limit]
	}
	// 转为按成交时间升序排列，供 K 线主图从左到右叠加买卖打点。
	slices.Reverse(all)
	return fillRecordsFromRows(all), truncated, nil
}

func fillRecordsFromRows(rows []fillRow) []FillRecord {
	records := make([]FillRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, FillRecord{
			SpaceID: row.SpaceID, FillID: row.FillID,
			ExchangeTradeID: row.ExchangeTradeID, OrderID: row.OrderID,
			ExchangeOrderID:  row.ExchangeOrderID,
			TradingAccountID: row.TradingAccountID, Exchange: row.Exchange,
			MarketType: row.MarketType, InstrumentID: row.InstrumentID, ExchangeSymbol: row.ExchangeSymbol, Side: row.Side,
			PositionSide: row.PositionSide, Price: row.Price, Quantity: row.Quantity,
			Fee: row.Fee, FeeAsset: row.FeeAsset,
			SettlementAsset: row.SettlementAsset, RealizedPnL: row.RealizedPnL,
			Role: row.Role, TradedAt: row.TradedAt,
			LogicalAccountID: valueOrEmpty(row.LogicalAccountID), CreatedAt: unixMilliTime(row.CreatedAt),
		})
	}
	return records
}

func (tx *Tx) resolveDuplicateFill(
	record FillRecord,
	conflict error,
) (bool, error) {
	var existing fillRow
	result := tx.db.Raw(queryFillByTradeID, record.SpaceID, record.TradingAccountID, record.MarketType, record.ExchangeSymbol, record.ExchangeTradeID).
		Scan(&existing)
	if result.Error != nil {
		return false, result.Error
	}
	want := fillRowFromRecord(record)
	canonicalReplay := strings.HasPrefix(record.FillID, record.TradingAccountID+":") &&
		strings.HasPrefix(existing.FillID, existing.TradingAccountID+":")
	if result.RowsAffected != 1 || (!canonicalReplay && existing.FillID != want.FillID) ||
		existing.SpaceID != want.SpaceID || existing.ExchangeTradeID != want.ExchangeTradeID ||
		existing.TradingAccountID != want.TradingAccountID || existing.Exchange != want.Exchange ||
		existing.MarketType != want.MarketType || existing.ExchangeSymbol != want.ExchangeSymbol ||
		existing.Side != want.Side || existing.PositionSide != want.PositionSide ||
		!sameDecimalText(existing.Price, want.Price) || !sameDecimalText(existing.Quantity, want.Quantity) {
		return false, fmt.Errorf("%w: conflicting immutable Fill replay", conflict)
	}
	if existing.OrderID != want.OrderID || existing.ExchangeOrderID != want.ExchangeOrderID {
		return false, fmt.Errorf("%w: conflicting immutable Fill order replay", conflict)
	}
	// 私有流和 REST 的手续费、手续费资产、成交角色、时间等字段可能不同（例如无手续费时私有流不带资产）。
	// 订单、方向、数量、价格一致就是同一笔成交，其余字段不一致只记日志，按重复处理。
	if existing.Fee != want.Fee || existing.FeeAsset != want.FeeAsset ||
		existing.SettlementAsset != want.SettlementAsset || existing.RealizedPnL != want.RealizedPnL ||
		existing.Role != want.Role || existing.TradedAt != want.TradedAt {
		log.Warnf("成交 %s 重放字段不一致，按重复处理：已有 fee=%s %s role=%s at=%d，新 fee=%s %s role=%s at=%d",
			record.ExchangeTradeID, existing.Fee, existing.FeeAsset, existing.Role, existing.TradedAt,
			want.Fee, want.FeeAsset, want.Role, want.TradedAt)
	}
	// A trade identity can only replay the same immutable facts and order.
	return false, nil
}

func fillRowFromRecord(record FillRecord) fillRow {
	return fillRow{
		SpaceID: record.SpaceID, FillID: record.FillID,
		ExchangeTradeID: record.ExchangeTradeID, OrderID: record.OrderID,
		ExchangeOrderID:  record.ExchangeOrderID,
		TradingAccountID: record.TradingAccountID, Exchange: record.Exchange,
		MarketType: record.MarketType, InstrumentID: record.InstrumentID, ExchangeSymbol: record.ExchangeSymbol, Side: record.Side,
		PositionSide: record.PositionSide, Price: record.Price,
		Quantity: record.Quantity, Fee: record.Fee, FeeAsset: record.FeeAsset,
		SettlementAsset: record.SettlementAsset, RealizedPnL: record.RealizedPnL,
		Role: record.Role, TradedAt: record.TradedAt,
	}
}

func canonicalizeFill(record *FillRecord) error {
	var err error
	record.Price, err = canonicalDecimal(record.Price, "Fill price", decimalPositive)
	if err != nil {
		return err
	}
	record.Quantity, err = canonicalDecimal(record.Quantity, "Fill quantity", decimalPositive)
	if err != nil {
		return err
	}
	record.Fee, err = canonicalDefaultZero(record.Fee, "Fill fee", decimalSigned)
	if err != nil {
		return err
	}
	record.RealizedPnL, err = canonicalDefaultZero(
		record.RealizedPnL,
		"Fill realized PnL",
		decimalSigned,
	)
	return err
}

// TargetFillNotionalSince 返回执行账户 since 之后目标子单的成交额（价格 × 数量），清仓和人工单不算。
func (s *Store) TargetFillNotionalSince(ctx context.Context, spaceID, tradingAccountID string, since int64) (float64, error) {
	var total struct {
		Notional float64 `gorm:"column:notional"`
	}
	err := s.db.WithContext(ctx).Raw(queryTargetFillNotionalSince, spaceID, tradingAccountID, since).Scan(&total).Error
	return total.Notional, err
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	execInsertOrderFill = `INSERT INTO t_order_fills (
			c_space_id, c_fill_id, c_exchange_trade_id, c_order_id,
			c_exchange_order_id, c_trading_account_id, c_exchange, c_market_type,
			c_instrument_id, c_exchange_symbol, c_side, c_position_side, c_price, c_quantity, c_fee,
			c_fee_asset, c_settlement_asset, c_realized_pnl, c_role, c_traded_at, c_logical_account_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	queryTargetFillNotionalSince = `SELECT COALESCE(SUM(CAST(f.c_price AS REAL) * CAST(f.c_quantity AS REAL)), 0) AS notional
		FROM t_order_fills AS f
		JOIN t_trade_orders AS o ON o.c_space_id = f.c_space_id AND o.c_order_id = f.c_order_id
		WHERE f.c_space_id = ? AND f.c_trading_account_id = ? AND f.c_traded_at > ?
			AND o.c_owner_type = 'TARGET'`
	queryCountOrderFills = `SELECT COUNT(*) FROM t_order_fills
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?
			AND c_exchange_trade_id = ?`
	queryFillByTradeID = `SELECT c_space_id, c_fill_id, c_exchange_trade_id, c_order_id,
			c_exchange_order_id, c_trading_account_id, c_exchange, c_market_type,
			c_instrument_id, c_exchange_symbol, c_side, c_position_side, c_price, c_quantity, c_fee,
			c_fee_asset, c_settlement_asset, c_realized_pnl, c_role, c_traded_at
		FROM t_order_fills
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?
			AND c_exchange_trade_id = ?`
)
