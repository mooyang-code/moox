#!/usr/bin/env bash
# 接口层与命令行返回给人看的报错必须是中文（管理台原样显示后端的报错）。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"

dirs=(modules/cli/internal/command)
while IFS= read -r dir; do dirs+=("${dir}"); done < <(find modules -type d -name rpc -path '*/internal/*' | sort)
go run ./tools/errorlang "${dirs[@]}"
