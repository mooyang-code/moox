package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/glebarez/go-sqlite"
)

func openSQLiteReadOnly(path string) (*sql.DB, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("解析 SQLite 数据库路径 %s 失败：%w", path, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("访问 SQLite 数据库 %s 失败：%w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("SQLite 路径 %s 是目录而非文件", path)
	}
	// 用 net/url.URL 构造 file:// URI，保证路径含 #、%、?、空格等字符时不会截断 URI 导致 mode=ro 失效或误建空文件。
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 数据库 %s 失败：%w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 SQLite 数据库 %s 失败：%w", path, err)
	}
	return db, nil
}

// LoadOnlineSQLite 在单个只读事务内从 strategy.db 的 t_strategy_sessions 与 t_strategy_results 加载线上/模拟盘逐期目标记录。
func LoadOnlineSQLite(dbPath, instanceID, sessionID string) (RunMeta, []BarRecord, error) {
	instanceID = strings.TrimSpace(instanceID)
	sessionID = strings.TrimSpace(sessionID)
	if instanceID == "" || sessionID == "" {
		return RunMeta{}, nil, errors.New("从 SQLite 加载线上结果必须同时指定 --instance-id 与 --session-id")
	}
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return RunMeta{}, nil, err
	}
	defer db.Close()

	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RunMeta{}, nil, fmt.Errorf("开启只读事务失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dslHash string
	var warmedThrough sql.NullInt64
	if err := tx.QueryRow(
		`SELECT c_dsl_hash, c_warmed_through FROM t_strategy_sessions WHERE c_session_id = ? AND c_instance_id = ?`,
		sessionID, instanceID,
	).Scan(&dslHash, &warmedThrough); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunMeta{}, nil, fmt.Errorf("未找到会话 (instance_id=%s, session_id=%s)", instanceID, sessionID)
		}
		return RunMeta{}, nil, fmt.Errorf("查询 t_strategy_sessions 失败：%w", err)
	}

	var firstBarMS sql.NullInt64
	if err := tx.QueryRow(
		`SELECT MIN(c_bar_end_time) FROM t_strategy_results WHERE c_instance_id = ? AND c_session_id = ?`,
		instanceID, sessionID,
	).Scan(&firstBarMS); err != nil {
		return RunMeta{}, nil, fmt.Errorf("查询会话首根周期失败：%w", err)
	}

	rows, err := tx.Query(
		`SELECT c_bar_end_time, c_status, c_skip_reason, c_input_json, c_targets_json
		 FROM t_strategy_results
		 WHERE c_instance_id = ? AND c_session_id = ?
		 ORDER BY c_bar_end_time ASC`,
		instanceID, sessionID,
	)
	if err != nil {
		return RunMeta{}, nil, fmt.Errorf("查询 t_strategy_results 失败：%w", err)
	}
	defer rows.Close()

	var bars []BarRecord
	for rows.Next() {
		var barEndMS int64
		var status, skipReason, inputJSON, targetsJSON string
		if err := rows.Scan(&barEndMS, &status, &skipReason, &inputJSON, &targetsJSON); err != nil {
			return RunMeta{}, nil, fmt.Errorf("扫描 t_strategy_results 失败：%w", err)
		}
		targets, err := decodeTargetsJSON([]byte(targetsJSON))
		if err != nil {
			return RunMeta{}, nil, fmt.Errorf("解析线上 bar %s 的 targets_json 失败：%w", formatMS(barEndMS), err)
		}
		var input *InputSummary
		if trimmed := strings.TrimSpace(inputJSON); trimmed != "" && trimmed != "{}" {
			var parsed InputSummary
			if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return RunMeta{}, nil, fmt.Errorf("解析线上 bar %s 的 input_json 失败：%w", formatMS(barEndMS), err)
			}
			input = &parsed
		}
		bars = append(bars, BarRecord{
			BarEndMS:   barEndMS,
			BarEndTime: formatMS(barEndMS),
			Status:     status,
			SkipReason: skipReason,
			Input:      input,
			Targets:    targets,
		})
	}
	if err := rows.Err(); err != nil {
		return RunMeta{}, nil, err
	}

	meta := RunMeta{
		Source:              "sqlite:t_strategy_results",
		InstanceID:          instanceID,
		SessionID:           sessionID,
		DSLHash:             dslHash,
		SupportsInputRecord: true,
	}
	if firstBarMS.Valid {
		meta.SessionFirstBarMS = firstBarMS.Int64
	}
	if warmedThrough.Valid {
		meta.WarmedThroughMS = warmedThrough.Int64
	}
	return meta, bars, nil
}

