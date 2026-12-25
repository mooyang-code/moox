package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"gorm.io/gorm"
)

// positionRow 是持仓表的一行。
type positionRow struct {
	SpaceID           string `gorm:"column:c_space_id"`
	TradingAccountID  string `gorm:"column:c_trading_account_id"`
	MarketType        string `gorm:"column:c_market_type"`
	InstrumentID      string `gorm:"column:c_instrument_id"`
	ExchangeSymbol    string `gorm:"column:c_exchange_symbol"`
	PositionSide      string `gorm:"column:c_position_side"`
	SignedQuantity    string `gorm:"column:c_signed_quantity"`
	EntryPrice        string `gorm:"column:c_entry_price"`
	MarkPrice         string `gorm:"column:c_mark_price"`
	Leverage          string `gorm:"column:c_leverage"`
	MarginMode        string `gorm:"column:c_margin_mode"`
	UsedMargin        string `gorm:"column:c_used_margin"`
	LiquidationPrice  string `gorm:"column:c_liquidation_price"`
	UnrealizedPnL     string `gorm:"column:c_unrealized_pnl"`
	RealizedPnL       string `gorm:"column:c_realized_pnl"`
	ExchangeUpdatedAt int64  `gorm:"column:c_exchange_updated_at"`
	UpdatedAt         int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (row positionRow) record() PositionRecord {
	return PositionRecord{
		SpaceID: row.SpaceID, TradingAccountID: row.TradingAccountID, MarketType: row.MarketType, InstrumentID: row.InstrumentID,
		ExchangeSymbol: row.ExchangeSymbol, PositionSide: row.PositionSide,
		SignedQuantity: row.SignedQuantity, EntryPrice: row.EntryPrice,
		MarkPrice: row.MarkPrice, Leverage: row.Leverage,
		MarginMode: row.MarginMode, UsedMargin: row.UsedMargin,
		LiquidationPrice: row.LiquidationPrice,
		UnrealizedPnL:    row.UnrealizedPnL, RealizedPnL: row.RealizedPnL,
		ExchangeUpdatedAt: row.ExchangeUpdatedAt,
		UpdatedAt:         unixMilliTime(row.UpdatedAt),
	}
}

type PositionRecord struct {
	SpaceID           string
	TradingAccountID  string
	MarketType        string
	InstrumentID      string
	ExchangeSymbol    string
	PositionSide      string
	SignedQuantity    string
	EntryPrice        string
	MarkPrice         string
	Leverage          string
	MarginMode        string
	UsedMargin        string
	LiquidationPrice  string
	UnrealizedPnL     string
	RealizedPnL       string
	ExchangeUpdatedAt int64
	UpdatedAt         time.Time
}

func (tx *Tx) UpsertPosition(record PositionRecord) error {
	return tx.upsertPosition(record, 0)
}

// upsertPosition 写入持仓：交易所时间不早于本地行时覆盖；本地行时间不晚于 overrideBefore（已过保护期）时也覆盖，
// 这样 REST 持仓过了保护期后以 REST 为准，不再比较时间。
func (tx *Tx) upsertPosition(record PositionRecord, overrideBefore int64) error {
	if record.SpaceID == "" || record.TradingAccountID == "" || record.ExchangeSymbol == "" ||
		record.PositionSide == "" {
		return fmt.Errorf("%w: incomplete position", ErrInvalidRecord)
	}
	identity, err := tx.accountIdentity(record.SpaceID, record.TradingAccountID)
	if err != nil {
		return err
	}
	if err := identity.resolveMarket(&record.MarketType, "持仓"); err != nil {
		return err
	}
	if record.InstrumentID == "" {
		set, err := tx.instrumentSet(instrumentScope{identity.Exchange, identity.Environment, record.MarketType})
		if err != nil {
			return err
		}
		if instrument, lookupErr := set.symbol(record.ExchangeSymbol); lookupErr == nil && instrument.InstrumentID != "" {
			record.InstrumentID = instrument.InstrumentID
		} else {
			record.InstrumentID = record.ExchangeSymbol
		}
	}
	if err := canonicalizePosition(&record, record.MarketType); err != nil {
		return err
	}
	return tx.db.Exec(execUpsertPosition,
		record.SpaceID, record.TradingAccountID, record.MarketType, record.InstrumentID, record.ExchangeSymbol, record.PositionSide,
		record.SignedQuantity, record.EntryPrice,
		record.MarkPrice, record.Leverage, record.MarginMode,
		record.UsedMargin, record.LiquidationPrice,
		record.UnrealizedPnL, record.RealizedPnL,
		record.ExchangeUpdatedAt, overrideBefore,
	).Error
}

// ReplacePositionsForAccount 用 REST 持仓快照替换本地持仓。protectAfter 是持仓滞后保护期的起点（毫秒）：
// 本地行时间晚于它的不删，也不被更旧的 REST 覆盖，避免持仓接口落后时删掉刚成交投影出的持仓；
// 早于它的行以 REST 为准。protectAfter 为 0 时不保护。
func (tx *Tx) ReplacePositionsForAccount(
	spaceID string,
	tradingAccountID string,
	records []PositionRecord,
	snapshotAt int64,
	protectAfter int64,
) error {
	if blank(spaceID) || blank(tradingAccountID) || snapshotAt <= 0 {
		return fmt.Errorf("%w: incomplete position snapshot identity", ErrInvalidRecord)
	}
	identity, err := tx.accountIdentity(spaceID, tradingAccountID)
	if err != nil {
		return err
	}
	// 先确定每条持仓的市场：后面保留、墓碑的匹配都按（市场，代码，方向）。
	records = append([]PositionRecord(nil), records...)
	for i := range records {
		if err := identity.resolveMarket(&records[i].MarketType, "持仓"); err != nil {
			return err
		}
	}
	for _, record := range records {
		if record.SpaceID != spaceID || record.TradingAccountID != tradingAccountID {
			return fmt.Errorf("%w: conflicting position snapshot identity", ErrInvalidRecord)
		}
		if err := tx.upsertPosition(record, protectAfter); err != nil {
			return err
		}
		if err := tx.markPositionSnapshotCovered(record); err != nil {
			return err
		}
	}
	deleteBefore := snapshotAt
	if protectAfter > 0 && protectAfter < deleteBefore {
		deleteBefore = protectAfter
	}
	// 快照里仍然存在的持仓用 json_each(?) 传入，整句固定，不拼接占位符。
	retained := make([]positionKeyJSON, 0, len(records))
	for _, record := range records {
		retained = append(retained, positionKeyJSON{Market: record.MarketType, Symbol: record.ExchangeSymbol, Side: record.PositionSide})
	}
	retainedJSON, err := json.Marshal(retained)
	if err != nil {
		return fmt.Errorf("%w: encode retained positions", ErrInvalidRecord)
	}
	args := []any{spaceID, tradingAccountID, deleteBefore, string(retainedJSON)}
	// 被删除的持仓留下墓碑：覆盖时间取这次快照的边界和保护期起点中较晚者（含已有行的覆盖时间），
	// 迟到的平仓成交不能从零叠加出反向持仓。保护期起点之前的成交已经反映在交易所持仓里；
	// 只用快照边界的话，边界会被本轮最早成交压低，没拉到成交的标的会被后来的平仓成交投影成反向持仓。
	tombstoneAt := snapshotAt
	if protectAfter > tombstoneAt {
		tombstoneAt = protectAfter
	}
	tombstoneArgs := append([]any{tombstoneAt}, args...)
	if err := tx.db.Exec(execTombstoneReplacedPositions, tombstoneArgs...).Error; err != nil {
		return writeError(err)
	}
	// 快照里仍然存在的持仓不再需要墓碑
	for _, record := range records {
		if err := tx.db.Exec(execDeletePositionTombstone,
			record.SpaceID, record.TradingAccountID, record.MarketType, record.ExchangeSymbol, record.PositionSide,
		).Error; err != nil {
			return writeError(err)
		}
	}
	if err := tx.db.Exec(execDeleteReplacedPositions, args...).Error; err != nil {
		return writeError(err)
	}
	return nil
}

// positionKeyJSON 是持仓快照替换时保留的一条持仓键，经 json_each(?) 传给 SQL。
type positionKeyJSON struct {
	Market string `json:"m"`
	Symbol string `json:"s"`
	Side   string `json:"p"`
}

// 持仓快照替换：删除（并留墓碑）账户里不晚于边界、且不在快照保留键里的持仓。参数依次是
// 空间、执行账户、边界时间、保留键 JSON 数组（空数组表示不保留）；留墓碑的语句前面多一个覆盖时间。
const (
	// 保留键用不相关子查询：SQLite 只展开一次 JSON 并建临时索引；写成逐行相关的 NOT EXISTS 时每行都要把整个
	// 数组重新解析一遍，五百多行持仓的账户每轮同步要四百多毫秒，期间占住唯一的写连接。
	replacedPositionsFilter = `c_space_id = ? AND c_trading_account_id = ? AND c_exchange_updated_at <= ?
		AND (c_market_type, c_exchange_symbol, c_position_side) NOT IN (
			SELECT json_extract(value, '$.m'), json_extract(value, '$.s'), json_extract(value, '$.p')
			FROM json_each(?)
		)`
	execTombstoneReplacedPositions = `INSERT INTO t_trading_position_tombstones (c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_position_side, c_covered_until)
		SELECT c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_position_side, MAX(c_snapshot_covered_until, ?)
		FROM t_trading_positions
		WHERE ` + replacedPositionsFilter + `
		ON CONFLICT(c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_position_side)
		DO UPDATE SET c_covered_until = MAX(c_covered_until, excluded.c_covered_until)`
	execDeleteReplacedPositions = `DELETE FROM t_trading_positions WHERE ` + replacedPositionsFilter
	execDeletePositionTombstone = `DELETE FROM t_trading_position_tombstones
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ? AND c_position_side = ?`
)

// markPositionSnapshotCovered 记录权威持仓快照已覆盖到的时间（只升不降）。
func (tx *Tx) markPositionSnapshotCovered(record PositionRecord) error {
	return writeError(tx.db.Exec(execMarkPositionSnapshotCovered, record.ExchangeUpdatedAt, record.SpaceID, record.TradingAccountID, record.MarketType, record.ExchangeSymbol, record.PositionSide).Error)
}

// PositionSnapshotCoveredUntil 返回权威持仓快照已覆盖到的时间；没有快照覆盖过返回 0。
func (tx *Tx) PositionSnapshotCoveredUntil(spaceID, tradingAccountID string, key exchange.SymbolKey, positionSide string) (int64, error) {
	var covered int64
	if err := tx.db.Raw(queryPositionSnapshotCoveredUntil, spaceID, tradingAccountID, key.Market, key.Symbol, positionSide, spaceID, tradingAccountID, key.Market, key.Symbol, positionSide).Scan(&covered).Error; err != nil {
		return 0, err
	}
	return covered, nil
}

func (tx *Tx) GetPosition(
	spaceID string,
	tradingAccountID string,
	key exchange.SymbolKey,
	positionSide string,
) (PositionRecord, bool, error) {
	var row positionRow
	result := tx.db.Raw(queryPosition, spaceID, tradingAccountID, key.Market, key.Symbol, positionSide).Scan(&row)
	if result.Error != nil {
		return PositionRecord{}, false, result.Error
	}
	if result.RowsAffected == 0 {
		return PositionRecord{}, false, nil
	}
	return row.record(), true, nil
}

func (s *Store) GetPosition(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	key exchange.SymbolKey,
	positionSide string,
) (PositionRecord, bool, error) {
	return s.reader(ctx).GetPosition(spaceID, tradingAccountID, key, positionSide)
}

// ListPositions 列出账户的持仓；key 为零值时列出全部，否则只列这个（市场、交易所代码）下的持仓。
func (s *Store) ListPositions(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	key exchange.SymbolKey,
) ([]PositionRecord, error) {
	if err := key.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRecord, err)
	}
	return s.listPositions(ctx, spaceID, tradingAccountID, func(db *gorm.DB) *gorm.DB {
		if key.IsZero() {
			return db
		}
		return db.Where("c_market_type = ? AND c_exchange_symbol = ?", key.Market, key.Symbol)
	})
}

