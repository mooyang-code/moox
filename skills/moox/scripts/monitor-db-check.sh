#!/usr/bin/env bash
# 排查“首页提示有问题需要处理”时，moox-cli doctor alerts 之外的只读深挖：
# 在控制机上只读检查 Monitor 数据库（未恢复的告警状态及最近一次检查结果、检查概况、
# 告警与推送失败事件 send_failed、静默视图序列、Monitor 推送失败日志）。
# 流程与常见原因见 skills/moox/references/monitor-attention.md。
#
# 只读：不改任何数据库、配置或进程；不输出任何密钥。
# 支持两种连接方式：
#   1. --file <moox.toml>（推荐）：经 moox-cli host exec --host control 执行，自动复用 moox.toml 中的 SSH 端口与私钥（如 ~/.ssh/moox_ed25519）；
#   2. --host <user@host> [-i <私钥>] [-p <端口>]：直接经 ssh BatchMode 执行。
set -euo pipefail

SSH_OPTS=(-o BatchMode=yes -o PasswordAuthentication=no)
HERE="$(CDPATH="" cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"

usage() {
  cat >&2 <<'EOF'
用法：
  monitor-db-check.sh --file ./moox.toml [--control-host control] [--moox-cli ./bin/moox-cli]
  monitor-db-check.sh --host <user@host> [-i <私钥路径>] [-p <SSH端口>]

  --file          部署配置文件（推荐；经 moox-cli host exec 复用其中登记的 SSH 端口与私钥）
  --control-host  --file 模式下的控制机节点 ID（默认 control）
  --moox-cli      指定 moox-cli 路径（默认优先 $MOOX_CLI、./bin/moox-cli 或 PATH）
  --host          控制机的直接 SSH 目标（user@host）
  -i              --host 模式下的 SSH 私钥文件
  -p              --host 模式下的 SSH 端口

数据库与日志路径默认是控制机部署根 /data/moox 下的标准位置（data/monitor/monitor.db、logs/monitor/trpc.log）；
非标准部署时在本机设置环境变量 MOOX_MONITOR_DB、MOOX_MONITOR_LOG（控制机上的绝对路径），脚本会带到控制机执行。
EOF
  exit 2
}

die() { echo "错误：$*" >&2; exit 1; }

target=""
manifest=""
control_host="control"
moox_cli="${MOOX_CLI:-}"
ssh_key=""
ssh_port=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --file) manifest="${2:-}"; [[ -n "${manifest}" ]] || usage; shift 2 ;;
    --control-host) control_host="${2:-}"; [[ -n "${control_host}" ]] || usage; shift 2 ;;
    --moox-cli) moox_cli="${2:-}"; [[ -n "${moox_cli}" ]] || usage; shift 2 ;;
    --host) target="${2:-}"; [[ -n "${target}" ]] || usage; shift 2 ;;
    -i) ssh_key="${2:-}"; [[ -n "${ssh_key}" ]] || usage; shift 2 ;;
    -p) ssh_port="${2:-}"; [[ -n "${ssh_port}" ]] || usage; shift 2 ;;
    *) usage ;;
  esac
done

if [[ -n "${manifest}" && -n "${target}" ]]; then
  die "--file 与 --host 不能同时指定"
fi
if [[ -z "${manifest}" && -z "${target}" ]]; then
  usage
fi

env_args=()
remote_env=""
for name in MOOX_MONITOR_DB MOOX_MONITOR_LOG; do
  value="${!name:-}"
  [[ -z "${value}" ]] && continue
  [[ "${value}" =~ ^/[A-Za-z0-9_./-]+$ ]] || die "${name} 必须是控制机上的绝对路径（只含字母、数字、下划线、点、斜杠、短横线）"
  env_args+=("${name}=${value}")
  remote_env="${remote_env}${name}='${value}' "
done

if [[ -n "${manifest}" ]]; then
  if [[ -z "${moox_cli}" ]]; then
    if [[ -f "${HERE}/../find_bin.sh" ]]; then
      moox_cli="$(MOOX_CLI_NO_DOWNLOAD=1 bash "${HERE}/../find_bin.sh" --print 2>/dev/null || true)"
    elif [[ -x "./bin/moox-cli" ]]; then
      moox_cli="./bin/moox-cli"
    elif command -v moox-cli >/dev/null 2>&1; then
      moox_cli="$(command -v moox-cli)"
    fi
  fi
  if [[ -z "${moox_cli}" ]]; then
    die "找不到适用于当前平台的 moox-cli；请先 source ${HERE}/../find_bin.sh，或传 --moox-cli / 改用 --host <user@host>"
  fi
  [[ -x "${moox_cli}" ]] || die "moox-cli 不可执行：${moox_cli}"
  script_body="$(cat "${HERE}/monitor_db_check.py")"
  if (( ${#env_args[@]} > 0 )); then
    exec "${moox_cli}" host exec --file "${manifest}" --host "${control_host}" -- env "${env_args[@]}" python3 -c "${script_body}"
  fi
  exec "${moox_cli}" host exec --file "${manifest}" --host "${control_host}" -- python3 -c "${script_body}"
fi

[[ "${target}" =~ ^[A-Za-z0-9._-]+@[A-Za-z0-9._:-]+$ ]] || die "--host 必须是 user@host 形式：${target}"
if [[ -n "${ssh_key}" ]]; then
  SSH_OPTS+=(-i "${ssh_key}")
fi
if [[ -n "${ssh_port}" ]]; then
  [[ "${ssh_port}" =~ ^[0-9]+$ ]] || die "-p 必须是端口号：${ssh_port}"
  SSH_OPTS+=(-p "${ssh_port}")
fi
if [[ -n "${remote_env}" ]]; then
  ssh "${SSH_OPTS[@]}" "${target}" "env ${remote_env}python3 -" <"${HERE}/monitor_db_check.py"
else
  ssh "${SSH_OPTS[@]}" "${target}" "python3 -" <"${HERE}/monitor_db_check.py"
fi
