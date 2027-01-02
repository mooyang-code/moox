PRAGMA foreign_keys = ON;

-- 审计与运维时间列（c_ctime、c_mtime、c_submitted_at、c_heartbeat_at）统一存 Unix 毫秒整数（INTEGER）；
-- 周期时间列（c_period、c_start_time、c_end_time、c_progress_time）与 Storage 对齐，存 Unix 秒整数。

-- 因子计算任务：一个源数据集和频率，产出一个结果数据集。c_name 直接用作 Storage 结果数据集的名称
CREATE TABLE IF NOT EXISTS t_factor_tasks (
    c_task_id TEXT NOT NULL PRIMARY KEY,
    c_space_id TEXT NOT NULL,
    c_name TEXT NOT NULL,
    c_source_dataset_id TEXT NOT NULL,
    c_freq TEXT NOT NULL,
    c_result_dataset_id TEXT NOT NULL,
    -- 关联的策略实例：独占、永久，写入后不能修改或清空；空串表示还没有关联
    c_bound_instance_id TEXT NOT NULL DEFAULT '',
    c_status TEXT NOT NULL DEFAULT 'pending',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('pending', 'enabled', 'disabled')),
    UNIQUE (c_result_dataset_id),
    UNIQUE (c_space_id, c_name)
);

CREATE INDEX IF NOT EXISTS idx_t_factor_tasks_source ON t_factor_tasks (c_space_id, c_source_dataset_id, c_freq, c_status);

CREATE TRIGGER IF NOT EXISTS trg_t_factor_tasks_mtime
AFTER UPDATE OF c_name, c_source_dataset_id, c_freq, c_result_dataset_id, c_bound_instance_id, c_status ON t_factor_tasks
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_factor_tasks SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_task_id = OLD.c_task_id;
END;

-- 因子分类（例如动量类、波动类）：只是元数据，用于因子库查找与按类展示
CREATE TABLE IF NOT EXISTS t_factor_categories (
    c_category_id TEXT NOT NULL PRIMARY KEY,
    c_name TEXT NOT NULL,
    c_sort_order INTEGER NOT NULL DEFAULT 0,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER))
);

INSERT OR IGNORE INTO t_factor_categories (c_category_id, c_name, c_sort_order)
VALUES ('uncategorized', '未分类', 1000);

CREATE TRIGGER IF NOT EXISTS trg_t_factor_categories_mtime
AFTER UPDATE ON t_factor_categories
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_factor_categories SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_category_id = OLD.c_category_id;
END;

-- 因子定义：只描述算法，与因子任务无关，无运行状态。c_spec 是表达式定义文本（YAML），
-- 因子类型、输入列、输出列与回看由编译 c_spec 派生，不落库
CREATE TABLE IF NOT EXISTS t_factor_defs (
    c_factor_id TEXT NOT NULL PRIMARY KEY,
    c_name TEXT NOT NULL,
    c_category_id TEXT NOT NULL DEFAULT 'uncategorized',
    c_spec TEXT NOT NULL,
    c_spec_hash TEXT NOT NULL,
    c_allow_partial_universe INTEGER NOT NULL DEFAULT 0,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_allow_partial_universe IN (0, 1)),
    FOREIGN KEY (c_category_id) REFERENCES t_factor_categories (c_category_id) ON DELETE RESTRICT
);

CREATE INDEX IF NOT EXISTS idx_t_factor_defs_category ON t_factor_defs (c_category_id);

CREATE TRIGGER IF NOT EXISTS trg_t_factor_defs_mtime
AFTER UPDATE ON t_factor_defs
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_factor_defs SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_factor_id = OLD.c_factor_id;
END;

-- 因子任务成员：定义在某个因子任务中的运行实例，身份是任务内唯一的成员键（因子 ID 加参数段），启停状态属于成员。
-- 固定成员的参数在加成员时写定、之后不变；可变成员的默认参数写在 c_params，策略逐期提交的值记在 t_factor_member_params。
CREATE TABLE IF NOT EXISTS t_factor_task_members (
    c_task_id TEXT NOT NULL,
    c_member_key TEXT NOT NULL,
    c_factor_id TEXT NOT NULL,
    c_kind TEXT NOT NULL,
    c_status TEXT NOT NULL DEFAULT 'disabled',
    -- 固定参数，或可变成员的默认参数：加成员时的完整参数（规范 JSON），之后不变
    c_params TEXT NOT NULL DEFAULT '{}',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_kind IN ('fixed', 'var')),
    CHECK (c_status IN ('enabled', 'disabled')),
    FOREIGN KEY (c_task_id) REFERENCES t_factor_tasks (c_task_id),
    FOREIGN KEY (c_factor_id) REFERENCES t_factor_defs (c_factor_id) ON DELETE RESTRICT,
    PRIMARY KEY (c_task_id, c_member_key)
);

CREATE INDEX IF NOT EXISTS idx_t_factor_task_members_task ON t_factor_task_members (c_task_id, c_status);
CREATE INDEX IF NOT EXISTS idx_t_factor_task_members_factor ON t_factor_task_members (c_factor_id);
-- 同一个任务里同一个因子最多一个可变成员
CREATE UNIQUE INDEX IF NOT EXISTS ux_t_factor_task_members_var
ON t_factor_task_members (c_task_id, c_factor_id)
WHERE c_kind = 'var';

