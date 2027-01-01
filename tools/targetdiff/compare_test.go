package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

func floatPtr(v float64) *float64 { return &v }

func TestCompareThreeCategoriesExactAndNoFalseAlertOnFillDiff(t *testing.T) {
	t0 := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	ts := func(h int) int64 { return t0.Add(time.Duration(h) * time.Hour).UnixMilli() }

	initHash, err := CanonicalJSONHash([]byte(`{"batches":[],"stop_ref":1234567890123456789}`))
	require.NoError(t, err)
	onlineMeta := RunMeta{Source: "online", DSLHash: "dsl_v1", SessionFirstBarMS: ts(0), InitialStateSHA256: initHash}
	replayMeta := RunMeta{Source: "replay", DSLHash: "dsl_v1", InitialStateSHA256: initHash}

	// 验证：
	//   - 小数尾零规范化（"0.1000" == "0.1"）；
	//   - bar_start 的 Z 与 +00:00 等价（不误判 input_diff）；
	//   - 成交/净值差异仅归类 fill_diff，结论仍为 pass，退出码为 0。
	online := []BarRecord{
		{
			BarEndMS: ts(0), Status: "ok",
			Input:   &InputSummary{Bar: "1h", BarStart: "2025-02-28T23:00:00Z", FrameDigest: "f0"},
			Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.1000"}, {InstrumentID: "ETH-USDT", Market: "swap", TargetWeight: "-0.0500"}},
			Fill:    &FillSnapshot{Equity: floatPtr(1.000), Return: floatPtr(0.000)},
		},
		{
			BarEndMS: ts(1), Status: "ok",
			Input:   &InputSummary{Bar: "1h", BarStart: "2025-03-01T00:00:00+00:00", FrameDigest: "f1"},
			Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.1"}},
			Fill:    &FillSnapshot{Equity: floatPtr(1.012), Return: floatPtr(0.012), Fee: floatPtr(0.0008)},
		},
	}
	replay := []BarRecord{
		{
			BarEndMS: ts(0), Status: "ok",
			Input:   &InputSummary{Bar: "1h", BarStart: "2025-02-28T23:00:00+00:00", FrameDigest: "f0"},
			Targets: []TargetItem{{InstrumentID: "ETH-USDT", Market: "swap", TargetWeight: "-0.05"}, {InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.1"}},
			Fill:    &FillSnapshot{Equity: floatPtr(1.000), Return: floatPtr(0.000)},
		},
		{
			BarEndMS: ts(1), Status: "ok",
			Input:   &InputSummary{Bar: "1h", BarStart: "2025-03-01T00:00:00Z", FrameDigest: "f1"},
			Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.10"}},
			Fill:    &FillSnapshot{Equity: floatPtr(1.018), Return: floatPtr(0.018), Fee: floatPtr(0.0004)},
		},
	}

	rep, err := Compare(onlineMeta, online, replayMeta, replay, CompareOptions{})
	require.NoError(t, err)
	require.True(t, rep.OK)
	require.Equal(t, VerdictPass, rep.Verdict)
	require.False(t, rep.HasComputeDiff)
	require.True(t, rep.InitialStateAligned)
	require.Equal(t, InitialStateVerified, rep.InitialStateStatus)
	require.Equal(t, InputVerifyFrameDigest, rep.InputVerification)
	require.Equal(t, 2, rep.TotalBars)
	require.Equal(t, 1, rep.MatchedBars)
	require.Equal(t, 0, rep.InputDiffBars)
	require.Equal(t, 0, rep.ComputeDiffBars)
	require.Equal(t, 1, rep.FillDiffBars)
	require.Contains(t, rep.FillDiffs[0].FillDetail, "equity")
}

func TestCompareOverlapWindowPreventsFalseCascadeAndReturnsInconclusive(t *testing.T) {
	t0 := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	ts := func(h int) int64 { return t0.Add(time.Duration(h) * time.Hour).UnixMilli() }

	// 回归 B2：replay 比 online 会话早 1 根（bar 0），交集为 [bar 1..3]，交集内 3 根目标全错：
	// 交集外 bar 0 不得触发 input_diff/cascade，交集内全部 3 根必须检出为 compute_diff（fail_compute_diff）！
	online := []BarRecord{
		{BarEndMS: ts(1), Status: "ok", Input: &InputSummary{FrameDigest: "f1"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(2), Status: "ok", Input: &InputSummary{FrameDigest: "f2"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(3), Status: "ok", Input: &InputSummary{FrameDigest: "f3"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
	}
	replay := []BarRecord{
		{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{FrameDigest: "f0"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.1"}}},
		{BarEndMS: ts(1), Status: "ok", Input: &InputSummary{FrameDigest: "f1"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.9"}}},
		{BarEndMS: ts(2), Status: "ok", Input: &InputSummary{FrameDigest: "f2"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.9"}}},
		{BarEndMS: ts(3), Status: "ok", Input: &InputSummary{FrameDigest: "f3"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.9"}}},
	}
	rep, err := Compare(RunMeta{DSLHash: "d1"}, online, RunMeta{DSLHash: "d1"}, replay, CompareOptions{})
	require.NoError(t, err)
	require.Equal(t, VerdictFailComputeDiff, rep.Verdict)
	require.Equal(t, 1, rep.OutOfOverlapReplayBars)
	require.Equal(t, 0, rep.InputDiffBars)
	require.Equal(t, 0, rep.InputDiffCascadeBars)
	require.Equal(t, 3, rep.ComputeDiffBars)

	// 回归 B2：完全不重叠的时间区间必须返回 inconclusive（绝不返回 pass）。
	repDisjoint, err := Compare(RunMeta{DSLHash: "d1"}, online, RunMeta{DSLHash: "d1"}, replay[:1], CompareOptions{})
	require.NoError(t, err)
	require.False(t, repDisjoint.OK)
	require.Equal(t, VerdictInconclusive, repDisjoint.Verdict)

	// 回归 B2 + I9：交集内 bar 1 有输入差异（即使当期目标相同！），bar 2 产生连锁差异 -> 必须返回 inconclusive（退出码 4），绝不返回 pass。
	onlineCasc := []BarRecord{
		{BarEndMS: ts(1), Status: "ok", Input: &InputSummary{FrameDigest: "live1"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(2), Status: "ok", Input: &InputSummary{FrameDigest: "same2"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
	}
	replayCasc := []BarRecord{
		{BarEndMS: ts(1), Status: "ok", Input: &InputSummary{FrameDigest: "arch1"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(2), Status: "ok", Input: &InputSummary{FrameDigest: "same2"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.5"}}},
	}
	repCasc, err := Compare(RunMeta{DSLHash: "d1"}, onlineCasc, RunMeta{DSLHash: "d1"}, replayCasc, CompareOptions{})
	require.NoError(t, err)
	require.False(t, repCasc.OK)
	require.Equal(t, VerdictInconclusive, repCasc.Verdict)
	require.Equal(t, 1, repCasc.InputDiffBars)
	require.Equal(t, 1, repCasc.InputDiffCascadeBars)
}

func TestCompareStrictValidationDuplicatesCompactBarsAndSkipReasons(t *testing.T) {
	t0 := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	ts := func(h int) int64 { return t0.Add(time.Duration(h) * time.Hour).UnixMilli() }

	// 回归 B4：重复目标键必须报错，不得静默覆盖。
	dupTargetBar := []BarRecord{{
		BarEndMS: ts(0), Status: "ok",
		Targets: []TargetItem{
			{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.1"},
			{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"},
		},
	}}
	singleTargetBar := []BarRecord{{
		BarEndMS: ts(0), Status: "ok",
		Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}},
	}}
	_, err := Compare(RunMeta{DSLHash: "d1"}, dupTargetBar, RunMeta{DSLHash: "d1"}, singleTargetBar, CompareOptions{})
	require.ErrorContains(t, err, "重复键")

	// 回归 B4：重复周期必须报错，不得静默覆盖。
	dupTimeBars := []BarRecord{
		{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.9"}}},
		{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
	}
	_, err = Compare(RunMeta{DSLHash: "d1"}, dupTimeBars, RunMeta{DSLHash: "d1"}, singleTargetBar, CompareOptions{})
	require.ErrorContains(t, err, "重复周期")

	// 回归 B4：JSONL 严格校验（compact_bars、ok 缺 targets、未知字段均拒绝）。
	dir := t.TempDir()
	compactPath := filepath.Join(dir, "compact.jsonl")
	require.NoError(t, os.WriteFile(compactPath, []byte(`{"type":"meta","dsl_hash":"d1","compact_bars":true}`+"\n"+`{"bar_end_ms":`+itoa64(ts(0))+`,"status":"ok","targets":[]}`+"\n"), 0o644))
	cm, cb, err := LoadBarsJSONL(compactPath)
	require.NoError(t, err)
	require.True(t, cm.CompactBars)
	_, err = Compare(RunMeta{DSLHash: "d1"}, singleTargetBar, cm, cb, CompareOptions{})
	require.ErrorContains(t, err, "compact_bars")

	missingTargetsPath := filepath.Join(dir, "missing_targets.jsonl")
	require.NoError(t, os.WriteFile(missingTargetsPath, []byte(`{"bar_end_ms":`+itoa64(ts(0))+`,"status":"ok"}`+"\n"), 0o644))
	_, _, err = LoadBarsJSONL(missingTargetsPath)
	require.ErrorContains(t, err, "缺少 targets")

	unknownFieldPath := filepath.Join(dir, "unknown.jsonl")
	require.NoError(t, os.WriteFile(unknownFieldPath, []byte(`{"bar_end_ms":`+itoa64(ts(0))+`,"status":"ok","targets":[],"typo_field":1}`+"\n"), 0o644))
	_, _, err = LoadBarsJSONL(unknownFieldPath)
	require.Error(t, err)

	// 回归 I6：真实线上跳过原因（infra_retry_exhausted / factor_skipped -> input_diff；market_failed 无 frame_digest -> unverified_diff）。
	onlineSkip := []BarRecord{
		{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(1), Status: "skipped", SkipReason: "infra_retry_exhausted", Targets: []TargetItem{}},
		{BarEndMS: ts(2), Status: "skipped", SkipReason: "market_failed", Targets: []TargetItem{}},
	}
	replayOK := []BarRecord{
		{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(1), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(2), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
	}
	repSkip, err := Compare(RunMeta{DSLHash: "d1"}, onlineSkip, RunMeta{DSLHash: "d1"}, replayOK, CompareOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, repSkip.InputDiffBars)
	require.Equal(t, 1, repSkip.UnverifiedDiffBars)
	require.Equal(t, 0, repSkip.ComputeDiffBars)
	require.Equal(t, VerdictInconclusive, repSkip.Verdict)

	// 回归 I8：单侧无哈希时传入任意 --initial-state-file 不得压掉未对齐告警；CanonicalJSONHash 保持大整数精度。
	h1, err := CanonicalJSONHash([]byte(`{"id":9007199254740993}`))
	require.NoError(t, err)
	h2, err := CanonicalJSONHash([]byte(`{"id":9007199254740992}`))
	require.NoError(t, err)
	require.NotEqual(t, h1, h2, "大整数 2^53+1 与 2^53 的规范哈希必须不同")

	repInit, err := Compare(RunMeta{DSLHash: "d1"}, singleTargetBar, RunMeta{DSLHash: "d1"}, singleTargetBar, CompareOptions{InitialStateHash: h1})
	require.NoError(t, err)
	require.False(t, repInit.InitialStateAligned)
	require.Equal(t, InitialStateUnaligned, repInit.InitialStateStatus)
	require.NotEmpty(t, repInit.Warnings)

	// 容差检查。
	tol, err := quant.Parse("0.05")
	require.NoError(t, err)
	repTol, err := Compare(
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.20"}}}},
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.24"}}}},
		CompareOptions{WeightTol: tol},
	)
	require.NoError(t, err)
	require.Equal(t, VerdictPass, repTol.Verdict)
}

func TestCLISQLiteRealSchemaSpecialPathAndExitCodes(t *testing.T) {
	// 回归 B3 + M7：使用含 '#' 与 '%' 的目录路径加载真实的 modules/strategy/schema/strategy.sql。
	rootDir := t.TempDir()
	specialDir := filepath.Join(rootDir, "db#1%20")
	require.NoError(t, os.MkdirAll(specialDir, 0o755))
	dbPath := filepath.Join(specialDir, "strategy.db")

	schemaRaw, err := os.ReadFile(filepath.Join("..", "..", "modules", "strategy", "schema", "strategy.sql"))
	require.NoError(t, err)
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(string(schemaRaw))
	require.NoError(t, err)

	t0 := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
	ts := func(h int) int64 { return t0.Add(time.Duration(h) * time.Hour).UnixMilli() }

	// 写入满足真实外键与约束的策略定义、版本、实例、会话、结果与回放记录。
	_, err = db.Exec(`PRAGMA foreign_keys = ON`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_strategy_defs (c_strategy_id, c_name, c_dsl_yaml, c_dsl_hash) VALUES ('strat1', 'demo', 'name: demo', 'dsl_abc')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_strategy_def_versions (c_dsl_hash, c_dsl_yaml) VALUES ('dsl_abc', 'name: demo')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_strategy_instances (c_instance_id, c_strategy_id, c_space_id) VALUES ('inst1', 'strat1', 'crypto')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_strategy_sessions (c_session_id, c_instance_id, c_dsl_hash, c_resolved_json, c_warmed_through, c_started_at) VALUES ('sess1', 'inst1', 'dsl_abc', '{}', NULL, ?)`, ts(0))
	require.NoError(t, err)

	_, err = db.Exec(`INSERT INTO t_strategy_replays (c_replay_id, c_strategy_id, c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json, c_start_time, c_end_time, c_factors_json, c_status)
		VALUES
		('rep_ok', 'strat1', 'name: demo', 'dsl_abc', '24x7', '1h', 'crypto', '{}', ?, ?, '{"engb":"fp1"}', 'succeeded'),
		('rep_bug', 'strat1', 'name: demo', 'dsl_abc', '24x7', '1h', 'crypto', '{}', ?, ?, '{"engb":"fp1"}', 'succeeded'),
		('rep_failed', 'strat1', 'name: demo', 'dsl_abc', '24x7', '1h', 'crypto', '{}', ?, ?, '{"engb":"fp1"}', 'failed')`,
		ts(0), ts(6), ts(0), ts(6), ts(0), ts(6))
	require.NoError(t, err)

	inputOK := `{"bar":"1h","calendar":"24x7","bar_start":"2025-03-31T23:00:00Z","views":{"swap_1h":{"factors":{"engb":"fp1"}}}}`
	inputFPChanged := `{"bar":"1h","calendar":"24x7","bar_start":"2025-04-01T04:00:00Z","views":{"swap_1h":{"factors":{"engb":"fp_old"}}}}`
	targetsA := `[{"instrument_id":"BTC-USDT","market":"swap","target_weight":"0.2000"}]`
	targetsB := `[{"instrument_id":"BTC-USDT","market":"swap","target_weight":"0.20"}]`
	targetsBug := `[{"instrument_id":"BTC-USDT","market":"swap","target_weight":"0.15"}]`

	_, err = db.Exec(`INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json, c_publish_status) VALUES
		('r0','inst1','sess1',?,?, 'ok','',?,?,'{}','none'),
		('r1','inst1','sess1',?,?, 'ok','',?,?,'{}','none'),
		('r2','inst1','sess1',?,?, 'ok','',?,?,'{}','none'),
		('r3','inst1','sess1',?,?, 'ok','',?,?,'{}','none'),
		('r4','inst1','sess1',?,?, 'ok','',?,?,'{}','none'),
		('r5','inst1','sess1',?,?, 'ok','',?,?,'{}','none')`,
		ts(0), ts(1), inputOK, targetsA,
		ts(1), ts(2), inputOK, targetsA,
		ts(2), ts(3), inputOK, targetsA,
		ts(3), ts(4), inputOK, targetsA,
		ts(4), ts(5), inputOK, targetsA,
		ts(5), ts(6), inputFPChanged, targetsA,
	)
	require.NoError(t, err)

	// c_positions_json 使用真实的 {cash, positions} 嵌套结构，验证 M11 正确解包不产生伪差异；并覆盖 NULL 净值列（M7）。
	posJSON := `{"cash":0.8,"positions":{"BTC-USDT|swap":{"qty":0.2}}}`
	_, err = db.Exec(`INSERT INTO t_strategy_replay_bars (c_replay_id, c_bar_end_time, c_status, c_skip_reason, c_targets_json, c_positions_json, c_summary_json, c_equity, c_return, c_fee, c_turnover) VALUES
		('rep_ok',?,'ok','',?,?,'{}',1.00,0.00,0.0002,0.20),
		('rep_ok',?,'ok','',?,?,'{}',1.02,0.02,0.0002,0.10),
		('rep_ok',?,'ok','',?,?,'{}',1.03,0.01,0.0002,0.10),
		('rep_ok',?,'ok','',?,?,'{}',1.04,0.01,0.0002,0.10),
		('rep_ok',?,'ok','',?,?,'{}',1.05,0.01,0.0002,0.10),
		('rep_ok',?,'ok','',?,'{}','{}',NULL,NULL,NULL,NULL),
		('rep_bug',?,'ok','',?,?,'{}',1.00,0.00,0.0002,0.20),
		('rep_bug',?,'ok','',?,?,'{}',1.02,0.02,0.0002,0.10)`,
		ts(0), targetsB, posJSON,
		ts(1), targetsB, posJSON,
		ts(2), targetsB, posJSON,
		ts(3), targetsB, posJSON,
		ts(4), targetsB, posJSON,
		ts(5), targetsBug,
		ts(0), targetsB, posJSON,
		ts(1), targetsBug, posJSON,
	)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	onlineFillsPath := filepath.Join(rootDir, "online_fills.jsonl")
	require.NoError(t, os.WriteFile(onlineFillsPath, []byte(
		`{"bar_end_ms":`+itoa64(ts(0))+`,"equity":1.00,"return":0.00,"fee":0.0002,"turnover":0.20,"positions":{"BTC-USDT|swap":"{\"qty\":0.2}"}}`+"\n"+
			`{"bar_end_ms":`+itoa64(ts(1))+`,"equity":1.015,"return":0.015,"fee":0.0006,"turnover":0.10,"positions":{"BTC-USDT|swap":"{\"qty\":0.2}"}}`+"\n",
	), 0o644))

	// 1. 正常场景（5/6=83.3% >= 80% 有效可比，含 #/% 路径只读打开、bar 0 持仓完全对齐、bar 1 仅净值差 fill_diff、bar 5 因子指纹不同 input_diff） -> 退出码 0，且结论明确带出输入不同期数！
	var out1, err1 bytes.Buffer
	code := runCLI([]string{
		"--online-db", dbPath, "--instance-id", "inst1", "--session-id", "sess1",
		"--replay-id", "rep_ok", "--online-fills", onlineFillsPath, "--json",
	}, &out1, &err1)
	require.Equal(t, exitOK, code, "stderr=%s", err1.String())
	// 确认未在 rootDir 误建名为 "db" 的空文件（B3 回归）。
	_, statErr := os.Stat(filepath.Join(rootDir, "db"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
	var rep1 CompareReport
	require.NoError(t, json.Unmarshal(out1.Bytes(), &rep1))
	require.Equal(t, VerdictPass, rep1.Verdict)
	require.Equal(t, 4, rep1.MatchedBars)
	require.Equal(t, 1, rep1.FillDiffBars)
	require.Equal(t, 1, rep1.InputDiffBars)
	require.Equal(t, 0, rep1.ComputeDiffBars)
	require.Contains(t, rep1.VerdictReason, "输入不同 1 期")

	// 2. 缺陷场景：rep_bug 在 bar 1 同输入产出不同目标 -> 退出码 3！
	var out2, err2 bytes.Buffer
	code2 := runCLI([]string{
		"--online-db", dbPath, "--instance-id", "inst1", "--session-id", "sess1",
		"--replay-id", "rep_bug", "--to", t0.Add(2 * time.Hour).Format(time.RFC3339), "--json",
	}, &out2, &err2)
	require.Equal(t, exitComputeDiff, code2, "stderr=%s", err2.String())

	// 3. 回归 I10：状态为 failed 的回放必须被拒绝（退出码 1）。
	var out3, err3 bytes.Buffer
	code3 := runCLI([]string{
		"--online-db", dbPath, "--instance-id", "inst1", "--session-id", "sess1",
		"--replay-id", "rep_failed", "--json",
	}, &out3, &err3)
	require.Equal(t, exitRuntimeErr, code3)
	require.Contains(t, err3.String(), "succeeded")

	// 4. 校验 CLI 边界行为：-h 退出码 0、多余位置参数报错、无效 --fill-tol / --max-samples 报错。
	var outH, errH bytes.Buffer
	require.Equal(t, exitOK, runCLI([]string{"-h"}, &outH, &errH))
	var outExtra, errExtra bytes.Buffer
	require.Equal(t, exitRuntimeErr, runCLI([]string{"--online-db", dbPath, "unexpected_arg"}, &outExtra, &errExtra))
	require.Contains(t, errExtra.String(), "多余的位置参数")
	var outBadTol, errBadTol bytes.Buffer
	require.Equal(t, exitRuntimeErr, runCLI([]string{
		"--online-db", dbPath, "--instance-id", "inst1", "--session-id", "sess1",
		"--replay-id", "rep_ok", "--fill-tol", "-0.1",
	}, &outBadTol, &errBadTol))
	require.Contains(t, errBadTol.String(), "--fill-tol")
	var outBadMax, errBadMax bytes.Buffer
	require.Equal(t, exitRuntimeErr, runCLI([]string{
		"--online-db", dbPath, "--instance-id", "inst1", "--session-id", "sess1",
		"--replay-id", "rep_ok", "--max-samples", "0",
	}, &outBadMax, &errBadMax))
	require.Contains(t, errBadMax.String(), "--max-samples")
}

func TestCompareEdgeCasesWarmedEmptyInstrumentAndEmptyPositions(t *testing.T) {
	t0 := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	ts := func(h int) int64 { return t0.Add(time.Duration(h) * time.Hour).UnixMilli() }

	// 1. 存在 warmed_through 但无 initial_state_sha256 -> 必须判为 unaligned 并输出告警。
	bar0 := []BarRecord{{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}}}
	repWarmed, err := Compare(
		RunMeta{DSLHash: "d1", SessionFirstBarMS: ts(0), WarmedThroughMS: ts(0) - 3600_000}, bar0,
		RunMeta{DSLHash: "d1"}, bar0,
		CompareOptions{},
	)
	require.NoError(t, err)
	require.Equal(t, InitialStateUnaligned, repWarmed.InitialStateStatus)
	require.Contains(t, repWarmed.InitialStateNote, "warmed_through")

	// 2. --from 切入 replay 中途 -> 必须判为 unaligned。
	from1 := ts(1)
	bars2 := []BarRecord{
		{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
		{BarEndMS: ts(1), Status: "ok", Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.2"}}},
	}
	repMid, err := Compare(RunMeta{DSLHash: "d1"}, bars2[1:], RunMeta{DSLHash: "d1"}, bars2, CompareOptions{FromMS: &from1})
	require.NoError(t, err)
	require.Equal(t, InitialStateUnaligned, repMid.InitialStateStatus)
	require.Contains(t, repMid.InitialStateNote, "replay 首根周期")

	// 3. 空 instrument_id 必须拒绝。
	_, err = Compare(
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Targets: []TargetItem{{InstrumentID: " ", Market: "swap", TargetWeight: "0.2"}}}},
		RunMeta{DSLHash: "d1"}, bar0,
		CompareOptions{},
	)
	require.ErrorContains(t, err, "instrument_id")

	// 4. 空持仓 map{} vs 非空持仓 map{"BTC":...} 必须检出为 fill_diff。
	repPos, err := Compare(
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Targets: bar0[0].Targets, Fill: &FillSnapshot{Positions: map[string]string{}}}},
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Targets: bar0[0].Targets, Fill: &FillSnapshot{Positions: map[string]string{"BTC-USDT|swap": `{"qty":0.2}`}}}},
		CompareOptions{},
	)
	require.NoError(t, err)
	require.Equal(t, VerdictPass, repPos.Verdict)
	require.Equal(t, 1, repPos.FillDiffBars)
	require.Contains(t, repPos.FillDiffs[0].FillDetail, "pos[BTC-USDT|swap]")

	// 5. 回归第二轮重要 1：双侧全部 skipped（0 个 ok 可比周期）必须返回 inconclusive，绝不返回 pass！
	allSkip := make([]BarRecord, 5)
	for i := range allSkip {
		allSkip[i] = BarRecord{BarEndMS: ts(i), Status: "skipped", SkipReason: "factor_missing", Targets: []TargetItem{}}
	}
	repAllSkip, err := Compare(RunMeta{DSLHash: "d1"}, allSkip, RunMeta{DSLHash: "d1"}, allSkip, CompareOptions{})
	require.NoError(t, err)
	require.False(t, repAllSkip.OK)
	require.Equal(t, VerdictInconclusive, repAllSkip.Verdict)
	require.Equal(t, 0, repAllSkip.MatchedBars)
	require.Equal(t, 5, repAllSkip.MatchedSkippedBars)

	// 6. 回归第二轮重要 1：1 期一致 + 99 期输入不同且目标不同（可比占比 1% < 80%）必须返回 inconclusive，绝不返回 pass！
	oMany := make([]BarRecord, 100)
	rMany := make([]BarRecord, 100)
	oMany[0] = BarRecord{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{FrameDigest: "same"}, Targets: bar0[0].Targets}
	rMany[0] = BarRecord{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{FrameDigest: "same"}, Targets: bar0[0].Targets}
	for i := 1; i < 100; i++ {
		oMany[i] = BarRecord{BarEndMS: ts(i), Status: "ok", Input: &InputSummary{FrameDigest: "live"}, Targets: bar0[0].Targets}
		rMany[i] = BarRecord{BarEndMS: ts(i), Status: "ok", Input: &InputSummary{FrameDigest: "arch"}, Targets: []TargetItem{{InstrumentID: "ETH-USDT", Market: "swap", TargetWeight: "0.9"}}}
	}
	repMostlyInput, err := Compare(RunMeta{DSLHash: "d1"}, oMany, RunMeta{DSLHash: "d1"}, rMany, CompareOptions{})
	require.NoError(t, err)
	require.False(t, repMostlyInput.OK)
	require.Equal(t, VerdictInconclusive, repMostlyInput.Verdict)
	require.Equal(t, 1, repMostlyInput.MatchedBars)
	require.Equal(t, 99, repMostlyInput.InputDiffBars)

	// 7. 回归跨形态因子指纹核验：online 用 Input.Views[*].Factors 而 replay 用 Input.Factors -> 必须归类 input_diff 而非 compute_diff！
	repCrossShape, err := Compare(
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{Views: map[string]ViewDigest{"swap_1h": {Factors: map[string]string{"f1": "hash_old"}}}}, Targets: bar0[0].Targets}},
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{Factors: map[string]string{"f1": "hash_new"}}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.5"}}}},
		CompareOptions{},
	)
	require.NoError(t, err)
	require.Equal(t, 1, repCrossShape.InputDiffBars)
	require.Equal(t, 0, repCrossShape.ComputeDiffBars)

	// 8. universe_too_small 无 frame_digest -> unverified_diff；无 dsl_hash 告警且不轻率断言「确定代码缺陷」。
	repUniSmall, err := Compare(
		RunMeta{},
		[]BarRecord{{BarEndMS: ts(0), Status: "skipped", SkipReason: "universe_too_small", Targets: []TargetItem{}}},
		RunMeta{},
		bar0,
		CompareOptions{},
	)
	require.NoError(t, err)
	require.Equal(t, VerdictInconclusive, repUniSmall.Verdict)
	require.Equal(t, 1, repUniSmall.UnverifiedDiffBars)
	require.Equal(t, 0, repUniSmall.ComputeDiffBars)
	require.Contains(t, repUniSmall.Warnings[0], "dsl_hash")

	repUnalignedBug, err := Compare(
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{FrameDigest: "f0"}, Targets: bar0[0].Targets}},
		RunMeta{DSLHash: "d1"},
		[]BarRecord{{BarEndMS: ts(0), Status: "ok", Input: &InputSummary{FrameDigest: "f0"}, Targets: []TargetItem{{InstrumentID: "BTC-USDT", Market: "swap", TargetWeight: "0.5"}}}},
		CompareOptions{},
	)
	require.NoError(t, err)
	require.Equal(t, VerdictFailComputeDiff, repUnalignedBug.Verdict)
	require.NotContains(t, repUnalignedBug.VerdictReason, "确定代码缺陷")

	// 9. JSONL 严格校验：status="OK" 非法、重复 meta、bar_end_ms 与 bar_end_time 冲突均拒绝。
	tmpDir := t.TempDir()
	badStatus := filepath.Join(tmpDir, "bad_status.jsonl")
	require.NoError(t, os.WriteFile(badStatus, []byte(`{"bar_end_ms":`+itoa64(ts(0))+`,"status":"OK"}`+"\n"), 0o644))
	_, _, err = LoadBarsJSONL(badStatus)
	require.ErrorContains(t, err, "仅允许 ok 或 skipped")

	dupMeta := filepath.Join(tmpDir, "dup_meta.jsonl")
	require.NoError(t, os.WriteFile(dupMeta, []byte(`{"type":"meta","dsl_hash":"a"}`+"\n"+`{"type":"meta","dsl_hash":"b"}`+"\n"), 0o644))
	_, _, err = LoadBarsJSONL(dupMeta)
	require.ErrorContains(t, err, "多条 type=meta")

	conflictTS := filepath.Join(tmpDir, "conflict_ts.jsonl")
	require.NoError(t, os.WriteFile(conflictTS, []byte(`{"bar_end_ms":`+itoa64(ts(0))+`,"bar_end_time":"2025-03-01T01:00:00Z","status":"ok","targets":[]}`+"\n"), 0o644))
	_, _, err = LoadBarsJSONL(conflictTS)
	require.ErrorContains(t, err, "冲突")
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
