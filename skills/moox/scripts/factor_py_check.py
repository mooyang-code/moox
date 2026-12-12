#!/usr/bin/env python3
"""把旧 Python 因子转写成表达式（DSL）之后的核对工具，流程见 references/factor-dsl.md。

子命令：
  synthetic    生成合成 OHLCV K 线 CSV（只用标准库）
  rows-to-csv  把 moox-cli data kline get / moox-cli data rows export 输出的 JSON 转成 CSV
  run-python   按旧契约 compute(df, params, context) 运行原 Python 因子，输出结果 CSV（需要 pandas）
  compare      逐值比较原 Python 结果与 factorexpr eval / 生产结果，按验收规则给出通过 / 失败（只用标准库）

CSV 统一格式：data_time（RFC3339 UTC）、subject_id、series_tag、各列；空值写空串。
"""
import argparse
import bisect
import csv
import importlib.util
import json
import math
import random
import re
import sys
from collections import defaultdict
from datetime import datetime, timedelta, timezone

IDENTITY = ("data_time", "subject_id", "series_tag")
# compare 的分类：一致、双空、暖机期新空（允许）、窗口覆盖空洞的新空（允许：这是离线工具 factorexpr 的屏蔽，生产先填充再计算、不屏蔽）、其余新空、原空新有值、离散跳变、超差。
BUCKETS = ("compared", "match", "both_null", "old_value_new_null_warmup", "old_value_new_null_gap", "old_value_new_null",
           "old_null_new_value", "discrete_flip", "mismatch")
MINUTES_PER_DAY = 24 * 60
DEFAULT_SYNTHETIC_START = "2026-10-01T00:00:00Z"
EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)


def parse_time(raw):
    raw = raw.strip()
    if raw.endswith("Z"):
        raw = raw[:-1] + "+00:00"
    value = datetime.fromisoformat(raw)
    if value.tzinfo is None:
        value = value.replace(tzinfo=timezone.utc)
    return value.astimezone(timezone.utc)


def format_time(value):
    return value.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def format_error_time(value):
    utc = value.astimezone(timezone.utc)
    if utc.microsecond:
        return utc.strftime("%Y-%m-%dT%H:%M:%S.%fZ")
    return utc.strftime("%Y-%m-%dT%H:%M:%SZ")


def is_bar_aligned(at, step, offset):
    return ((at.astimezone(timezone.utc) - EPOCH) - offset) % step == timedelta(0)


def _parse_intraday_minutes(raw, original):
    match = re.fullmatch(r"([1-9][0-9]{0,4})([mh])", raw)
    if not match:
        raise SystemExit(
            f"频率只支持 1m～1d 内的规范周期（整除一天的 <N>m/<N>h、1d 或日内偏移 <周期>@<偏移>，如 1h@15m、4h@2h），得到 {original!r}"
        )
    num = int(match.group(1))
    unit = match.group(2)
    minutes = num if unit == "m" else num * 60
    if minutes <= 0 or minutes >= MINUTES_PER_DAY or MINUTES_PER_DAY % minutes != 0:
        raise SystemExit(
            f"频率只支持 1m～1d 内的规范周期（整除一天的 <N>m/<N>h、1d 或日内偏移 <周期>@<偏移>，如 1h@15m、4h@2h），得到 {original!r}"
        )
    if unit == "m" and minutes % 60 == 0:
        raise SystemExit(f"请使用规范写法 {minutes // 60}h 代替 {raw!r}")
    return minutes