// ListPositionsByInstrument filters positions by the canonical instrument ID.
func (s *Store) ListPositionsByInstrument(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	instrumentID string,
) ([]PositionRecord, error) {
	return s.listPositions(ctx, spaceID, tradingAccountID, func(db *gorm.DB) *gorm.DB {
		if instrumentID == "" {
			return db
		}
		return db.Where("c_instrument_id = ?", instrumentID)
	})
}

func (s *Store) listPositions(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	filter func(*gorm.DB) *gorm.DB,
) ([]PositionRecord, error) {
	db := filter(s.db.WithContext(ctx).Table("t_trading_positions").
		Where("c_space_id = ? AND c_trading_account_id = ?", spaceID, tradingAccountID))
	var rows []positionRow
	if err := db.Order("c_market_type, c_exchange_symbol, c_position_side").Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]PositionRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, row.record())
	}
	return records, nil
}

func canonicalizePosition(record *PositionRecord, marketType string) error {
	var err error
	for _, field := range []struct {
		value *string
		label string
		sign  decimalSign
	}{
		{&record.SignedQuantity, "position signed quantity", decimalSigned},
		{&record.EntryPrice, "position entry price", decimalNonNegative},
		{&record.MarkPrice, "position mark price", decimalNonNegative},
		{&record.UsedMargin, "position used margin", decimalNonNegative},
		{&record.LiquidationPrice, "position liquidation price", decimalNonNegative},
		{&record.UnrealizedPnL, "position unrealized PnL", decimalSigned},
		{&record.RealizedPnL, "position realized PnL", decimalSigned},
	} {
		*field.value, err = canonicalDefaultZero(*field.value, field.label, field.sign)
		if err != nil {
			return err
		}
	}
	leverageSign := decimalNonNegative
	if exchange.RuleFor(marketType).Leverage {
		leverageSign = decimalPositive
	}
	record.Leverage, err = canonicalDefaultZero(
		record.Leverage,
		"position leverage",
		leverageSign,
	)
	return err
}