CREATE TRIGGER IF NOT EXISTS trg_t_factor_task_members_mtime
AFTER UPDATE ON t_factor_task_members
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_factor_task_members SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_task_id = OLD.c_task_id AND c_member_key = OLD.c_member_key;
END;

-- 可变成员最近一次被接受的提交：运行状态，不属于配置（目录同步、目录指纹都不看它），只有一格，不保留提交历史。
-- c_params 是各标的最近一次提交的参数（默认值加按标的覆盖的规范 JSON，按标的合并），c_period 是目标期（Unix 秒）
CREATE TABLE IF NOT EXISTS t_factor_member_params (
    c_task_id TEXT NOT NULL,
    c_member_key TEXT NOT NULL,
    c_params TEXT NOT NULL DEFAULT '{}',
    c_period INTEGER NOT NULL DEFAULT 0,
    c_request_id TEXT NOT NULL DEFAULT '',
    c_submitted_at INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    FOREIGN KEY (c_task_id, c_member_key) REFERENCES t_factor_task_members (c_task_id, c_member_key) ON DELETE CASCADE,
    PRIMARY KEY (c_task_id, c_member_key)
);

-- 补算作业：记录异步补算请求的进度与终态，随所属因子任务级联删除，已完结历史由管理端定期清理
CREATE TABLE IF NOT EXISTS t_factor_recalc_jobs (
    c_job_id TEXT NOT NULL PRIMARY KEY,
    c_task_id TEXT NOT NULL,
    c_members_json TEXT NOT NULL DEFAULT '[]',
    c_subjects_json TEXT NOT NULL DEFAULT '[]',
    c_start_time INTEGER NOT NULL,
    c_end_time INTEGER NOT NULL,
    c_status TEXT NOT NULL DEFAULT 'queued',
    c_progress_time INTEGER NOT NULL DEFAULT 0,
    c_error TEXT NOT NULL DEFAULT '',
    -- 按默认参数新补的期次：补算时原行不存在、或原行的 __params 里没有这个成员，只能用默认参数算出来，
    -- 与当时的实时结果不保证一致。规范 JSON：成员键 → [[起始秒, 结束秒], ...]（闭区间，相邻期次合并）
    c_default_filled_json TEXT NOT NULL DEFAULT '{}',
    -- 避让频率（规范写法，如 1m,5m；none 表示不避让）：执行时避开这些频率的策略收线时刻，见 packages/avoidwindow
    c_avoid TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    CHECK (c_end_time > c_start_time),
    FOREIGN KEY (c_task_id) REFERENCES t_factor_tasks (c_task_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_t_factor_recalc_jobs_status ON t_factor_recalc_jobs (c_status, c_mtime);
CREATE INDEX IF NOT EXISTS idx_t_factor_recalc_jobs_task_ctime ON t_factor_recalc_jobs (c_task_id, c_ctime);

CREATE TRIGGER IF NOT EXISTS trg_t_factor_recalc_jobs_mtime
AFTER UPDATE ON t_factor_recalc_jobs
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_factor_recalc_jobs SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_job_id = OLD.c_job_id;
END;

-- 自定义算子（wasm UDF）：名称指向当前启用的版本，空串表示还没有启用
CREATE TABLE IF NOT EXISTS t_factor_udfs (
    c_name TEXT NOT NULL PRIMARY KEY,
    c_active_hash TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER))
);

CREATE TRIGGER IF NOT EXISTS trg_t_factor_udfs_mtime
AFTER UPDATE ON t_factor_udfs
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_factor_udfs SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_name = OLD.c_name;
END;

-- 自定义算子的版本：不可变，主键是 wasm 字节的 sha256；c_manifest 含说明与示例（可随重复上传更新），
-- c_source_ref 是私有仓库与提交号，c_report 是服务端一致性测试报告
CREATE TABLE IF NOT EXISTS t_factor_udf_versions (
    c_hash TEXT NOT NULL PRIMARY KEY,
    c_name TEXT NOT NULL,
    c_manifest TEXT NOT NULL,
    c_wasm BLOB NOT NULL,
    c_source_ref TEXT NOT NULL,
    c_sdk_version TEXT NOT NULL,
    c_toolchain TEXT NOT NULL,
    c_report TEXT NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    FOREIGN KEY (c_name) REFERENCES t_factor_udfs (c_name) ON DELETE RESTRICT
);

CREATE INDEX IF NOT EXISTS idx_t_factor_udf_versions_name ON t_factor_udf_versions (c_name, c_ctime);

-- 最近一次被接受的引擎心跳（单行）：引擎租约只有 45 秒，离线告警按最近心跳判断；
-- 落库后管理端重启也能判定“引擎一直没回来”
CREATE TABLE IF NOT EXISTS t_factor_engine_heartbeat (
    c_id INTEGER NOT NULL PRIMARY KEY,
    c_engine_id TEXT NOT NULL,
    c_boot_id TEXT NOT NULL DEFAULT '',
    c_heartbeat_at INTEGER NOT NULL,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_id = 1)
);

-- 最近一次从 Collector 取到的“历史补齐中”的（空间、数据集、频率）：每次取到后整表替换，
-- 管理端重启、Collector 暂时不通时沿用，从没取到过按没有补齐
CREATE TABLE IF NOT EXISTS t_factor_history_seeds (
    c_space_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_freq TEXT NOT NULL,
    c_released_bars INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (c_space_id, c_dataset_id, c_freq)
);
