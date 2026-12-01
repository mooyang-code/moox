#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "${ROOT}"

fail() {
  printf 'storage boundary contract failed: %s\n' "$*" >&2
  exit 1
}

assert_no_match() {
  local pattern="$1"
  shift
  if rg -n --hidden --glob '!docs/superpowers/**' --glob '!**/*_test.go' --glob '!**/*pb.go' --glob '!**/*trpc.go' --glob '!web/node_modules/**' --glob '!node_modules/**' "${pattern}" "$@"; then
    fail "forbidden active-tree match: ${pattern}"
  fi
}

[[ -f docs/模块/存储.md ]] || fail 'docs/模块/存储.md is missing'
grep -Fq '(模块/存储.md)' docs/总体设计.md || fail 'overall design does not link the storage module design'

# View 进程只对外提供 DataView，不暴露 ViewIndex RPC 服务与监听。
assert_no_match 'service ViewIndex|trpc\.moox\.storage\.ViewIndex' modules/storage packages/gatewayclient/directorypb packages/servicecatalog

# Standalone Admin/Storage CLIs and Storage's long-lived maintenance loops intentionally
# create root contexts at process/lifecycle boundaries. Keep the boundary
# check focused on request-serving code rather than those explicit roots.
assert_no_match 'context\.Background\(\)' modules/storage packages/gatewayclient/directorypb modules/admin modules/hostgateway \
  --glob '*.go' --glob '!**/*_test.go' --glob '!**/*pb.go' --glob '!**/*trpc.go' \
  --glob '!modules/storage/cmd/**' \
  --glob '!modules/admin/cmd/cli/**' \
  --glob '!modules/storage/internal/service/view/maintenance.go' \
  --glob '!modules/storage/internal/service/datanode/pebble/store.go' \
  --glob '!modules/storage/internal/service/viewindex/duckdb/index_manager.go' \
  --glob '!modules/storage/internal/service/viewindex/duckdb/resource_usage.go'

while IFS= read -r match; do
  file="${match%%:*}"
  [[ "${file}" == modules/storage/internal/service/datanode/* ]] || fail "Pebble import outside DataNode: ${match}"
done < <(rg -n 'cockroachdb/pebble' modules/storage --glob '*.go' --glob '!**/*_test.go' || true)

while IFS= read -r match; do
  file="${match%%:*}"
  [[ "${file}" == modules/storage/internal/service/viewindex/* ]] || fail "DuckDB/Bleve import outside ViewIndex: ${match}"
done < <(rg -n 'go-duckdb|blevesearch/bleve' modules/storage --glob '*.go' --glob '!**/*_test.go' || true)

# ViewIndex 写入契约：批次带修订号与列契约哈希，按这两项拒绝过期的写入。
write_batch=$(awk '/^type ViewIndexWriteBatch struct \{/{inside=1; next} inside && /^\}/{exit} inside' modules/storage/internal/service/viewindex/model.go)
[[ -n "${write_batch}" ]] || fail 'ViewIndexWriteBatch is not present'
for field in 'ViewRevision +uint64' 'ViewSchemaHash +string'; do
  grep -Eq "^[[:space:]]+${field}$" <<<"${write_batch}" || fail "ViewIndexWriteBatch field is missing: ${field}"
done
rg -n 'routeCallers|route\.Callers' packages/servicecatalog modules/hostgateway/internal >/dev/null || fail 'Gateway caller ACL is not present'

echo 'storage boundary contract passed'
