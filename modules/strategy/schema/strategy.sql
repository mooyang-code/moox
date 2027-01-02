-- 全部时间列统一存 Unix 毫秒整数（INTEGER）；可空时间列以 NULL 表示“尚未发生”。

-- 策略定义：一份 DSL 文本，按内容哈希标识版本；软删除
CREATE TABLE IF NOT EXISTS t_strategy_defs (
    c_strategy_id TEXT NOT NULL PRIMARY KEY,
    c_name TEXT NOT NULL,
    c_dsl_yaml TEXT NOT NULL,
    c_dsl_hash TEXT NOT NULL,
    c_deleted_at INTEGER,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER))
);

-- 出现过的每个 DSL 版本，按内容哈希去重，永久保留
CREATE TABLE IF NOT EXISTS t_strategy_def_versions (
    c_dsl_hash TEXT NOT NULL PRIMARY KEY,
    c_dsl_yaml TEXT NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER))
);

-- 实例：定义 + 因子任务（见 t_strategy_instance_tasks）+ 可选组合账户；启用时把解析结果固化在会话里（实例读当前会话，停用后读最近一次会话）。因子任务在创建时写定，不能修改；
-- 读取的是任务结果数据集（由任务 ID 推导）的查询索引。c_session_id 只在启用时非空（启用、停用各是一个事务）。
-- c_confirmed_at 为空表示试运行：目标只发影子、不下单。没挂账户的实例启用时直接写入；挂了账户的启用后为空，由用户确认实盘时写入；
-- 停用、修改实例都清空它，重新启用从试运行开始。
-- 只有已停用的实例能删除，删除时连同它在本库的全部记录
CREATE TABLE IF NOT EXISTS t_strategy_instances (
    c_instance_id TEXT NOT NULL PRIMARY KEY,
    c_strategy_id TEXT NOT NULL,
    c_space_id TEXT NOT NULL,
    c_logical_account_id TEXT,
    c_confirmed_at INTEGER,
    c_session_id TEXT,
    c_health TEXT NOT NULL DEFAULT 'ok',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_session_id IS NULL OR c_session_id <> ''),
    CHECK (c_confirmed_at IS NULL OR c_session_id IS NOT NULL),
    CHECK (c_health IN ('ok', 'degraded')),
    FOREIGN KEY (c_strategy_id) REFERENCES t_strategy_defs (c_strategy_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS ux_t_strategy_instances_account
ON t_strategy_instances (c_space_id, c_logical_account_id)
WHERE c_session_id IS NOT NULL AND c_logical_account_id IS NOT NULL;

-- 实例登记的因子任务：每个市场（spot、swap、equity）一个。
-- 一个任务可以被多个实例引用；只有声明了 factor_params 的实例启用时把主帧任务独占关联（关联记在 Factor 侧）。
-- c_source 是附加列来源名，空串表示主帧
CREATE TABLE IF NOT EXISTS t_strategy_instance_tasks (
    c_instance_id TEXT NOT NULL,
    c_source TEXT NOT NULL DEFAULT '',
    c_market TEXT NOT NULL,
    c_factor_task_id TEXT NOT NULL,
    PRIMARY KEY (c_instance_id, c_source, c_market),
    CHECK (c_market IN ('spot', 'swap', 'equity')),
    FOREIGN KEY (c_instance_id) REFERENCES t_strategy_instances (c_instance_id)
);

CREATE INDEX IF NOT EXISTS idx_t_strategy_instance_tasks_task ON t_strategy_instance_tasks (c_factor_task_id);

-- 每次启用产生一个会话，固化当时的 DSL 版本与绑定解析。
-- c_logical_account_id 是建会话时实例绑的组合账户（观察实例为 NULL）：停用后通知 Trade 关闭会话按它调，不受之后改账户影响；
-- c_started_at 是会话开始时刻（毫秒），取“当前毫秒”与“库里最大值加 1”中较大的一个，全库严格递增，Trade 用它比较会话先后。
-- 策略池会话另有：c_members_json 是固化的成员（策略 ID、DSL 文本与哈希、各自的绑定解析），非池为空串；
-- c_warmed_through 是预热推进到的最后一期（bar_end，毫秒），NULL 表示预热还没完成；预热出的引擎状态写在 t_strategy_states
CREATE TABLE IF NOT EXISTS t_strategy_sessions (
    c_session_id TEXT NOT NULL PRIMARY KEY,
    c_instance_id TEXT NOT NULL,
    c_logical_account_id TEXT,
    c_dsl_hash TEXT NOT NULL,
    c_resolved_json TEXT NOT NULL,
    c_members_json TEXT NOT NULL DEFAULT '',
    c_warmed_through INTEGER,
    c_started_at INTEGER NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_closed_at INTEGER,
    CHECK (c_started_at > 0),
    UNIQUE (c_started_at),
    FOREIGN KEY (c_instance_id) REFERENCES t_strategy_instances (c_instance_id),
    FOREIGN KEY (c_dsl_hash) REFERENCES t_strategy_def_versions (c_dsl_hash)
);

CREATE INDEX IF NOT EXISTS idx_t_strategy_sessions_instance ON t_strategy_sessions (c_instance_id, c_started_at);

-- 规则状态：每个实例一行，是引擎下一期求值的起点（各规则的状态与组合目标，策略池另有成员状态与池持仓簿），与结果在同一个事务里更新。
-- c_bar_end_time 是状态推进到的那一期（bar_end，毫秒）；c_session_id 是它当前所属的会话（DSL 版本取会话的）。
-- 新会话固化的 DSL 版本、绑定解析与成员和它所属会话的完全一致时改挂到新会话继续沿用，否则删除，从头开始
CREATE TABLE IF NOT EXISTS t_strategy_states (
    c_instance_id TEXT NOT NULL PRIMARY KEY,
    c_session_id TEXT NOT NULL,
    c_bar_end_time INTEGER NOT NULL,
    c_state_json TEXT NOT NULL,
    c_mtime INTEGER NOT NULL,
    FOREIGN KEY (c_instance_id) REFERENCES t_strategy_instances (c_instance_id),
    FOREIGN KEY (c_session_id) REFERENCES t_strategy_sessions (c_session_id)
);

-- 每个处理过的周期一行：ok 带目标，skipped 带原因；ok 行参与目标投递；DSL 版本取所属会话的。
-- c_next_params_json 是这一期算出的下一期可变成员参数（没有可变成员时为空），与结果在同一个事务里写入；
-- c_params_delivered_at 是它被因子侧接受的时间，c_params_error 是被因子侧明确拒绝的原因（不再重试）。
CREATE TABLE IF NOT EXISTS t_strategy_results (
    c_result_id TEXT NOT NULL PRIMARY KEY,
    c_instance_id TEXT NOT NULL,
    c_session_id TEXT NOT NULL,
    c_bar_end_time INTEGER NOT NULL,
    c_valid_until INTEGER NOT NULL,
    c_status TEXT NOT NULL,
    c_skip_reason TEXT NOT NULL DEFAULT '',
    c_input_json TEXT NOT NULL,
    c_targets_json TEXT NOT NULL,
    c_summary_json TEXT NOT NULL,
    c_event_data BLOB,
    c_publish_status TEXT NOT NULL DEFAULT 'none',
    c_next_params_json TEXT NOT NULL DEFAULT '',
    c_params_delivered_at INTEGER,
    c_params_error TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('ok', 'skipped')),
    CHECK (c_publish_status IN ('none', 'pending', 'sent', 'cancelled')),
    UNIQUE (c_instance_id, c_session_id, c_bar_end_time),
    FOREIGN KEY (c_session_id) REFERENCES t_strategy_sessions (c_session_id)
);

