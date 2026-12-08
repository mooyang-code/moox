#!/usr/bin/env bash
set -euo pipefail

# EventBus 凭据由控制机 Admin 持有。
# - 生产/独立 Skill/产物包环境轮换凭据请直接使用："$MOOX_CLI" eventbus rotate --credential <NATS用户名>（经 SSH 调控制机并输出全集群 fan-out 清单）。
# - 本脚本保留给控制机本机或源码仓维护者直接调用 moox-admin-cli eventbus-credentials（ensure|export|export-clients|rotate）。
SCRIPT_DIR="$(CDPATH="" cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
CANDIDATE_ROOT="$(CDPATH="" cd -P -- "${SCRIPT_DIR}/../../.." 2>/dev/null && pwd -P || true)"
ADMIN_CLI="${MOOX_ADMIN_CLI:-}"
if [[ -z "${ADMIN_CLI}" && -n "${CANDIDATE_ROOT}" && -f "${CANDIDATE_ROOT}/go.mod" && -d "${CANDIDATE_ROOT}/modules/admin" ]]; then
  ADMIN_CLI="${CANDIDATE_ROOT}/bin/moox-admin-cli"
fi
if [[ -z "${ADMIN_CLI}" || ! -x "${ADMIN_CLI}" ]]; then
  cat >&2 <<EOF
moox-admin-cli is required; build the admin module first (or run on the control host with MOOX_ADMIN_CLI=/data/moox/bin/moox-admin-cli).
生产环境在操作机轮换凭据，请直接运行：
  "${MOOX_CLI:-moox-cli}" eventbus rotate --credential <NATS用户名>
EOF
  exit 1
fi
[[ $# -gt 0 ]] || { echo "usage: eventbus-credentials.sh ensure|export|export-clients|rotate ..." >&2; exit 2; }
exec "${ADMIN_CLI}" eventbus-credentials "$@"
