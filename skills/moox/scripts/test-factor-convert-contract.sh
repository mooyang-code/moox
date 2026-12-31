#!/usr/bin/env bash
# 因子转换工具链的契约测试（只依赖 Go 与 Python 标准库，不需要 pandas）：
# factor-expr.sh check / eval 能处理生产因子库，factor_py_check.py 的 synthetic、rows-to-csv、compare 按约定工作，
# compare 对一致的结果判通过、对写错的转写判失败。
set -euo pipefail

SCRIPT_DIR="$(cd "${BASH_SOURCE[0]%/*}" && pwd -P)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd -P)"
FX="${SCRIPT_DIR}/factor-expr.sh"
CHECK="${SCRIPT_DIR}/factor_py_check.py"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/moox-factor-convert.XXXXXX")"
trap 'rm -rf "${TMP}"' EXIT
fail() { echo "factor convert contract: $*" >&2; exit 1; }

"${FX}" check --library "${REPO_ROOT}/modules/factor/factors/price_volume.yaml" > "${TMP}/check.jsonl"
[[ "$(grep -c '"ok":true' "${TMP}/check.jsonl")" == 11 ]] || fail "生产因子库应当 11 个全部编译通过"
grep -q '"factor_id":"zscore_abs_mean_q".*"lookback":358' "${TMP}/check.jsonl" || fail "zscore_abs_mean_q 的回看应按参数上限推导为 358"
"${FX}" functions --json | python3 -c 'import json,sys; names={f["name"] for f in json.load(sys.stdin)}; assert {"ts_mean","cs_rank","where","ema","ema_relaxed","ts_mean_relaxed"} <= names'

# factor-dsl.md 第 4 节 rolling().apply(内置函数) 对照表里的写法都要能编译（逐值等价性已在文档里记录过核对结果）
cat > "${TMP}/apply.yaml" <<'EOF'
- factor_id: apply_map
  name: apply 对照表
  spec: |
    params: {n: {type: int, min: 4, max: 100, default: 20}}
    outputs:
      np_std: ts_std(close, n) * sqrt((n - 1) / n)
      np_var: ts_var(close, n) * (n - 1) / n
      np_argmax: n - 1 - ts_argmax(close, n)
      np_ptp: ts_max(close, n) - ts_min(close, n)
      np_pct: ts_quantile(close, n, 0.3)
      sp_skew: ts_skew(close, n) * (n - 2) / sqrt(n * (n - 1))
      sp_kurt: (ts_kurt(close, n) * (n - 2) * (n - 3) / (n - 1) - 6) / (n + 1)
EOF
"${FX}" check --library "${TMP}/apply.yaml" | grep -q '"ok":true' || fail "apply 对照表里的写法应当全部编译通过"

python3 "${CHECK}" synthetic --subjects 3 --bars 120 --output "${TMP}/bars.csv"
[[ "$(wc -l < "${TMP}/bars.csv" | tr -d ' ')" == 361 ]] || fail "合成数据应为 3×120 行加表头"

cat > "${TMP}/lib.yaml" <<'EOF'
- factor_id: bias
  name: Bias
  spec: |
    params: {window: {type: int, min: 2, max: 120, default: 20}}
    output: close / ts_mean(close, window)
- factor_id: bias_wrong
  name: 多减了 1 的 Bias
  spec: |
    params: {window: {type: int, min: 2, max: 120, default: 20}}
    output: close / ts_mean(close, window) - 1
EOF
"${FX}" eval --library "${TMP}/lib.yaml" --factor-id bias --input "${TMP}/bars.csv" --freq 1m --output "${TMP}/a.csv"
"${FX}" eval --library "${REPO_ROOT}/modules/factor/factors/price_volume.yaml" --factor-id bias --input "${TMP}/bars.csv" --freq 1m --output "${TMP}/b.csv"
"${FX}" eval --library "${TMP}/lib.yaml" --factor-id bias_wrong --input "${TMP}/bars.csv" --freq 1m --output "${TMP}/wrong.csv"
python3 "${CHECK}" compare --expected "${TMP}/b.csv" --actual "${TMP}/a.csv" --freq 1m --lookback 20 >/dev/null || fail "相同的写法应当通过"
if python3 "${CHECK}" compare --expected "${TMP}/b.csv" --actual "${TMP}/wrong.csv" --freq 1m --lookback 20 >/dev/null; then
  fail "写错的转写必须判失败"
fi

# 回归 0：含缺根（synthetic --gaps）的完整转换比对流程：
# 1) 旧 Python 因子按行滚动 + eval --no-fill-gaps：compare 通过且空洞点归入“空洞新空”；
# 2) 默认 eval（--fill-gaps）：仅输出真实行（行数与输入完全一致），且不因空洞置空。
python3 "${CHECK}" synthetic --subjects 3 --bars 180 --gaps 5 --output "${TMP}/bars_gap.csv"
python3 - "${TMP}/bars_gap.csv" "${TMP}/py_gap.csv" <<'PY'
import csv, sys
from collections import defaultdict
by_key = defaultdict(list)
with open(sys.argv[1], newline="", encoding="utf-8") as f:
    for r in csv.DictReader(f):
        by_key[(r["subject_id"], r["series_tag"])].append(r)
with open(sys.argv[2], "w", newline="", encoding="utf-8") as f:
    w = csv.writer(f)
    w.writerow(["data_time", "subject_id", "series_tag", "bias"])
    for (sub, tag), rows in sorted(by_key.items()):
        rows.sort(key=lambda x: x["data_time"])
        buf = []
        for r in rows:
            c = float(r["close"])
            buf.append(c)
            if len(buf) > 20:
                buf.pop(0)
            val = c / (sum(buf) / len(buf)) if len(buf) == 20 else ""
            w.writerow([r["data_time"], sub, tag, f"{val:.16g}" if val != "" else ""])
PY
"${FX}" check --library "${TMP}/lib.yaml" --factor-id bias > "${TMP}/gap_check.jsonl"
"${FX}" eval --library "${TMP}/lib.yaml" --factor-id bias --input "${TMP}/bars_gap.csv" --freq 1m --no-fill-gaps --output "${TMP}/dsl_gap_nofill.csv"
python3 "${CHECK}" compare --expected "${TMP}/py_gap.csv" --actual "${TMP}/dsl_gap_nofill.csv" --freq 1m --check "${TMP}/gap_check.jsonl" --factor-id bias --report "${TMP}/gap_cmp.json" >/dev/null || fail "synthetic --gaps 配合 eval --no-fill-gaps 比较应当通过"
python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); assert r["columns"]["bias"]["old_value_new_null_gap"] > 0, r' "${TMP}/gap_cmp.json" || fail "synthetic --gaps 比较报告应识别出空洞新空"

"${FX}" eval --library "${TMP}/lib.yaml" --factor-id bias --input "${TMP}/bars_gap.csv" --freq 1m --output "${TMP}/dsl_gap_fill.csv"
[[ "$(wc -l < "${TMP}/dsl_gap_fill.csv" | tr -d ' ')" == "$(wc -l < "${TMP}/bars_gap.csv" | tr -d ' ')" ]] || fail "默认 --fill-gaps 下的 eval 必须仅输出真实行，不得多出填充行"

# 样例由 protojson.MarshalOptions{UseProtoNames: true, Multiline: true} 序列化 storagepb.ReadTimeSeriesRowsRsp 得到（与 moox-cli data rows export 一致）。
cat > "${TMP}/rows.json" <<'EOF'
{
  "rows": [
    {
      "key": {
        "space_id": "crypto",
        "dataset_id": "dataset_kline_1m",
        "time_series": {
          "subject_id": "BTC-USDT",
          "frequency": "1m",
          "data_time": "2026-10-18T00:01:00Z",
          "series_tag": "t"
        }
      },
      "fields": [
        {
          "field_id": "close",
          "value": {
            "double_value": 101.5
          }
        },
        {
          "field_id": "volume",
          "value": {
            "int_value": "12"
          }
        }
      ]
    },
    {
      "key": {
        "space_id": "crypto",
        "dataset_id": "dataset_kline_1m",
        "time_series": {
          "subject_id": "BTC-USDT",
          "frequency": "1m",
          "data_time": "2026-10-18T00:00:00Z",
          "series_tag": "t"
        }
      },
      "fields": [
        {
          "field_id": "close",
          "value": {
            "double_value": 100
          }
        },
        {
          "field_id": "volume",
          "value": {
            "null_value": "NULL_VALUE_NULL"
          }
        }
      ]
    }
  ]
}
EOF
python3 "${CHECK}" rows-to-csv "${TMP}/rows.json" --output "${TMP}/rows.csv" 2>/dev/null
expected=$'data_time,subject_id,series_tag,close,volume\n2026-10-18T00:00:00Z,BTC-USDT,t,100.0,\n2026-10-18T00:01:00Z,BTC-USDT,t,101.5,12.0'
[[ "$(tr -d '\r' < "${TMP}/rows.csv")" == "${expected}" ]] || fail "rows-to-csv 输出不符合约定"

# 回归 1：factor-expr.sh 优先调用 MOOX_CLI factor local（不依赖 Go 工具链）
cat > "${TMP}/fake-moox-cli" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$*"
SH
chmod +x "${TMP}/fake-moox-cli"
fake_out="$(MOOX_CLI="${TMP}/fake-moox-cli" "${FX}" check --library demo.yaml)"
[[ "${fake_out}" == "factor local check --library demo.yaml" ]] || fail "MOOX_CLI 应透传给 factor local：${fake_out}"

# 回归 2：rows-to-csv 遇到 string_value / bool_value / __params 不崩溃，且默认跳过 __params
cat > "${TMP}/rows_mixed.json" <<'EOF'
{
  "rows": [
    {
      "key": {
        "time_series": {
          "subject_id": "600519.SH",
          "data_time": "2026-10-18T07:00:00+00:00",
          "series_tag": ""
        }
      },
      "fields": [
        {"field_id": "close", "value": {"double_value": 1500.5}},
        {"field_id": "instrument_name", "value": {"string_value": "贵州茅台"}},
        {"field_id": "is_st", "value": {"bool_value": false}},
        {"field_id": "close_time", "value": {"time_value": "2026-10-18T07:00:00Z"}},
        {"field_id": "__params", "value": {"json_value": "{\"w\":20}"}}
      ]
    }
  ]
}
EOF
python3 "${CHECK}" rows-to-csv "${TMP}/rows_mixed.json" --output "${TMP}/rows_mixed.csv" 2>/dev/null
mixed_expected=$'data_time,subject_id,series_tag,close,instrument_name,is_st,close_time\n2026-10-18T07:00:00Z,600519.SH,,1500.5,贵州茅台,false,2026-10-18T07:00:00Z'
[[ "$(tr -d '\r' < "${TMP}/rows_mixed.csv")" == "${mixed_expected}" ]] || fail "rows-to-csv 混合类型输出不对：$(cat "${TMP}/rows_mixed.csv")"
# 验证含 UTF-8 BOM、未引用字符串/时间元数据列（instrument_name、close_time）与布尔列（is_st）的 rows_mixed.csv 可直接喂给 factor-expr.sh eval
printf '\xef\xbb\xbf' | cat - "${TMP}/rows_mixed.csv" > "${TMP}/rows_mixed_bom.csv"
cat > "${TMP}/mixed_factor.yaml" <<'EOF'
- factor_id: mixed_bool
  name: 混合列与布尔列试算
  spec: |
    output: where(is_st > 0, 0.0, close)
EOF
"${FX}" eval --library "${TMP}/mixed_factor.yaml" --factor-id mixed_bool --input "${TMP}/rows_mixed_bom.csv" --freq 1d --observed-grid --output "${TMP}/mixed_eval.csv"
grep -Fq '2026-10-18T07:00:00Z,600519.SH,,1500.5' "${TMP}/mixed_eval.csv" || fail "factor-expr.sh eval 混合列/BOM/布尔列试算结果异常：$(cat "${TMP}/mixed_eval.csv")"
python3 "${CHECK}" rows-to-csv "${TMP}/rows_mixed.json" --columns __params close_time --output "${TMP}/rows_params.csv" 2>/dev/null
params_expected=$'data_time,subject_id,series_tag,__params,close_time\n2026-10-18T07:00:00Z,600519.SH,,"{""w"":20}",2026-10-18T07:00:00Z'
[[ "$(tr -d '\r' < "${TMP}/rows_params.csv")" == "${params_expected}" ]] || fail "rows-to-csv 显式导出 json_value/__params 失败：$(cat "${TMP}/rows_params.csv")"

# 回归 3：生产复核假阴性防护（actual 含 --start 之前预热行时，--start 处突然为空不能当暖机放行）+ --no-warmup-null + max_rel_error 含 mismatch + 编译失败 check.jsonl 清晰报错 + 45m 规范周期
python3 "${CHECK}" synthetic --subjects 1 --bars 10 --freq 45m --output "${TMP}/bars45.csv"
[[ "$(wc -l < "${TMP}/bars45.csv" | tr -d ' ')" == 11 ]] || fail "45m 规范频率应被支持"

# 回归 3b：分钟偏移规范频率（1h@15m、4h@2h）全链路支持；非法偏移与未对齐 --start 拒绝
python3 "${CHECK}" synthetic --subjects 2 --bars 30 --freq 1h@15m --output "${TMP}/bars_off.csv"
[[ "$(wc -l < "${TMP}/bars_off.csv" | tr -d ' ')" == 61 ]] || fail "1h@15m 合成数据应为 2×30 行加表头"
head -n 2 "${TMP}/bars_off.csv" | grep -q '2026-10-01T00:15:00Z' || fail "1h@15m 合成数据首行应自动对齐到 00:15"
"${FX}" eval --library "${TMP}/lib.yaml" --factor-id bias --input "${TMP}/bars_off.csv" --freq 1h@15m --output "${TMP}/off_a.csv"
"${FX}" eval --library "${REPO_ROOT}/modules/factor/factors/price_volume.yaml" --factor-id bias --input "${TMP}/bars_off.csv" --freq 1h@15m --output "${TMP}/off_b.csv"
python3 "${CHECK}" compare --expected "${TMP}/off_b.csv" --actual "${TMP}/off_a.csv" --freq 1h@15m --lookback 20 >/dev/null || fail "1h@15m 相同写法比较应当通过"
python3 "${CHECK}" synthetic --subjects 1 --bars 5 --freq 4h@2h --start 2026-10-01T06:00:00Z --output "${TMP}/bars_4h2h.csv"
head -n 2 "${TMP}/bars_4h2h.csv" | grep -q '2026-10-01T06:00:00Z' || fail "4h@2h 显式对齐起点应保留 06:00"
for bad_freq in "1h@0m" "4h@120m" "1h@60m" "1d@1h" "1H@15m"; do
  if python3 "${CHECK}" synthetic --subjects 1 --bars 2 --freq "${bad_freq}" --output "${TMP}/bad.csv" 2>/dev/null; then
    fail "非法或非规范偏移频率 ${bad_freq} 必须被拒绝"
  fi
done
if python3 "${CHECK}" synthetic --subjects 1 --bars 2 --freq 1h@15m --start 2026-10-01T07:00:00Z --output "${TMP}/bad_start.csv" 2>/dev/null; then
  fail "1h@15m 搭配未对齐起点 07:00 必须被拒绝"
fi

# 回归 3c：compare（非 --observed-grid）与 run-python（offset > 0）必须拒绝未按偏移相位对齐的 CSV
python3 "${CHECK}" synthetic --subjects 1 --bars 25 --freq 1h --output "${TMP}/bars_1h_on_hour.csv"
"${FX}" eval --library "${TMP}/lib.yaml" --factor-id bias --input "${TMP}/bars_1h_on_hour.csv" --freq 1h --output "${TMP}/on_hour_res.csv"
set +e
misaligned_cmp_out="$(python3 "${CHECK}" compare --expected "${TMP}/on_hour_res.csv" --actual "${TMP}/on_hour_res.csv" --freq 1h@15m --lookback 20 2>&1)"
misaligned_cmp_rc=$?
set -e
[[ ${misaligned_cmp_rc} -ne 0 ]] && grep -q "未按频率" <<<"${misaligned_cmp_out}" || fail "compare(1h@15m) 传入整点 00:00 CSV 必须拒绝：${misaligned_cmp_out}"

set +e
misaligned_plain_out="$(python3 "${CHECK}" compare --expected "${TMP}/off_a.csv" --actual "${TMP}/off_a.csv" --freq 1h --lookback 20 2>&1)"
misaligned_plain_rc=$?
set -e
[[ ${misaligned_plain_rc} -ne 0 ]] && grep -q "未按频率" <<<"${misaligned_plain_out}" || fail "compare(1h) 传入 00:15 偏移 CSV 必须拒绝：${misaligned_plain_out}"

python3 "${CHECK}" compare --expected "${TMP}/on_hour_res.csv" --actual "${TMP}/on_hour_res.csv" --freq 1h@15m --lookback 20 --observed-grid >/dev/null || fail "compare --observed-grid 不应拒绝非纪元对齐时间戳"

cat > "${TMP}/identity_factor.py" <<'PY'
def compute(df, params, context):
    return df[["data_time", "series_tag", "close"]].rename(columns={"close": "f_close"})
PY
if python3 -c 'import pandas' 2>/dev/null; then
  set +e
  misaligned_py_out="$(python3 "${CHECK}" run-python --factor-file "${TMP}/identity_factor.py" --freq 1h@15m --input "${TMP}/bars_1h_on_hour.csv" --output "${TMP}/py_bad.csv" 2>&1)"
  misaligned_py_rc=$?
  set -e
  [[ ${misaligned_py_rc} -ne 0 ]] && grep -q "未按频率" <<<"${misaligned_py_out}" || fail "run-python(1h@15m) 传入整点 00:00 CSV 必须拒绝：${misaligned_py_out}"

  python3 "${CHECK}" run-python --factor-file "${TMP}/identity_factor.py" --freq 1h@15m --input "${TMP}/bars_off.csv" --output "${TMP}/py_ok.csv" 2>/dev/null || fail "run-python(1h@15m) 对齐 CSV 应当通过"
  python3 "${CHECK}" run-python --factor-file "${TMP}/identity_factor.py" --freq 1d --input "${TMP}/rows_mixed.csv" --inputs close --output "${TMP}/py_stock_ok.csv" 2>/dev/null || fail "run-python(1d 无偏移) 不应拒绝股票收盘时刻 CSV"
else
  # 无 pandas 环境（如仅安装 Python 标准库的 CI）也须验证 cmd_run_python 的偏移对齐拒绝与放行逻辑
  python3 - "${CHECK}" "${TMP}/identity_factor.py" "${TMP}/bars_1h_on_hour.csv" "${TMP}/bars_off.csv" "${TMP}/rows_mixed.csv" <<'PY'
import csv, importlib.util, sys, types
from types import SimpleNamespace

check_path, factor_path, bad_csv, good_csv, stock_csv = sys.argv[1:6]
spec = importlib.util.spec_from_file_location("factor_py_check", check_path)
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

class FakeTimestamp:
    def __init__(self, dt):
        self._dt = dt
        self.nanosecond = 0
    def to_pydatetime(self):
        return self._dt
    def timestamp(self):
        return self._dt.timestamp()
    def isoformat(self):
        return self._dt.isoformat()
    def __lt__(self, other):
        return self._dt < other._dt

class FakeSeries(list):
    def fillna(self, v): return FakeSeries([v if x is None else x for x in self])
    def unique(self): return list(dict.fromkeys(self))

class FakeFrame:
    def __init__(self, rows, cols):
        self._rows, self.columns = rows, list(cols)
    def __contains__(self, col): return col in self.columns
    def __getitem__(self, col): return FakeSeries([r[col] for r in self._rows])
    def __setitem__(self, col, vals):
        if col not in self.columns: self.columns.append(col)
        seq = vals if isinstance(vals, list) else [vals] * len(self._rows)
        for r, v in zip(self._rows, seq): r[col] = v
    def groupby(self, col, sort=True):
        raise RuntimeError("REACHED_COMPUTE")

fake_pd = types.ModuleType("pandas")
fake_pd.Timestamp = lambda x: x if isinstance(x, FakeTimestamp) else FakeTimestamp(x)
fake_pd.isna = lambda x: x is None
fake_pd.to_datetime = lambda seq, utc=True: [FakeTimestamp(mod.parse_time(s)) for s in seq]
def fake_read_csv(path, **kwargs):
    with open(path, newline="", encoding="utf-8-sig") as f:
        r = csv.DictReader(f)
        return FakeFrame(list(r), r.fieldnames or [])
fake_pd.read_csv = fake_read_csv
sys.modules["pandas"] = fake_pd

try:
    mod.cmd_run_python(SimpleNamespace(factor_file=factor_path, params="{}", type="timeseries", freq="1h@15m", inputs="close", input=bad_csv, output=None))
except SystemExit as exc:
    assert "未按频率" in str(exc), f"期望偏移对齐报错，得到：{exc}"
else:
    raise AssertionError("cmd_run_python(1h@15m) 未拒绝整点 00:00 CSV")

for freq, csv_path in (("1h@15m", good_csv), ("1d", stock_csv)):
    try:
        mod.cmd_run_python(SimpleNamespace(factor_file=factor_path, params="{}", type="timeseries", freq=freq, inputs="close", input=csv_path, output=None))
    except RuntimeError as exc:
        assert str(exc) == "REACHED_COMPUTE"
    else:
        raise AssertionError(f"cmd_run_python({freq}) 对齐/无偏移 CSV 未到达计算阶段")
PY
fi

cat > "${TMP}/prod_exp.csv" <<'EOF'
data_time,subject_id,series_tag,f1
2026-10-01T00:05:00Z,S0,t,10.0
2026-10-01T00:06:00Z,S0,t,11.0
EOF
cat > "${TMP}/prod_act_null.csv" <<'EOF'
data_time,subject_id,series_tag,f1
2026-10-01T00:00:00Z,S0,t,5.0
2026-10-01T00:01:00Z,S0,t,6.0
2026-10-01T00:02:00Z,S0,t,7.0
2026-10-01T00:03:00Z,S0,t,8.0
2026-10-01T00:04:00Z,S0,t,9.0
2026-10-01T00:05:00Z,S0,t,
2026-10-01T00:06:00Z,S0,t,11.0
EOF
if python3 "${CHECK}" compare --expected "${TMP}/prod_exp.csv" --actual "${TMP}/prod_act_null.csv" --freq 1m --lookback 5 --start 2026-10-01T00:05:00Z >/dev/null; then
  fail "actual 已有预热数据时，--start 处的新空不得被当暖机放行"
fi
if python3 "${CHECK}" compare --expected "${TMP}/prod_exp.csv" --actual "${TMP}/prod_exp.csv" --freq 1m --lookback 5 --no-warmup-null --report "${TMP}/ok_rep.json" >/dev/null; then
  :
else
  fail "完全一致时 --no-warmup-null 应通过"
fi
cat > "${TMP}/prod_act_bad.csv" <<'EOF'
data_time,subject_id,series_tag,f1
2026-10-01T00:05:00Z,S0,t,15.0
2026-10-01T00:06:00Z,S0,t,11.0
EOF
python3 "${CHECK}" compare --expected "${TMP}/prod_exp.csv" --actual "${TMP}/prod_act_bad.csv" --freq 1m --lookback 2 --report "${TMP}/bad_rep.json" >/dev/null && fail "超差必须失败" || true
python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); assert r["columns"]["f1"]["max_rel_error"] >= 0.49, r' "${TMP}/bad_rep.json" || fail "max_rel_error 应包含 mismatch 点"

printf '{"factor_id":"broken","ok":false,"error":{"message":"syntax boom"}}\n' > "${TMP}/bad_check.jsonl"
set +e
bad_check_out="$(python3 "${CHECK}" compare --expected "${TMP}/prod_exp.csv" --actual "${TMP}/prod_exp.csv" --freq 1m --check "${TMP}/bad_check.jsonl" --factor-id broken 2>&1)"
rc=$?
set -e
[[ ${rc} -ne 0 ]] && grep -q "编译失败" <<<"${bad_check_out}" || fail "编译失败的 check.jsonl 应清晰报错而非 KeyError：${bad_check_out}"

# 回归 4：股票市场 --observed-grid 下周末跳变不得误触空洞新空豁免（新 DSL 跨周末全输出 NaN 必须判失败）
python3 - "${TMP}/stock_old.csv" "${TMP}/stock_new_broken.csv" <<'PY'
import datetime as dt, sys
start = dt.datetime(2026, 10, 5, tzinfo=dt.timezone.utc) # 周一
days = []
cur = start
while len(days) < 15:
    if cur.weekday() < 5:
        days.append(cur)
    cur += dt.timedelta(days=1)
with open(sys.argv[1], "w", encoding="utf-8") as f_old, open(sys.argv[2], "w", encoding="utf-8") as f_new:
    f_old.write("data_time,subject_id,series_tag,ma10\n")
    f_new.write("data_time,subject_id,series_tag,ma10\n")
    for idx, d in enumerate(days):
        ts = d.strftime("%Y-%m-%dT00:00:00Z")
        if idx < 9:
            f_old.write(f"{ts},600519.XSHG,,\n")
            f_new.write(f"{ts},600519.XSHG,,\n")
        elif idx == 9:
            f_old.write(f"{ts},600519.XSHG,,100.0\n")
            f_new.write(f"{ts},600519.XSHG,,100.0\n")
        else:
            f_old.write(f"{ts},600519.XSHG,,{100.0 + idx}\n")
            f_new.write(f"{ts},600519.XSHG,,\n")
PY
if python3 "${CHECK}" compare --expected "${TMP}/stock_old.csv" --actual "${TMP}/stock_new_broken.csv" \
    --freq 1d --lookback 10 --observed-grid >/dev/null; then
  fail "股票 --observed-grid 下新 DSL 跨周末输出 NaN 不得被误判为空洞新空放行"
fi

# 验证独立解压到 ~/.claude/skills/moox 后，factor-expr.sh 不会越出 Skill 目录执行上层 ~/bin/moox-cli
mkdir -p "${TMP}/home/bin" "${TMP}/home/.claude/skills/moox/scripts"
cat > "${TMP}/home/bin/moox-cli" <<'EOF'
#!/usr/bin/env bash
exit 99
EOF
chmod +x "${TMP}/home/bin/moox-cli"
cp "${REPO_ROOT}/skills/moox/find_bin.sh" "${TMP}/home/.claude/skills/moox/find_bin.sh"
cp "${REPO_ROOT}/skills/moox/scripts/factor-expr.sh" "${TMP}/home/.claude/skills/moox/scripts/factor-expr.sh"
printf '99.99.99-nonexistent\n' > "${TMP}/home/.claude/skills/moox/VERSION"
set +e
HOME="${TMP}/home" MOOX_CLI_NO_DOWNLOAD=1 PATH="/usr/bin:/bin" bash "${TMP}/home/.claude/skills/moox/scripts/factor-expr.sh" functions >/dev/null 2>&1
isolated_rc=$?
set -e
[[ ${isolated_rc} -eq 1 ]] || fail "独立解压的 factor-expr.sh 应干净退出 1（实际退出码 ${isolated_rc}，不得越界触发 ~/bin/moox-cli 的 99）"

echo "factor convert contract passed"
