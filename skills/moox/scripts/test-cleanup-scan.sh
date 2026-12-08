#!/usr/bin/env bash
# cleanup_scan.py 的契约测试：分类、风险标记正确，且扫描不改动任何文件。
set -euo pipefail

SCRIPT="$(cd "$(dirname "$0")" && pwd)/cleanup_scan.py"
TMP="$(mktemp -d)"
trap 'rm -rf -- "${TMP}"' EXIT
TMP="$(cd "${TMP}" && pwd -P)"
HOME_DIR="${TMP}/home"
ROOT="${TMP}/root"
WORK="${TMP}/work"

mkdir -p "${HOME_DIR}/.config/systemd/user" "${HOME_DIR}/moox-keep-1" "${HOME_DIR}/other" \
  "${ROOT}/bin" "${ROOT}/data/trade" "${ROOT}/data/gone" "${ROOT}/secrets" "${WORK}"
printf 'ExecStart=%s/bin/moox-trade\n' "${ROOT}" > "${HOME_DIR}/.config/systemd/user/moox-trade.service"
touch "${ROOT}/bin/moox-trade" "${ROOT}/bin/moox-gone" "${ROOT}/bin/moox-admin-cli" \
  "${ROOT}/.deploy.lock" "${ROOT}/.deploy-1.tar.gz" "${ROOT}/data/gone/a.db" \
  "${WORK}/moox.toml.bak-1" "${WORK}/moox.toml.example" "${WORK}/moox.toml"

touch "${HOME_DIR}/moox-keep-1/moox.secrets.toml.example"
mkdir -p "${HOME_DIR}/moox-keep-1/src/secrets" "${HOME_DIR}/moox-keep-1/testdata"
chmod 0755 "${HOME_DIR}/moox-keep-1/src/secrets"
touch "${HOME_DIR}/moox-keep-1/testdata/moox.secrets.toml"
mkdir -m 0700 -p "${HOME_DIR}/moox-old/secrets"

snapshot() { find "${TMP}" | sort; }
before="$(snapshot)"
host="$(HOME="${HOME_DIR}" python3 -B "${SCRIPT}" host --root "${ROOT}")"
local_out="$(HOME="${HOME_DIR}" XDG_CACHE_HOME="${TMP}/cache" python3 -B "${SCRIPT}" local --workdir "${WORK}")"
[[ "${before}" == "$(snapshot)" ]] || { echo "扫描改动了文件" >&2; exit 1; }

expect() { grep -qF -- "$2" <<<"$1" || { echo "缺少：$2" >&2; echo "$1" >&2; exit 1; }; }
reject() { ! grep -qF -- "$2" <<<"$1" || { echo "不应出现：$2" >&2; echo "$1" >&2; exit 1; }; }

expect "${host}" "${ROOT}/.deploy-1.tar.gz"
expect "${host}" "${ROOT}/data/gone"
expect "${host}" "含数据文件"
expect "${host}" "${ROOT}/bin/moox-gone"
expect "${host}" "${HOME_DIR}/moox-keep-1"
expect "${host}" "名称含keep"
reject "$(grep -F "moox-keep-1" <<<"${host}")" "含密钥"
expect "$(grep -F "${HOME_DIR}/moox-old" <<<"${host}")" "含密钥"
reject "${host}" "${ROOT}/data/trade"
reject "${host}" "${ROOT}/bin/moox-trade"
reject "${host}" "${ROOT}/bin/moox-admin-cli"
reject "${host}" "${ROOT}/.deploy.lock"
reject "${host}" "${ROOT}/secrets"
reject "${host}" "${HOME_DIR}/other"
expect "${local_out}" "${WORK}/moox.toml.bak-1"
reject "${local_out}" "moox.toml.example"
! grep -q '/work/moox\.toml$' <<<"${local_out}" || { echo "不应列出现用配置" >&2; exit 1; }

echo "OK: cleanup_scan 契约通过"
