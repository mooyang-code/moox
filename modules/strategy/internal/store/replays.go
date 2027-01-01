package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mooyang-code/moox/packages/frequency"
)

// 回放状态。
const (
	ReplayQueued    = "queued"
	ReplayRunning   = "running"
	ReplaySucceeded = "succeeded"
	ReplayFailed    = "failed"
	ReplayCancelled = "cancelled"
)

// 回放主帧的输入来源：view 读因子任务的结果 View；compute 是“因子现算”，经主机网关调因子引擎按因子机本地 K 线现算。
const (
	ReplayInputView    = "view"
	ReplayInputCompute = "compute"
)

// 回放的成交价模式：close 按当期收盘价成交（默认）；next_open 按下一根开盘价成交（Delay 1）。
const (
	ReplayFillClose    = "close"
	ReplayFillNextOpen = "next_open"
)

// ReplayTask 是回放在一个市场读取的因子任务及其结果数据集。
type ReplayTask struct {
	FactorTaskID string `json:"factor_task_id"`
	// DatasetID 是任务的结果数据集；ViewGeneration 是提交时校验区间所用的活动索引代次，
	// 执行前据此判断索引是重建过，还是只删掉了最旧的数据。
	DatasetID      string `json:"dataset_id"`
	ViewGeneration string `json:"view_generation"`
}