// LoadReplaySQLite 在单个只读事务内从 strategy.db 的 t_strategy_replays 与 t_strategy_replay_bars 加载回放逐期目标与持仓簿记录。
func LoadReplaySQLite(dbPath, replayID string) (RunMeta, []BarRecord, error) {
	replayID = strings.TrimSpace(replayID)
	if replayID == "" {
		return RunMeta{}, nil, errors.New("从 SQLite 加载回放结果必须指定 --replay-id")
	}
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return RunMeta{}, nil, err
	}
	defer db.Close()

	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RunMeta{}, nil, fmt.Errorf("开启只读事务失败：%w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dslHash, factorsJSON, replayStatus string
	var compactBars int
	if err := tx.QueryRow(
		`SELECT c_dsl_hash, c_compact_bars, c_factors_json, c_status FROM t_strategy_replays WHERE c_replay_id = ?`,
		replayID,
	).Scan(&dslHash, &compactBars, &factorsJSON, &replayStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunMeta{}, nil, fmt.Errorf("未找到回放任务 (replay_id=%s)", replayID)
		}
		return RunMeta{}, nil, fmt.Errorf("查询 t_strategy_replays 失败：%w", err)
	}
	var factors map[string]string
	if trimmed := strings.TrimSpace(factorsJSON); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &factors); err != nil {
			return RunMeta{}, nil, fmt.Errorf("解析回放 c_factors_json 失败：%w", err)
		}
	}

	rows, err := tx.Query(
		`SELECT c_bar_end_time, c_status, c_skip_reason, c_targets_json, c_positions_json, c_equity, c_return, c_fee, c_turnover
		 FROM t_strategy_replay_bars
		 WHERE c_replay_id = ?
		 ORDER BY c_bar_end_time ASC`,
		replayID,
	)
	if err != nil {
		return RunMeta{}, nil, fmt.Errorf("查询 t_strategy_replay_bars 失败：%w", err)
	}
	defer rows.Close()

	var bars []BarRecord
	for rows.Next() {
		var barEndMS int64
		var status, skipReason, targetsJSON, positionsJSON string
		var equity, ret, fee, turnover sql.NullFloat64
		if err := rows.Scan(&barEndMS, &status, &skipReason, &targetsJSON, &positionsJSON, &equity, &ret, &fee, &turnover); err != nil {
			return RunMeta{}, nil, fmt.Errorf("扫描 t_strategy_replay_bars 失败：%w", err)
		}
		targets, err := decodeTargetsJSON([]byte(targetsJSON))
		if err != nil {
			return RunMeta{}, nil, fmt.Errorf("解析回放 bar %s 的 targets_json 失败：%w", formatMS(barEndMS), err)
		}
		fill := &FillSnapshot{
			Equity:    nullFloatPtr(equity),
			Return:    nullFloatPtr(ret),
			Fee:       nullFloatPtr(fee),
			Turnover:  nullFloatPtr(turnover),
			Positions: decodePositionsMap(positionsJSON),
		}
		if fill.Equity == nil && fill.Return == nil && fill.Fee == nil && fill.Turnover == nil && fill.Positions == nil {
			fill = nil
		}
		bars = append(bars, BarRecord{
			BarEndMS:   barEndMS,
			BarEndTime: formatMS(barEndMS),
			Status:     status,
			SkipReason: skipReason,
			Targets:    targets,
			Fill:       fill,
		})
	}
	if err := rows.Err(); err != nil {
		return RunMeta{}, nil, err
	}

	meta := RunMeta{
		Source:       "sqlite:t_strategy_replay_bars",
		ReplayID:     replayID,
		ReplayStatus: replayStatus,
		DSLHash:      dslHash,
		Factors:      factors,
		CompactBars:  compactBars != 0,
	}
	return meta, bars, nil
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

