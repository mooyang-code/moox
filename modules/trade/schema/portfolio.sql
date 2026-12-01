-- 标签：一组组合账户，用于看合计净值和横向对比
CREATE TABLE IF NOT EXISTS t_portfolio_tags (
    c_space_id TEXT NOT NULL,
    c_tag_id TEXT NOT NULL,
    c_name TEXT NOT NULL,
    c_description TEXT NOT NULL DEFAULT '',
    c_color TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_name <> ''),
    UNIQUE (c_space_id, c_name),
    PRIMARY KEY (c_space_id, c_tag_id)
);

CREATE TRIGGER IF NOT EXISTS trg_t_portfolio_tags_mtime
AFTER UPDATE ON t_portfolio_tags
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_portfolio_tags
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_tag_id = OLD.c_tag_id;
END;

-- 标签成员：一个组合账户可以属于多个标签；同一标签内的组合环境与结算币必须相同（写入时校验）
CREATE TABLE IF NOT EXISTS t_portfolio_tag_members (
    c_space_id TEXT NOT NULL,
    c_tag_id TEXT NOT NULL,
    c_logical_account_id TEXT NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    FOREIGN KEY (c_space_id, c_tag_id)
        REFERENCES t_portfolio_tags (c_space_id, c_tag_id)
        ON DELETE CASCADE,
    FOREIGN KEY (c_space_id, c_logical_account_id)
        REFERENCES t_logical_accounts (c_space_id, c_logical_account_id)
        ON DELETE CASCADE,
    PRIMARY KEY (c_space_id, c_tag_id, c_logical_account_id)
);

CREATE INDEX IF NOT EXISTS idx_portfolio_tag_members_logical
ON t_portfolio_tag_members (c_space_id, c_logical_account_id);

-- 资产日报计划
CREATE TABLE IF NOT EXISTS t_portfolio_digest_schedules (
    c_space_id TEXT NOT NULL,
    c_schedule_id TEXT NOT NULL,
    -- SPACE 空间内某个环境的全部组合（c_scope_id 填 PAPER、TESTNET 或 PRODUCTION）、
    -- LOGICAL_ACCOUNT 单个组合、TAG 单个标签
    c_scope_type TEXT NOT NULL,
    c_scope_id TEXT NOT NULL,
    c_enabled INTEGER NOT NULL DEFAULT 1,
    -- IANA 时区与每天发送的时刻 HH:MM
    c_timezone TEXT NOT NULL DEFAULT 'Asia/Shanghai',
    c_send_time TEXT NOT NULL DEFAULT '08:00',
    -- 1 表示只发收益率、回撤等比例，不发金额
    c_redact_amount INTEGER NOT NULL DEFAULT 0,
    -- 最近一次发送成功的日期（按 c_timezone，YYYY-MM-DD），用来保证一天只发一次
    c_last_sent_date TEXT NOT NULL DEFAULT '',
    c_last_error TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_scope_type IN ('SPACE', 'LOGICAL_ACCOUNT', 'TAG')),
    CHECK (c_scope_id <> ''),
    CHECK (c_enabled IN (0, 1)),
    CHECK (c_redact_amount IN (0, 1)),
    CHECK (length(c_send_time) = 5),
    UNIQUE (c_space_id, c_scope_type, c_scope_id),
    PRIMARY KEY (c_space_id, c_schedule_id)
);

CREATE TRIGGER IF NOT EXISTS trg_t_portfolio_digest_schedules_mtime
AFTER UPDATE ON t_portfolio_digest_schedules
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_portfolio_digest_schedules
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_schedule_id = OLD.c_schedule_id;
END;
