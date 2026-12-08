#!/usr/bin/env bash
# import_verify.py 的契约测试：用假的 moox-cli 验证行数一致与不一致两种结果。
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/pack/5m"
printf 'data_time,close\n2026-10-01T00:00:00Z,1\n2026-10-01T00:05:00Z,2\n2026-10-01T00:10:00Z,3\n' > "$tmp/pack/5m/AAA-USDT.csv"
cat > "$tmp/pack/manifest.json" <<JSON
{"space_id":"crypto","dataset_id":"d","frequency":"5m","series_tag":"t","files":[{"subject_id":"AAA-USDT","file":"5m/AAA-USDT.csv","rows":3,"first_utc":"2026-10-01T00:00:00Z","last_utc":"2026-10-01T00:10:00Z","sha256":"x"}]}
JSON
cat > "$tmp/preflight.json" <<JSON
{"status":"imported","files":[{"file":"$tmp/pack/5m/AAA-USDT.csv","tail_from":"2026-10-01T00:05:00Z","tail_rows":2}]}
JSON
# 假 moox-cli：按环境变量 FAKE_ROWS 返回对应行数。
cat > "$tmp/moox-cli" <<'SH'
#!/usr/bin/env bash
echo "已导出 ${FAKE_ROWS} 行"
python3 -c "import json,os; print(json.dumps({'rows':[{}]*int(os.environ['FAKE_ROWS'])}))"
SH
chmod +x "$tmp/moox-cli"
FAKE_ROWS=2 python3 -I "$here/import_verify.py" --pack "$tmp/pack" --preflight "$tmp/preflight.json" --moox-cli "$tmp/moox-cli" >/dev/null
if FAKE_ROWS=1 python3 -I "$here/import_verify.py" --pack "$tmp/pack" --preflight "$tmp/preflight.json" --moox-cli "$tmp/moox-cli" >"$tmp/out.txt"; then
  echo "行数不一致时应返回非零" >&2; exit 1
fi
grep -q "行数不一致 AAA-USDT：CSV 2，Storage 1" "$tmp/out.txt"
# 导出被 --page-size 截断时不能当作完整结果：报读取失败。
cat > "$tmp/moox-cli-truncated" <<'SH'
#!/usr/bin/env bash
echo "已导出 2 行，达到 --page-size 上限，区间内还有更多数据"
python3 -c "import json; print(json.dumps({'rows':[{}]*2}))"
SH
chmod +x "$tmp/moox-cli-truncated"
if python3 -I "$here/import_verify.py" --pack "$tmp/pack" --preflight "$tmp/preflight.json" --moox-cli "$tmp/moox-cli-truncated" >"$tmp/out2.txt"; then
  echo "导出被截断时应返回非零" >&2; exit 1
fi
grep -q "读取失败 AAA-USDT" "$tmp/out2.txt"

# 回归：tail_rows == 0（早于保留期）跳过查询通过；支持 .csv.gz、UTF-8 BOM、RFC3339Nano/+00:00、默认空串 series_tag 透传 --series-tag ""、拦截 dry_run、自定义 --column
mkdir -p "$tmp/pack2/1d"
python3 -I - "$tmp/pack2/1d/FUND.csv.gz" <<'PY'
import gzip, sys
with gzip.open(sys.argv[1], "wt", encoding="utf-8") as f:
    f.write("\ufeffdata_time,funding_rate\n2026-10-01T00:00:00.123456+00:00,0.0001\n2026-10-02T00:00:00Z,0.0002\n")
