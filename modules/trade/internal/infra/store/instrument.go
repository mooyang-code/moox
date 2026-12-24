package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"gorm.io/gorm"
)

// instrumentRow 是标的表的一行。
type instrumentRow struct {
	Exchange             string `gorm:"column:c_exchange"`
	Environment          string `gorm:"column:c_environment"`
	MarketType           string `gorm:"column:c_market_type"`
	ExchangeSymbol       string `gorm:"column:c_exchange_symbol"`
	InstrumentID         string `gorm:"column:c_instrument_id"`
	BaseAsset            string `gorm:"column:c_base_asset"`
	QuoteAsset           string `gorm:"column:c_quote_asset"`
	SettlementAsset      string `gorm:"column:c_settlement_asset"`
	Linear               bool   `gorm:"column:c_linear"`
	ContractValue        string `gorm:"column:c_contract_value"`
	ContractValueAsset   string `gorm:"column:c_contract_value_asset"`
	ExchangeQuantityStep string `gorm:"column:c_exchange_quantity_step"`
	MinExchangeQuantity  string `gorm:"column:c_min_exchange_quantity"`
	PriceTick            string `gorm:"column:c_price_tick"`
	MinNotional          string `gorm:"column:c_min_notional"`
	MaxBuyPriceRatio     string `gorm:"column:c_max_buy_price_ratio"`
	MinSellPriceRatio    string `gorm:"column:c_min_sell_price_ratio"`
	Status               string `gorm:"column:c_status"`
	ExchangeUpdatedAt    int64  `gorm:"column:c_exchange_updated_at"`
}

func (row instrumentRow) record() InstrumentRecord {
	return InstrumentRecord(row)
}

type InstrumentRecord struct {
	Exchange             string
	Environment          string
	MarketType           string
	ExchangeSymbol       string
	InstrumentID         string
	BaseAsset            string
	QuoteAsset           string
	SettlementAsset      string
	Linear               bool
	ContractValue        string
	ContractValueAsset   string
	ExchangeQuantityStep string
	MinExchangeQuantity  string
	PriceTick            string
	MinNotional          string
	// MaxBuyPriceRatio、MinSellPriceRatio 是交易所的价格偏离限制（见 exchange.Instrument），"0" 表示没有。
	MaxBuyPriceRatio  string
	MinSellPriceRatio string
	Status            string
	ExchangeUpdatedAt int64
}

func (tx *Tx) UpsertInstrument(record InstrumentRecord) error {
	tx.instrumentsWritten = true
	if tx.store != nil {
		tx.store.instrumentSets.Invalidate()
	}
	if record.InstrumentID == "" {
		record.InstrumentID = record.ExchangeSymbol
	}
	if record.Environment == "" {
		record.Environment = "PRODUCTION"
	}
	if record.Exchange == "" || record.Environment == "" || record.MarketType == "" ||
		record.ExchangeSymbol == "" || record.InstrumentID == "" ||
		record.BaseAsset == "" || record.QuoteAsset == "" || record.PriceTick == "" ||
		record.ExchangeQuantityStep == "" || record.Status == "" {
		return fmt.Errorf("%w: incomplete instrument", ErrInvalidRecord)
	}
	var err error
	record.PriceTick, err = canonicalDecimal(record.PriceTick, "price tick", decimalPositive)
	if err != nil {
		return err
	}
	record.ExchangeQuantityStep, err = canonicalDecimal(
		record.ExchangeQuantityStep,
		"Exchange quantity step",
		decimalPositive,
	)
	if err != nil {
		return err
	}
	if exchange.RuleFor(record.MarketType).ContractValue &&
		(!record.Linear || record.ContractValueAsset != record.BaseAsset) {
		return fmt.Errorf("%w: incomplete SWAP instrument", ErrInvalidRecord)
	}
	if exchange.RuleFor(record.MarketType).ContractValue {
		record.ContractValue, err = canonicalDecimal(
			record.ContractValue,
			"contract value",
			decimalPositive,
		)
		if err != nil {
			return err
		}
		record.MinExchangeQuantity, err = canonicalDecimal(
			record.MinExchangeQuantity,
			"minimum Exchange quantity",
			decimalPositive,
		)
		if err != nil {
			return err
		}
	}
	record.ContractValue, err = canonicalDefaultZero(
		record.ContractValue,
		"contract value",
		decimalNonNegative,
	)
	if err != nil {
		return err
	}
	record.MinExchangeQuantity, err = canonicalDefaultZero(
		record.MinExchangeQuantity,
		"minimum Exchange quantity",
		decimalNonNegative,
	)
	if err != nil {
		return err
	}
	record.MinNotional, err = canonicalDefaultZero(
		record.MinNotional,
		"minimum notional",
		decimalNonNegative,
	)
	if err != nil {
		return err
	}
	if record.MaxBuyPriceRatio, err = canonicalDefaultZero(record.MaxBuyPriceRatio, "max buy price ratio", decimalNonNegative); err != nil {
		return err
	}
	if record.MinSellPriceRatio, err = canonicalDefaultZero(record.MinSellPriceRatio, "min sell price ratio", decimalNonNegative); err != nil {
		return err
	}
	return writeError(tx.db.Exec(execUpsertInstrument,
		record.Exchange, record.Environment, record.MarketType, record.ExchangeSymbol, record.InstrumentID,
		record.BaseAsset, record.QuoteAsset, record.SettlementAsset, record.Linear,
		record.ContractValue, record.ContractValueAsset,
		record.ExchangeQuantityStep, record.MinExchangeQuantity,
		record.PriceTick, record.MinNotional, record.MaxBuyPriceRatio, record.MinSellPriceRatio, record.Status,
		record.ExchangeUpdatedAt,
	).Error)
}

