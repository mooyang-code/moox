#!/usr/bin/env bash
# check-calendar-release-list.sh 的契约测试：
# 覆盖合规清单放行、空输入拦截、新增未归类入口拦截、过期入口拦截、--docs-only 模式，
# 以及两份文档逐个删掉 9 个必需入口（含 moox-collector / moox-cli 前缀防误匹配）时的拦截。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SCRIPT="${ROOT}/scripts/check/check-calendar-release-list.sh"
MODULE='github.com/mooyang-code/moox'

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

TMPDIR_TEST="$(mktemp -d)"
trap 'rm -rf "${TMPDIR_TEST}"' EXIT

valid_entries() {
  printf '%s\n' \
    "${MODULE}/modules/archive/cmd/mgr" \
    "${MODULE}/modules/cli/cmd/moox-cli" \
    "${MODULE}/modules/collector/cmd/cli" \
    "${MODULE}/modules/collector/cmd/scf/market_data" \
    "${MODULE}/modules/collector/cmd/server" \
    "${MODULE}/modules/collector/cmd/stream" \
    "${MODULE}/modules/factor/cmd/engine" \
    "${MODULE}/modules/factor/cmd/mgr" \
    "${MODULE}/modules/monitor/cmd/server" \
    "${MODULE}/modules/storage/cmd/cli" \
    "${MODULE}/modules/storage/cmd/server" \
    "${MODULE}/modules/strategy/cmd/server" \
    "${MODULE}/modules/trade/cmd/server" \
    "${MODULE}/modules/trade/cmd/testnet-smoke"
}

REQUIRED_NAMES=(
  moox-collector
  moox-collector-stream
  moox-collector-plan
  moox-factor-engine
  moox-factor-mgr
  moox-strategy
  moox-trade
  moox-monitor
  moox-cli
)

# 1. 合规入口清单 + 真实文档应放行；--docs-only 模式同样放行。
valid_entries | bash "${SCRIPT}" --check-entries || fail "合规入口清单不应失败"
bash "${SCRIPT}" --docs-only || fail "--docs-only 检查真实文档不应失败"

# 2. 空输入应给出明确错误而不是 bash 空数组崩溃。
out=""
if out="$(bash "${SCRIPT}" --check-entries </dev/null 2>&1)"; then
  fail "空入口输入必须失败"
fi
grep -Fq '未扫描到任何依赖' <<<"${out}" || fail "空输入报错不符合预期：${out}"

# 3. 新增未归类程序入口必须拦截。
if out="$({ valid_entries; printf '%s\n' "${MODULE}/modules/demo/cmd/server"; } | bash "${SCRIPT}" --check-entries 2>&1)"; then
  fail "应拦截未归类入口 modules/demo/cmd/server"
fi
grep -Fq 'modules/demo/cmd/server' <<<"${out}" || fail "报错未指出未归类入口：${out}"

# 4. 已不再依赖日历的过期入口必须拦截。
if out="$(valid_entries | grep -Fv 'modules/archive/cmd/mgr' | bash "${SCRIPT}" --check-entries 2>&1)"; then
  fail "应拦截已失效条目 modules/archive/cmd/mgr"
fi
grep -Fq 'modules/archive/cmd/mgr' <<<"${out}" || fail "报错未指出失效条目：${out}"

# 5. 两份文档逐个删掉 9 个必需入口中的任意一个（含 moox-collector / moox-cli）都必须被拦截。
for name in "${REQUIRED_NAMES[@]}"; do
  sed "s/\`${name}\`//g" "${ROOT}/docs/实现状态.md" > "${TMPDIR_TEST}/status_${name}.md"
  if out="$(bash "${SCRIPT}" --docs-only --status-doc "${TMPDIR_TEST}/status_${name}.md" 2>&1)"; then
    fail "应拦截 docs/实现状态.md 漏写 ${name}"
  fi
  grep -Fq "${name}" <<<"${out}" || fail "报错未指出 docs/实现状态.md 漏写 ${name}：${out}"

  sed "s/\`${name}\`//g" "${ROOT}/skills/moox/references/fresh-deploy.md" > "${TMPDIR_TEST}/deploy_${name}.md"
  if out="$(bash "${SCRIPT}" --docs-only --deploy-doc "${TMPDIR_TEST}/deploy_${name}.md" 2>&1)"; then
    fail "应拦截 fresh-deploy.md 漏写 ${name}"
  fi
  grep -Fq "${name}" <<<"${out}" || fail "报错未指出 fresh-deploy.md 漏写 ${name}：${out}"
done

# 6. fresh-deploy.md 若在“### 交易日历的年度更新”后新增同级 ### 小节，不应吸收新小节内容。
{
  sed 's/`moox-trade`//g' "${ROOT}/skills/moox/references/fresh-deploy.md"
  printf '\n### 后续无关小节\n`moox-trade`\n'
} > "${TMPDIR_TEST}/deploy_next_section.md"
if out="$(bash "${SCRIPT}" --docs-only --deploy-doc "${TMPDIR_TEST}/deploy_next_section.md" 2>&1)"; then
  fail "不应把后续 ### 小节里的 moox-trade 当作日历更新清单命中"
fi

echo "check-calendar-release-list 契约测试通过"
