#!/usr/bin/env bash
# 因子表达式离线工具的统一入口（用法见 references/factor-dsl.md）：
#   factor-expr.sh functions [--json | --markdown]
#   factor-expr.sh check --library lib.yaml [--factor-id ID]
#   factor-expr.sh eval --library lib.yaml --factor-id ID --input bars_or_dir --freq 1h [--observed-grid] [--fill-gaps|--no-fill-gaps] --output dsl.csv
#   factor-expr.sh inspect --input bars_or_dir [--columns col1,col2] [--from T] [--to T] [--format markdown|json|csv]
#   factor-expr.sh report --library lib.yaml [--factor-id ID] --input bars_or_dir --freq 1d [--observed-grid] [--horizons 1,5,20] [--adj-col adj_factor] [--group-col sw_l1]
#   factor-expr.sh stress --library lib.yaml [--factor-id ID] --input bars_or_dir --freq 1d [--observed-grid] [--horizon 1] [--idea-id IDEA] [--adj-col adj_factor] [--group-col sw_l1]
#
# 优先调用内嵌离线引擎的 moox-cli factor local（零 Go 工具链、零源码依赖，独立 Skill 包与产物包环境开箱即用）：
#   1. 环境变量 MOOX_CLI 指定的二进制；
#   2. find_bin.sh --print 解析到的版本匹配 moox-cli；
#   3. 仅当脚本位于真实的 MooX 源码仓库或 moox-bundle 产物包内时，才检查该根目录下的 bin/moox-cli（严禁在独立解压的 Skill 目录下越界执行上层 ~/bin/moox-cli）；
#   4. 仅在源码仓库且未找到支持 factor local 的 moox-cli 时回退 go build ./packages/factorexpr/cmd/factorexpr。
set -euo pipefail

SCRIPT_DIR="$(CDPATH="" cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"

if [[ -n "${MOOX_CLI:-}" ]]; then
  [[ -x "${MOOX_CLI}" ]] || { echo "MOOX_CLI 指向的文件不可执行：${MOOX_CLI}" >&2; exit 1; }
  exec "${MOOX_CLI}" factor local "$@"
fi

CANDIDATE_ROOT="$(CDPATH="" cd -P -- "${SCRIPT_DIR}/../../.." 2>/dev/null && pwd -P || true)"
REPO_ROOT=""
if [[ -n "${CANDIDATE_ROOT}" ]] && {
  { [[ -f "${CANDIDATE_ROOT}/go.mod" ]] && [[ -d "${CANDIDATE_ROOT}/modules/cli" ]]; } ||
  [[ -f "${CANDIDATE_ROOT}/moox-bundle.json" ]]
}; then
  REPO_ROOT="${CANDIDATE_ROOT}"
fi

supports_factor_local() {
  local help_out
  help_out="$("$1" factor local stress --help 2>/dev/null || true)"
  [[ "${help_out}" == *"--idea-id"* ]]
}

if [[ -f "${SCRIPT_DIR}/../find_bin.sh" ]]; then
  resolved_cli="$(MOOX_CLI_NO_DOWNLOAD=1 bash "${SCRIPT_DIR}/../find_bin.sh" --print 2>/dev/null || true)"
  if [[ -n "${resolved_cli}" && -x "${resolved_cli}" ]] && supports_factor_local "${resolved_cli}"; then
    exec "${resolved_cli}" factor local "$@"
  fi
  if [[ -n "${REPO_ROOT}" && -x "${REPO_ROOT}/bin/moox-cli" ]] && supports_factor_local "${REPO_ROOT}/bin/moox-cli"; then
    exec "${REPO_ROOT}/bin/moox-cli" factor local "$@"
  fi
else
  if { { [[ -f "./go.mod" ]] && [[ -d "./modules/cli" ]]; } || [[ -f "./moox-bundle.json" ]]; } && [[ -x "./bin/moox-cli" ]] && supports_factor_local "./bin/moox-cli"; then
    exec "./bin/moox-cli" factor local "$@"
  fi
  if [[ -n "${REPO_ROOT}" && -x "${REPO_ROOT}/bin/moox-cli" ]] && supports_factor_local "${REPO_ROOT}/bin/moox-cli"; then
    exec "${REPO_ROOT}/bin/moox-cli" factor local "$@"
  fi
  if command -v moox-cli >/dev/null 2>&1 && supports_factor_local moox-cli; then
    exec moox-cli factor local "$@"
  fi
fi

if [[ -z "${REPO_ROOT}" || ! -f "${REPO_ROOT}/packages/factorexpr/cmd/factorexpr/main.go" ]]; then
  echo "找不到支持 factor local 的 moox-cli（可先 source ${SCRIPT_DIR}/../find_bin.sh 或设置 MOOX_CLI）" >&2
  exit 1
fi
command -v go >/dev/null || { echo "需要支持 factor local 的 moox-cli 或 Go 工具链（版本见仓库 .go-version）" >&2; exit 1; }

BIN_DIR="${XDG_CACHE_HOME:-${HOME:-${TMPDIR:-/tmp}}/.cache}/moox"
mkdir -p "${BIN_DIR}"
BIN="${BIN_DIR}/factorexpr"
# 源码仓回退构建：有构建缓存时不到一秒，先编译到临时路径再原子替换避免并发调用 ETXTBSY。
(cd "${REPO_ROOT}" && go build -o "${BIN}.tmp.$$" ./packages/factorexpr/cmd/factorexpr)
mv -f "${BIN}.tmp.$$" "${BIN}"
exec "${BIN}" "$@"
