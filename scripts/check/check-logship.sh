#!/usr/bin/env bash
# 契约检查：modules/*/cmd 下的常驻组件 main 都必须直接引入 packages/logship（日志中心设计 5.1）。
# 没有引入时组件的日志只写本机文件，不进日志中心，也没有 process_started。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"

LOGSHIP='github.com/mooyang-code/moox/packages/logship'
MODULE='github.com/mooyang-code/moox'

# 豁免名单（设计 5.1）：
#   命令行工具：moox-cli 与 admin、collector、hostgateway、storage 的 cmd/cli；
#   一次性或测试工具：trade testnet-smoke、hostgateway e2e-helper；
#   云函数：collector scf/market_data（不引 logship：经入口网关以 scf-collector 身份报日志中心，见 serverless/market_data/runlog.go）；
#   logcenter：自己的日志直接写本地存储，不经网关发给自己。
EXEMPT=(
    "${MODULE}/modules/cli/cmd/moox-cli"
    "${MODULE}/modules/admin/cmd/cli"
    "${MODULE}/modules/collector/cmd/cli"
    "${MODULE}/modules/hostgateway/cmd/cli"
    "${MODULE}/modules/storage/cmd/cli"
    "${MODULE}/modules/trade/cmd/testnet-smoke"
    "${MODULE}/modules/hostgateway/cmd/e2e-helper"
    "${MODULE}/modules/collector/cmd/scf/market_data"
    "${MODULE}/modules/logcenter/cmd/logcenter"
)

patterns=()
for dir in modules/*/cmd; do
    patterns+=("./${dir}/...")
done

# 只看 main 包自己的直接引入（.Imports）：经别的包间接带进来的不算，装配日志的位置要在 main 里看得见。
missing=()
while read -r pkg imports; do
    [[ -z "${pkg}" ]] && continue
    case " ${imports} " in *" ${LOGSHIP} "*) continue ;; esac
    exempt=0
    for item in "${EXEMPT[@]}"; do
        [[ "${pkg}" == "${item}" ]] && exempt=1
    done
    [[ "${exempt}" == 1 ]] || missing+=("${pkg}")
done < <(GOTOOLCHAIN=local go list -f '{{if eq .Name "main"}}{{.ImportPath}} {{join .Imports " "}}{{end}}' "${patterns[@]}")

if ((${#missing[@]} > 0)); then
    printf '以下常驻组件的 main 没有空白引入 %s：\n' "${LOGSHIP}" >&2
    printf '  %s\n' "${missing[@]}" >&2
    exit 1
fi
echo 'logship contract passed'
