#!/usr/bin/env bash
# strategy_check.py 的契约测试（只依赖 Python 标准库，全部离线）：
# targets / summary 能读策略库，targets 按 (market, instrument_id) 区分同一标的的现货与永续、--replay 能读研究回放的目标，compare 对一致的权重判通过、对不一致判失败、对没有变化的窗口给出警告，
# 截断按十进制向零（0.7284 不会被截成 0.7283），latency / task-lag 能按 bar_end 关联两份日志并算出分段耗时。
set -euo pipefail

SCRIPT_DIR="$(cd "${BASH_SOURCE[0]%/*}" && pwd -P)"
CHECK="${SCRIPT_DIR}/strategy_check.py"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/moox-strategy-check.XXXXXX")"
trap 'rm -rf "${TMP}"' EXIT
fail() { echo "strategy check contract: $*" >&2; exit 1; }

# 策略库直接用仓库里的建表语句建：脚本查的表和列要与真实 schema 对得上，schema 改了而脚本没跟上时这里就会失败。
SCHEMA="${SCRIPT_DIR}/../../../modules/strategy/schema/strategy.sql"
[[ -f "${SCHEMA}" ]] || fail "找不到策略库的建表语句：${SCHEMA}"
python3 -I - "${TMP}/strategy.sqlite" "${SCHEMA}" <<'PY'
import json, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.executescript(open(sys.argv[2], encoding="utf-8").read())
base = 1793037600000  # 2026-10-26T18:00:00Z
rows = [
    ("inst-a", base, "ok", "", [{"instrument_id": "BTC-USDT", "market": "swap", "target_weight": "0.5"}]),
    ("inst-a", base + 300000, "ok", "", [{"instrument_id": "BTC-USDT", "market": "swap", "target_weight": "0.7284"}, {"instrument_id": "ETH-USDT", "market": "swap", "target_weight": "0.1"}, {"instrument_id": "BTC-USDT", "market": "spot", "target_weight": "0.05"}]),
    # 同一个标的同时有现货和永续目标：两条都要保留，不能互相覆盖
    ("inst-a", base + 600000, "ok", "", [{"instrument_id": "ETH-USDT", "market": "swap", "target_weight": "0.25"}, {"instrument_id": "ETH-USDT", "market": "spot", "target_weight": "0.3"}]),
    ("inst-a", base + 900000, "skipped", "expired", []),
]
for n, (iid, bar, status, reason, targets) in enumerate(rows):
    c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
              "VALUES (?, ?, 'sess-a', ?, ?, ?, ?, '{}', ?, '{}')", ("res-%d" % n, iid, bar, bar + 600000, status, reason, json.dumps(targets)))
# 规则状态每个实例一行：200 字节，推进到最后一个求值的期
c.execute("INSERT INTO t_strategy_states (c_instance_id, c_session_id, c_bar_end_time, c_state_json, c_mtime) VALUES ('inst-a', 'sess-a', ?, ?, ?)",
          (base + 900000, "x" * 200, base + 900000))
c.commit()
PY

python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --instance A=inst-a --output "${TMP}/targets.json" 2>/dev/null
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1]))["A"]; assert sorted(t)==["2026-10-26T18:00:00Z","2026-10-26T18:05:00Z","2026-10-26T18:10:00Z"], t; assert t["2026-10-26T18:05:00Z"]["swap:BTC-USDT"]=="0.7284"; assert t["2026-10-26T18:10:00Z"]=={"swap:ETH-USDT":"0.25","spot:ETH-USDT":"0.3"}, t' "${TMP}/targets.json" \
  || fail "targets 应只导出 ok 的期、保留权重原文，并按 (market, instrument_id) 区分现货与永续"
# --replay 读研究回放（含策略池回放）每期的目标：只导出 ok 的期，格式与实例相同；回放不存在、两类参数都没给、名称重复时报错。
python3 -I - "${TMP}/strategy.sqlite" <<'PY'
import json, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.execute("INSERT INTO t_strategy_replays (c_replay_id, c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json, c_start_time, c_end_time, c_status) "
          "VALUES ('rp-1', 'name: demo', 'sha256:a', 'crypto_24x7', '1h', 'space', '{}', 1, 2, 'succeeded')")
base = 1793037600000  # 2026-10-26T18:00:00Z
targets = [{"instrument_id": "BTC-USDT", "market": "spot", "target_weight": "0.6"}, {"instrument_id": "BTC-USDT", "market": "swap", "target_weight": "-0.4"}]
insert = ("INSERT INTO t_strategy_replay_bars (c_replay_id, c_bar_end_time, c_status, c_skip_reason, c_targets_json, c_positions_json, c_summary_json) "
          "VALUES ('rp-1', ?, ?, ?, ?, '{}', '{}')")
c.execute(insert, (base, "ok", "", json.dumps(targets)))
c.execute(insert, (base + 300000, "skipped", "no_data", "[]"))
c.commit()
PY
python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --replay P=rp-1 --instance A=inst-a --output "${TMP}/replay_targets.json" 2>/dev/null
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1])); assert t["P"]=={"2026-10-26T18:00:00Z":{"spot:BTC-USDT":"0.6","swap:BTC-USDT":"-0.4"}}, t; assert len(t["A"])==3, t' "${TMP}/replay_targets.json" \
  || fail "targets --replay 应只导出回放里 ok 的期，按 (market, instrument_id) 区分现货与永续，并能与 --instance 一起导出"
set +e
out="$(python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --replay P=missing 2>&1)"
[[ $? != 0 ]] && grep -q "回放 missing 不存在" <<<"${out}" || fail "回放不存在必须报错：${out}"
out="$(python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" 2>&1)"
[[ $? != 0 ]] && grep -q "至少给一个 --instance 或 --replay" <<<"${out}" || fail "两类参数都没给必须报错：${out}"
out="$(python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --replay A=rp-1 --instance A=inst-a 2>&1)"
[[ $? != 0 ]] && grep -q "名称重复" <<<"${out}" || fail "名称重复必须报错：${out}"
set -e

summary="$(python3 -I "${CHECK}" summary --db "${TMP}/strategy.sqlite" --instance A=inst-a)"
grep -q "跳过原因 {'expired': 1}" <<<"${summary}" || fail "summary 应列出跳过原因：${summary}"
grep -q "当前 200 字节" <<<"${summary}" || fail "summary 应给出当前规则状态的体积：${summary}"
grep -q "推进到 2026-10-26T18:15:00Z" <<<"${summary}" || fail "summary 应给出规则状态推进到的那一期：${summary}"

cat > "${TMP}/ref.csv" <<'EOF'
bar_end,market,instrument_id,weight
2026-10-26T18:00:00Z,swap,BTC-USDT,0.50009
2026-10-26T18:05:00Z,swap,BTC-USDT,0.7284
2026-10-26T18:05:00Z,spot,BTC-USDT,0.05
2026-10-26T18:05:00Z,swap,ETH-USDT,0.10004
2026-10-26T18:05:00Z,swap,SOL-USDT,0.00003
2026-10-26T18:10:00Z,swap,ETH-USDT,0.25
2026-10-26T18:10:00Z,spot,ETH-USDT,0.3
EOF
python3 -I "${CHECK}" compare --targets "${TMP}/targets.json" --name A --reference "${TMP}/ref.csv" --trunc 1e-4 >/dev/null \
  || fail "截断后一致（含 0.7284 边界、截成 0 的 SOL）应当通过"
sed 's/0.25$/0.2601/' "${TMP}/ref.csv" > "${TMP}/ref_bad.csv"
# 市场写错（现货的目标写成永续）也算不一致
sed 's/^2026-10-26T18:10:00Z,spot,/2026-10-26T18:10:00Z,swap,/' "${TMP}/ref.csv" > "${TMP}/ref_market.csv"
sed 's/^bar_end,market,/bar_end,/; s/,swap,/,/; s/,spot,/,/' "${TMP}/ref.csv" > "${TMP}/ref_nomarket.csv"
set +e
python3 -I "${CHECK}" compare --targets "${TMP}/targets.json" --name A --reference "${TMP}/ref_bad.csv" --trunc 1e-4 >/dev/null
[[ $? == 1 ]] || fail "权重不一致必须以 1 退出"
python3 -I "${CHECK}" compare --targets "${TMP}/targets.json" --name A --reference "${TMP}/ref_market.csv" --trunc 1e-4 >/dev/null
[[ $? == 1 ]] || fail "市场不一致必须以 1 退出"
out="$(python3 -I "${CHECK}" compare --targets "${TMP}/targets.json" --name A --reference "${TMP}/ref_nomarket.csv" --trunc 1e-4 2>&1)"
[[ $? != 0 ]] && grep -q "缺少列 \['market'\]" <<<"${out}" || fail "参考 CSV 没有 market 列必须报错：${out}"
python3 -I "${CHECK}" compare --targets "${TMP}/targets.json" --name A --reference "${TMP}/ref.csv" --trunc 1e-4 \
  --until 2026-10-26T18:00:00Z >/dev/null 2>&1
[[ $? == 2 ]] || fail "只有一期、权重没有变化的窗口必须以 2 退出（路径没被检验）"
set -e

cat > "${TMP}/engine.log" <<'EOF'
2026-10-27 02:00:01.000	INFO	trpclog/service_name.go:66	factor_period_start task_id=task-a period_time=2026-10-26T17:55:00Z mode=1	{"service_name": "factor-engine"}
2026-10-27 02:00:05.000	INFO	trpclog/service_name.go:66	factor_period_done task_id=task-a period_time=2026-10-26T17:55:00Z status=complete rows=501 warming=0 duration=4s plan=0s load=200ms compute=3.3s assemble=100ms write=300ms report=50ms	{"service_name": "factor-engine"}
2026-10-27 05:00:00.000	INFO	trpclog/service_name.go:66	factor_period_start task_id=task-a period_time=2026-10-26T17:55:00Z mode=2	{"service_name": "factor-engine"}
2026-10-27 05:00:02.000	INFO	trpclog/service_name.go:66	factor_period_done task_id=task-a period_time=2026-10-26T17:55:00Z status=complete rows=501 warming=0 duration=2s plan=0s load=100ms compute=1.5s assemble=100ms write=200ms report=50ms	{"service_name": "factor-engine"}
2026-10-27 02:00:02.500	INFO	trpclog/service_name.go:66	factor_period_done task_id=task-1m period_time=2026-10-26T17:59:00Z status=complete rows=523 warming=0 duration=1.5s plan=0s load=300ms compute=700ms assemble=70ms write=400ms report=40ms	{"service_name": "factor-engine"}
2026-10-27 02:01:03.000	INFO	trpclog/service_name.go:66	factor_period_done task_id=task-1m period_time=2026-10-26T18:00:00Z status=degraded rows=523 warming=0 duration=1m2.5s plan=0s load=300ms compute=600ms assemble=70ms write=400ms report=40ms	{"service_name": "factor-engine"}
EOF
cat > "${TMP}/strategy.log" <<'EOF'
2026-10-27 02:00:08.000	INFO	trpclog/service_name.go:66	实例 inst-a 周期 2026-10-26T18:00:00Z ok 耗时：K线至就绪=5s 就绪等待=1.5s 读取=1.2s（View 70ms，当期与上一根行 1.1s） 求值=30ms 提交=2ms 本期处理=1.3s 总计=8s	{"service_name": "strategy"}
EOF
latency="$(python3 -I "${CHECK}" latency --engine-log "${TMP}/engine.log" --strategy-log "${TMP}/strategy.log" \
  --pair A=inst-a:task-a --since 2026-10-26T18:00:00Z --cold 0 --min-steady 1 --table)"
grep -q "稳态 1 期" <<<"${latency}" || fail "latency 应按 bar_end = period_time + 5m 关联：${latency}"
grep -q "收盘→因子开算=1.00 .*因子 compute=3.30 .*因子合计=4.00 .*因子完成→就绪=0.00 .*总计=8.00" <<<"${latency}" \
  || fail "latency 的分段不对：${latency}"
lag="$(python3 -I "${CHECK}" task-lag --engine-log "${TMP}/engine.log" --task task-1m --bar-minutes 1)"
grep -q "边界分钟.*1 期.*收盘→完成 p50 2.50" <<<"${lag}" || fail "收盘 18:00 的 1m 期应归入边界分钟：${lag}"
grep -q "其余分钟 1 期，状态 {'degraded': 1}；收盘→完成 p50 3.00" <<<"${lag}" || fail "task-lag 应保留状态并按收盘计时：${lag}"

# 回归 1：多会话隔离（默认只取最新会话 sess-a，不与旧会话 sess-old 混算；支持 --session-id 指定旧会话）与 targets --since/--until
python3 -I - "${TMP}/strategy.sqlite" <<'PY'
import json, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
base = 1793037600000  # 2026-10-26T18:00:00Z
# 插入更早会话 sess-old，故意覆盖同一 bar_end 的权重
c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
          "VALUES ('res-old', 'inst-a', 'sess-old', ?, ?, 'ok', '', '{}', ?, '{}')",
          (base, base + 600000, json.dumps([{"instrument_id": "BTC-USDT", "market": "swap", "target_weight": "0.99"}])))
# 插入含 hold=true 冻结持仓的另一实例 inst-hold（跨两天，验证 YYYY-MM-DD HH:MM 展示与 hold 比较）
day2 = base + 86400000
c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
          "VALUES ('res-h1', 'inst-hold', 'sess-h', ?, ?, 'ok', '', '{}', ?, '{}')",
          (base, base + 600000, json.dumps([{"instrument_id": "600519.SH", "market": "equity", "target_weight": "0.5", "hold": True}])))
c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
          "VALUES ('res-h2', 'inst-hold', 'sess-h', ?, ?, 'ok', '', '{}', ?, '{}')",
          (day2, day2 + 600000, json.dumps([{"instrument_id": "600519.SH", "market": "equity", "target_weight": "0.25"}])))
c.commit()
PY

python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --instance A=inst-a --output "${TMP}/targets_latest.json" 2>"${TMP}/targets_latest.err"
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1]))["A"]; assert t["2026-10-26T18:00:00Z"]["swap:BTC-USDT"]=="0.5", t' "${TMP}/targets_latest.json" \
  || fail "多会话时默认只应取最新会话 sess-a，不得被 sess-old 覆盖"
grep -q "共 2 个历史会话" "${TMP}/targets_latest.err" || fail "stderr 应提示历史会话数"

python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --instance A=inst-a --session-id sess-old --output "${TMP}/targets_old.json" 2>/dev/null
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1]))["A"]; assert t=={"2026-10-26T18:00:00Z":{"swap:BTC-USDT":"0.99"}}, t' "${TMP}/targets_old.json" \
  || fail "--session-id 应精准筛选指定会话"

python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --instance A=inst-a --since 2026-10-26T18:05:00Z --until 2026-10-26T18:05:00Z --output "${TMP}/targets_win.json" 2>/dev/null
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1]))["A"]; assert list(t)==["2026-10-26T18:05:00Z"], t' "${TMP}/targets_win.json" \
  || fail "targets --since/--until 过滤失败"

# 回归 2：hold 标记保留、compare 区分 hold、跨天展示 YYYY-MM-DD HH:MM
python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --instance H=inst-hold --output "${TMP}/targets_hold.json" 2>/dev/null
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1]))["H"]; assert t["2026-10-26T18:00:00Z"]["equity:600519.SH"]=={"weight":"0.5","hold":True}, t' "${TMP}/targets_hold.json" \
  || fail "targets 必须保留 hold 冻结持仓标记"
cat > "${TMP}/ref_hold_ok.csv" <<'EOF'
bar_end,market,instrument_id,weight,hold
2026-10-26T18:00:00Z,equity,600519.SH,0.5,true
2026-10-27T18:00:00Z,equity,600519.SH,0.25,false
EOF
hold_out="$(python3 -I "${CHECK}" compare --targets "${TMP}/targets_hold.json" --name H --reference "${TMP}/ref_hold_ok.csv" --table 2>/dev/null)"
grep -q "2026-10-26 18:00" <<<"${hold_out}" || fail "跨天 compare 应展示 YYYY-MM-DD HH:MM：${hold_out}"
grep -q "含冻结持仓 1 期" <<<"${hold_out}" || fail "compare 摘要应标出冻结持仓期数：${hold_out}"
sed 's/,true$/,false/' "${TMP}/ref_hold_ok.csv" > "${TMP}/ref_hold_mismatch.csv"
set +e
hold_bad="$(python3 -I "${CHECK}" compare --targets "${TMP}/targets_hold.json" --name H --reference "${TMP}/ref_hold_mismatch.csv" 2>&1)"
rc=$?
set -e
[[ ${rc} == 1 ]] && grep -q "hold 状态不同" <<<"${hold_bad}" || fail "hold 状态不一致必须报错：${hold_bad}"

# 回归 3：负 Go 时长（跨机时钟偏差）不崩溃 + logs query 默认倒序 JSON + 首次失败重试成功不污染耗时 + 股票日线同日匹配
cat > "${TMP}/factor_logs.json" <<'EOF'
{
  "rows": [
    {"logged_at": 1793095200000, "message": "factor_period_done task_id=task-cn period_time=2026-10-27T00:00:00Z status=complete rows=300 duration=1s plan=0s load=50ms compute=800ms assemble=50ms write=50ms report=50ms"},
    {"logged_at": 1793095199000, "message": "factor_period_start task_id=task-cn period_time=2026-10-27T00:00:00Z mode=2"},
    {"logged_at": 1793084404000, "message": "factor_period_done task_id=task-cn period_time=2026-10-27T00:00:00Z status=complete rows=300 duration=3s plan=0s load=100ms compute=2.5s assemble=100ms write=200ms report=100ms"},
    {"logged_at": 1793084401000, "message": "factor_period_start task_id=task-cn period_time=2026-10-27T00:00:00Z mode=1"},
    {"logged_at": 1793084392000, "message": "factor_period_failed task_id=task-cn period_time=2026-10-27T00:00:00Z error=storage timeout"},
    {"logged_at": 1793084390000, "message": "factor_period_start task_id=task-cn period_time=2026-10-27T00:00:00Z mode=1"}
  ]
}
EOF
cat > "${TMP}/strategy_neg.log" <<'EOF'
2026-10-27 15:00:06.000	INFO	trpclog/service_name.go:66	实例 inst-cn 周期 2026-10-27T07:00:00Z ok 耗时：K线至就绪=-50ms 就绪等待=100ms 读取=200ms（View 10ms） 求值=10ms 提交=5ms 本期处理=315ms 总计=500ms	{"service_name": "strategy"}
EOF
cn_lat="$(python3 -I "${CHECK}" latency --factor-logs-json "${TMP}/factor_logs.json" --strategy-log "${TMP}/strategy_neg.log" \
  --pair CN=inst-cn:task-cn --bar-minutes 1440 --since 2026-10-27T07:00:00Z --cold 0 --min-steady 1 --table)"
grep -q "稳态 1 期" <<<"${cn_lat}" || fail "股票日线与 --factor-logs-json 及负时长解析失败：${cn_lat}"
grep -q "因子合计=3.00" <<<"${cn_lat}" || fail "倒序日志中首次失败+重试及 mode=2 补算不应污染实时 3.00s 耗时：${cn_lat}"
cn_lag="$(python3 -I "${CHECK}" task-lag --factor-logs-json "${TMP}/factor_logs.json" --task task-cn --bar-minutes 1440 --close-offset-minutes 420 --boundary 0)"
grep -q "收盘→完成 p50 4.00" <<<"${cn_lag}" || fail "task-lag --close-offset-minutes 420 应按 07:00Z 收盘计时：${cn_lag}"

# 回归 4：t_strategy_sessions 随机 UUIDv4 字典序逆序时不选旧会话、新开空会话不串旧持仓与跨会话 state，且 compare --trunc 容忍 0.7-0.3 IEEE-754 噪声
python3 -I - "${TMP}/strategy.sqlite" <<'PY'
import json, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
base = 1793037600000
c.execute("INSERT INTO t_strategy_defs (c_strategy_id, c_name, c_dsl_yaml, c_dsl_hash) VALUES ('def-1', 'demo', 'name: demo', 'sha256:demo')")
c.execute("INSERT INTO t_strategy_def_versions (c_dsl_hash, c_dsl_yaml) VALUES ('sha256:demo', 'name: demo')")
# 同 bar 下旧会话 UUID 字典序更大 ('f999...')，新会话字典序更小 ('1111...') 但 c_started_at 更新且挂载在 t_strategy_instances
c.execute("INSERT INTO t_strategy_instances (c_instance_id, c_strategy_id, c_space_id, c_session_id) VALUES ('inst-uuid', 'def-1', 'crypto', '11111111-1111-4111-8111-111111111111')")
c.execute("INSERT INTO t_strategy_sessions (c_session_id, c_instance_id, c_dsl_hash, c_resolved_json, c_started_at, c_closed_at) "
          "VALUES ('f9999999-9999-4999-8999-999999999999', 'inst-uuid', 'sha256:demo', '{}', 1000, 1500)")
c.execute("INSERT INTO t_strategy_sessions (c_session_id, c_instance_id, c_dsl_hash, c_resolved_json, c_started_at) "
          "VALUES ('11111111-1111-4111-8111-111111111111', 'inst-uuid', 'sha256:demo', '{}', 2000)")
c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
          "VALUES ('r-uuid-old', 'inst-uuid', 'f9999999-9999-4999-8999-999999999999', ?, ?, 'ok', '', '{}', ?, '{}')",
          (base, base + 300000, json.dumps([{"instrument_id": "OLD-BTC", "market": "spot", "target_weight": "0.5"}])))
c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
          "VALUES ('r-uuid-new', 'inst-uuid', '11111111-1111-4111-8111-111111111111', ?, ?, 'ok', '', '{}', ?, '{}')",
          (base, base + 300000, json.dumps([{"instrument_id": "NEW-ETH", "market": "spot", "target_weight": "0.4"}])))
c.execute("INSERT INTO t_strategy_results (c_result_id, c_instance_id, c_session_id, c_bar_end_time, c_valid_until, c_status, c_skip_reason, c_input_json, c_targets_json, c_summary_json) "
          "VALUES ('r-uuid-new2', 'inst-uuid', '11111111-1111-4111-8111-111111111111', ?, ?, 'ok', '', '{}', ?, '{}')",
          (base + 300000, base + 600000, json.dumps([{"instrument_id": "NEW-ETH", "market": "spot", "target_weight": "0.3"}])))
c.commit()
PY
python3 -I "${CHECK}" targets --db "${TMP}/strategy.sqlite" --instance U=inst-uuid --output "${TMP}/targets_uuid.json" 2>/dev/null
python3 -I -c 'import json,sys; t=json.load(open(sys.argv[1]))["U"]; assert t["2026-10-26T18:00:00Z"]=={"spot:NEW-ETH":"0.4"}, t' "${TMP}/targets_uuid.json" \
  || fail "应按 t_strategy_instances / c_started_at 选最新会话而非随机 UUIDv4 字典序"
cat > "${TMP}/ref_noise.csv" <<'EOF'
bar_end,market,instrument_id,weight
2026-10-26T18:00:00Z,spot,NEW-ETH,0.39999999999999997
2026-10-26T18:05:00Z,spot,NEW-ETH,0.30000000000000004
EOF
python3 -I "${CHECK}" compare --targets "${TMP}/targets_uuid.json" --name U --reference "${TMP}/ref_noise.csv" --trunc 1e-4 >/dev/null 2>&1 \
  || fail "compare --trunc 1e-4 应与引擎 precision.go 对齐容忍 1e-13 浮点表示噪声（0.7-0.3=0.4）"

# 回归 5：远端 SSH 模式（省略本地 --db / --engine-log / --strategy-log）posixpath 拼接正常，且远端 python3 / 日志缺失错误不被吞掉
REMOTE_DEPLOY="${TMP}/remote_deploy"
mkdir -p "${REMOTE_DEPLOY}/data/strategy" "${REMOTE_DEPLOY}/logs/factor-engine" "${REMOTE_DEPLOY}/logs/strategy" "${TMP}/mock_ssh_bin"
cp "${TMP}/strategy.sqlite" "${REMOTE_DEPLOY}/data/strategy/strategy.sqlite"
cat > "${REMOTE_DEPLOY}/logs/factor-engine/trpc.log" <<'EOF'
2026-10-27 15:00:01.000	INFO	engine/loop.go:10	factor_period_start task_id=task-cn period_time=2026-10-27T00:00:00Z mode=1
2026-10-27 15:00:04.000	INFO	engine/loop.go:20	factor_period_done task_id=task-cn period_time=2026-10-27T00:00:00Z status=complete rows=300 duration=3s plan=0s load=100ms compute=2.5s assemble=100ms write=200ms report=100ms
EOF
cp "${TMP}/strategy_neg.log" "${REMOTE_DEPLOY}/logs/strategy/trpc.log"
cat > "${TMP}/mock_ssh_bin/ssh" <<'EOF'
#!/usr/bin/env bash
while [[ $# -gt 1 ]]; do
  case "$1" in
    -o) shift 2 ;;
    *) host="$1"; shift; break ;;
  esac
done
cmd="$1"
if [[ "${MOCK_REMOTE_PY_FAIL:-0}" == "1" && "$cmd" == python3* ]]; then
  echo "sqlite3.OperationalError: unable to open database file" >&2
  exit 1
fi
exec bash -c "$cmd"
EOF
chmod +x "${TMP}/mock_ssh_bin/ssh"

PATH="${TMP}/mock_ssh_bin:${PATH}" python3 -I "${CHECK}" targets --control mock@control --deploy-root "${REMOTE_DEPLOY}" \
  --instance U=inst-uuid --output "${TMP}/remote_targets.json"
python3 -I -c 'import json,sys; assert "2026-10-26T18:00:00Z" in json.load(open(sys.argv[1]))["U"]' "${TMP}/remote_targets.json" \
  || fail "远端 SSH targets 模式失败"

remote_lat="$(PATH="${TMP}/mock_ssh_bin:${PATH}" python3 -I "${CHECK}" latency --control mock@control --factor-host mock@factor \
  --deploy-root "${REMOTE_DEPLOY}" --pair CN=inst-cn:task-cn --bar-minutes 1440 --since 2026-10-27T07:00:00Z --cold 0 --min-steady 1)"
grep -q "稳态 1 期" <<<"${remote_lat}" || fail "远端 SSH latency 模式失败：${remote_lat}"

err_py="$(PATH="${TMP}/mock_ssh_bin:${PATH}" MOCK_REMOTE_PY_FAIL=1 python3 -I "${CHECK}" targets --control mock@control \
  --deploy-root "${REMOTE_DEPLOY}" --instance U=inst-uuid 2>&1 || true)"
[[ "${err_py}" == *"unable to open database file"* && "${err_py}" != *"JSONDecodeError"* ]] \
  || fail "远端 python3 退出码 1 时应输出远端 stderr 而非触发 JSONDecodeError：${err_py}"

rm -f "${REMOTE_DEPLOY}/logs/strategy/trpc.log"
if PATH="${TMP}/mock_ssh_bin:${PATH}" python3 -I "${CHECK}" latency --control mock@control --factor-host mock@factor \
    --deploy-root "${REMOTE_DEPLOY}" --pair CN=inst-cn:task-cn --bar-minutes 1440 --since 2026-10-27T07:00:00Z >/dev/null 2>&1; then
  fail "远端策略日志文件不存在时 latency 应报错失败，不得被管道吞为 0 期"
fi
if PATH="${TMP}/mock_ssh_bin:${PATH}" python3 -I "${CHECK}" latency --control mock@control --factor-host mock@factor \
    --deploy-root "${REMOTE_DEPLOY}" --strategy-log-path "${REMOTE_DEPLOY}/logs/strategy" \
    --pair CN=inst-cn:task-cn --bar-minutes 1440 --since 2026-10-27T07:00:00Z >/dev/null 2>&1; then
  fail "远端策略日志路径误传目录时 latency 应报错失败，不得被管道吞为 0 期"
fi

echo "strategy check contract passed"
