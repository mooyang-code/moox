#!/usr/bin/env bash
# 契约检查：所有直接或间接引入 packages/marketcalendar 的 modules/*/cmd main 程序入口，
# 必须显式归入“需随年度日历重发”“豁免（写明理由）”或“非线上服务排除”三类之一，
# 且全部需重发的二进制/代码包名必须同步出现在 docs/实现状态.md 与 skills/moox/references/fresh-deploy.md 的日历更新清单中。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"

MODULE='github.com/mooyang-code/moox'
CALENDAR_PKG="${MODULE}/packages/marketcalendar"

# 需随年度交易日历更新重新构建并发布的程序入口（import_path:文档清单名称）。
REQUIRED_RELEASE=(
    "${MODULE}/modules/collector/cmd/server:moox-collector"
    "${MODULE}/modules/collector/cmd/stream:moox-collector-stream"
    "${MODULE}/modules/collector/cmd/scf/market_data:moox-collector-plan"
    "${MODULE}/modules/factor/cmd/engine:moox-factor-engine"
    "${MODULE}/modules/factor/cmd/mgr:moox-factor-mgr"
    "${MODULE}/modules/strategy/cmd/server:moox-strategy"
    "${MODULE}/modules/trade/cmd/server:moox-trade"
    "${MODULE}/modules/monitor/cmd/server:moox-monitor"
    "${MODULE}/modules/cli/cmd/moox-cli:moox-cli"
)

# 豁免名单（间接依赖 packages/marketcalendar，但不读取交易日期，无需随年度日历重发）：
#   storage/cmd/server、storage/cmd/cli：仅经 packages/storagepolicy -> barclock 判断空间是否交易时段市场；
#   archive/cmd/mgr：仅经 barclock 读取市场日终收盘时刻与对齐方式；
#   collector/cmd/cli：仅经 internal/markets 读取 DefaultIngest 写初始化种子库。
EXEMPT=(
    "${MODULE}/modules/storage/cmd/server"
    "${MODULE}/modules/storage/cmd/cli"
    "${MODULE}/modules/archive/cmd/mgr"
    "${MODULE}/modules/collector/cmd/cli"
)

# 非线上部署服务（排除）：
#   trade/cmd/testnet-smoke：人工执行的测试网冒烟脚本，不部署至生产主机。
NON_PROD_EXCLUDED=(
    "${MODULE}/modules/trade/cmd/testnet-smoke"
)

STATUS_DOC="${ROOT}/docs/实现状态.md"
DEPLOY_DOC="${ROOT}/skills/moox/references/fresh-deploy.md"
CHECK_ENTRIES_STDIN=0
DOCS_ONLY=0

while (($# > 0)); do
    case "$1" in
        --check-entries)
            CHECK_ENTRIES_STDIN=1
            shift
            ;;
        --docs-only)
            DOCS_ONLY=1
            shift
            ;;
        --status-doc)
            STATUS_DOC="$2"
            shift 2
            ;;
        --deploy-doc)
            DEPLOY_DOC="$2"
            shift 2
            ;;
        *)
            printf '未知参数：%s\n' "$1" >&2
            exit 2
            ;;
    esac
done

list_actual_entries() {
    if ((CHECK_ENTRIES_STDIN == 1)); then
        sed '/^[[:space:]]*$/d'
        return
    fi
    local patterns=()
    local dir
    for dir in modules/*/cmd; do
        patterns+=("./${dir}/...")
    done
    local raw_list
    if ! raw_list="$(GOTOOLCHAIN=local go list -f '{{if eq .Name "main"}}{{.ImportPath}} {{join .Deps " "}}{{end}}' "${patterns[@]}")"; then
        return 1
    fi
    while read -r pkg deps; do
        [[ -z "${pkg}" ]] && continue
        case " ${deps} " in *" ${CALENDAR_PKG} "*) printf '%s\n' "${pkg}" ;; esac
    done <<<"${raw_list}"
}

contains_line() {
    local needle="$1"
    shift
    local item
    for item in "$@"; do
        [[ "${item}" == "${needle}" ]] && return 0
    done
    return 1
}

required_pkgs=()
required_names=()
for pair in "${REQUIRED_RELEASE[@]}"; do
    required_pkgs+=("${pair%%:*}")
    required_names+=("${pair#*:}")
done

failed=0

if ((DOCS_ONLY == 0)); then
    all_classified=("${required_pkgs[@]}" "${EXEMPT[@]}" "${NON_PROD_EXCLUDED[@]}")

    raw_entries="$(list_actual_entries)"
    if [[ -z "${raw_entries}" ]]; then
        printf '未扫描到任何依赖 %s 的程序入口（输入为空或 go list 异常）\n' "${CALENDAR_PKG}" >&2
        exit 1
    fi

    sorted_entries="$(printf '%s\n' "${raw_entries}" | sort -u)"
    actual=()
    while IFS= read -r line; do
        [[ -z "${line}" ]] && continue
        actual+=("${line}")
    done <<<"${sorted_entries}"

    unclassified=()
    for pkg in ${actual[@]+"${actual[@]}"}; do
        if ! contains_line "${pkg}" "${all_classified[@]}"; then
            unclassified+=("${pkg}")
        fi
    done

    stale=()
    for pkg in "${all_classified[@]}"; do
        if ! contains_line "${pkg}" ${actual[@]+"${actual[@]}"}; then
            stale+=("${pkg}")
        fi
    done

    if ((${#unclassified[@]} > 0)); then
        printf '以下依赖 %s 的程序入口尚未在 scripts/check/check-calendar-release-list.sh 归类：\n' "${CALENDAR_PKG}" >&2
        printf '  %s\n' "${unclassified[@]}" >&2
        failed=1
    fi
    if ((${#stale[@]} > 0)); then
        printf '以下入口已不再依赖 %s，请从 scripts/check/check-calendar-release-list.sh 清理：\n' "${CALENDAR_PKG}" >&2
        printf '  %s\n' "${stale[@]}" >&2
        failed=1
    fi
fi

check_doc_contains_all() {
    local doc_path="$1"
    local section_content="$2"
    local name
    local missing=()
    for name in "${required_names[@]}"; do
        # 严格匹配反引号包裹的完整入口名，避免 moox-collector 误命中 moox-collector-stream 等前缀子串。
        if ! grep -Fq "\`${name}\`" <<<"${section_content}"; then
            missing+=("${name}")
        fi
    done
    if ((${#missing[@]} > 0)); then
        printf '日历年度发布清单文档 %s 缺少以下需重发入口：\n' "${doc_path}" >&2
        printf '  %s\n' "${missing[@]}" >&2
        failed=1
    fi
}

status_section="$(grep -F '内嵌交易日历' "${STATUS_DOC}" || true)"
if [[ -z "${status_section}" ]]; then
    printf '文档 %s 找不到内嵌交易日历年度发布段落\n' "${STATUS_DOC}" >&2
    failed=1
else
    check_doc_contains_all "${STATUS_DOC}" "${status_section}"
fi

deploy_section="$(awk '/^### 交易日历的年度更新/{flag=1; print; next} flag && /^#{1,3} /{flag=0} flag{print}' "${DEPLOY_DOC}")"
if [[ -z "${deploy_section}" ]]; then
    printf '文档 %s 找不到“### 交易日历的年度更新”小节\n' "${DEPLOY_DOC}" >&2
    failed=1
else
    check_doc_contains_all "${DEPLOY_DOC}" "${deploy_section}"
fi

if ((failed != 0)); then
    exit 1
fi
echo 'calendar release list contract passed'
