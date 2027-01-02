-- 风控设置：组合 ID 为空串的行是空间默认，其余是组合对单条规则和单个上限字段的覆盖。空串对应不到组合，所以不建外键
CREATE TABLE IF NOT EXISTS t_risk_settings (
    c_space_id TEXT NOT NULL,
    c_logical_account_id TEXT NOT NULL DEFAULT '',
    -- 键是规则名，值是 {enabled, limit, action, reduce_ratio}；没有的键表示跟随空间默认
    c_rules_json TEXT NOT NULL DEFAULT '{}',
    -- 下单前上限：max_symbol_weight、max_gross_weight、max_leverage、hourly_cap_spot、hourly_cap_swap；
    -- 组合覆盖里没有的字段跟随空间默认
    c_limits_json TEXT NOT NULL DEFAULT '{}',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (json_valid(c_rules_json)),
    CHECK (json_type(c_rules_json) = 'object'),
    CHECK (json_valid(c_limits_json)),
    CHECK (json_type(c_limits_json) = 'object'),
    PRIMARY KEY (c_space_id, c_logical_account_id)
);

CREATE TRIGGER IF NOT EXISTS trg_t_risk_settings_mtime
AFTER UPDATE ON t_risk_settings
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_risk_settings
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_logical_account_id = OLD.c_logical_account_id;
END;

-- 风控触发记录：未解除且动作不是 ALERT 的记录表示组合处于限制开仓
CREATE TABLE IF NOT EXISTS t_risk_events (
    c_space_id TEXT NOT NULL,
    c_event_id TEXT NOT NULL,
    c_logical_account_id TEXT NOT NULL,
    c_rule TEXT NOT NULL,
    -- 实际采取的动作；估值降级时 PAUSE_FLATTEN 会记成 PAUSE
    c_action TEXT NOT NULL,
    -- 触发时的上限（保证金规则是阈值）与读数
    c_limit TEXT NOT NULL,
    c_observed TEXT NOT NULL,
    -- 计算依据：当日规则是起点的时刻与权益，回撤规则是最高点的时刻与权益；另有其后的净流入、触发时权益。
    -- 保证金规则按账户快照判断，没有这些依据，记 0 和空串
    c_base_time INTEGER NOT NULL,
    c_base_equity TEXT NOT NULL,
    c_net_cashflow TEXT NOT NULL,
    c_equity TEXT NOT NULL,
    -- 触发时有持仓取不到价（当日零点时没有）
    c_degraded INTEGER NOT NULL DEFAULT 0,
    c_triggered_at INTEGER NOT NULL,
    c_released_at INTEGER,
    -- USER 人工解除、DAY_ROLL 跨日自动结束、SETTINGS 改设置后结束；未解除为空
    c_release_source TEXT NOT NULL DEFAULT '',
    c_release_note TEXT NOT NULL DEFAULT '',
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_rule IN ('daily_loss_ratio', 'daily_loss_amount', 'drawdown', 'margin_ratio', 'unified_mmr')),
    CHECK (c_action IN ('ALERT', 'PAUSE', 'PAUSE_REDUCE', 'PAUSE_FLATTEN')),
    CHECK (c_degraded IN (0, 1)),
    CHECK (c_triggered_at > 0),
    CHECK (c_released_at IS NULL OR c_released_at > 0),
    CHECK (c_release_source IN ('', 'USER', 'DAY_ROLL', 'SETTINGS')),
    CHECK ((c_released_at IS NULL) = (c_release_source = '')),
    FOREIGN KEY (c_space_id, c_logical_account_id)
        REFERENCES t_logical_accounts (c_space_id, c_logical_account_id),
    PRIMARY KEY (c_space_id, c_event_id)
);

-- 同一组合同一规则最多一条未解除的记录
CREATE UNIQUE INDEX IF NOT EXISTS ux_t_risk_events_active
ON t_risk_events (c_space_id, c_logical_account_id, c_rule)
WHERE c_released_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_t_risk_events_account
ON t_risk_events (c_space_id, c_logical_account_id, c_triggered_at);