def parse_bar_freq(text):
    """解析与因子模块（packages/frequency + domain.ParseFrequency）一致的 1m～1d 规范频率（含日内分钟偏移），返回 (step, offset)。"""
    value = (text or "").strip()
    if "@" not in value:
        if value == "1d":
            return timedelta(days=1), timedelta(0)
        return timedelta(minutes=_parse_intraday_minutes(value, text)), timedelta(0)
    parts = value.split("@")
    if len(parts) != 2 or not parts[0] or not parts[1]:
        raise SystemExit(
            f"频率只支持 1m～1d 内的规范周期（整除一天的 <N>m/<N>h、1d 或日内偏移 <周期>@<偏移>，如 1h@15m、4h@2h），得到 {text!r}"
        )
    base_raw, offset_raw = parts
    base_minutes = _parse_intraday_minutes(base_raw, text)
    off_match = re.fullmatch(r"([1-9][0-9]{0,4})([mh])", offset_raw)
    if not off_match:
        raise SystemExit(
            f"偏移写法不合法（须为整分钟规范写法 <N>m 或 <H>h，无前导零且不为 0，如 1h@15m、4h@2h），得到 {text!r}"
        )
    off_num = int(off_match.group(1))
    off_unit = off_match.group(2)
    offset_minutes = off_num if off_unit == "m" else off_num * 60
    if offset_minutes <= 0 or offset_minutes >= base_minutes:
        raise SystemExit(f"偏移必须大于 0 且小于基础周期 {base_raw}，得到 {text!r}")
    if off_unit == "m" and offset_minutes % 60 == 0:
        raise SystemExit(f"请使用规范写法 {base_raw}@{offset_minutes // 60}h 代替 {text!r}")
    return timedelta(minutes=base_minutes), timedelta(minutes=offset_minutes)


def number(raw):
    if raw is None:
        return math.nan
    if isinstance(raw, bool):
        return float(int(raw))
    if isinstance(raw, (int, float)):
        return float(raw)
    text = str(raw).strip()
    if text == "" or text.lower() in ("null", "nan", "none"):
        return math.nan
    return float(text)


def write_csv(path, header, rows):
    handle = open(path, "w", newline="", encoding="utf-8") if path else sys.stdout
    try:
        writer = csv.writer(handle)
        writer.writerow(header)
        writer.writerows(rows)
    finally:
        if path:
            handle.close()


def cell(value):
    if value is None:
        return ""
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, float) and (math.isnan(value) or math.isinf(value)):
        return ""
    return repr(float(value)) if isinstance(value, float) else str(value)


# ---------------------------------------------------------------- synthetic