// execUpsertInstrument 写入或更新一个标的。
const execUpsertInstrument = `INSERT INTO t_trade_instruments (
			c_exchange, c_environment, c_market_type, c_exchange_symbol, c_instrument_id, c_base_asset,
			c_quote_asset, c_settlement_asset, c_linear, c_contract_value,
			c_contract_value_asset, c_exchange_quantity_step,
			c_min_exchange_quantity, c_price_tick, c_min_notional,
			c_max_buy_price_ratio, c_min_sell_price_ratio, c_status,
			c_exchange_updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(c_exchange, c_environment, c_market_type, c_exchange_symbol) DO UPDATE SET
			c_instrument_id = excluded.c_instrument_id,
			c_base_asset = excluded.c_base_asset,
			c_quote_asset = excluded.c_quote_asset,
			c_settlement_asset = excluded.c_settlement_asset,
			c_linear = excluded.c_linear,
			c_contract_value = excluded.c_contract_value,
			c_contract_value_asset = excluded.c_contract_value_asset,
			c_exchange_quantity_step = excluded.c_exchange_quantity_step,
			c_min_exchange_quantity = excluded.c_min_exchange_quantity,
			c_price_tick = excluded.c_price_tick,
			c_min_notional = excluded.c_min_notional,
			c_max_buy_price_ratio = excluded.c_max_buy_price_ratio,
			c_min_sell_price_ratio = excluded.c_min_sell_price_ratio,
			c_status = excluded.c_status,
			c_exchange_updated_at = excluded.c_exchange_updated_at,
			c_mtime = ` + sqlUnixMilliNow

