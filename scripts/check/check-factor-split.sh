#!/usr/bin/env bash
# moox-factor-mgr and moox-factor-engine share modules/factor; this check keeps
# the engine free of the manager's SQLite catalog and the manager free of the
# event-driven compute runtime.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PREFIX="github.com/mooyang-code/moox/modules/factor/internal/"
SQLITE_DEP_PATTERN='^(github\.com/mooyang-code/moox/packages/sqlitedb|github\.com/glebarez/go-sqlite|github\.com/glebarez/sqlite|modernc\.org/sqlite)(/|$)'

violations=()

check_sqlite_deps() {
  local deps="$1"
  local matched dep
  matched="$(grep -E "${SQLITE_DEP_PATTERN}" <<<"${deps}" || true)"
  if [[ -n "${matched}" ]]; then
    while IFS= read -r dep; do
      [[ -n "${dep}" ]] || continue
      violations+=("cmd/engine must not link SQLite (${dep})")
    done <<<"${matched}"
  fi
}

if [[ "${1:-}" == "--check-sqlite-deps" ]]; then
  check_sqlite_deps "$(cat)"
  if ((${#violations[@]} > 0)); then
    printf 'factor split boundary violation: %s\n' "${violations[@]}" >&2
    exit 1
  fi
  exit 0
fi

cd "${ROOT}/modules/factor"

engine_deps="$(go list -deps ./cmd/engine)"
mgr_deps="$(go list -deps ./cmd/mgr)"

check() {
  local binary="$1"
  local deps="$2"
  shift 2
  local forbidden
  for forbidden in "$@"; do
    if grep -qx "${PREFIX}${forbidden}" <<<"${deps}"; then
      violations+=("cmd/${binary} must not depend on internal/${forbidden}")
    fi
  done
}

check engine "${engine_deps}" store catalog rpc enginehub recalc
check mgr "${mgr_deps}" engine trigger/eventconsumer recalcexec
check_sqlite_deps "${engine_deps}"

if ((${#violations[@]} > 0)); then
  printf 'factor split boundary violation: %s\n' "${violations[@]}" >&2
  exit 1
fi
echo "factor split boundaries ok"