PY
printf '\xef\xbb\xbfdata_time,funding_rate\n2020-01-01T00:00:00Z,0.0001\n' > "$tmp/pack2/1d/OLD.csv"
cat > "$tmp/pack2/manifest.json" <<JSON
{"space_id":"crypto","dataset_id":"funding","frequency":"1d","series_tag":"","files":[
  {"subject_id":"FUND","file":"1d/FUND.csv.gz","rows":2,"first_utc":"2026-10-01T00:00:00.123456+00:00","last_utc":"2026-10-02T00:00:00Z","sha256":"x"},
  {"subject_id":"OLD","file":"1d/OLD.csv","rows":1,"first_utc":"2020-01-01T00:00:00Z","last_utc":"2020-01-01T00:00:00Z","sha256":"y"}
]}
JSON
cat > "$tmp/preflight2.json" <<JSON
{"status":"imported","files":[
  {"file":"$tmp/pack2/1d/FUND.csv.gz","tail_from":"2026-10-01T00:00:00Z","tail_rows":2},
  {"file":"$tmp/pack2/1d/OLD.csv","tail_from":"2026-01-01T00:00:00Z","tail_rows":0}
]}
JSON
cat > "$tmp/moox-cli-check-args" <<'SH'
#!/usr/bin/env bash
has_empty_tag=0
prev=""
for arg in "$@"; do
  [[ "$arg" == "OLD" ]] && { echo "tail_rows==0 不应发 Storage 查询" >&2; exit 1; }
  if [[ "$prev" == "--series-tag" && "$arg" == "" ]]; then
    has_empty_tag=1
  fi
  prev="$arg"
done
[[ "$has_empty_tag" -eq 1 ]] || { echo "series_tag=\"\" 时必须显式传递 --series-tag \"\"" >&2; exit 1; }
echo "$*" | grep -q -- "--columns funding_rate" || { echo "未传递 --column funding_rate" >&2; exit 1; }
echo '{"rows":[{},{}]}'
SH
chmod +x "$tmp/moox-cli-check-args"
python3 -I "$here/import_verify.py" --pack "$tmp/pack2" --preflight "$tmp/preflight2.json" --moox-cli "$tmp/moox-cli-check-args" --column funding_rate >/dev/null
# 不显式传 --moox-cli 时自动复用环境变量 $MOOX_CLI
MOOX_CLI="$tmp/moox-cli-check-args" python3 -I "$here/import_verify.py" --pack "$tmp/pack2" --preflight "$tmp/preflight2.json" --column funding_rate >/dev/null

# dry_run 或 failed 汇总 JSON 必须以退出码 2 拒绝，不得静默放行
cat > "$tmp/dryrun.json" <<JSON
{"status":"dry_run","files":[{"file":"$tmp/pack/5m/AAA-USDT.csv","tail_from":"2026-10-01T00:05:00Z","tail_rows":2}]}
JSON
set +e
python3 -I "$here/import_verify.py" --pack "$tmp/pack" --preflight "$tmp/dryrun.json" --moox-cli "$tmp/moox-cli" >/dev/null 2>&1
dry_rc=$?
set -e
[[ "$dry_rc" -eq 2 ]] || { echo "dry_run 应返回退出码 2，实际 $dry_rc" >&2; exit 1; }

# 回归：跨平台反斜杠路径（Windows 生成的 manifest.json / storage-import.json）、UTF-8 BOM JSON 与 MSYS /c/... 路径转换
printf '\xef\xbb\xbf{"space_id":"crypto","dataset_id":"d","frequency":"5m","series_tag":"t","files":[{"subject_id":"AAA-USDT","file":"5m\\\\AAA-USDT.csv","rows":3,"first_utc":"2026-10-01T00:00:00Z","last_utc":"2026-10-01T00:10:00Z","sha256":"x"}]}\n' > "$tmp/pack/manifest.json"
printf '\xef\xbb\xbf{"status":"imported","files":[{"file":"C:\\\\work\\\\pack\\\\5m\\\\AAA-USDT.csv","tail_from":"2026-10-01T00:05:00Z","tail_rows":2}]}\n' > "$tmp/win-preflight.json"
FAKE_ROWS=2 python3 -I "$here/import_verify.py" --pack "$tmp/pack" --preflight "$tmp/win-preflight.json" --moox-cli "$tmp/moox-cli" >/dev/null
PYTHONPATH="$here" python3 -c '
import import_verify as iv
assert iv.convert_msys_drive_path("/c/Users/op/.cache/moox-cli.exe") == "C:\\Users\\op\\.cache\\moox-cli.exe"
assert iv.convert_msys_drive_path("/cygdrive/d/moox/bin/moox-cli.exe") == "D:\\moox\\bin\\moox-cli.exe"
'

echo "ok"
