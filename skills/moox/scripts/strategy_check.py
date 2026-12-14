#!/usr/bin/env python3
"""迁移策略上线后的验证工具（只依赖 Python 标准库，对生产只读）。用法见 references/strategy-migration.md。

子命令：
  targets    导出策略实例（--instance，默认只取最新会话或指定 --session-id）或研究回放（--replay，含策略池回放）每期的目标权重（只取 ok 的期）
             → JSON {名称: {bar_end: {"市场:标的": 权重或 {"weight": 权重, "hold": true}}}}
             同一个标的的现货、永续是两个目标，键是 (market, instrument_id)，写成 "swap:BTC-USDT"
  summary    各实例的结果状态、跳过原因、会话统计与当前规则状态的体积（稳定性验收）
  compare    把 targets 的结果与参考框架算出的权重 CSV（bar_end,market,instrument_id,weight[,hold]）逐期比对（语义一致验收）
  latency    按 bar_end 关联因子引擎（本地日志、SSH 抓取或 --factor-logs-json）与策略日志，给出端到端分段耗时的 p50 / p95
  task-lag   因子任务从收盘到完成的耗时，按是否落在边界分钟分组（对照其他任务有没有被拖慢）

数据来源：
  - 策略库：--db 指定本地 SQLite；不指定时经 SSH 只读打开控制机上的生产库（主机用 --control，部署根用 --deploy-root）。
  - 日志：--engine-log / --factor-logs-json / --strategy-log 指定本地文件；不指定时经 SSH 只抓取相关行。
  - 日志时间戳是主机本地时间，用 --log-tz 指定时区（生产为 +08:00）；--factor-logs-json（由 moox-cli logs query --component factor-engine --keyword factor_period_ --order asc 导出，默认即为 JSON，勿加 --json）自带 UTC 毫秒时间戳，无需时区转换。
"""
import argparse
import csv
import datetime as dt
import json
import os
import posixpath
import re
import shlex
import subprocess
import sys
from collections import Counter
from decimal import ROUND_DOWN, Decimal

DEFAULT_DEPLOY_ROOT = '/data/moox'
UTC = dt.timezone.utc

# 在策略库上执行的只读查询；本地直接执行，远程经 SSH 交给控制机上的 python3。
# mode 为 replay 时 ids 是回放 ID：读回放每期的记录，回放不存在时该 ID 的结果为 null。
# mode 为 targets / summary 时按 --session-id（空串时优先取 t_strategy_instances 当前启用会话，其次取 t_strategy_sessions 按 c_started_at 最新会话，
# 无会话表记录的极简测试库回退按结果表最新 bar_end / c_ctime / ROWID）过滤，避免随机 UUIDv4 字典序错选旧会话或跨会话串接 state。
DB_SCRIPT = r'''
import json, os, pathlib, sqlite3, sys
db, mode, session_filter = sys.argv[1], sys.argv[2], sys.argv[3]
ids = sys.argv[4:]
db_uri = pathlib.Path(os.path.abspath(db)).as_uri() + "?mode=ro"
c = sqlite3.connect(db_uri, uri=True)
out = {}
for iid in ids:
    if mode == "replay":
        if c.execute("SELECT 1 FROM t_strategy_replays WHERE c_replay_id = ?", (iid,)).fetchone() is None:
            out[iid] = None
            continue
        query = ("SELECT c_bar_end_time, c_status, c_skip_reason, c_targets_json "
                 "FROM t_strategy_replay_bars WHERE c_replay_id = ? ORDER BY c_bar_end_time")
        cursor = c.execute(query, (iid,))
    else:
        inst_row = c.execute("SELECT c_session_id FROM t_strategy_instances WHERE c_instance_id = ?", (iid,)).fetchone()
        active_sid = inst_row[0] if (inst_row and inst_row[0]) else ""
        sess_rows = c.execute(
            "SELECT c_session_id FROM t_strategy_sessions WHERE c_instance_id = ? ORDER BY c_started_at DESC",
            (iid,),
        ).fetchall()
        res_sessions = c.execute(
            "SELECT c_session_id FROM t_strategy_results WHERE c_instance_id = ? "
            "GROUP BY c_session_id ORDER BY MAX(c_bar_end_time) DESC, MAX(c_ctime) DESC, MAX(ROWID) DESC",
            (iid,),
        ).fetchall()
        ordered_sessions = []
        seen_sessions = set()
        for sid in ([active_sid] if active_sid else []) + [r[0] for r in sess_rows] + [r[0] for r in res_sessions]:
            if sid and sid not in seen_sessions:
                seen_sessions.add(sid)
                ordered_sessions.append(sid)
        if session_filter:
            selected_session = session_filter
        elif active_sid:
            selected_session = active_sid
        elif ordered_sessions:
            selected_session = ordered_sessions[0]
        else:
            selected_session = ""
        out["meta:" + iid] = {
            "session_id": selected_session,
            "session_count": len(ordered_sessions),
            "sessions": ordered_sessions,
        }
        if selected_session:
            query = ("SELECT c_bar_end_time, c_status, c_skip_reason, c_targets_json "
                     "FROM t_strategy_results WHERE c_instance_id = ? AND c_session_id = ? ORDER BY c_bar_end_time")
            cursor = c.execute(query, (iid, selected_session))
        else:
            cursor = []
    rows = []
    for bar, status, reason, targets in cursor:
        item = {"bar": bar, "status": status, "reason": reason}
        if mode in ("targets", "replay") and status == "ok":
            parsed = {}
            for t in json.loads(targets or "[]"):
                key = "%s:%s" % (t.get("market", ""), t["instrument_id"])
                weight = t.get("target_weight", "0")
                if t.get("hold"):
                    parsed[key] = {"weight": weight, "hold": True}
                else:
                    parsed[key] = weight
            item["targets"] = parsed
        rows.append(item)
    out[iid] = rows
    if mode == "summary":
        state = c.execute(
            "SELECT LENGTH(CAST(c_state_json AS BLOB)), c_bar_end_time, c_session_id FROM t_strategy_states WHERE c_instance_id = ?",
            (iid,),
        ).fetchone()
        if state and (not selected_session or state[2] == selected_session):
            out["state:" + iid] = {"bytes": state[0], "bar": state[1], "session_id": state[2]}
        else:
            out["state:" + iid] = None
print(json.dumps(out))
'''


