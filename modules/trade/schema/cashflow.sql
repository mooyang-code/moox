-- 组合账户的现金流：受管权益发生变化、但不是策略盈亏的那部分金额
CREATE TABLE IF NOT EXISTS t_cashflows (
    c_space_id TEXT NOT NULL,
    c_cashflow_id TEXT NOT NULL,
    -- 落库时所属的组合账户；组合净值只按这一列取，成员之后被移出也不影响历史
    c_logical_account_id TEXT NOT NULL,
    -- 相关的执行账户；资金设置变更与组合级手工补录为空串
    c_trading_account_id TEXT NOT NULL DEFAULT '',
    -- MEMBER_JOIN 成员加入、MEMBER_LEAVE 成员移出、MEMBER_ENABLE 成员启用、MEMBER_DISABLE 成员停用、
    -- SETTINGS_ADJUST 资金设置变更、MANUAL 手工补录、
    -- EXCHANGE_DEPOSIT 充值、EXCHANGE_WITHDRAW 提现、EXCHANGE_TRANSFER 跨出受管钱包的划转、JUMP_SUSPECT 权益跳变待核对
    c_source TEXT NOT NULL,
    -- 发生变动的资产与带符号数量；结构性来源填结算币与折算值
    c_asset TEXT NOT NULL,
    c_amount TEXT NOT NULL,
    -- 按发生时刻折成结算币的带符号金额：转入为正，转出为负
    c_value TEXT NOT NULL,
    -- SETTLEMENT_PARITY 结算币一比一、SNAPSHOT 按余额快照估值、EXCHANGE_KLINE 发生时刻的交易所 K 线、
    -- CURRENT_FALLBACK 取不到历史价时用当前价、MANUAL_INPUT 手工填写
    c_valuation_source TEXT NOT NULL,
    -- 交易所流水号，用于去重；非交易所来源为空串
    c_exchange_ref_id TEXT NOT NULL DEFAULT '',
    c_occurred_at INTEGER NOT NULL,
    -- CONFIRMED 计入净值、PENDING_REVIEW 待人工核对（不计入）、IGNORED 已忽略（不计入）
    c_status TEXT NOT NULL DEFAULT 'CONFIRMED',
    c_note TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_source IN (
        'MEMBER_JOIN', 'MEMBER_LEAVE', 'MEMBER_ENABLE', 'MEMBER_DISABLE', 'SETTINGS_ADJUST', 'MANUAL',
        'EXCHANGE_DEPOSIT', 'EXCHANGE_WITHDRAW', 'EXCHANGE_TRANSFER', 'JUMP_SUSPECT'
    )),
    CHECK (c_asset <> '' AND c_amount <> '' AND c_value <> ''),
    CHECK (c_valuation_source IN ('SETTLEMENT_PARITY', 'SNAPSHOT', 'EXCHANGE_KLINE', 'CURRENT_FALLBACK', 'MANUAL_INPUT')),
    CHECK (c_occurred_at > 0),
    CHECK (c_status IN ('CONFIRMED', 'PENDING_REVIEW', 'IGNORED')),
    FOREIGN KEY (c_space_id, c_logical_account_id)
        REFERENCES t_logical_accounts (c_space_id, c_logical_account_id),
    PRIMARY KEY (c_space_id, c_cashflow_id)
);

CREATE INDEX IF NOT EXISTS idx_cashflows_logical_time
ON t_cashflows (c_space_id, c_logical_account_id, c_occurred_at);
CREATE UNIQUE INDEX IF NOT EXISTS uk_cashflows_exchange_ref
ON t_cashflows (c_space_id, c_trading_account_id, c_source, c_exchange_ref_id)
WHERE c_exchange_ref_id <> '';

CREATE TRIGGER IF NOT EXISTS trg_t_cashflows_mtime
AFTER UPDATE ON t_cashflows
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_cashflows
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_cashflow_id = OLD.c_cashflow_id;
END;