// 以下 SQL 整条写成常量，不在调用处拼接或内联。
const (
	execUpsertPosition = `INSERT INTO t_trading_positions (
			c_space_id, c_trading_account_id, c_market_type, c_instrument_id, c_exchange_symbol, c_position_side,
			c_signed_quantity, c_entry_price, c_mark_price, c_leverage, c_margin_mode,
			c_used_margin, c_liquidation_price, c_unrealized_pnl, c_realized_pnl,
			c_exchange_updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_position_side)
		DO UPDATE SET
			c_signed_quantity = excluded.c_signed_quantity,
			c_entry_price = excluded.c_entry_price,
			c_mark_price = excluded.c_mark_price,
			c_leverage = excluded.c_leverage,
			c_margin_mode = excluded.c_margin_mode,
			c_used_margin = excluded.c_used_margin,
			c_liquidation_price = excluded.c_liquidation_price,
			c_unrealized_pnl = excluded.c_unrealized_pnl,
			c_realized_pnl = excluded.c_realized_pnl,
			c_exchange_updated_at = excluded.c_exchange_updated_at,
			c_mtime = ` + sqlUnixMilliNow + `
		WHERE excluded.c_exchange_updated_at >=
			t_trading_positions.c_exchange_updated_at
			OR t_trading_positions.c_exchange_updated_at <= ?`
	execMarkPositionSnapshotCovered = `UPDATE t_trading_positions
		SET c_snapshot_covered_until = MAX(c_snapshot_covered_until, ?)
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ? AND c_position_side = ?`
	queryPositionSnapshotCoveredUntil = `SELECT MAX(
			COALESCE((SELECT MAX(c_snapshot_covered_until) FROM t_trading_positions
				WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ? AND c_position_side = ?), 0),
			COALESCE((SELECT MAX(c_covered_until) FROM t_trading_position_tombstones
				WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ? AND c_position_side = ?), 0)
		)`
	queryPosition = `SELECT * FROM t_trading_positions
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ?
			AND c_exchange_symbol = ? AND c_position_side = ?`
)
