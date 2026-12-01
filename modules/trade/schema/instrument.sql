CREATE TABLE IF NOT EXISTS t_trade_instruments (
    c_exchange TEXT NOT NULL,
    c_environment TEXT NOT NULL DEFAULT 'PRODUCTION',
    c_market_type TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL DEFAULT '',
    c_base_asset TEXT NOT NULL,
    c_quote_asset TEXT NOT NULL,
    c_settlement_asset TEXT NOT NULL DEFAULT '',
    c_linear INTEGER NOT NULL DEFAULT 0,
    c_contract_value TEXT NOT NULL DEFAULT '0',
    c_contract_value_asset TEXT NOT NULL DEFAULT '',
    c_exchange_quantity_step TEXT NOT NULL,
    c_min_exchange_quantity TEXT NOT NULL DEFAULT '0',
    c_price_tick TEXT NOT NULL,
    c_min_notional TEXT NOT NULL DEFAULT '0',
    c_max_buy_price_ratio TEXT NOT NULL DEFAULT '0',
    c_min_sell_price_ratio TEXT NOT NULL DEFAULT '0',
    c_status TEXT NOT NULL,
    c_exchange_updated_at INTEGER NOT NULL DEFAULT 0,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_linear IN (0, 1)),
    CHECK (
        c_market_type <> 'swap'
        OR (
            c_linear = 1
            AND c_contract_value <> '0'
            AND c_contract_value_asset = c_base_asset
            AND c_min_exchange_quantity <> '0'
        )
    ),
    PRIMARY KEY (c_exchange, c_environment, c_market_type, c_exchange_symbol)
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_exchange_instruments_id
ON t_trade_instruments (c_exchange, c_environment, c_market_type, c_instrument_id)
WHERE c_instrument_id <> '';
CREATE INDEX IF NOT EXISTS idx_trade_instruments_status
ON t_trade_instruments (c_exchange, c_environment, c_market_type, c_status);

CREATE TRIGGER IF NOT EXISTS trg_t_trade_instruments_mtime
AFTER UPDATE ON t_trade_instruments
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_trade_instruments
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_exchange = OLD.c_exchange
        AND c_environment = OLD.c_environment
        AND c_market_type = OLD.c_market_type
        AND c_exchange_symbol = OLD.c_exchange_symbol;
END;
