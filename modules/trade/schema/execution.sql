CREATE TABLE IF NOT EXISTS t_trade_orders (
    c_space_id TEXT NOT NULL,
    c_order_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_client_order_id TEXT NOT NULL,
    -- Hyperliquid 128-bit cloid（0x + 32 位小写十六进制，严格 34 字符）；未使用的交易所为空串
    c_exchange_cloid TEXT NOT NULL DEFAULT '',
    c_exchange_order_id TEXT NOT NULL DEFAULT '',
    c_exchange TEXT NOT NULL,
    c_market_type TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_order_type TEXT NOT NULL,
    c_time_in_force TEXT NOT NULL DEFAULT '',
    c_side TEXT NOT NULL,
    c_position_side TEXT NOT NULL DEFAULT '',
    c_quantity TEXT NOT NULL,
    c_limit_price TEXT,
    c_reference_price TEXT NOT NULL,
    c_reference_price_at INTEGER NOT NULL,
    c_reduce_only INTEGER NOT NULL DEFAULT 0,
    c_owner_type TEXT NOT NULL,
    c_owner_id TEXT NOT NULL,
    c_logical_account_id TEXT,
    -- 目标子单所属的策略实例；其他订单为空
    c_instance_id TEXT,
    -- 目标子单下单前该执行账户在这个标的上的持仓，用于发现持仓没反映已成交子单；其他订单为空
    c_position_before TEXT NOT NULL DEFAULT '',
    c_state TEXT NOT NULL,
    -- 伪市价单的第几次尝试，从 0 开始；其他订单恒为 0
    c_attempt INTEGER NOT NULL DEFAULT 0,
    c_filled_quantity TEXT NOT NULL DEFAULT '0',
    -- 交易所订单更新里观察到的累计成交量（只升不降）：大于本地已入账的成交明细时说明明细还没补齐，余额也就不可信
    c_observed_filled_quantity TEXT NOT NULL DEFAULT '0',
    c_average_price TEXT NOT NULL DEFAULT '0',
    c_reserved_asset TEXT NOT NULL DEFAULT '',
    c_reserved_quantity TEXT NOT NULL DEFAULT '0',
    c_remaining_reserved_quantity TEXT NOT NULL DEFAULT '0',
    c_paper_execution_price TEXT,
    c_first_match_pending INTEGER NOT NULL DEFAULT 0,
    -- 结构化拒单/结束错误码；业务状态判断只看本列，不解析 c_reject_reason 展示文案
    c_reject_code TEXT NOT NULL DEFAULT '',
    c_reject_reason TEXT NOT NULL DEFAULT '',
    c_exchange_updated_at INTEGER NOT NULL DEFAULT 0,
    c_version INTEGER NOT NULL DEFAULT 1,
    c_submitted_at INTEGER NOT NULL DEFAULT 0,
    c_finished_at INTEGER NOT NULL DEFAULT 0,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_first_match_pending IN (0, 1)),
    CHECK (c_attempt >= 0),
    CHECK (c_exchange_cloid = '' OR (length(c_exchange_cloid) = 34 AND substr(c_exchange_cloid, 1, 2) = '0x' AND substr(c_exchange_cloid, 3) NOT GLOB '*[^0-9a-f]*')),
    CHECK (c_owner_type IN ('TARGET', 'OPERATOR', 'EXTERNAL', 'SYSTEM')),
    CHECK (c_owner_id <> ''),
    CHECK (
        c_reject_code IN (
            '',
            'OUT_OF_SESSION',
            'INSUFFICIENT_FUNDS',
            'REDUCE_ONLY',
            'QUANTITY_RULE',
            'NOTIONAL_LIMIT',
            'LEVERAGE_LIMIT',
            'INSTRUMENT_DISABLED',
            'INSTRUMENT_GONE',
            'PRICE_LIMIT',
            'INVALID_SPEC',
            'CROSS_ZERO',
            'ACCOUNT_OWNERSHIP',
            'RISK_RESTRICTED',
            'EXCHANGE_REJECTED',
            'SESSION_CLOSE',
            'PAPER_CLOSED',
            'MANUAL_EXPIRE',
            'UNKNOWN'
        )
    ),
    CHECK (
        (
            c_owner_type = 'TARGET'
            AND c_logical_account_id IS NOT NULL
            AND c_instance_id IS NOT NULL
        )
        OR
        (
            c_owner_type = 'OPERATOR'
            AND c_logical_account_id IS NOT NULL
            AND c_instance_id IS NULL
        )
        OR
        (
            c_owner_type = 'EXTERNAL'
            AND c_instance_id IS NULL
        )
        OR
        (
            c_owner_type = 'SYSTEM'
            AND c_logical_account_id IS NOT NULL
            AND c_instance_id IS NULL
        )
    ),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    FOREIGN KEY (c_space_id, c_logical_account_id)
        REFERENCES t_logical_accounts (c_space_id, c_logical_account_id),
    PRIMARY KEY (c_space_id, c_order_id),
    UNIQUE (c_space_id, c_trading_account_id, c_market_type, c_client_order_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS ux_t_trade_orders_exchange_cloid
ON t_trade_orders (c_space_id, c_trading_account_id, c_exchange_cloid)
WHERE c_exchange_cloid <> '';
CREATE UNIQUE INDEX IF NOT EXISTS uk_trade_orders_exchange_order
ON t_trade_orders (c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_exchange_order_id)
WHERE c_exchange_order_id <> '';
CREATE INDEX IF NOT EXISTS idx_trade_orders_account_state
ON t_trade_orders (c_space_id, c_trading_account_id, c_state, c_mtime);
CREATE INDEX IF NOT EXISTS idx_trade_orders_account_symbol_finished
ON t_trade_orders (c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_finished_at);
CREATE INDEX IF NOT EXISTS idx_trade_orders_account_finished
ON t_trade_orders (c_space_id, c_trading_account_id, c_finished_at);
-- 下单资金检查按提交时间取账户里还没反映到交易所快照的预留。
CREATE INDEX IF NOT EXISTS idx_trade_orders_account_submitted
ON t_trade_orders (c_space_id, c_trading_account_id, c_submitted_at);
-- 管理台按组合列订单：按创建时间倒序分页，不用对组合的全部订单排序。
CREATE INDEX IF NOT EXISTS idx_trade_orders_logical_created
ON t_trade_orders (c_space_id, c_logical_account_id, c_ctime, c_order_id);
-- 成交明细没补齐的订单（观察到的累计成交量和已入账的不一致）：每次同步都查，部分索引不随历史订单增长。
CREATE INDEX IF NOT EXISTS idx_trade_orders_fill_gap
ON t_trade_orders (c_space_id, c_trading_account_id)
WHERE c_observed_filled_quantity != '0' AND c_observed_filled_quantity <> c_filled_quantity;
CREATE INDEX IF NOT EXISTS idx_trade_orders_logical_owner_state
ON t_trade_orders (c_space_id, c_logical_account_id, c_owner_type, c_owner_id, c_state, c_mtime);
CREATE INDEX IF NOT EXISTS idx_trade_orders_logical_state
ON t_trade_orders (c_space_id, c_logical_account_id, c_state);
-- 单币每小时上限：按组合和提交时间范围取策略已提交的子单，再按内部标的 ID 汇总名义金额（查询不带标的条件）。
CREATE INDEX IF NOT EXISTS idx_trade_orders_target_hourly
ON t_trade_orders (c_space_id, c_logical_account_id, c_submitted_at)
WHERE c_owner_type = 'TARGET';
-- 模拟撮合只扫 OPEN 订单，部分索引不随历史订单增长。
CREATE INDEX IF NOT EXISTS idx_trade_orders_paper_open
ON t_trade_orders (c_first_match_pending, c_space_id, c_order_id)
WHERE c_state = 'OPEN';

CREATE TRIGGER IF NOT EXISTS trg_t_trade_orders_mtime
AFTER UPDATE ON t_trade_orders
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_trade_orders
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_order_id = OLD.c_order_id;
END;

CREATE TABLE IF NOT EXISTS t_order_fills (
    c_space_id TEXT NOT NULL,
    c_fill_id TEXT NOT NULL,
    c_exchange_trade_id TEXT NOT NULL,
    c_order_id TEXT NOT NULL,
    c_exchange_order_id TEXT NOT NULL DEFAULT '',
    c_trading_account_id TEXT NOT NULL,
    c_exchange TEXT NOT NULL,
    c_market_type TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_side TEXT NOT NULL,
    c_position_side TEXT NOT NULL DEFAULT '',
    c_price TEXT NOT NULL,
    c_quantity TEXT NOT NULL,
    c_fee TEXT NOT NULL DEFAULT '0',
    c_fee_asset TEXT NOT NULL DEFAULT '',
    c_settlement_asset TEXT NOT NULL DEFAULT '',
    c_realized_pnl TEXT NOT NULL DEFAULT '0',
    c_role TEXT NOT NULL DEFAULT '',
    c_traded_at INTEGER NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_logical_account_id TEXT,
    FOREIGN KEY (c_space_id, c_order_id)
        REFERENCES t_trade_orders (c_space_id, c_order_id),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    UNIQUE (
        c_space_id,
        c_trading_account_id,
        c_market_type,
        c_exchange_symbol,
        c_exchange_trade_id
    ),
    PRIMARY KEY (c_space_id, c_fill_id)
);

CREATE INDEX IF NOT EXISTS idx_order_fills_order_time
ON t_order_fills (c_space_id, c_order_id, c_traded_at);
CREATE INDEX IF NOT EXISTS idx_order_fills_paper_balance_history
ON t_order_fills (c_space_id, c_trading_account_id, c_traded_at, c_fill_id);
-- c_logical_account_id 是成交所属订单的组合账户（订单不属于任何组合时为空），写入成交时从订单带过来；
-- 按组合查成交、汇总收益按这一列过滤，并按成交时间倒序分页。
CREATE INDEX IF NOT EXISTS idx_order_fills_logical_time
ON t_order_fills (c_space_id, c_logical_account_id, c_traded_at, c_fill_id);

-- 被历史订单清理删掉的成交按小时汇总在这里，收益拆解的手续费、已实现盈亏和成交笔数靠它永久保留。
-- 每笔成交只在成交表或这张表之一：清理在删成交的同一个事务里把它们累加进来。
-- c_bucket_time 是成交时间所在整点（毫秒）；c_logical_account_id 为空串表示成交不属于任何组合；
-- 金额是十进制字符串，由程序累加，不用 SQL 求和。
CREATE TABLE IF NOT EXISTS t_order_fill_hourly_summaries (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_bucket_time INTEGER NOT NULL,
    c_logical_account_id TEXT NOT NULL DEFAULT '',
    c_fee_asset TEXT NOT NULL DEFAULT '',
    c_settlement_asset TEXT NOT NULL DEFAULT '',
    c_fee TEXT NOT NULL DEFAULT '0',
    c_realized_pnl TEXT NOT NULL DEFAULT '0',
    c_fill_count INTEGER NOT NULL DEFAULT 0,
    CHECK (c_bucket_time >= 0),
    CHECK (c_fill_count > 0),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (
        c_space_id,
        c_trading_account_id,
        c_bucket_time,
        c_logical_account_id,
        c_fee_asset,
        c_settlement_asset
    )
);

-- 按组合汇总收益（含已移出成员的历史成交）走这条。
CREATE INDEX IF NOT EXISTS idx_order_fill_hourly_summaries_logical
ON t_order_fill_hourly_summaries (c_space_id, c_logical_account_id, c_bucket_time);

-- 标的汇总：持仓来自余额的市场（现货、股票）里每个（执行账户，市场，代码）一行，成交入账的同一个事务里更新，行不删除。
-- 订单与成交按保留期清理之后，受管判断、持仓均价、取不到价时的最近成交价都读这张表，不再从成交历史现算。
-- c_managed：这个标的上有过 TARGET 或 OPERATOR 订单的成交（MooX 买过，目标不再包含时要能卖掉）；置位后不清。
-- c_quantity、c_cost：按每一笔成交（不分订单来源）累计的数量与成本，卖出按当时均价扣成本，数量归零时成本归零。
-- c_last_price：成交时间最晚（同一毫秒取成交号最大）的那笔成交的价格。数量与金额是十进制字符串，由程序计算。
CREATE TABLE IF NOT EXISTS t_account_instrument_summaries (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_market_type TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL DEFAULT '',
    c_managed INTEGER NOT NULL DEFAULT 0,
    c_quantity TEXT NOT NULL DEFAULT '0',
    c_cost TEXT NOT NULL DEFAULT '0',
    c_last_price TEXT NOT NULL,
    c_last_traded_at INTEGER NOT NULL,
    c_last_fill_id TEXT NOT NULL,
    CHECK (c_managed IN (0, 1)),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol)
);