CREATE TRIGGER IF NOT EXISTS trg_t_risk_events_mtime
AFTER UPDATE ON t_risk_events
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_risk_events
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_event_id = OLD.c_event_id;
END;

-- 全部组合风控：同一空间、同一环境、同一结算币的组合分桶合计，只有当日亏损比例与金额两条规则
CREATE TABLE IF NOT EXISTS t_risk_total_settings (
    c_space_id TEXT NOT NULL,
    c_environment TEXT NOT NULL,
    c_settlement_asset TEXT NOT NULL,
    c_rules_json TEXT NOT NULL DEFAULT '{}',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_environment IN ('PAPER', 'TESTNET', 'PRODUCTION')),
    CHECK (c_settlement_asset <> '' AND c_settlement_asset = upper(trim(c_settlement_asset))),
    CHECK (json_valid(c_rules_json)),
    CHECK (json_type(c_rules_json) = 'object'),
    PRIMARY KEY (c_space_id, c_environment, c_settlement_asset)
);

CREATE TRIGGER IF NOT EXISTS trg_t_risk_total_settings_mtime
AFTER UPDATE ON t_risk_total_settings
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_risk_total_settings
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id
        AND c_environment = OLD.c_environment
        AND c_settlement_asset = OLD.c_settlement_asset;
END;

-- 全部组合的触发记录：未解除且动作不是 ALERT 的记录让同一空间、环境、结算币的全部组合限制开仓
CREATE TABLE IF NOT EXISTS t_risk_total_events (
    c_space_id TEXT NOT NULL,
    c_event_id TEXT NOT NULL,
    c_environment TEXT NOT NULL,
    c_settlement_asset TEXT NOT NULL,
    c_rule TEXT NOT NULL,
    -- 实际采取的动作；估值降级时 PAUSE_FLATTEN 会记成 PAUSE
    c_action TEXT NOT NULL,
    c_limit TEXT NOT NULL,
    c_observed TEXT NOT NULL,
    -- 起算时刻（当日零点或解除时刻）、起点权益合计、其后的净流入、触发时权益合计，单位是该分桶的结算币
    c_base_time INTEGER NOT NULL,
    c_base_equity TEXT NOT NULL,
    c_net_cashflow TEXT NOT NULL,
    c_equity TEXT NOT NULL,
    c_degraded INTEGER NOT NULL DEFAULT 0,
    c_triggered_at INTEGER NOT NULL,
    c_released_at INTEGER,
    -- USER 人工解除、DAY_ROLL 跨日自动结束、SETTINGS 改设置后结束；未解除为空
    c_release_source TEXT NOT NULL DEFAULT '',
    c_release_note TEXT NOT NULL DEFAULT '',
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_environment IN ('PAPER', 'TESTNET', 'PRODUCTION')),
    CHECK (c_settlement_asset <> '' AND c_settlement_asset = upper(trim(c_settlement_asset))),
    CHECK (c_rule IN ('daily_loss_ratio', 'daily_loss_amount')),
    CHECK (c_action IN ('ALERT', 'PAUSE', 'PAUSE_FLATTEN')),
    CHECK (c_degraded IN (0, 1)),
    CHECK (c_triggered_at > 0),
    CHECK (c_released_at IS NULL OR c_released_at > 0),
    CHECK (c_release_source IN ('', 'USER', 'DAY_ROLL', 'SETTINGS')),
    CHECK ((c_released_at IS NULL) = (c_release_source = '')),
    PRIMARY KEY (c_space_id, c_event_id)
);

-- 同一空间、环境、结算币、规则最多一条未解除的记录
CREATE UNIQUE INDEX IF NOT EXISTS ux_t_risk_total_events_active
ON t_risk_total_events (c_space_id, c_environment, c_settlement_asset, c_rule)
WHERE c_released_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_t_risk_total_events_scope
ON t_risk_total_events (c_space_id, c_environment, c_settlement_asset, c_triggered_at);

CREATE TRIGGER IF NOT EXISTS trg_t_risk_total_events_mtime
AFTER UPDATE ON t_risk_total_events
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_risk_total_events
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_event_id = OLD.c_event_id;
END;