// Replay 是一次基于 View 的研究回放任务。
type Replay struct {
	ReplayID   string
	StrategyID *string
	// InstanceID 与 SessionID 记录从实例发起的回放来自哪个实例、回放的是哪个会话固化的 DSL。
	InstanceID *string
	SessionID  *string
	DSLYaml    string
	// DSLHash 是被回放 DSL 的内容哈希（列表不带 DSL 全文时据此展示版本）。Calendar 是回放所用的日历
	// （A 股日线的区间按上海日期解释，页面据此显示日期）；Bar 是解析后的回放周期（如 1h、1d、5m）。
	DSLHash  string
	Calendar string
	Bar      string
	SpaceID  string
	// Tasks 是各任务键（市场 spot、swap、equity；附加来源是 来源名:市场）读取的因子任务与结果 View。
	Tasks map[string]ReplayTask
	// Input 是主帧的输入来源（ReplayInputView 或 ReplayInputCompute）；登记时为空按 view。附加来源总是读 View。
	Input string
	// FillMode 是成交价模式（ReplayFillClose 或 ReplayFillNextOpen）；登记时为空按 close。
	FillMode string
	// CompactBars 为真时启用紧凑落盘模式：仍完整写曲线字段、摘要与事件索引，但 c_targets_json 写 '[]'、c_positions_json 写 '{}'。
	CompactBars bool
	// Pinned 为真时置顶该回放，不受保留天数与每空间个数上限清理淘汰。
	Pinned    bool
	StartTime time.Time
	EndTime   time.Time
	// SpotFeeBps 是现货与股票的单边手续费，SwapFeeBps 是永续的（基点）。
	SpotFeeBps float64
	SwapFeeBps float64
	// SlippageBps 是滑点（基点）：成交价在收盘价上按方向加减这个比例，现货、永续相同。
	SlippageBps float64
	// RebalanceThreshold 是调仓阈值（0～0.5）：差额不超过目标金额的这个比例时不调；0 表示每根都精确调仓。
	RebalanceThreshold float64
	// FundingColumn 非空时永续持仓按 View 里的这一列（本根累计的资金费率）结算资金费；空串表示不计。
	FundingColumn string
	// MembersJSON 是策略池回放发起时固化的成员（input.PoolMember 列表的 JSON，与会话的成员快照同一格式）；执行时只读它，
	// 不重读成员定义。单策略回放为空（落库为 NULL）；列表不读这一列。
	MembersJSON string
	// Factors 是发起回放时固化的因子定义指纹；执行时与当时的定义比对，排队期间变化即拒绝执行。
	Factors      map[string]string
	Status       string
	ProgressTime *time.Time
	MetricsJSON  json.RawMessage
	Error        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// MaxReplayFeeBps 是回放单边手续费的上限（bps）。
const MaxReplayFeeBps = 1000

// MaxReplaySlippageBps 是回放滑点的上限（bps）。（手续费率 + 滑点率）× 杠杆接近 1 时目标金额的迭代不收敛、成交后权益几乎归零
// （1000 bps 配 10 倍杠杆只剩 0.5%），所以滑点比手续费收得更紧。
const MaxReplaySlippageBps = 200

// MaxReplayRebalanceThreshold 是回放调仓阈值的上限。
const MaxReplayRebalanceThreshold = 0.5

// MaxActiveReplays 是每个空间同时排队与运行的回放上限：回放由一个执行循环逐个运行，排队过多只会让后发起的
// 任务长时间等待，并让按个数清理失去意义。
const MaxActiveReplays = 20

// ReplayBar 是回放中一个周期的记录。
type ReplayBar struct {
	ReplayID      string
	BarEndTime    time.Time
	Status        string
	TargetsJSON   json.RawMessage
	PositionsJSON json.RawMessage
	SummaryJSON   json.RawMessage
	// ParamsJSON 是这一期因子实际生效的、由回放逐期提交的可变成员参数（成员键 → 参数名 → {default, overrides}）；
	// 只有“因子现算”来源的调参策略有内容，其余是 {}，成员按自己的参数计算。
	ParamsJSON json.RawMessage
	Return     float64
	Equity     float64
	Turnover   float64
	Fee        float64
	// SpotValue 是期末现货类持仓的市值之和，SwapValue 是永续持仓的净名义价值（多头为正、空头为负），
	// SwapGrossValue 是永续持仓的总名义价值之和（按绝对值相加）。
	SpotValue      float64
	SwapValue      float64
	SwapGrossValue float64
	Holdings       int
	Frozen         int
	SkipReason     string
	Unfilled       int
	Liquidated     int
}

type replayRow struct {
	ReplayID           string         `gorm:"column:c_replay_id"`
	StrategyID         sql.NullString `gorm:"column:c_strategy_id"`
	InstanceID         sql.NullString `gorm:"column:c_instance_id"`
	SessionID          sql.NullString `gorm:"column:c_session_id"`
	DSLYaml            string         `gorm:"column:c_dsl_yaml"`
	DSLHash            string         `gorm:"column:c_dsl_hash"`
	Calendar           string         `gorm:"column:c_calendar"`
	Bar                string         `gorm:"column:c_bar"`
	SpaceID            string         `gorm:"column:c_space_id"`
	TasksJSON          string         `gorm:"column:c_tasks_json"`
	Input              string         `gorm:"column:c_input"`
	FillMode           string         `gorm:"column:c_fill_mode"`
	CompactBars        int            `gorm:"column:c_compact_bars"`
	Pinned             int            `gorm:"column:c_pinned"`
	StartTime          int64          `gorm:"column:c_start_time"`
	EndTime            int64          `gorm:"column:c_end_time"`
	SpotFeeBps         float64        `gorm:"column:c_spot_fee_bps"`
	SwapFeeBps         float64        `gorm:"column:c_swap_fee_bps"`
	SlippageBps        float64        `gorm:"column:c_slippage_bps"`
	RebalanceThreshold float64        `gorm:"column:c_rebalance_threshold"`
	FundingColumn      string         `gorm:"column:c_funding_column"`
	MembersJSON        sql.NullString `gorm:"column:c_members_json"`
	FactorsJSON        string         `gorm:"column:c_factors_json"`
	Status             string         `gorm:"column:c_status"`
	ProgressTime       sql.NullInt64  `gorm:"column:c_progress_time"`
	MetricsJSON        string         `gorm:"column:c_metrics_json"`
	Error              string         `gorm:"column:c_error"`
	CreatedAt          int64          `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt          int64          `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (r replayRow) replay() Replay {
	fillMode := r.FillMode
	if fillMode == "" {
		fillMode = ReplayFillClose
	}
	replay := Replay{
		ReplayID: r.ReplayID, StrategyID: nullableString(r.StrategyID), InstanceID: nullableString(r.InstanceID), SessionID: nullableString(r.SessionID), DSLYaml: r.DSLYaml, DSLHash: r.DSLHash, Calendar: r.Calendar, Bar: r.Bar, SpaceID: r.SpaceID, Input: r.Input,
		FillMode: fillMode, CompactBars: r.CompactBars != 0, Pinned: r.Pinned != 0,
		StartTime: fromMillis(r.StartTime), EndTime: fromMillis(r.EndTime), SpotFeeBps: r.SpotFeeBps, SwapFeeBps: r.SwapFeeBps, SlippageBps: r.SlippageBps, RebalanceThreshold: r.RebalanceThreshold, FundingColumn: r.FundingColumn, MembersJSON: r.MembersJSON.String, Status: r.Status,
		MetricsJSON: json.RawMessage(r.MetricsJSON), Error: r.Error, CreatedAt: fromMillis(r.CreatedAt), UpdatedAt: fromMillis(r.UpdatedAt),
	}
	if r.ProgressTime.Valid {
		at := fromMillis(r.ProgressTime.Int64)
		replay.ProgressTime = &at
	}
	if r.TasksJSON != "" {
		_ = json.Unmarshal([]byte(r.TasksJSON), &replay.Tasks)
	}
	if r.FactorsJSON != "" {
		_ = json.Unmarshal([]byte(r.FactorsJSON), &replay.Factors)
	}
	return replay
}

// 回放的 SQL：整条写成常量，不在调用处拼接；读回放的语句列清单与 replayRow 一一对应。
const (
	// sqlInsertReplay 写入一条排队中的回放。
	sqlInsertReplay = `
	INSERT INTO t_strategy_replays (c_replay_id, c_strategy_id, c_instance_id, c_session_id, c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json, c_input, c_fill_mode, c_compact_bars, c_pinned, c_start_time, c_end_time, c_spot_fee_bps, c_swap_fee_bps, c_slippage_bps, c_rebalance_threshold, c_funding_column, c_members_json, c_factors_json, c_status, c_progress_time, c_metrics_json, c_error, c_ctime, c_mtime)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', NULL, '{}', '', ?, ?)`
	// sqlCountActiveReplays 统计空间内排队与运行中的回放。
	sqlCountActiveReplays = `SELECT COUNT(*) FROM t_strategy_replays WHERE c_space_id = ? AND c_status IN ('queued', 'running')`
	// sqlSelectReplayByID 按回放 ID 读取回放。
	sqlSelectReplayByID = `SELECT c_replay_id, c_strategy_id, c_instance_id, c_session_id, c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json, c_input, c_fill_mode, c_compact_bars, c_pinned, c_start_time, c_end_time, c_spot_fee_bps, c_swap_fee_bps, c_slippage_bps, c_rebalance_threshold, c_funding_column, c_members_json, c_factors_json, c_status, c_progress_time, c_metrics_json, c_error, c_ctime, c_mtime FROM t_strategy_replays WHERE c_replay_id = ?`
	// sqlCountReplaysOfSpace 统计空间内的全部回放。
	sqlCountReplaysOfSpace = `SELECT COUNT(*) FROM t_strategy_replays WHERE c_space_id = ?`
	// sqlListReplaysOfSpace 按置顶优先、创建时间倒序分页列出空间内的回放，不读取 DSL 全文与成员快照（c_dsl_yaml 返回空串，c_members_json 返回 NULL）。
	sqlListReplaysOfSpace = `SELECT c_replay_id, c_strategy_id, c_instance_id, c_session_id, '' AS c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json, c_input, c_fill_mode, c_compact_bars, c_pinned, c_start_time, c_end_time, c_spot_fee_bps, c_swap_fee_bps, c_slippage_bps, c_rebalance_threshold, c_funding_column, NULL AS c_members_json, c_factors_json, c_status, c_progress_time, c_metrics_json, c_error, c_ctime, c_mtime FROM t_strategy_replays WHERE c_space_id = ? ORDER BY c_pinned DESC, c_ctime DESC, c_replay_id LIMIT ? OFFSET ?`
	// sqlSelectNextQueuedReplay 读取最早的一条排队中的回放。
	sqlSelectNextQueuedReplay = `SELECT c_replay_id, c_strategy_id, c_instance_id, c_session_id, c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json, c_input, c_fill_mode, c_compact_bars, c_pinned, c_start_time, c_end_time, c_spot_fee_bps, c_swap_fee_bps, c_slippage_bps, c_rebalance_threshold, c_funding_column, c_members_json, c_factors_json, c_status, c_progress_time, c_metrics_json, c_error, c_ctime, c_mtime FROM t_strategy_replays WHERE c_status = 'queued' ORDER BY c_ctime, c_replay_id LIMIT 1`
	// sqlSetReplayPinned 设置或取消回放的置顶保护。
	sqlSetReplayPinned = `UPDATE t_strategy_replays SET c_pinned = ?, c_mtime = ? WHERE c_replay_id = ?`
	// sqlClaimReplay 比较交换把排队中的回放改为运行中。
	sqlClaimReplay = `UPDATE t_strategy_replays SET c_status = 'running', c_mtime = ? WHERE c_replay_id = ? AND c_status = 'queued'`
	// sqlUpdateReplayProgress 推进运行中回放的进度。
	sqlUpdateReplayProgress = `UPDATE t_strategy_replays SET c_progress_time = ?, c_mtime = ? WHERE c_replay_id = ? AND c_status = 'running'`
	// sqlFinishReplay 把运行中的回放置为终态并写入指标与错误。
	sqlFinishReplay = `UPDATE t_strategy_replays SET c_status = ?, c_metrics_json = ?, c_error = ?, c_mtime = ? WHERE c_replay_id = ? AND c_status = 'running'`
	// sqlRecordCancelledReplayMetrics 给已取消的回放写入部分指标。
	sqlRecordCancelledReplayMetrics = `UPDATE t_strategy_replays SET c_metrics_json = ?, c_mtime = ? WHERE c_replay_id = ? AND c_status = 'cancelled'`
	// sqlCancelReplay 取消排队或运行中的回放。
	sqlCancelReplay = `UPDATE t_strategy_replays SET c_status = 'cancelled', c_mtime = ? WHERE c_replay_id = ? AND c_status IN ('queued', 'running')`
	// sqlSelectReplayStatus 只读取回放状态。
	sqlSelectReplayStatus = `SELECT c_status FROM t_strategy_replays WHERE c_replay_id = ?`
	// sqlSelectRunningReplaysOfInput 列出某种输入来源的运行中回放（启动时先关掉“因子现算”遗留在因子引擎上的会话）。
	sqlSelectRunningReplaysOfInput = `SELECT c_replay_id FROM t_strategy_replays WHERE c_status = 'running' AND c_input = ? ORDER BY c_replay_id`
	// sqlMarkRunningReplaysInterrupted 把遗留的运行中回放标记为 failed(interrupted)。
	sqlMarkRunningReplaysInterrupted = `UPDATE t_strategy_replays SET c_status = 'failed', c_error = 'interrupted', c_mtime = ? WHERE c_status = 'running'`
	// sqlInsertReplayBar 写入一个周期的回放记录。
	sqlInsertReplayBar = `
		INSERT INTO t_strategy_replay_bars (c_replay_id, c_bar_end_time, c_status, c_targets_json, c_positions_json, c_summary_json, c_params_json, c_return, c_equity, c_turnover, c_fee, c_spot_value, c_swap_value, c_swap_gross_value, c_holdings, c_frozen, c_skip_reason, c_unfilled, c_liquidated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	// sqlInsertReplayEvent 写入一条回放单标的仓位状态变化或缺价清算事件。
	sqlInsertReplayEvent = `
		INSERT INTO t_strategy_replay_events (c_replay_id, c_market, c_instrument_id, c_bar_end_time, c_action, c_prev_qty, c_qty, c_price, c_value)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	// sqlCountReplayBars 统计回放的周期记录数。
	sqlCountReplayBars = `SELECT COUNT(*) FROM t_strategy_replay_bars WHERE c_replay_id = ?`
	// sqlListReplayBars 按周期顺序分页读取回放记录（含目标、持仓与摘要 JSON）。
	sqlListReplayBars = `SELECT c_replay_id, c_bar_end_time, c_status, c_targets_json, c_positions_json, c_summary_json, c_params_json, c_return, c_equity, c_turnover, c_fee, c_spot_value, c_swap_value, c_swap_gross_value, c_holdings, c_frozen, c_skip_reason, c_unfilled, c_liquidated FROM t_strategy_replay_bars WHERE c_replay_id = ? ORDER BY c_bar_end_time LIMIT ? OFFSET ?`
	// sqlListReplayBarsBrief 与 sqlListReplayBars 相同，只是目标、持仓与摘要 JSON 返回空值。
	sqlListReplayBarsBrief = `SELECT c_replay_id, c_bar_end_time, c_status, '[]' AS c_targets_json, '{}' AS c_positions_json, '{}' AS c_summary_json, '{}' AS c_params_json, c_return, c_equity, c_turnover, c_fee, c_spot_value, c_swap_value, c_swap_gross_value, c_holdings, c_frozen, c_skip_reason, c_unfilled, c_liquidated FROM t_strategy_replay_bars WHERE c_replay_id = ? ORDER BY c_bar_end_time LIMIT ? OFFSET ?`
	// sqlListAllReplayBarsBrief 仅读取 IS/OOS 切分与多回放对比所需的轻量标量列，避免扫描大 JSON 列。
	sqlListAllReplayBarsBrief = `SELECT c_bar_end_time, c_status, c_return, c_equity, c_turnover FROM t_strategy_replay_bars WHERE c_replay_id = ? ORDER BY c_bar_end_time ASC`
	// sqlListReplayInstrumentEvents 按主键前缀范围查询回放中单个标的在指定市场的仓位状态变化与清算事件。
	sqlListReplayInstrumentEvents = `SELECT c_replay_id, c_market, c_instrument_id, c_bar_end_time, c_action, c_prev_qty, c_qty, c_price, c_value FROM t_strategy_replay_events WHERE c_replay_id = ? AND c_market = ? AND c_instrument_id = ? ORDER BY c_bar_end_time ASC`
)

// CreateReplay 登记一个 queued 的回放任务。
func (s *Store) CreateReplay(ctx context.Context, replay Replay) error {
	bar := strings.TrimSpace(replay.Bar)
	if parsed, err := frequency.ParseBar(bar); err == nil {
		bar = parsed.String()
	}
	if strings.TrimSpace(replay.ReplayID) == "" || strings.TrimSpace(replay.SpaceID) == "" || strings.TrimSpace(replay.DSLYaml) == "" || strings.TrimSpace(replay.DSLHash) == "" || strings.TrimSpace(replay.Calendar) == "" || bar == "" {
		return errors.New("回放缺少 replay_id、space_id、DSL 文本、版本哈希、日历或周期")
	}
	taskIDs := make(map[string]string, len(replay.Tasks))
	for key, task := range replay.Tasks {
		taskIDs[key] = task.FactorTaskID
	}
	if err := ValidateTaskKeys(taskIDs); err != nil {
		return fmt.Errorf("回放的因子任务：%w", err)
	}
	for key, task := range replay.Tasks {
		if strings.TrimSpace(task.DatasetID) == "" || strings.TrimSpace(task.ViewGeneration) == "" {
			return fmt.Errorf("回放的 %s 任务缺少 dataset_id 或 View 索引代次", key)
		}
	}
	if replay.StartTime.IsZero() || replay.EndTime.IsZero() || !replay.EndTime.After(replay.StartTime) {
		return errors.New("回放区间必须满足 start < end")
	}
	for name, fee := range map[string]float64{"现货手续费": replay.SpotFeeBps, "永续手续费": replay.SwapFeeBps} {
		if math.IsNaN(fee) || fee < 0 || fee > MaxReplayFeeBps {
			return fmt.Errorf("%s必须在 0 到 %d bps 之间", name, MaxReplayFeeBps)
		}
	}
	if math.IsNaN(replay.SlippageBps) || replay.SlippageBps < 0 || replay.SlippageBps > MaxReplaySlippageBps {
		return fmt.Errorf("滑点必须在 0 到 %d bps 之间", MaxReplaySlippageBps)
	}
	if math.IsNaN(replay.RebalanceThreshold) || replay.RebalanceThreshold < 0 || replay.RebalanceThreshold > MaxReplayRebalanceThreshold {
		return fmt.Errorf("调仓阈值必须在 0 到 %g 之间", MaxReplayRebalanceThreshold)
	}
	input := replay.Input
	if input == "" {
		input = ReplayInputView
	}
	if input != ReplayInputView && input != ReplayInputCompute {
		return fmt.Errorf("回放的输入来源 %q 无效：只能是 %s 或 %s", replay.Input, ReplayInputView, ReplayInputCompute)
	}
	fillMode := strings.TrimSpace(replay.FillMode)
	if fillMode == "" {
		fillMode = ReplayFillClose
	}
	if fillMode != ReplayFillClose && fillMode != ReplayFillNextOpen {
		return fmt.Errorf("回放的成交价模式 %q 无效：只能是 %s 或 %s", replay.FillMode, ReplayFillClose, ReplayFillNextOpen)
	}
	compactBars := 0
	if replay.CompactBars {
		compactBars = 1
	}
	pinned := 0
	if replay.Pinned {
		pinned = 1
	}
	now, err := requireTime(replay.CreatedAt)
	if err != nil {
		return err
	}
	factors := replay.Factors
	if factors == nil {
		factors = map[string]string{}
	}
	factorsJSON, err := json.Marshal(factors)
	if err != nil {
		return err
	}
	tasksJSON, err := json.Marshal(replay.Tasks)
	if err != nil {
		return err
	}
	// 成员快照只有策略池回放写，单策略回放落库为 NULL。
	var membersJSON any
	if replay.MembersJSON != "" {
		var members []json.RawMessage
		if err := json.Unmarshal([]byte(replay.MembersJSON), &members); err != nil || len(members) == 0 {
			return errors.New("策略池回放的成员快照必须是非空的 JSON 数组")
		}
		membersJSON = replay.MembersJSON
	}
	return s.transaction(ctx, func(tx *gorm.DB) error {
		var active int64
		if err := tx.Raw(sqlCountActiveReplays, replay.SpaceID).Scan(&active).Error; err != nil {
			return err
		}
		if active >= MaxActiveReplays {
			return invalidErrf("空间 %s 已有 %d 个排队或运行中的回放，请等它们完成或取消后再发起", replay.SpaceID, active)
		}
		nowMs := millis(now)
		return tx.Exec(sqlInsertReplay, replay.ReplayID, stringValue(replay.StrategyID), stringValue(replay.InstanceID), stringValue(replay.SessionID), replay.DSLYaml, replay.DSLHash, replay.Calendar, bar, replay.SpaceID, string(tasksJSON), input, fillMode, compactBars, pinned, millis(replay.StartTime), millis(replay.EndTime), replay.SpotFeeBps, replay.SwapFeeBps, replay.SlippageBps, replay.RebalanceThreshold, replay.FundingColumn, membersJSON, string(factorsJSON), nowMs, nowMs).Error
	})
}

// CountActiveReplays 返回空间内排队与运行中的回放数。
func (s *Store) CountActiveReplays(ctx context.Context, spaceID string) (int64, error) {
	var active int64
	err := s.db.WithContext(ctx).Raw(sqlCountActiveReplays, spaceID).Scan(&active).Error
	return active, err
}

// GetReplay 读取回放任务。
func (s *Store) GetReplay(ctx context.Context, replayID string) (Replay, error) {
	var row replayRow
	if err := s.db.WithContext(ctx).Raw(sqlSelectReplayByID, replayID).Scan(&row).Error; err != nil {
		return Replay{}, err
	}
	if row.ReplayID == "" {
		return Replay{}, ErrNotFound
	}
	return row.replay(), nil
}

// ListReplays 按创建时间倒序分页列出空间内的回放。
func (s *Store) ListReplays(ctx context.Context, spaceID string, offset, limit int) ([]Replay, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	var total int64
	if err := s.db.WithContext(ctx).Raw(sqlCountReplaysOfSpace, spaceID).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []replayRow
	// 列表每 5 秒轮询一次：不读 DSL 全文（每行最多 64 KiB），版本用 c_dsl_hash 展示。
	if err := s.db.WithContext(ctx).Raw(sqlListReplaysOfSpace, spaceID, limit, offset).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	replays := make([]Replay, 0, len(rows))
	for _, row := range rows {
		replays = append(replays, row.replay())
	}
	return replays, total, nil
}

// ClaimNextReplay 把最早的 queued 回放改为 running 并返回；没有则返回 false。
func (s *Store) ClaimNextReplay(ctx context.Context, at time.Time) (Replay, bool, error) {
	now, err := requireTime(at)
	if err != nil {
		return Replay{}, false, err
	}
	var claimed Replay
	found := false
	err = s.transaction(ctx, func(tx *gorm.DB) error {
		var row replayRow
		if err := tx.Raw(sqlSelectNextQueuedReplay).Scan(&row).Error; err != nil {
			return err
		}
		if row.ReplayID == "" {
			return nil
		}
		nowMs := millis(now)
		result := tx.Exec(sqlClaimReplay, nowMs, row.ReplayID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		row.Status = ReplayRunning
		row.UpdatedAt = nowMs
		claimed = row.replay()
		found = true
		return nil
	})
	return claimed, found, err
}

// FinishReplay 把运行中的回放置为终态（succeeded | failed）。
func (s *Store) FinishReplay(ctx context.Context, replayID, status string, metricsJSON json.RawMessage, errText string, at time.Time) error {
	now, err := requireTime(at)
	if err != nil {
		return err
	}
	if status != ReplaySucceeded && status != ReplayFailed {
		return fmt.Errorf("回放终态 %q 无效", status)
	}
	metrics := "{}"
	if len(metricsJSON) > 0 {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(metricsJSON, &object); err != nil || object == nil {
			return errors.New("回放指标必须是 JSON 对象")
		}
		metrics = string(metricsJSON)
	}
	result := s.db.WithContext(ctx).Exec(sqlFinishReplay, status, metrics, errText, millis(now), replayID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// RecordCancelledReplayMetrics 为已取消的回放写入截至取消时的部分指标。
func (s *Store) RecordCancelledReplayMetrics(ctx context.Context, replayID string, metricsJSON json.RawMessage, at time.Time) error {
	now, err := requireTime(at)
	if err != nil {
		return err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(metricsJSON, &object); err != nil || object == nil {
		return errors.New("回放指标必须是 JSON 对象")
	}
	return s.db.WithContext(ctx).Exec(sqlRecordCancelledReplayMetrics, string(metricsJSON), millis(now), replayID).Error
}

// CancelReplay 取消 queued 或 running 的回放；运行中的任务由执行循环在下一期检查状态后停止。
func (s *Store) CancelReplay(ctx context.Context, replayID string, at time.Time) error {
	now, err := requireTime(at)
	if err != nil {
		return err
	}
	result := s.db.WithContext(ctx).Exec(sqlCancelReplay, millis(now), replayID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// SetReplayPinned 设置或取消回放的置顶状态；置顶回放不受按天数与每空间个数上限的清理淘汰。
func (s *Store) SetReplayPinned(ctx context.Context, replayID string, pinned bool, at time.Time) error {
	now, err := requireTime(at)
	if err != nil {
		return err
	}
	flag := 0
	if pinned {
		flag = 1
	}
	result := s.db.WithContext(ctx).Exec(sqlSetReplayPinned, flag, millis(now), replayID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// ReplayStatus 只读取状态，供执行循环检查取消。
func (s *Store) ReplayStatus(ctx context.Context, replayID string) (string, error) {
	var status string
	if err := s.db.WithContext(ctx).Raw(sqlSelectReplayStatus, replayID).Scan(&status).Error; err != nil {
		return "", err
	}
	if status == "" {
		return "", ErrNotFound
	}
	return status, nil
}

// RunningReplayIDs 返回某种输入来源（ReplayInputView 或 ReplayInputCompute）的运行中回放，按 ID 排序。
func (s *Store) RunningReplayIDs(ctx context.Context, input string) ([]string, error) {
	var ids []string
	err := s.db.WithContext(ctx).Raw(sqlSelectRunningReplaysOfInput, input).Scan(&ids).Error
	return ids, err
}

// MarkRunningReplaysInterrupted 在进程启动时把遗留的 running 任务标记为 failed(interrupted)，已写入的 bars 保留。
func (s *Store) MarkRunningReplaysInterrupted(ctx context.Context, at time.Time) (int64, error) {
	now, err := requireTime(at)
	if err != nil {
		return 0, err
	}
	result := s.db.WithContext(ctx).Exec(sqlMarkRunningReplaysInterrupted, millis(now))
	return result.RowsAffected, result.Error
}

// AppendReplayChunk 在单次 SQLite 事务中写入一段回放周期与对应的单标的仓位状态变化事件，并推进 c_progress_time。
// 事务内逐行执行 INSERT，不拼多值语句；bars 与 events 均为空时直接返回 nil。
func (s *Store) AppendReplayChunk(ctx context.Context, replayID string, bars []ReplayBar, events []ReplayInstrumentEvent, at time.Time) error {
	if len(bars) == 0 && len(events) == 0 {
		return nil
	}
	replayID = strings.TrimSpace(replayID)
	if replayID == "" {
		return errors.New("回放分块缺少 replay_id")
	}
	if len(bars) == 0 {
		return errors.New("回放分块不能只写事件而不写周期记录")
	}
	now, err := requireTime(at)
	if err != nil {
		return err
	}
	preparedParams := make([]json.RawMessage, len(bars))
	for i, bar := range bars {
		if bar.ReplayID != "" && bar.ReplayID != replayID {
			return fmt.Errorf("回放周期的 replay_id %q 与分块 %q 不一致", bar.ReplayID, replayID)
		}
		if bar.BarEndTime.IsZero() || strings.TrimSpace(bar.Status) == "" {
			return errors.New("回放周期缺少 bar_end_time 或状态")
		}
		params := bar.ParamsJSON
		if len(params) == 0 {
			params = json.RawMessage(`{}`)
		}
		for name, raw := range map[string]json.RawMessage{"targets_json": bar.TargetsJSON, "positions_json": bar.PositionsJSON, "summary_json": bar.SummaryJSON, "params_json": params} {
			if !json.Valid(raw) {
				return fmt.Errorf("回放周期的 %s 不是有效 JSON", name)
			}
		}
		preparedParams[i] = params
	}
	for _, ev := range events {
		if ev.ReplayID != "" && ev.ReplayID != replayID {
			return fmt.Errorf("回放事件的 replay_id %q 与分块 %q 不一致", ev.ReplayID, replayID)
		}
		if strings.TrimSpace(ev.Market) == "" || strings.TrimSpace(ev.InstrumentID) == "" || ev.BarEndTime.IsZero() {
			return errors.New("回放事件缺少 market、instrument_id 或 bar_end_time")
		}
		if !validReplayEventAction(ev.Action) {
			return fmt.Errorf("回放事件的 action %q 无效", ev.Action)
		}
	}
	progress := bars[len(bars)-1].BarEndTime
	return s.transaction(ctx, func(tx *gorm.DB) error {
		for i, bar := range bars {
			if err := tx.Exec(
				sqlInsertReplayBar,
				replayID, millis(bar.BarEndTime), bar.Status,
				string(bar.TargetsJSON), string(bar.PositionsJSON), string(bar.SummaryJSON), string(preparedParams[i]),
				bar.Return, bar.Equity, bar.Turnover, bar.Fee, bar.SpotValue, bar.SwapValue, bar.SwapGrossValue,
				bar.Holdings, bar.Frozen, bar.SkipReason, bar.Unfilled, bar.Liquidated,
			).Error; err != nil {
				return err
			}
		}
		for _, ev := range events {
			if err := tx.Exec(
				sqlInsertReplayEvent,
				replayID, strings.ToLower(strings.TrimSpace(ev.Market)), strings.TrimSpace(ev.InstrumentID),
				millis(ev.BarEndTime), ev.Action, ev.PrevQuantity, ev.Quantity, ev.Price, ev.Value,
			).Error; err != nil {
				return err
			}
		}
		return tx.Exec(sqlUpdateReplayProgress, millis(progress), millis(now), replayID).Error
	})
}

// ListReplayBars 按周期顺序分页读取回放记录。brief 为 true 时不读目标、持仓与摘要 JSON（返回空值），
// 用于绘制权益曲线与概览，单页可以取得很大而不受报文大小限制。
func (s *Store) ListReplayBars(ctx context.Context, replayID string, offset, limit int, brief bool) ([]ReplayBar, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var total int64
	if err := s.db.WithContext(ctx).Raw(sqlCountReplayBars, replayID).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []struct {
		ReplayID       string  `gorm:"column:c_replay_id"`
		BarEndTime     int64   `gorm:"column:c_bar_end_time"`
		Status         string  `gorm:"column:c_status"`
		TargetsJSON    string  `gorm:"column:c_targets_json"`
		PositionsJSON  string  `gorm:"column:c_positions_json"`
		SummaryJSON    string  `gorm:"column:c_summary_json"`
		ParamsJSON     string  `gorm:"column:c_params_json"`
		Return         float64 `gorm:"column:c_return"`
		Equity         float64 `gorm:"column:c_equity"`
		Turnover       float64 `gorm:"column:c_turnover"`
		Fee            float64 `gorm:"column:c_fee"`
		SpotValue      float64 `gorm:"column:c_spot_value"`
		SwapValue      float64 `gorm:"column:c_swap_value"`
		SwapGrossValue float64 `gorm:"column:c_swap_gross_value"`
		Holdings       int     `gorm:"column:c_holdings"`
		Frozen         int     `gorm:"column:c_frozen"`
		SkipReason     string  `gorm:"column:c_skip_reason"`
		Unfilled       int     `gorm:"column:c_unfilled"`
		Liquidated     int     `gorm:"column:c_liquidated"`
	}
	query := sqlListReplayBars
	if brief {
		query = sqlListReplayBarsBrief
	}
	if err := s.db.WithContext(ctx).Raw(query, replayID, limit, offset).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	bars := make([]ReplayBar, 0, len(rows))
	for _, row := range rows {
		bars = append(bars, ReplayBar{
			ReplayID: row.ReplayID, BarEndTime: fromMillis(row.BarEndTime), Status: row.Status, TargetsJSON: json.RawMessage(row.TargetsJSON), PositionsJSON: json.RawMessage(row.PositionsJSON), SummaryJSON: json.RawMessage(row.SummaryJSON), ParamsJSON: json.RawMessage(row.ParamsJSON),
			Return: row.Return, Equity: row.Equity, Turnover: row.Turnover, Fee: row.Fee, SpotValue: row.SpotValue, SwapValue: row.SwapValue, SwapGrossValue: row.SwapGrossValue, Holdings: row.Holdings, Frozen: row.Frozen, SkipReason: row.SkipReason, Unfilled: row.Unfilled, Liquidated: row.Liquidated,
		})
	}
	return bars, total, nil
}

// ListAllReplayBarsBrief 按时间升序读取回放全量周期的轻量曲线字段（仅 bar_end_time/status/return/equity/turnover），
// 供 IS/OOS 切分重算与多回放共同区间对比共用。
func (s *Store) ListAllReplayBarsBrief(ctx context.Context, replayID string) ([]ReplayBar, error) {
	var rows []struct {
		BarEndTime int64   `gorm:"column:c_bar_end_time"`
		Status     string  `gorm:"column:c_status"`
		Return     float64 `gorm:"column:c_return"`
		Equity     float64 `gorm:"column:c_equity"`
		Turnover   float64 `gorm:"column:c_turnover"`
	}
	if err := s.db.WithContext(ctx).Raw(sqlListAllReplayBarsBrief, replayID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	bars := make([]ReplayBar, 0, len(rows))
	for _, row := range rows {
		bars = append(bars, ReplayBar{
			ReplayID:   replayID,
			BarEndTime: fromMillis(row.BarEndTime),
			Status:     row.Status,
			Return:     row.Return,
			Equity:     row.Equity,
			Turnover:   row.Turnover,
		})
	}
	return bars, nil
}

// 单标的回放信号动作类型（只记仓位状态变化与缺价清算，不记持仓期间的加减仓）。
const (
	EventOpenLong           = "open_long"
	EventCloseLong          = "close_long"
	EventOpenShort          = "open_short"
	EventCloseShort         = "close_short"
	EventReverseLongToShort = "reverse_long_to_short"
	EventReverseShortToLong = "reverse_short_to_long"
	EventLiquidated         = "liquidated"
)

func validReplayEventAction(action string) bool {
	switch action {
	case EventOpenLong, EventCloseLong, EventOpenShort, EventCloseShort, EventReverseLongToShort, EventReverseShortToLong, EventLiquidated:
		return true
	default:
		return false
	}
}

// ReplayInstrumentEvent 是单个标的在某个市场的一次仓位状态变化或缺价清算事件。
type ReplayInstrumentEvent struct {
	ReplayID     string
	Market       string
	InstrumentID string
	BarEndTime   time.Time
	Action       string
	PrevQuantity float64
	Quantity     float64
	Price        float64
	Value        float64
}

// ListReplayInstrumentEvents 按主键前缀范围查询回放中单个标的在指定市场的仓位状态变化与缺价清算事件。
func (s *Store) ListReplayInstrumentEvents(ctx context.Context, replayID, instrumentID, market string) ([]ReplayInstrumentEvent, error) {
	replayID = strings.TrimSpace(replayID)
	instrumentID = strings.TrimSpace(instrumentID)
	market = strings.ToLower(strings.TrimSpace(market))
	if replayID == "" || instrumentID == "" || market == "" {
		return nil, errors.New("replay_id、instrument_id 与 market 不能为空")
	}
	var rows []struct {
		ReplayID     string  `gorm:"column:c_replay_id"`
		Market       string  `gorm:"column:c_market"`
		InstrumentID string  `gorm:"column:c_instrument_id"`
		BarEndTime   int64   `gorm:"column:c_bar_end_time"`
		Action       string  `gorm:"column:c_action"`
		PrevQuantity float64 `gorm:"column:c_prev_qty"`
		Quantity     float64 `gorm:"column:c_qty"`
		Price        float64 `gorm:"column:c_price"`
		Value        float64 `gorm:"column:c_value"`
	}
	if err := s.db.WithContext(ctx).Raw(sqlListReplayInstrumentEvents, replayID, market, instrumentID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	events := make([]ReplayInstrumentEvent, 0, len(rows))
	for _, row := range rows {
		events = append(events, ReplayInstrumentEvent{
			ReplayID:     row.ReplayID,
			Market:       row.Market,
			InstrumentID: row.InstrumentID,
			BarEndTime:   fromMillis(row.BarEndTime),
			Action:       row.Action,
			PrevQuantity: row.PrevQuantity,
			Quantity:     row.Quantity,
			Price:        row.Price,
			Value:        row.Value,
		})
	}
	return events, nil
}
