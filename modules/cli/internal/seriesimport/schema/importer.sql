-- 导入任务的断点：每个 (任务, 文件, 目标) 记录已经写完的批数。
-- 整段替换天然幂等，断点只用来跳过已经写完的批，重跑不会重复写。
CREATE TABLE IF NOT EXISTS t_import_checkpoints (
    c_job_id TEXT NOT NULL,
    c_file TEXT NOT NULL,
    c_target TEXT NOT NULL,
    c_batches_done INTEGER NOT NULL DEFAULT 0,
    c_rows_done INTEGER NOT NULL DEFAULT 0,
    c_status TEXT NOT NULL DEFAULT 'running',
    c_error TEXT NOT NULL DEFAULT '',
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('running', 'done', 'failed')),
    PRIMARY KEY (c_job_id, c_file, c_target)
);

CREATE TRIGGER IF NOT EXISTS trg_t_import_checkpoints_mtime
AFTER UPDATE ON t_import_checkpoints
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_import_checkpoints SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_job_id = OLD.c_job_id AND c_file = OLD.c_file AND c_target = OLD.c_target;
END;
