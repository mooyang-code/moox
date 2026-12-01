PRAGMA foreign_keys = ON;

-- 时间列除 t_collector_series_timeline.c_effective_from 与 t_collector_resample_snapshots.c_effective_from（与 Storage 对齐的 Unix 秒）外，
-- 包括 t_collector_history_seeds.c_effective_from 在内均统一存 Unix 毫秒整数（INTEGER）。

-- c_ingest 是 K 线任务的采集方式：stream（collector-stream 接收推送，补采走它的本地执行端）、
-- scf（云函数定时拉取，补采走云函数）、local（collector-stream 本地定时拉取与补采）；合成任务为空。
CREATE TABLE IF NOT EXISTS t_collector_tasks (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_space_id TEXT NOT NULL DEFAULT '',
    c_task_id TEXT NOT NULL,
    c_task_name TEXT NOT NULL,
    c_description TEXT NOT NULL DEFAULT '',
    c_data_type TEXT NOT NULL DEFAULT '',
    c_ingest TEXT NOT NULL DEFAULT '',
    c_definition_hash TEXT NOT NULL DEFAULT '',
    c_collect_params TEXT NOT NULL DEFAULT '{}',
    c_enabled INTEGER NOT NULL DEFAULT 1,
    c_creator TEXT NOT NULL DEFAULT '',
    c_prepare_state TEXT NOT NULL DEFAULT 'ready',
    c_last_error TEXT NOT NULL DEFAULT '',
    c_result_dataset_id TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_ingest IN ('', 'stream', 'scf', 'local')),
    CHECK ((c_data_type = 'kline') = (c_ingest <> ''))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_collector_tasks_space_task ON t_collector_tasks (c_space_id, c_task_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_collector_tasks_space_name ON t_collector_tasks (c_space_id, c_task_name);
CREATE UNIQUE INDEX IF NOT EXISTS idx_collector_tasks_definition
ON t_collector_tasks (c_space_id, c_definition_hash)
WHERE c_definition_hash <> '';
CREATE INDEX IF NOT EXISTS idx_collector_tasks_type ON t_collector_tasks (c_data_type);
CREATE INDEX IF NOT EXISTS idx_collector_tasks_enabled ON t_collector_tasks (c_enabled);
CREATE INDEX IF NOT EXISTS idx_collector_tasks_prepare ON t_collector_tasks (c_data_type, c_prepare_state, c_enabled);
CREATE UNIQUE INDEX IF NOT EXISTS idx_collector_tasks_result
ON t_collector_tasks (c_space_id, c_result_dataset_id)
WHERE c_result_dataset_id <> '';

CREATE TRIGGER IF NOT EXISTS trg_t_collector_tasks_mtime
AFTER UPDATE ON t_collector_tasks
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_tasks SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

CREATE TABLE IF NOT EXISTS t_collector_task_tags (
    c_space_id TEXT NOT NULL,
    c_task_id TEXT NOT NULL,
    c_tag_id TEXT NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    FOREIGN KEY (c_space_id, c_task_id) REFERENCES t_collector_tasks (c_space_id, c_task_id) ON DELETE CASCADE,
    PRIMARY KEY (c_space_id, c_task_id, c_tag_id)
);

CREATE INDEX IF NOT EXISTS idx_collector_task_tags_tag ON t_collector_task_tags (c_space_id, c_tag_id);

-- 采集计划：每个空间同一时间最多一份未生效的计划，通常几分钟内生效；最近一份已生效的计划即已生效状态
-- （每个数据集可能还带未过窗口的旧份）。一份计划生效时删掉同空间更早的已生效计划，表里每个空间至多两份。
CREATE TABLE IF NOT EXISTS t_collector_fetch_plans (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_space_id TEXT NOT NULL,
    c_status TEXT NOT NULL DEFAULT 'pending',
    c_plan TEXT NOT NULL,
    c_progress TEXT NOT NULL DEFAULT '{}',
    c_last_error TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('pending', 'applying', 'applied'))
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_t_collector_fetch_plans_open
ON t_collector_fetch_plans (c_space_id)
WHERE c_status <> 'applied';
CREATE INDEX IF NOT EXISTS idx_t_collector_fetch_plans_space ON t_collector_fetch_plans (c_space_id, c_id);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_fetch_plans_mtime
AFTER UPDATE ON t_collector_fetch_plans
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_fetch_plans SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

-- 标的时间线：一个采集数据集的一个频率从 c_effective_from（K 线开始时间，Unix 秒）起应有的序列。
-- c_series 是登记给 Storage 的那份序列（标的加序列标签）；'[]' 表示从这一刻起不再采集。
-- 行与采集计划记录在同一个事务里写入：序列变化的行在 Storage 确认登记之后，停止行在计划建立时。
-- 按写入先后（c_id）重放：一段的结束时间是同一数据集同一频率后一行的生效点；同一生效点后写的覆盖先写的；
-- 重新登记时整个空间的行一起删除。合成目标数据集不在这张表里。
CREATE TABLE IF NOT EXISTS t_collector_series_timeline (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_space_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_frequency TEXT NOT NULL,
    c_effective_from INTEGER NOT NULL,
    c_series_hash TEXT NOT NULL DEFAULT '',
    c_series TEXT NOT NULL DEFAULT '[]',
    c_lateness_s INTEGER NOT NULL DEFAULT 0,
    c_output_fields TEXT NOT NULL DEFAULT '[]',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    UNIQUE (c_space_id, c_dataset_id, c_frequency, c_effective_from)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_series_timeline_space ON t_collector_series_timeline (c_space_id, c_id);

-- 空间的手工采集暂停开关：暂停期间 Collector 不对账、不推进补采，并已停用该空间的 SCF 定时器；重启后保持。
-- 模块级的系统暂停保存在 lifecycle.json，不落这张表；空间是否暂停等于“手工开关为 1，或模块阶段不是运行”。
CREATE TABLE IF NOT EXISTS t_collector_fetch_plan_pauses (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_space_id TEXT NOT NULL,
    c_paused INTEGER NOT NULL DEFAULT 0,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_paused IN (0, 1)),
    UNIQUE (c_space_id)
);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_fetch_plan_pauses_mtime
AFTER UPDATE ON t_collector_fetch_plan_pauses
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_fetch_plan_pauses SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

-- K 线补采作业：一个作业拆成若干（数据集、标的、时间段）分块。
-- c_dataset_id、c_frequency、c_subject_id 为空表示全部；c_kind 取 gap（按缺口）、force（整段重拉）。
CREATE TABLE IF NOT EXISTS t_collector_kline_backfill_jobs (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_job_id TEXT NOT NULL,
    c_space_id TEXT NOT NULL,
    c_source TEXT NOT NULL DEFAULT 'manual',
    c_kind TEXT NOT NULL DEFAULT 'gap',
    c_dataset_id TEXT NOT NULL DEFAULT '',
    c_frequency TEXT NOT NULL DEFAULT '',
    c_subject_id TEXT NOT NULL DEFAULT '',
    c_from INTEGER NOT NULL,
    c_to INTEGER NOT NULL,
    c_advance_watermark INTEGER NOT NULL DEFAULT 0,
    -- 避让频率：规范写法（如 1m,5m；none 不避让）、auto（按正在运行的策略现算）或空（豁免），见 packages/avoidwin
    c_avoid TEXT NOT NULL DEFAULT '',
    c_status TEXT NOT NULL DEFAULT 'queued',
    c_last_error TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_source IN ('manual', 'auto', 'seed', 'close_refetch', 'catchup')),
    CHECK (c_kind IN ('gap', 'force')),
    CHECK (c_status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    UNIQUE (c_job_id)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_kline_backfill_jobs_space ON t_collector_kline_backfill_jobs (c_space_id, c_status);
CREATE INDEX IF NOT EXISTS idx_t_collector_kline_backfill_jobs_dataset
ON t_collector_kline_backfill_jobs (c_space_id, c_dataset_id, c_frequency);
CREATE INDEX IF NOT EXISTS idx_t_collector_kline_backfill_jobs_source
ON t_collector_kline_backfill_jobs (c_space_id, c_source, c_ctime);
CREATE INDEX IF NOT EXISTS idx_t_collector_kline_backfill_jobs_retention
ON t_collector_kline_backfill_jobs (c_space_id, c_mtime);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_kline_backfill_jobs_mtime
AFTER UPDATE ON t_collector_kline_backfill_jobs
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_kline_backfill_jobs SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

-- c_missing 是上一次执行后复查仍缺的 K 线（规范化区间串）：连续两次一致才确认是行情源没有。
CREATE TABLE IF NOT EXISTS t_collector_kline_backfill_chunks (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_job_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_frequency TEXT NOT NULL,
    c_subject_id TEXT NOT NULL,
    c_from INTEGER NOT NULL,
    c_to INTEGER NOT NULL,
    c_chunk_id TEXT NOT NULL,
    c_status TEXT NOT NULL DEFAULT 'queued',
    c_attempts INTEGER NOT NULL DEFAULT 0,
    c_rows INTEGER NOT NULL DEFAULT 0,
    c_missing TEXT NOT NULL DEFAULT '',
    c_started_at INTEGER,
    c_latest_end_at INTEGER,
    c_last_error TEXT NOT NULL DEFAULT '',
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    FOREIGN KEY (c_job_id) REFERENCES t_collector_kline_backfill_jobs (c_job_id) ON DELETE CASCADE,
    UNIQUE (c_job_id, c_dataset_id, c_frequency, c_subject_id, c_from)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_kline_backfill_chunks_job ON t_collector_kline_backfill_chunks (c_job_id, c_status);
CREATE INDEX IF NOT EXISTS idx_t_collector_kline_backfill_chunks_status ON t_collector_kline_backfill_chunks (c_status, c_mtime);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_kline_backfill_chunks_mtime
AFTER UPDATE ON t_collector_kline_backfill_chunks
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_kline_backfill_chunks SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

-- 已确认“行情源没有”的 K 线：补采成功后复查仍缺且结果一致的连续区间，检查与补采都扣除。
CREATE TABLE IF NOT EXISTS t_collector_source_absences (
    c_space_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_frequency TEXT NOT NULL,
    c_subject_id TEXT NOT NULL,
    c_from INTEGER NOT NULL,
    c_to INTEGER NOT NULL,
    c_bars INTEGER NOT NULL DEFAULT 0,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    PRIMARY KEY (c_space_id, c_dataset_id, c_frequency, c_subject_id, c_from)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_source_absences_to
ON t_collector_source_absences (c_space_id, c_dataset_id, c_to);

-- 数据集首次接入时的历史补齐：补齐期间读这个数据集的因子不计算、策略不求值。
-- c_status 取 preparing（还在拼作业）、running、done、skipped（用户手动放行）、failed（拼作业连续失败，已放行下游）；c_job_ids 是补齐作业的 ID（JSON 数组）。
CREATE TABLE IF NOT EXISTS t_collector_history_seeds (
    c_space_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_frequency TEXT NOT NULL,
    c_status TEXT NOT NULL,
    c_target_from INTEGER NOT NULL,
    c_effective_from INTEGER NOT NULL,
    c_job_ids TEXT NOT NULL DEFAULT '[]',
    c_retried INTEGER NOT NULL DEFAULT 0,
    c_note TEXT NOT NULL DEFAULT '',
    c_started_at INTEGER NOT NULL,
    c_finished_at INTEGER,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('preparing', 'running', 'done', 'skipped', 'failed')),
    PRIMARY KEY (c_space_id, c_dataset_id, c_frequency)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_history_seeds_status ON t_collector_history_seeds (c_space_id, c_status);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_history_seeds_mtime
AFTER UPDATE ON t_collector_history_seeds
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_history_seeds SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_dataset_id = OLD.c_dataset_id AND c_frequency = OLD.c_frequency;
END;

-- 自动补采的扫描水位：已扫描到哪个时间点。
CREATE TABLE IF NOT EXISTS t_collector_backfill_watermarks (
    c_space_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_frequency TEXT NOT NULL,
    c_scanned_until INTEGER NOT NULL,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    PRIMARY KEY (c_space_id, c_dataset_id, c_frequency)
);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_backfill_watermarks_mtime
AFTER UPDATE ON t_collector_backfill_watermarks
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_backfill_watermarks SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_dataset_id = OLD.c_dataset_id AND c_frequency = OLD.c_frequency;
END;

-- collector-stream 实例的心跳与已应用的计划：c_applied_plan_id 是已应用的计划记录 ID，c_status 是连接状态；
-- 同一空间只部署一个实例，一空间一行，不设租约与写权限到期。
CREATE TABLE IF NOT EXISTS t_collector_stream_workers (
    c_space_id TEXT NOT NULL,
    c_instance_id TEXT NOT NULL,
    c_applied_plan_id INTEGER NOT NULL DEFAULT 0,
    c_status TEXT NOT NULL DEFAULT '{}',
    c_heartbeat_at INTEGER NOT NULL,
    PRIMARY KEY (c_space_id)
);

-- 采集名单排除：叠加在标签成员之上，只作用于采集计划（标签成员与标的属性照常同步）；
-- c_market_type 为空表示该空间所有市场，c_expires_at 为空表示不过期，到期后自动失效。
CREATE TABLE IF NOT EXISTS t_collector_subject_exclusions (
    c_space_id TEXT NOT NULL,
    c_subject_id TEXT NOT NULL,
    c_market_type TEXT NOT NULL DEFAULT '',
    c_reason TEXT NOT NULL DEFAULT '',
    c_caller TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_expires_at INTEGER,
    PRIMARY KEY (c_space_id, c_subject_id, c_market_type)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_subject_exclusions_expires
ON t_collector_subject_exclusions (c_expires_at)
WHERE c_expires_at IS NOT NULL;

-- 标签的标的同步运行状态：同步任务何时跑、结果如何只属于 Collector，不放进 Storage 的标签。
-- 调度判断读这张表；Monitor 与管理台经 ListTagSyncStatus 读取。
CREATE TABLE IF NOT EXISTS t_collector_tag_sync_runs (
    c_space_id TEXT NOT NULL,
    c_tag_id TEXT NOT NULL,
    c_last_run_at INTEGER NOT NULL,
    c_last_status TEXT NOT NULL,
    c_last_error TEXT NOT NULL DEFAULT '',
    c_last_success_at INTEGER,
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_last_status IN ('success', 'failed')),
    PRIMARY KEY (c_space_id, c_tag_id)
);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_tag_sync_runs_mtime
AFTER UPDATE ON t_collector_tag_sync_runs
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_tag_sync_runs SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)
    WHERE c_space_id = OLD.c_space_id AND c_tag_id = OLD.c_tag_id;
END;

-- 合成目标数据集的标的快照（按生效点追加）：一个目标桶落在哪份快照内，用周期提交写入；
-- 生效点之前的桶和快照之外的标的用普通写入。c_effective_from 是 Unix 秒，等于 Storage 登记的生效点。
CREATE TABLE IF NOT EXISTS t_collector_resample_snapshots (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_space_id TEXT NOT NULL,
    c_task_id TEXT NOT NULL,
    c_effective_from INTEGER NOT NULL,
    c_series_hash TEXT NOT NULL,
    c_subjects TEXT NOT NULL DEFAULT '[]',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    UNIQUE (c_space_id, c_task_id, c_effective_from)
);

-- 历史合成作业：范围 [c_start, c_end) 按目标桶推进，c_next_bucket 是游标，进程重启后从游标继续。
-- c_origin 取 manual（CLI、控制台）或 source_backfill（源数据补采完成后触发）；c_not_before 之前不开始。
CREATE TABLE IF NOT EXISTS t_collector_resample_jobs (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_job_id TEXT NOT NULL,
    c_space_id TEXT NOT NULL,
    c_task_id TEXT NOT NULL,
    c_request_id TEXT NOT NULL,
    c_origin TEXT NOT NULL DEFAULT 'manual',
    c_subjects TEXT NOT NULL DEFAULT '[]',
    c_start INTEGER NOT NULL,
    c_end INTEGER NOT NULL,
    c_next_bucket INTEGER NOT NULL,
    c_not_before INTEGER NOT NULL DEFAULT 0,
    c_status TEXT NOT NULL DEFAULT 'queued',
    c_total_buckets INTEGER NOT NULL DEFAULT 0,
    c_done_buckets INTEGER NOT NULL DEFAULT 0,
    c_written INTEGER NOT NULL DEFAULT 0,
    c_skipped INTEGER NOT NULL DEFAULT 0,
    c_skipped_samples TEXT NOT NULL DEFAULT '[]',
    c_last_error TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_origin IN ('manual', 'source_backfill')),
    CHECK (c_status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    UNIQUE (c_job_id),
    UNIQUE (c_space_id, c_task_id, c_request_id)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_resample_jobs_task ON t_collector_resample_jobs (c_space_id, c_task_id, c_status);
CREATE INDEX IF NOT EXISTS idx_t_collector_resample_jobs_status ON t_collector_resample_jobs (c_status, c_id);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_resample_jobs_mtime
AFTER UPDATE ON t_collector_resample_jobs
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_resample_jobs SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

-- 补写通知：补采分块读回确认成功（以及合成在周期结束后的补写）时，与状态更新在同一事务里记录。
-- 发布协程按（空间、数据集、频率、来源、作业）合并成批，c_batch_id 为空表示还没有成批。
CREATE TABLE IF NOT EXISTS t_collector_backfill_notices (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_space_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_frequency TEXT NOT NULL,
    c_subject_id TEXT NOT NULL,
    c_start INTEGER NOT NULL,
    c_end INTEGER NOT NULL,
    c_origin TEXT NOT NULL,
    c_job_id TEXT NOT NULL DEFAULT '',
    c_batch_id TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER))
);

CREATE INDEX IF NOT EXISTS idx_t_collector_backfill_notices_batch ON t_collector_backfill_notices (c_batch_id, c_id);
CREATE INDEX IF NOT EXISTS idx_t_collector_backfill_notices_space ON t_collector_backfill_notices (c_space_id, c_dataset_id);
CREATE INDEX IF NOT EXISTS idx_t_collector_backfill_notices_ctime ON t_collector_backfill_notices (c_ctime);

-- Collector 本地事件发件箱：事件成批后与通知的封存在同一事务里写入，发布协程推送到 JetStream，
-- 以 c_event_id 作为 Msg-Id 去重；发布成功才标记 c_published。
-- c_published：0 待发布，1 已发布，2 死信（事件无法解码，不再发布，上报关注项等人工处理）。
CREATE TABLE IF NOT EXISTS t_collector_event_outbox (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_event_id TEXT NOT NULL,
    c_space_id TEXT NOT NULL,
    c_event_name TEXT NOT NULL,
    c_subject_token TEXT NOT NULL,
    c_payload BLOB NOT NULL,
    c_published INTEGER NOT NULL DEFAULT 0,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    UNIQUE (c_event_id)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_event_outbox_pending ON t_collector_event_outbox (c_published, c_id);
CREATE INDEX IF NOT EXISTS idx_t_collector_event_outbox_ctime ON t_collector_event_outbox (c_published, c_ctime);
CREATE INDEX IF NOT EXISTS idx_t_collector_event_outbox_space ON t_collector_event_outbox (c_space_id);

-- 下架检测发现（或手工登记）的下架通知：与该标的（交易所、市场、代码、范围）最近一次发布的下架时间相同时只更新最后报告时间，
-- 不同（包括改回以前出现过的时间）就是一次新的发布，所以同一标的可以有多行；事件经上面的发件箱发布。
-- 范围（ALL / PAPER_ONLY）是标的身份的一部分，演练登记不会挡住真实下架。
CREATE TABLE IF NOT EXISTS t_collector_delist_notices (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_exchange TEXT NOT NULL,
    c_market TEXT NOT NULL,
    c_symbol TEXT NOT NULL,
    c_scope TEXT NOT NULL,
    c_delist_at INTEGER NOT NULL,
    c_source TEXT NOT NULL,
    c_event_id TEXT NOT NULL,
    c_first_seen_at INTEGER NOT NULL,
    c_last_seen_at INTEGER NOT NULL,
    UNIQUE (c_event_id)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_delist_notices_instrument
ON t_collector_delist_notices (c_exchange, c_market, c_symbol, c_scope, c_id);

-- 云账号：Collector 调腾讯云用的账号，密钥本身在 Admin 的 SecretMgr（c_credential_secret_id 指向它，类别 cloud、厂商 tencent）。
-- c_cos_region、c_cos_bucket 是代码包上传用的 COS 桶。重置时保留。
CREATE TABLE IF NOT EXISTS t_collector_cloud_accounts (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_account_id TEXT NOT NULL,
    c_account_name TEXT NOT NULL DEFAULT '',
    c_provider TEXT NOT NULL DEFAULT 'tencent',
    c_credential_secret_id TEXT NOT NULL,
    c_app_id TEXT NOT NULL DEFAULT '',
    c_cos_region TEXT NOT NULL DEFAULT '',
    c_cos_bucket TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    UNIQUE (c_account_id)
);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_cloud_accounts_mtime
AFTER UPDATE ON t_collector_cloud_accounts
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_cloud_accounts SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;

-- 云函数代码包：不分空间，每次上传一行，c_status 从 pending（已发上传地址）变成 available（COS 对象已核对）。
-- 函数总是滚动到同一包名的最新可用包；每个包名只留最新 3 个可用包，更早的连同 COS 对象删除，
-- 超过 6 小时仍是 pending 的也删除。重置时保留。
CREATE TABLE IF NOT EXISTS t_collector_function_packages (
    c_id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    c_package_id TEXT NOT NULL,
    c_package_name TEXT NOT NULL,
    c_version TEXT NOT NULL DEFAULT '',
    c_runtime TEXT NOT NULL DEFAULT '',
    c_file_size INTEGER NOT NULL DEFAULT 0,
    c_file_md5 TEXT NOT NULL DEFAULT '',
    c_cloud_account_id TEXT NOT NULL,
    c_cos_region TEXT NOT NULL DEFAULT '',
    c_cos_bucket TEXT NOT NULL DEFAULT '',
    c_cos_path TEXT NOT NULL DEFAULT '',
    c_status TEXT NOT NULL DEFAULT 'pending',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('pending', 'available')),
    UNIQUE (c_package_id)
);

CREATE INDEX IF NOT EXISTS idx_t_collector_function_packages_name
ON t_collector_function_packages (c_package_name, c_id);

CREATE TRIGGER IF NOT EXISTS trg_t_collector_function_packages_mtime
AFTER UPDATE ON t_collector_function_packages
FOR EACH ROW
WHEN NEW.c_mtime = OLD.c_mtime
BEGIN
    UPDATE t_collector_function_packages SET c_mtime = CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER) WHERE c_id = OLD.c_id;
END;
