#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "${ROOT}"

fail() {
  printf 'Storage 边界检查失败：%s\n' "$*" >&2
  exit 1
}

assert_no_match() {
  local pattern="$1"
  shift
  if rg -n --hidden --glob '!docs/superpowers/**' --glob '!**/*_test.go' --glob '!**/*pb.go' --glob '!**/*trpc.go' --glob '!web/node_modules/**' --glob '!node_modules/**' "${pattern}" "$@"; then
    fail "出现了不允许的写法：${pattern}"
  fi
}

# 处理请求的代码沿用请求的上下文；只有 Admin/Storage 的命令行工具与 Storage 常驻维护循环在进程或生命周期的起点自建根上下文。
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
  [[ "${file}" == modules/storage/internal/service/datanode/* ]] || fail "datanode 以外引入了 Pebble：${match}"
done < <(rg -n 'cockroachdb/pebble' modules/storage --glob '*.go' --glob '!**/*_test.go' || true)

while IFS= read -r match; do
  file="${match%%:*}"
  [[ "${file}" == modules/storage/internal/service/viewindex/* ]] || fail "viewindex 以外引入了 DuckDB/Bleve：${match}"
done < <(rg -n 'duckdb-go|blevesearch/bleve' modules/storage --glob '*.go' --glob '!**/*_test.go' || true)

echo 'storage boundary contract passed'