// RetireMissingInstruments 将同一场所（exchange, environment, marketType）下仍标为可交易、但不在本次全量列表
// presentSymbols 中的标的置为 DELISTED；保留标的行本身不删除，供历史订单、持仓估值与下架名单匹配继续引用。
// presentSymbols 为空时不做任何变更，防止接口异常返回空列表误杀整张市场标的表。
func (tx *Tx) RetireMissingInstruments(
	exchangeName, environment, marketType string,
	presentSymbols map[string]struct{},
	updatedAt int64,
) ([]string, error) {
	if environment == "" {
		environment = "PRODUCTION"
	}
	if exchangeName == "" || marketType == "" {
		return nil, fmt.Errorf("%w: incomplete instrument scope", ErrInvalidRecord)
	}
	if len(presentSymbols) == 0 {
		return nil, nil
	}
	tradableStatuses := exchange.TradableStatuses()
	var tradable []string
	if err := tx.db.Table("t_trade_instruments").
		Where("c_exchange = ? AND c_environment = ? AND c_market_type = ? AND c_status IN ?",
			exchangeName, environment, marketType, tradableStatuses).
		Order("c_exchange_symbol").
		Pluck("c_exchange_symbol", &tradable).Error; err != nil {
		return nil, err
	}
	var missing []string
	for _, symbol := range tradable {
		if _, ok := presentSymbols[symbol]; !ok {
			missing = append(missing, symbol)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	tx.instrumentsWritten = true
	if tx.store != nil {
		tx.store.instrumentSets.Invalidate()
	}
	updates := map[string]any{
		"c_status": exchange.StatusDelisted,
		"c_mtime":  gorm.Expr(sqlUnixMilliNow),
	}
	if updatedAt > 0 {
		updates["c_exchange_updated_at"] = updatedAt
	}
	const chunkSize = 200
	for start := 0; start < len(missing); start += chunkSize {
		end := min(start+chunkSize, len(missing))
		if err := writeError(tx.db.Table("t_trade_instruments").
			Where("c_exchange = ? AND c_environment = ? AND c_market_type = ? AND c_exchange_symbol IN ? AND c_status IN ?",
				exchangeName, environment, marketType, missing[start:end], tradableStatuses).
			Updates(updates).Error); err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// MarkInstrumentDelisted 在交易所接口明确返回“标的不存在”（如币安 -1121、OKX 51001）时，立即将该标的从可交易状态
// 更新为 DELISTED 并失效标的缓存，不等下一次定时全量刷新；保留标的行本身不删除。
func (s *Store) MarkInstrumentDelisted(
	ctx context.Context,
	exchangeName, environment, marketType, exchangeSymbol string,
	updatedAt int64,
) (bool, error) {
	if environment == "" {
		environment = "PRODUCTION"
	}
	if exchangeName == "" || marketType == "" || exchangeSymbol == "" {
		return false, fmt.Errorf("%w: incomplete instrument identity", ErrInvalidRecord)
	}
	var updated bool
	err := s.Transaction(ctx, func(tx *Tx) error {
		updates := map[string]any{
			"c_status": exchange.StatusDelisted,
			"c_mtime":  gorm.Expr(sqlUnixMilliNow),
		}
		if updatedAt > 0 {
			updates["c_exchange_updated_at"] = updatedAt
		}
		result := tx.db.Table("t_trade_instruments").
			Where("c_exchange = ? AND c_environment = ? AND c_market_type = ? AND c_exchange_symbol = ? AND c_status IN ?",
				exchangeName, environment, marketType, exchangeSymbol, exchange.TradableStatuses()).
			Updates(updates)
		if result.Error != nil {
			return writeError(result.Error)
		}
		if result.RowsAffected > 0 {
			updated = true
			tx.instrumentsWritten = true
			if tx.store != nil {
				tx.store.instrumentSets.Invalidate()
			}
		}
		return nil
	})
	return updated, err
}

func (s *Store) GetInstrument(
	ctx context.Context,
	exchange string,
	marketType string,
	symbol string,
) (InstrumentRecord, error) {
	return s.GetInstrumentInEnvironment(ctx, exchange, "PRODUCTION", marketType, symbol)
}

func (s *Store) GetInstrumentInEnvironment(ctx context.Context, exchange, environment, marketType, exchangeSymbol string) (InstrumentRecord, error) {
	set, err := s.instrumentSet(ctx, instrumentScope{exchange, environment, marketType})
	if err != nil {
		return InstrumentRecord{}, err
	}
	return set.symbol(exchangeSymbol)
}

func (s *Store) GetInstrumentByIDForAccount(ctx context.Context, spaceID, tradingAccountID, instrumentID string) (InstrumentRecord, error) {
	return s.reader(ctx).GetInstrumentByIDForAccount(spaceID, tradingAccountID, instrumentID)
}

func (s *Store) GetInstrumentByIDScoped(ctx context.Context, instrumentID, exchange, marketType string) (InstrumentRecord, error) {
	return getInstrumentByID(s.db.WithContext(ctx), instrumentID, exchange, "", marketType)
}

func (s *Store) ListInstruments(
	ctx context.Context,
	exchange string,
	marketType string,
) ([]InstrumentRecord, error) {
	return s.ListInstrumentsInEnvironment(ctx, exchange, "PRODUCTION", marketType)
}

func (s *Store) ListInstrumentsInEnvironment(
	ctx context.Context,
	exchange string,
	environment string,
	marketType string,
) ([]InstrumentRecord, error) {
	set, err := s.instrumentSet(ctx, instrumentScope{exchange, environment, marketType})
	if err != nil {
		return nil, err
	}
	return set.records(), nil
}

// queryInstruments 从库里读一个场所的全部标的，只由标的缓存调用。
func queryInstruments(db *gorm.DB, exchange, environment, marketType string) ([]InstrumentRecord, error) {
	var rows []instrumentRow
	if err := db.Table("t_trade_instruments").
		Where("c_exchange = ? AND c_environment = ? AND c_market_type = ?", exchange, environment, marketType).
		Order("c_exchange_symbol").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	records := make([]InstrumentRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, row.record())
	}
	return records, nil
}

func (s *Store) ListInstrumentsForAccount(ctx context.Context, tradingAccountID string) ([]InstrumentRecord, error) {
	account, err := s.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return nil, err
	}
	environment := account.Environment
	if account.ExecutionMode == "PAPER" || environment == "" {
		environment = "PRODUCTION"
	}
	var result []InstrumentRecord
	for _, market := range account.Markets {
		items, err := s.ListInstrumentsInEnvironment(ctx, account.Exchange, environment, market)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 && environment != "PRODUCTION" {
			if items, err = s.ListInstrumentsInEnvironment(ctx, account.Exchange, "PRODUCTION", market); err != nil {
				return nil, err
			}
		}
		result = append(result, items...)
	}
	return result, nil
}

func (tx *Tx) GetInstrument(
	exchange string,
	marketType string,
	symbol string,
) (InstrumentRecord, error) {
	return tx.GetInstrumentInEnvironment(exchange, "PRODUCTION", marketType, symbol)
}

func (tx *Tx) GetInstrumentInEnvironment(exchange, environment, marketType, exchangeSymbol string) (InstrumentRecord, error) {
	set, err := tx.instrumentSet(instrumentScope{exchange, environment, marketType})
	if err != nil {
		return InstrumentRecord{}, err
	}
	return set.symbol(exchangeSymbol)
}

func (tx *Tx) GetInstrumentByIDForAccount(spaceID, tradingAccountID, instrumentID string) (InstrumentRecord, error) {
	identity, err := tx.accountIdentity(spaceID, tradingAccountID)
	if err != nil {
		return InstrumentRecord{}, err
	}
	for _, market := range identity.Markets {
		set, err := tx.instrumentSet(instrumentScope{identity.Exchange, identity.Environment, market})
		if err != nil {
			return InstrumentRecord{}, err
		}
		if record, lookupErr := set.id(instrumentID); lookupErr == nil {
			return record, nil
		}
	}
	return InstrumentRecord{}, gorm.ErrRecordNotFound
}

func getInstrumentByID(db *gorm.DB, instrumentID string, scope ...string) (InstrumentRecord, error) {
	if strings.TrimSpace(instrumentID) == "" {
		return InstrumentRecord{}, fmt.Errorf("%w: empty instrument ID", ErrInvalidRecord)
	}
	var row instrumentRow
	query := db.Table("t_trade_instruments").Where("c_instrument_id = ?", instrumentID)
	if len(scope) >= 1 && scope[0] != "" {
		query = query.Where("c_exchange = ?", scope[0])
	}
	if len(scope) >= 2 && scope[1] != "" {
		query = query.Where("c_environment = ?", scope[1])
	}
	if len(scope) >= 3 && scope[2] != "" {
		query = query.Where("c_market_type = ?", scope[2])
	}
	err := query.Take(&row).Error
	return row.record(), err
}
