CREATE TABLE IF NOT EXISTS t_paper_account_configs (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_initial_balance TEXT NOT NULL,
    c_maker_fee_rate TEXT NOT NULL,
    c_taker_fee_rate TEXT NOT NULL,
    c_slippage_bps TEXT NOT NULL,
    -- 已结束订单与成交保留的天数，0 表示不清理；所有模拟账户都按它清理（见交易模块文档）
    c_order_retention_days INTEGER NOT NULL DEFAULT 5,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_initial_balance <> '0'),
    CHECK (c_maker_fee_rate <> ''),
    CHECK (c_taker_fee_rate <> ''),
    CHECK (c_slippage_bps <> ''),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (c_space_id, c_trading_account_id)
);

-- 模拟账户的资产余额：建账户时写入结算资产的初始资金，此后只改不删；账户有余额行即表示余额已初始化
CREATE TABLE IF NOT EXISTS t_paper_asset_balances (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_asset TEXT NOT NULL,
    c_total TEXT NOT NULL,
    CHECK (c_asset <> ''),
    CHECK (c_total <> ''),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_paper_account_configs (c_space_id, c_trading_account_id),
    PRIMARY KEY (c_space_id, c_trading_account_id, c_asset)
);

-- 模拟盘永续合约资金费：每个账户、合约、结算时刻一条，插入与改余额在同一个事务里；最后结算到哪个时刻取这里的最大结算时刻。
-- 金额 = -持仓数量（多为正、空为负）× 标记价格 × 费率，记入账户的结算资产。
CREATE TABLE IF NOT EXISTS t_paper_funding_fees (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_settled_at INTEGER NOT NULL,
    c_funding_rate TEXT NOT NULL,
    c_mark_price TEXT NOT NULL,
    c_quantity TEXT NOT NULL,
    c_amount TEXT NOT NULL,
    c_asset TEXT NOT NULL,
    CHECK (c_exchange_symbol <> ''),
    CHECK (c_settled_at > 0),
    CHECK (c_asset <> ''),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (c_space_id, c_trading_account_id, c_exchange_symbol, c_settled_at)
);

CREATE INDEX IF NOT EXISTS idx_paper_funding_fees_account_time
ON t_paper_funding_fees (c_space_id, c_trading_account_id, c_settled_at);

-- 模拟盘股票除权除息调整：按红利再投资把持仓数量按前收盘价 / 除权参考价向下取整调整，总成本不变。
-- 主键（空间、账户、标的、交易日）保证同日不重复调整，与改持仓余额、标的汇总在同一个事务里写入。
CREATE TABLE IF NOT EXISTS t_paper_corporate_actions (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL,
    c_trade_date TEXT NOT NULL,
    c_prev_close TEXT NOT NULL,
    c_ex_ref_price TEXT NOT NULL,
    c_before_quantity TEXT NOT NULL,
    c_after_quantity TEXT NOT NULL,
    c_adjusted_at INTEGER NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_instrument_id <> ''),
    CHECK (c_trade_date <> ''),
    CHECK (c_prev_close <> ''),
    CHECK (c_ex_ref_price <> ''),
    CHECK (c_before_quantity <> ''),
    CHECK (c_after_quantity <> ''),
    CHECK (c_adjusted_at > 0),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (c_space_id, c_trading_account_id, c_instrument_id, c_trade_date)
);

CREATE INDEX IF NOT EXISTS idx_paper_corporate_actions_account_time
ON t_paper_corporate_actions (c_space_id, c_trading_account_id, c_adjusted_at);