CREATE INDEX IF NOT EXISTS idx_t_strategy_results_instance_bar ON t_strategy_results (c_instance_id, c_bar_end_time);

CREATE INDEX IF NOT EXISTS idx_t_strategy_results_latest_ok
ON t_strategy_results (c_instance_id, c_session_id, c_status, c_bar_end_time);

CREATE INDEX IF NOT EXISTS idx_t_strategy_results_pending
ON t_strategy_results (c_ctime, c_result_id)
WHERE c_publish_status = 'pending';

-- 参数投递：每个会话里还没送达也没被拒绝的结果
CREATE INDEX IF NOT EXISTS idx_t_strategy_results_params_pending
ON t_strategy_results (c_instance_id, c_session_id, c_bar_end_time)
WHERE c_next_params_json <> '' AND c_params_delivered_at IS NULL AND c_params_error = '';

-- 到达记录：每个实例收到结果数据集的就绪事件都先记下，再按周期顺序处理已记下、还没有结果的期；绑定两个因子任务的实例要等两个
-- 结果数据集的就绪事件都到齐才求值；写了附加来源的实例在主帧收盘时刻等于来源收盘时刻的那一根还要等来源的事件
-- （c_bar_end_time 是主帧的 bar_end）。每个数据集的原始 ViewDataReady 事件
-- 按字节保存（就绪判断要用整条事件）；(实例, 会话, bar_end, 数据集) 唯一，重复投递幂等。c_ctime 是到达时间，按天数清理
CREATE TABLE IF NOT EXISTS t_strategy_ready_events (
    c_instance_id TEXT NOT NULL,
    c_session_id TEXT NOT NULL,
    c_dataset_id TEXT NOT NULL,
    c_bar_end_time INTEGER NOT NULL,
    c_event_id TEXT NOT NULL,
    c_event_bytes BLOB NOT NULL,
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    PRIMARY KEY (c_instance_id, c_session_id, c_bar_end_time, c_dataset_id),
    FOREIGN KEY (c_session_id) REFERENCES t_strategy_sessions (c_session_id)
);

