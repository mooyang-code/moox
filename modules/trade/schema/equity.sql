CREATE TABLE IF NOT EXISTS t_logical_account_equity_points (
    c_space_id TEXT NOT NULL,
    c_logical_account_id TEXT NOT NULL,
    c_bucket_time INTEGER NOT NULL,
    c_equity TEXT NOT NULL,
    c_available_funds TEXT NOT NULL,
    c_used_margin TEXT NOT NULL,
    c_unrealized_pnl TEXT,
    c_source_time INTEGER NOT NULL,
    -- 这一分钟有持仓取不到价、按 0 或最近一笔成交价估值时为 1（用不超龄的最后已知价顶上的不算）
    c_degraded INTEGER NOT NULL DEFAULT 0,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_degraded IN (0, 1)),
    FOREIGN KEY (c_space_id, c_logical_account_id)
        REFERENCES t_logical_accounts (c_space_id, c_logical_account_id),
    PRIMARY KEY (c_space_id, c_logical_account_id, c_bucket_time)
);

CREATE INDEX IF NOT EXISTS idx_logical_account_equity_points_bucket_time ON t_logical_account_equity_points (c_bucket_time);

CREATE TRIGGER IF NOT EXISTS trg_t_logical_account_equity_points_mtime
AFTER UPDATE ON t_logical_account_equity_points
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_logical_account_equity_points
    SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id
        AND c_logical_account_id = OLD.c_logical_account_id
        AND c_bucket_time = OLD.c_bucket_time;
END;