type jsonlEnvelope struct {
	Type               string            `json:"type,omitempty"`
	DSLHash            string            `json:"dsl_hash,omitempty"`
	InstanceID         string            `json:"instance_id,omitempty"`
	SessionID          string            `json:"session_id,omitempty"`
	ReplayID           string            `json:"replay_id,omitempty"`
	ReplayStatus       string            `json:"replay_status,omitempty"`
	CompactBars        bool              `json:"compact_bars,omitempty"`
	Factors            map[string]string `json:"factors,omitempty"`
	InitialStateSHA256 string            `json:"initial_state_sha256,omitempty"`
	BarEndMS           int64             `json:"bar_end_ms,omitempty"`
	BarEndTime         string            `json:"bar_end_time,omitempty"`
	Status             string            `json:"status,omitempty"`
	SkipReason         string            `json:"skip_reason,omitempty"`
	Input              *InputSummary     `json:"input,omitempty"`
	Targets            *[]TargetItem     `json:"targets,omitempty"`
	Fill               *FillSnapshot     `json:"fill,omitempty"`
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("JSON 末尾存在多余内容")
	}
	return nil
}

// LoadBarsJSONL 严格加载 JSONL 或 JSON 数组格式的逐期目标文件（支持可选首行 {"type":"meta",...}，拒绝未知字段与 ok 记录缺失 targets）。
func LoadBarsJSONL(path string) (RunMeta, []BarRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return RunMeta{}, nil, fmt.Errorf("读取文件 %s 失败：%w", path, err)
	}
	meta := RunMeta{Source: "jsonl:" + path}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return meta, nil, nil
	}

	var items []jsonlEnvelope
	if trimmed[0] == '[' {
		if err := decodeStrictJSON(trimmed, &items); err != nil {
			return RunMeta{}, nil, fmt.Errorf("解析 JSON 数组 %s 失败：%w", path, err)
		}
	} else {
		sc := bufio.NewScanner(bytes.NewReader(trimmed))
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var item jsonlEnvelope
			if err := decodeStrictJSON(line, &item); err != nil {
				return RunMeta{}, nil, fmt.Errorf("解析 %s 第 %d 行 JSON 失败：%w", path, lineNo, err)
			}
			items = append(items, item)
		}
		if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
			return RunMeta{}, nil, fmt.Errorf("读取 %s 失败：%w", path, err)
		}
	}

	bars := make([]BarRecord, 0, len(items))
	seenMeta := false
	for idx, it := range items {
		if it.Type == "meta" {
			if seenMeta {
				return RunMeta{}, nil, fmt.Errorf("文件 %s 包含多条 type=meta 记录（只允许至多一条元信息）", path)
			}
			seenMeta = true
			meta.DSLHash = it.DSLHash
			meta.InstanceID = it.InstanceID
			meta.SessionID = it.SessionID
			meta.ReplayID = it.ReplayID
			meta.ReplayStatus = it.ReplayStatus
			meta.CompactBars = it.CompactBars
			meta.Factors = it.Factors
			meta.InitialStateSHA256 = it.InitialStateSHA256
			continue
		}
		if it.Type != "" && it.Type != "bar" {
			return RunMeta{}, nil, fmt.Errorf("文件 %s 第 %d 条记录的 type=%q 不受支持", path, idx+1, it.Type)
		}
		ms, err := resolveBarEndMS(it.BarEndMS, it.BarEndTime)
		if err != nil {
			return RunMeta{}, nil, fmt.Errorf("文件 %s 第 %d 条记录周期时间无效：%w", path, idx+1, err)
		}
		if it.Status != "ok" && it.Status != "skipped" {
			return RunMeta{}, nil, fmt.Errorf("文件 %s 周期 %s 的 status=%q 非法（仅允许 ok 或 skipped）", path, formatMS(ms), it.Status)
		}
		if it.Status == "ok" && it.Targets == nil {
			return RunMeta{}, nil, fmt.Errorf("文件 %s 周期 %s 的 status=ok 但缺少 targets 字段（拒绝把缺失目标静默当空仓）", path, formatMS(ms))
		}
		var targets []TargetItem
		if it.Targets != nil {
			targets = *it.Targets
		}
		if it.Input != nil {
			meta.SupportsInputRecord = true
		}
		bars = append(bars, BarRecord{
			BarEndMS:   ms,
			BarEndTime: formatMS(ms),
			Status:     it.Status,
			SkipReason: it.SkipReason,
			Input:      it.Input,
			Targets:    targets,
			Fill:       it.Fill,
		})
	}
	return meta, bars, nil
}