CREATE TABLE IF NOT EXISTS t_trading_positions (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_market_type TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_position_side TEXT NOT NULL,
    c_signed_quantity TEXT NOT NULL DEFAULT '0',
    c_entry_price TEXT NOT NULL DEFAULT '0',
    c_mark_price TEXT NOT NULL DEFAULT '0',
    c_leverage TEXT NOT NULL DEFAULT '0',
    c_margin_mode TEXT NOT NULL DEFAULT '',
    c_used_margin TEXT NOT NULL DEFAULT '0',
    c_liquidation_price TEXT NOT NULL DEFAULT '0',
    c_unrealized_pnl TEXT NOT NULL DEFAULT '0',
    c_realized_pnl TEXT NOT NULL DEFAULT '0',
    c_exchange_updated_at INTEGER NOT NULL DEFAULT 0,
    -- 权威（REST 完整）持仓快照已经覆盖到的时间：时间早于它的迟到成交已包含在快照数量里，不能再叠加
    c_snapshot_covered_until INTEGER NOT NULL DEFAULT 0,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (
        c_space_id,
        c_trading_account_id,
        c_market_type,
        c_exchange_symbol,
        c_position_side
    )
);

CREATE TRIGGER IF NOT EXISTS trg_t_trading_positions_mtime
AFTER UPDATE ON t_trading_positions
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_trading_positions
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id
        AND c_trading_account_id = OLD.c_trading_account_id
        AND c_market_type = OLD.c_market_type
        AND c_exchange_symbol = OLD.c_exchange_symbol
        AND c_position_side = OLD.c_position_side;
END;

-- 被权威（REST 完整）持仓快照确认为空仓而删除的持仓墓碑：保留“快照确认空仓”的覆盖时间，
-- 时间早于它的迟到成交已经体现在空仓里，不能再从零叠加出虚假持仓。
CREATE TABLE IF NOT EXISTS t_trading_position_tombstones (
    c_space_id TEXT NOT NULL,
    c_trading_account_id TEXT NOT NULL,
    c_market_type TEXT NOT NULL,
    c_exchange_symbol TEXT NOT NULL,
    c_position_side TEXT NOT NULL,
    c_covered_until INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (c_space_id, c_trading_account_id)
        REFERENCES t_trading_accounts (c_space_id, c_trading_account_id),
    PRIMARY KEY (
        c_space_id,
        c_trading_account_id,
        c_market_type,
        c_exchange_symbol,
        c_position_side
    )
);