def fail(message):
    raise SystemExit(f'strategy_check: {message}')


def default_remote_db(deploy_root):
    return posixpath.join(deploy_root, 'data/strategy/strategy.sqlite')


def default_engine_log(deploy_root):
    return posixpath.join(deploy_root, 'logs/factor-engine/trpc.log')


def default_strategy_log(deploy_root):
    return posixpath.join(deploy_root, 'logs/strategy/trpc.log')


def ssh(host, command, stdin=None, allow_codes=(0,)):
    if not host:
        fail('没有主机：用 --control（控制机）或 --factor-host（因子机）指定 SSH 目标')
    done = subprocess.run(['ssh', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15', host, command],
                          input=stdin, capture_output=True, text=True, encoding='utf-8', errors='replace')
    if done.returncode not in allow_codes:
        detail = done.stderr.strip() or done.stdout.strip() or f'退出码 {done.returncode}'
        fail(f'ssh {host} 失败：{detail}')
    return done.stdout


def parse_pairs(values, label):
    out = {}
    for value in values or []:
        if '=' not in value:
            fail(f'{label} 的格式是 名称=值：{value}')
        name, rest = value.split('=', 1)
        out[name] = rest
    if not out:
        fail(f'至少给一个 {label}')
    return out


def query_db(args, mode, ids):
    session_id = getattr(args, 'session_id', None) or ''
    if args.db:
        done = subprocess.run([sys.executable, '-I', '-', args.db, mode, session_id, *ids],
                              input=DB_SCRIPT, capture_output=True, text=True, encoding='utf-8', errors='replace')
        if done.returncode:
            fail(f'读取 {args.db} 失败：{done.stderr.strip()}')
        return json.loads(done.stdout)
    host = args.control
    remote_db = default_remote_db(args.deploy_root)
    quoted_args = ' '.join(shlex.quote(arg) for arg in (remote_db, mode, session_id, *ids))
    return json.loads(ssh(host, f'python3 - {quoted_args}', stdin=DB_SCRIPT))


def iso(ms):
    return dt.datetime.fromtimestamp(ms / 1000, UTC).strftime('%Y-%m-%dT%H:%M:%SZ')


def parse_time(text):
    raw = text.strip()
    if raw.endswith('Z'):
        raw = raw[:-1] + '+00:00'
    value = dt.datetime.fromisoformat(raw)
    if value.tzinfo is None:
        value = value.replace(tzinfo=UTC)
    return value.astimezone(UTC)


def pct(values, q):
    values = sorted(values)
    if not values:
        return float('nan')
    k = (len(values) - 1) * q
    lo, hi = int(k), min(int(k) + 1, len(values) - 1)
    return values[lo] + (values[hi] - values[lo]) * (k - lo)


# ---------------------------------------------------------------- targets / summary


def filter_bar_window(bars_map, since, until):
    if since is None and until is None:
        return bars_map
    out = {}
    for bar, targets in bars_map.items():
        at = parse_time(bar)
        if (since is None or at >= since) and (until is None or at <= until):
            out[bar] = targets
    return out


def cmd_targets(args):
    instances = parse_pairs(args.instance, '--instance') if args.instance else {}
    replays = parse_pairs(args.replay, '--replay') if args.replay else {}
    if not instances and not replays:
        fail('至少给一个 --instance 或 --replay')
    if set(instances) & set(replays):
        fail(f'名称重复：{sorted(set(instances) & set(replays))}')
    since = parse_time(args.since) if args.since else None
    until = parse_time(args.until) if args.until else None
    out = {}
    notes = []
    if instances:
        data = query_db(args, 'targets', list(instances.values()))
        for name, iid in instances.items():
            bars = {iso(r['bar']): r['targets'] for r in data[iid] if r['status'] == 'ok'}
            out[name] = filter_bar_window(bars, since, until)
            meta = data.get('meta:' + iid) or {}
            if meta.get('session_id'):
                extra = f"（会话 {meta['session_id']}，共 {meta.get('session_count', 1)} 个历史会话）" if meta.get('session_count', 1) > 1 else f"（会话 {meta['session_id']}）"
                notes.append(f'{name} {len(out[name])} 期{extra}')
            else:
                notes.append(f'{name} {len(out[name])} 期')
    if replays:
        data = query_db(args, 'replay', list(replays.values()))
        for name, rid in replays.items():
            if data.get(rid) is None:
                fail(f'回放 {rid} 不存在')
            bars = {iso(r['bar']): r['targets'] for r in data[rid] if r['status'] == 'ok'}
            out[name] = filter_bar_window(bars, since, until)
            notes.append(f'{name} {len(out[name])} 期')
    text = json.dumps(out, ensure_ascii=False, sort_keys=True)
    if args.output:
        with open(args.output, 'w', encoding='utf-8') as f:
            f.write(text + '\n')
    else:
        print(text)
    print(' '.join(notes), file=sys.stderr)


def cmd_summary(args):
    instances = parse_pairs(args.instance, '--instance')
    data = query_db(args, 'summary', list(instances.values()))
    for name, iid in instances.items():
        rows = data[iid]
        meta = data.get('meta:' + iid) or {}
        sess_note = ''
        if meta.get('session_id'):
            sess_note = f"会话 {meta['session_id']}（共 {meta.get('session_count', 1)} 个历史会话），"
        if not rows:
            print(f'{name}：{sess_note}没有结果')
        else:
            status = Counter(r['status'] for r in rows)
            reasons = Counter(r['reason'] for r in rows if r['status'] != 'ok')
            print(f"{name}：{sess_note}{len(rows)} 期（{iso(rows[0]['bar'])} ～ {iso(rows[-1]['bar'])}），状态 {dict(status)}，跳过原因 {dict(reasons) or '无'}")
        state = data.get('state:' + iid)
        if state is None:
            if rows:
                print('  规则状态：还没有（没有成功求值过，或刚被清空）')
        else:
            over = '，超过上限' if state['bytes'] > args.state_limit else ''
            print(f"  规则状态：当前 {state['bytes']} 字节（上限 {args.state_limit}{over}），推进到 {iso(state['bar'])}；"
                  f'每个实例只存当前一份，没有逐期的体积可比，要看增长请隔一段时间再跑一次')


# ---------------------------------------------------------------- compare


WEIGHT_NOISE = Decimal('1e-13')


def truncate(value, step):
    """与策略引擎 precision.go 对齐：先补偿 1e-13 定点/IEEE-754 边界噪声（使 0.7-0.3=0.39999999999999997 稳定落在 0.4），
    再按十进制步长 step 向零截断（兼容 1e-4、5e-4 等任意步长，且不会把 0.7284 截成 0.7283）。"""
    dec = value if isinstance(value, Decimal) else Decimal(str(value))
    if not step:
        return float(dec)
    step_dec = Decimal(str(step))
    if step_dec <= 0:
        return float(dec)
    if dec == 0:
        return 0.0
    sign = -1 if dec < 0 else 1
    steps = ((abs(dec) + WEIGHT_NOISE) // step_dec) * step_dec
    return float(steps * sign)


def parse_target_entry(raw):
    """把目标条目统一解析为 (weight_float, hold_bool)。"""
    if isinstance(raw, dict):
        return float(raw.get('weight', raw.get('target_weight', 0)) or 0), bool(raw.get('hold', False))
    if isinstance(raw, str) and raw.strip().upper() == 'HOLD':
        return 0.0, True
    return float(raw), False


def read_reference(path, trunc):
    out = {}
    with open(path, newline='', encoding='utf-8-sig') as f:
        reader = csv.DictReader(f)
        fields = set(reader.fieldnames or [])
        missing = {'bar_end', 'market', 'instrument_id', 'weight'} - fields
        if missing:
            fail(f'{path} 缺少列 {sorted(missing)}：参考 CSV 要写成 bar_end,market,instrument_id,weight（可选 hold 列；market 取 spot、swap 或 equity）')
        has_hold_col = 'hold' in fields
        for row in reader:
            bar = parse_time(row['bar_end']).strftime('%Y-%m-%dT%H:%M:%SZ')
            raw_weight = (row['weight'] or '').strip()
            hold = False
            if has_hold_col:
                hold = (row.get('hold') or '').strip().lower() in ('1', 'true', 'yes', 'hold')
            if raw_weight.upper() == 'HOLD':
                hold = True
                value = 0.0
            else:
                value = truncate(Decimal(raw_weight), trunc)
            if value != 0 or hold:
                out.setdefault(bar, {})[f"{row['market'].strip()}:{row['instrument_id']}"] = (value, hold)
    return out


def cmd_compare(args):
    with open(args.targets, encoding='utf-8-sig') as handle:
        targets = json.load(handle)
    if args.name not in targets:
        fail(f'{args.targets} 里没有 {args.name}')
    moox = {}
    for bar, weights in targets[args.name].items():
        parsed = {}
        for k, raw in weights.items():
            w, hold = parse_target_entry(raw)
            if w != 0 or hold:
                parsed[k] = (w, hold)
        moox[bar] = parsed
    ref = read_reference(args.reference, args.trunc)
    since = parse_time(args.since) if args.since else None
    until = parse_time(args.until) if args.until else None
    bars = sorted(b for b in set(moox) | set(ref)
                  if (since is None or parse_time(b) >= since) and (until is None or parse_time(b) <= until))
    if args.until is None and ref:
        last_ref = max(ref)
        bars = [b for b in bars if b <= last_ref]  # 参考数据只覆盖到它的最后一期
    multi_day = len({b[:10] for b in bars}) > 1
    report, worst, bad, prev = [], 0.0, 0, None
    changed = shrink = nonempty = held_bars = 0
    for bar in bars:
        label = f'{bar[:10]} {bar[11:16]}' if multi_day else bar[11:16]
        m, r = moox.get(bar), ref.get(bar, {})
        if m is None:
            report.append(f'  {label} moox 没有 ok 结果（参考 {len(r)} 个）  ←')
            bad += 1
            continue
        ids = set(m) | set(r)
        diff = max((abs(m.get(i, (0.0, False))[0] - r.get(i, (0.0, False))[0]) for i in ids), default=0.0)
        hold_mismatches = sorted(i for i in (set(m) & set(r)) if m[i][1] != r[i][1])
        worst = max(worst, diff)
        ok = set(m) == set(r) and not hold_mismatches and diff <= args.atol
        bad += 0 if ok else 1
        nonempty += 1 if m else 0
        if any(v[1] for v in m.values()):
            held_bars += 1
        if prev is not None:
            changed += 1 if m != prev else 0
            shrink += 1 if len(m) < len(prev) else 0
        prev = m
        line = f'  {label} moox {len(m)} 个 / 参考 {len(r)} 个，最大差 {diff:.6g}'
        if not ok:
            parts = []
            only_m = sorted(set(m) - set(r))[:3]
            only_r = sorted(set(r) - set(m))[:3]
            if only_m or only_r:
                parts.append(f'只在 moox：{only_m} 只在参考：{only_r}')
            if hold_mismatches:
                parts.append(f'hold 状态不同：{hold_mismatches[:3]}')
            line += ('  ' + ' '.join(parts) if parts else '') + '  ←'
        report.append(line)
    held_note = f'，含冻结持仓 {held_bars} 期' if held_bars else ''
    print(f'{args.name}：{len(bars)} 期，不一致 {bad} 期，最大权重差 {worst:.6g}；'
          f'有持仓 {nonempty} 期，权重变化 {changed} 期，持仓数减少 {shrink} 期{held_note}')
    if args.table or bad:
        print('\n'.join(report))
    if not bars:
        fail('窗口里没有可比的期')
    if bad:
        raise SystemExit(1)
    if shrink == 0:
        print('提示：窗口里持仓数从未减少，"整个币退出"的路径没有被检验到；在记录里写明，必要时延长窗口', file=sys.stderr)
    if nonempty == 0 or changed == 0:
        print('警告：窗口里没有持仓或权重从未变化，开仓 / 到期路径没有被检验到，需要更长或更活跃的窗口', file=sys.stderr)
        raise SystemExit(2)


# ---------------------------------------------------------------- 日志


def go_seconds(text):
    """解析 Go time.Duration 的字符串（含负时长，如 -50ms、1h2m3.5s、250ms、12µs、0s）。"""
    text = text.strip()
    if text in ('0', '0s', '-0s'):
        return 0.0
    sign = -1.0 if text.startswith('-') else 1.0
    body = text[1:] if text.startswith('-') else text
    total, pos = 0.0, 0
    units = {'h': 3600, 'm': 60, 's': 1, 'ms': 1e-3, 'us': 1e-6, 'µs': 1e-6, 'μs': 1e-6, 'ns': 1e-9}
    for number, unit in re.findall(r'([\d.]+)(ms|us|µs|μs|ns|h|m|s)', body):
        total += float(number) * units[unit]
        pos += len(number) + len(unit)
    if pos != len(body) or pos == 0:
        fail(f'无法解析时长：{text}')
    return sign * total


def log_time(text, tz):
    return dt.datetime.strptime(text, '%Y-%m-%d %H:%M:%S.%f').replace(tzinfo=tz).astimezone(UTC)


def parse_tz(text):
    m = re.fullmatch(r'([+-])(\d\d):(\d\d)', text)
    if not m:
        fail(f'--log-tz 的格式是 +08:00：{text}')
    delta = dt.timedelta(hours=int(m.group(2)), minutes=int(m.group(3)))
    return dt.timezone(delta if m.group(1) == '+' else -delta)


ENGINE_START = re.compile(r'(\S+ \S+)\s.*factor_period_start task_id=(\S+) period_time=(\S+)(?:\s+mode=(-?\d+))?')
ENGINE_FAILED = re.compile(r'(\S+ \S+)\s.*factor_period_failed task_id=(\S+) period_time=(\S+)')
ENGINE_DONE = re.compile(r'(\S+ \S+)\s.*factor_period_done task_id=(\S+) period_time=(\S+) status=(\S+) .*?duration=(\S+)(.*)')
ENGINE_START_MSG = re.compile(r'factor_period_start task_id=(\S+) period_time=(\S+)(?:\s+mode=(-?\d+))?')
ENGINE_FAILED_MSG = re.compile(r'factor_period_failed task_id=(\S+) period_time=(\S+)')
ENGINE_DONE_MSG = re.compile(r'factor_period_done task_id=(\S+) period_time=(\S+) status=(\S+) .*?duration=(\S+)(.*)')
STRATEGY_TIMING = re.compile(r'(\S+ \S+)\s.*实例 (\S+) 周期 (\S+) (\S+) 耗时：K线至就绪=(\S+) 就绪等待=(\S+) 读取=(\S+)（.*?） '
                             r'求值=([^\s（]+)(?:（[^）]*）)? 提交=(\S+) 本期处理=(\S+) 总计=(\S+)')


def parse_engine_logs_json(path):
    """解析 moox-cli logs query 导出的 JSON 日志（适配无法直接 SSH 的只出站因子机）。
    logs query 默认按时间倒序返回，这里先按 (logged_at, seq) 升序重排，并仅采集实时周期（mode=1），
    过滤历史补算（mode=2）/空洞恢复（mode=0）及失败重试前未闭合的 start。"""
    with open(path, encoding='utf-8-sig') as handle:
        doc = json.load(handle)
    raw_rows = doc.get('rows', []) if isinstance(doc, dict) else doc
    indexed = [(idx, row) for idx, row in enumerate(raw_rows) if row.get('logged_at') is not None]
    # 若输入本来是倒序（logs query 默认 --order desc），相同毫秒且无 seq 时需反转原始下标保持先后顺序
    is_desc = len(indexed) >= 2 and int(indexed[0][1]['logged_at']) > int(indexed[-1][1]['logged_at'])
    indexed.sort(key=lambda item: (
        int(item[1]['logged_at']),
        int(item[1]['seq']) if item[1].get('seq') is not None else (-item[0] if is_desc else item[0]),
    ))
    starts, done = {}, {}
    pending_start, pending_live = {}, {}
    for _, row in indexed:
        msg = row.get('message', '') or ''
        at = dt.datetime.fromtimestamp(int(row['logged_at']) / 1000.0, UTC)
        m = ENGINE_START_MSG.search(msg)
        if m:
            key = (m.group(1), m.group(2))
            is_live = (m.group(3) is None) or (int(m.group(3)) == 1)
            pending_live[key] = is_live
            if is_live:
                pending_start[key] = at
            continue
        m = ENGINE_FAILED_MSG.search(msg)
        if m:
            key = (m.group(1), m.group(2))
            pending_start.pop(key, None)
            pending_live.pop(key, None)
            continue
        m = ENGINE_DONE_MSG.search(msg)
        if m:
            key = (m.group(1), m.group(2))
            if not pending_live.pop(key, True):
                pending_start.pop(key, None)
                continue
            if key in pending_start:
                starts[key] = pending_start.pop(key)
            stages = {k: go_seconds(v) for k, v in re.findall(r'\b(plan|load|compute|assemble|write|report)=(\S+)', m.group(5))}
            done[key] = {'at': at, 'status': m.group(3), 'duration': go_seconds(m.group(4)), **stages}
    return starts, done


def load_engine_events(args, tasks, tz):
    if args.factor_logs_json:
        return parse_engine_logs_json(args.factor_logs_json)
    if args.engine_log:
        text = open(args.engine_log, encoding='utf-8-sig', errors='replace').read()
    else:
        log_path = args.engine_log_path or default_engine_log(args.deploy_root)
        pattern = f"factor_period_(start|done|failed) task_id=({'|'.join(re.escape(t) for t in tasks)}) "
        q_engine_log = shlex.quote(log_path)
        engine_cmd = (
            f"test -f {q_engine_log} && test -r {q_engine_log} "
            f"|| {{ echo '因子引擎日志不存在或不是可读普通文件:' {q_engine_log} >&2; exit 2; }}; "
            f"grep -a -E {shlex.quote(pattern)} {q_engine_log}"
        )
        text = ssh(args.factor_host, engine_cmd, allow_codes=(0, 1))
    return parse_engine(text, tz)


def parse_engine(text, tz):
    starts, done = {}, {}
    pending_start, pending_live = {}, {}
    for line in text.splitlines():
        m = ENGINE_START.match(line)
        if m:
            key = (m.group(2), m.group(3))
            is_live = (m.group(4) is None) or (int(m.group(4)) == 1)
            pending_live[key] = is_live
            if is_live:
                pending_start[key] = log_time(m.group(1), tz)
            continue
        m = ENGINE_FAILED.match(line)
        if m:
            key = (m.group(2), m.group(3))
            pending_start.pop(key, None)
            pending_live.pop(key, None)
            continue
        m = ENGINE_DONE.match(line)
        if m:
            key = (m.group(2), m.group(3))
            if not pending_live.pop(key, True):
                pending_start.pop(key, None)
                continue
            if key in pending_start:
                starts[key] = pending_start.pop(key)
            stages = {k: go_seconds(v) for k, v in re.findall(r'\b(plan|load|compute|assemble|write|report)=(\S+)', m.group(6))}
            done[key] = {'at': log_time(m.group(1), tz), 'status': m.group(4),
                         'duration': go_seconds(m.group(5)), **stages}
    return starts, done


def match_engine_period(task, bar_end, step, starts, done, match_mode):
    """先按 bar_end - step 精确匹配（适配加密货币 24x7 等长周期）；
    若未命中且启用 nearest 或日线/时段模式（bar_minutes >= 1440），则在 [bar_end - 24h, bar_end) 中取最近一个完成的 period_time（适配 A/港/美股日线与交易时段）。"""
    exact = (bar_end - step).strftime('%Y-%m-%dT%H:%M:%SZ')
    s, d = starts.get((task, exact)), done.get((task, exact))
    if s and d:
        return s, d
    if match_mode != 'nearest' and step < dt.timedelta(days=1):
        return None, None
    best_period = None
    best_pair = (None, None)
    earliest = bar_end - dt.timedelta(days=1)
    for (t, period_text), done_entry in done.items():
        if t != task or (t, period_text) not in starts:
            continue
        period = parse_time(period_text)
        if earliest <= period < bar_end and (best_period is None or period > best_period):
            best_period = period
            best_pair = (starts[(t, period_text)], done_entry)
    return best_pair


def cmd_latency(args):
    pairs = {}
    for name, value in parse_pairs(args.pair, '--pair').items():
        if ':' not in value:
            fail(f'--pair 的格式是 名称=实例ID:因子任务ID：{value}')
        pairs[name] = tuple(value.split(':', 1))
    tz = parse_tz(args.log_tz)
    starts, done = load_engine_events(args, [t for _, t in pairs.values()], tz)
    if args.strategy_log:
        text = open(args.strategy_log, encoding='utf-8-sig', errors='replace').read()
    else:
        log_path = args.strategy_log_path or default_strategy_log(args.deploy_root)
        ids_pattern = '|'.join(re.escape(i) for i, _ in pairs.values())
        q_log = shlex.quote(log_path)
        remote_cmd = (
            f"test -f {q_log} && test -r {q_log} || {{ echo '策略日志不存在或不是可读普通文件:' {q_log} >&2; exit 2; }}; "
            f"grep -a {shlex.quote('耗时：')} {q_log} | grep -a -E {shlex.quote(ids_pattern)}"
        )
        text = ssh(args.control, remote_cmd, allow_codes=(0, 1))
    timing = {}
    for line in text.splitlines():
        m = STRATEGY_TIMING.match(line)
        if m:
            v = [go_seconds(m.group(i)) for i in range(5, 12)]
            timing[(m.group(2), m.group(3))] = {'status': m.group(4), 'ready': v[0], 'wait': v[1], 'read': v[2],
                                                'eval': v[3], 'commit': v[4], 'total': v[6]}
    since = parse_time(args.since)
    until = parse_time(args.until) if args.until else None
    step = dt.timedelta(minutes=args.bar_minutes)
    keys = ['收盘→因子开算', '因子 load', '因子 compute', '因子 写出', '因子合计', '因子完成→就绪', '就绪等待', '读取', '求值', '总计']
    print(f'统计区间：bar_end ≥ {since:%Y-%m-%d %H:%M}Z' + (f'，≤ {until:%Y-%m-%d %H:%M}Z' if until else '') + '；单位秒；p50 / p95')
    for name, (instance, task) in pairs.items():
        rows = []
        for (iid, bar_text), r in timing.items():
            if iid != instance:
                continue
            bar_end = parse_time(bar_text)
            if bar_end < since or (until and bar_end > until):
                continue
            s, d = match_engine_period(task, bar_end, step, starts, done, args.match_mode)
            if not s or not d:
                continue
            ready_at = bar_end + dt.timedelta(seconds=r['ready'])
            rows.append({'bar_end': bar_end, 'status': r['status'],
                         '收盘→因子开算': (s - bar_end).total_seconds(),
                         '因子 load': d.get('load', 0.0), '因子 compute': d.get('compute', 0.0),
                         '因子 写出': d.get('assemble', 0.0) + d.get('write', 0.0) + d.get('report', 0.0),
                         '因子合计': (d['at'] - s).total_seconds(), '因子完成→就绪': (ready_at - d['at']).total_seconds(),
                         '就绪等待': r['wait'], '读取': r['read'], '求值': r['eval'], '总计': r['total']})
        rows.sort(key=lambda x: x['bar_end'])
        cold, steady = rows[:args.cold], rows[args.cold:]
        print(f'\n== {name}（实例 {instance}，任务 {task}）：冷启动 {len(cold)} 期，稳态 {len(steady)} 期，'
              f'非 ok {sum(1 for x in rows if x["status"] != "ok")} 期')
        for label, group in (('冷启动', cold), ('稳态', steady)):
            if group:
                print(f'  {label}：' + '；'.join(f'{k} {pct([x[k] for x in group], .5):.2f}/{pct([x[k] for x in group], .95):.2f}' for k in keys))
        if args.table:
            for x in rows:
                print('   ', x['bar_end'].strftime('%m-%d %H:%M'), x['status'], ' '.join(f'{k}={x[k]:.2f}' for k in keys))
        if len(steady) < args.min_steady:
            print(f'  注意：稳态只有 {len(steady)} 期，验收要求至少 {args.min_steady} 期')


def cmd_task_lag(args):
    tz = parse_tz(args.log_tz)
    _, done = load_engine_events(args, args.task, tz)
    since = parse_time(args.since) if args.since else None
    until = parse_time(args.until) if args.until else None
    excludes = []
    for item in args.exclude or []:
        if ',' not in item:
            fail(f'--exclude 的格式是 起点,终点（UTC）：{item}')
        a, b = item.split(',', 1)
        excludes.append((parse_time(a), parse_time(b)))
    offset_minutes = args.close_offset_minutes if args.close_offset_minutes is not None else args.bar_minutes
    step = dt.timedelta(minutes=offset_minutes)
    for task in args.task:
        groups = {'边界分钟': [], '其余分钟': []}
        for (t, period_text), d in done.items():
            if t != task:
                continue
            period = parse_time(period_text)
            if (since and period < since) or (until and period > until) or any(a <= period <= b for a, b in excludes):
                continue
            close = period + step
            on_boundary = args.boundary and (close.hour * 60 + close.minute) % args.boundary == 0
            groups['边界分钟' if on_boundary else '其余分钟'].append(((d['at'] - close).total_seconds(), d['status'], d.get('compute', 0.0)))
        for label, g in groups.items():
            if not g:
                continue
            lags = [x[0] for x in g]
            status = Counter(x[1] for x in g)
            print(f'{task} {label}（收盘落在 {args.boundary} 分钟边界）' if label == '边界分钟' else f'{task} {label}',
                  f'{len(g)} 期，状态 {dict(status)}；收盘→完成 p50 {pct(lags, .5):.2f} p95 {pct(lags, .95):.2f} max {max(lags):.2f}；'
                  f'compute p50 {pct([x[2] for x in g], .5):.2f}')


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest='cmd', required=True)

    def db_args(p):
        p.add_argument('--instance', action='append', help='名称=实例ID，可重复')
        p.add_argument('--session-id', help='只看指定 c_session_id（留空默认取该实例最新一次有结果的会话，避免多会话混算）')
        p.add_argument('--db', help='本地策略库 SQLite；不给时经 SSH 只读打开生产库')
        p.add_argument('--control', help='控制机 SSH 目标（user@host）')
        p.add_argument('--deploy-root', default=DEFAULT_DEPLOY_ROOT, help='远端部署根目录（默认 /data/moox）')

    def log_args(p):
        p.add_argument('--engine-log', help='本地因子引擎日志；不给时经 SSH 从 --factor-host 抓取')
        p.add_argument('--factor-logs-json', help='moox-cli logs query 导出的因子引擎 JSON 日志（默认即为 JSON，勿加 --json；建议带 --order asc）')
        p.add_argument('--engine-log-path', help='远端因子引擎日志路径（默认 <deploy-root>/logs/factor-engine/trpc.log）')
        p.add_argument('--factor-host', help='因子机 SSH 目标（user@host；只在局域网可达）')
        p.add_argument('--deploy-root', default=DEFAULT_DEPLOY_ROOT, help='远端部署根目录（默认 /data/moox）')
        p.add_argument('--log-tz', default='+08:00', help='文本日志时间戳的时区')
        p.add_argument('--bar-minutes', type=int, default=5, help='周期长度（分钟）；bar_end = period_time + 周期')

    p = sub.add_parser('targets', help='导出每期目标权重')
    db_args(p)
    p.add_argument('--replay', action='append', help='名称=回放ID，可重复：导出研究回放（含策略池回放）每期的目标权重，再用 compare 比对')
    p.add_argument('--since', help='只导出 bar_end ≥ since 的期（RFC3339 UTC）')
    p.add_argument('--until', help='只导出 bar_end ≤ until 的期（RFC3339 UTC）')
    p.add_argument('--output')
    p.set_defaults(func=cmd_targets)

    p = sub.add_parser('summary', help='结果状态、跳过原因与状态体积')
    db_args(p)
    p.add_argument('--state-limit', type=int, default=256 * 1024)
    p.set_defaults(func=cmd_summary)

    p = sub.add_parser('compare', help='与参考框架的权重逐期比对')
    p.add_argument('--targets', required=True, help='targets 子命令的输出')
    p.add_argument('--name', required=True, help='targets 里的名称')
    p.add_argument('--reference', required=True, help='参考权重 CSV：bar_end（K 线收盘，RFC3339 UTC）,market（spot、swap 或 equity）,instrument_id,weight[,hold]')
    p.add_argument('--since')
    p.add_argument('--until')
    p.add_argument('--trunc', type=float, default=0.0, help='参考权重按此粒度向零截断（与 moox 输出精度一致，例如 1e-4）')
    p.add_argument('--atol', type=float, default=1e-9)
    p.add_argument('--table', action='store_true')
    p.set_defaults(func=cmd_compare)

    p = sub.add_parser('latency', help='端到端分段耗时')
    log_args(p)
    p.add_argument('--pair', action='append', help='名称=实例ID:因子任务ID，可重复')
    p.add_argument('--strategy-log', help='本地策略日志；不给时经 SSH 从控制机抓取')
    p.add_argument('--strategy-log-path', help='远端策略日志路径（默认 <deploy-root>/logs/strategy/trpc.log）')
    p.add_argument('--control')
    p.add_argument('--since', required=True, help='第一根 bar_end（UTC）')
    p.add_argument('--until')
    p.add_argument('--match-mode', choices=['exact', 'nearest'], default='exact',
                   help='bar_end 与因子 period_time 的关联方式：exact（默认，日线自动回退同日最近）或 nearest（适配股票分时/半日交易时段）')
    p.add_argument('--cold', type=int, default=3, help='启用后前几期算冷启动')
    p.add_argument('--min-steady', type=int, default=48)
    p.add_argument('--table', action='store_true')
    p.set_defaults(func=cmd_latency)

    p = sub.add_parser('task-lag', help='因子任务收盘到完成的耗时')
    log_args(p)
    p.add_argument('--task', action='append', required=True, help='因子任务 ID，可重复')
    p.add_argument('--since')
    p.add_argument('--until')
    p.add_argument('--close-offset-minutes', type=int, default=None,
                   help='period_time 到实际收盘的偏移分钟数（默认等于 --bar-minutes；例如 A 股日线 00:00Z 对应 07:00Z 收盘时填 420）')
    p.add_argument('--boundary', type=int, default=5, help='边界分钟（与新任务同时开算的那一分钟），0 表示不分组')
    p.add_argument('--exclude', action='append', help='排除的 period_time 区间：开始,结束（UTC），可重复；排除时在报告里写明原因')
    p.set_defaults(func=cmd_task_lag)

    args = ap.parse_args()
    args.func(args)


if __name__ == '__main__':
    main()