// AttachFillsJSONL 从独立 JSONL/JSON 文件为指定侧补充成交/持仓簿快照（按 bar_end_ms / bar_end_time 对齐，拒绝重复周期与未知字段）。
func AttachFillsJSONL(path string, bars []BarRecord) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取成交快照 %s 失败：%w", path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	type fillRow struct {
		BarEndMS   int64             `json:"bar_end_ms,omitempty"`
		BarEndTime string            `json:"bar_end_time,omitempty"`
		Equity     *float64          `json:"equity,omitempty"`
		Return     *float64          `json:"return,omitempty"`
		Fee        *float64          `json:"fee,omitempty"`
		Turnover   *float64          `json:"turnover,omitempty"`
		Positions  map[string]string `json:"positions,omitempty"`
	}
	var rows []fillRow
	if trimmed[0] == '[' {
		if err := decodeStrictJSON(trimmed, &rows); err != nil {
			return fmt.Errorf("解析成交快照数组 %s 失败：%w", path, err)
		}
	} else {
		sc := bufio.NewScanner(bytes.NewReader(trimmed))
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var r fillRow
			if err := decodeStrictJSON(line, &r); err != nil {
				return fmt.Errorf("解析成交快照 %s 第 %d 行失败：%w", path, lineNo, err)
			}
			rows = append(rows, r)
		}
		if err := sc.Err(); err != nil {
			return err
		}
	}
	byMS := make(map[int64]*FillSnapshot, len(rows))
	for _, r := range rows {
		ms, err := resolveBarEndMS(r.BarEndMS, r.BarEndTime)
		if err != nil {
			return fmt.Errorf("成交快照 %s 缺少有效时间：%w", path, err)
		}
		if _, dup := byMS[ms]; dup {
			return fmt.Errorf("成交快照 %s 存在重复周期 %s", path, formatMS(ms))
		}
		byMS[ms] = &FillSnapshot{
			Equity:    r.Equity,
			Return:    r.Return,
			Fee:       r.Fee,
			Turnover:  r.Turnover,
			Positions: r.Positions,
		}
	}
	for i := range bars {
		if f, ok := byMS[bars[i].BarEndMS]; ok {
			bars[i].Fill = f
		}
	}
	return nil
}

func resolveBarEndMS(ms int64, text string) (int64, error) {
	text = strings.TrimSpace(text)
	if ms > 0 {
		if text != "" {
			t, err := parseFlexibleTime(text)
			if err != nil {
				return 0, err
			}
			if t.UnixMilli() != ms {
				return 0, fmt.Errorf("bar_end_ms(%d) 与 bar_end_time(%q=%d) 冲突", ms, text, t.UnixMilli())
			}
		}
		return ms, nil
	}
	if text == "" {
		return 0, errors.New("bar_end_ms 与 bar_end_time 均为空")
	}
	t, err := parseFlexibleTime(text)
	if err != nil {
		return 0, err
	}
	return t.UnixMilli(), nil
}

func decodeTargetsJSON(raw []byte) ([]TargetItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []TargetItem{}, nil
	}
	var items []TargetItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	if items == nil {
		return []TargetItem{}, nil
	}
	return items, nil
}

// decodePositionsMap 兼容回放持仓簿快照 {"cash": ..., "positions": {key: ...}} 与扁平 {key: ...} 两种结构，
// 统一解包到按标的键索引的规范字符串映射，避免顶层 cash/positions 键与线上持仓错位产生伪 fill_diff。
func decodePositionsMap(raw string) map[string]string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if trimmed == "{}" {
		return map[string]string{}
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var generic map[string]any
	if err := dec.Decode(&generic); err != nil {
		return nil
	}
	source := generic
	if inner, ok := generic["positions"].(map[string]any); ok {
		if _, hasCash := generic["cash"]; hasCash || len(generic) == 1 {
			source = inner
		}
	}
	out := make(map[string]string, len(source))
	for k, v := range source {
		b, err := json.Marshal(v)
		if err == nil {
			out[k] = string(b)
		}
	}
	return out
}