def cmd_synthetic(args):
    rng = random.Random(args.seed)
    step, offset = parse_bar_freq(args.freq)
    if args.start is None:
        start = parse_time(DEFAULT_SYNTHETIC_START) + offset
    else:
        start = parse_time(args.start)
        if not is_bar_aligned(start, step, offset):
            raise SystemExit(f"起点 {args.start!r} 未按频率 {args.freq!r} 对齐")
    rows = []
    for s in range(args.subjects):
        subject = f"S{s:03d}-USDT"
        price = 100 * (1 + s)
        dropped = set(rng.sample(range(args.bars // 2, args.bars), args.gaps)) if args.gaps else set()
        for i in range(args.bars):
            open_ = price
            price *= math.exp(rng.gauss(0, 0.004))
            if i % 97 == 13:
                price = open_  # 偶尔收平，覆盖“涨跌为 0”和并列名次
            high = max(open_, price) * (1 + abs(rng.gauss(0, 0.002)))
            low = min(open_, price) * (1 - abs(rng.gauss(0, 0.002)))
            volume = rng.uniform(100, 1000)
            if i in dropped:
                continue
            rows.append([format_time(start + i * step), subject, args.tag,
                         repr(open_), repr(high), repr(low), repr(price), repr(volume), repr(volume * price)])
    write_csv(args.output, list(IDENTITY) + ["open", "high", "low", "close", "volume", "quote_volume"], rows)


# ---------------------------------------------------------------- rows-to-csv


def typed(value):
    """返回 (kind, val)：区分数值、布尔、字符串与空值，避免对字符串/元信息列强制 float 崩溃。"""
    if not isinstance(value, dict):
        if value is None:
            return ("null", None)
        if isinstance(value, bool):
            return ("bool", value)
        if isinstance(value, (int, float)):
            return ("number", value)
        return ("string", str(value))
    if "double_value" in value:
        return ("number", value["double_value"])
    if "int_value" in value:
        return ("number", value["int_value"])
    if "bool_value" in value:
        return ("bool", bool(value["bool_value"]))
    if "string_value" in value:
        return ("string", value["string_value"])
    if "json_value" in value:
        raw_json = value["json_value"]
        return ("string", raw_json if isinstance(raw_json, str) else json.dumps(raw_json, ensure_ascii=False))
    if "time_value" in value:
        return ("string", str(value["time_value"]))
    if "bytes_value" in value:
        return ("string", str(value["bytes_value"]))
    return ("null", None)


def format_typed_cell(entry):
    if entry is None:
        return ""
    kind, val = entry
    if kind == "null" or val is None:
        return ""
    if kind == "number":
        return cell(number(val))
    if kind == "bool":
        return "true" if val else "false"
    return str(val)


def cmd_rows_to_csv(args):
    records = {}
    columns = []
    explicit = set(args.columns) if args.columns else None
    for path in args.inputs:
        with open(path, encoding="utf-8-sig") as handle:
            payload = json.load(handle)
        for row in payload.get("rows", []):
            key = row.get("key") or {}
            ts = key.get("time_series")
            if not isinstance(ts, dict):
                raise SystemExit(f"{path} 含非时序行或缺少 key.time_series：{key!r}")
            identity = (format_time(parse_time(ts["data_time"])), ts.get("subject_id", ""), ts.get("series_tag", ""))
            values = records.setdefault(identity, {})
            for field in row.get("fields", []):
                name = field["field_id"]
                if explicit is not None:
                    if name not in explicit:
                        continue
                elif name == "__params":
                    # 因子结果表的 __params 是 JSON 诊断列，默认跳过以免污染数值输入 CSV；显式 --columns __params 仍可导出。
                    continue
                if name not in columns:
                    columns.append(name)
                values[name] = typed(field.get("value"))
    if args.columns:
        columns = [c for c in args.columns if c in columns]
    ordered = sorted(records, key=lambda k: (k[1], k[2], k[0]))
    write_csv(args.output, list(IDENTITY) + columns,
              [list(k) + [format_typed_cell(records[k].get(c)) for c in columns] for k in ordered])
    print(f"{len(ordered)} 行，{len({(k[1], k[2]) for k in ordered})} 条序列，列：{', '.join(columns)}", file=sys.stderr)


# ---------------------------------------------------------------- run-python


def cmd_run_python(args):
    import pandas as pd

    step, offset = parse_bar_freq(args.freq)
    spec = importlib.util.spec_from_file_location("legacy_factor", args.factor_file)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    params = json.loads(args.params)
    bars = pd.read_csv(args.input, encoding="utf-8-sig", dtype={"subject_id": str, "series_tag": str}, keep_default_na=False, na_values=[""])
    if "subject_id" not in bars:
        bars["subject_id"] = "S"
    if "series_tag" not in bars:
        bars["series_tag"] = ""
    bars["series_tag"] = bars["series_tag"].fillna("")
    bars["data_time"] = pd.to_datetime(bars["data_time"], utc=True)
    inputs = [c.strip() for c in args.inputs.split(",")] if args.inputs else \
        [c for c in bars.columns if c not in IDENTITY]
    missing = [c for c in inputs if c not in bars.columns]
    if missing:
        raise SystemExit(f"输入 CSV 缺少列：{missing}")
    times = sorted(bars["data_time"].unique())
    if not times:
        raise SystemExit(f"输入 CSV {args.input} 没有任何数据行")
    if offset > timedelta(0):
        for raw_t in times:
            ts = pd.Timestamp(raw_t)
            if pd.isna(ts):
                raise SystemExit(f"输入 CSV 含无效时间戳，未按频率 {args.freq!r} 对齐")
            if ts.nanosecond != 0 or not is_bar_aligned(ts.to_pydatetime(), step, offset):
                label = ts.isoformat() if ts.nanosecond else format_error_time(ts.to_pydatetime())
                raise SystemExit(f"输入 CSV 时刻 {label} 未按频率 {args.freq!r} 对齐")
    # 旧 worker 的 context：period_time 是目标周期（这里取最后一根）的 Unix 秒，period_times 是本次输入覆盖的周期，
    # 时序因子另有 subject_id，截面因子另有 expected_subjects 与 available_subjects。
    base_context = {
        "period_time": int(pd.Timestamp(times[-1]).timestamp()),
        "frequency": args.freq,
        "period_times": [format_time(pd.Timestamp(t).to_pydatetime()) for t in times],
    }
    frames = []
    if args.type == "timeseries":
        # 旧契约：逐标的调用，输入只有 data_time、series_tag 与声明的输入列，按 (data_time, series_tag) 升序。
        for subject, group in bars.groupby("subject_id", sort=True):
            df = group.sort_values(["data_time", "series_tag"])[["data_time", "series_tag", *inputs]].reset_index(drop=True)
            out = module.compute(df, params, {**base_context, "subject_id": subject})
            out = out.copy()
            out["subject_id"] = subject
            frames.append(out)
    else:
        # 旧契约：截面因子一次拿到全部标的，多一列 subject_id，按 (data_time, series_tag, subject_id) 升序。
        df = bars.sort_values(["data_time", "series_tag", "subject_id"])[["data_time", "series_tag", "subject_id", *inputs]]
        subjects = sorted(df["subject_id"].unique())
        context = {**base_context, "expected_subjects": subjects, "available_subjects": subjects}
        frames.append(module.compute(df.reset_index(drop=True), params, context).copy())
    result = pd.concat(frames, ignore_index=True)
    outputs = [c for c in result.columns if c not in IDENTITY]
    result = result.sort_values(["subject_id", "series_tag", "data_time"])
    rows = []
    for record in result[["data_time", "subject_id", "series_tag", *outputs]].itertuples(index=False):
        rows.append([format_time(record[0].to_pydatetime()), record[1], record[2]] + [cell(number(v)) for v in record[3:]])
    write_csv(args.output, list(IDENTITY) + outputs, rows)
    print(f"{len(rows)} 行，输出列：{', '.join(outputs)}", file=sys.stderr)


# ---------------------------------------------------------------- compare


def read_result(path):
    with open(path, newline="", encoding="utf-8-sig") as handle:
        reader = csv.DictReader(handle)
        columns = [c for c in (reader.fieldnames or []) if c not in IDENTITY]
        rows = {}
        for line, record in enumerate(reader, start=2):
            key = (format_time(parse_time(record["data_time"])), record.get("subject_id") or "S", record.get("series_tag") or "")
            if key in rows:
                raise SystemExit(f"{path} 第 {line} 行与前面的行身份重复：{key}")
            rows[key] = {c: number(record[c]) for c in columns}
    return columns, rows


def in_range(key, start, end):
    at = parse_time(key[0])
    return (start is None or at >= start) and (end is None or at < end)


def cmd_compare(args):
    exp_cols, expected = read_result(args.expected)
    act_cols, actual = read_result(args.actual)
    step, offset = parse_bar_freq(args.freq)
    lookback, output_lookbacks = args.lookback, {}
    if args.check:
        with open(args.check, encoding="utf-8-sig") as handle:
            for line in handle:
                line = line.strip()
                if not line:
                    continue
                item = json.loads(line)
                if item.get("factor_id") == args.factor_id or (not args.factor_id and item.get("ok")):
                    if not item.get("ok"):
                        err = (item.get("error") or {}).get("message", "未知编译错误")
                        raise SystemExit(f"{args.check} 中因子 {item.get('factor_id')} 编译失败，无法用于 compare：{err}")
                    lookback, output_lookbacks = item["lookback"], item.get("output_lookbacks", {})
                    break
            else:
                raise SystemExit(f"{args.check} 里没有 {args.factor_id or '通过编译'} 的结果")
    if lookback is None:
        raise SystemExit("需要 --check（factor-expr.sh check 的输出）或 --lookback")
    start = parse_time(args.start) if args.start else None
    end = parse_time(args.end) if args.end else None
    rename = {}
    for item in args.rename:
        if "=" not in item:
            raise SystemExit(f"--rename 的格式是 原列名=DSL列名：{item}")
        k, v = item.split("=", 1)
        rename[k] = v
    tolerances = {}
    for item in args.column_rtol:
        if "=" not in item:
            raise SystemExit(f"--column-rtol 的格式是 列名=容差：{item}")
        k, v = item.split("=", 1)
        try:
            tolerances[k] = float(v)
        except ValueError as err:
            raise SystemExit(f"--column-rtol 容差不是合法浮点数：{item}") from err
    pairs = []
    for col in exp_cols:
        target = rename.get(col, col)
        if target in act_cols:
            pairs.append((col, target))
    missing_cols = [c for c in exp_cols if rename.get(c, c) not in act_cols]
    extra_cols = [c for c in act_cols if c not in {t for _, t in pairs}]

    # 合并 expected 与 actual 的已出现时刻作为序列存在集合与首根起点：
    # 生产复核时若 actual 含 --start 之前的预热数据、expected 只含比较区间，首根取两者中更早者，
    # 防止把比较区间前 lookback-1 根误判为暖机新空而放行假阴性；--strict-start / --no-warmup-null 则彻底禁止暖机豁免。
    # --observed-grid 与 moox-cli factor local eval --observed-grid 对齐：按全表观测到的交易时刻建轴，
    # 股票周末/节假日/午休/隔夜不会误触发空洞豁免，仅单标的自身停牌缺根才算空洞。
    present = defaultdict(set)
    all_times = set()
    for key in expected:
        t = parse_time(key[0])
        present[(key[1], key[2])].add(t)
        all_times.add(t)
    for key in actual:
        t = parse_time(key[0])
        present[(key[1], key[2])].add(t)
        all_times.add(t)

    if args.observed_grid:
        observed_axis = sorted(all_times)
        axis_index = {t: idx for idx, t in enumerate(observed_axis)}
        series_indices = {series: sorted(axis_index[t] for t in times) for series, times in present.items()}
        first_index = {series: idxs[0] for series, idxs in series_indices.items()}

        def warm(key, window):
            if args.strict_start or args.no_warmup_null:
                return False
            series = (key[1], key[2])
            return axis_index[parse_time(key[0])] - first_index[series] < window - 1

        def gapped(key):
            t_idx = axis_index[parse_time(key[0])]
            series = (key[1], key[2])
            lo_idx = max(t_idx - lookback + 1, first_index[series])
            idxs = series_indices[series]
            have = bisect.bisect_right(idxs, t_idx) - bisect.bisect_left(idxs, lo_idx)
            return have != (t_idx - lo_idx + 1)
    else:
        for t in sorted(all_times):
            if not is_bar_aligned(t, step, offset):
                raise SystemExit(f"输入 CSV 时刻 {format_error_time(t)} 未按频率 {args.freq!r} 对齐")
        sorted_times = {series: sorted(times) for series, times in present.items()}
        first = {series: times[0] for series, times in sorted_times.items()}

        def warm(key, window):
            if args.strict_start or args.no_warmup_null:
                return False
            return parse_time(key[0]) - first[(key[1], key[2])] < (window - 1) * step

        def gapped(key):
            at, series = parse_time(key[0]), (key[1], key[2])
            lo = max(at - (lookback - 1) * step, first[series])
            if (at - lo) % step != timedelta(0):
                return True
            want = ((at - lo) // step) + 1
            st = sorted_times[series]
            have = bisect.bisect_right(st, at) - bisect.bisect_left(st, lo)
            return have != want

    exp_keys = {k for k in expected if in_range(k, start, end)}
    act_keys = {k for k in actual if in_range(k, start, end)}
    report = {"lookback": lookback, "output_lookbacks": output_lookbacks,
              "missing_columns": missing_cols, "extra_columns": extra_cols,
              "rows_only_in_expected": len(exp_keys - act_keys),
              "rows_only_in_actual": len(act_keys - exp_keys), "columns": {}}
    failures = []
    if missing_cols:
        failures.append(f"DSL 结果缺少输出列 {missing_cols}（输出列名必须与原因子一致）")
    if report["rows_only_in_expected"] or report["rows_only_in_actual"]:
        failures.append(f"行集合不一致：只在原结果 {report['rows_only_in_expected']} 行，只在 DSL 结果 {report['rows_only_in_actual']} 行")
    common = sorted(exp_keys & act_keys, key=lambda k: (k[1], k[2], k[0]))
    for old_col, new_col in pairs:
        rtol = tolerances.get(new_col, args.rtol)
        window = output_lookbacks.get(new_col, lookback)
        stats = dict.fromkeys(BUCKETS, 0)
        examples = defaultdict(list)
        worst = 0.0
        for key in common:
            a, b = expected[key][old_col], actual[key][new_col]
            stats["compared"] += 1
            a_nan, b_nan = math.isnan(a), math.isnan(b)
            if a_nan and b_nan:
                stats["both_null"] += 1
                continue
            if b_nan:
                if warm(key, window):
                    bucket = "old_value_new_null_warmup"
                elif gapped(key):
                    bucket = "old_value_new_null_gap"
                else:
                    bucket = "old_value_new_null"
            elif a_nan:
                bucket = "old_null_new_value"
            else:
                diff = abs(a - b)
                rel = diff / max(1.0, abs(a))
                worst = max(worst, rel)
                if diff <= args.atol + rtol * max(abs(a), abs(b)):
                    stats["match"] += 1
                    continue
                bucket = "discrete_flip" if new_col in args.discrete else "mismatch"
            stats[bucket] += 1
            if len(examples[bucket]) < args.examples:
                examples[bucket].append({"data_time": key[0], "subject_id": key[1], "series_tag": key[2], "python": a, "dsl": b})
        both_value = stats["match"] + stats["mismatch"] + stats["discrete_flip"]
        column = {"rtol": rtol, "lookback": window, "max_rel_error": worst, **stats, "examples": examples}
        report["columns"][new_col] = column
        if stats["mismatch"]:
            failures.append(f"{new_col}：{stats['mismatch']} 个值超出容差 {rtol:g}")
        if stats["discrete_flip"] > args.max_discrete_ratio * max(both_value, 1):
            failures.append(f"{new_col}：离散跳变 {stats['discrete_flip']} 个，超过 {args.max_discrete_ratio:.0%}")
        if stats["old_null_new_value"]:
            failures.append(f"{new_col}：{stats['old_null_new_value']} 个原来为空、DSL 却有值")
        if stats["old_value_new_null"] and not args.allow_new_null:
            failures.append(f"{new_col}：有 {stats['old_value_new_null']} 个原来有值、DSL 为空，既不在暖机期也不在空洞窗口（需逐条解释后用 --allow-new-null 放行）")
        if stats["match"] == 0:
            failures.append(f"{new_col}：没有一个双方都有值且一致的点，样本不足或写法不对")
    report["failures"] = failures
    report["passed"] = not failures
    if args.report:
        with open(args.report, "w", encoding="utf-8") as handle:
            json.dump(report, handle, ensure_ascii=False, indent=2)
    print(f"{'列':<28}{'比较':>8}{'一致':>8}{'双空':>8}{'暖机新空':>9}{'空洞新空':>9}{'其余新空':>9}{'旧空新值':>9}{'跳变':>6}{'超差':>6}  最大相对误差")
    for name, c in report["columns"].items():
        print(f"{name:<28}{c['compared']:>8}{c['match']:>8}{c['both_null']:>8}{c['old_value_new_null_warmup']:>9}"
              f"{c['old_value_new_null_gap']:>9}{c['old_value_new_null']:>9}{c['old_null_new_value']:>9}"
              f"{c['discrete_flip']:>6}{c['mismatch']:>6}  {c['max_rel_error']:.3g}")
        for bucket in ("mismatch", "discrete_flip", "old_value_new_null", "old_null_new_value"):
            for example in c["examples"].get(bucket, []):
                print(f"    {bucket}: {example}")
    if extra_cols:
        print(f"DSL 多出的列（不参与比较）：{extra_cols}")
    if failures:
        print("\n未通过：")
        for failure in failures:
            print(f"  - {failure}")
        return 1
    print("\n通过")
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    p = sub.add_parser("synthetic", help="生成合成 OHLCV K 线")
    p.add_argument("--subjects", type=int, default=5)
    p.add_argument("--bars", type=int, default=600)
    p.add_argument("--freq", default="1m")
    p.add_argument("--start", default=None, help=f"起始时刻（RFC3339 UTC；默认 {DEFAULT_SYNTHETIC_START} 加上频率偏移）")
    p.add_argument("--tag", default="venue:binance|market:spot|source:spot_http")
    p.add_argument("--gaps", type=int, default=0, help="每个标的在后半段随机删掉的行数，用来观察空洞语义")
    p.add_argument("--seed", type=int, default=20261018)
    p.add_argument("--output")
    p.set_defaults(func=cmd_synthetic)

    p = sub.add_parser("rows-to-csv", help="把时序行 JSON 转成 CSV")
    p.add_argument("inputs", nargs="+")
    p.add_argument("--columns", nargs="*", help="只保留这些列（未指定时自动跳过 __params 诊断列）")
    p.add_argument("--output")
    p.set_defaults(func=cmd_rows_to_csv)

    p = sub.add_parser("run-python", help="按旧契约运行原 Python 因子")
    p.add_argument("--factor-file", required=True)
    p.add_argument("--params", default="{}", help="原目录里的 params，JSON")
    p.add_argument("--type", choices=["timeseries", "cross_section"], default="timeseries")
    p.add_argument("--freq", required=True, help="源数据频率（1m～1d 规范周期，支持日内偏移如 1h@15m），传给旧接口的 context.frequency")
    p.add_argument("--inputs", help="原目录里的 input_columns，逗号分隔；不写时传入全部数值列")
    p.add_argument("--input", required=True)
    p.add_argument("--output")
    p.set_defaults(func=cmd_run_python)

    p = sub.add_parser("compare", help="逐值比较原结果与 DSL 结果")
    p.add_argument("--expected", required=True, help="run-python 的输出或生产导出结果")
    p.add_argument("--actual", required=True, help="factorexpr eval / factor local eval 的输出")
    p.add_argument("--freq", required=True, help="源数据频率（1m～1d 规范周期，支持日内偏移如 1h@15m）")
    p.add_argument("--check", help="factor-expr.sh check 的输出（JSON Lines），取因子回看与每个输出的回看")
    p.add_argument("--factor-id", help="--check 文件里有多个因子时指定")
    p.add_argument("--lookback", type=int, help="没有 --check 时手填因子回看（所有输出共用）")
    p.add_argument("--start", help="只比较 data_time ≥ start 的行（RFC3339）；提前加载的预热数据用它排除")
    p.add_argument("--end", help="只比较 data_time < end 的行（RFC3339）")
    p.add_argument("--strict-start", action="store_true", help="严格模式：比较区间内不允许暖机新空豁免（生产复核时启用）")
    p.add_argument("--no-warmup-null", action="store_true", help="禁用暖机新空豁免（用于 ema_relaxed / ts_mean_relaxed 等宽松算子核对）")
    p.add_argument("--observed-grid", action="store_true", help="按实际出现的交易时间戳建网格（股票日线/分时迁移与复核必加，与 factor local eval --observed-grid 对齐）")
    p.add_argument("--rtol", type=float, default=1e-9)
    p.add_argument("--atol", type=float, default=1e-12)
    p.add_argument("--column-rtol", nargs="*", default=[], help="按列放宽容差，例如 zf_std_20=1e-7")
    p.add_argument("--discrete", nargs="*", default=[], help="排名类输出列：超差按离散跳变计")
    p.add_argument("--max-discrete-ratio", type=float, default=0.01)
    p.add_argument("--allow-new-null", action="store_true", help="暖机期与空洞窗口之外的“原有值、DSL 为空”已逐条解释")
    p.add_argument("--rename", nargs="*", default=[], help="原列名=DSL 列名（只在确需改名时用）")
    p.add_argument("--examples", type=int, default=3)
    p.add_argument("--report", help="把完整报告写成 JSON")
    p.set_defaults(func=cmd_compare)

    args = parser.parse_args()
    sys.exit(args.func(args) or 0)


if __name__ == "__main__":
    main()
