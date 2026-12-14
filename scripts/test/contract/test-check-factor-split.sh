#!/usr/bin/env bash
# check-factor-split.sh 的 SQLite 依赖拦截契约测试：
# 合规依赖清单通过；四类 SQLite 依赖及其子包（含真实使用的 modernc.org/sqlite/lib）均被拦截。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SCRIPT="${ROOT}/scripts/check/check-factor-split.sh"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

# 合规依赖列表应放行（含名称前缀相近但非 SQLite 的伪包名）。
printf '%s\n' \
  'fmt' \
  'github.com/mooyang-code/moox/packages/frequency' \
  'github.com/mooyang-code/moox/packages/sqlitedb_other' \
  'modernc.org/sqlite_unrelated' \
  | "${SCRIPT}" --check-sqlite-deps || fail "合规依赖列表不应被拦截"

forbidden_deps=(
  'github.com/mooyang-code/moox/packages/sqlitedb'
  'github.com/mooyang-code/moox/packages/sqlitedb/subpkg'
  'github.com/glebarez/go-sqlite'
  'github.com/glebarez/go-sqlite/compat'
  'github.com/glebarez/sqlite'
  'github.com/glebarez/sqlite/sub'
  'modernc.org/sqlite'
  'modernc.org/sqlite/lib'
)

for dep in "${forbidden_deps[@]}"; do
  out=""
  if out="$(printf 'fmt\n%s\n' "${dep}" | "${SCRIPT}" --check-sqlite-deps 2>&1)"; then
    fail "应拦截 SQLite 依赖：${dep}"
  fi
  grep -Fq "${dep}" <<<"${out}" || fail "报错未指出被拦截依赖 ${dep}：${out}"
done

echo "check-factor-split 契约测试通过"