CREATE INDEX IF NOT EXISTS idx_t_strategy_ready_events_ctime ON t_strategy_ready_events (c_ctime);

-- 解释明细：各规则 E(r) 中每个标的的最终阶段、分数、名次、权重与原因；c_market 是入选的权重进入的市场，其余是所选行所在的市场；
-- c_scale 是乘在输出权重上的仓位系数（c_weight 已乘过，规则没写 scale 时为空）；c_ctime 与所属结果相同，按天数清理
CREATE TABLE IF NOT EXISTS t_strategy_result_items (
    c_result_id TEXT NOT NULL,
    c_rule_id TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL,
    c_market TEXT NOT NULL DEFAULT '',
    c_stage TEXT NOT NULL,
    c_score REAL,
    c_rank INTEGER,
    c_weight TEXT,
    c_reason TEXT NOT NULL DEFAULT '',
    c_scale REAL,
    c_ctime INTEGER NOT NULL,
    PRIMARY KEY (c_result_id, c_rule_id, c_instrument_id),
    FOREIGN KEY (c_result_id) REFERENCES t_strategy_results (c_result_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_t_strategy_result_items_ctime ON t_strategy_result_items (c_ctime);

-- 回放任务：基于因子任务的研究回放（主帧读结果 View 或因子现算），按天数与每个空间的个数清理；c_bar 是解析后的回放周期（如 1h、1d、5m）；
-- c_tasks_json 是任务键（市场，附加来源为 来源名:市场）→ {factor_task_id, dataset_id, view_generation}：结果数据集由任务推导，
-- view_generation 是提交时校验区间所用的活动索引代次；
-- 费率分两列：c_spot_fee_bps 用于现货与股票，c_swap_fee_bps 用于永续；c_slippage_bps 是滑点（成交价在收盘价上按方向加减的比例）；
-- c_rebalance_threshold 是调仓阈值（差额不超过目标金额的这个比例时不调，0 表示每根精确调仓）；
-- c_members_json 是策略池回放固化的成员快照（单策略回放为 NULL），c_funding_column 是单策略回放计资金费用的列名（空串表示不计）；
-- c_input 是主帧的输入来源：view 读结果 View，compute 是“因子现算”（经主机网关调因子引擎现算，附加来源仍读 View）；
-- c_fill_mode 是成交价模式：close 按当期收盘价成交（默认），next_open 按下一根开盘价成交（Delay 1）；
-- c_compact_bars=1 为紧凑落盘模式：仍完整写曲线字段、摘要与事件索引，但 c_targets_json 写 '[]'、c_positions_json 写 '{}'；
-- c_pinned=1 为置顶回放：不受按天数与每空间个数上限的清理淘汰
CREATE TABLE IF NOT EXISTS t_strategy_replays (
    c_replay_id TEXT NOT NULL PRIMARY KEY,
    c_strategy_id TEXT,
    c_instance_id TEXT,
    c_session_id TEXT,
    c_dsl_yaml TEXT NOT NULL,
    c_dsl_hash TEXT NOT NULL,
    c_calendar TEXT NOT NULL,
    c_bar TEXT NOT NULL,
    c_space_id TEXT NOT NULL,
    c_tasks_json TEXT NOT NULL,
    c_input TEXT NOT NULL DEFAULT 'view',
    c_fill_mode TEXT NOT NULL DEFAULT 'close',
    c_compact_bars INTEGER NOT NULL DEFAULT 0,
    c_pinned INTEGER NOT NULL DEFAULT 0,
    c_start_time INTEGER NOT NULL,
    c_end_time INTEGER NOT NULL,
    c_spot_fee_bps REAL NOT NULL DEFAULT 0,
    c_swap_fee_bps REAL NOT NULL DEFAULT 0,
    c_slippage_bps REAL NOT NULL DEFAULT 0,
    c_rebalance_threshold REAL NOT NULL DEFAULT 0,
    c_factors_json TEXT NOT NULL DEFAULT '{}',
    c_members_json TEXT,
    c_funding_column TEXT NOT NULL DEFAULT '',
    c_status TEXT NOT NULL,
    c_progress_time INTEGER,
    c_metrics_json TEXT NOT NULL DEFAULT '{}',
    c_error TEXT NOT NULL DEFAULT '',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    CHECK (c_status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    CHECK (c_input IN ('view', 'compute')),
    CHECK (c_fill_mode IN ('close', 'next_open')),
    CHECK (c_compact_bars IN (0, 1)),
    CHECK (c_pinned IN (0, 1)),
    CHECK (c_spot_fee_bps >= 0 AND c_spot_fee_bps <= 1000),
    CHECK (c_swap_fee_bps >= 0 AND c_swap_fee_bps <= 1000),
    CHECK (c_slippage_bps >= 0 AND c_slippage_bps <= 200),
    CHECK (c_rebalance_threshold >= 0 AND c_rebalance_threshold <= 0.5)
);

CREATE INDEX IF NOT EXISTS idx_t_strategy_replays_space ON t_strategy_replays (c_space_id, c_ctime);

-- 回放每期一行：目标、理论持仓簿、摘要与曲线字段，随所属回放清理；c_spot_value 是期末现货类持仓市值之和，
-- c_swap_value 是永续持仓的净名义价值（多头为正、空头为负），c_swap_gross_value 是永续持仓的总名义价值之和（按绝对值相加）；
-- c_params_json 是这一期因子实际生效的、由回放逐期提交的可变成员参数（只有“因子现算”来源的调参策略有内容，其余为 {}）
CREATE TABLE IF NOT EXISTS t_strategy_replay_bars (
    c_replay_id TEXT NOT NULL,
    c_bar_end_time INTEGER NOT NULL,
    c_status TEXT NOT NULL,
    c_targets_json TEXT NOT NULL,
    c_positions_json TEXT NOT NULL,
    c_summary_json TEXT NOT NULL,
    c_params_json TEXT NOT NULL DEFAULT '{}',
    c_return REAL,
    c_equity REAL,
    c_turnover REAL,
    c_fee REAL,
    c_spot_value REAL NOT NULL DEFAULT 0,
    c_swap_value REAL NOT NULL DEFAULT 0,
    c_swap_gross_value REAL NOT NULL DEFAULT 0,
    c_holdings INTEGER NOT NULL DEFAULT 0,
    c_frozen INTEGER NOT NULL DEFAULT 0,
    c_skip_reason TEXT NOT NULL DEFAULT '',
    c_unfilled INTEGER NOT NULL DEFAULT 0,
    c_liquidated INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (c_replay_id, c_bar_end_time),
    FOREIGN KEY (c_replay_id) REFERENCES t_strategy_replays (c_replay_id) ON DELETE CASCADE
);

-- 回放单标的仓位状态变化与缺价清算事件索引：只记开仓、平仓、反手与缺价清算，不记持仓期间的加减仓；
-- 与所属周期在同一事务写入，按 (c_replay_id, c_market, c_instrument_id, c_bar_end_time) 主键前缀范围查询
CREATE TABLE IF NOT EXISTS t_strategy_replay_events (
    c_replay_id TEXT NOT NULL,
    c_market TEXT NOT NULL,
    c_instrument_id TEXT NOT NULL,
    c_bar_end_time INTEGER NOT NULL,
    c_action TEXT NOT NULL,
    c_prev_qty REAL NOT NULL,
    c_qty REAL NOT NULL,
    c_price REAL NOT NULL,
    c_value REAL NOT NULL,
    PRIMARY KEY (c_replay_id, c_market, c_instrument_id, c_bar_end_time),
    FOREIGN KEY (c_replay_id) REFERENCES t_strategy_replays (c_replay_id) ON DELETE CASCADE
);

-- 实例的外显设置：只存隐藏的内容（默认全部展示）。只影响控制台展示与默认导出，不影响 View 的列和策略能读到的数据，
-- 不进会话快照与哈希，改了立即生效。c_hidden_json 形如 {"categories": [...], "members": [...], "columns": [...]}，members 是成员键。
CREATE TABLE IF NOT EXISTS t_strategy_display_settings (
    c_instance_id TEXT NOT NULL PRIMARY KEY,
    c_hidden_json TEXT NOT NULL DEFAULT '{}',
    c_ctime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    c_mtime INTEGER NOT NULL DEFAULT (CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)),
    FOREIGN KEY (c_instance_id) REFERENCES t_strategy_instances (c_instance_id) ON DELETE CASCADE
);
